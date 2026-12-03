package server

import (
	"context"
	"iter"
	"sort"
	"strconv"
	"strings"

	"excellens/internal/analysis"
	"excellens/internal/formats"
	"excellens/internal/i18n"
	"excellens/internal/sourceview"
	"excellens/internal/workbook"
)

func makeAnalysisValue(textAmounts, textClustering bool, cell workbook.CellData) analysis.Value {
	ex, numeric := sourceCellExact(textAmounts, cell)
	text := cell.Raw
	if !numeric {
		text = cell.Display
	}
	textual := textClustering && !numeric && (cell.Type == "s" || cell.Type == "str" || cell.Type == "inlineStr")
	v := analysis.Value{
		Text:         text,
		Display:      cell.Display,
		Numeric:      numeric,
		MissingCache: cell.CacheMissing,
		Textual:      textual,
	}
	if numeric {
		v.SetExact(ex)
	}
	return v
}

const analysisCellMemoSize = 16

type analysisCellMemoEntry struct {
	raw, display, kind, source string
	missing, valid             bool
	value                      analysis.Value
}

// A column often repeats a small working set of labels or amounts across rows.
// A 16-entry direct-mapped cache keeps hit rates high even when dimension
// categories or amounts cycle across rows (e.g. Group0..Group3, Batch0..Batch1).
type analysisCellMemo struct {
	entries [analysisCellMemoSize]analysisCellMemoEntry
}

func hashAnalysisCellKey(raw, kind, source string, missing bool) uint32 {
	const (
		offset32 = uint32(2166136261)
		prime32  = uint32(16777619)
	)
	h := offset32 ^ uint32(len(raw))
	for i := 0; i < len(raw); i++ {
		h ^= uint32(raw[i])
		h *= prime32
	}
	if len(kind) > 0 {
		h ^= uint32(kind[0]) | (uint32(len(kind)) << 8)
		h *= prime32
	}
	if len(source) > 0 {
		h ^= uint32(source[0]) | (uint32(len(source)) << 8)
		h *= prime32
	}
	if missing {
		h ^= 0x9e3779b9
		h *= prime32
	}
	return h ^ (h >> 16)
}

func (m *analysisCellMemo) read(cell *workbook.CellData, amounts, clustering, needNumeric bool) analysis.Value {
	if !needNumeric && (cell.Display == cell.Raw || cell.Raw == "" || cell.CacheMissing) {
		return analysis.Value{
			Text:         cell.Display,
			Display:      cell.Display,
			MissingCache: cell.CacheMissing,
		}
	}
	idx := hashAnalysisCellKey(cell.Raw, cell.Type, cell.SourceType, cell.CacheMissing) & (analysisCellMemoSize - 1)
	e := &m.entries[idx]
	if e.valid && e.raw == cell.Raw && e.display == cell.Display && e.kind == cell.Type && e.source == cell.SourceType && e.missing == cell.CacheMissing {
		return e.value
	}
	v := makeAnalysisValue(amounts, clustering, *cell)
	if len(cell.Raw)+len(cell.Display) <= 256 {
		*e = analysisCellMemoEntry{raw: cell.Raw, display: cell.Display, kind: cell.Type, source: cell.SourceType, missing: cell.CacheMissing, valid: true, value: v}
	}
	return v
}

const denseTextMemoSize = 16

type denseTextMemoEntry struct {
	key   string
	valid bool
	value analysis.Value
}

// denseTextMemo caches parsed analysis.Value results per column slot keyed by
// borrowed raw UTF-8 cell bytes, avoiding string allocation and ExactNum
// parsing on repeating dimension labels and amounts in dense external rows.
type denseTextMemo struct {
	entries [denseTextMemoSize]denseTextMemoEntry
}

func hashDenseTextBytes(raw []byte) uint32 {
	const (
		offset32 = uint32(2166136261)
		prime32  = uint32(16777619)
	)
	h := offset32 ^ uint32(len(raw))
	for i := 0; i < len(raw); i++ {
		h ^= uint32(raw[i])
		h *= prime32
	}
	return h ^ (h >> 16)
}

func makeDenseTextAnalysisValue(s string, textAmounts, textClustering bool) analysis.Value {
	if s == "" {
		return analysis.Value{}
	}
	var ex analysis.ExactNum
	var numeric bool
	if textAmounts {
		if v, ok := parseFastExactFixed(s, true); ok {
			ex, numeric = v, true
		} else {
			ex, numeric = analysis.ParseExactNum(s, true)
		}
	}
	v := analysis.Value{
		Text:    s,
		Display: s,
		Numeric: numeric,
		Textual: textClustering && !numeric,
	}
	if numeric {
		v.SetExact(ex)
	}
	return v
}

func (m *denseTextMemo) read(raw []byte, textAmounts, textClustering, needNumeric bool) analysis.Value {
	if len(raw) == 0 {
		return analysis.Value{}
	}
	idx := hashDenseTextBytes(raw) & (denseTextMemoSize - 1)
	e := &m.entries[idx]
	if e.valid && len(e.key) == len(raw) && string(raw) == e.key {
		return e.value
	}
	return m.readMiss(idx, raw, textAmounts, textClustering, needNumeric)
}

func (m *denseTextMemo) readMiss(idx uint32, raw []byte, textAmounts, textClustering, needNumeric bool) analysis.Value {
	s := string(raw)
	var v analysis.Value
	if !needNumeric {
		v = analysis.Value{
			Text:    s,
			Display: s,
			Textual: textClustering,
		}
	} else {
		v = makeDenseTextAnalysisValue(s, textAmounts, textClustering)
	}
	if len(s) <= 256 {
		m.entries[idx] = denseTextMemoEntry{key: s, valid: true, value: v}
	}
	return v
}

// analysisSlotNeedsNumeric reports, per neededFields slot, whether the query
// may read Value.Numeric, Value.Exact, or Value.Textual for that source field.
// Pure dimension / text-filter / count-only fields return false so the adapter
// skips sourceCellExact / ParseExactNum on those columns.
func analysisSlotNeedsNumeric(q analysis.Query, neededFields []string) []bool {
	need := make(map[string]bool, len(neededFields))
	if len(q.Metrics) == 0 {
		if q.Value != "" && q.Aggregate != "count" && q.Aggregate != "distinct" {
			need[q.Value] = true
		}
	} else {
		for _, m := range q.Metrics {
			switch m.Aggregate {
			case "count", "distinct":
			case "formula":
				if m.Field != "" {
					need[m.Field] = true
				}
				if m.Formula != "" {
					for _, ref := range analysis.ExtractExprFieldRefs(m.Formula) {
						need[ref] = true
					}
				}
			default:
				if m.Field != "" {
					need[m.Field] = true
				}
			}
		}
	}
	for _, f := range q.Filters {
		switch f.Op {
		case "gt", "gte", "lt", "lte", "between":
			need[f.Field] = true
		}
	}
	for _, f := range q.DashboardFilters {
		switch f.Op {
		case "gt", "gte", "lt", "lte", "between":
			need[f.Field] = true
		}
	}
	for _, t := range q.Transforms {
		if t.Source != "" {
			need[t.Source] = true
		}
		if t.Op == "expr" && t.Arg != "" {
			for _, ref := range analysis.ExtractExprFieldRefs(t.Arg) {
				need[ref] = true
			}
		}
	}
	out := make([]bool, len(neededFields))
	for i, id := range neededFields {
		out[i] = need[id]
	}
	return out
}

func compileAnalysisSlots(needed []string, selection *sourceview.Selection) ([]int, [257]int, map[int]int, error) {
	var colToSlot [257]int
	for i := range colToSlot {
		colToSlot[i] = -1
	}
	var colToSlotHigh map[int]int
	columns := make([]int, 0, len(needed))
	for slot, id := range needed {
		if !strings.HasPrefix(id, "C") {
			continue
		}
		column, err := strconv.Atoi(strings.TrimPrefix(id, "C"))
		if err != nil || column < 1 || column > formats.ExcelColumns {
			continue
		}
		if selection != nil && (column < selection.StartColumn || column > selection.EndColumn) {
			return nil, colToSlot, nil, i18n.Error("service.analysisSourceRead.analyzedFieldsNotWithinCaptured")
		}
		if column < len(colToSlot) {
			if colToSlot[column] < 0 {
				colToSlot[column] = slot
				columns = append(columns, column)
			}
		} else {
			if colToSlotHigh == nil {
				colToSlotHigh = make(map[int]int)
			}
			if _, exists := colToSlotHigh[column]; !exists {
				colToSlotHigh[column] = slot
				columns = append(columns, column)
			}
		}
	}
	if len(columns) > analysis.MaxSourceFields {
		return nil, colToSlot, nil, i18n.Error("service.analysisSourceRead.maximumOriginalFieldsCanBe")
	}
	if len(columns) == 0 {
		if selection != nil {
			columns = []int{selection.StartColumn}
		} else {
			columns = []int{1}
		}
	} else {
		sort.Ints(columns)
	}
	return columns, colToSlot, colToSlotHigh, nil
}

func lookupAnalysisSlot(col int, colToSlot *[257]int, colToSlotHigh map[int]int) int {
	if col >= 0 && col < len(colToSlot) {
		return colToSlot[col]
	}
	if colToSlotHigh != nil {
		if slot, ok := colToSlotHigh[col]; ok {
			return slot
		}
	}
	return -1
}

func scanWorkbookAnalysisRows(ctx context.Context, wb *workbook.Workbook, idx *workbook.SheetIndex, rows iter.Seq[workbook.SourceRowReference], need []string, observer sourceCellObserver, visit func(analysis.Record) error) error {
	columns := make([]int, 0, len(need))
	seen := make(map[int]bool, len(need))
	for _, id := range need {
		if !strings.HasPrefix(id, "C") {
			continue
		}
		column, err := strconv.Atoi(strings.TrimPrefix(id, "C"))
		if err == nil && column >= 1 && column <= formats.ExcelColumns && !seen[column] {
			columns = append(columns, column)
			seen[column] = true
		}
	}
	if len(columns) == 0 {
		columns = []int{1}
	}
	if len(columns) > analysis.MaxSourceFields {
		return i18n.Error("service.analysisSourceRead.maximumOriginalFieldsCanBe")
	}
	sort.Ints(columns)
	ids := make(map[int]string, len(columns))
	for _, column := range columns {
		ids[column] = "C" + strconv.Itoa(column)
	}
	capability, _ := formats.Lookup(wb.Format)
	textAmounts := capability.TextAmounts
	textClustering := capability.TextClustering
	err := wb.VisitRowsByReferencesWithOptionsContext(ctx, idx, rows, columns[0], columns[len(columns)-1], workbook.RowReadOptions{FormatValue: true, OmitRef: true, Columns: columns}, func(row workbook.RowData) error {
		values := make(map[string]analysis.Value, len(row.Cells))
		for _, cell := range row.Cells {
			v := makeAnalysisValue(textAmounts, textClustering, cell)
			if observer != nil {
				if err := observer(row.Number, cell, v.Numeric); err != nil {
					return err
				}
			}
			values[ids[cell.Col]] = v
		}
		return visit(analysis.Record{Number: row.Number, Values: values})
	})
	if err == nil {
		err = ctx.Err()
	}
	return err
}

// A supplied runtime snapshot is an optimization over the durable scope, not
// an alternative source identity. A mismatch is rejected rather than widened.
// Caller holds cacheMu.RLock for the lifetime of the returned source. Rebuilding
// a saved filter without a borrowed snapshot also requires a query slot.
func (a *App) sourceQuery(ctx context.Context, wb *workbook.Workbook, q analysis.Query, observer sourceCellObserver, borrowed *analysisSourceSnapshot) (analysisSource, error) {
	if err := analysis.ValidateSource(q); err != nil {
		return analysisSource{}, err
	}
	if q.Composition != nil {
		return a.compositionAnalysisSource(ctx, wb, q, observer, borrowed)
	}
	if q.SourceScope == nil {
		if borrowed != nil {
			return analysisSource{}, i18n.Error("service.analysisSourceRead.analysisSourceSnapshotLacksRange")
		}
		return a.sourceObserved(wb, q.Source, q.HeaderRow, observer)
	}
	scope, err := normalizedAnalysisScope(wb, q.Source, *q.SourceScope)
	if err != nil {
		return analysisSource{}, err
	}
	var snapshot *analysisSourceSnapshot
	if borrowed != nil {
		if borrowed.isClosed() || borrowed.data.wb != wb || borrowed.data.source != q.Source || borrowed.data.scope.Digest() != scope.Digest() {
			return analysisSource{}, i18n.Error("service.analysisSourceRead.analysisSourceSnapshotDoesNot")
		}
		meta, found := wb.FindSheet(strings.TrimPrefix(q.Source, "wb:"))
		if !found || wb.GetCachedIndex(meta.Path) != borrowed.data.index {
			return analysisSource{}, i18n.Error("service.analysisSourceRead.analysisSourceIndexChanged")
		}
		snapshot, err = borrowed.retain()
	} else {
		snapshot, err = a.restoreAnalysisSource(ctx, wb, q.Source, scope)
	}
	if err != nil {
		return analysisSource{}, err
	}
	accepted := false
	defer func() {
		if !accepted {
			snapshot.close()
		}
	}()
	base, err := a.sourceObserved(wb, q.Source, q.HeaderRow, nil)
	if err != nil {
		return analysisSource{}, err
	}
	if selection := scope.Selection; selection != nil {
		names := make(map[string]bool, len(base.fields))
		for _, field := range base.fields {
			names[field.Name] = true
		}
		for column := len(base.fields) + 1; column <= selection.EndColumn; column++ {
			base.fields = append(base.fields, workbookAnalysisField(column, "", names))
		}
		base.fields = base.fields[selection.StartColumn-1 : selection.EndColumn]
		base.truncatedFields = false
	}
	total, err := snapshot.countAfter(ctx, q.HeaderRow)
	if err != nil {
		return analysisSource{}, err
	}
	base.total = total
	base.stamp = func() string { return snapshot.data.scope.Digest() }
	base.lease = snapshot
	base.scan = func(ctx context.Context, need []string, visit func(analysis.Record) error) error {
		if selection := scope.Selection; selection != nil {
			if len(need) == 0 {
				need = []string{"C" + strconv.Itoa(selection.StartColumn)}
			}
			for _, id := range need {
				column, _ := strconv.Atoi(strings.TrimPrefix(id, "C"))
				if column > 0 && (column < selection.StartColumn || column > selection.EndColumn) {
					return i18n.Error("service.analysisSourceRead.analyzedFieldsNotWithinCaptured")
				}
			}
		}
		return scanWorkbookAnalysisRows(ctx, wb, snapshot.data.index, snapshot.rowsAfter(q.HeaderRow), need, observer, visit)
	}
	base.runSharded = nil
	if observer == nil {
		fields := base.fields
		selection := scope.Selection
		headerRow := q.HeaderRow
		capability, _ := formats.Lookup(wb.Format)
		textAmounts := capability.TextAmounts
		textClustering := capability.TextClustering
		base.runSharded = func(ctx context.Context, query analysis.Query, path []string, isTree bool, progress func(int64)) (analysis.Result, error) {
			_, needsDisplay, err := analysis.QueryNeededFields(query, fields, path...)
			if err != nil {
				return analysis.Result{}, err
			}
			scanShard := func(shardCtx context.Context, _, _ int, neededFields []string, visit func(analysis.SlotRecord) error) error {
				columns, colToSlot, colToSlotHigh, err := compileAnalysisSlots(neededFields, selection)
				if err != nil {
					return err
				}
				opts := workbook.RowReadOptions{
					FormatValue:    needsDisplay,
					IncludeFormula: false,
					OmitRef:        true,
					Columns:        columns,
				}
				slotValues := make([]analysis.Value, len(neededFields))
				memo := make([]analysisCellMemo, len(neededFields))
				needsNumeric := analysisSlotNeedsNumeric(query, neededFields)
				err = wb.VisitRowsByReferencesWithOptionsContext(shardCtx, snapshot.data.index, snapshot.rowsAfter(headerRow), columns[0], columns[len(columns)-1], opts, func(row workbook.RowData) error {
					clear(slotValues)
					for i := range row.Cells {
						cell := &row.Cells[i]
						slot := lookupAnalysisSlot(cell.Col, &colToSlot, colToSlotHigh)
						if slot < 0 {
							continue
						}
						slotValues[slot] = memo[slot].read(cell, textAmounts, textClustering, needsNumeric[slot])
					}
					return visit(analysis.SlotRecord{Number: row.Number, Values: slotValues})
				})
				if err == nil {
					err = shardCtx.Err()
				}
				return err
			}
			if isTree {
				return analysis.RunTreeLevelSharded(ctx, query, fields, path, 1, scanShard, progress)
			}
			return analysis.RunSharded(ctx, query, fields, 1, scanShard, progress)
		}
	}
	accepted = true
	return base, nil
}

func (s analysisSource) close() { s.lease.close() }

func (job *analysisTask) closeSourceRows() {
	job.mu.Lock()
	source := job.SourceRows
	job.SourceRows = nil
	job.mu.Unlock()
	source.close()
}

// Callers keep the cache read lock and close the returned source after reading.
func (a *App) sourceRequest(ctx context.Context, wb *workbook.Workbook, source string, header int, id string) (analysisSource, error) {
	return a.sourceRequestObserved(ctx, wb, source, header, id, nil)
}

func (a *App) sourceRequestObserved(ctx context.Context, wb *workbook.Workbook, source string, header int, id string, observer sourceCellObserver) (analysisSource, error) {
	q := analysis.Query{Source: source, HeaderRow: header}
	var captured *analysisSourceSnapshot
	if strings.HasPrefix(source, "append:") {
		owner, err := a.borrowCompositionAnalysisSource(wb, source, id)
		if err != nil {
			return analysisSource{}, err
		}
		defer owner.close()
		q.HeaderRow = 0
		q, err = compositionAnalysisDefinition(q, owner)
		if err != nil {
			return analysisSource{}, err
		}
		return a.sourceQuery(ctx, wb, q, observer, owner)
	}
	if id != "" {
		var err error
		captured, err = a.analysisSourceSnapshot(id, wb)
		if err != nil {
			return analysisSource{}, err
		}
		defer captured.close()
		q.SourceScope = captured.canonicalScope()
	}
	return a.sourceQuery(ctx, wb, q, observer, captured)
}

func (a *App) sourceResult(ctx context.Context, wb *workbook.Workbook, q analysis.Query, id string) (analysisSource, error) {
	if id == "" {
		if q.Composition != nil {
			return analysisSource{}, i18n.Error("service.analysisSourceRead.openCombinedSourceDetailsFrom")
		}
		return a.sourceQuery(ctx, wb, q, nil, nil)
	}
	job := a.getAnalysisJob(id)
	if job == nil {
		return analysisSource{}, i18n.Error("service.analysisSourceRead.analysisResultsHaveExpiredRun")
	}
	job.mu.RLock()
	if job.Workbook != wb || job.Status != "done" || job.Query.Source != q.Source || job.Query.HeaderRow != q.HeaderRow || scopeDigest(job.Query) != scopeDigest(q) {
		job.mu.RUnlock()
		return analysisSource{}, i18n.Error("service.analysisSourceRead.analysisResultDoesNotMatch")
	}
	var captured *analysisSourceSnapshot
	var err error
	if job.SourceRows != nil {
		captured, err = job.SourceRows.retain()
	} else if q.SourceScope != nil || q.Composition != nil {
		err = i18n.Error("service.analysisSourceRead.sourceSnapshotAnalysisResultsReleased")
	}
	job.mu.RUnlock()
	if err != nil {
		return analysisSource{}, err
	}
	defer captured.close()
	return a.sourceQuery(ctx, wb, q, nil, captured)
}

func scopeDigest(q analysis.Query) string {
	if q.SourceScope == nil {
		return ""
	}
	return q.SourceScope.Digest()
}

func normalizedAnalysisScope(wb *workbook.Workbook, source string, input sourceview.Scope) (sourceview.Scope, error) {
	if wb == nil || !strings.HasPrefix(source, "wb:") || input.Fingerprint != wb.Fingerprint {
		return sourceview.Scope{}, i18n.Error("service.analysisSourceRead.analysisSourceRangeDoesNot")
	}
	capability, ok := formats.Lookup(wb.Format)
	if !ok {
		return sourceview.Scope{}, i18n.Error("service.analysisSourceRead.analysisSourceFormatInvalid")
	}
	scope, err := input.Normalized(capability.MaxRows, capability.MaxColumns)
	if err != nil {
		return sourceview.Scope{}, err
	}
	if scope.Selection != nil && scope.Selection.EndColumn > analysis.MaxSourceColumns {
		return sourceview.Scope{}, i18n.Error("service.analysisSourceRead.analysisSelectionExceedsFirstSource")
	}
	return scope, nil
}

func scopedAnalysisPreview(ctx context.Context, wb *workbook.Workbook, src *analysisSource, header int) ([]analysis.DrillRow, error) {
	columns := make([]int, len(src.fields))
	slots := make(map[int]int, len(columns))
	for i, f := range src.fields {
		columns[i] = f.Column
		slots[f.Column] = i
	}
	counts, numbers := make([]int, len(columns)), make([]int, len(columns))
	sampled := make([]analysis.DrillRow, 0, 8)
	rows := func(yield func(workbook.SourceRowReference) bool) {
		seen := 0
		for ref := range src.lease.rowsAfter(header) {
			if !yield(ref) {
				return
			}
			seen++
			if seen == 8 {
				return
			}
		}
	}
	textAmounts := workbookTextAmounts(wb)
	err := wb.VisitRowsByReferencesWithOptionsContext(ctx, src.lease.data.index, rows, columns[0], columns[len(columns)-1], workbook.RowReadOptions{FormatValue: true, OmitRef: true, Columns: columns}, func(row workbook.RowData) error {
		cells := make([]string, min(16, len(columns)))
		for _, cell := range row.Cells {
			slot, found := slots[cell.Col]
			if !found {
				continue
			}
			text := cell.Raw
			if cell.Type != "" && cell.Type != "n" {
				text = cell.Display
			}
			if strings.TrimSpace(text) != "" {
				counts[slot]++
				if _, ok := sourceCellExact(textAmounts, cell); ok {
					numbers[slot]++
				}
			}
			if slot < len(cells) {
				cells[slot] = cell.Display
			}
		}
		sampled = append(sampled, analysis.DrillRow{Row: row.Number, Cells: cells})
		return nil
	})
	if err != nil {
		return nil, err
	}
	for i := range src.fields {
		src.fields[i].Numeric = counts[i] > 0 && numbers[i]*10 >= counts[i]*7
	}
	return sampled, nil
}
