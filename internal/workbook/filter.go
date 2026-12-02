package workbook

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"

	"excellens/internal/excelformula"
	"excellens/internal/formats"
	"excellens/internal/rowindex"
	"excellens/internal/sourceview"
)

type FilterRule = sourceview.FilterRule
type SortKey = sourceview.SortKey

type FilterOptions struct {
	// HeaderRow is a real Excel row number, not an index into the compact
	// row-offset list. Header rows are retained and never tested as data.
	HeaderRow  int
	SortColumn int
	Descending bool
	SortKeys   []SortKey
	// Phase reports sorting/merging after the source scan, without exposing
	// partial row orders. Optional; not part of the saved view description.
	Phase func(stage string, done, total int) `json:"-"`
}

type DistinctValue struct {
	Value string `json:"value"`
	Count int    `json:"count"`
}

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

// FilterSheet evaluates every indexed row while decoding only the columns used
// by the active predicates. The returned values are positions in idx.Rows and
// remain sorted, allowing fast paging and row-address lookup.
func (w *Workbook) FilterSheet(idx *SheetIndex, rules []FilterRule, cancel <-chan struct{}, progress func(done, total int)) ([]int, error) {
	return w.FilterSheetWithOptions(idx, rules, FilterOptions{}, cancel, progress)
}

// compiledFilterRule avoids repeated string folding and O(2500) linear scans
// of the same permitted-values list for every physical worksheet row.
type compiledFilterRule struct {
	FilterRule
	slot              int
	needle            string
	needleBytes       []byte
	query             searchTextQuery
	asciiNeedle       bool
	needDotI          bool
	needKelvin        bool
	allowed           map[string]struct{}
	allowedExact      map[string]struct{} // frequent case-sensitive hit avoids folding allocation
	numericValue      float64
	hasNumeric        bool
	sharedMatch       []bool // pre-evaluated on w.Shared for XLSX value rules
	sharedAlwaysFalse bool   // gt/gte/lt/lte always false on text SST cells
	invalidSSTMatch   bool   // match result for "[共享字符串索引无效]"
}

func compileFilterRule(rule FilterRule, slot int) compiledFilterRule {
	trimmed := strings.TrimSpace(rule.Value)
	needle := strings.ToLower(trimmed)
	q := newSearchTextQuery(needle)
	compiled := compiledFilterRule{
		FilterRule:  rule,
		slot:        slot,
		needle:      needle,
		needleBytes: q.needleBytes,
		query:       q,
		asciiNeedle: q.asciiNeedle,
		needDotI:    q.asciiNeedle && strings.IndexByte(needle, 'i') >= 0,
		needKelvin:  q.asciiNeedle && strings.IndexByte(needle, 'k') >= 0,
	}
	if rule.Operator == "in" {
		compiled.allowed = make(map[string]struct{}, len(rule.Values))
		compiled.allowedExact = make(map[string]struct{}, len(rule.Values))
		for _, value := range rule.Values {
			compiled.allowedExact[value] = struct{}{}
			compiled.allowed[filterFoldKey(value)] = struct{}{}
		}
	}
	if compiled.Operator == "equals" || compiled.Operator == "notEquals" || compiled.Operator == "gt" || compiled.Operator == "gte" || compiled.Operator == "lt" || compiled.Operator == "lte" {
		compiled.numericValue, compiled.hasNumeric = parseFilterNumber(trimmed)
	}
	return compiled
}

func (w *Workbook) FilterSheetWithOptions(idx *SheetIndex, rules []FilterRule, opts FilterOptions, cancel <-chan struct{}, progress func(done, total int)) ([]int, error) {
	ctx := filterCancelContext{Context: context.Background(), cancel: cancel}
	rows, err := w.FilterRowOrder(ctx, idx, rules, opts, progress)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	// Compatibility for existing in-process callers requesting a materialized
	// slice. Production view/export routes retain RowOrder directly.
	positions := make([]int, 0, rows.Len())
	for position := range rows.Iter() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		positions = append(positions, position)
	}
	return positions, nil
}

type filterCancelContext struct {
	context.Context
	cancel <-chan struct{}
}

func (c filterCancelContext) Done() <-chan struct{} { return c.cancel }
func (c filterCancelContext) Err() error {
	select {
	case <-c.cancel:
		return context.Canceled
	default:
		return nil
	}
}

// ValidateFilterSpec checks saved/replayed rules without scanning source rows.
// Execution uses the same validation, so a saved view has no separate DSL.
func ValidateFilterSpec(idx *SheetIndex, rules []FilterRule, opts FilterOptions) error {
	_, err := validatedFilterKeys(idx, rules, opts)
	return err
}

func validatedFilterKeys(idx *SheetIndex, rules []FilterRule, opts FilterOptions) ([]SortKey, error) {
	if len(rules) == 0 && opts.SortColumn == 0 && len(opts.SortKeys) == 0 {
		return nil, errors.New("至少需要一个筛选条件")
	}
	if idx == nil || len(rules) > formats.FilterRuleCount {
		return nil, errors.New("筛选来源无效或超过32个条件")
	}
	if opts.HeaderRow < 0 || opts.HeaderRow > MaxRowsForIndex(idx) || opts.SortColumn < 0 || opts.SortColumn > formats.ExcelColumns {
		return nil, errors.New("筛选表头或排序列无效")
	}
	keys := opts.SortKeys
	if len(keys) == 0 && opts.SortColumn > 0 {
		keys = []SortKey{{Column: opts.SortColumn, Descending: opts.Descending}}
	}
	if len(keys) > formats.SortKeyCount {
		return nil, errors.New("最多允许5个排序条件")
	}
	seenSort := map[int]bool{}
	for _, key := range keys {
		if key.Column < 1 || key.Column > formats.ExcelColumns || seenSort[key.Column] {
			return nil, errors.New("排序列无效或重复")
		}
		if key.Mode != "" && key.Mode != "number" && key.Mode != "text" && key.Mode != "natural" {
			return nil, errors.New("排序方式无效")
		}
		seenSort[key.Column] = true
	}
	for _, rule := range rules {
		if rule.Column < 1 || rule.Column > formats.ExcelColumns {
			return nil, errors.New("筛选列超出范围")
		}
		if !validFilterOperator(rule.Operator) {
			return nil, errors.New("不支持的筛选条件")
		}
		if rule.Operator == "in" && (len(rule.Values) == 0 || len(rule.Values) > formats.FilterSetValues) {
			return nil, errors.New("筛选值清单为空或过长")
		}
		if rule.Operator != "in" && rule.Operator != "blank" && rule.Operator != "notBlank" && strings.TrimSpace(rule.Value) == "" {
			return nil, errors.New("筛选值不能为空")
		}
	}
	return keys, nil
}

func (w *Workbook) FilterRowOrder(ctx context.Context, idx *SheetIndex, rules []FilterRule, opts FilterOptions, progress func(done, total int)) (*RowOrder, error) {
	return w.filterRowOrder(ctx, idx, rules, opts, progress)
}

func hasPercentSuffixFast(s string) bool {
	n := len(s)
	if n == 0 {
		return false
	}
	last := s[n-1]
	if last == '%' {
		return true
	}
	if last > ' ' && last < 0x80 {
		return false
	}
	return strings.HasSuffix(strings.TrimSpace(s), "%")
}

func makeSortValue(cell CellData, mode string) sortValue {
	value := filterValue(cell)
	// Compare saved numeric values, not rounded currency strings or date
	// labels. Explicit text mode sorts exactly what the viewer displays.
	if mode != "text" && mode != "natural" && (cell.Type == "" || cell.Type == "n") && cell.Raw != "" {
		value = cell.Raw
	}
	var n float64
	var numeric bool
	var isPercent bool
	if mode != "text" && mode != "natural" && (mode != "" || !isTextCell(cell)) {
		n, numeric = parseFilterNumber(value)
		if numeric && hasPercentSuffixFast(value) {
			n /= 100
			isPercent = true
		}
	}
	key := sortValue{Text: value, Number: n, IsNumber: numeric, IsPercent: isPercent}
	if !numeric && value != "" {
		key.Folded = strings.ToLower(value)
	}
	return key
}

// filterFoldKey is canonically equivalent to strings.EqualFold, not merely
// ToLower. Unicode simple-fold groups include U+017F (long s) and the Kelvin
// sign; dropping that distinction would make optimized filters incorrect.
func filterFoldKey(s string) string {
	return excelformula.FoldString(s)
}

func isTextCell(cell CellData) bool {
	switch cell.Type {
	case "s", "str", "inlineStr":
		return true
	}
	return false
}

func equalFoldLowerStr(value, lowerNeedle string, ascii, needDotI, needKelvin bool) bool {
	if !ascii {
		return strings.ToLower(value) == lowerNeedle
	}
	if len(value) < len(lowerNeedle) {
		return false
	}
	if len(value) == len(lowerNeedle) {
		return matchFoldASCIIStr(value, lowerNeedle)
	}
	if !needDotI && !needKelvin {
		return false
	}
	if (needDotI && strings.Contains(value, "\xc4\xb0")) || (needKelvin && strings.Contains(value, "\xe2\x84\xaa")) {
		return strings.ToLower(value) == lowerNeedle
	}
	return false
}

func equalFoldLowerBytes(value, lowerNeedle []byte, lowerStr string, ascii, needDotI, needKelvin bool) bool {
	if !ascii {
		return strings.ToLower(string(value)) == lowerStr
	}
	if len(value) < len(lowerNeedle) {
		return false
	}
	if len(value) == len(lowerNeedle) {
		return matchFoldASCIIBytes(value, lowerNeedle)
	}
	if !needDotI && !needKelvin {
		return false
	}
	if (needDotI && bytes.Contains(value, utf8DotI)) || (needKelvin && bytes.Contains(value, utf8Kelvin)) {
		return strings.ToLower(string(value)) == lowerStr
	}
	return false
}

func hasPrefixFoldLowerStr(value, lowerNeedle string, ascii, needDotI, needKelvin bool) bool {
	if !ascii {
		return strings.HasPrefix(strings.ToLower(value), lowerNeedle)
	}
	n := len(lowerNeedle)
	if n == 0 {
		return true
	}
	if len(value) < n {
		return false
	}
	if matchFoldASCIIStr(value[:n], lowerNeedle) {
		return true
	}
	if !needDotI && !needKelvin {
		return false
	}
	w := min(len(value), n*3)
	sub := value[:w]
	if (needDotI && strings.Contains(sub, "\xc4\xb0")) || (needKelvin && strings.Contains(sub, "\xe2\x84\xaa")) {
		return strings.HasPrefix(strings.ToLower(value), lowerNeedle)
	}
	return false
}

func hasPrefixFoldLowerBytes(value, lowerNeedle []byte, lowerStr string, ascii, needDotI, needKelvin bool) bool {
	if !ascii {
		return strings.HasPrefix(strings.ToLower(string(value)), lowerStr)
	}
	n := len(lowerNeedle)
	if n == 0 {
		return true
	}
	if len(value) < n {
		return false
	}
	if matchFoldASCIIBytes(value[:n], lowerNeedle) {
		return true
	}
	if !needDotI && !needKelvin {
		return false
	}
	w := min(len(value), n*3)
	sub := value[:w]
	if (needDotI && bytes.Contains(sub, utf8DotI)) || (needKelvin && bytes.Contains(sub, utf8Kelvin)) {
		return strings.HasPrefix(strings.ToLower(string(value)), lowerStr)
	}
	return false
}

func hasSuffixFoldLowerStr(value, lowerNeedle string, ascii, needDotI, needKelvin bool) bool {
	if !ascii {
		return strings.HasSuffix(strings.ToLower(value), lowerNeedle)
	}
	n := len(lowerNeedle)
	if n == 0 {
		return true
	}
	if len(value) < n {
		return false
	}
	if matchFoldASCIIStr(value[len(value)-n:], lowerNeedle) {
		return true
	}
	if !needDotI && !needKelvin {
		return false
	}
	start := max(0, len(value)-n*3)
	sub := value[start:]
	if (needDotI && strings.Contains(sub, "\xc4\xb0")) || (needKelvin && strings.Contains(sub, "\xe2\x84\xaa")) {
		return strings.HasSuffix(strings.ToLower(value), lowerNeedle)
	}
	return false
}

func hasSuffixFoldLowerBytes(value, lowerNeedle []byte, lowerStr string, ascii, needDotI, needKelvin bool) bool {
	if !ascii {
		return strings.HasSuffix(strings.ToLower(string(value)), lowerStr)
	}
	n := len(lowerNeedle)
	if n == 0 {
		return true
	}
	if len(value) < n {
		return false
	}
	if matchFoldASCIIBytes(value[len(value)-n:], lowerNeedle) {
		return true
	}
	if !needDotI && !needKelvin {
		return false
	}
	start := max(0, len(value)-n*3)
	sub := value[start:]
	if (needDotI && bytes.Contains(sub, utf8DotI)) || (needKelvin && bytes.Contains(sub, utf8Kelvin)) {
		return strings.HasSuffix(strings.ToLower(string(value)), lowerStr)
	}
	return false
}

func matchInFoldStr(value string, allowedExact, allowed map[string]struct{}) bool {
	if _, ok := allowedExact[value]; ok {
		return true
	}
	if len(value) <= 128 {
		var up [128]byte
		ascii := true
		for i := 0; i < len(value); i++ {
			c := value[i]
			if c >= 0x80 {
				ascii = false
				break
			}
			if c >= 'a' && c <= 'z' {
				c -= 'a' - 'A'
			}
			up[i] = c
		}
		if ascii {
			_, ok := allowed[string(up[:len(value)])]
			return ok
		}
	}
	_, ok := allowed[filterFoldKey(value)]
	return ok
}

func matchInFoldBytes(value []byte, allowedExact, allowed map[string]struct{}) bool {
	if _, ok := allowedExact[string(value)]; ok {
		return true
	}
	if len(value) <= 128 {
		var up [128]byte
		ascii := true
		for i := 0; i < len(value); i++ {
			c := value[i]
			if c >= 0x80 {
				ascii = false
				break
			}
			if c >= 'a' && c <= 'z' {
				c -= 'a' - 'A'
			}
			up[i] = c
		}
		if ascii {
			_, ok := allowed[string(up[:len(value)])]
			return ok
		}
	}
	_, ok := allowed[filterFoldKey(string(value))]
	return ok
}

func isBlankStr(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x80 {
			return strings.TrimSpace(s) == ""
		}
		if c != ' ' && c != '\t' && c != '\n' && c != '\r' && c != '\v' && c != '\f' {
			return false
		}
	}
	return true
}

func isBlankBytes(b []byte) bool {
	for i := 0; i < len(b); i++ {
		c := b[i]
		if c >= 0x80 {
			return len(bytes.TrimSpace(b)) == 0
		}
		if c != ' ' && c != '\t' && c != '\n' && c != '\r' && c != '\v' && c != '\f' {
			return false
		}
	}
	return true
}

func matchCompiledFilter(cell CellData, exists bool, rule compiledFilterRule) bool {
	value := ""
	if exists {
		value = filterValue(cell)
	}
	switch rule.Operator {
	case "in":
		return matchInFoldStr(value, rule.allowedExact, rule.allowed)
	case "blank":
		return !exists || isBlankStr(value)
	case "notBlank":
		return exists && !isBlankStr(value)
	case "contains":
		return rule.query.contains(value)
	case "notContains":
		return !rule.query.contains(value)
	case "startsWith":
		return hasPrefixFoldLowerStr(value, rule.needle, rule.asciiNeedle, rule.needDotI, rule.needKelvin)
	case "endsWith":
		return hasSuffixFoldLowerStr(value, rule.needle, rule.asciiNeedle, rule.needDotI, rule.needKelvin)
	case "equals", "notEquals", "gt", "gte", "lt", "lte":
		var left float64
		var numeric bool
		if rule.hasNumeric && !isTextCell(cell) {
			left, numeric = parseFilterNumber(value)
		}
		if rule.Operator == "equals" || rule.Operator == "notEquals" {
			var equal bool
			if numeric {
				equal = compareFilterNumeric(value, rule.Value, left, rule.numericValue) == 0
			} else {
				equal = equalFoldLowerStr(value, rule.needle, rule.asciiNeedle, rule.needDotI, rule.needKelvin)
			}
			if rule.Operator == "equals" {
				return equal
			}
			return !equal
		}
		if !numeric {
			return false
		}
		cmp := compareFilterNumeric(value, rule.Value, left, rule.numericValue)
		switch rule.Operator {
		case "gt":
			return cmp > 0
		case "gte":
			return cmp >= 0
		case "lt":
			return cmp < 0
		default:
			return cmp <= 0
		}
	}
	return false
}

// matchCompiledFilterBytes evaluates a compiled filter rule directly on borrowed
// display bytes without heap allocations for text and plain-ASCII numeric cells.
func matchCompiledFilterBytes(raw []byte, isText, exists bool, rule compiledFilterRule) bool {
	if !exists {
		raw = nil
	}
	switch rule.Operator {
	case "in":
		return matchInFoldBytes(raw, rule.allowedExact, rule.allowed)
	case "blank":
		return !exists || isBlankBytes(raw)
	case "notBlank":
		return exists && !isBlankBytes(raw)
	case "contains":
		return rule.query.containsBytes(raw)
	case "notContains":
		return !rule.query.containsBytes(raw)
	case "startsWith":
		return hasPrefixFoldLowerBytes(raw, rule.needleBytes, rule.needle, rule.asciiNeedle, rule.needDotI, rule.needKelvin)
	case "endsWith":
		return hasSuffixFoldLowerBytes(raw, rule.needleBytes, rule.needle, rule.asciiNeedle, rule.needDotI, rule.needKelvin)
	case "equals", "notEquals", "gt", "gte", "lt", "lte":
		var left float64
		var numeric bool
		if rule.hasNumeric && !isText {
			left, numeric = parseFilterNumberBytes(raw)
		}
		if rule.Operator == "equals" || rule.Operator == "notEquals" {
			var equal bool
			if numeric {
				if left != rule.numericValue {
					equal = false
				} else {
					equal = compareFilterNumeric(string(raw), rule.Value, left, rule.numericValue) == 0
				}
			} else {
				equal = equalFoldLowerBytes(raw, rule.needleBytes, rule.needle, rule.asciiNeedle, rule.needDotI, rule.needKelvin)
			}
			if rule.Operator == "equals" {
				return equal
			}
			return !equal
		}
		if !numeric {
			return false
		}
		var cmp int
		if left < rule.numericValue {
			cmp = -1
		} else if left > rule.numericValue {
			cmp = 1
		} else {
			cmp = compareFilterNumeric(string(raw), rule.Value, left, rule.numericValue)
		}
		switch rule.Operator {
		case "gt":
			return cmp > 0
		case "gte":
			return cmp >= 0
		case "lt":
			return cmp < 0
		default:
			return cmp <= 0
		}
	}
	return false
}

// Numeric float64 comparisons are fast for ordinary Excel numbers. For
// identifiers or decimals beyond float64's exact integer range, a tie must
// be broken using exact base-10 arithmetic, not rounded binary floats.
// It only takes the slower branch when rounded float64 values are identical.
func compareFilterNumeric(a, b string, af, bf float64) int {
	if af < bf {
		return -1
	}
	if af > bf {
		return 1
	}
	if a == b {
		return 0
	}
	ar, aok := rowindex.ExactNumericRat(a)
	br, bok := rowindex.ExactNumericRat(b)
	if aok && bok {
		return ar.Cmp(br)
	}
	return 0 // same representable number, e.g. rounding in formatting
}

func validFilterOperator(operator string) bool {
	switch operator {
	case "contains", "notContains", "equals", "notEquals", "startsWith", "endsWith", "gt", "gte", "lt", "lte", "blank", "notBlank", "in":
		return true
	default:
		return false
	}
}

func matchFilter(cell CellData, exists bool, rule FilterRule) bool {
	return matchCompiledFilter(cell, exists, compileFilterRule(rule, 0))
}

func filterValue(cell CellData) string {
	if cell.Display != "" {
		return cell.Display
	}
	return cell.Raw
}

func isPlainASCIINumber(s string) bool {
	n := len(s)
	if n == 0 {
		return false
	}
	i := 0
	if s[0] == '+' || s[0] == '-' {
		i = 1
	}
	if i >= n {
		return false
	}
	digits := 0
	for i < n && s[i] >= '0' && s[i] <= '9' {
		digits++
		i++
	}
	if i < n && s[i] == '.' {
		i++
		for i < n && s[i] >= '0' && s[i] <= '9' {
			digits++
			i++
		}
	}
	if digits == 0 {
		return false
	}
	if i == n {
		return true
	}
	if s[i] == 'e' || s[i] == 'E' {
		i++
		if i < n && (s[i] == '+' || s[i] == '-') {
			i++
		}
		expDigits := 0
		for i < n && s[i] >= '0' && s[i] <= '9' {
			expDigits++
			i++
		}
		return expDigits > 0 && i == n
	}
	return false
}

func isPlainASCIINumberBytes(b []byte) bool {
	n := len(b)
	if n == 0 {
		return false
	}
	i := 0
	if b[0] == '+' || b[0] == '-' {
		i = 1
	}
	if i >= n {
		return false
	}
	digits := 0
	for i < n && b[i] >= '0' && b[i] <= '9' {
		digits++
		i++
	}
	if i < n && b[i] == '.' {
		i++
		for i < n && b[i] >= '0' && b[i] <= '9' {
			digits++
			i++
		}
	}
	if digits == 0 {
		return false
	}
	if i == n {
		return true
	}
	if b[i] == 'e' || b[i] == 'E' {
		i++
		if i < n && (b[i] == '+' || b[i] == '-') {
			i++
		}
		expDigits := 0
		for i < n && b[i] >= '0' && b[i] <= '9' {
			expDigits++
			i++
		}
		return expDigits > 0 && i == n
	}
	return false
}

// parseFilterNumber accepts common Excel display forms (thousands separators,
// currency suffixes, percentages and accounting-style negative numbers).
// Percentages are compared in their displayed percentage units, so 12.5%
// compares equal to an entered filter value of 12.5% or 12.5.
func parseFilterNumber(value string) (float64, bool) {
	start, end := 0, len(value)
	for start < end && (value[start] == ' ' || value[start] == '\t' || value[start] == '\n' || value[start] == '\r' || value[start] == '\v' || value[start] == '\f') {
		start++
	}
	for end > start && (value[end-1] == ' ' || value[end-1] == '\t' || value[end-1] == '\n' || value[end-1] == '\r' || value[end-1] == '\v' || value[end-1] == '\f') {
		end--
	}
	if start >= end {
		return 0, false
	}
	s := value[start:end]
	if isPlainASCIINumber(s) {
		n, err := strconv.ParseFloat(s, 64)
		if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
			return 0, false
		}
		return n, true
	}
	hasDigit := false
	hasNonASCII := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= '0' && c <= '9' {
			hasDigit = true
		} else if c >= 0x80 {
			hasNonASCII = true
		}
	}
	if !hasDigit {
		return 0, false
	}
	if hasNonASCII {
		s = strings.TrimSpace(value)
		if s == "" {
			return 0, false
		}
	}
	negative := false
	if len(s) >= 2 && s[0] == '(' && s[len(s)-1] == ')' {
		negative = true
		s = strings.TrimSpace(s[1 : len(s)-1])
	}
	if strings.IndexByte(s, ',') >= 0 {
		s = strings.ReplaceAll(s, ",", "")
	}
	if strings.IndexByte(s, '$') >= 0 {
		s = strings.ReplaceAll(s, "$", "")
	}
	if hasNonASCII {
		s = strings.ReplaceAll(s, "￥", "")
		s = strings.ReplaceAll(s, "¥", "")
		s = strings.ReplaceAll(s, "元", "")
		s = strings.ReplaceAll(s, "人民币", "")
	}
	s = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(s), "%"))
	n, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
		return 0, false
	}
	if negative {
		n = -n
	}
	return n, true
}

func parseFilterNumberBytes(raw []byte) (float64, bool) {
	start, end := 0, len(raw)
	for start < end && (raw[start] == ' ' || raw[start] == '\t' || raw[start] == '\n' || raw[start] == '\r' || raw[start] == '\v' || raw[start] == '\f') {
		start++
	}
	for end > start && (raw[end-1] == ' ' || raw[end-1] == '\t' || raw[end-1] == '\n' || raw[end-1] == '\r' || raw[end-1] == '\v' || raw[end-1] == '\f') {
		end--
	}
	if start >= end {
		return 0, false
	}
	s := raw[start:end]
	if isPlainASCIINumberBytes(s) {
		n, err := strconv.ParseFloat(string(s), 64)
		if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
			return 0, false
		}
		return n, true
	}
	hasDigit := false
	for i := 0; i < len(s); i++ {
		if s[i] >= '0' && s[i] <= '9' {
			hasDigit = true
			break
		}
	}
	if !hasDigit {
		return 0, false
	}
	return parseFilterNumber(string(raw))
}
