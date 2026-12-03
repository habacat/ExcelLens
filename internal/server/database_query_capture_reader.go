package server

import (
	"encoding/binary"
	"errors"
	"io"
	"strings"

	"excellens/internal/formats"
)

// A fixed immutable block backs all cell strings that fit within it. Pages can
// retain those strings after the reader advances. Only a value crossing a block
// boundary needs a separate contiguous copy.
const captureBlockBytes = 64 << 10

type decodedCaptureRow struct {
	number                     int
	kinds                      string
	uncachedStart, uncachedEnd int
	colStart, colCount         int
}

type captureBatchReader struct {
	src       io.Reader
	scratch   []byte
	block     string
	readErr   error
	remaining int64
	meta      []decodedCaptureRow
	values    []string
	nulls     []int
	uncached  []int
	payload   int
}

func newCaptureBatchReader(src io.Reader, remaining int64) *captureBatchReader {
	return &captureBatchReader{
		src: src, scratch: make([]byte, captureBlockBytes), remaining: max(int64(0), remaining),
		meta: make([]decodedCaptureRow, 0, captureSlabRows),
	}
}

func (r *captureBatchReader) fillBlock() error {
	if r.readErr != nil {
		return r.readErr
	}
	if r.remaining <= 0 {
		return io.EOF
	}
	n, err := io.ReadFull(r.src, r.scratch[:min(int64(len(r.scratch)), r.remaining)])
	if n == 0 {
		return err
	}
	r.readErr = err
	r.block = string(r.scratch[:n])
	return nil
}

func (r *captureBatchReader) readUvarint() (uint64, error) {
	if len(r.block) > 0 && r.block[0] < 0x80 {
		v := r.block[0]
		r.block = r.block[1:]
		r.remaining--
		return uint64(v), nil
	}
	var v uint64
	for i := range binary.MaxVarintLen64 {
		if len(r.block) == 0 {
			if err := r.fillBlock(); err != nil {
				if i > 0 && errors.Is(err, io.EOF) {
					return 0, io.ErrUnexpectedEOF
				}
				return 0, err
			}
		}
		b := r.block[0]
		r.block = r.block[1:]
		r.remaining--
		if i == binary.MaxVarintLen64-1 && b > 1 {
			break
		}
		v |= uint64(b&0x7f) << (7 * i)
		if b < 0x80 {
			return v, nil
		}
	}
	return 0, errors.New("corrupt frozen SQL capture varint")
}

// n has already been checked against both the file remainder and the row limit.
func (r *captureBatchReader) readString(n int) (string, error) {
	if n == 0 {
		return "", nil
	}
	if len(r.block) == 0 {
		if err := r.fillBlock(); err != nil {
			return "", err
		}
	}
	if n <= len(r.block) {
		s := r.block[:n]
		r.block = r.block[n:]
		r.remaining -= int64(n)
		return s, nil
	}
	var out strings.Builder
	out.Grow(n)
	for {
		take := min(n-out.Len(), len(r.block))
		out.WriteString(r.block[:take])
		r.block = r.block[take:]
		r.remaining -= int64(take)
		if out.Len() == n {
			return out.String(), nil
		}
		if err := r.fillBlock(); err != nil {
			return "", err
		}
	}
}

func (r *captureBatchReader) readBatch(count int) error {
	clear(r.meta)
	clear(r.values)
	r.meta = r.meta[:0]
	r.values = r.values[:0]
	r.nulls = r.nulls[:0]
	r.uncached = r.uncached[:0]
	r.payload = 0
	for range count {
		num, err := r.readUvarint()
		if err != nil {
			return err
		}
		kindsLen, err := r.readUvarint()
		if err != nil {
			return err
		}
		if kindsLen > uint64(r.remaining) || kindsLen > formats.ExcelColumns {
			return errors.New("corrupt frozen SQL capture kinds")
		}
		kinds, err := r.readString(int(kindsLen))
		if err != nil {
			return err
		}
		r.payload += len(kinds)

		uncachedLen, err := r.readUvarint()
		if err != nil {
			return err
		}
		if uncachedLen > uint64(r.remaining) || uncachedLen > formats.ExcelColumns {
			return errors.New("corrupt frozen SQL capture uncached list")
		}
		uncachedStart := len(r.uncached)
		for range uncachedLen {
			idx, err := r.readUvarint()
			if err != nil {
				return err
			}
			if idx > formats.ExcelColumns {
				return errors.New("corrupt frozen SQL capture uncached index")
			}
			r.uncached = append(r.uncached, int(idx))
		}

		ncols, err := r.readUvarint()
		if err != nil {
			return err
		}
		if ncols > uint64(r.remaining) || ncols > formats.ExcelColumns {
			return errors.New("corrupt frozen SQL capture column count")
		}
		colStart := len(r.values)
		rowBudget := sqlResultBytes - int(ncols)*sqlRowCellBytes
		for range ncols {
			tag, err := r.readUvarint()
			if err != nil {
				return err
			}
			var value string
			if tag == 0 {
				r.nulls = append(r.nulls, len(r.values))
			} else {
				n := tag - 1
				if n > uint64(r.remaining) || n > uint64(rowBudget) {
					return errors.New("corrupt frozen SQL capture cell length")
				}
				rowBudget -= int(n)
				value, err = r.readString(int(n))
				if err != nil {
					return err
				}
				r.payload += len(value)
			}
			r.values = append(r.values, value)
		}
		r.meta = append(r.meta, decodedCaptureRow{
			number: int(num), kinds: kinds, uncachedStart: uncachedStart, uncachedEnd: len(r.uncached),
			colStart: colStart, colCount: int(ncols),
		})
		if r.payload+len(r.values)*16+(len(r.nulls)+len(r.uncached))*8 >= captureSlabMaxBytes {
			break
		}
	}
	return nil
}
