package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"excellens/internal/analysis"
	"excellens/internal/workbook"
)

func sqlOutputSheet(out sheetSQLResult, name string) (analysis.Sheet, error) {
	sheet := analysis.Sheet{SQLResult: true, Name: name, Columns: out.Columns, Rows: make([][]string, 0, len(out.Rows)), Kinds: make([]string, 0, len(out.Rows))}
	if out.More || len(out.Columns) > analysis.MaxSheetCols || len(out.Rows) > analysis.MaxSheetRows {
		return sheet, fmt.Errorf("result exceeds %d rows or %d columns; narrow the query or add LIMIT", analysis.MaxSheetRows, analysis.MaxSheetCols)
	}
	if out.Missing != 0 {
		return sheet, errors.New("query result contains formulas without saved values")
	}
	for _, name := range out.Columns {
		if !analysis.NameValid(name) {
			return sheet, errors.New("give long or empty output columns a shorter AS alias")
		}
	}
	for _, row := range out.Rows {
		if len(row.kinds) != len(out.Columns) || len(row.Values) != len(out.Columns) {
			return sheet, errors.New("inconsistent SQL result schema")
		}
		values := make([]string, len(row.Values))
		kinds := []byte(row.kinds)
		for i, v := range row.Values {
			if v == nil {
				kinds[i] = '0'
				continue
			}
			if !analysis.ValidCellText(*v) {
				return sheet, errors.New("SQL result cell exceeds worksheet limits")
			}
			values[i] = *v
		}
		sheet.Rows = append(sheet.Rows, values)
		sheet.Kinds = append(sheet.Kinds, string(kinds))
	}
	return sheet, nil
}

func sqlXLSX(sheet analysis.Sheet) ([]byte, error) {
	// OOXML disallows these control characters. Report them before the existing
	// report writer's display sanitization can change the user's data.
	valid := func(s string) bool {
		return utf8.ValidString(s) && strings.IndexFunc(s, func(r rune) bool { return r < 32 && r != 9 && r != 10 && r != 13 || r == 0xfffe || r == 0xffff }) < 0
	}
	for _, c := range sheet.Columns {
		if !valid(c) {
			return nil, errors.New("a header cannot be represented in XLSX")
		}
	}
	grid := analysis.PivotTable{Headers: sheet.Columns, Rows: sheet.Rows, SQLKinds: sheet.Kinds}
	for i, row := range sheet.Rows {
		for _, raw := range row {
			if !valid(raw) {
				return nil, fmt.Errorf("cell in result row %d cannot be represented in XLSX", i+1)
			}
		}
	}
	var buf bytes.Buffer
	if err := analysis.ExportPivotXLSX(&buf, grid); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
func (a *App) useSQLResult(w http.ResponseWriter, r *http.Request, wb *workbook.Workbook, req sheetSQLRequest, out sheetSQLResult) {
	if wb != nil && wb.SourceInfo.Incomplete && r.URL.Path == "/api/sheet/sql" {
		writeFailure(w, 409, errors.New("the workbook source is incomplete"))
		return
	}
	sheet, err := sqlOutputSheet(out, strings.TrimSpace(req.Name))
	if err != nil {
		writeFailure(w, 400, err)
		return
	}
	if req.Output == "xlsx" {
		body, err := sqlXLSX(sheet)
		if err != nil {
			writeFailure(w, 400, err)
			return
		}
		if r.Context().Err() != nil {
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet")
		w.Header().Set("Content-Disposition", `attachment; filename="ExcelLens-SQL.xlsx"`)
		_, _ = w.Write(body)
		return
	}
	if !analysis.NameValid(sheet.Name) {
		writeFailure(w, 400, errors.New("enter a result name of 1–80 characters"))
		return
	}
	digest := sha256.New()
	if err := json.NewEncoder(digest).Encode(sheet); err != nil {
		writeFailure(w, 400, err)
		return
	}
	sheet.ID = fmt.Sprintf("sql-%x", digest.Sum(nil)[:16])
	sheet.Updated = time.Now().UTC().Format(time.RFC3339)
	err = a.editAnalysis(wb, func(ws *analysis.Workspace) error {
		if err := r.Context().Err(); err != nil {
			return err
		}
		if ws.Sheet(sheet.ID) != nil {
			return nil
		}
		if len(ws.Sheets) >= analysis.MaxSheets {
			return errors.New("analysis worksheet limit reached")
		}
		ws.Sheets = append(ws.Sheets, sheet)
		return nil
	})
	if err != nil {
		writeFailure(w, 409, err)
		return
	}
	writeJSON(w, sheetSQLResult{sqlPage: sqlPage{Columns: out.Columns, Rows: []sqlResultRow{}}, Command: "SELECT", SourceID: sheet.ID, Plan: out.Plan})
}
