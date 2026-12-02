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
// Arbitrary filtered/sorted order is preserved; only adjacent source ranges
// share a block. Cancellation is checked between every decoded row.
func (w *Workbook) readIndexedBatch(ctx context.Context, f *os.File, idx *SheetIndex, indices []int, first, last int, selected map[int]struct{}) ([]RowData, error) {
	return w.readIndexedBatchWithOptions(ctx, f, idx, indices, first, last, selected, RowReadOptions{FormatValue: true, IncludeFormula: true})
}

func (w *Workbook) readIndexedBatchWithOptions(ctx context.Context, f *os.File, idx *SheetIndex, indices []int, first, last int, selected map[int]struct{}, options RowReadOptions) ([]RowData, error) {
	options = prepareRichRead(options)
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
	rows := make([]RowData, 0, len(indices))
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
	for start := 0; start < len(indices); {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		at := indices[start]
		if at < 0 || at >= rowCount {
			return nil, errors.New("invalid row index")
		}
		firstOff := idx.RowAt(at)
		base, end := firstOff.Start, firstOff.End
		stop := start + 1
		for stop < len(indices) && indices[stop] == indices[stop-1]+1 && indices[stop] < rowCount {
			next := idx.RowAt(indices[stop])
			if next.Start < end || next.Start-end > 4096 || next.End-base > indexedBatchLimit {
				break
			}
			end = next.End
			stop++
		}
		if base < 0 || end <= base || end > idx.XMLSize || end-base > maxExternalRowBytes {
			return nil, errors.New("外部行缓存偏移量无效")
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
			off := idx.RowAt(indices[i])
			if off.Start < base || off.End <= off.Start || off.End > end {
				return nil, errors.New("外部行索引交叠或损坏")
			}
			var row RowData
			var err error
			if external {
				row, err = w.decodeExternalRow(block[off.Start-base:off.End-base], off.Number, first, last, selected, options)
			} else {
				row, err = w.fastDecodeXMLRowWithOptions(f, idx, indices[i], first, last, selected, options, block[off.Start-base:off.End-base])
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

// readIndexedRangeWithOptions is the zero-index-slice fast path for contiguous
// viewport reads [startRow, endRow).
func (w *Workbook) readIndexedRangeWithOptions(ctx context.Context, f *os.File, idx *SheetIndex, startRow, endRow, first, last int, selected map[int]struct{}, options RowReadOptions) ([]RowData, error) {
	options = prepareRichRead(options)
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
	rows := make([]RowData, 0, max(0, endRow-startRow))
	if startRow >= endRow {
		if err := presentation.applyBatch(rows, first, last, selected); err != nil {
			return nil, err
		}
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
	for start := startRow; start < endRow; {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if start < 0 || start >= rowCount {
			return nil, errors.New("invalid row index")
		}
		firstOff := idx.RowAt(start)
		base, end := firstOff.Start, firstOff.End
		stop := start + 1
		for stop < endRow && stop < rowCount {
			next := idx.RowAt(stop)
			if next.Start < end || next.Start-end > 4096 || next.End-base > indexedBatchLimit {
				break
			}
			end = next.End
			stop++
		}
		if base < 0 || end <= base || end > idx.XMLSize || end-base > maxExternalRowBytes {
			return nil, errors.New("外部行缓存偏移量无效")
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
		for pos := start; pos < stop; pos++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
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
