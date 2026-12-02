package workbook

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"sync"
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

	s.views, s.cached = w.cachedColumns(idx, s.columns)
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
						sm[si] = matchCompiledFilter(CellData{Display: str, Raw: str, Type: "s"}, true, *rule)
					}
					rule.sharedMatch = sm
					rule.invalidSSTMatch = matchCompiledFilter(CellData{Display: "[共享字符串索引无效]", Raw: "[共享字符串索引无效]", Type: "s"}, true, *rule)
				}
			}
		}
	}

	if !s.cached {
		s.decoded = make([]CellData, 0, len(s.missing))
		var err error
		s.file, err = os.Open(idx.XMLPath)
		if err != nil {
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
	for _, rule := range s.prepared {
		if !matchCompiledFilter(s.cells[rule.slot], s.exists[rule.slot], rule) {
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

// filterWorkerState holds per-worker scratch used by both serial and parallel
// row evaluation so both paths execute the exact same filter/sort logic.
type filterWorkerState struct {
	s          *filterScanner
	file       *os.File
	stream     indexedStream
	cells      []CellData
	decoded    []CellData
	exists     []bool
	hasCell    []bool
	sstIDs     []int
	rawSlices  [][]byte
	rawIsText  []bool
	slotMatch  []uint8 // 0=undecided, 1=fail, 2=pass (from chunkColumnDict text rule cache)
	dStarts    []int
	dEnds      []int
	builders   []*cachedColumn    // non-nil only on serial scan
	chunkDicts []*chunkColumnDict // non-nil only on parallel scan
}

func newFilterWorkerState(s *filterScanner, f *os.File, maxEnd int64, builders []*cachedColumn, chunkDicts []*chunkColumnDict) *filterWorkerState {
	nCols := len(s.columns)
	ws := &filterWorkerState{
		s:          s,
		file:       f,
		stream:     indexedStream{f: f, idx: s.idx, sequential: !s.isODS, maxEnd: maxEnd},
		cells:      make([]CellData, nCols),
		decoded:    make([]CellData, 0, max(1, len(s.missing))),
		exists:     make([]bool, nCols),
		hasCell:    make([]bool, nCols),
		sstIDs:     make([]int, nCols),
		rawSlices:  make([][]byte, nCols),
		rawIsText:  make([]bool, nCols),
		slotMatch:  make([]uint8, nCols),
		dStarts:    make([]int, nCols),
		dEnds:      make([]int, nCols),
		builders:   builders,
		chunkDicts: chunkDicts,
	}
	return ws
}

func (ws *filterWorkerState) release() {
	ws.stream.release()
}

func (ws *filterWorkerState) hasAnyActiveBuilder() bool {
	for _, b := range ws.builders {
		if b != nil {
			return true
		}
	}
	for _, d := range ws.chunkDicts {
		if d != nil && !d.aborted {
			return true
		}
	}
	return false
}

func (ws *filterWorkerState) recordCellBuilders(pos int) {
	if ws.builders != nil {
		for slot, builder := range ws.builders {
			if builder != nil {
				if ws.exists[slot] && !ws.hasCell[slot] {
					kind := byte(3)
					if ws.rawIsText[slot] {
						kind = 2
					}
					ws.builders[slot] = writeColumnCacheBytes(builder, pos, ws.rawSlices[slot], kind)
				} else {
					ws.builders[slot] = writeColumnCache(builder, pos, ws.cells[slot], ws.exists[slot])
				}
			}
		}
	}
	if ws.chunkDicts != nil {
		for slot, d := range ws.chunkDicts {
			if d == nil || d.aborted {
				continue
			}
			if !ws.exists[slot] {
				if pass, decided := d.writeTextBytesAndMatch(pos, nil, false); decided {
					if pass {
						ws.slotMatch[slot] = 2
					} else {
						ws.slotMatch[slot] = 1
					}
				}
			} else if !ws.hasCell[slot] {
				if ws.rawIsText[slot] {
					if pass, decided := d.writeTextBytesAndMatch(pos, ws.rawSlices[slot], true); decided {
						if pass {
							ws.slotMatch[slot] = 2
						} else {
							ws.slotMatch[slot] = 1
						}
					}
				} else {
					d.writeRawBytes(pos, ws.rawSlices[slot], 3)
				}
			} else if sstID := ws.sstIDs[slot]; sstID >= 0 {
				d.writeSSTCell(pos, sstID, ws.cells[slot].Raw)
			} else {
				d.writeCell(pos, ws.cells[slot], true)
			}
		}
	}
}

// evalRow evaluates one row at position pos using two-phase late materialization
// and zero-alloc byte paths for ELNROW03 dense text and standard XLSX XML rows.
// When matched is true (and !header), ws.cells / ws.exists contain all sortSlots.
func (ws *filterWorkerState) evalRow(pos int, header, needSortKeys bool) (bool, error) {
	s := ws.s
	nCols := len(s.columns)
	for i := 0; i < nCols; i++ {
		ws.exists[i] = false
		ws.hasCell[i] = false
		ws.sstIDs[i] = -1
		ws.slotMatch[i] = 0
	}

	// Fast path when all columns are already cached.
	if s.cached {
		if header {
			return false, nil
		}
		for _, rule := range s.prepared {
			slot := rule.slot
			if !ws.hasCell[slot] {
				ws.cells[slot], ws.exists[slot] = cacheCell(s.views[slot], pos)
				ws.hasCell[slot] = true
			}
			if !matchCompiledFilter(ws.cells[slot], ws.exists[slot], rule) {
				return false, nil
			}
		}
		if needSortKeys {
			for _, slot := range s.sortSlots {
				if !ws.hasCell[slot] {
					ws.cells[slot], ws.exists[slot] = cacheCell(s.views[slot], pos)
					ws.hasCell[slot] = true
				}
			}
		}
		return true, nil
	}

	// Pre-check cached rule columns before touching the row bytes if no column
	// builders need this row (zero I/O decoding on rejected rows!).
	needBuilders := ws.hasAnyActiveBuilder()
	if !header && !needBuilders && len(s.prepared) > 0 {
		for _, rule := range s.prepared {
			view := s.views[rule.slot]
			if view == nil {
				continue
			}
			slot := rule.slot
			if !ws.hasCell[slot] {
				ws.cells[slot], ws.exists[slot] = cacheCell(view, pos)
				ws.hasCell[slot] = true
			}
			if !matchCompiledFilter(ws.cells[slot], ws.exists[slot], rule) {
				return false, nil
			}
		}
	}

	// Header rows without active column builders need no cell reads at all.
	if header && !needBuilders {
		return false, nil
	}

	// ODS always uses the indexed stream decoder.
	if s.isODS {
		return ws.evalGenericRow(pos, header, needSortKeys, nil, RowOffset{})
	}

	rawRow, off, err := ws.stream.readRaw(pos)
	if err != nil {
		return false, err
	}

	if s.isExternal {
		matched, handled, err := ws.evalDenseExternalRow(pos, header, needSortKeys, rawRow)
		if err != nil || handled {
			return matched, err
		}
		return ws.evalGenericRow(pos, header, needSortKeys, rawRow, off)
	}

	matched, handled, err := ws.evalFastXLSXRow(pos, header, needSortKeys, rawRow)
	if err != nil || handled {
		return matched, err
	}
	return ws.evalGenericRow(pos, header, needSortKeys, rawRow, off)
}

func (ws *filterWorkerState) evalDenseExternalRow(pos int, header, needSortKeys bool, data []byte) (matched, handled bool, err error) {
	if len(data) == 0 {
		return false, true, io.ErrUnexpectedEOF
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
			return false, true, errors.New("外部行缓存的整数编码损坏")
		}
		count = v
		p = n
	}
	if count&denseTextRowFlag == 0 {
		return false, false, nil
	}
	cols := count &^ denseTextRowFlag
	if cols == 0 || cols > formats.ExcelColumns {
		return false, true, errors.New("外部行缓存列数损坏")
	}

	s := ws.s
	maxNeeded := s.last
	for col := 1; col <= int(cols); col++ {
		if p >= len(data) {
			return false, true, io.ErrUnexpectedEOF
		}
		var size uint64
		if b := data[p]; b < 0x80 {
			size = uint64(b)
			p++
		} else {
			v, n := binary.Uvarint(data[p:])
			if n <= 0 {
				return false, true, errors.New("外部行缓存的整数编码损坏")
			}
			size = v
			p += n
		}
		if size > maxExternalCell || size > uint64(len(data)-p) {
			return false, true, errors.New("外部行缓存单元格长度损坏")
		}
		if col <= maxNeeded && size > 0 {
			if slot := s.slotOf(col); slot >= 0 && s.views[slot] == nil {
				ws.dStarts[slot] = p
				ws.dEnds[slot] = p + int(size)
				ws.exists[slot] = true
			}
		}
		p += int(size)
	}
	if p != len(data) {
		return false, true, errors.New("外部行缓存存在多余字节")
	}

	// Update column cache builders directly from borrowed bytes (0 allocs for dictionary hits).
	if ws.builders != nil {
		for slot, builder := range ws.builders {
			if builder != nil {
				if ws.exists[slot] {
					ws.builders[slot] = writeColumnCacheBytes(builder, pos, data[ws.dStarts[slot]:ws.dEnds[slot]], 2)
				}
			}
		}
	}
	if ws.chunkDicts != nil {
		for slot, d := range ws.chunkDicts {
			if d != nil && !d.aborted {
				var raw []byte
				ok := ws.exists[slot]
				if ok {
					raw = data[ws.dStarts[slot]:ws.dEnds[slot]]
				}
				if pass, decided := d.writeTextBytesAndMatch(pos, raw, ok); decided {
					if pass {
						ws.slotMatch[slot] = 2
					} else {
						ws.slotMatch[slot] = 1
					}
				}
			}
		}
	}
	if header {
		return false, true, nil
	}

	// Evaluate all filter rules (O(1) chunkDict cache or zero-alloc bytes).
	for _, rule := range s.prepared {
		slot := rule.slot
		if view := s.views[slot]; view != nil {
			if !ws.hasCell[slot] {
				ws.cells[slot], ws.exists[slot] = cacheCell(view, pos)
				ws.hasCell[slot] = true
			}
			if !matchCompiledFilter(ws.cells[slot], ws.exists[slot], rule) {
				return false, true, nil
			}
			continue
		}
		if sm := ws.slotMatch[slot]; sm != 0 {
			if sm == 1 {
				return false, true, nil
			}
			continue
		}
		var raw []byte
		ok := ws.exists[slot]
		if ok {
			raw = data[ws.dStarts[slot]:ws.dEnds[slot]]
		}
		if !matchCompiledFilterBytes(raw, true, ok, rule) {
			return false, true, nil
		}
	}

	// Materialize sort keys ONLY for matched rows.
	if needSortKeys {
		for _, slot := range s.sortSlots {
			if view := s.views[slot]; view != nil {
				if !ws.hasCell[slot] {
					ws.cells[slot], ws.exists[slot] = cacheCell(view, pos)
					ws.hasCell[slot] = true
				}
				continue
			}
			if ws.exists[slot] && !ws.hasCell[slot] {
				val := string(data[ws.dStarts[slot]:ws.dEnds[slot]])
				ws.cells[slot] = CellData{Col: s.columns[slot], Raw: val, Display: val, Type: "inlineStr"}
				ws.hasCell[slot] = true
			}
		}
	}
	return true, true, nil
}

func (ws *filterWorkerState) evalFastXLSXRow(pos int, header, needSortKeys bool, row []byte) (matched, handled bool, err error) {
	s := ws.s
	if len(row) < 5 || row[0] != '<' || row[1] != 'r' || row[2] != 'o' || row[3] != 'w' ||
		(!isXMLSpace(row[4]) && row[4] != '>' && row[4] != '/') {
		return false, false, nil
	}
	var headerEnd int
	var rowStyle int
	var rowDigits []byte
	var rowSelfClosing bool
	if len(row) >= 11 && string(row[:8]) == `<row r="` {
		j := 8
		rn := 0
		for j < len(row) {
			d := row[j]
			if d < '0' || d > '9' {
				break
			}
			rn = rn*10 + int(d-'0')
			if rn > maxExternalRows {
				rn = -1
				break
			}
			j++
		}
		if j > 8 && rn > 0 && j+1 < len(row) && row[j] == '"' && row[j+1] == '>' {
			rowDigits = row[8:j]
			headerEnd = j + 1
		}
	}
	if headerEnd == 0 {
		headerEnd = fastTagEnd(row, 0)
		if headerEnd < 0 {
			return false, false, nil
		}
		headerTag := row[:headerEnd+1]
		rowSelfClosing = isSelfClosingTag(headerTag)
		if bytes.IndexByte(headerTag, 's') >= 0 {
			_, rowStyleAttr := parseRowHeaderAttrs(headerTag)
			rowStyle = resolveRowStyle(rowStyleAttr, len(s.w.Styles))
		}
	}

	phase1Filter := &s.allColFilter
	phase1First, phase1Last := s.first, s.last
	if s.lateMaterialize {
		phase1Filter = &s.missingRuleFilter
		phase1First, phase1Last = s.ruleFirst, s.ruleLast
	}
	var phase1Mask0 uint64
	if phase1Filter.count == 1 {
		if phase1Filter.single > 0 && phase1Filter.single < 64 {
			phase1Mask0 = uint64(1) << uint(phase1Filter.single)
		}
	} else {
		phase1Mask0 = phase1Filter.bits[0]
	}

	if !rowSelfClosing && phase1First <= phase1Last {
		p := headerEnd + 1
		sawClose := false
		for p < len(row) {
			if row[p] != '<' {
				rel := bytes.IndexByte(row[p:], '<')
				if rel < 0 {
					break
				}
				p += rel
			}
			if p+1 >= len(row) {
				return false, false, nil
			}
			nextByte := row[p+1]
			if nextByte == '/' {
				if bytes.HasPrefix(row[p:], fastRowCloseTag) {
					sawClose = true
					p += len(fastRowCloseTag)
					if p < len(row) && bytes.IndexByte(row[p:], '<') >= 0 {
						return false, false, nil
					}
					break
				}
				return false, false, nil
			}
			if nextByte != 'c' || p+2 >= len(row) ||
				(!isXMLSpace(row[p+2]) && row[p+2] != '>' && row[p+2] != '/') {
				return false, false, nil
			}
			var cellType, cellStyle []byte
			var col, end int
			var want, selfClosing, fastTag bool
			if p+8 < len(row) && row[p+2] == ' ' && row[p+3] == 'r' && row[p+4] == '=' && row[p+5] == '"' {
				j := p + 6
				c0 := row[j]
				if c0 >= 'A' && c0 <= 'Z' {
					col = int(c0 - 'A' + 1)
					j++
					if j < len(row) && row[j] >= 'A' && row[j] <= 'Z' {
						col = col*26 + int(row[j]-'A'+1)
						j++
						if j < len(row) && row[j] >= 'A' && row[j] <= 'Z' {
							col = col*26 + int(row[j]-'A'+1)
							j++
						}
					}
					if col <= formats.ExcelColumns {
						refValid := false
						if rdLen := len(rowDigits); rdLen > 0 && j+rdLen+1 < len(row) &&
							string(row[j:j+rdLen]) == string(rowDigits) && row[j+rdLen] == '"' {
							j += rdLen + 1
							refValid = true
						} else {
							rowNum := 0
							digStart := j
							for j < len(row) {
								d := row[j]
								if d < '0' || d > '9' {
									break
								}
								rowNum = rowNum*10 + int(d-'0')
								if rowNum > maxExternalRows {
									rowNum = -1
									break
								}
								j++
							}
							if j > digStart && rowNum > 0 && j+1 < len(row) && row[j] == '"' {
								j++
								refValid = true
							}
						}
						if refValid {
							if col < 64 {
								want = (phase1Mask0 & (uint64(1) << uint(col))) != 0
							} else {
								want = col >= phase1First && col <= phase1Last && phase1Filter.contains(col)
							}
							switch row[j] {
							case '>':
								end = j
								fastTag = true
							case ' ':
								if j+7 <= len(row) && row[j+1] == 't' && row[j+2] == '=' && row[j+3] == '"' && row[j+4] == 's' && row[j+5] == '"' && row[j+6] == '>' {
									end = j + 6
									cellType = fastSTypeBytes
									fastTag = true
								} else if j+15 <= len(row) && row[j+1] == 't' && row[j+2] == '=' && row[j+3] == '"' &&
									string(row[j+4:j+13]) == "inlineStr" && row[j+13] == '"' && row[j+14] == '>' {
									end = j + 14
									cellType = fastInlineStrBytes
									fastTag = true
								} else if j+5 < len(row) && row[j+1] == 's' && row[j+2] == '=' && row[j+3] == '"' {
									sStart := j + 4
									k := sStart
									for k < len(row) && row[k] >= '0' && row[k] <= '9' {
										k++
									}
									if k < len(row) && row[k] == '"' {
										cellStyle = row[sStart:k]
										k++
										if k < len(row) {
											switch row[k] {
											case '>':
												end = k
												fastTag = true
											case ' ':
												if k+7 <= len(row) && row[k+1] == 't' && row[k+2] == '=' && row[k+3] == '"' && row[k+4] == 's' && row[k+5] == '"' && row[k+6] == '>' {
													end = k + 6
													cellType = fastSTypeBytes
													fastTag = true
												} else if k+15 <= len(row) && row[k+1] == 't' && row[k+2] == '=' && row[k+3] == '"' &&
													string(row[k+4:k+13]) == "inlineStr" && row[k+13] == '"' && row[k+14] == '>' {
													end = k + 14
													cellType = fastInlineStrBytes
													fastTag = true
												}
											}
										}
									}
								}
								if !fastTag && !want {
									end = fastTagEnd(row, j)
									if end < 0 {
										return false, false, nil
									}
									selfClosing = isSelfClosingTag(row[p : end+1])
									fastTag = true
								}
							}
						}
					}
				}
			}
			if !fastTag {
				end = fastTagEnd(row, p)
				if end < 0 {
					return false, false, nil
				}
				tag := row[p : end+1]
				var ref []byte
				ref, cellType, cellStyle = xmlCellAttributes(tag)
				if len(ref) == 0 {
					return false, false, nil
				}
				col = parseStrictCellRefColBytes(ref)
				if col == 0 {
					return false, false, nil
				}
				if col < 64 {
					want = (phase1Mask0 & (uint64(1) << uint(col))) != 0
				} else {
					want = col >= phase1First && col <= phase1Last && phase1Filter.contains(col)
				}
				selfClosing = isSelfClosingTag(tag)
			}
			bodyStart := end + 1
			if selfClosing {
				p = bodyStart
				if !want {
					continue
				}
				slot := s.slotOf(col)
				if slot < 0 || s.views[slot] != nil {
					continue
				}
				cStyle := resolveCellStyle(cellStyle, rowStyle)
				typ := internCellType(cellType)
				c := CellData{Col: col, Type: typ, Style: cStyle}
				if typ == "s" {
					c.Raw = "[共享字符串索引无效]"
					c.Display = c.Raw
					ws.sstIDs[slot] = -2
				}
				ws.cells[slot] = c
				ws.exists[slot] = true
				ws.hasCell[slot] = true
				continue
			}

			// Ultra-fast direct path for <c ...><v>...</v></c>.
			if bodyStart+11 <= len(row) && row[bodyStart] == '<' && row[bodyStart+1] == 'v' && row[bodyStart+2] == '>' {
				valStart := bodyStart + 3
				k := valStart
				lim := min(len(row), valStart+32)
				for k < lim && row[k] != '<' {
					k++
				}
				if k == lim && k < len(row) {
					if rel := bytes.IndexByte(row[k:], '<'); rel >= 0 {
						k += rel
					} else {
						k = len(row)
					}
				}
				if k+8 <= len(row) && string(row[k:k+8]) == "</v></c>" {
					rawBytes := row[valStart:k]
					p = k + 8
					if !want {
						continue
					}
					slot := s.slotOf(col)
					if slot < 0 || s.views[slot] != nil {
						continue
					}
					cStyle := resolveCellStyle(cellStyle, rowStyle)
					ws.decodeXLSXValueSlot(slot, col, cellType, cStyle, rawBytes)
					continue
				}
			}

			// Sibling ultra-fast direct path for <c ...><is><t>...</t></is></c>.
			if bodyStart+20 <= len(row) && string(row[bodyStart:bodyStart+7]) == "<is><t>" {
				valStart := bodyStart + 7
				k := valStart
				lim := min(len(row), valStart+32)
				for k < lim && row[k] != '<' {
					k++
				}
				if k == lim && k < len(row) {
					if rel := bytes.IndexByte(row[k:], '<'); rel >= 0 {
						k += rel
					} else {
						k = len(row)
					}
				}
				if k+13 <= len(row) && string(row[k:k+13]) == "</t></is></c>" {
					inner := row[valStart:k]
					p = k + 13
					if !want {
						continue
					}
					slot := s.slotOf(col)
					if slot < 0 || s.views[slot] != nil {
						continue
					}
					cStyle := resolveCellStyle(cellStyle, rowStyle)
					if bytes.Equal(cellType, fastInlineStrBytes) {
						if bytes.IndexByte(inner, '&') < 0 && bytes.IndexByte(inner, '\r') < 0 {
							ws.rawSlices[slot] = inner
							ws.rawIsText[slot] = true
							ws.exists[slot] = true
							ws.hasCell[slot] = false
							continue
						}
						inline := xmlUnescape(inner)
						ws.cells[slot] = CellData{Col: col, Raw: inline, Display: inline, Type: "inlineStr", Style: cStyle}
						ws.exists[slot] = true
						ws.hasCell[slot] = true
						continue
					}
					typ := internCellType(cellType)
					c := CellData{Col: col, Type: typ, Style: cStyle}
					if typ == "s" {
						c.Raw = "[共享字符串索引无效]"
						c.Display = c.Raw
						ws.sstIDs[slot] = -2
					}
					ws.cells[slot] = c
					ws.exists[slot] = true
					ws.hasCell[slot] = true
					continue
				}
			}

			closing := bytes.Index(row[bodyStart:], fastCCloseTag)
			if closing < 0 {
				return false, false, nil
			}
			body := row[bodyStart : bodyStart+closing]
			if hasUnsafeXMLTag(body) {
				return false, false, nil
			}
			p = bodyStart + closing + len(fastCCloseTag)
			if !want {
				continue
			}
			slot := s.slotOf(col)
			if slot < 0 || s.views[slot] != nil {
				continue
			}
			cStyle := resolveCellStyle(cellStyle, rowStyle)
			if bytes.Equal(cellType, fastInlineStrBytes) {
				if len(body) >= len(fastIsTOpen)+len(fastTCloseIsClose) &&
					bytes.HasPrefix(body, fastIsTOpen) && bytes.HasSuffix(body, fastTCloseIsClose) {
					inner := body[len(fastIsTOpen) : len(body)-len(fastTCloseIsClose)]
					if bytes.IndexByte(inner, '<') < 0 && bytes.IndexByte(inner, '&') < 0 && bytes.IndexByte(inner, '\r') < 0 {
						ws.rawSlices[slot] = inner
						ws.rawIsText[slot] = true
						ws.exists[slot] = true
						ws.hasCell[slot] = false
						continue
					}
				}
				inline, ok := inlineStringValue(body)
				if !ok {
					return false, false, nil
				}
				ws.cells[slot] = CellData{Col: col, Raw: inline, Display: inline, Type: "inlineStr", Style: cStyle}
				ws.exists[slot] = true
				ws.hasCell[slot] = true
				continue
			}
			_, rawBytes, hasVal := fastElementBytes(body, fastVTag, fastVCloseTag)
			if hasVal {
				ws.decodeXLSXValueSlot(slot, col, cellType, cStyle, rawBytes)
			} else {
				typ := internCellType(cellType)
				c := CellData{Col: col, Type: typ, Style: cStyle}
				if typ == "s" {
					c.Raw = "[共享字符串索引无效]"
					c.Display = c.Raw
					ws.sstIDs[slot] = -2
				}
				ws.cells[slot] = c
				ws.exists[slot] = true
				ws.hasCell[slot] = true
			}
		}
		if !sawClose {
			return false, false, nil
		}
	} else if rowSelfClosing {
		if headerEnd+1 < len(row) && bytes.IndexByte(row[headerEnd+1:], '<') >= 0 {
			return false, false, nil
		}
	}

	ws.recordCellBuilders(pos)
	if header {
		return false, true, nil
	}

	// Evaluate all filter rules (O(1) SST bitset, O(1) chunkDict cache, zero-alloc bytes, or cell).
	for _, rule := range s.prepared {
		slot := rule.slot
		if view := s.views[slot]; view != nil {
			if !ws.hasCell[slot] {
				ws.cells[slot], ws.exists[slot] = cacheCell(view, pos)
				ws.hasCell[slot] = true
			}
			if !matchCompiledFilter(ws.cells[slot], ws.exists[slot], rule) {
				return false, true, nil
			}
			continue
		}
		if sm := ws.slotMatch[slot]; sm != 0 {
			if sm == 1 {
				return false, true, nil
			}
			continue
		}
		if sstID := ws.sstIDs[slot]; sstID >= 0 {
			if rule.sharedAlwaysFalse {
				return false, true, nil
			}
			if rule.sharedMatch != nil {
				if !rule.sharedMatch[sstID] {
					return false, true, nil
				}
				continue
			}
		} else if sstID == -2 && rule.sharedMatch != nil {
			if !rule.invalidSSTMatch {
				return false, true, nil
			}
			continue
		}
		if ws.exists[slot] && !ws.hasCell[slot] {
			if !matchCompiledFilterBytes(ws.rawSlices[slot], ws.rawIsText[slot], true, rule) {
				return false, true, nil
			}
			continue
		}
		if !matchCompiledFilter(ws.cells[slot], ws.exists[slot], rule) {
			return false, true, nil
		}
	}

	// Phase 2: decode uncached sort-only columns ONLY on matched rows from the
	// already-in-buffer row bytes.
	if needSortKeys {
		if s.lateMaterialize && s.hasMissingSortOnly {
			decodedRow, err := s.w.fastDecodeXMLRowWithOptions(ws.file, s.idx, pos, s.sortOnlyFirst, s.sortOnlyLast, nil, RowReadOptions{
				FormatValue: s.sortOnlyNeedsFormat,
				OmitRef:     true,
				colFilter:   &s.missingSortOnlyFilter,
				cellScratch: &ws.decoded,
			}, row)
			if err != nil {
				return false, true, err
			}
			for _, cell := range decodedRow.Cells {
				if slot := s.slotOf(cell.Col); slot >= 0 && s.views[slot] == nil {
					ws.cells[slot] = cell
					ws.exists[slot] = true
					ws.hasCell[slot] = true
				}
			}
			clear(ws.decoded[:min(len(decodedRow.Cells), cap(ws.decoded))])
		}
		for _, slot := range s.sortSlots {
			if view := s.views[slot]; view != nil {
				if !ws.hasCell[slot] {
					ws.cells[slot], ws.exists[slot] = cacheCell(view, pos)
					ws.hasCell[slot] = true
				}
			} else if ws.exists[slot] && !ws.hasCell[slot] {
				val := string(ws.rawSlices[slot])
				typ := "n"
				if ws.rawIsText[slot] {
					typ = "inlineStr"
				}
				ws.cells[slot] = CellData{Col: s.columns[slot], Raw: val, Display: val, Type: typ}
				ws.hasCell[slot] = true
			}
		}
	}
	return true, true, nil
}

func (ws *filterWorkerState) decodeXLSXValueSlot(slot, col int, cellType []byte, cStyle int, rawBytes []byte) {
	s := ws.s
	if len(cellType) == 1 {
		switch cellType[0] {
		case 's':
			id, ok := parseNonNegativeIntBytes(rawBytes)
			if !ok {
				if n, err := parseNonNegativeInt(xmlUnescape(rawBytes)); err == nil {
					id, ok = n, true
				}
			}
			if ok && id < len(s.w.Shared) {
				str := s.w.Shared[id]
				ws.cells[slot] = CellData{Col: col, Raw: str, Display: str, Type: "s", Style: cStyle}
				ws.exists[slot] = true
				ws.hasCell[slot] = true
				ws.sstIDs[slot] = id
			} else {
				ws.cells[slot] = CellData{Col: col, Raw: "[共享字符串索引无效]", Display: "[共享字符串索引无效]", Type: "s", Style: cStyle}
				ws.exists[slot] = true
				ws.hasCell[slot] = true
				ws.sstIDs[slot] = -2
			}
			return
		case 'b':
			var val string
			if len(rawBytes) == 1 && rawBytes[0] == '1' {
				val = "TRUE"
			} else if len(rawBytes) == 1 && rawBytes[0] == '0' {
				val = "FALSE"
			} else {
				v := xmlUnescape(rawBytes)
				switch v {
				case "1":
					val = "TRUE"
				case "0":
					val = "FALSE"
				default:
					val = v
				}
			}
			ws.cells[slot] = CellData{Col: col, Raw: val, Display: val, Type: "b", Style: cStyle}
			ws.exists[slot] = true
			ws.hasCell[slot] = true
			return
		case 'n':
			ws.decodeXLSXNumericSlot(slot, col, "n", cStyle, rawBytes)
			return
		}
	} else if len(cellType) == 0 {
		ws.decodeXLSXNumericSlot(slot, col, "", cStyle, rawBytes)
		return
	}
	raw := xmlUnescape(rawBytes)
	ws.cells[slot] = CellData{Col: col, Raw: raw, Display: raw, Type: internCellType(cellType), Style: cStyle}
	ws.exists[slot] = true
	ws.hasCell[slot] = true
}

func (ws *filterWorkerState) decodeXLSXNumericSlot(slot, col int, typ string, cStyle int, rawBytes []byte) {
	s := ws.s
	isGeneral := s.styleTable.IsGeneralStyle(cStyle)
	if isGeneral &&
		!isDecimalZeroBytes(rawBytes) &&
		bytes.IndexByte(rawBytes, '&') < 0 && bytes.IndexByte(rawBytes, '\r') < 0 {
		ws.rawSlices[slot] = rawBytes
		ws.rawIsText[slot] = false
		ws.exists[slot] = true
		ws.hasCell[slot] = false
		return
	}
	raw := xmlUnescape(rawBytes)
	display := raw
	if s.slotNeedsFormat[slot] {
		if !isGeneral || styles.IsDecimalZero(raw) {
			display = s.styleTable.FormatNumeric(raw, cStyle, s.w.Date1904)
		}
	}
	ws.cells[slot] = CellData{Col: col, Raw: raw, Display: display, Type: typ, Style: cStyle}
	ws.exists[slot] = true
	ws.hasCell[slot] = true
}

func (ws *filterWorkerState) evalGenericRow(pos int, header, needSortKeys bool, rawRow []byte, off RowOffset) (bool, error) {
	s := ws.s
	for slot := range s.columns {
		if s.views[slot] == nil {
			ws.exists[slot] = false
			ws.hasCell[slot] = false
			ws.sstIDs[slot] = -1
			ws.slotMatch[slot] = 0
		}
	}
	first, last := s.first, s.last
	colFilter := &s.allColFilter
	formatVal := s.allNeedsFormat
	var selected map[int]struct{}
	if s.lateMaterialize {
		first, last = s.ruleFirst, s.ruleLast
		colFilter = &s.missingRuleFilter
		formatVal = true
		if s.isODS {
			selected = s.missingRuleMap
		}
	} else if s.isODS {
		selected = s.missing
	}

	if first <= last {
		opts := RowReadOptions{FormatValue: formatVal, OmitRef: true, colFilter: colFilter, cellScratch: &ws.decoded}
		var row RowData
		var err error
		if s.isODS {
			row, err = ws.stream.readWithOptions(s.w, pos, first, last, selected, opts)
		} else if s.isExternal {
			row, err = s.w.decodeExternalRow(rawRow, off.Number, first, last, nil, opts)
		} else {
			row, err = s.w.readRowFromFileWithOptions(ws.file, s.idx, pos, first, last, nil, opts)
		}
		if err != nil {
			return false, err
		}
		for _, cell := range row.Cells {
			if slot := s.slotOf(cell.Col); slot >= 0 && s.views[slot] == nil {
				ws.cells[slot] = cell
				ws.exists[slot] = true
				ws.hasCell[slot] = true
			}
		}
		clear(ws.decoded[:min(len(row.Cells), cap(ws.decoded))])
	}

	ws.recordCellBuilders(pos)
	if header {
		return false, nil
	}

	for _, rule := range s.prepared {
		slot := rule.slot
		if view := s.views[slot]; view != nil {
			if !ws.hasCell[slot] {
				ws.cells[slot], ws.exists[slot] = cacheCell(view, pos)
				ws.hasCell[slot] = true
			}
		}
		if !matchCompiledFilter(ws.cells[slot], ws.exists[slot], rule) {
			return false, nil
		}
	}

	if needSortKeys {
		if s.lateMaterialize && s.hasMissingSortOnly {
			var sortSel map[int]struct{}
			if s.isODS {
				sortSel = s.missingSortOnlyMap
			}
			opts := RowReadOptions{FormatValue: s.sortOnlyNeedsFormat, OmitRef: true, colFilter: &s.missingSortOnlyFilter, cellScratch: &ws.decoded}
			var row RowData
			var err error
			if s.isODS {
				row, err = ws.stream.readWithOptions(s.w, pos, s.sortOnlyFirst, s.sortOnlyLast, sortSel, opts)
			} else if s.isExternal {
				row, err = s.w.decodeExternalRow(rawRow, off.Number, s.sortOnlyFirst, s.sortOnlyLast, nil, opts)
			} else {
				row, err = s.w.readRowFromFileWithOptions(ws.file, s.idx, pos, s.sortOnlyFirst, s.sortOnlyLast, nil, opts)
			}
			if err != nil {
				return false, err
			}
			for _, cell := range row.Cells {
				if slot := s.slotOf(cell.Col); slot >= 0 && s.views[slot] == nil {
					ws.cells[slot] = cell
					ws.exists[slot] = true
					ws.hasCell[slot] = true
				}
			}
			clear(ws.decoded[:min(len(row.Cells), cap(ws.decoded))])
		}
		for _, slot := range s.sortSlots {
			if view := s.views[slot]; view != nil && !ws.hasCell[slot] {
				ws.cells[slot], ws.exists[slot] = cacheCell(view, pos)
				ws.hasCell[slot] = true
			}
		}
	}
	return true, nil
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
		var mask uint64
		for position := start; position < end; position++ {
			if position&31 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			header := headerRow > 0 && s.idx.RowAt(position).Number <= headerRow
			if (position-start)%64 == 0 {
				mask = dictionaryBlockMask(filters, position, min(position+64, end))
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
			if recordDone != nil {
				if err := recordDone(position + 1); err != nil {
					return err
				}
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return nil
	}

	ws := newFilterWorkerState(s, s.file, 0, s.builders, nil)
	defer ws.release()
	// Share s.cells / s.exists directly with ws so callers using addFilterSortRecord
	// on scanner observe the populated sort columns without copying.
	ws.cells = s.cells
	ws.exists = s.exists
	needSort := len(s.sortSlots) > 0
	for position := start; position < end; position++ {
		if position&31 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		header := headerRow > 0 && s.idx.RowAt(position).Number <= headerRow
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

var (
	parallelDictSortChunkRows        = 4096
	parallelSortChunkByteCapOverride int64 // test hook; 0 uses QuerySortMemoryBytes/(maxInFlight*4)
)

func parallelSortChunkByteBudget(maxInFlight int) int64 {
	if parallelSortChunkByteCapOverride > 0 {
		return parallelSortChunkByteCapOverride
	}
	div := int64(max(1, maxInFlight) * 4)
	return max(int64(256<<10), formats.QuerySortMemoryBytes/div)
}

type filterChunkResult struct {
	chunkID      int
	startPos     int
	endPos       int
	processedEnd int // < endPos if worker hit chunkByteBudget; consumer drains remainder
	headers      []int
	matched      []int
	sortVals     []sortValue // flattened: len == len(matched) * len(keys)
	chunkDicts   []*chunkColumnDict
	err          error
}

func (w *Workbook) filterRowOrderParallel(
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
	workers := min(runtime.GOMAXPROCS(0), 6)
	if workers < 2 {
		workers = 2
	}
	chunkSize := 16384
	if sorter != nil && len(scanner.prepared) == 0 {
		chunkSize = 4096
	} else if total >= 256*1024 {
		chunkSize = 32768
	}
	if total < workers*chunkSize {
		chunkSize = max(4096, (total+workers-1)/workers)
	}
	numChunks := (total + chunkSize - 1) / chunkSize
	if workers > numChunks {
		workers = numChunks
	}
	maxInFlight := min(numChunks, workers*2)
	var chunkByteBudget int64
	if sorter != nil {
		chunkByteBudget = parallelSortChunkByteBudget(maxInFlight)
	}

	// Build low-cardinality dictionary caches ONLY for uncached filter columns
	// (never for high-cardinality sort-only columns).
	var cacheRuleSlots []int
	if total >= 1024 && len(scanner.ruleSlots) > 0 {
		for _, slot := range scanner.ruleSlots {
			if scanner.views[slot] == nil {
				cacheRuleSlots = append(cacheRuleSlots, slot)
			}
		}
		if len(cacheRuleSlots) > 4 || estimatedColumnBytes(total)*int64(len(cacheRuleSlots)) > columnCacheBudget/2 {
			cacheRuleSlots = nil
		}
	}
	// Group compiled rules by slot so each chunkColumnDict evaluates each unique
	// text value once per chunk instead of once per row.
	var slotTextRules [][]compiledFilterRule
	allRuleSlotsInDict := false
	if len(cacheRuleSlots) > 0 {
		slotTextRules = make([][]compiledFilterRule, len(scanner.columns))
		for _, rule := range scanner.prepared {
			slotTextRules[rule.slot] = append(slotTextRules[rule.slot], rule)
		}
		allRuleSlotsInDict = len(cacheRuleSlots) == len(scanner.ruleSlots)
	}
	var allChunkDicts [][]*chunkColumnDict
	cacheTargets := make([]*cachedColumn, len(scanner.columns))
	if len(cacheRuleSlots) > 0 {
		allChunkDicts = make([][]*chunkColumnDict, len(cacheRuleSlots))
		for k := range allChunkDicts {
			allChunkDicts[k] = make([]*chunkColumnDict, numChunks)
			// Workers own disjoint row ranges. Only the final dictionary needs
			// merging; kinds and codes can stay in the eventual cache arrays.
			cacheTargets[cacheRuleSlots[k]] = &cachedColumn{
				codes: make([]uint32, total), kind: make([]byte, total),
				dictionary: []string{""}, bytes: estimatedColumnBytes(total) + 80,
			}
		}
	}

	// Precompute compact column->slot lookup for dense ELNROW03 block walking.
	var uncachedSlotByCol []int8
	var uncachedSlots []int
	if scanner.isExternal && !scanner.cached && scanner.last >= 0 && scanner.last < 256 && len(scanner.columns) <= 127 {
		uncachedSlotByCol = make([]int8, scanner.last+1)
		for i := range uncachedSlotByCol {
			uncachedSlotByCol[i] = -1
		}
		for slot, col := range scanner.columns {
			if scanner.views[slot] == nil {
				uncachedSlotByCol[col] = int8(slot)
				uncachedSlots = append(uncachedSlots, slot)
			}
		}
	}

	workCtx, cancelWork := context.WithCancel(ctx)
	consumerDone := make(chan struct{})
	var (
		errMu          sync.Mutex
		firstWorkerErr error
	)
	recordWorkerErr := func(err error) {
		if err == nil {
			return
		}
		errMu.Lock()
		if firstWorkerErr == nil {
			firstWorkerErr = err
		}
		errMu.Unlock()
	}
	getWorkerErr := func() error {
		errMu.Lock()
		err := firstWorkerErr
		errMu.Unlock()
		return err
	}

	jobs := make(chan int, maxInFlight)
	results := make(chan filterChunkResult, maxInFlight)
	for id := 0; id < maxInFlight; id++ {
		jobs <- id
	}
	nextDispatch := maxInFlight
	if nextDispatch >= numChunks {
		close(jobs)
	}

	kLen := len(keys)
	var maxRecord int64
	if sorter != nil {
		maxRecord = sorter.MaxRecord()
	}

	var wg sync.WaitGroup
	for wIdx := 0; wIdx < workers; wIdx++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			wf, openErr := os.Open(idx.XMLPath)
			if openErr == nil {
				defer func() { _ = wf.Close() }()
			}
			var ws *filterWorkerState
			if openErr == nil {
				ws = newFilterWorkerState(scanner, wf, 0, nil, nil)
				defer ws.release()
			}
			var rowKeys []sortValue
			if kLen > 0 {
				rowKeys = make([]sortValue, kLen)
			}
			for {
				var chunkID int
				var ok bool
				select {
				case <-workCtx.Done():
					return
				case chunkID, ok = <-jobs:
					if !ok {
						return
					}
				}
				cStart := chunkID * chunkSize
				cEnd := min(cStart+chunkSize, total)
				res := filterChunkResult{chunkID: chunkID, startPos: cStart, endPos: cEnd, processedEnd: cEnd}
				if openErr != nil {
					res.err = openErr
					recordWorkerErr(openErr)
					cancelWork()
				} else {
					var shardMaxEnd int64
					if cEnd > cStart {
						lastOff := idx.RowAt(cEnd - 1)
						if lastOff.End > 0 && lastOff.End <= idx.XMLSize {
							shardMaxEnd = lastOff.End
						}
					}
					ws.stream.maxEnd = shardMaxEnd
					var chunkDicts []*chunkColumnDict
					if len(cacheRuleSlots) > 0 {
						chunkDicts = make([]*chunkColumnDict, len(scanner.columns))
						for _, slot := range cacheRuleSlots {
							chunkDicts[slot] = newChunkColumnDict(cStart, cEnd, slotTextRules[slot], cacheTargets[slot])
						}
					}
					ws.chunkDicts = chunkDicts
					clear(ws.slotMatch)

					checkHeader := opts.HeaderRow > 0 && cStart < cEnd && idx.RowAt(cStart).Number <= opts.HeaderRow
					var chunkBytes int64
					maxNeeded := scanner.last

					recordRow := func(pos int, header, matched bool) bool {
						if header {
							if sorter == nil {
								res.matched = append(res.matched, pos)
							} else {
								res.headers = append(res.headers, pos)
							}
							return true
						}
						if !matched {
							return true
						}
						if sorter == nil {
							res.matched = append(res.matched, pos)
							return true
						}
						clear(rowKeys)
						var recBytes int64
						for k, slot := range scanner.sortSlots {
							if ws.exists[slot] {
								rowKeys[k] = makeSortValue(ws.cells[slot], keys[k].Mode)
							}
							recBytes += rowindex.SortValueBytes(rowKeys[k])
							if recBytes > maxRecord {
								err := errors.New("单行排序比较键过长，请减少排序列或缩小范围；此次排序未发布结果")
								res.err = err
								recordWorkerErr(err)
								cancelWork()
								return false
							}
						}
						res.matched = append(res.matched, pos)
						res.sortVals = append(res.sortVals, rowKeys...)
						chunkBytes += recBytes + int64(kLen)*64 + 8
						return true
					}

					if len(uncachedSlotByCol) > 0 {
						// Fast contiguous ELNROW03 dense-row block walk directly inside ws.stream.block.
						slotByCol := uncachedSlotByCol
						dStarts := ws.dStarts
						dEnds := ws.dEnds
						exists := ws.exists
						slotMatch := ws.slotMatch
						var ruleDicts []*chunkColumnDict
						if chunkDicts != nil && len(cacheRuleSlots) > 0 {
							ruleDicts = make([]*chunkColumnDict, len(cacheRuleSlots))
							for k, slot := range cacheRuleSlots {
								ruleDicts[k] = chunkDicts[slot]
							}
						}
						pos := cStart
						for pos < cEnd && res.err == nil {
							if sorter != nil && len(res.matched) > 0 && chunkBytes >= chunkByteBudget {
								res.processedEnd = pos
								break
							}
							if err := workCtx.Err(); err != nil {
								res.err = err
								break
							}
							_, firstOff, err := ws.stream.readRaw(pos)
							if err != nil {
								res.err = err
								recordWorkerErr(err)
								cancelWork()
								break
							}
							block := ws.stream.block
							bStart := ws.stream.start
							bEnd := ws.stream.end
							off := firstOff
							for {
								if sorter != nil && len(res.matched) > 0 && chunkBytes >= chunkByteBudget {
									res.processedEnd = pos
									break
								}
								if (pos-cStart)&127 == 0 {
									if err := workCtx.Err(); err != nil {
										res.err = err
										break
									}
								}
								header := false
								if checkHeader {
									if off.Number <= opts.HeaderRow {
										header = true
									} else {
										checkHeader = false
									}
								}
								data := block[off.Start-bStart : off.End-bStart]
								if len(data) < 3 || data[0] <= 0x80 || data[1] != 0x80 || data[2] != 0x04 {
									ws.stream.lastStart, ws.stream.hasLast = off.Start, true
									matched, err := ws.evalRow(pos, header, kLen > 0)
									if err != nil {
										res.err = err
										recordWorkerErr(err)
										cancelWork()
										break
									}
									if !recordRow(pos, header, matched) {
										break
									}
								} else {
									cols := int(data[0] & 0x7f)
									p := 3
									rem := len(data)
									for _, slot := range uncachedSlots {
										exists[slot] = false
									}
									var frameErr error
									extractEnd := min(cols, maxNeeded)
									for col := 1; col <= extractEnd; col++ {
										if p >= rem {
											frameErr = io.ErrUnexpectedEOF
											break
										}
										var size int
										if b := data[p]; b < 0x80 {
											size = int(b)
											p++
										} else {
											v, n := binary.Uvarint(data[p:])
											if n <= 0 {
												frameErr = errors.New("外部行缓存的整数编码损坏")
												break
											}
											if v > maxExternalCell || v > uint64(rem-p-n) {
												frameErr = errors.New("外部行缓存单元格长度损坏")
												break
											}
											size = int(v)
											p += n
										}
										if size > rem-p {
											frameErr = errors.New("外部行缓存单元格长度损坏")
											break
										}
										if size > 0 {
											if slot := slotByCol[col]; slot >= 0 {
												dStarts[slot] = p
												dEnds[slot] = p + size
												exists[slot] = true
											}
										}
										p += size
									}
									if frameErr == nil {
										for col := extractEnd + 1; col <= cols; col++ {
											if p >= rem {
												frameErr = io.ErrUnexpectedEOF
												break
											}
											var size int
											if b := data[p]; b < 0x80 {
												size = int(b)
												p++
											} else {
												v, n := binary.Uvarint(data[p:])
												if n <= 0 {
													frameErr = errors.New("外部行缓存的整数编码损坏")
													break
												}
												if v > maxExternalCell || v > uint64(rem-p-n) {
													frameErr = errors.New("外部行缓存单元格长度损坏")
													break
												}
												size = int(v)
												p += n
											}
											if size > rem-p {
												frameErr = errors.New("外部行缓存单元格长度损坏")
												break
											}
											p += size
										}
									}
									if frameErr == nil && p != rem {
										frameErr = errors.New("外部行缓存存在多余字节")
									}
									if frameErr != nil {
										res.err = frameErr
										recordWorkerErr(frameErr)
										cancelWork()
										break
									}

									rowMatched := !header
									allDecided := allRuleSlotsInDict && len(ruleDicts) > 0
									if len(ruleDicts) > 0 {
										for k, slot := range cacheRuleSlots {
											d := ruleDicts[k]
											if d == nil || d.aborted {
												slotMatch[slot] = 0
												allDecided = false
												continue
											}
											var raw []byte
											ok := exists[slot]
											if ok {
												raw = data[dStarts[slot]:dEnds[slot]]
											}
											if pass, decided := d.writeTextBytesAndMatch(pos, raw, ok); decided {
												if pass {
													slotMatch[slot] = 2
												} else {
													slotMatch[slot] = 1
													rowMatched = false
												}
											} else {
												slotMatch[slot] = 0
												allDecided = false
											}
										}
									}

									if rowMatched && !allDecided {
										for _, rule := range scanner.prepared {
											slot := rule.slot
											if view := scanner.views[slot]; view != nil {
												c, ex := cacheCell(view, pos)
												if !matchCompiledFilter(c, ex, rule) {
													rowMatched = false
													break
												}
												continue
											}
											if chunkDicts != nil {
												if sm := slotMatch[slot]; sm != 0 {
													if sm == 1 {
														rowMatched = false
														break
													}
													continue
												}
											}
											var raw []byte
											ok := exists[slot]
											if ok {
												raw = data[dStarts[slot]:dEnds[slot]]
											}
											if !matchCompiledFilterBytes(raw, true, ok, rule) {
												rowMatched = false
												break
											}
										}
									}

									if header {
										if sorter == nil {
											res.matched = append(res.matched, pos)
										} else {
											res.headers = append(res.headers, pos)
										}
									} else if rowMatched {
										if sorter == nil {
											res.matched = append(res.matched, pos)
										} else {
											clear(rowKeys)
											var recBytes int64
											for k, slot := range scanner.sortSlots {
												if view := scanner.views[slot]; view != nil {
													c, ex := cacheCell(view, pos)
													if ex {
														rowKeys[k] = makeSortValue(c, keys[k].Mode)
													}
												} else if exists[slot] {
													val := string(data[dStarts[slot]:dEnds[slot]])
													rowKeys[k] = makeSortValue(CellData{Col: scanner.columns[slot], Raw: val, Display: val, Type: "inlineStr"}, keys[k].Mode)
												}
												recBytes += rowindex.SortValueBytes(rowKeys[k])
												if recBytes > maxRecord {
													err := errors.New("单行排序比较键过长，请减少排序列或缩小范围；此次排序未发布结果")
													res.err = err
													recordWorkerErr(err)
													cancelWork()
													break
												}
											}
											if res.err != nil {
												break
											}
											res.matched = append(res.matched, pos)
											res.sortVals = append(res.sortVals, rowKeys...)
											chunkBytes += recBytes + int64(kLen)*64 + 8
										}
									}
								}
								ws.stream.lastStart, ws.stream.hasLast = off.Start, true
								pos++
								if pos >= cEnd {
									break
								}
								nextOff := idx.RowAt(pos)
								if nextOff.Start < bStart || nextOff.End > bEnd || nextOff.End <= nextOff.Start || nextOff.End-nextOff.Start > maxExternalRowBytes {
									break
								}
								off = nextOff
							}
							if res.processedEnd < cEnd {
								break
							}
						}
					} else if !scanner.isExternal && !scanner.isODS && !scanner.cached && len(cacheRuleSlots) == len(scanner.ruleSlots) {
						// Contiguous XLSX block walk directly inside ws.stream.block.
						nCols := len(scanner.columns)
						pos := cStart
						for pos < cEnd && res.err == nil {
							if sorter != nil && len(res.matched) > 0 && chunkBytes >= chunkByteBudget {
								res.processedEnd = pos
								break
							}
							if err := workCtx.Err(); err != nil {
								res.err = err
								break
							}
							_, firstOff, err := ws.stream.readRaw(pos)
							if err != nil {
								res.err = err
								recordWorkerErr(err)
								cancelWork()
								break
							}
							block := ws.stream.block
							bStart := ws.stream.start
							bEnd := ws.stream.end
							off := firstOff
							for {
								if sorter != nil && len(res.matched) > 0 && chunkBytes >= chunkByteBudget {
									res.processedEnd = pos
									break
								}
								if (pos-cStart)&63 == 0 {
									if err := workCtx.Err(); err != nil {
										res.err = err
										break
									}
								}
								header := false
								if checkHeader {
									if off.Number <= opts.HeaderRow {
										header = true
									} else {
										checkHeader = false
									}
								}
								if header && len(cacheRuleSlots) == 0 {
									if !recordRow(pos, true, false) {
										break
									}
								} else {
									for i := 0; i < nCols; i++ {
										ws.exists[i] = false
										ws.hasCell[i] = false
										ws.sstIDs[i] = -1
										ws.slotMatch[i] = 0
									}
									rawRow := block[off.Start-bStart : off.End-bStart]
									matched, handled, evalErr := ws.evalFastXLSXRow(pos, header, kLen > 0, rawRow)
									if evalErr == nil && !handled {
										matched, evalErr = ws.evalGenericRow(pos, header, kLen > 0, rawRow, off)
									}
									if evalErr != nil {
										res.err = evalErr
										recordWorkerErr(evalErr)
										cancelWork()
										break
									}
									if !recordRow(pos, header, matched) {
										break
									}
								}
								ws.stream.lastStart, ws.stream.hasLast = off.Start, true
								pos++
								if pos >= cEnd {
									break
								}
								nextOff := idx.RowAt(pos)
								if nextOff.Start < bStart || nextOff.End > bEnd || nextOff.End <= nextOff.Start || nextOff.End-nextOff.Start > maxExternalRowBytes {
									break
								}
								off = nextOff
							}
							if res.processedEnd < cEnd {
								break
							}
						}
					} else {
						for pos := cStart; pos < cEnd; pos++ {
							if sorter != nil && len(res.matched) > 0 && chunkBytes >= chunkByteBudget {
								res.processedEnd = pos
								break
							}
							if (pos-cStart)&63 == 0 {
								if err := workCtx.Err(); err != nil {
									res.err = err
									break
								}
							}
							header := false
							if checkHeader {
								if idx.RowAt(pos).Number <= opts.HeaderRow {
									header = true
								} else {
									checkHeader = false
								}
							}
							matched, err := ws.evalRow(pos, header, kLen > 0)
							if err != nil {
								res.err = err
								recordWorkerErr(err)
								cancelWork()
								break
							}
							if !recordRow(pos, header, matched) {
								break
							}
						}
					}
					ws.chunkDicts = nil
					if res.err == nil && len(cacheRuleSlots) > 0 {
						res.chunkDicts = make([]*chunkColumnDict, len(cacheRuleSlots))
						for k, slot := range cacheRuleSlots {
							d := chunkDicts[slot]
							if res.processedEnd == cEnd {
								d.finishWorkerScratch()
							}
							res.chunkDicts[k] = d
						}
					}
				}
				select {
				case results <- res:
				case <-consumerDone:
					return
				}
				if res.err != nil {
					return
				}
			}
		}()
	}

	workersDone := make(chan struct{})
	go func() {
		wg.Wait()
		close(results)
		close(workersDone)
	}()
	defer func() {
		cancelWork()
		close(consumerDone)
		<-workersDone
	}()

	var (
		drainFile *os.File
		drainWS   *filterWorkerState
		drainKeys []sortValue
	)
	defer func() {
		if drainWS != nil {
			drainWS.release()
		}
		if drainFile != nil {
			_ = drainFile.Close()
		}
	}()

	pending := make(map[int]filterChunkResult, maxInFlight)
	lastReport := time.Now()
	for expect := 0; expect < numChunks; expect++ {
		var res filterChunkResult
		gotChunk := false
		for !gotChunk {
			if r, ok := pending[expect]; ok {
				delete(pending, expect)
				res = r
				gotChunk = true
				break
			}
			select {
			case r, ok := <-results:
				if !ok {
					if err := ctx.Err(); err != nil {
						return err
					}
					if err := getWorkerErr(); err != nil {
						return err
					}
					return errors.New("并行筛选提前中断")
				}
				pending[r.chunkID] = r
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if nextDispatch < numChunks && res.err == nil {
			select {
			case jobs <- nextDispatch:
				nextDispatch++
				if nextDispatch >= numChunks {
					close(jobs)
				}
			case <-workCtx.Done():
			}
		}
		if res.err != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
			if errors.Is(res.err, context.Canceled) {
				if err := getWorkerErr(); err != nil {
					return err
				}
			}
			return res.err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		for _, pos := range res.headers {
			if err := order.Add(ctx, pos); err != nil {
				return err
			}
		}
		if sorter == nil {
			for _, pos := range res.matched {
				if err := order.Add(ctx, pos); err != nil {
					return err
				}
			}
		} else {
			for i, pos := range res.matched {
				if err := sorter.Add(ctx, pos, res.sortVals[i*kLen:(i+1)*kLen]); err != nil {
					return err
				}
			}
			res.sortVals = nil
			res.matched = nil
		}

		// If worker hit chunkByteBudget, drain remaining [processedEnd, endPos) directly
		// into sorter/order with O(1) memory while keeping chunkDicts complete.
		if res.processedEnd < res.endPos {
			if drainWS == nil {
				var err error
				drainFile, err = os.Open(idx.XMLPath)
				if err != nil {
					return err
				}
				drainWS = newFilterWorkerState(scanner, drainFile, 0, nil, nil)
				if kLen > 0 {
					drainKeys = make([]sortValue, kLen)
				}
			}
			var drainDicts []*chunkColumnDict
			if len(cacheRuleSlots) > 0 && len(res.chunkDicts) == len(cacheRuleSlots) {
				drainDicts = make([]*chunkColumnDict, len(scanner.columns))
				for k, slot := range cacheRuleSlots {
					drainDicts[slot] = res.chunkDicts[k]
				}
			}
			drainWS.chunkDicts = drainDicts
			for pos := res.processedEnd; pos < res.endPos; pos++ {
				if (pos-res.processedEnd)&63 == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				header := opts.HeaderRow > 0 && idx.RowAt(pos).Number <= opts.HeaderRow
				matched, err := drainWS.evalRow(pos, header, kLen > 0)
				if err != nil {
					return err
				}
				if header {
					if err := order.Add(ctx, pos); err != nil {
						return err
					}
					continue
				}
				if !matched {
					continue
				}
				if sorter == nil {
					if err := order.Add(ctx, pos); err != nil {
						return err
					}
					continue
				}
				clear(drainKeys)
				var recBytes int64
				for k, slot := range scanner.sortSlots {
					if drainWS.exists[slot] {
						drainKeys[k] = makeSortValue(drainWS.cells[slot], keys[k].Mode)
					}
					recBytes += rowindex.SortValueBytes(drainKeys[k])
					if recBytes > maxRecord {
						return errors.New("单行排序比较键过长，请减少排序列或缩小范围；此次排序未发布结果")
					}
				}
				if err := sorter.Add(ctx, pos, drainKeys); err != nil {
					return err
				}
			}
			drainWS.chunkDicts = nil
			for _, d := range res.chunkDicts {
				d.finishWorkerScratch()
			}
		}

		for k := range cacheRuleSlots {
			if k < len(res.chunkDicts) {
				allChunkDicts[k][expect] = res.chunkDicts[k]
			}
		}
		if progress != nil && (res.endPos == total || time.Since(lastReport) >= 250*time.Millisecond) {
			progress(res.endPos, total)
			lastReport = time.Now()
		}
	}

	// Publish low-cardinality filter column caches after complete uncancelled scan.
	if err := ctx.Err(); err != nil {
		return err
	}
	for k, slot := range cacheRuleSlots {
		if merged := mergeChunkColumnDicts(cacheTargets[slot], allChunkDicts[k]); merged != nil {
			w.cacheColumn(idx, scanner.columns[slot], merged)
		}
	}
	return nil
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
		if err := sorter.Finish(ctx, func(position int) error { return order.Add(ctx, position) }, opts.Phase); err != nil {
			return nil, err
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
	rowKeys := make([]sortValue, len(keys))
	lastReport := time.Now()
	err := scanner.scan(ctx, 0, opts.HeaderRow, func(position int, header bool) error {
		if header || sorter == nil {
			return order.Add(ctx, position)
		}
		return addFilterSortRecord(ctx, sorter, scanner, keys, rowKeys, position)
	}, func(next int) error {
		if progress != nil && (next == idx.RowCount() || (next-1)&4095 == 0 && time.Since(lastReport) >= 250*time.Millisecond) {
			progress(next, idx.RowCount())
			lastReport = time.Now()
		}
		return nil
	})
	clear(rowKeys)
	return err
}

func (w *Workbook) filterDictSortParallel(
	ctx context.Context,
	idx *SheetIndex,
	scanner *filterScanner,
	filters []dictionaryFilter,
	keys []SortKey,
	opts FilterOptions,
	order *rowindex.RowOrderBuilder,
	sorter *rowindex.RowSorter,
	progress func(int, int),
) error {
	total := idx.RowCount()
	matched := make([]int, 0, min(total, 1024))
	var mask uint64
	for pos := 0; pos < total; pos++ {
		if pos&1023 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if pos&63 == 0 {
			mask = dictionaryBlockMask(filters, pos, min(pos+64, total))
		}
		hit := mask&1 != 0
		mask >>= 1
		if opts.HeaderRow > 0 && idx.RowAt(pos).Number <= opts.HeaderRow {
			if err := order.Add(ctx, pos); err != nil {
				return err
			}
			continue
		}
		if hit {
			matched = append(matched, pos)
		}
	}
	if len(matched) == 0 {
		if progress != nil {
			progress(total, total)
		}
		return nil
	}
	kLen := len(keys)
	if len(matched) < 512 {
		rowKeys := make([]sortValue, kLen)
		for _, pos := range matched {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := scanner.readSortSlots(pos); err != nil {
				return err
			}
			if err := addFilterSortRecord(ctx, sorter, scanner, keys, rowKeys, pos); err != nil {
				return err
			}
		}
		clear(rowKeys)
		if progress != nil {
			progress(total, total)
		}
		return nil
	}

	workers := min(runtime.GOMAXPROCS(0), 6, (len(matched)+255)/256)
	if workers < 2 {
		workers = 2
	}
	chunkLen := max(256, parallelDictSortChunkRows)
	if len(matched) < workers*chunkLen {
		chunkLen = max(256, (len(matched)+workers-1)/workers)
	}
	numChunks := (len(matched) + chunkLen - 1) / chunkLen
	if workers > numChunks {
		workers = numChunks
	}
	maxInFlight := min(numChunks, workers*2)
	chunkByteBudget := parallelSortChunkByteBudget(maxInFlight)

	type sortFetchChunk struct {
		chunkID   int
		doneCount int // < len(positions) if chunkByteBudget hit; consumer drains remainder
		vals      []sortValue
		err       error
	}

	workCtx, cancelWork := context.WithCancel(ctx)
	consumerDone := make(chan struct{})
	var (
		errMu          sync.Mutex
		firstWorkerErr error
	)
	recordWorkerErr := func(err error) {
		if err == nil {
			return
		}
		errMu.Lock()
		if firstWorkerErr == nil {
			firstWorkerErr = err
		}
		errMu.Unlock()
	}
	getWorkerErr := func() error {
		errMu.Lock()
		err := firstWorkerErr
		errMu.Unlock()
		return err
	}

	jobs := make(chan int, maxInFlight)
	results := make(chan sortFetchChunk, maxInFlight)
	for id := 0; id < maxInFlight; id++ {
		jobs <- id
	}
	nextDispatch := maxInFlight
	if nextDispatch >= numChunks {
		close(jobs)
	}

	maxRecord := sorter.MaxRecord()
	var wg sync.WaitGroup
	for wIdx := 0; wIdx < workers; wIdx++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			wf, openErr := os.Open(idx.XMLPath)
			if openErr == nil {
				defer func() { _ = wf.Close() }()
			}
			var rs indexedStream
			if openErr == nil {
				rs = indexedStream{f: wf, idx: idx, sequential: false}
				defer rs.release()
			}
			decoded := make([]CellData, 0, len(scanner.missingSortMap))
			cells := make([]CellData, len(scanner.columns))
			exists := make([]bool, len(scanner.columns))
			rowKeys := make([]sortValue, kLen)
			readOpts := RowReadOptions{
				FormatValue: scanner.sortNeedsFormat,
				OmitRef:     true,
				colFilter:   &scanner.missingSortFilter,
				cellScratch: &decoded,
			}
			for {
				var chunkID int
				var ok bool
				select {
				case <-workCtx.Done():
					return
				case chunkID, ok = <-jobs:
					if !ok {
						return
					}
				}
				cStart := chunkID * chunkLen
				cEnd := min(cStart+chunkLen, len(matched))
				positions := matched[cStart:cEnd]
				res := sortFetchChunk{chunkID: chunkID, doneCount: len(positions)}
				if openErr != nil {
					res.err = openErr
					recordWorkerErr(openErr)
					cancelWork()
				} else {
					var shardMaxEnd int64
					useSeq := false
					if len(positions) > 0 {
						firstOff := idx.RowAt(positions[0])
						lastOff := idx.RowAt(positions[len(positions)-1])
						if lastOff.End > 0 && lastOff.End <= idx.XMLSize {
							shardMaxEnd = lastOff.End
						}
						if len(positions) >= 8 && lastOff.End > firstOff.Start {
							avgStride := (lastOff.End - firstOff.Start) / int64(len(positions))
							useSeq = avgStride <= indexedReadAhead/4
						}
					}
					rs.maxEnd = shardMaxEnd
					rs.sequential = useSeq
					vals := make([]sortValue, 0, min(len(positions), 512)*kLen)
					var chunkBytes int64
					for i, pos := range positions {
						if i > 0 && chunkBytes >= chunkByteBudget {
							res.doneCount = i
							break
						}
						if i&63 == 0 {
							if err := workCtx.Err(); err != nil {
								res.err = err
								break
							}
						}
						for _, slot := range scanner.sortSlots {
							if view := scanner.views[slot]; view != nil {
								cells[slot], exists[slot] = cacheCell(view, pos)
							} else {
								exists[slot] = false
							}
						}
						row, err := rs.readWithOptions(w, pos, scanner.sortFirst, scanner.sortLast, nil, readOpts)
						if err != nil {
							res.err = err
							recordWorkerErr(err)
							cancelWork()
							break
						}
						for _, cell := range row.Cells {
							if slot := scanner.slotOf(cell.Col); slot >= 0 && scanner.views[slot] == nil {
								cells[slot], exists[slot] = cell, true
							}
						}
						clear(decoded[:min(len(row.Cells), cap(decoded))])
						clear(rowKeys)
						var recBytes int64
						for k, slot := range scanner.sortSlots {
							if exists[slot] {
								rowKeys[k] = makeSortValue(cells[slot], keys[k].Mode)
							}
							recBytes += rowindex.SortValueBytes(rowKeys[k])
							if recBytes > maxRecord {
								err := errors.New("单行排序比较键过长，请减少排序列或缩小范围；此次排序未发布结果")
								res.err = err
								recordWorkerErr(err)
								cancelWork()
								break
							}
						}
						if res.err != nil {
							break
						}
						vals = append(vals, rowKeys...)
						chunkBytes += recBytes + int64(kLen)*64
					}
					if res.err == nil {
						res.vals = vals
					}
				}
				select {
				case results <- res:
				case <-consumerDone:
					return
				}
				if res.err != nil {
					return
				}
			}
		}()
	}

	workersDone := make(chan struct{})
	go func() {
		wg.Wait()
		close(results)
		close(workersDone)
	}()
	defer func() {
		cancelWork()
		close(consumerDone)
		<-workersDone
	}()

	var drainKeys []sortValue
	pending := make(map[int]sortFetchChunk, maxInFlight)
	lastReport := time.Now()
	for expect := 0; expect < numChunks; expect++ {
		var res sortFetchChunk
		gotChunk := false
		for !gotChunk {
			if r, ok := pending[expect]; ok {
				delete(pending, expect)
				res = r
				gotChunk = true
				break
			}
			select {
			case r, ok := <-results:
				if !ok {
					if err := ctx.Err(); err != nil {
						return err
					}
					if err := getWorkerErr(); err != nil {
						return err
					}
					return errors.New("并行排序键值读取提前中断")
				}
				pending[r.chunkID] = r
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if nextDispatch < numChunks && res.err == nil {
			select {
			case jobs <- nextDispatch:
				nextDispatch++
				if nextDispatch >= numChunks {
					close(jobs)
				}
			case <-workCtx.Done():
			}
		}
		if res.err != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
			if errors.Is(res.err, context.Canceled) {
				if err := getWorkerErr(); err != nil {
					return err
				}
			}
			return res.err
		}
		cStart := expect * chunkLen
		cEnd := min(cStart+chunkLen, len(matched))
		positions := matched[cStart:cEnd]
		vals := res.vals
		for i := 0; i < res.doneCount; i++ {
			if err := sorter.Add(ctx, positions[i], vals[i*kLen:(i+1)*kLen]); err != nil {
				return err
			}
		}
		res.vals = nil
		if res.doneCount < len(positions) {
			if drainKeys == nil {
				drainKeys = make([]sortValue, kLen)
			}
			for i := res.doneCount; i < len(positions); i++ {
				if err := ctx.Err(); err != nil {
					return err
				}
				pos := positions[i]
				if err := scanner.readSortSlots(pos); err != nil {
					return err
				}
				if err := addFilterSortRecord(ctx, sorter, scanner, keys, drainKeys, pos); err != nil {
					return err
				}
			}
		}
		if progress != nil && (expect == numChunks-1 || time.Since(lastReport) >= 250*time.Millisecond) {
			donePos := total
			if expect < numChunks-1 && len(positions) > 0 {
				donePos = positions[len(positions)-1] + 1
			}
			progress(donePos, total)
			lastReport = time.Now()
		}
	}
	if progress != nil {
		progress(total, total)
	}
	return nil
}
