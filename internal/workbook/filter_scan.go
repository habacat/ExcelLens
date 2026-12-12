package workbook

import (
	"context"
	"errors"
	"math/bits"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"time"

	"excellens/internal/formats"
	"excellens/internal/rowindex"
	"excellens/internal/styles"
)

var (
	parallelFilterMinRows = 32768
	fastSTypeBytes        = []byte("s")
)

// filterScanner is shared by the original single-pass filter/sort and durable
// record scans. It owns only scan-local scratch and unpublished column caches.
type filterScanner struct {
	w          *Workbook
	idx        *SheetIndex
	file       *os.File
	stream     indexedStream
	styleTable styles.Table
	isODS      bool
	isExternal bool

	columns   []int
	slots     map[int]int
	colToSlot []int // fast lookup for col < 256 -> slot+1 (0 = unused)
	prepared  []compiledFilterRule
	sortKeys  []SortKey
	sortSlots []int

	ruleSlots       []int
	sortOnlySlots   []int
	slotIsRule      []bool
	slotIsSort      []bool
	slotNeedsFormat []bool

	loans    columnLoans
	views    []*cachedColumn
	builders []*cachedColumn
	parallel bool

	// Full uncached column set (used by scanner.read and non-late-materialized scans).
	missing        map[int]struct{}
	allColFilter   columnFilter
	first          int
	last           int
	allNeedsFormat bool

	// Phase-1 uncached rule columns (when lateMaterialize is active).
	missingRuleMap    map[int]struct{}
	missingRuleFilter columnFilter
	ruleFirst         int
	ruleLast          int
	hasMissingRule    bool

	// Phase-2 uncached sort-only columns (decoded only for matching data rows).
	missingSortOnlyMap    map[int]struct{}
	missingSortOnlyFilter columnFilter
	sortOnlyFirst         int
	sortOnlyLast          int
	hasMissingSortOnly    bool
	sortOnlyNeedsFormat   bool

	// Uncached sort columns (used when dictionaryFilters matches and sortSlots are uncached).
	missingSortMap    map[int]struct{}
	missingSortFilter columnFilter
	sortFirst         int
	sortLast          int
	hasMissingSort    bool
	sortNeedsFormat   bool

	rulesCached     bool
	sortCached      bool
	cached          bool
	lateMaterialize bool
	whole           bool

	// Scan-local per-row buffers.
	cells     []CellData
	decoded   []CellData
	exists    []bool
	hasCell   []bool
	sstIDs    []int
	rawSlices [][]byte
	rawIsText []bool
	dStarts   []int
	dEnds     []int
}

func newFilterScanner(w *Workbook, idx *SheetIndex, rules []FilterRule, keys []SortKey, whole, allowParallel bool) (*filterScanner, error) {
	isODS := idx.ODSRuns() != nil || (w.source != nil && w.source.ods != nil)
	s := &filterScanner{
		w:             w,
		idx:           idx,
		styleTable:    styles.Table{Styles: w.Styles, NumFmts: w.NumFmts},
		isODS:         isODS,
		isExternal:    isExternalRows(idx.XMLPath) && !isODS,
		whole:         whole,
		slots:         make(map[int]int, len(rules)+len(keys)),
		sortKeys:      append([]SortKey(nil), keys...),
		first:         16385,
		ruleFirst:     16385,
		sortOnlyFirst: 16385,
		sortFirst:     16385,
	}
	colSet := make(map[int]struct{}, len(rules)+len(keys))
	ruleColSet := make(map[int]struct{}, len(rules))
	for _, rule := range rules {
		colSet[rule.Column] = struct{}{}
		ruleColSet[rule.Column] = struct{}{}
	}
	for _, key := range keys {
		colSet[key.Column] = struct{}{}
	}
	for column := range colSet {
		s.columns = append(s.columns, column)
	}
	sort.Ints(s.columns)
	maxFastCol := 0
	for slot, column := range s.columns {
		s.slots[column] = slot
		if column < 256 && column > maxFastCol {
			maxFastCol = column
		}
	}
	if maxFastCol > 0 {
		s.colToSlot = make([]int, maxFastCol+1)
		for slot, column := range s.columns {
			if column < 256 {
				s.colToSlot[column] = slot + 1
			}
		}
	}

	nCols := len(s.columns)
	s.slotIsRule = make([]bool, nCols)
	s.slotIsSort = make([]bool, nCols)
	s.slotNeedsFormat = make([]bool, nCols)
	for col := range ruleColSet {
		slot := s.slots[col]
		s.slotIsRule[slot] = true
		s.slotNeedsFormat[slot] = true
	}
	for slot, isRule := range s.slotIsRule {
		if isRule {
			s.ruleSlots = append(s.ruleSlots, slot)
		}
	}
	for _, key := range keys {
		slot := s.slots[key.Column]
		s.sortSlots = append(s.sortSlots, slot)
		s.slotIsSort[slot] = true
		if key.Mode == "text" || key.Mode == "natural" {
			s.slotNeedsFormat[slot] = true
		}
		if !s.slotIsRule[slot] {
			s.sortOnlySlots = append(s.sortOnlySlots, slot)
		}
	}

	s.prepared = make([]compiledFilterRule, 0, len(rules))
	for _, rule := range rules {
		s.prepared = append(s.prepared, compileFilterRule(rule, s.slots[rule.Column]))
	}

	s.views, s.cached, s.loans = w.borrowColumns(idx, s.columns)
	if nCols == 0 {
		s.cached = true
	}
	s.rulesCached = true
	for _, slot := range s.ruleSlots {
		if s.views[slot] == nil {
			s.rulesCached = false
			break
		}
	}
	s.sortCached = true
	for _, slot := range s.sortSlots {
		if s.views[slot] == nil {
			s.sortCached = false
			break
		}
	}

	// Enable two-phase late materialization on large sheets with both filter
	// rules and uncached sort-only columns so non-matching rows never decode
	// sort-only columns and high-cardinality sort columns never thrash caches.
	s.lateMaterialize = len(s.prepared) > 0 && len(s.sortOnlySlots) > 0 && !s.sortCached && idx.RowCount() >= 1024

	s.missing = make(map[int]struct{}, nCols)
	var missingCols, missingRuleCols, missingSortOnlyCols, missingSortCols []int
	for slot, column := range s.columns {
		if s.views[slot] != nil {
			continue
		}
		s.missing[column] = struct{}{}
		missingCols = append(missingCols, column)
		s.first, s.last = min(s.first, column), max(s.last, column)
		if s.slotIsRule[slot] {
			if s.missingRuleMap == nil {
				s.missingRuleMap = make(map[int]struct{}, len(s.ruleSlots))
			}
			s.missingRuleMap[column] = struct{}{}
			missingRuleCols = append(missingRuleCols, column)
			s.ruleFirst, s.ruleLast = min(s.ruleFirst, column), max(s.ruleLast, column)
			s.hasMissingRule = true
		} else if s.slotIsSort[slot] {
			if s.missingSortOnlyMap == nil {
				s.missingSortOnlyMap = make(map[int]struct{}, len(s.sortOnlySlots))
			}
			s.missingSortOnlyMap[column] = struct{}{}
			missingSortOnlyCols = append(missingSortOnlyCols, column)
			s.sortOnlyFirst, s.sortOnlyLast = min(s.sortOnlyFirst, column), max(s.sortOnlyLast, column)
			s.hasMissingSortOnly = true
			if s.slotNeedsFormat[slot] {
				s.sortOnlyNeedsFormat = true
			}
		}
		if s.slotIsSort[slot] {
			if s.missingSortMap == nil {
				s.missingSortMap = make(map[int]struct{}, len(s.sortSlots))
			}
			s.missingSortMap[column] = struct{}{}
			missingSortCols = append(missingSortCols, column)
			s.sortFirst, s.sortLast = min(s.sortFirst, column), max(s.sortLast, column)
			s.hasMissingSort = true
			if s.slotNeedsFormat[slot] {
				s.sortNeedsFormat = true
			}
		}
	}
	if len(missingCols) > 0 {
		s.allColFilter.initFromSlice(missingCols)
	}
	if len(missingRuleCols) > 0 {
		s.missingRuleFilter.initFromSlice(missingRuleCols)
	}
	if len(missingSortOnlyCols) > 0 {
		s.missingSortOnlyFilter.initFromSlice(missingSortOnlyCols)
	}
	if len(missingSortCols) > 0 {
		s.missingSortFilter.initFromSlice(missingSortCols)
	}

	s.parallel = allowParallel && idx.RowCount() >= parallelFilterMinRows && runtime.GOMAXPROCS(0) > 1 &&
		!s.isODS && (!s.rulesCached || (len(rules) == 0 && !s.cached))
	// Decide which missing columns will populate the immutable column cache.
	// During two-phase late materialization, only filter columns are read for
	// every row and eligible for column caching.
	builderCandidates := len(s.missing)
	if s.lateMaterialize {
		builderCandidates = len(missingRuleCols)
	}
	initialBytes := estimatedColumnBytes(idx.RowCount()) * int64(builderCandidates)
	if whole && !s.cached && builderCandidates > 0 && builderCandidates <= 8 && initialBytes <= columnCacheBudget/2 {
		s.builders = make([]*cachedColumn, nCols)
		for slot := range s.builders {
			if s.views[slot] != nil {
				continue
			}
			if s.lateMaterialize && !s.slotIsRule[slot] {
				continue
			}
			if !s.parallel {
				s.builders[slot] = beginColumnCache(idx.RowCount())
			}
			if s.parallel || s.builders[slot] != nil {
				// Cached columns must preserve formatted display for future queries.
				s.slotNeedsFormat[slot] = true
			}
		}
	}
	for slot := range s.columns {
		if s.views[slot] == nil && s.slotNeedsFormat[slot] {
			s.allNeedsFormat = true
			break
		}
	}

	// Pre-evaluate XLSX shared string table once per uncached rule.
	if !s.isExternal && !s.isODS && len(w.Shared) > 0 && s.hasMissingRule {
		if len(w.Shared) <= 65536 || int64(idx.RowCount())*4 >= int64(len(w.Shared)) {
			for i := range s.prepared {
				rule := &s.prepared[i]
				if s.views[rule.slot] != nil {
					continue
				}
				switch rule.Operator {
				case "gt", "gte", "lt", "lte":
					rule.sharedAlwaysFalse = true
				default:
					sm := make([]bool, len(w.Shared))
					for si, str := range w.Shared {
						sm[si] = rule.matches(CellData{Display: str, Raw: str, Type: "s"}, true)
					}
					rule.sharedMatch = sm
					rule.invalidSSTMatch = rule.matches(CellData{Display: "[共享字符串索引无效]", Raw: "[共享字符串索引无效]", Type: "s"}, true)
				}
			}
		}
	}

	if !s.cached {
		s.decoded = make([]CellData, 0, len(s.missing))
		var err error
		s.file, err = os.Open(idx.XMLPath)
		if err != nil {
			s.loans.close()
			return nil, err
		}
	}
	s.stream = indexedStream{f: s.file, idx: idx, sequential: !isODS}
	s.cells = make([]CellData, nCols)
	s.exists = make([]bool, nCols)
	s.hasCell = make([]bool, nCols)
	s.sstIDs = make([]int, nCols)
	s.rawSlices = make([][]byte, nCols)
	s.rawIsText = make([]bool, nCols)
	s.dStarts = make([]int, nCols)
	s.dEnds = make([]int, nCols)
	return s, nil
}

func (s *filterScanner) close() {
	s.loans.close()
	s.loans = nil
	s.views = nil
	s.stream.release()
	if s.file != nil {
		_ = s.file.Close()
		s.file = nil
	}
}

func (s *filterScanner) slotOf(col int) int {
	if col >= 0 && col < len(s.colToSlot) {
		return s.colToSlot[col] - 1
	}
	if slot, ok := s.slots[col]; ok {
		return slot
	}
	return -1
}

func (s *filterScanner) read(position int) error {
	clear(s.exists)
	for slot, view := range s.views {
		if view != nil {
			s.cells[slot], s.exists[slot] = cacheCell(view, position)
		}
	}
	if !s.cached {
		var selected map[int]struct{}
		if s.isODS {
			selected = s.missing
		}
		row, err := s.stream.readWithOptions(s.w, position, s.first, s.last, selected, RowReadOptions{
			FormatValue: s.allNeedsFormat,
			OmitRef:     true,
			colFilter:   &s.allColFilter,
			cellScratch: &s.decoded,
		})
		if err != nil {
			return err
		}
		for _, cell := range row.Cells {
			if slot := s.slotOf(cell.Col); slot >= 0 && s.views[slot] == nil {
				s.cells[slot], s.exists[slot] = cell, true
			}
		}
		clear(s.decoded[:min(len(row.Cells), cap(s.decoded))])
		for slot, builder := range s.builders {
			if builder != nil {
				s.builders[slot] = writeColumnCache(builder, position, s.cells[slot], s.exists[slot])
			}
		}
	}
	return nil
}

// readSortSlots populates only s.sortSlots for a single matching position
// (used when dictionaryFilters locates matches in O(1) bitmask ops).
func (s *filterScanner) readSortSlots(position int) error {
	for _, slot := range s.sortSlots {
		if view := s.views[slot]; view != nil {
			s.cells[slot], s.exists[slot] = cacheCell(view, position)
		} else {
			s.exists[slot] = false
		}
	}
	if !s.hasMissingSort {
		return nil
	}
	var selected map[int]struct{}
	if s.isODS {
		selected = s.missingSortMap
	}
	row, err := s.stream.readWithOptions(s.w, position, s.sortFirst, s.sortLast, selected, RowReadOptions{
		FormatValue: s.sortNeedsFormat,
		OmitRef:     true,
		colFilter:   &s.missingSortFilter,
		cellScratch: &s.decoded,
	})
	if err != nil {
		return err
	}
	for _, cell := range row.Cells {
		if slot := s.slotOf(cell.Col); slot >= 0 && s.views[slot] == nil {
			s.cells[slot], s.exists[slot] = cell, true
		}
	}
	clear(s.decoded[:min(len(row.Cells), cap(s.decoded))])
	return nil
}

func (s *filterScanner) matches() bool {
	for ri := range s.prepared {
		rule := &s.prepared[ri]
		if !rule.matches(s.cells[rule.slot], s.exists[rule.slot]) {
			return false
		}
	}
	return true
}

func (s *filterScanner) publishColumns() {
	if s.whole {
		for slot, builder := range s.builders {
			s.w.cacheColumn(s.idx, s.columns[slot], builder)
		}
	}
}

func (s *filterScanner) scan(ctx context.Context, start, headerRow int, visit func(int, bool) error, recordDone func(int) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	end := s.idx.RowCount()
	filters, err := s.dictionaryFilters(ctx, end-start)
	if err != nil {
		return err
	}
	if len(filters) > 0 {
		needSort := len(s.sortSlots) > 0
		checkHeader := headerRow > 0
		if recordDone == nil {
			pos := start
			for pos < end && checkHeader {
				if (pos-start)&4095 == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				if s.idx.RowAt(pos).Number > headerRow {
					break
				}
				if err := visit(pos, true); err != nil {
					return err
				}
				pos++
			}
			blocks := 0
			for blockStart := pos; blockStart < end; blockStart += 64 {
				if blocks&63 == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				blocks++
				mask := dictionaryBlockMask(filters, blockStart, min(blockStart+64, end))
				if mask == 0 {
					continue
				}
				for mask != 0 {
					bit := bits.TrailingZeros64(mask)
					mask &= mask - 1
					p := blockStart + bit
					if needSort {
						if err := s.readSortSlots(p); err != nil {
							return err
						}
					}
					if err := visit(p, false); err != nil {
						return err
					}
				}
			}
			return ctx.Err()
		}
		for blockStart := start; blockStart < end; blockStart += 64 {
			blockEnd := min(blockStart+64, end)
			mask := dictionaryBlockMask(filters, blockStart, blockEnd)
			for position := blockStart; position < blockEnd; position++ {
				if position&31 == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				header := false
				if checkHeader {
					if s.idx.RowAt(position).Number <= headerRow {
						header = true
					} else {
						checkHeader = false
					}
				}
				matched := mask&1 != 0
				mask >>= 1
				if header || matched {
					if matched && !header && needSort {
						if err := s.readSortSlots(position); err != nil {
							return err
						}
					}
					if err := visit(position, header); err != nil {
						return err
					}
				}
				if err := recordDone(position + 1); err != nil {
					return err
				}
			}
		}
		return ctx.Err()
	}

	ws := newFilterWorkerState(s, s.file, 0, s.builders, nil)
	defer ws.release()
	// Share s.cells / s.exists directly with ws so callers using addFilterSortRecord
	// on scanner observe the populated sort columns without copying.
	ws.cells = s.cells
	ws.exists = s.exists
	needSort := len(s.sortSlots) > 0
	checkHeader := headerRow > 0
	for position := start; position < end; position++ {
		if position&31 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		header := false
		if checkHeader {
			if s.idx.RowAt(position).Number <= headerRow {
				header = true
			} else {
				checkHeader = false
			}
		}
		matched, err := ws.evalRow(position, header, needSort)
		if err != nil {
			return err
		}
		if header || matched {
			if err := visit(position, header); err != nil {
				return err
			}
		}
		if recordDone != nil {
			if err := recordDone(position + 1); err != nil {
				return err
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.publishColumns()
	return nil
}

func filterOrderDirectory(w *Workbook) string {
	root := w.CacheDir
	if root == "" {
		root = CacheRoot()
	}
	return filepath.Join(root, "queries")
}

func addFilterSortRecord(ctx context.Context, sorter *rowindex.RowSorter, scanner *filterScanner, keys []SortKey, scratch []sortValue, position int) error {
	clear(scratch)
	var bytes int64
	for k, slot := range scanner.sortSlots {
		if scanner.exists[slot] {
			scratch[k] = makeSortValue(scanner.cells[slot], keys[k].Mode)
		}
		bytes += rowindex.SortValueBytes(scratch[k])
		if bytes > sorter.MaxRecord() {
			return errors.New("单行排序比较键过长，请减少排序列或缩小范围；此次排序未发布结果")
		}
	}
	return sorter.Add(ctx, position, scratch)
}

func (w *Workbook) filterRowOrder(ctx context.Context, idx *SheetIndex, rules []FilterRule, opts FilterOptions, progress func(int, int)) (*RowOrder, error) {
	keys, err := validatedFilterKeys(idx, rules, opts)
	if err != nil {
		return nil, err
	}
	scanner, err := newFilterScanner(w, idx, rules, keys, true, true)
	if err != nil {
		return nil, err
	}
	defer scanner.close()
	order, err := rowindex.NewRowOrderBuilder(filterOrderDirectory(w), idx.RowCount(), residentOrderRows, nil)
	if err != nil {
		return nil, err
	}
	defer order.Abort()
	var sorter *rowindex.RowSorter
	if len(keys) > 0 {
		sorter, err = rowindex.NewRowSorter(filterOrderDirectory(w), idx.RowCount(), keys, formats.QuerySortMemoryBytes, nil)
		if err != nil {
			return nil, err
		}
		defer sorter.Abort()
	}

	if scanner.parallel {
		if err := w.filterRowOrderParallel(ctx, idx, scanner, keys, opts, order, sorter, progress); err != nil {
			return nil, err
		}
	} else if sorter != nil && scanner.hasMissingSort && !scanner.isODS && runtime.GOMAXPROCS(0) > 1 {
		// Warm dictionary filter + cold sort columns: run 64-bit block mask in
		// sub-millisecond time, then fetch uncached sort keys for matched rows
		// in parallel across dedicated per-worker file handles.
		filters, err := scanner.dictionaryFilters(ctx, idx.RowCount())
		if err != nil {
			return nil, err
		}
		if len(filters) > 0 {
			if err := w.filterDictSortParallel(ctx, idx, scanner, filters, keys, opts, order, sorter, progress); err != nil {
				return nil, err
			}
		} else {
			if err := runSerialFilterScan(ctx, idx, scanner, keys, opts, order, sorter, progress); err != nil {
				return nil, err
			}
		}
	} else {
		if err := runSerialFilterScan(ctx, idx, scanner, keys, opts, order, sorter, progress); err != nil {
			return nil, err
		}
	}

	if sorter != nil {
		var sortBatchBuf [256]int
		sortBatch := sortBatchBuf[:0]
		if err := sorter.Finish(ctx, func(position int) error {
			sortBatch = append(sortBatch, position)
			if len(sortBatch) == len(sortBatchBuf) {
				err := order.AddBatchContext(ctx, sortBatch)
				sortBatch = sortBatch[:0]
				return err
			}
			return nil
		}, opts.Phase); err != nil {
			return nil, err
		}
		if len(sortBatch) > 0 {
			if err := order.AddBatchContext(ctx, sortBatch); err != nil {
				return nil, err
			}
		}
		if opts.Phase != nil {
			opts.Phase("正在建立行号定位", 0, 0)
		}
	}
	return order.Finish(ctx)
}

func runSerialFilterScan(
	ctx context.Context,
	idx *SheetIndex,
	scanner *filterScanner,
	keys []SortKey,
	opts FilterOptions,
	order *rowindex.RowOrderBuilder,
	sorter *rowindex.RowSorter,
	progress func(int, int),
) error {
	total := idx.RowCount()
	filters, err := scanner.dictionaryFilters(ctx, total)
	if err != nil {
		return err
	}
	if len(filters) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		var rowKeys []sortValue
		if sorter != nil {
			rowKeys = make([]sortValue, len(keys))
			defer clear(rowKeys)
		}
		var batchBuf [256]int
		batch := batchBuf[:0]
		flushBatch := func() error {
			if len(batch) == 0 {
				return nil
			}
			err := order.AddBatchContext(ctx, batch)
			batch = batch[:0]
			return err
		}
		pos := 0
		if opts.HeaderRow > 0 {
			for pos < total {
				if pos&4095 == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				if idx.RowAt(pos).Number > opts.HeaderRow {
					break
				}
				batch = append(batch, pos)
				if len(batch) == len(batchBuf) {
					if err := flushBatch(); err != nil {
						return err
					}
				}
				pos++
			}
			if sorter != nil {
				if err := flushBatch(); err != nil {
					return err
				}
			}
		}
		lastReport := time.Now()
		blocks := 0
		for blockStart := pos; blockStart < total; blockStart += 64 {
			if blocks&63 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
				if progress != nil && blocks > 0 && time.Since(lastReport) >= 250*time.Millisecond {
					progress(blockStart, total)
					lastReport = time.Now()
				}
			}
			blocks++
			mask := dictionaryBlockMask(filters, blockStart, min(blockStart+64, total))
			if mask == 0 {
				continue
			}
			if sorter == nil {
				for mask != 0 {
					bit := bits.TrailingZeros64(mask)
					mask &= mask - 1
					batch = append(batch, blockStart+bit)
					if len(batch) == len(batchBuf) {
						if err := flushBatch(); err != nil {
							return err
						}
					}
				}
			} else {
				for mask != 0 {
					bit := bits.TrailingZeros64(mask)
					mask &= mask - 1
					p := blockStart + bit
					if err := scanner.readSortSlots(p); err != nil {
						return err
					}
					if err := addFilterSortRecord(ctx, sorter, scanner, keys, rowKeys, p); err != nil {
						return err
					}
				}
			}
		}
		if err := flushBatch(); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if progress != nil {
			progress(total, total)
		}
		return nil
	}

	rowKeys := make([]sortValue, len(keys))
	var recordDone func(int) error
	if progress != nil {
		lastReport := time.Now()
		recordDone = func(next int) error {
			if next == total || (next-1)&4095 == 0 && time.Since(lastReport) >= 250*time.Millisecond {
				progress(next, total)
				lastReport = time.Now()
			}
			return nil
		}
	}
	err = scanner.scan(ctx, 0, opts.HeaderRow, func(position int, header bool) error {
		if header || sorter == nil {
			return order.Add(ctx, position)
		}
		return addFilterSortRecord(ctx, sorter, scanner, keys, rowKeys, position)
	}, recordDone)
	clear(rowKeys)
	return err
}
