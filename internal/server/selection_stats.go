package server

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"

	"excellens/internal/analysis"
	"excellens/internal/checkpoint"
	"excellens/internal/editdoc"
	"excellens/internal/editfile"
	"excellens/internal/i18n"
	"excellens/internal/workbook"
)

// Quick status-bar statistics use the immutable worksheet index, not the
// virtualized DOM. A cell in overlapping selections is counted exactly once.
// Limits prevent accidental whole-sheet selections from monopolizing the UI.
const (
	maxSelectionRects = 256
	maxQuickStatCells = 400_000
)

type selectionStatRect struct {
	Start       string `json:"start"`
	End         string `json:"end"`
	VisualStart int    `json:"visualStart,omitempty"`
	VisualEnd   int    `json:"visualEnd,omitempty"`
}
type selectionStatRequest struct {
	Edit              *selectionStatEdit  `json:"edit,omitempty"`
	Sheet             string              `json:"sheet"`
	FilterID          string              `json:"filterId,omitempty"`
	ViewID            string              `json:"viewId,omitempty"`
	ExcludeThroughRow int                 `json:"excludeThroughRow,omitempty"`
	Ranges            []selectionStatRect `json:"ranges"`
}
type selectionStatEdit struct {
	Document editdoc.Key `json:"document"`
	Revision uint64      `json:"revision,string"`
	Book     string      `json:"book"`
}
type selectionStatResult struct {
	Total    int64  `json:"total"`
	NonEmpty int64  `json:"nonEmpty"`
	Number   int64  `json:"number"`
	Sum      string `json:"sum"`
	Average  string `json:"average"`
	Minimum  string `json:"minimum,omitempty"`
	Maximum  string `json:"maximum,omitempty"`
	Ranges   int    `json:"ranges"`
	Filtered bool   `json:"filtered"`
}
type statColInterval struct{ lo, hi int }

// Each row's intervals are merged BEFORE reading any XML. This is the
// important correctness property for Ctrl+drag and overlapping ranges.
func mergeStatIntervals(items []statColInterval) []statColInterval {
	sort.Slice(items, func(i, j int) bool {
		if items[i].lo == items[j].lo {
			return items[i].hi < items[j].hi
		}
		return items[i].lo < items[j].lo
	})
	out := items[:0]
	for _, it := range items {
		n := len(out)
		if n > 0 && it.lo <= out[n-1].hi+1 {
			if it.hi > out[n-1].hi {
				out[n-1].hi = it.hi
			}
		} else {
			out = append(out, it)
		}
	}
	return out
}

// Selection coordinates are source row numbers for ordinary views and visual
// row indexes for filtered/sorted views. Only actual filtered rows may be read.
func statRowView(req selectionStatRequest, idx *workbook.SheetIndex, filter *FilterResult, views ...*sheetRowView) (selectionRowView, error) {
	if req.ViewID != "" && (len(views) != 1 || views[0] == nil || views[0].isClosed() || views[0].data.id != req.ViewID) {
		return selectionRowView{}, i18n.Error("service.selectionStats.visibleRowViewSelectionInvalid")
	}
	if len(req.Ranges) == 0 || len(req.Ranges) > maxSelectionRects {
		return selectionRowView{}, i18n.Error("service.selectionStats.numberSelectionsMustBeBetween")
	}
	if req.ExcludeThroughRow < 0 || req.ExcludeThroughRow > 30 {
		return selectionRowView{}, i18n.Error("service.selectionStats.frozenRowParametersInvalid")
	}
	return newSelectionRowView(idx, filter, req.ExcludeThroughRow, views...)
}

func statRange(view selectionRowView, sel selectionStatRect, remaining int64) (selectionRowPlan, statColInterval, int64, error) {
	c1, r1, e1 := workbook.ParseCellRef(sel.Start)
	c2, r2, e2 := workbook.ParseCellRef(sel.End)
	if e1 != nil || e2 != nil {
		return selectionRowPlan{}, statColInterval{}, 0, i18n.Error("service.selectionStats.invalidSelectionAddress")
	}
	span := statColInterval{lo: min(c1, c2), hi: max(c1, c2)}
	plan, err := view.plan(r1, r2, sel.VisualStart, sel.VisualEnd)
	if err != nil {
		return selectionRowPlan{}, span, 0, err
	}
	cells := int64(plan.Len()) * int64(span.hi-span.lo+1)
	if cells < 1 || cells > remaining {
		return selectionRowPlan{}, span, 0, i18n.Error("service.selectionStats.selectionAreaExceedsCellsReduce")
	}
	return plan, span, cells, nil
}

func makeStatRows(req selectionStatRequest, idx *workbook.SheetIndex, filter *FilterResult, views ...*sheetRowView) (map[int][]statColInterval, int64, error) {
	view, err := statRowView(req, idx, filter, views...)
	if err != nil {
		return nil, 0, err
	}
	selected := make(map[int][]statColInterval)
	var budget int64
	for _, sel := range req.Ranges {
		plan, interval, cells, err := statRange(view, sel, maxQuickStatCells-budget)
		if err != nil {
			return nil, 0, err
		}
		budget += cells
		for row := range plan.Iter() {
			selected[row] = append(selected[row], interval)
		}
	}
	var unique int64
	for row, intervals := range selected {
		merged := mergeStatIntervals(intervals)
		selected[row] = merged
		for _, it := range merged {
			unique += int64(it.hi - it.lo + 1)
		}
	}
	return selected, unique, nil
}

// Exact for terminating decimal expansions; average for recurring fractions
// is rounded to 12 places for the compact status bar (the underlying rational
// arithmetic is exact). It never passes monetary data through float64.
func selectionRatText(r *big.Rat) string {
	if r == nil {
		return ""
	}
	if r.IsInt() {
		return r.Num().String()
	}
	den := new(big.Int).Set(r.Denom())
	two, five := 0, 0
	for new(big.Int).Mod(den, big.NewInt(2)).Sign() == 0 {
		den.Div(den, big.NewInt(2))
		two++
	}
	for new(big.Int).Mod(den, big.NewInt(5)).Sign() == 0 {
		den.Div(den, big.NewInt(5))
		five++
	}
	if den.Cmp(big.NewInt(1)) == 0 {
		digits := two
		if five > digits {
			digits = five
		}
		if digits <= 100 && r.Num().BitLen() < 4096 {
			scaled := new(big.Int).Mul(r.Num(), new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(digits)), nil))
			scaled.Quo(scaled, r.Denom())
			negative := scaled.Sign() < 0
			if negative {
				scaled.Abs(scaled)
			}
			txt := scaled.String()
			for len(txt) <= digits {
				txt = "0" + txt
			}
			if digits > 0 {
				txt = txt[:len(txt)-digits] + "." + txt[len(txt)-digits:]
			}
			txt = strings.TrimRight(strings.TrimRight(txt, "0"), ".")
			if negative && txt != "0" {
				txt = "-" + txt
			}
			return txt
		}
	}
	// Preserve small nonzero averages instead of rounding them visibly to zero.
	places := len(r.Denom().String()) - len(new(big.Int).Abs(r.Num()).String()) + 14
	if places < 12 {
		places = 12
	}
	if places > 80 {
		places = 80
	}
	result := strings.TrimRight(strings.TrimRight(r.FloatString(places), "0"), ".")
	return result + " ≈"
}

type statCollector struct {
	result      selectionStatResult
	stats       analysis.ExactStats
	textAmounts bool
}

func (c *statCollector) add(cell workbook.CellData) {
	if cell.Raw == "" && !cell.HasFormula {
		return
	}
	c.result.NonEmpty++
	if number, ok := sourceCellExact(c.textAmounts, cell); ok {
		c.stats.Add(0, number)
	}
}

func (c *statCollector) finish(total int64) selectionStatResult {
	res, stats := c.result, &c.stats
	res.Total, res.Number = total, stats.Count
	if stats.Count > 0 {
		sum := stats.Sum.Rat()
		res.Sum = selectionRatText(sum)
		res.Average = selectionRatText(new(big.Rat).Quo(sum, big.NewRat(stats.Count, 1)))
		res.Minimum = selectionRatText(stats.Minimum.Rat())
		res.Maximum = selectionRatText(stats.Maximum.Rat())
	}
	return res
}

func statReadError(w http.ResponseWriter, err error) {
	if !errors.Is(err, context.Canceled) {
		writeMessage(w, 500, "service.selectionStats.readingSelectionFailed", i18n.Args{"detail": err})
	}
}

func (a *App) handleSelectionStats(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	var req selectionStatRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		writeMessage(w, 400, "service.selectionStats.selectionStatisticsParametersInvalid")
		return
	}
	wb := a.currentWorkbook()
	if wb == nil {
		writeMessage(w, 409, "service.selectionStats.openWorkbookFirst")
		return
	}
	meta, ok := wb.FindSheet(req.Sheet)
	if !ok {
		writeMessage(w, 404, "service.selectionStats.unableFindSpecifiedWorksheet")
		return
	}
	release, err := a.lockQueryRead(r.Context())
	if err != nil {
		return
	}
	defer release()
	if a.currentWorkbook() != wb {
		writeMessage(w, 409, "service.selectionStats.workbookSwitched")
		return
	}
	idx := wb.GetCachedIndex(meta.Path)
	if idx == nil {
		writeMessage(w, 409, "service.selectionStats.openIndexWorksheetFirst")
		return
	}
	var filter *FilterResult
	if req.FilterID != "" && req.ViewID == "" {
		filter = a.filterSnapshot(req.FilterID)
		defer filter.close()
		if filter == nil || filter.SheetPath != meta.Path {
			writeMessage(w, 409, "service.filter.expired")
			return
		}
	}
	var visible *sheetRowView
	if req.ViewID != "" {
		var err error
		visible, err = a.rowViewSnapshot(req.ViewID, wb, idx, meta.Path, req.FilterID)
		if err != nil {
			writeFailure(w, 409, err)
			return
		}
		defer visible.close()
	}
	collector := statCollector{textAmounts: workbookTextAmounts(wb), result: selectionStatResult{
		Ranges: len(req.Ranges), Filtered: req.FilterID != "", Sum: "0", Average: "0",
	}}
	// The usual single rectangle has neither overlap nor edit patches. Stream
	// its existing view order directly, counting absent source rows as blanks.
	if len(req.Ranges) == 1 && req.Edit == nil {
		view, err := statRowView(req, idx, filter, visible)
		if err != nil {
			writeFailure(w, 400, err)
			return
		}
		plan, span, total, err := statRange(view, req.Ranges[0], maxQuickStatCells)
		if err != nil {
			writeFailure(w, 400, err)
			return
		}
		err = wb.VisitBorrowedRowsByReferencesContext(r.Context(), idx, plan.Rows(), span.lo, span.hi, workbook.RowReadOptions{OmitRef: true}, func(row workbook.RowData) error {
			for _, cell := range row.Cells {
				collector.add(cell)
			}
			return nil
		})
		if err != nil {
			statReadError(w, err)
			return
		}
		writeJSON(w, collector.finish(total))
		return
	}
	selected, total, err := makeStatRows(req, idx, filter, visible)
	if err != nil {
		writeFailure(w, 400, err)
		return
	}
	var projection *editGridProjection
	if req.Edit != nil {
		projection, err = a.selectionProjection(r.Context(), wb, req, selected)
		if err != nil {
			editError(w, err)
			return
		}
	}
	// Only non-empty source rows need I/O. Group same column spans so two
	// distant Ctrl-selections never force reading every intervening column.
	groups := make(map[statColInterval][]int)
	for sourceRow, spans := range selected {
		i := idx.FindRowOffset(sourceRow)
		if i >= idx.RowCount() || idx.RowAt(i).Number != sourceRow {
			continue
		}
		for _, span := range spans {
			groups[span] = append(groups[span], i)
		}
	}
	keys := make([]statColInterval, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].lo == keys[j].lo {
			return keys[i].hi < keys[j].hi
		}
		return keys[i].lo < keys[j].lo
	})
	// Revision patches also include formerly empty cells and rows. Count each
	// overlay once below and skip the underlying source coordinate during the scan.
	var patched, calculated map[string]*workbook.CellData
	var generated editfile.Calculation
	if projection != nil {
		patched, calculated = projection.Cells[req.Sheet], projection.Calculated[req.Sheet]
		for _, area := range projection.Generated {
			if area.Start.Sheet == req.Sheet {
				generated.Generated = append(generated.Generated, area)
			}
		}
	}
	addBase := func(cell workbook.CellData, row int) {
		if projection != nil {
			address := editdoc.Address{Sheet: req.Sheet, Row: row, Col: cell.Col}
			if (cell.HasFormula && projection.Affected[req.Sheet]) || generated.GeneratedStatus(address) != "" {
				cell.Raw = ""
			}
		}
		collector.add(cell)
	}
	for _, span := range keys {
		positions := groups[span]
		sort.Ints(positions)
		readErr := wb.VisitRowsContext(r.Context(), idx, slices.Values(positions), span.lo, span.hi, func(row workbook.RowData) error {
			for _, cell := range row.Cells {
				if cell.Col < span.lo || cell.Col > span.hi {
					continue
				}
				if projection == nil {
					collector.add(cell)
				} else {
					ref := cell.Ref
					if ref == "" {
						ref = workbook.ColumnName(cell.Col) + strconv.Itoa(row.Number)
					}
					if patched[ref] == nil && calculated[ref] == nil {
						addBase(cell, row.Number)
					}
				}
			}
			return nil
		})
		if readErr != nil {
			statReadError(w, readErr)
			return
		}
	}
	for ref, cell := range patched {
		if cell != nil && calculated[ref] == nil {
			_, row, _ := workbook.ParseCellRef(ref)
			addBase(*cell, row)
		}
	}
	for _, cell := range calculated {
		collector.add(*cell)
	}
	writeJSON(w, collector.finish(total))
}

func (a *App) selectionProjection(ctx context.Context, wb *workbook.Workbook, req selectionStatRequest, rows map[int][]statColInterval) (*editGridProjection, error) {
	edit := req.Edit
	if edit.Book != sourceBookID(wb) {
		return nil, checkpoint.ErrConflict
	}
	store, err := openEditDocuments()
	if err != nil {
		return nil, err
	}
	defer store.Close()
	doc, err := retryCheckpointBusy(ctx, func() (*editdoc.Document, error) { return editdoc.Load(ctx, store, edit.Document) })
	if err != nil {
		return nil, err
	}
	defer doc.Close()
	if doc.Revision != edit.Revision || editViewBook(doc.ID, doc.Base) != edit.Book {
		return nil, checkpoint.ErrConflict
	}
	layout, err := editfile.ParseLayout(doc.Base.Layout, doc.Base.Source.Format)
	if err != nil {
		return nil, err
	}
	layout, err = a.edits.documentEditLayout(ctx, doc, layout, nil)
	if err != nil {
		return nil, err
	}
	include := func(addr editdoc.Address) bool {
		if addr.Sheet != req.Sheet {
			return false
		}
		for _, span := range rows[addr.Row] {
			if span.lo <= addr.Col && addr.Col <= span.hi {
				return true
			}
		}
		return false
	}
	return a.readEditGrid(ctx, doc, a.edits.withSourceCells(layout, doc), editRequest{Book: edit.Book, Revision: edit.Revision, Mode: "projection"}, include)
}
