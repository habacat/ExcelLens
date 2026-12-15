package workbook

import (
	"context"
	"errors"
	"io"
	"os"
	"sync"
)

const indexedBatchLimit = 4 << 20

var batchBlockPool = sync.Pool{
	New: func() any {
		b := make([]byte, 0, 256<<10)
		return &b
	},
}

// Bounded read coalescing turns a contiguous viewport into one disk request.
// Arbitrary filtered/sorted order is preserved; nearby source ranges
// share a block. Cancellation is checked between every decoded row.
func (w *Workbook) readIndexedBatch(ctx context.Context, f *os.File, idx *SheetIndex, indices []int, first, last int, selected map[int]struct{}) ([]RowData, error) {
	return w.readIndexedBatchWithOptions(ctx, f, idx, indices, first, last, selected, RowReadOptions{FormatValue: true, IncludeFormula: true})
}

func (w *Workbook) readIndexedBatchWithOptions(ctx context.Context, f *os.File, idx *SheetIndex, indices []int, first, last int, selected map[int]struct{}, options RowReadOptions) ([]RowData, error) {
	return w.readViewport(ctx, f, idx, viewportOrder{indices: indices, count: len(indices)}, first, last, selected, options)
}

// Contiguous reads carry just a start and count. Both paths use the same
// offset checks, read bounds, presentation budgets and cancellation points.
type viewportOrder struct {
	indices      []int
	start, count int
}

func (o viewportOrder) at(i int) int {
	if o.indices != nil {
		return o.indices[i]
	}
	return o.start + i
}

func (w *Workbook) readIndexedRangeWithOptions(ctx context.Context, f *os.File, idx *SheetIndex, startRow, endRow, first, last int, selected map[int]struct{}, options RowReadOptions) ([]RowData, error) {
	return w.readViewport(ctx, f, idx, viewportOrder{start: startRow, count: max(0, endRow-startRow)}, first, last, selected, options)
}

// Cover nearby rows in either direction. Never reorder decoding: repeated
// ODS ranges, repeated indices and style limits all follow display order.
// Limit both each gap and cumulative read amplification on sparse filters.
func (o viewportOrder) block(ctx context.Context, idx *SheetIndex, start, rowCount int) (int, int64, int64, error) {
	var base, end, used int64
	stop := start
	for ; stop < o.count; stop++ {
		if (stop-start)&255 == 255 {
			if err := ctx.Err(); err != nil {
				return 0, 0, 0, err
			}
		}
		pos := o.at(stop)
		if pos < 0 || pos >= rowCount {
			return 0, 0, 0, errors.New("invalid row index")
		}
		off := idx.RowAt(pos)
		if off.Start < 0 || off.End <= off.Start || off.End > idx.XMLSize || off.End-off.Start > maxExternalRowBytes {
			return 0, 0, 0, errors.New("外部行缓存偏移量无效")
		}
		if stop == start {
			base, end = off.Start, off.End
			used = end - base
			continue
		}
		lo, hi := min(base, off.Start), max(end, off.End)
		if hi-lo > indexedBatchLimit || off.Start-end > 4096 || base-off.End > 4096 {
			break
		}
		used += off.End - off.Start
		if hi-lo > max(indexedRandomBlock, 4*used) {
			break
		}
		base, end = lo, hi
	}
	return stop, base, end, nil
}

func (w *Workbook) readViewport(ctx context.Context, f *os.File, idx *SheetIndex, order viewportOrder, first, last int, selected map[int]struct{}, options RowReadOptions) ([]RowData, error) {
	options = prepareRichRead(options).viewportStrings(order.count, first, last)
	if options.colFilter == nil && selected != nil {
		var cf columnFilter
		cf.initFromMap(selected)
		options.colFilter = &cf
	}
	presentation, err := w.newConditionalRead(ctx, idx, f, options)
	if err != nil {
		return nil, err
	}
	defer presentation.closeStatistics()
	rows := make([]RowData, 0, order.count)
	if order.count == 0 {
		return rows, nil
	}
	bp := batchBlockPool.Get().(*[]byte)
	block := *bp
	defer func() {
		if cap(block) <= indexedBatchLimit {
			*bp = block[:0]
			batchBlockPool.Put(bp)
		}
	}()
	external := isExternalRows(idx.XMLPath)
	rowCount := idx.RowCount()
	for start := 0; start < order.count; {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		stop, base, end, err := order.block(ctx, idx, start, rowCount)
		if err != nil {
			return nil, err
		}
		size := int(end - base)
		if cap(block) < size {
			block = make([]byte, size)
		}
		if _, err := f.ReadAt(block[:size], base); err != nil {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return nil, err
		}
		for i := start; i < stop; i++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			pos := order.at(i)
			off := idx.RowAt(pos)
			if off.Start < base || off.End <= off.Start || off.End > end {
				return nil, errors.New("外部行索引交叠或损坏")
			}
			var row RowData
			var err error
			if external {
				row, err = w.decodeExternalRow(block[off.Start-base:off.End-base], off.Number, first, last, selected, options)
			} else {
				row, err = w.fastDecodeXMLRowWithOptions(f, idx, pos, first, last, selected, options, block[off.Start-base:off.End-base])
			}
			if err != nil {
				return nil, err
			}
			rows = append(rows, row)
		}
		start = stop
	}
	if err := presentation.applyBatch(rows, first, last, selected); err != nil {
		return nil, err
	}
	return rows, nil
}
