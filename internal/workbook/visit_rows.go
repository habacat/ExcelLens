package workbook

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"iter"
	"os"
	"strings"

	"excellens/internal/formats"
	"excellens/internal/searchtext"
)

// VisitRowsContext keeps a single file handle and a bounded read-ahead buffer
// for explicit large selections. Positions may be streamed without allocating
// a million-element row array. Values are raw; no display float conversion.
func (w *Workbook) VisitRowsContext(ctx context.Context, idx *SheetIndex, positions iter.Seq[int], first, last int, visit func(RowData) error) error {
	return w.VisitRowsWithOptionsContext(ctx, idx, positions, first, last, RowReadOptions{}, visit)
}

type RowReadOptions struct {
	FormatValue              bool
	IncludeFormula           bool
	RichText                 bool
	OmitRef                  bool
	ConditionalFormats       bool
	ConditionalStatsReadOnly bool
	ConditionalStatsStatus   string
	Columns                  []int
	richBudget               *richReadBudget
	// Owned by one resident viewport. Strings never alias the pooled disk buffer.
	textBlock *stringSlab
	// Only a synchronous internal scan that consumes every cell before the
	// next read supplies storage. Returned public rows always own their cells.
	cellScratch *[]CellData
	// Restrict native row decoding to value hits. Plain text can be checked
	// on borrowed record bytes; typed cells need their normal presentation.
	nativeValueQuery *searchtext.Query
	// Precompiled fast column filter avoiding map hashing per cell.
	colFilter *columnFilter
	// Stream-local bounded string intern cache (owned by a single goroutine).
	stringIntern map[string]string
	internState  *streamInternState
}

type columnFilter struct {
	count    int
	single   int
	bits     [4]uint64 // fast bitset for columns 1..255
	hasHigh  bool
	high     []int
	fallback map[int]struct{}
}

func (f *columnFilter) initFromSlice(cols []int) {
	f.count = len(cols)
	if len(cols) == 1 {
		f.single = cols[0]
		return
	}
	for _, c := range cols {
		if c >= 0 && c < 256 {
			f.bits[c>>6] |= uint64(1) << (uint(c) & 63)
		} else {
			f.hasHigh = true
			f.high = append(f.high, c)
		}
	}
}

func (f *columnFilter) initFromMap(cols map[int]struct{}) {
	f.count = len(cols)
	f.fallback = cols
	if len(cols) == 1 {
		for c := range cols {
			f.single = c
		}
		return
	}
	for c := range cols {
		if c >= 0 && c < 256 {
			f.bits[c>>6] |= uint64(1) << (uint(c) & 63)
		} else {
			f.hasHigh = true
			if len(f.high) < 16 {
				f.high = append(f.high, c)
			}
		}
	}
	if f.hasHigh && len(cols) > 16 {
		// Fall back to map lookup only for columns >= 256 when there are many.
		f.high = nil
	}
}

func (f *columnFilter) contains(col int) bool {
	if f.single != 0 {
		return col == f.single
	}
	if col >= 0 && col < 256 {
		return f.bits[col>>6]&(uint64(1)<<(uint(col)&63)) != 0
	}
	if !f.hasHigh {
		return false
	}
	if f.high != nil {
		for _, c := range f.high {
			if c == col {
				return true
			}
		}
		return false
	}
	_, ok := f.fallback[col]
	return ok
}

func (o RowReadOptions) viewportStrings(rows, first, last int) RowReadOptions {
	if rows >= 8 && last-first >= 1 && o.cellScratch == nil && o.internState == nil && o.stringIntern == nil {
		o.textBlock = new(stringSlab)
	}
	return o
}

func (o RowReadOptions) copyText(raw []byte) string {
	if o.textBlock != nil && len(raw) > 1 && len(raw) <= 256 {
		return o.textBlock.text(raw, 4096)
	}
	return internFastBytesState(o.internState, o.stringIntern, raw)
}

func (o RowReadOptions) copyRef(raw []byte) string {
	if o.textBlock != nil {
		return o.textBlock.text(raw, 4096)
	}
	return string(raw)
}

func (o RowReadOptions) cells(capacity int) []CellData {
	if o.cellScratch != nil && cap(*o.cellScratch) >= capacity {
		return (*o.cellScratch)[:0]
	}
	return make([]CellData, 0, capacity)
}

// VisitRowsWithOptionsContext streams source rows with one descriptor and a
// bounded read-ahead buffer. Export may request saved display/formula metadata;
// calculation continues to use the raw-value wrapper above.
func (w *Workbook) VisitRowsWithOptionsContext(ctx context.Context, idx *SheetIndex, positions iter.Seq[int], first, last int, options RowReadOptions, visit func(RowData) error) error {
	f, err := os.Open(idx.XMLPath)
	if err != nil {
		return err
	}
	defer f.Close()
	presentation, err := w.newConditionalRead(ctx, idx, f, options)
	if err != nil {
		return err
	}
	defer presentation.closeStatistics()
	var selected map[int]struct{}
	if len(options.Columns) > 0 {
		var cf columnFilter
		cf.initFromSlice(options.Columns)
		options.colFilter = &cf
		if options.ConditionalFormats || (w.source != nil && w.source.ods != nil) {
			selected = make(map[int]struct{}, len(options.Columns))
			for _, col := range options.Columns {
				selected[col] = struct{}{}
			}
		}
	}
	stream := indexedStream{f: f, idx: idx, enableIntern: true}
	defer stream.release()
	for position := range positions {
		if err := ctx.Err(); err != nil {
			return err
		}
		row, err := stream.readWithOptions(w, position, first, last, selected, options)
		if err != nil {
			return err
		}
		if presentation != nil {
			presentation.resetBudget()
			if err := presentation.apply(&row, first, last, selected); err != nil {
				return err
			}
		}
		if err := visit(row); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// VisitRowRangeWithOptionsContext streams indexed rows in [startPos, endPos)
// using a dedicated read-only file handle, 1 MiB sequential read-ahead buffer,
// and reusable cell scratch slice. Multiple goroutines may invoke this method
// concurrently on disjoint (or overlapping) ranges of the same SheetIndex
// without contending on a shared Windows ReadAt file mutex.
//
// RowData.Cells is backed by a shard-local reusable buffer valid only for the
// duration of each visit callback; callers that retain cells across rows must
// copy row.Cells.
func (w *Workbook) VisitRowRangeWithOptionsContext(ctx context.Context, idx *SheetIndex, startPos, endPos int, options RowReadOptions, visit func(RowData) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if idx == nil || visit == nil {
		return errors.New("行范围读取目标无效")
	}
	total := idx.RowCount()
	if startPos < 0 {
		startPos = 0
	}
	if endPos > total {
		endPos = total
	}
	if startPos >= endPos {
		return nil
	}
	first, last := 1, formats.ExcelColumns
	var selected map[int]struct{}
	if len(options.Columns) > 0 {
		first = options.Columns[0]
		last = options.Columns[0]
		for _, col := range options.Columns {
			if col < 1 || col > formats.ExcelColumns {
				return errors.New("源列范围无效")
			}
			if col < first {
				first = col
			}
			if col > last {
				last = col
			}
		}
		var cf columnFilter
		cf.initFromSlice(options.Columns)
		options.colFilter = &cf
		if options.ConditionalFormats || (w.source != nil && w.source.ods != nil) {
			selected = make(map[int]struct{}, len(options.Columns))
			for _, col := range options.Columns {
				selected[col] = struct{}{}
			}
		}
	}
	f, err := os.Open(idx.XMLPath)
	if err != nil {
		return err
	}
	defer f.Close()
	presentation, err := w.newConditionalRead(ctx, idx, f, options)
	if err != nil {
		return err
	}
	defer presentation.closeStatistics()

	isODS := idx.ODSRuns() != nil || (w.source != nil && w.source.ods != nil)
	var shardMaxEnd int64
	if !isODS {
		lastOff := idx.RowAt(endPos - 1)
		if lastOff.End > 0 && lastOff.End <= idx.XMLSize {
			shardMaxEnd = lastOff.End
		}
	}
	stream := indexedStream{
		f:            f,
		idx:          idx,
		sequential:   !isODS,
		maxEnd:       shardMaxEnd,
		enableIntern: true,
	}
	defer stream.release()

	var scratch []CellData
	useScratch := options.cellScratch == nil && !isODS
	if useScratch {
		capHint := 36
		if len(options.Columns) > 0 && len(options.Columns) < capHint {
			capHint = len(options.Columns)
		}
		scratch = make([]CellData, 0, capHint)
		options.cellScratch = &scratch
	}

	for pos := startPos; pos < endPos; pos++ {
		if (pos-startPos)&63 == 0 || isODS || presentation != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		row, err := stream.readWithOptions(w, pos, first, last, selected, options)
		if err != nil {
			return err
		}
		if presentation != nil {
			presentation.resetBudget()
			if err := presentation.apply(&row, first, last, selected); err != nil {
				return err
			}
		}
		if err := visit(row); err != nil {
			return err
		}
		if useScratch {
			recycleRowCells(&scratch, row.Cells)
		}
	}
	return ctx.Err()
}

func recycleRowCells(scratch *[]CellData, cells []CellData) {
	// A single very wide row must not pin a large buffer for the rest of the scan.
	if cap(cells) > cap(*scratch) && cap(cells) <= 512 {
		*scratch = cells[:0]
	}
	clear((*scratch)[:min(len(cells), cap(*scratch))])
}

// DenseExternalRowCallback receives the 1-based row number and aligned slices
// for the requested 1-based columns. raw[i] is borrowed UTF-8 bytes valid only
// for the duration of the callback; present[i] reports whether columns[i] exists.
type DenseExternalRowCallback func(rowNumber int, raw [][]byte, present []bool) error

// CanVisitDenseExternalRows reports whether idx supports zero-CellData dense
// block streaming (CSV/TSV/TXT external row cache where every cell is plain text).
func (w *Workbook) CanVisitDenseExternalRows(idx *SheetIndex) bool {
	return w != nil && idx != nil &&
		(w.Format == "csv" || w.Format == "tsv" || w.Format == "txt") &&
		idx.XMLPath != "" && strings.HasSuffix(idx.XMLPath, ".rows")
}

// VisitDenseExternalRowsContext streams indexed row positions [startPos, endPos)
// (0-based index positions, matching VisitRowRangeContext) for the requested
// 1-based columns, decoding dense ELNROW03 rows directly from 1 MiB blocks
// without allocating CellData structs or interning strings, and seamlessly
// decoding any non-dense row into the same callback slices.
func (w *Workbook) VisitDenseExternalRowsContext(
	ctx context.Context,
	idx *SheetIndex,
	startPos, endPos int,
	columns []int,
	fn DenseExternalRowCallback,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if w == nil || idx == nil || fn == nil {
		return errors.New("行范围读取目标无效")
	}
	total := idx.RowCount()
	if startPos < 0 {
		startPos = 0
	}
	if endPos > total {
		endPos = total
	}
	if startPos >= endPos {
		return nil
	}

	first, last := 1, 0
	maxCol := 0
	hasDup := false
	if len(columns) > 0 {
		first = columns[0]
		last = columns[0]
		for _, col := range columns {
			if col < 1 || col > formats.ExcelColumns {
				return errors.New("源列范围无效")
			}
			if col < first {
				first = col
			}
			if col > last {
				last = col
			}
		}
		maxCol = last
	}

	var colToSlot []int8
	var colSlotsMap map[int][]int
	if len(columns) > 0 {
		if maxCol < 256 && len(columns) <= 127 {
			colToSlot = make([]int8, maxCol+1)
			for i := range colToSlot {
				colToSlot[i] = -1
			}
			for slot, col := range columns {
				if colToSlot[col] >= 0 {
					hasDup = true
					break
				}
				colToSlot[col] = int8(slot)
			}
		}
		if colToSlot == nil || hasDup {
			colToSlot = nil
			colSlotsMap = make(map[int][]int, len(columns))
			for slot, col := range columns {
				colSlotsMap[col] = append(colSlotsMap[col], slot)
			}
		}
	}

	f, err := os.Open(idx.XMLPath)
	if err != nil {
		return err
	}
	defer f.Close()

	var shardMaxEnd int64
	lastOff := idx.RowAt(endPos - 1)
	if lastOff.End > 0 && lastOff.End <= idx.XMLSize {
		shardMaxEnd = lastOff.End
	}
	stream := indexedStream{
		f:          f,
		idx:        idx,
		sequential: true,
		maxEnd:     shardMaxEnd,
	}
	defer stream.release()

	var raw [][]byte
	var present []bool
	if len(columns) > 0 {
		raw = make([][]byte, len(columns))
		present = make([]bool, len(columns))
	}

	var fallbackReady bool
	var fallbackOpts RowReadOptions
	var fallbackScratch []CellData
	var fallbackCF columnFilter

	pos := startPos
	for pos < endPos {
		if err := ctx.Err(); err != nil {
			return err
		}
		_, firstOff, err := stream.readRaw(pos)
		if err != nil {
			return err
		}
		block := stream.block
		bStart := stream.start
		bEnd := stream.end
		off := firstOff
		for {
			if (pos-startPos)&255 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			if len(raw) > 0 {
				clear(raw)
				clear(present)
			}
			data := block[off.Start-bStart : off.End-bStart]
			if len(data) >= 3 && data[0] > 0x80 && data[1] == 0x80 && data[2] == 0x04 {
				cols := int(data[0] & 0x7f)
				at := 3
				rem := len(data)
				extractEnd := min(cols, maxCol)
				if colToSlot != nil && extractEnd > 0 {
					_ = colToSlot[extractEnd]
				}
				for col := 1; col <= extractEnd; col++ {
					if at >= rem {
						return io.ErrUnexpectedEOF
					}
					var size int
					if b := data[at]; b < 0x80 {
						size = int(b)
						at++
					} else {
						v, n := binary.Uvarint(data[at:])
						if n <= 0 {
							return errExternalCacheIntCorrupt
						}
						if v > maxExternalCell || v > uint64(rem-at-n) {
							return errExternalCacheCellLenCorrupt
						}
						size = int(v)
						at += n
					}
					if size > rem-at {
						return errExternalCacheCellLenCorrupt
					}
					if size > 0 {
						if colToSlot != nil {
							if slot := colToSlot[col]; slot >= 0 {
								raw[slot] = data[at : at+size]
								present[slot] = true
							}
						} else if slots := colSlotsMap[col]; len(slots) > 0 {
							val := data[at : at+size]
							for _, slot := range slots {
								raw[slot] = val
								present[slot] = true
							}
						}
					}
					at += size
				}
				for col := extractEnd + 1; col <= cols; col++ {
					if at >= rem {
						return io.ErrUnexpectedEOF
					}
					var size int
					if b := data[at]; b < 0x80 {
						size = int(b)
						at++
					} else {
						v, n := binary.Uvarint(data[at:])
						if n <= 0 {
							return errExternalCacheIntCorrupt
						}
						if v > maxExternalCell || v > uint64(rem-at-n) {
							return errExternalCacheCellLenCorrupt
						}
						size = int(v)
						at += n
					}
					if size > rem-at {
						return errExternalCacheCellLenCorrupt
					}
					at += size
				}
				if at != rem {
					return errExternalCacheExtraBytes
				}
			} else if len(data) != 1 || data[0] != 0 {
				if !fallbackReady {
					fallbackReady = true
					capHint := min(max(len(columns), 1), 36)
					fallbackScratch = make([]CellData, 0, capHint)
					fallbackOpts = RowReadOptions{
						OmitRef:     true,
						Columns:     columns,
						cellScratch: &fallbackScratch,
					}
					if len(columns) > 0 {
						fallbackCF.initFromSlice(columns)
						fallbackOpts.colFilter = &fallbackCF
					}
				}
				rowData, err := w.decodeExternalRow(data, off.Number, first, last, nil, fallbackOpts)
				if err != nil {
					return err
				}
				for _, cell := range rowData.Cells {
					if colToSlot != nil && cell.Col >= 1 && cell.Col <= maxCol {
						if slot := colToSlot[cell.Col]; slot >= 0 {
							raw[slot] = []byte(cell.Raw)
							present[slot] = true
						}
					} else if slots := colSlotsMap[cell.Col]; len(slots) > 0 {
						b := []byte(cell.Raw)
						for _, slot := range slots {
							raw[slot] = b
							present[slot] = true
						}
					}
				}
				if len(rowData.Cells) > 0 {
					if cap(rowData.Cells) > cap(fallbackScratch) && cap(rowData.Cells) <= 512 {
						fallbackScratch = rowData.Cells
					}
					clear(fallbackScratch[:min(len(rowData.Cells), cap(fallbackScratch))])
				}
			}
			if err := fn(off.Number, raw, present); err != nil {
				return err
			}
			stream.lastStart, stream.hasLast = off.Start, true
			pos++
			if pos >= endPos {
				break
			}
			nextOff := idx.RowAt(pos)
			if nextOff.Start < bStart || nextOff.End > bEnd || nextOff.End <= nextOff.Start || nextOff.End-nextOff.Start > maxExternalRowBytes {
				break
			}
			off = nextOff
		}
	}
	return ctx.Err()
}
