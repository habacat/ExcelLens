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
	return s.readRawOffset(s.idx.RowAt(row))
}

// Search already has the index entry for overlap and source-order checks.
// Keep the same size, file-bound and short-read checks for both callers.
func (s *indexedStream) readRawOffset(off RowOffset) ([]byte, RowOffset, error) {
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
	items, truncated, err := w.SearchColumnValues(idx, column, headerRow, limit, cancel, nil)
	if err == nil && !truncated {
		// Only the in-process API promises a sorted list. The dropdown sorts
		// once using the interface locale, including numeric collation.
		type keyedValue struct {
			item  DistinctValue
			lower string
		}
		keys := make([]keyedValue, len(items))
		for i, item := range items {
			keys[i] = keyedValue{item, strings.ToLower(item.Value)}
		}
		sort.SliceStable(keys, func(i, j int) bool { return keys[i].lower < keys[j].lower })
		for i, k := range keys {
			items[i] = k.item
		}
	}
	return items, truncated, err
}

// SearchColumnValues applies match before the distinct-value and byte limits.
// A successful full pass caches the whole column, never just the matching rows.
func (w *Workbook) SearchColumnValues(idx *SheetIndex, column, headerRow, limit int, cancel <-chan struct{}, match func(string) bool) ([]DistinctValue, bool, error) {
	if column < 1 || column > formats.ExcelColumns || headerRow < 0 || headerRow > MaxRowsForIndex(idx) || limit < 1 || limit > 10000 {
		return nil, false, errors.New("invalid distinct values request")
	}
	firstData := idx.FindRowOffset(headerRow + 1)
	views, cached, loans := w.borrowColumns(idx, []int{column})
	defer loans.close()
	if cached {
		v := views[0]
		if v.frequencies != nil && len(v.frequencies) <= limit && v.frequencyStart == firstData {
			return v.distinctFromCounts(cancel, match)
		}
	}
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
	var indices map[string]int
	// Dictionary codes are already unique. Build the string lookup only if
	// a high-cardinality or oversized column needs to fall back to flat rows.
	ensureIndex := func() {
		if indices == nil {
			indices = make(map[string]int, max(64, len(items)))
			for pos, item := range items {
				indices[item.Value] = pos
			}
		}
	}
	var distinctBytes int64
	addUnique := func(value, id string) bool {
		if match != nil && !match(value) {
			return true
		}
		cost := int64(len(value)) + 64
		if len(items) == limit || distinctBytes+cost > formats.FilterOptionBytes {
			return false
		}
		distinctBytes += cost
		if indices != nil {
			indices[value] = len(items)
		}
		if id == "" {
			id = filterValueID(value)
		}
		items = append(items, DistinctValue{Value: value, Count: 1, ValueID: id})
		return true
	}
	addFlat := func(value string) bool {
		ensureIndex()
		if pos, found := indices[value]; found {
			items[pos].Count++
			return true
		}
		return addUnique(value, "")
	}
	// A dictionary code has one immutable display string. Memoize both
	// matches and misses without growing a second unbounded set of strings.
	// A growing cold column can switch to flat storage mid-scan.
	type decision struct {
		slot  int32  // 0 unknown, -1 rejected, otherwise item index + 1
		order uint32 // position in the full suffix, including filtered-out values
	}
	var decisions []decision
	var frequencies []codeFrequency
	recordAll := !cached && match != nil
	addCode := func(v *cachedColumn, row int) bool {
		code := int(v.codes[row])
		if code >= len(decisions) {
			decisions = append(decisions, make([]decision, max(code+1, len(v.dictionary))-len(decisions))...)
		}
		memo := &decisions[code]
		if recordAll {
			if memo.slot == 0 {
				memo.order = uint32(len(frequencies))
				frequencies = append(frequencies, codeFrequency{code: uint32(code)})
			}
			frequencies[memo.order].count++
		}
		switch slot := memo.slot; {
		case slot < 0:
			return true
		case slot > 0:
			items[slot-1].Count++
			return true
		}
		before := len(items)
		var id string
		if v.optionIDs != nil {
			id = v.optionIDs[code]
		}
		if !addUnique(v.dictionary[code], id) {
			return false
		}
		if len(items) == before {
			memo.slot = -1
		} else {
			memo.slot = int32(len(items))
		}
		return true
	}
	if cached {
		// A validated index is ordered by source row. Locate the first data
		// row once and scan the compact codes without decoding row offsets.
		v := views[0]
		start := firstData
		for i := start; i < v.length(); i++ {
			if (i-start)&255 == 0 {
				select {
				case <-cancel:
					return nil, false, context.Canceled
				default:
				}
			}
			if v.codes != nil {
				if !addCode(v, i) {
					return items, true, nil
				}
			} else if !addFlat(v.values[i]) {
				return items, true, nil
			}
		}
		return items, false, nil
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
		if i&31 == 0 {
			select {
			case <-cancel:
				return nil, false, context.Canceled
			default:
			}
		}
		header := i < firstData
		if header && builder == nil {
			continue
		}
		var row RowData
		var err error
		if isExternal {
			rawRow, entry, readErr := stream.readRaw(i)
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
				if builder != nil && builder.codes != nil {
					if !addCode(builder, i) {
						return items, true, nil
					}
					continue
				}
				// Don't copy repeated values out of the read-ahead block.
				ensureIndex()
				if pos, found := indices[string(rawBytes)]; found {
					items[pos].Count++
					continue
				}
				if !addUnique(string(rawBytes), "") {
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
		if header {
			continue
		}
		if builder != nil && builder.codes != nil {
			if !addCode(builder, i) {
				return items, true, nil
			}
		} else if !addFlat(value) {
			return items, true, nil
		}
	}
	if builder != nil {
		// Reuse IDs only for values actually read into this menu. Incomplete
		// scans never publish a column and flat columns never retain a key map.
		if builder.codes != nil {
			if match == nil {
				frequencies = make([]codeFrequency, len(items))
			}
			var allBytes int64
			for code, memo := range decisions {
				slot := memo.slot
				if slot != 0 {
					allBytes += int64(len(builder.dictionary[code])) + 64
				}
				if match == nil && slot > 0 {
					frequencies[slot-1] = codeFrequency{uint32(code), uint32(items[slot-1].Count)}
				}
				if slot <= 0 || items[slot-1].ValueID == "" {
					continue
				}
				if builder.optionIDs == nil {
					builder.optionIDs = make([]string, len(builder.dictionary))
					builder.bytes += int64(len(builder.dictionary)) * 16
				}
				builder.optionIDs[code] = items[slot-1].ValueID
				builder.bytes += int64(len(builder.optionIDs[code]) + 16)
			}
			// Only use full counts when the complete suffix is within both
			// limits. Partial menus must retain counts at the truncation point.
			if allBytes <= formats.FilterOptionBytes {
				builder.frequencyStart = firstData
				builder.frequencies = frequencies
				builder.bytes += int64(cap(frequencies)) * 8
			}
		}
		w.cacheColumn(idx, column, builder)
	}
	return items, false, nil
}

// Both fields fit uint32: even external sources have at most 10^9 rows.
type codeFrequency struct{ code, count uint32 }

func (v *cachedColumn) distinctFromCounts(cancel <-chan struct{}, match func(string) bool) ([]DistinctValue, bool, error) {
	n := len(v.frequencies)
	if match != nil {
		n = min(n, 64)
	}
	items := make([]DistinctValue, 0, n)
	for _, entry := range v.frequencies {
		select {
		case <-cancel:
			return nil, false, context.Canceled
		default:
		}
		value := v.dictionary[entry.code]
		if match != nil && !match(value) {
			continue
		}
		var id string
		if v.optionIDs != nil {
			id = v.optionIDs[entry.code]
		}
		if id == "" {
			id = filterValueID(value)
		}
		items = append(items, DistinctValue{Value: value, Count: int(entry.count), ValueID: id})
	}
	return items, false, nil
}
