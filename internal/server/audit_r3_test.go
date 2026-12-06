package server

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"excellens/internal/analysis"
	"excellens/internal/sourceview"
)

func TestAuditR3CalculatorOverflowAndFormulaBoundsAndODSBool(t *testing.T) {
	isolateTestStorage(t)
	odsPath := filepath.Join(t.TempDir(), "bool_calc.ods")
	f, err := os.Create(odsPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	e, _ := zw.Create("mimetype")
	_, _ = e.Write([]byte("application/vnd.oasis.opendocument.spreadsheet"))
	e, _ = zw.Create("content.xml")
	_, _ = e.Write([]byte(`<office:document-content xmlns:office="urn:oasis:names:tc:opendocument:xmlns:office:1.0" xmlns:table="urn:oasis:names:tc:opendocument:xmlns:table:1.0" xmlns:text="urn:oasis:names:tc:opendocument:xmlns:text:1.0"><office:body><office:spreadsheet><table:table table:name="S1"><table:table-row><table:table-cell office:value-type="boolean" office:boolean-value="true"><text:p>TRUE</text:p></table:table-cell></table:table-row></table:table></office:spreadsheet></office:body></office:document-content>`))
	_ = zw.Close()
	_ = f.Close()

	a, _ := recordOpen(t, odsPath)
	wb := a.currentWorkbook()

	// 1. ODS lowercase "true" boolean cell must evaluate as TRUE in formula calculator.
	body, _ := json.Marshal(map[string]any{
		"expression":  "=IF(A1, 42, 0)",
		"workbookKey": wb.Fingerprint,
		"sheet":       "S1",
	})
	req := httptest.NewRequest(http.MethodPost, "/api/calculator/formula", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	a.handleCalculatorFormula(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"42"`) {
		t.Fatalf("ODS boolean formula evaluation failed: %d %s", rec.Code, rec.Body.String())
	}

	// 2. End-row exceeding XLSX workbook max rows (1,048,576) must fail with referenceOutRange.
	xlsxFile := editWorkbookFixture(t, map[string]string{"Main": `<sheetData><row r="1"><c r="A1"><v>1</v></c></row></sheetData>`}, "", "")
	aXLSX, _ := recordOpen(t, xlsxFile)
	badBody, _ := json.Marshal(map[string]any{
		"expression":  "=SUM(A1:A1048577)",
		"workbookKey": aXLSX.currentWorkbook().Fingerprint,
		"sheet":       "Main",
	})
	reqBad := httptest.NewRequest(http.MethodPost, "/api/calculator/formula", bytes.NewReader(badBody))
	recBad := httptest.NewRecorder()
	aXLSX.handleCalculatorFormula(recBad, reqBad)
	if recBad.Code == 200 || !strings.Contains(recBad.Body.String(), "引用超出范围") {
		t.Fatalf("expected out-of-bounds range endRow error, got %d %s", recBad.Code, recBad.Body.String())
	}
}

func TestAuditR3SavedSQLResultTypesInRecipesAndComposition(t *testing.T) {
	isolateTestStorage(t)
	sXML := `<sheetData>` +
		`<row r="1"><c r="A1" t="inlineStr"><is><t>code</t></is></c><c r="B1" t="inlineStr"><is><t>num</t></is></c></row>` +
		`<row r="2"><c r="A2" t="inlineStr"><is><t>123</t></is></c><c r="B2"><v>1</v></c></row>` +
		`<row r="3"><c r="A3" t="inlineStr"><is><t>123</t></is></c><c r="B3"><v>0</v></c></row>` +
		`<row r="4"><c r="A4" t="inlineStr"><is><t>123</t></is></c><c r="B4"><v>0</v></c></row>` +
		`</sheetData>`
	file := editWorkbookFixture(t, map[string]string{"Main": sXML}, "", "")
	a, _ := recordOpen(t, file)
	wb := a.currentWorkbook()
	book := sourceBookID(wb)

	// Save SQL result where col 0 ('code') has kind 't' ("123") and col 1 ('avg_v') has kind 'n' ("1/3").
	saved := decodeResponse[sheetSQLResult](t, sqlHTTP(t, a, sheetSQLRequest{
		Book:   book,
		Sheet:  "Main",
		SQL:    "SELECT code, AVG(num) AS avg_v FROM Main GROUP BY code",
		Output: "analysis",
		Name:   "SQLTyped",
	}))
	if saved.SourceID == "" {
		t.Fatalf("expected saved SQL result sheet, got %+v", saved)
	}

	ws, err := a.loadAnalysis(wb)
	if err != nil {
		t.Fatal(err)
	}
	scratchSource := saved.SourceID
	if !strings.HasPrefix(scratchSource, "scratch:") {
		scratchSource = "scratch:" + scratchSource
	}
	sh := ws.Sheet(strings.TrimPrefix(scratchSource, "scratch:"))
	if sh == nil || !sh.SQLResult {
		t.Fatalf("saved SQL sheet missing: %+v", sh)
	}
	stamp := analysisSheetStamp(sh)

	// recipeTargetSchema must NOT coerce 't' column "123" into numeric, and MUST treat 'n' "1/3" as numeric.
	schema, err := a.recipeTargetSchema(context.Background(), wb, reconcileSourceRef{
		Book:   book,
		Source: scratchSource,
		Stamp:  stamp,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(schema.Fields) != 2 || schema.Fields[0].Mask != uint16(recipeText) || schema.Fields[1].Mask != uint16(recipeNumber) {
		t.Fatalf("recipeTargetSchema lost SQL cell types: f0=%d f1=%d", schema.Fields[0].Mask, schema.Fields[1].Mask)
	}

	saved2 := decodeResponse[sheetSQLResult](t, sqlHTTP(t, a, sheetSQLRequest{
		Book:   book,
		Sheet:  "Main",
		SQL:    "SELECT code, AVG(num) AS avg_v FROM Main GROUP BY code",
		Output: "analysis",
		Name:   "SQLTyped2",
	}))
	scratchSource2 := saved2.SourceID
	if !strings.HasPrefix(scratchSource2, "scratch:") {
		scratchSource2 = "scratch:" + scratchSource2
	}
	ws2, err := a.loadAnalysis(wb)
	if err != nil {
		t.Fatal(err)
	}
	sh2 := ws2.Sheet(strings.TrimPrefix(scratchSource2, "scratch:"))
	stamp2 := analysisSheetStamp(sh2)

	// Composition over saved SQL results must preserve 't' ("123" non-numeric) and 'n' ("1/3" exact 1/3).
	sqlInput := sourceview.AppendInput{
		Ref: sourceview.TableRef{
			Book:        book,
			Fingerprint: wb.Fingerprint,
			Source:      scratchSource,
			Stamp:       stamp,
		},
		Columns: []int{1, 2},
	}
	sqlInput2 := sourceview.AppendInput{
		Ref: sourceview.TableRef{
			Book:        book,
			Fingerprint: wb.Fingerprint,
			Source:      scratchSource2,
			Stamp:       stamp2,
		},
		Columns: []int{1, 2},
	}
	compDef := sourceview.Append{
		Version: 1,
		Name:    "联合",
		Inputs:  []sourceview.AppendInput{sqlInput, sqlInput2},
		Fields:  []string{"code", "avg_v"},
	}
	normDef, err := compDef.Normalized()
	if err != nil {
		t.Fatal(err)
	}
	a.cacheMu.RLock()
	compSnap, err := a.captureComposition(context.Background(), normDef)
	a.cacheMu.RUnlock()
	if err != nil {
		t.Fatal(err)
	}
	owner := ownCompositionAnalysisSource(wb, compSnap)
	defer owner.close()
	q := analysis.Query{
		Source:      "append:" + normDef.Digest(),
		Composition: &normDef,
		Metrics:     []analysis.Metric{{Field: "C1", Aggregate: "sum"}, {Field: "C2", Aggregate: "sum"}},
	}
	compSrc, err := a.compositionAnalysisSource(context.Background(), wb, q, nil, owner)
	if err != nil {
		t.Fatal(err)
	}
	defer compSrc.lease.close()
	if _, err := compositionAnalysisPreview(context.Background(), &compSrc); err != nil {
		t.Fatal(err)
	}
	if compSrc.fields[0].Numeric || !compSrc.fields[1].Numeric {
		t.Fatalf("compositionAnalysisPreview lost SQL cell types: %+v", compSrc.fields)
	}
	res, err := analysis.Run(context.Background(), q, compSrc.fields, compSrc.scan, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Two identical SQL inputs -> sum of 't' "123" is 0, sum of two 'n' "1/3" is "2/3".
	if len(res.MetricGrand) != 2 || res.MetricGrand[0].Exact != "0" || res.MetricGrand[1].Exact != "2/3" {
		t.Fatalf("compositionAnalysisSource coerced 't' or dropped 'n' 1/3: %+v", res.MetricGrand)
	}
}
