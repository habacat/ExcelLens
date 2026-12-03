package server

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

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
		if len(row.Kinds) != len(out.Columns) || len(row.Values) != len(out.Columns) {
			return sheet, errors.New("inconsistent SQL result schema")
		}
		values := make([]string, len(row.Values))
		kinds := row.Kinds
		var corrected []byte
		for i, v := range row.Values {
			if v == nil {
				if kinds[i] != '0' {
					if corrected == nil {
						corrected = []byte(kinds)
					}
					corrected[i] = '0'
				}
				continue
			}
			if !analysis.ValidCellText(*v) {
				return sheet, errors.New("SQL result cell exceeds worksheet limits")
			}
			values[i] = *v
		}
		sheet.Rows = append(sheet.Rows, values)
		if corrected != nil {
			kinds = string(corrected)
		}
		sheet.Kinds = append(sheet.Kinds, kinds)
	}
	return sheet, nil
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
	if !analysis.NameValid(sheet.Name) {
		writeFailure(w, 400, errors.New("enter a result name of 1–80 characters"))
		return
	}
	content, err := sheet.SQLResultDigest()
	if err != nil {
		writeFailure(w, 400, err)
		return
	}
	key := struct {
		Name, Content string
		Origin        *analysis.SQLLineage
	}{Name: sheet.Name, Content: content}
	if out.lineage != nil {
		lineage := *out.lineage
		lineage.ResultSHA256 = key.Content
		sheet.Lineage = &lineage
		origin := lineage
		if origin.Engine == "worksheet" {
			origin.ExecutedAt = ""
		}
		key.Origin = &origin
	}
	digest := sha256.New()
	if err := json.NewEncoder(digest).Encode(key); err != nil {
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
