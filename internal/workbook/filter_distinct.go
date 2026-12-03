package workbook

import (
	"encoding/binary"
	"errors"
	"io"
	"os"
	"sort"
	"strings"

	"excellens/internal/formats"
)

// readRaw loads one indexed row's raw bytes from the 1 MiB read-ahead window
// without allocating a per-row copy or decoding any cells.
func (s *indexedStream) readRaw(row int) ([]byte, RowOffset, error) {
	if row < 0 || row >= s.idx.RowCount() {
		return nil, RowOffset{}, errors.New("invalid row index")
	}
	off := s.idx.RowAt(row)
	xmlLimit := s.idx.XMLSize
	if xmlLimit > 0 && off.End > xmlLimit {
		return nil, RowOffset{}, errors.New("行缓存范围无效")
	}
	if off.Start < 0 || off.End <= off.Start || off.End-off.Start > maxExternalRowBytes {
		return nil, RowOffset{}, errors.New("行缓存范围无效")
	}
	if len(s.block) == 0 || off.Start < s.start || off.End > s.end {
		s.start = off.Start
		s.end = off.End
		limitEnd := xmlLimit
		if limitEnd <= 0 {
			if info, err := s.f.Stat(); err == nil && info.Size() > 0 {
				limitEnd = info.Size()
			} else {
				limitEnd = off.End
			}
		}
		if s.maxEnd > 0 && off.End <= s.maxEnd && s.maxEnd < limitEnd {
			limitEnd = s.maxEnd
		}
		distance := off.Start - s.lastStart
		ahead := indexedReadAhead
		if !s.sequential && int64(len(s.block)) <= indexedRandomBlock {
			ahead = indexedReadAhead / 8
		}
		switch {
		case s.sequential && (!s.hasLast || (distance >= 0 && distance <= indexedReadAhead/8)):
			s.end = min(limitEnd, max(off.End, off.Start+indexedReadAhead))
		case !s.hasLast:
			s.end = min(limitEnd, max(off.End, off.Start+indexedRandomBlock))
		case distance >= 0 && distance <= indexedReadAhead/8:
			s.end = min(limitEnd, max(off.End, off.Start+ahead))
		case distance < 0 && -distance <= indexedReadAhead/8:
			s.start = max(0, min(off.Start, off.End-ahead))
		default:
			s.start = off.Start / indexedRandomBlock * indexedRandomBlock
			s.end = min(limitEnd, max(off.End, s.start+indexedRandomBlock))
		}
		size := int(s.end - s.start)
		if cap(s.block) < size {
			if s.pooled == nil && size <= int(indexedReadAhead) {
				bp := streamBlockPool.Get().(*[]byte)
				s.pooled = bp
				s.block = *bp
			}
			if cap(s.block) < size {
				s.block = make([]byte, size)
			}
		}
		s.block = s.block[:size]
		if _, err := s.f.ReadAt(s.block, s.start); err != nil {
			s.block = s.block[:0]
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return nil, RowOffset{}, err
		}
	}
	s.lastStart, s.hasLast = off.Start, true
	return s.block[off.Start-s.start : off.End-s.start], off, nil
}

// extractDenseSingleCol validates an ELNROW03 dense text row record and returns
// the borrowed byte slice for targetCol (1-based) without heap allocations.
// If the record is not ELNROW03 dense text, dense is false.
func extractDenseSingleCol(data []byte, targetCol int) (raw []byte, exists, dense bool, err error) {
	if len(data) == 0 {
		return nil, false, false, io.ErrUnexpectedEOF
	}
	var count uint64
	p := 0
	if len(data) >= 3 && data[0] > 0x80 && data[1] == 0x80 && data[2] == 0x04 {
		count = denseTextRowFlag | uint64(data[0]&0x7f)
		p = 3
	} else if b := data[0]; b < 0x80 {
		count = uint64(b)
		p = 1
	} else {
		v, n := binary.Uvarint(data)
		if n <= 0 {
			return nil, false, false, errors.New("外部行缓存的整数编码损坏")
		}
		count = v
		p = n
	}
	if count&denseTextRowFlag == 0 {
		return nil, false, false, nil
	}
	cols := count &^ denseTextRowFlag
	if cols == 0 || cols > formats.ExcelColumns {
		return nil, false, true, errors.New("外部行缓存列数损坏")
	}
	for col := 1; col <= int(cols); col++ {
		if p >= len(data) {
			return nil, false, true, io.ErrUnexpectedEOF
		}
		var size uint64
		if b := data[p]; b < 0x80 {
			size = uint64(b)
			p++
		} else {
			v, n := binary.Uvarint(data[p:])
			if n <= 0 {
				return nil, false, true, errors.New("外部行缓存的整数编码损坏")
			}
			size = v
			p += n
		}
		if size > maxExternalCell || size > uint64(len(data)-p) {
			return nil, false, true, errors.New("外部行缓存单元格长度损坏")
		}
		if col == targetCol && size > 0 {
			raw = data[p : p+int(size)]
			exists = true
		}
		p += int(size)
	}
	if p != len(data) {
		return nil, false, true, errors.New("外部行缓存存在多余字节")
	}
	return raw, exists, true, nil
}

// DistinctColumnValues reads one source column per indexed row without loading
// the workbook into RAM. A bounded result is intentional for high-cardinality
// columns; callers MUST display Truncated instead of implying completeness.
func (w *Workbook) DistinctColumnValues(idx *SheetIndex, column, headerRow, limit int, cancel <-chan struct{}) ([]DistinctValue, bool, error) {
	if column < 1 || column > formats.ExcelColumns || headerRow < 0 || headerRow > MaxRowsForIndex(idx) || limit < 1 || limit > 10000 {
		return nil, false, errors.New("invalid distinct values request")
	}
	views, cached := w.cachedColumns(idx, []int{column})
	var f *os.File
	if !cached {
		var err error
		f, err = os.Open(idx.XMLPath)
		if err != nil {
			return nil, false, err
		}
		defer func() { _ = f.Close() }()
	}
	var builder *cachedColumn
	if !cached {
		builder = beginColumnCache(idx.RowCount())
	}
	items := make([]DistinctValue, 0, 64)
	indices := make(map[string]int, 64)
	var distinctBytes int64
	isODS := idx.ODSRuns() != nil || (w.source != nil && w.source.ods != nil)
	isExternal := isExternalRows(idx.XMLPath) && !isODS
	stream := indexedStream{f: f, idx: idx, sequential: !isODS}
	defer stream.release()
	var cf columnFilter
	cf.initFromSlice([]int{column})
	scratch := make([]CellData, 0, 1)
	readOpts := RowReadOptions{FormatValue: true, OmitRef: true, colFilter: &cf, cellScratch: &scratch}
	total := idx.RowCount()
	for i := 0; i < total; i++ {
		entry := idx.RowAt(i)
		if i&31 == 0 {
			select {
			case <-cancel:
				return nil, false, errors.New("distinct cancelled")
			default:
			}
		}
		if entry.Number <= headerRow {
			if builder != nil {
				if isExternal {
					rawRow, _, err := stream.readRaw(i)
					if err != nil {
						return nil, false, err
					}
					rawBytes, exists, dense, err := extractDenseSingleCol(rawRow, column)
					if err != nil {
						return nil, false, err
					}
					if dense {
						if exists {
							builder = writeColumnCacheBytes(builder, i, rawBytes, 2)
						}
						continue
					}
					row, err := w.decodeExternalRow(rawRow, entry.Number, column, column, nil, readOpts)
					if err != nil {
						return nil, false, err
					}
					for _, cell := range row.Cells {
						if cell.Col == column {
							builder = writeColumnCache(builder, i, cell, true)
							break
						}
					}
					clear(scratch[:min(len(row.Cells), cap(scratch))])
					continue
				}
				row, err := stream.readWithOptions(w, i, column, column, nil, readOpts)
				if err != nil {
					return nil, false, err
				}
				for _, cell := range row.Cells {
					if cell.Col == column {
						builder = writeColumnCache(builder, i, cell, true)
						break
					}
				}
				clear(scratch[:min(len(row.Cells), cap(scratch))])
			}
			continue
		}
		if cached {
			value := views[0].valueAt(i)
			if pos, found := indices[value]; found {
				items[pos].Count++
				continue
			}
			if len(items) == limit || distinctBytes+int64(len(value))+64 > 32<<20 {
				return items, true, nil
			}
			distinctBytes += int64(len(value)) + 64
			indices[value] = len(items)
			items = append(items, DistinctValue{Value: value, Count: 1})
			continue
		}
		if isExternal {
			rawRow, _, err := stream.readRaw(i)
			if err != nil {
				return nil, false, err
			}
			rawBytes, exists, dense, err := extractDenseSingleCol(rawRow, column)
			if err != nil {
				return nil, false, err
			}
			if dense {
				if builder != nil && exists {
					builder = writeColumnCacheBytes(builder, i, rawBytes, 2)
				}
				if pos, found := indices[string(rawBytes)]; found {
					items[pos].Count++
					continue
				}
				if len(items) == limit || distinctBytes+int64(len(rawBytes))+64 > 32<<20 {
					return items, true, nil
				}
				value := string(rawBytes)
				distinctBytes += int64(len(value)) + 64
				indices[value] = len(items)
				items = append(items, DistinctValue{Value: value, Count: 1})
				continue
			}
			row, err := w.decodeExternalRow(rawRow, entry.Number, column, column, nil, readOpts)
			if err != nil {
				return nil, false, err
			}
			value := ""
			for _, cell := range row.Cells {
				if cell.Col == column {
					value = filterValue(cell)
					if builder != nil {
						builder = writeColumnCache(builder, i, cell, true)
					}
					break
				}
			}
			clear(scratch[:min(len(row.Cells), cap(scratch))])
			if pos, found := indices[value]; found {
				items[pos].Count++
				continue
			}
			if len(items) == limit || distinctBytes+int64(len(value))+64 > 32<<20 {
				return items, true, nil
			}
			distinctBytes += int64(len(value)) + 64
			indices[value] = len(items)
			items = append(items, DistinctValue{Value: value, Count: 1})
			continue
		}
		row, err := stream.readWithOptions(w, i, column, column, nil, readOpts)
		if err != nil {
			return nil, false, err
		}
		value := ""
		for _, cell := range row.Cells {
			if cell.Col == column {
				value = filterValue(cell)
				if builder != nil {
					builder = writeColumnCache(builder, i, cell, true)
				}
				break
			}
		}
		clear(scratch[:min(len(row.Cells), cap(scratch))])
		if pos, found := indices[value]; found {
			items[pos].Count++
			continue
		}
		if len(items) == limit || distinctBytes+int64(len(value))+64 > 32<<20 {
			return items, true, nil
		}
		distinctBytes += int64(len(value)) + 64
		indices[value] = len(items)
		items = append(items, DistinctValue{Value: value, Count: 1})
	}
	if builder != nil {
		w.cacheColumn(idx, column, builder)
	}
	sort.SliceStable(items, func(i, j int) bool { return strings.ToLower(items[i].Value) < strings.ToLower(items[j].Value) })
	return items, false, nil
}
