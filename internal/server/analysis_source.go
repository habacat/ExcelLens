package server

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"runtime"
	"strconv"
	"strings"

	"excellens/internal/analysis"
	"excellens/internal/formats"
	"excellens/internal/i18n"
	"excellens/internal/workbook"
)

// Fields and source scans share the same strict source snapshot. A sheet source
// never changes the workbook, while editable sheets are snapshotted from JSON.
type analysisSource struct {
	fields          []analysis.Field
	scan            analysis.Scan
	runSharded      func(ctx context.Context, q analysis.Query, path []string, isTree bool, progress func(int64)) (analysis.Result, error)
	total           int
	stamp           func() string
	truncatedFields bool
	lease           *analysisSourceSnapshot
}

func (s analysisSource) runQuery(ctx context.Context, q analysis.Query, path []string, isTree bool, plan *recipeRunPlan, progress func(int64)) (analysis.Result, error) {
	if plan == nil && s.runSharded != nil {
		return s.runSharded(ctx, q, path, isTree, progress)
	}
	scan := s.scan
	if plan != nil {
		scan = recipeScanInputs(scan, plan.Masks)
	}
	if isTree {
		return analysis.RunTreeLevel(ctx, q, s.fields, path, scan, progress)
	}
	return analysis.Run(ctx, q, s.fields, scan, progress)
}

// The observer is opt-in for recipe schema capture and guarded replay. Ordinary
// analysis keeps its existing source values and numeric interpretation.
type sourceCellObserver func(row int, cell workbook.CellData, numeric bool) error

func (a *App) source(wb *workbook.Workbook, source string, header int) (analysisSource, error) {
	return a.sourceObserved(wb, source, header, nil)
}

func (a *App) sourceObserved(wb *workbook.Workbook, source string, header int, observer sourceCellObserver) (analysisSource, error) {
	if strings.HasPrefix(source, "scratch:") {
		a.analysisMu.Lock()
		ws, err := a.loadAnalysis(wb)
		a.analysisMu.Unlock()
		if err != nil {
			return analysisSource{}, err
		}
		s := ws.Sheet(strings.TrimPrefix(source, "scratch:"))
		if s == nil {
			return analysisSource{}, i18n.Error("service.analysisSource.tableDoesNotExist")
		}
		fields := make([]analysis.Field, len(s.Columns))
		usedNames := make(map[string]bool, len(s.Columns))
		for i, name := range s.Columns {
			numeric, nonempty := 0, 0
			for j := 0; j < min(len(s.Rows), 48); j++ {
				if i < len(s.Rows[j]) && strings.TrimSpace(s.Rows[j][i]) != "" {
					nonempty++
					if v, _, _ := s.SourceValue(j, i); v.Numeric {
						numeric++
					}
				}
			}
			displayName := name
			if s.SQLResult {
				displayName = strings.TrimSpace(displayName)
				if displayName == "" {
					displayName = fmt.Sprintf("C%d", i+1)
				}
				if usedNames[displayName] {
					base := fmt.Sprintf("%s (C%d)", displayName, i+1)
					displayName = base
					for n := 2; usedNames[displayName]; n++ {
						displayName = fmt.Sprintf("%s (%d)", base, n)
					}
				}
				usedNames[displayName] = true
			}
			fields[i] = analysis.Field{ID: fmt.Sprintf("C%d", i+1), Column: i + 1, Name: displayName, Numeric: nonempty > 0 && numeric*10 >= nonempty*7}
		}
		scan := func(ctx context.Context, need []string, visit func(analysis.Record) error) error {
			for i, row := range s.Rows {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				vals := make(map[string]analysis.Value, len(need))
				for _, id := range need {
					col, _ := strconv.Atoi(strings.TrimPrefix(id, "C"))
					if col < 1 || col > len(row) {
						continue
					}
					v, typ, exists := s.SourceValue(i, col-1)
					if observer != nil {
						cell := workbook.CellData{Col: col, Raw: v.Text, Display: v.Display, Type: typ}
						if !exists {
							cell.SourceType = "null"
						}
						if err := observer(i+1, cell, v.Numeric); err != nil {
							return err
						}
					}
					vals[id] = v
				}
				if err := visit(analysis.Record{Number: i + 1, Values: vals}); err != nil {
					return err
				}
			}
			return nil
		}
		var runSharded func(ctx context.Context, q analysis.Query, path []string, isTree bool, progress func(int64)) (analysis.Result, error)
		if observer == nil {
			runSharded = func(ctx context.Context, q analysis.Query, path []string, isTree bool, progress func(int64)) (analysis.Result, error) {
				scanShard := func(shardCtx context.Context, _, _ int, neededFields []string, visit func(analysis.SlotRecord) error) error {
					cols := make([]int, len(neededFields))
					for i, id := range neededFields {
						col, _ := strconv.Atoi(strings.TrimPrefix(id, "C"))
						cols[i] = col
					}
					slotValues := make([]analysis.Value, len(neededFields))
					for i, row := range s.Rows {
						if i&63 == 0 && shardCtx.Err() != nil {
							return shardCtx.Err()
						}
						clear(slotValues)
						for slot, col := range cols {
							if col < 1 || col > len(row) {
								continue
							}
							v, _, _ := s.SourceValue(i, col-1)
							slotValues[slot] = v
						}
						if err := visit(analysis.SlotRecord{Number: i + 1, Values: slotValues}); err != nil {
							return err
						}
					}
					return shardCtx.Err()
				}
				if isTree {
					return analysis.RunTreeLevelSharded(ctx, q, fields, path, 1, scanShard, progress)
				}
				return analysis.RunSharded(ctx, q, fields, 1, scanShard, progress)
			}
		}
		// Hash row by row: a backup can restore different contents with the same
		// numeric revision. Avoid encoding a second whole worksheet in memory.
		stamp := func() string { return analysisSheetStamp(s) }
		return analysisSource{fields: fields, scan: scan, runSharded: runSharded, total: len(s.Rows), stamp: stamp}, nil
	}
	if !strings.HasPrefix(source, "wb:") {
		return analysisSource{}, i18n.Error("service.analysisSource.dataSourceFormatError")
	}
	meta, ok := wb.FindSheet(strings.TrimPrefix(source, "wb:"))
	if !ok {
		return analysisSource{}, i18n.Error("service.analysisSource.sourceWorksheetDoesNotExist")
	}
	idx := wb.GetCachedIndex(meta.Path)
	if idx == nil {
		return analysisSource{}, i18n.Error("service.analysisSource.sourceWorksheetNotIndexedYet")
	}
	if header < 1 || header > idx.MaxRow {
		return analysisSource{}, i18n.Error("service.analysisSource.invalidHeaderRowNumber")
	}
	cols := min(idx.MaxCol, analysis.MaxSourceColumns)
	if cols < 1 {
		return analysisSource{}, i18n.Error("service.analysisSource.sourceTableNoAnalyzableColumns")
	}
	pos := idx.FindRowOffset(header)
	var headerCells []workbook.CellData
	if pos < idx.RowCount() && idx.RowAt(pos).Number == header {
		row, err := wb.ReadRow(idx, pos, 1, cols)
		if err != nil {
			return analysisSource{}, err
		}
		headerCells = row.Cells
	}
	names := make(map[int]string, len(headerCells))
	for _, cell := range headerCells {
		names[cell.Col] = strings.TrimSpace(cell.Display)
	}
	fields := make([]analysis.Field, cols)
	usedNames := make(map[string]bool)
	for i := 0; i < cols; i++ {
		fields[i] = workbookAnalysisField(i+1, names[i+1], usedNames)
	}
	firstPos := idx.FindRowOffset(header + 1)
	totalRows := max(0, idx.RowCount()-firstPos)
	scan := func(ctx context.Context, need []string, visit func(analysis.Record) error) error {
		references := func(yield func(workbook.SourceRowReference) bool) {
			for i := firstPos; i < idx.RowCount(); i++ {
				if !yield(workbook.SourceRowReference{Number: idx.RowAt(i).Number, Position: i}) {
					return
				}
			}
		}
		return scanWorkbookAnalysisRows(ctx, wb, idx, iter.Seq[workbook.SourceRowReference](references), need, observer, visit)
	}
	var runSharded func(ctx context.Context, q analysis.Query, path []string, isTree bool, progress func(int64)) (analysis.Result, error)
	if observer == nil {
		capability, _ := formats.Lookup(wb.Format)
		textAmounts := capability.TextAmounts
		textClustering := capability.TextClustering
		runSharded = func(ctx context.Context, q analysis.Query, path []string, isTree bool, progress func(int64)) (analysis.Result, error) {
			_, needsDisplay, err := analysis.QueryNeededFields(q, fields, path...)
			if err != nil {
				return analysis.Result{}, err
			}
			shardCount := 1
			if wb.Format != "ods" && idx.ODSRuns() == nil && totalRows >= 16384 {
				maxShards := 4
				if totalRows >= 65536 {
					maxShards = 6
				}
				shardCount = max(1, min(runtime.GOMAXPROCS(0), maxShards))
			}
			scanShard := func(shardCtx context.Context, shardIndex, shards int, neededFields []string, visit func(analysis.SlotRecord) error) error {
				columns, colToSlot, colToSlotHigh, err := compileAnalysisSlots(neededFields, nil)
				if err != nil {
					return err
				}
				start := firstPos + int(int64(totalRows)*int64(shardIndex)/int64(shards))
				end := firstPos + int(int64(totalRows)*int64(shardIndex+1)/int64(shards))
				if start >= end {
					return shardCtx.Err()
				}
				slotValues := make([]analysis.Value, len(neededFields))
				needsNumeric := analysisSlotNeedsNumeric(q, neededFields)
				if wb.CanVisitDenseExternalRows(idx) {
					colSlots := make([]int, len(columns))
					for i, col := range columns {
						colSlots[i] = lookupAnalysisSlot(col, &colToSlot, colToSlotHigh)
					}
					memo := make([]denseTextMemo, len(neededFields))
					err = wb.VisitDenseExternalRowsContext(shardCtx, idx, start, end, columns, func(rowNumber int, raw [][]byte, present []bool) error {
						for i, slot := range colSlots {
							if slot < 0 {
								continue
							}
							if !present[i] {
								if slotValues[slot].Text != "" {
									slotValues[slot] = analysis.Value{}
								}
								continue
							}
							b := raw[i]
							if len(b) > 0 && len(slotValues[slot].Text) == len(b) && string(b) == slotValues[slot].Text {
								continue
							}
							slotValues[slot] = memo[slot].read(b, textAmounts, textClustering, needsNumeric[slot])
						}
						return visit(analysis.SlotRecord{Number: rowNumber, Values: slotValues})
					})
					if err == nil {
						err = shardCtx.Err()
					}
					return err
				}
				opts := workbook.RowReadOptions{
					FormatValue:    needsDisplay,
					IncludeFormula: false,
					OmitRef:        true,
					Columns:        columns,
				}
				memo := make([]analysisCellMemo, len(neededFields))
				err = wb.VisitRowRangeWithOptionsContext(shardCtx, idx, start, end, opts, func(row workbook.RowData) error {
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
				return analysis.RunTreeLevelSharded(ctx, q, fields, path, shardCount, scanShard, progress)
			}
			return analysis.RunSharded(ctx, q, fields, shardCount, scanShard, progress)
		}
	}
	return analysisSource{fields: fields, scan: scan, runSharded: runSharded, total: totalRows, stamp: func() string { return wb.Fingerprint }, truncatedFields: idx.MaxCol > analysis.MaxSourceColumns}, nil
}
func workbookAnalysisField(column int, name string, used map[string]bool) analysis.Field {
	letter := workbook.ColumnName(column)
	if name == "" {
		name = letter + " 列"
	}
	if used[name] {
		base := name + " · " + letter
		name = base
		for n := 2; used[name]; n++ {
			name = base + " (" + strconv.Itoa(n) + ")"
		}
	}
	used[name] = true
	return analysis.Field{ID: "C" + strconv.Itoa(column), Column: column, Name: name}
}

func (a *App) handleAnalysisFields(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	wb := requireAnalysisWorkbook(a, w)
	if wb == nil {
		return
	}
	source := r.URL.Query().Get("source")
	header := clamp(parseIntDefault(r.URL.Query().Get("headerRow"), 1), 1, formats.ExternalRows)
	release, err := a.acquireAnalysisQuerySlot(r.Context(), source, false)
	if err != nil {
		writeMessage(w, 408, "service.analysisSource.canceledReadingCombinedSources")
		return
	}
	defer release()
	a.cacheMu.RLock()
	defer a.cacheMu.RUnlock()
	s, err := a.sourceRequest(r.Context(), wb, source, header, r.URL.Query().Get("sourceId"))
	if err != nil {
		status := 400
		if strings.Contains(err.Error(), "尚未索引") {
			status = 409
		}
		writeFailure(w, status, err)
		return
	}
	defer s.close()
	// Sample up to eight actual rows across *all* 256 source columns. The
	// initial preview still transfers only 16 columns, but templates need the
	// numeric typing for fields beyond P. Reading eight rows directly avoids
	// running a whole 256-row scan batch on every schema inspection.
	sampled := make([]analysis.DrillRow, 0, 8)
	if s.lease != nil && s.lease.data.composition != nil {
		sampled, err = compositionAnalysisPreview(r.Context(), &s)
		if err != nil {
			writeFailure(w, 409, err)
			return
		}
		header = 0
	} else if s.lease != nil {
		sampled, err = scopedAnalysisPreview(r.Context(), wb, &s, header)
		if err != nil {
			writeFailure(w, 500, err)
			return
		}
	} else if strings.HasPrefix(source, "wb:") {
		meta, _ := wb.FindSheet(strings.TrimPrefix(source, "wb:"))
		idx := wb.GetCachedIndex(meta.Path)
		start := idx.FindRowOffset(header + 1)
		if start < idx.RowCount() {
			rows, readErr := wb.ReadRowsContext(r.Context(), idx, start, min(8, idx.RowCount()-start), 1, len(s.fields))
			if readErr != nil {
				writeFailure(w, 500, readErr)
				return
			}
			counts := make([]int, len(s.fields))
			numbers := make([]int, len(s.fields))
			textAmounts := workbookTextAmounts(wb)
			for _, row := range rows {
				first := make([]string, min(16, len(s.fields)))
				for _, c := range row.Cells {
					if c.Col < 1 || c.Col > len(s.fields) {
						continue
					}
					text := c.Raw
					if c.Type != "" && c.Type != "n" {
						text = c.Display
					}
					if strings.TrimSpace(text) != "" {
						counts[c.Col-1]++
						if _, ok := sourceCellExact(textAmounts, c); ok {
							numbers[c.Col-1]++
						}
					}
					if c.Col <= len(first) {
						first[c.Col-1] = c.Display
					}
				}
				sampled = append(sampled, analysis.DrillRow{Row: row.Number, Cells: first})
			}
			for i := range s.fields {
				s.fields[i].Numeric = counts[i] > 0 && numbers[i]*10 >= counts[i]*7
			}
		}
	} else {
		need := make([]string, 0, min(16, len(s.fields)))
		for _, f := range s.fields[:min(16, len(s.fields))] {
			need = append(need, f.ID)
		}
		err = s.scan(r.Context(), need, func(rec analysis.Record) error {
			cells := make([]string, len(need))
			for i, id := range need {
				v := rec.Values[id]
				if v.Display != "" {
					cells[i] = v.Display
				} else {
					cells[i] = v.Text
				}
			}
			sampled = append(sampled, analysis.DrillRow{Row: rec.Number, Cells: cells})
			if len(sampled) >= 8 {
				return errAnalysisSampleDone
			}
			return nil
		})
		if err != nil && !errors.Is(err, errAnalysisSampleDone) {
			writeFailure(w, 500, err)
			return
		}
	}
	response := map[string]any{"fields": s.fields, "preview": sampled, "totalRows": s.total, "headerRow": header, "truncatedFields": s.truncatedFields}
	if s.lease != nil {
		if s.lease.data.composition != nil {
			response["composition"] = s.lease.data.composition.data.plan.Definition()
		} else {
			response["sourceScope"] = s.lease.canonicalScope()
		}
	}
	// Replay adopts a schema only after confirming its completed source stamp.
	// Ordinary field previews do not hash the entire saved analysis table.
	if r.URL.Query().Get("stamp") == "1" {
		response["sourceStamp"] = s.stamp()
	}
	writeJSON(w, response)
}

var errAnalysisSampleDone = errors.New("preview complete")
