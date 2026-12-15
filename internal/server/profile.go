package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"math/big"
	"net/http"
	"slices"
	"strings"

	"excellens/internal/analysis"
	"excellens/internal/formats"
	"excellens/internal/i18n"
	"excellens/internal/workbook"
)

type profileRequest struct {
	analysisSelectionCoordinates
	WorkbookKey         string `json:"workbookKey,omitempty"`
	Book                string `json:"book,omitempty"`
	BindingViewID       string `json:"bindingViewId,omitempty"`
	BindingFilterID     string `json:"bindingFilterId,omitempty"`
	Sheet               string `json:"sheet"`
	Start               string `json:"start"`
	End                 string `json:"end"`
	FilterID            string `json:"filterId"`
	IncludeDistribution bool   `json:"includeDistribution,omitempty"`
}

type valueFrequency struct {
	Value string `json:"value"`
	Count int64  `json:"count"`
}
type profileReport struct {
	profileRequest
	Range           string                        `json:"range"`
	Rows            int                           `json:"rows"`
	FirstColumn     int                           `json:"firstColumn"`
	LastColumn      int                           `json:"lastColumn"`
	Total           int64                         `json:"total"`
	NonEmpty        int64                         `json:"nonEmpty"`
	Blank           int64                         `json:"blank"`
	Number          int64                         `json:"number"`
	Text            int64                         `json:"text"`
	Formulas        int64                         `json:"formulas"`
	CacheMissing    int64                         `json:"cacheMissing"`
	Errors          int64                         `json:"errors"`
	Sum             string                        `json:"sum"`
	Average         string                        `json:"average"`
	Minimum         string                        `json:"minimum"`
	Maximum         string                        `json:"maximum"`
	SumExact        string                        `json:"sumExact"`
	AverageExact    string                        `json:"averageExact"`
	MinimumExact    string                        `json:"minimumExact"`
	MaximumExact    string                        `json:"maximumExact"`
	Unique          int                           `json:"unique"`
	UniqueTruncated bool                          `json:"uniqueTruncated"`
	TopValues       []valueFrequency              `json:"topValues"`
	ErrorRefs       []string                      `json:"errorRefs"`
	MissingRefs     []string                      `json:"missingRefs"`
	Filtered        bool                          `json:"filtered"`
	Warning         string                        `json:"warning,omitempty"`
	Distribution    *analysis.NumericDistribution `json:"distribution,omitempty"`
}

var errProfileCapacity = i18n.Error("service.profile.selectedContentExceedsDataInsight")

// Explicit inspection retains exact original types and one immutable source
// scope. Distribution adds external sorting only when the caller requests it.
func (a *App) handleProfile(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	defer r.Body.Close()
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, formats.ProfileRequestBytes))
	var req profileRequest
	if err != nil || decodeSavedConfig(data, &req) != nil || req.ExcludeThroughRow < 0 || req.ExcludeThroughRow > 30 || req.IncludeDistribution && (req.WorkbookKey == "" || req.Book == "" || req.BindingViewID == "") || req.BindingFilterID != "" && req.BindingViewID == "" {
		writeMessage(w, 400, "service.profile.analysisParametersInvalidReselectRange")
		return
	}
	wb := a.currentWorkbook()
	if wb == nil {
		writeMessage(w, 409, "service.profile.openWorkbookFirst")
		return
	}
	if req.WorkbookKey != "" && req.WorkbookKey != wb.Fingerprint || req.Book != "" && req.Book != sourceBookID(wb) {
		writeMessage(w, 409, "service.profile.analysisSourceSwitchedReopenData")
		return
	}
	releaseCapture := a.lockCacheRead()
	defer releaseCapture()
	meta, ok := wb.FindSheet(req.Sheet)
	if !ok {
		writeMessage(w, 404, "service.profile.unableFindWorksheet")
		return
	}
	idx := wb.GetCachedIndex(meta.Path)
	if idx == nil {
		writeMessage(w, 409, "service.profile.openIndexThisWorksheetFirst")
		return
	}
	first, row1, e1 := workbook.ParseCellRef(req.Start)
	last, row2, e2 := workbook.ParseCellRef(req.End)
	if e1 != nil || e2 != nil {
		writeMessage(w, 400, "service.profile.selectValidCellRange")
		return
	}
	first, last = min(first, last), max(first, last)
	if first > idx.MaxCol {
		writeMessage(w, 400, "service.profile.selectionExceedsValidColumnRange")
		return
	}
	last = min(last, idx.MaxCol)
	if req.ViewID != "" && req.BindingViewID != "" && req.ViewID != req.BindingViewID {
		writeMessage(w, 409, "service.profile.selectionViewChangedReselect")
		return
	}
	snapshot, err := a.selectionSnapshot(wb, idx, meta.Path, req.FilterID, req.ViewID)
	if err != nil {
		writeFailure(w, 409, err)
		return
	}
	defer snapshot.close()
	var binding selectionSnapshot
	if req.BindingViewID != "" {
		binding, err = a.selectionSnapshot(wb, idx, meta.Path, req.BindingFilterID, req.BindingViewID)
		if err != nil {
			writeFailure(w, 409, err)
			return
		}
		defer binding.close()
	}
	unpin := a.pinWorkbooks(wb)
	defer unpin()
	current := func() error {
		if err := r.Context().Err(); err != nil {
			return err
		}
		a.mu.RLock()
		valid := a.wb == wb && !a.maintenance && wb.GetCachedIndex(meta.Path) == idx
		for _, bound := range []selectionSnapshot{snapshot, binding} {
			if bound.visible != nil {
				view := a.rowViews[bound.visible.data.id]
				valid = valid && view != nil && view.data == bound.visible.data
			}
		}
		a.mu.RUnlock()
		if !valid {
			return i18n.Error("service.profile.analysisSourceOrViewChanged")
		}
		return wb.CheckSourceUnchanged()
	}
	releaseCapture()
	releaseQuery, err := a.lockQueryRead(r.Context())
	if err != nil {
		return
	}
	defer releaseQuery()
	if err := current(); err != nil {
		if r.Context().Err() == nil {
			writeFailure(w, 409, err)
		}
		return
	}
	rows, count, err := profileSelectionRows(idx, snapshot, row1, row2, req.analysisSelectionCoordinates)
	if err != nil {
		writeFailure(w, 400, err)
		return
	}
	if int64(count)*int64(last-first+1) > formats.ProfileCells {
		writeMessage(w, 400, "service.profile.currentSelectionCoversMoreThan")
		return
	}
	result, err := readProfile(r.Context(), wb, idx, req, rows, count, first, last)
	if err == nil {
		remaining := formats.ProfileResultBytes - 16384
		for _, value := range result.TopValues {
			if !jsonTextFits(value.Value, &remaining) {
				err = errProfileCapacity
				break
			}
		}
	}
	if err == nil {
		data, err = json.Marshal(result)
		if len(data) > formats.ProfileResultBytes {
			err = errProfileCapacity
		}
	}
	if changed := current(); changed != nil {
		if r.Context().Err() == nil {
			writeFailure(w, 409, changed)
		}
		return
	}
	if err != nil {
		status := 500
		if errors.Is(err, errProfileCapacity) {
			status = 413
		}
		writeMessage(w, status, "service.profile.dataAnalysisFailed", i18n.Args{"detail": err})
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(data)
}

// Typed source ranges intersect the complete filter set in source order.
// Captured visual selections keep paired endpoints and frozen semantics.
// Neither path allocates an array proportional to the selected row count.
func profileSelectionRows(idx *workbook.SheetIndex, snapshot selectionSnapshot, row1, row2 int, coords analysisSelectionCoordinates) (iter.Seq[workbook.SourceRowReference], int, error) {
	visual := coords.ViewID != "" || coords.VisualStart != 0 || coords.VisualEnd != 0 || coords.ExcludeThroughRow != 0
	if visual && snapshot.filter == nil && snapshot.visible == nil {
		return nil, 0, i18n.Error("service.profile.visibleSelectionLacksValidFiltering")
	}
	if coords.ViewID != "" && (snapshot.visible == nil || snapshot.visible.data.id != coords.ViewID) {
		return nil, 0, i18n.Error("service.profile.visibleRowViewsHaveBecome")
	}
	if visual || snapshot.filter == nil {
		view, err := newSelectionRowView(idx, snapshot.filter, coords.ExcludeThroughRow, snapshot.visible)
		if err != nil {
			return nil, 0, err
		}
		plan, err := view.plan(row1, row2, coords.VisualStart, coords.VisualEnd)
		if err != nil {
			return nil, 0, err
		}
		if plan.Len() < 1 {
			return nil, 0, errSelectionLimit
		}
		return plan.Rows(), plan.Len(), nil
	}
	lo, hi := min(row1, row2), max(row1, row2)
	if lo < 1 || hi > workbook.MaxRowsForIndex(idx) || snapshot.filter.Rows.SourceRows() != idx.RowCount() {
		return nil, 0, i18n.Error("service.profile.analysisRangeOrFilterSource")
	}
	set := snapshot.filter.Rows.Set()
	start, end := set.LowerBound(idx.FindRowOffset(lo)), set.LowerBound(idx.FindRowOffset(hi+1))
	return func(yield func(workbook.SourceRowReference) bool) {
		for at := start; at < end; at++ {
			position := set.At(at)
			if !yield(workbook.SourceRowReference{Number: idx.RowAt(position).Number, Position: position}) {
				return
			}
		}
	}, end - start, nil
}

func readProfile(ctx context.Context, wb *workbook.Workbook, idx *workbook.SheetIndex, req profileRequest, rows iter.Seq[workbook.SourceRowReference], count, first, last int) (*profileReport, error) {
	var sourceBytes int64
	for ref := range rows {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if ref.Position < 0 {
			continue
		}
		size, err := sourceRowByteLength(idx, ref.Position)
		if err != nil {
			return nil, err
		}
		if size > formats.ProfileSourceRowBytes || size > formats.ProfileSourceBytes-sourceBytes {
			return nil, errProfileCapacity
		}
		sourceBytes += size
	}
	report := &profileReport{profileRequest: req, Range: fmt.Sprintf("%s:%s", req.Start, req.End), Rows: count, FirstColumn: first, LastColumn: last, Total: int64(count) * int64(last-first+1), Filtered: req.FilterID != "", TopValues: []valueFrequency{}, ErrorRefs: []string{}, MissingRefs: []string{}}
	freq := make(map[string]int64)
	var frequencyBytes int64
	limited := false
	textBytes := int64(0)
	textAmounts := workbookTextAmounts(wb)
	var stats analysis.ExactStats
	scan := func(ctx context.Context, emit func(workbook.KeyRecord) error) error {
		return wb.VisitBorrowedRowsByReferencesContext(ctx, idx, rows, first, last, workbook.RowReadOptions{FormatValue: true, IncludeFormula: true}, func(row workbook.RowData) error {
			for _, cell := range row.Cells {
				if err := ctx.Err(); err != nil {
					return err
				}
				for _, text := range []string{cell.Raw, cell.Display, cell.Formula} {
					if int64(len(text)) > formats.ProfileTextBytes-textBytes {
						return errProfileCapacity
					}
					textBytes += int64(len(text))
				}
				if cell.Raw == "" && !cell.HasFormula {
					continue
				}
				report.NonEmpty++
				if cell.HasFormula {
					report.Formulas++
					if cell.CacheMissing {
						report.CacheMissing++
						if len(report.MissingRefs) < 18 {
							report.MissingRefs = append(report.MissingRefs, cell.Ref)
						}
					}
				}
				if cell.Type == "e" {
					report.Errors++
					if len(report.ErrorRefs) < 18 {
						report.ErrorRefs = append(report.ErrorRefs, cell.Ref)
					}
				}
				if n, ok := sourceCellExact(textAmounts, cell); ok {
					stats.Add(row.Number, n)
					if emit != nil {
						if err := emit(workbook.KeyRecord{Position: int(stats.Count - 1), Key: n.Rat().RatString()}); err != nil {
							return err
						}
					}
				} else {
					report.Text++
				}
				if cell.CacheMissing {
					continue
				}
				v := cell.Display
				if freq[v] > 0 {
					freq[v]++
				} else if len(freq) < formats.ProfileDistinct && frequencyBytes+int64(len(v))+64 <= formats.ProfileFrequencyBytes {
					freq[strings.Clone(v)] = 1
					frequencyBytes += int64(len(v)) + 64
				} else {
					limited = true
				}
			}
			return nil
		})
	}
	var err error
	if req.IncludeDistribution {
		var distribution *analysis.SortedDistribution
		err = workbook.SortRationalKeyStream(ctx, wb.CacheDir, int(report.Total), formats.ProfileSortMemoryBytes, scan, func(record workbook.KeyRecord) error {
			if distribution == nil {
				var err error
				distribution, err = analysis.NewSortedDistribution(stats.Count, stats.Minimum.Rat(), stats.Maximum.Rat(), formats.ProfileHistogramBins)
				if err != nil {
					return err
				}
			}
			value, ok := new(big.Rat).SetString(record.Key)
			if !ok {
				return i18n.Error("service.profile.ineffectivePreciseSortingResults")
			}
			return distribution.AddSorted(value)
		}, nil)
		if err == nil {
			if distribution == nil {
				distribution, err = analysis.NewSortedDistribution(0, nil, nil, formats.ProfileHistogramBins)
			}
			if err == nil {
				report.Distribution, err = distribution.Finish()
			}
		}
	} else {
		err = scan(ctx, nil)
	}
	if err != nil {
		return nil, err
	}
	report.Number = stats.Count
	report.Blank = report.Total - report.NonEmpty
	sum := stats.Sum.Rat()
	report.Sum = selectionRatText(sum)
	report.SumExact = analysis.ExactDecimalString(sum)
	if report.Number > 0 {
		minimum, maximum := stats.Minimum.Rat(), stats.Maximum.Rat()
		average := new(big.Rat).Quo(sum, big.NewRat(report.Number, 1))
		report.Average = selectionRatText(average)
		report.Minimum = selectionRatText(minimum)
		report.Maximum = selectionRatText(maximum)
		report.AverageExact = analysis.ExactDecimalString(average)
		report.MinimumExact = analysis.ExactDecimalString(minimum)
		report.MaximumExact = analysis.ExactDecimalString(maximum)
	}
	report.Unique, report.UniqueTruncated = len(freq), limited
	report.TopValues = profileTopValues(freq)
	if limited {
		report.Warning = "常见值及不同值数量只覆盖已纳入的值；数值统计覆盖完整选区。"
	}
	return report, nil
}

// Only 12 values are displayed. Keep the prefix in report order so omitted
// values cannot retain the entire frequency table through a backing array.
func profileTopValues(freq map[string]int64) []valueFrequency {
	before := func(a, b valueFrequency) int {
		if a.Count > b.Count {
			return -1
		}
		if a.Count < b.Count {
			return 1
		}
		return strings.Compare(a.Value, b.Value)
	}
	top := make([]valueFrequency, 0, min(len(freq), formats.ProfileTopValues))
	for value, count := range freq {
		entry := valueFrequency{Value: value, Count: count}
		if len(top) == formats.ProfileTopValues && before(entry, top[len(top)-1]) >= 0 {
			continue
		}
		at, _ := slices.BinarySearchFunc(top, entry, before)
		if len(top) < formats.ProfileTopValues {
			top = append(top, valueFrequency{})
		}
		copy(top[at+1:], top[at:])
		top[at] = entry
	}
	return top
}
