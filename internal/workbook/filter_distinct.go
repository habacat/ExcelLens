package workbook

import (
	"context"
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

// DistinctColumnValues reads one source column per indexed row without loading
// the workbook into RAM. A bounded result is intentional for high-cardinality
// columns; callers MUST display Truncated instead of implying completeness.
func (w *Workbook) DistinctColumnValues(idx *SheetIndex, column, headerRow, limit int, cancel <-chan struct{}) ([]DistinctValue, bool, error) {
	return w.SearchColumnValues(idx, column, headerRow, limit, cancel, nil)
}

// SearchColumnValues applies match before the distinct-value and byte limits.
// A successful full pass caches the whole column, never just the matching rows.
func (w *Workbook) SearchColumnValues(idx *SheetIndex, column, headerRow, limit int, cancel <-chan struct{}, match func(string) bool) ([]DistinctValue, bool, error) {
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
	add := func(value string) bool {
		if pos, found := indices[value]; found {
			items[pos].Count++
			return true
		}
		if match != nil && !match(value) {
			return true
		}
		cost := int64(len(value)) + 64
		if len(items) == limit || distinctBytes+cost > 32<<20 {
			return false
		}
		distinctBytes += cost
		indices[value] = len(items)
		items = append(items, DistinctValue{Value: value, Count: 1})
		return true
	}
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
				return nil, false, context.Canceled
			default:
			}
		}
		header := entry.Number <= headerRow
		if header && builder == nil {
			continue
		}
		if cached {
			if !add(views[0].valueAt(i)) {
				return items, true, nil
			}
			continue
		}
		var row RowData
		var err error
		if isExternal {
			rawRow, _, readErr := stream.readRaw(i)
			if readErr != nil {
				return nil, false, readErr
			}
			rawBytes, exists, dense, frameErr := extractDenseSingleCol(rawRow, column)
			if frameErr != nil {
				return nil, false, frameErr
			}
			if dense {
				if builder != nil && exists {
					builder = writeColumnCacheBytes(builder, i, rawBytes, 2)
				}
				if header {
					continue
				}
				// Don't copy repeated values out of the read-ahead block.
				if pos, found := indices[string(rawBytes)]; found {
					items[pos].Count++
					continue
				}
				if !add(string(rawBytes)) {
					return items, true, nil
				}
				continue
			}
			row, err = w.decodeExternalRow(rawRow, entry.Number, column, column, nil, readOpts)
		} else {
			row, err = stream.readWithOptions(w, i, column, column, nil, readOpts)
		}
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
		if !header && !add(value) {
			return items, true, nil
		}
	}
	if builder != nil {
		w.cacheColumn(idx, column, builder)
	}
	sort.SliceStable(items, func(i, j int) bool { return strings.ToLower(items[i].Value) < strings.ToLower(items[j].Value) })
	return items, false, nil
}
