package workbook

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"time"

	"excellens/internal/formats"
	"excellens/internal/searchdsl"
)

// SearchSheetAdvanced evaluates boolean predicates on the SAME physical row.
// Values from different rows must never be combined into a false match.
// Only source XML is read; no workbook, calculation or macro is executed.
func (w *Workbook) SearchSheetAdvanced(idx *SheetIndex, sheet, query string, limit int, cancel <-chan struct{}, progress func(int, int, []SearchResult)) ([]SearchResult, bool, error) {
	ctx, stop := searchContext(cancel)
	defer stop()
	state, err := w.SearchSheetResumable(ctx, idx, sheet, query, "advanced", limit, SearchCheckpoint{}, nil, progress)
	if err != nil {
		return nil, false, err
	}
	return state.Matches, state.Truncated, nil
}

func (w *Workbook) searchAdvancedResumable(ctx context.Context, idx *SheetIndex, sheet, query string, limit int, state SearchCheckpoint, save SearchCheckpointSave, progress func(int, int, []SearchResult), stream *searchStream) (SearchCheckpoint, error) {
	expr, err := searchdsl.Parse(query)
	if err != nil {
		return state, err
	}
	if idx == nil {
		return state, errors.New("源工作表缺少索引")
	}
	if limit < 1 || limit > 10000 {
		return state, errors.New("结果数量限制无效")
	}
	budget, err := newSearchHitBudget(save, state.Matches, stream)
	if err != nil {
		return state, err
	}
	headers := map[int]string{}
	first := idx.FindRowOffset(1)
	if first < idx.RowCount() && idx.RowAt(first).Number == 1 {
		header, err := w.ReadRow(idx, first, 1, min(idx.MaxCol, formats.ExcelColumns))
		if err != nil {
			return state, err
		}
		for _, c := range header.Cells {
			headers[c.Col] = c.Display
		}
	}
	schema := searchdsl.NewSchema(headers, idx.MaxCol)
	matchesRow, err := expr.Bind(schema)
	if err != nil {
		return state, err
	}
	columns := expr.Columns(schema)
	if len(columns) > 512 {
		return state, fmt.Errorf("工作表有%d列；无指定列的全行搜索最多512列，请增加列条件", len(columns))
	}
	matches := state.Matches
	scanned := state.Next
	total := idx.RowCount()
	if state.Next == total {
		state.Complete = true
		return state, saveSearchCheckpoint(state, save, true, stream)
	}

	isODS := idx.ODSRuns() != nil || (w.source != nil && w.source.ods != nil)
	firstCol, lastCol := 1, 0
	var cf columnFilter
	var colFilterPtr *columnFilter
	var selected map[int]struct{}
	if len(columns) > 0 {
		firstCol = columns[0]
		lastCol = columns[len(columns)-1]
		cf.initFromSlice(columns)
		colFilterPtr = &cf
		if isODS {
			selected = make(map[int]struct{}, len(columns))
			for _, col := range columns {
				selected[col] = struct{}{}
			}
		}
	}
	// Readers own their map, row storage and file position. The immutable
	// predicate and column projection are shared across disjoint chunks.
	reader := func(file *os.File, end int) *advancedReader {
		r := &advancedReader{w: w, sheet: sheet, match: matchesRow, first: firstCol, last: lastCol, selected: selected,
			stream: indexedStream{f: file, idx: idx, sequential: !isODS, enableIntern: !isODS && isExternalRows(idx.XMLPath)},
			cells:  make(map[int]searchdsl.Cell, len(columns)), scratch: make([]CellData, 0, len(columns))}
		if len(columns) == 1 {
			r.single = firstCol
		}
		if !isODS && end > 0 {
			r.stream.maxEnd = idx.RowAt(end - 1).End
		}
		r.opts = RowReadOptions{FormatValue: true, IncludeFormula: true, OmitRef: true, colFilter: colFilterPtr, cellScratch: &r.scratch}
		return r
	}
	if !isODS && total-state.Next >= parallelSearchMinRows && runtime.GOMAXPROCS(0) > 1 {
		state, err = runParallelSearchChunks(ctx, idx.XMLPath, total, state.Next, limit, state, save, progress, stream, budget, 120*time.Millisecond,
			func(ctx context.Context, file *os.File, start, end int, addRow searchBatchRow) searchChunkResult {
				r := reader(file, end)
				defer r.stream.release()
				var one [1]SearchResult
				for pos := start; pos < end; pos++ {
					if (pos-start)&63 == 0 {
						if err := ctx.Err(); err != nil {
							return searchChunkResult{err: err, errPos: pos}
						}
					}
					off := idx.RowAt(pos)
					if off.End-off.Start > formats.SearchBatchBytes {
						return searchChunkResult{err: errSerialSearchRow, errPos: pos}
					}
					hit, found, err := r.read(pos)
					if err != nil {
						return searchChunkResult{err: err, errPos: pos}
					}
					if found {
						one[0] = hit
						if !addRow(pos, one[:], searchHitBytes(hit)) {
							break
						}
					}
				}
				return searchChunkResult{}
			})
		if err != errSerialSearchRow {
			return state, err
		}
		if err = ctx.Err(); err != nil {
			return state, err
		}
		matches, scanned = state.Matches, state.Next
	}
	file, err := os.Open(idx.XMLPath)
	if err != nil {
		return state, err
	}
	defer file.Close()
	r := reader(file, total)
	defer r.stream.release()
	for pos := state.Next; pos < total; pos++ {
		if pos&63 == 0 || isODS {
			if err := ctx.Err(); err != nil {
				return state, err
			}
		}
		hit, found, err := r.read(pos)
		if err != nil {
			return state, err
		}
		scanned++
		if found {
			if err := budget.collect(&matches, hit); err != nil {
				return state, err
			}
			if len(matches) >= limit {
				state.Matches, state.Complete, state.Truncated = matches, true, true
				if err := saveSearchCheckpoint(state, save, true, stream); err != nil {
					return state, err
				}
				if progress != nil {
					progress(scanned, total, matches)
				}
				return state, nil
			}
		}
		state.Next, state.Matches, state.Complete = scanned, matches, scanned == total
		if err := saveSearchCheckpoint(state, save, state.Complete, stream); err != nil {
			return state, err
		}
		if progress != nil && (scanned == total || scanned&127 == 0) {
			progress(scanned, total, matches)
		}
	}
	return state, nil
}

// A single row evaluator serves serial, parallel, and resumed queries. No
// cell slice or borrowed disk bytes escape into a published hit.
type advancedReader struct {
	w                   *Workbook
	stream              indexedStream
	sheet               string
	first, last, single int
	selected            map[int]struct{}
	opts                RowReadOptions
	scratch             []CellData
	cells               map[int]searchdsl.Cell
	match               func(searchdsl.Row) bool
}

func (r *advancedReader) read(pos int) (SearchResult, bool, error) {
	number := r.stream.idx.RowAt(pos).Number
	row := RowData{Number: number}
	if r.last >= r.first {
		var err error
		row, err = r.stream.readWithOptions(r.w, pos, r.first, r.last, r.selected, r.opts)
		if err != nil {
			return SearchResult{}, false, err
		}
		if row.Number != number {
			return SearchResult{}, false, errors.New("搜索读取顺序与来源索引不一致")
		}
	}
	clear(r.cells)
	for _, cell := range row.Cells {
		r.cells[cell.Col] = searchdsl.Cell{
			Column:       cell.Col,
			Display:      cell.Display,
			Raw:          cell.Raw,
			Formula:      cell.Formula,
			Numeric:      cell.Type == "n" || cell.Type == "",
			MissingCache: cell.CacheMissing,
		}
	}
	// Drop references to long fields when a later sparse row reuses less of
	// the scratch buffer. Clearing the structs leaves the row map intact.
	if r.match(searchdsl.Row{Sheet: r.sheet, Cells: r.cells}) {
		col := 1
		if r.single != 0 {
			col = r.single
		} else {
			// Point the user to a populated source cell on that row.
			for _, c := range row.Cells {
				if c.Raw != "" || c.Formula != "" {
					col = c.Col
					break
				}
			}
		}
		ref := ColumnName(col) + strconv.Itoa(row.Number)
		matched := r.cells[col]
		hit := SearchResult{Sheet: r.sheet, Ref: ref, Row: row.Number, Col: col, Value: matched.Display, Formula: matched.Formula}
		clear(r.scratch[:min(cap(r.scratch), len(row.Cells))])
		return hit, true, nil
	}
	clear(r.scratch[:min(cap(r.scratch), len(row.Cells))])
	return SearchResult{}, false, nil
}
