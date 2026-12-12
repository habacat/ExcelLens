package server

import (
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"math"
	"strings"

	"excellens/internal/formats"
)

const (
	// A fixed immutable block backs all cell strings that fit within it. Pages can
	// retain those strings after the reader advances. Only a value crossing a block
	// boundary needs a separate contiguous copy.
	captureBlockBytes = 64 << 10
	// Limit speculative reservation to one block of string headers (amd64).
	capturePreallocCells = captureBlockBytes / 16
)

var (
	captureCRC32CTable = crc32.MakeTable(crc32.Castagnoli)
	validCaptureKinds  = [256]bool{
		'0': true,
		't': true,
		'n': true,
		'a': true,
		'b': true,
		'd': true,
		'e': true,
		'x': true,
	}
)

func validSQLCaptureKind(k byte) bool {
	return validCaptureKinds[k]
}

func validateCaptureRow(row sqlResultRow, expectedCols int) error {
	if len(row.Values) != expectedCols || len(row.Kinds) != expectedCols {
		return errors.New("inconsistent SQL result schema")
	}
	if len(row.Uncached) > expectedCols {
		return errors.New("invalid SQL uncached column list")
	}
	for _, idx := range row.Uncached {
		if idx < 0 || idx >= expectedCols {
			return errors.New("invalid SQL uncached column index")
		}
	}
	for i := range expectedCols {
		k := row.Kinds[i]
		if !validSQLCaptureKind(k) {
			return errors.New("invalid SQL result cell kind")
		}
		if (k == '0') != (row.Values[i] == nil) {
			return errors.New("inconsistent SQL result null cell")
		}
	}
	return nil
}

type decodedCaptureRow struct {
	number                     int
	kinds                      string
	uncachedStart, uncachedEnd int
	colStart, colCount         int
}

type captureBatchReader struct {
	src          io.Reader
	scratch      []byte
	block        string
	readErr      error
	remaining    int64
	expectedCols int
	pages        []capturePage
	totalBytes   int64
	pageIdx      int
	streamOff    int64
	pageCRC      uint32
	meta         []decodedCaptureRow
	values       []string
	nulls        []int
	uncached     []int
	payload      int
}

func newCaptureBatchReader(src io.Reader, remaining int64, expectedCols int) *captureBatchReader {
	remaining = max(0, remaining)
	return &captureBatchReader{
		src: src, scratch: make([]byte, min(remaining, captureBlockBytes)), remaining: remaining,
		expectedCols: expectedCols, pageIdx: -1,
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
	if r.pageIdx >= 0 {
		buf := r.scratch[:n]
		for len(buf) > 0 && r.pageIdx < len(r.pages) {
			endOff := r.totalBytes
			if r.pageIdx+1 < len(r.pages) {
				endOff = r.pages[r.pageIdx+1].offset
			}
			if r.streamOff >= endOff {
				return errors.New("corrupt frozen SQL capture checksum")
			}
			take := min(int64(len(buf)), endOff-r.streamOff)
			r.pageCRC = crc32.Update(r.pageCRC, captureCRC32CTable, buf[:take])
			r.streamOff += take
			buf = buf[take:]
			if r.streamOff == endOff {
				if r.pageCRC != r.pages[r.pageIdx].crc {
					return errors.New("corrupt frozen SQL capture checksum")
				}
				r.pageIdx++
				r.pageCRC = 0
			}
		}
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
	// Pre-size ordinary batches, but do not reserve 64 full-width rows for
	// a wide result that may hit the byte target after a single row.
	if r.values == nil && r.expectedCols > 0 && r.expectedCols <= formats.ExcelColumns {
		r.values = make([]string, 0, min(count*r.expectedCols, capturePreallocCells))
	}
	r.nulls = r.nulls[:0]
	r.uncached = r.uncached[:0]
	r.payload = 0
	for range count {
		num, err := r.readUvarint()
		if err != nil {
			return err
		}
		if num > math.MaxInt {
			return errors.New("corrupt frozen SQL capture row number")
		}
		kindsLen, err := r.readUvarint()
		if err != nil {
			return err
		}
		if kindsLen > uint64(r.remaining) || kindsLen > formats.ExcelColumns {
			return errors.New("corrupt frozen SQL capture kinds")
		}
		if r.expectedCols >= 0 && kindsLen != uint64(r.expectedCols) {
			return errors.New("corrupt frozen SQL capture column count")
		}
		kinds, err := r.readString(int(kindsLen))
		if err != nil {
			return err
		}
		for i := range len(kinds) {
			if !validSQLCaptureKind(kinds[i]) {
				return errors.New("corrupt frozen SQL capture cell kind")
			}
		}
		r.payload += len(kinds)

		uncachedLen, err := r.readUvarint()
		if err != nil {
			return err
		}
		if uncachedLen > uint64(r.remaining) || uncachedLen > kindsLen {
			return errors.New("corrupt frozen SQL capture uncached list")
		}
		uncachedStart := len(r.uncached)
		for range uncachedLen {
			idx, err := r.readUvarint()
			if err != nil {
				return err
			}
			if idx >= kindsLen {
				return errors.New("corrupt frozen SQL capture uncached index")
			}
			r.uncached = append(r.uncached, int(idx))
		}

		ncols, err := r.readUvarint()
		if err != nil {
			return err
		}
		if ncols != kindsLen || ncols > uint64(r.remaining) || ncols > formats.ExcelColumns {
			return errors.New("corrupt frozen SQL capture column count")
		}
		colStart := len(r.values)
		rowBudget := sqlResultBytes - int(ncols)*sqlRowCellBytes
		if rowBudget < 0 {
			return errors.New("corrupt frozen SQL capture column count")
		}
		for colIdx := range int(ncols) {
			// Short non-NULL values carry their length plus one in a single
			// byte. A complete tag + payload can be consumed in one step.
			if len(r.block) > 0 && kinds[colIdx] != '0' {
				width := int(r.block[0])
				if width > 0 && width < 128 && width <= len(r.block) && width-1 <= rowBudget {
					r.values = append(r.values, r.block[1:width])
					r.block = r.block[width:]
					r.remaining -= int64(width)
					rowBudget -= width - 1
					r.payload += width - 1
					continue
				}
			}
			tag, err := r.readUvarint()
			if err != nil {
				return err
			}
			isNullKind := kinds[colIdx] == '0'
			var value string
			if tag == 0 {
				if !isNullKind {
					return errors.New("corrupt frozen SQL capture null cell")
				}
				r.nulls = append(r.nulls, len(r.values))
			} else {
				if isNullKind {
					return errors.New("corrupt frozen SQL capture null cell")
				}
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
