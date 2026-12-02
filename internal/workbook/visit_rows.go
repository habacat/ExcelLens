package workbook

import (
	"context"
	"errors"
	"iter"
	"os"

	"excellens/internal/formats"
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
	// Only a synchronous internal scan that consumes every cell before the
	// next read supplies storage. Returned public rows always own their cells.
	cellScratch *[]CellData
	// Restrict native row decoding to value hits. Plain text can be checked
	// on borrowed record bytes; typed cells need their normal presentation.
	nativeValueQuery *searchTextQuery
	// Precompiled fast column filter avoiding map hashing per cell.
	colFilter *columnFilter
	// Stream-local bounded string intern cache (owned by a single goroutine).
	stringIntern map[string]string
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
		if useScratch && len(row.Cells) > 0 {
			if cap(row.Cells) > cap(scratch) && cap(row.Cells) <= 512 {
				scratch = row.Cells
			}
			clear(scratch[:min(len(row.Cells), cap(scratch))])
		}
	}
	return ctx.Err()
}
