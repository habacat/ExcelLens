package workbook

import (
	"encoding/binary"
	"errors"
	"io"
	"os"

	"excellens/internal/formats"
)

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
