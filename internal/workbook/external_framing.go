package workbook

import (
	"encoding/binary"
	"errors"
	"io"

	"excellens/internal/formats"
)

// The count retains the ELNROW03 flag. Sparse records can also carry XLSB
// style flags, so their header is interpreted by the sparse decoder.
func externalRowHeader(data []byte) (count uint64, pos int, err error) {
	if len(data) == 0 {
		return 0, 0, io.ErrUnexpectedEOF
	}
	if len(data) >= 3 && data[0] > 0x80 && data[1] == 0x80 && data[2] == 4 {
		return denseTextRowFlag | uint64(data[0]&0x7f), 3, nil
	}
	if data[0] < 0x80 {
		return uint64(data[0]), 1, nil
	}
	count, pos = binary.Uvarint(data)
	if pos <= 0 {
		return 0, 0, errors.New("外部行缓存的整数编码损坏")
	}
	if count&denseTextRowFlag != 0 {
		if cols := count &^ denseTextRowFlag; cols == 0 || cols > formats.ExcelColumns {
			return count, pos, errors.New("外部行缓存列数损坏")
		}
	}
	return count, pos, nil
}

// denseCellBounds returns a borrowed field's [start,end); end is also the
// cursor for the next field. Short lengths dominate delimited text.
func denseCellBounds(data []byte, pos int) (start, end int, err error) {
	if pos < len(data) && data[pos] < 0x80 {
		end = pos + 1 + int(data[pos])
		if end <= len(data) {
			return pos + 1, end, nil
		}
	}
	return denseCellBoundsSlow(data, pos)
}

func denseCellBoundsSlow(data []byte, pos int) (int, int, error) {
	if pos >= len(data) {
		return 0, 0, io.ErrUnexpectedEOF
	}
	size, n := binary.Uvarint(data[pos:])
	if n <= 0 {
		return 0, 0, errors.New("外部行缓存的整数编码损坏")
	}
	pos += n
	if size > maxExternalCell || size > uint64(len(data)-pos) {
		return 0, 0, errors.New("外部行缓存单元格长度损坏")
	}
	return pos, pos + int(size), nil
}

// A zero target validates the entire row without retaining any cell.
func extractDenseSingleCol(data []byte, targetCol int) (raw []byte, exists, dense bool, err error) {
	count, pos, err := externalRowHeader(data)
	dense = count&denseTextRowFlag != 0
	if err != nil || !dense {
		return nil, false, dense, err
	}
	for col := 1; col <= int(count&^denseTextRowFlag); col++ {
		start, end, err := denseCellBounds(data, pos)
		if err != nil {
			return nil, false, true, err
		}
		if col == targetCol && end > start {
			raw = data[start:end]
			exists = true
		}
		pos = end
	}
	if pos != len(data) {
		return nil, false, true, errors.New("外部行缓存存在多余字节")
	}
	return raw, exists, true, nil
}

func validateDenseRowFraming(data []byte) (bool, error) {
	_, _, dense, err := extractDenseSingleCol(data, 0)
	return dense || err != nil, err
}
