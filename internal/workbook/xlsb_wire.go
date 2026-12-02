package workbook

import (
	"archive/zip"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"unicode/utf16"
	"unicode/utf8"

	"excellens/internal/formats"
)

// MS-XLSB 2.1.4. A record type uses at most two 7-bit groups and its
// payload length uses at most four. Payloads are borrowed until the next record.
type xlsbRecords struct {
	src     io.Reader
	buf     []byte
	pos     int
	end     int
	readErr error
	data    []byte
	offset  int64
}

func newXLSBRecords(input io.Reader) *xlsbRecords {
	return &xlsbRecords{src: input, buf: make([]byte, 256<<10)}
}

func (r *xlsbRecords) fill() error {
	if r.pos > 0 {
		n := copy(r.buf, r.buf[r.pos:r.end])
		r.pos = 0
		r.end = n
	}
	if r.readErr != nil {
		return r.readErr
	}
	for range 100 {
		n, err := r.src.Read(r.buf[r.end:])
		r.end += n
		if err != nil {
			r.readErr = err
		}
		if n > 0 {
			return nil
		}
		if err != nil {
			return err
		}
	}
	r.readErr = io.ErrNoProgress
	return io.ErrNoProgress
}

func (r *xlsbRecords) readByte() (byte, error) {
	if r.pos < r.end {
		b := r.buf[r.pos]
		r.pos++
		r.offset++
		return b, nil
	}
	if err := r.fill(); err != nil && r.pos >= r.end {
		return 0, err
	}
	b := r.buf[r.pos]
	r.pos++
	r.offset++
	return b, nil
}

func (r *xlsbRecords) next() (uint16, []byte, error) {
	var kind uint16
	var size int
	if r.end-r.pos >= 6 {
		p := r.pos
		b0 := r.buf[p]
		p++
		kind = uint16(b0 & 127)
		if b0&128 != 0 {
			b1 := r.buf[p]
			p++
			if b1&128 != 0 {
				r.offset += int64(p - r.pos)
				r.pos = p
				return 0, nil, errors.New("BIFF12 记录类型编码无效")
			}
			kind |= uint16(b1) << 7
		}
		b := r.buf[p]
		p++
		size = int(b & 127)
		if b&128 != 0 {
			b = r.buf[p]
			p++
			size |= int(b&127) << 7
			if b&128 != 0 {
				b = r.buf[p]
				p++
				size |= int(b&127) << 14
				if b&128 != 0 {
					b = r.buf[p]
					p++
					if b&128 != 0 {
						r.offset += int64(p - r.pos)
						r.pos = p
						return 0, nil, errors.New("BIFF12 记录长度编码无效")
					}
					size |= int(b) << 21
				}
			}
		}
		if size > formats.XLSBRecordBytes {
			r.offset += int64(p - r.pos)
			r.pos = p
			return 0, nil, fmt.Errorf("BIFF12 记录 %d 超过 %d MiB", kind, formats.XLSBRecordBytes>>20)
		}
		if p+size <= r.end {
			payload := r.buf[p : p+size]
			r.offset += int64(p + size - r.pos)
			r.pos = p + size
			return kind, payload, nil
		}
		r.offset += int64(p - r.pos)
		r.pos = p
	} else {
		b, err := r.readByte()
		if err != nil {
			return 0, nil, err
		}
		kind = uint16(b & 127)
		if b&128 != 0 {
			b, err = r.readByte()
			if err != nil {
				return 0, nil, xlsbTruncated(err)
			}
			if b&128 != 0 {
				return 0, nil, errors.New("BIFF12 记录类型编码无效")
			}
			kind |= uint16(b) << 7
		}
		for shift := 0; shift < 28; shift += 7 {
			b, err = r.readByte()
			if err != nil {
				return 0, nil, xlsbTruncated(err)
			}
			size |= int(b&127) << shift
			if b&128 == 0 {
				break
			}
			if shift == 21 {
				return 0, nil, errors.New("BIFF12 记录长度编码无效")
			}
		}
		if size > formats.XLSBRecordBytes {
			return 0, nil, fmt.Errorf("BIFF12 记录 %d 超过 %d MiB", kind, formats.XLSBRecordBytes>>20)
		}
		if r.end-r.pos >= size {
			payload := r.buf[r.pos : r.pos+size]
			r.pos += size
			r.offset += int64(size)
			return kind, payload, nil
		}
	}
	if size == 0 {
		return kind, r.buf[r.pos:r.pos], nil
	}
	if size <= len(r.buf) {
		for r.end-r.pos < size {
			if err := r.fill(); err != nil && r.end-r.pos < size {
				r.offset += int64(r.end - r.pos)
				r.pos = r.end
				return 0, nil, xlsbTruncated(err)
			}
		}
		payload := r.buf[r.pos : r.pos+size]
		r.pos += size
		r.offset += int64(size)
		return kind, payload, nil
	}
	if cap(r.data) < size {
		r.data = make([]byte, size)
	}
	dst := r.data[:size]
	copied := copy(dst, r.buf[r.pos:r.end])
	r.pos = r.end
	r.offset += int64(copied)
	if copied < size {
		if r.readErr != nil {
			return 0, nil, xlsbTruncated(r.readErr)
		}
		n, err := io.ReadFull(r.src, dst[copied:])
		r.offset += int64(n)
		if err != nil {
			return 0, nil, xlsbTruncated(err)
		}
	}
	return kind, dst, nil
}

func xlsbTruncated(err error) error {
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}

func readXLSBPart(file *zip.File, limit uint64, handle func(uint16, []byte) error) error {
	return readXLSBPartWithReader(file, limit, nil, handle)
}

func readXLSBPartWithReader(file *zip.File, limit uint64, wrap func(io.Reader) io.Reader, handle func(uint16, []byte) error) error {
	if file == nil {
		return errors.New("缺少 BIFF12 部件")
	}
	if limit != 0 && file.UncompressedSize64 > limit {
		return fmt.Errorf("BIFF12 部件 %q 超过读取容量", file.Name)
	}
	input, err := file.Open()
	if err != nil {
		return err
	}
	defer input.Close()
	var source io.Reader = input
	if limit != 0 {
		capBytes := int64(min(limit, math.MaxInt64))
		source = &limitFailReader{
			r:         source,
			remaining: capBytes,
			err:       fmt.Errorf("BIFF12 部件 %q 超过读取容量", file.Name),
		}
	}
	if wrap != nil {
		source = wrap(source)
	}
	records := newXLSBRecords(source)
	for {
		kind, data, err := records.next()
		if err == io.EOF {
			return nil
		}
		if err == nil {
			err = handle(kind, data)
		}
		if err != nil {
			return fmt.Errorf("BIFF12 部件 %q 字节 %d 记录 %d：%w", file.Name, records.offset, kind, err)
		}
	}
}

type xlsbFields struct {
	data []byte
	err  error
}

func (f *xlsbFields) take(n int) []byte {
	if f.err != nil {
		return nil
	}
	if n < 0 || n > len(f.data) {
		f.err = io.ErrUnexpectedEOF
		return nil
	}
	data := f.data[:n]
	f.data = f.data[n:]
	return data
}

func (f *xlsbFields) u8() byte {
	b := f.take(1)
	if b == nil {
		return 0
	}
	return b[0]
}

func (f *xlsbFields) u16() uint16 {
	b := f.take(2)
	if b == nil {
		return 0
	}
	return binary.LittleEndian.Uint16(b)
}

func (f *xlsbFields) u32() uint32 {
	b := f.take(4)
	if b == nil {
		return 0
	}
	return binary.LittleEndian.Uint32(b)
}

func (f *xlsbFields) f64() float64 {
	b := f.take(8)
	if b == nil {
		return 0
	}
	v := math.Float64frombits(binary.LittleEndian.Uint64(b))
	if math.IsNaN(v) || math.IsInf(v, 0) {
		f.err = errors.New("BIFF12 浮点值无效")
	}
	return v
}

func (f *xlsbFields) wide(nullable bool, limit uint32) string {
	n := f.u32()
	if nullable && n == math.MaxUint32 {
		return ""
	}
	return f.utf16(n, limit)
}

func appendXLSBUTF16(dst, data []byte) ([]byte, error) {
	for i := 0; i < len(data); {
		lo, hi := data[i], data[i+1]
		if hi == 0 && lo < 128 {
			dst = append(dst, lo)
			i += 2
			continue
		}
		r := rune(uint16(lo) | uint16(hi)<<8)
		i += 2
		if utf16.IsSurrogate(r) {
			if i+2 > len(data) {
				return nil, errors.New("BIFF12 UTF-16 字符串不完整")
			}
			r = utf16.DecodeRune(r, rune(binary.LittleEndian.Uint16(data[i:])))
			i += 2
			if r == '\uFFFD' {
				return nil, errors.New("BIFF12 UTF-16 字符串无效")
			}
		}
		dst = utf8.AppendRune(dst, r)
	}
	return dst, nil
}

func (f *xlsbFields) utf16(n, limit uint32) string {
	if n > limit && f.err == nil {
		f.err = errors.New("BIFF12 字符串长度超限")
	}
	data := f.take(int(n) * 2)
	if len(data) == 0 {
		return ""
	}
	if n <= 64 {
		var stack [192]byte
		out, err := appendXLSBUTF16(stack[:0], data)
		if err != nil {
			f.err = err
			return ""
		}
		return string(out)
	}
	out, err := appendXLSBUTF16(make([]byte, 0, len(data)/2), data)
	if err != nil {
		f.err = err
		return ""
	}
	return string(out)
}

// RfX records store consecutive first/last rows and first/last columns,
// each in the native zero-based coordinate system.
func (f *xlsbFields) area() CellMerge {
	r1, r2, c1, c2 := f.u32(), f.u32(), f.u32(), f.u32()
	if f.err == nil && (r1 > r2 || r2 >= formats.ExcelRows || c1 > c2 || c2 >= formats.ExcelColumns) {
		f.err = errors.New("BIFF12 单元格区域坐标无效")
	}
	return CellMerge{Row: int(r1) + 1, EndRow: int(r2) + 1, Col: int(c1) + 1, EndCol: int(c2) + 1}
}
