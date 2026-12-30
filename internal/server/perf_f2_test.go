package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"excellens/internal/analysis"
	"excellens/internal/checkpoint"
	"excellens/internal/editdoc"
	"excellens/internal/editfile"
	"excellens/internal/workbook"
)

func writeLargeShardedAnalysisXLSX(t *testing.T, path string, dataRows int) {
	t.Helper()
	var sheet bytes.Buffer
	sheet.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>`)
	sheet.WriteString(`<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData>`)
	sheet.WriteString(`<row r="1"><c r="A1" t="inlineStr"><is><t>Region</t></is></c><c r="B1" t="inlineStr"><is><t>Category</t></is></c><c r="C1" t="inlineStr"><is><t>Amount</t></is></c><c r="D1" t="inlineStr"><is><t>Date</t></is></c><c r="E1" t="inlineStr"><is><t>Code</t></is></c></row>`)
	regions := []string{"East", "West", "North", "South"}
	categories := []string{"Alpha", "Beta", "Gamma"}
	for i := 0; i < dataRows; i++ {
		r := i + 2
		region := regions[i%len(regions)]
		cat := categories[(i/len(regions))%len(categories)]
		// Mix positive, negative, decimal, and occasional text/missing-cache values.
		var amtCell string
		switch {
		case i%1000 == 17:
			amtCell = fmt.Sprintf(`<c r="C%d" t="inlineStr"><is><t>N/A</t></is></c>`, r)
		case i%1000 == 19:
			amtCell = fmt.Sprintf(`<c r="C%d"><f>A1+B1</f></c>`, r)
		case i%7 == 0:
			amtCell = fmt.Sprintf(`<c r="C%d"><v>-%d.%02d</v></c>`, r, (i%500)+1, i%100)
		default:
			amtCell = fmt.Sprintf(`<c r="C%d"><v>%d.%02d</v></c>`, r, (i%500)+1, i%100)
		}
		// Excel date serials spanning 2024-01-01 (45292) through 2024-03-31.
		serial := 45292 + (i % 90)
		code := fmt.Sprintf("00%04d", i%250)
		fmt.Fprintf(&sheet, `<row r="%d"><c r="A%d" t="inlineStr"><is><t>%s</t></is></c><c r="B%d" t="inlineStr"><is><t>%s</t></is></c>%s<c r="D%d" s="1"><v>%d</v></c><c r="E%d" t="inlineStr"><is><t>%s</t></is></c></row>`,
			r, r, region, r, cat, amtCell, r, serial, r, code)
	}
	sheet.WriteString(`</sheetData></worksheet>`)
	stylesXML := `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<styleSheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">
  <cellXfs count="2">
    <xf numFmtId="0" fontId="0" fillId="0" borderId="0"/>
    <xf numFmtId="14" fontId="0" fillId="0" borderId="0" applyNumberFormat="1"/>
  </cellXfs>
</styleSheet>`
	writeZipArchive(t, path, map[string]string{
		"xl/workbook.xml":            `<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><sheets><sheet name="Sales" sheetId="1" r:id="s1"/></sheets></workbook>`,
		"xl/_rels/workbook.xml.rels": `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="s1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet1.xml"/><Relationship Id="st1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/styles" Target="styles.xml"/></Relationships>`,
		"xl/styles.xml":              stylesXML,
		"xl/worksheets/sheet1.xml":   sheet.String(),
	})
}

func openAndIndexFirstSheet(t *testing.T, path string) *App {
	t.Helper()
	app, err := New()
	if err != nil {
		t.Fatal(err)
	}
	if err := app.OpenPath(path); err != nil {
		app.Close()
		t.Fatal(err)
	}
	wb := app.currentWorkbook()
	if wb == nil || len(wb.Sheets) == 0 {
		app.Close()
		t.Fatal("opened workbook has no sheets")
	}
	if _, err := wb.BuildIndex(wb.Sheets[0], nil, nil); err != nil {
		app.Close()
		t.Fatal(err)
	}
	return app
}

func TestShardedAnalysisParityXLSXAndCSV(t *testing.T) {
	isolateTestStorage(t)
	xlsxPath := filepath.Join(t.TempDir(), "sharded_20k.xlsx")
	const totalDataRows = 18000 // > 16384 sharding threshold
	writeLargeShardedAnalysisXLSX(t, xlsxPath, totalDataRows)

	app := openAndIndexFirstSheet(t, xlsxPath)
	defer app.Close()
	wb := app.currentWorkbook()

	src, err := app.source(wb, "wb:Sales", 1)
	if err != nil {
		t.Fatal(err)
	}
	defer src.close()
	if src.runSharded == nil {
		t.Fatal("expected sharded runner on wb: source")
	}

	queries := []struct {
		name   string
		query  analysis.Query
		path   []string
		isTree bool
	}{
		{
			name: "multi_metric_no_display",
			query: analysis.Query{
				Source:    "wb:Sales",
				HeaderRow: 1,
				Rows:      []string{"C1"},
				Columns:   []string{"C2"},
				Metrics: []analysis.Metric{
					{Field: "C3", Aggregate: "sum"},
					{Field: "C3", Aggregate: "average"},
					{Field: "C3", Aggregate: "min"},
					{Field: "C3", Aggregate: "max"},
					{Field: "C5", Aggregate: "distinct"},
					{Aggregate: "count"},
				},
				Precision: 2,
			},
		},
		{
			name: "date_display_transform_and_filter",
			query: analysis.Query{
				Source:    "wb:Sales",
				HeaderRow: 1,
				Rows:      []string{"D_month"},
				Value:     "C3",
				Aggregate: "sum",
				Transforms: []analysis.Transform{
					{ID: "D_month", Name: "Month", Source: "C4", Op: "yearmonth", Arg: "ymd"},
				},
				Filters: []analysis.Filter{
					{Field: "C1", Op: "eq", Value: "East"},
				},
				Precision: 2,
			},
		},
		{
			name: "tree_root",
			query: analysis.Query{
				Source:    "wb:Sales",
				HeaderRow: 1,
				Layout:    "tree",
				Rows:      []string{"C1", "C2"},
				Value:     "C3",
				Aggregate: "sum",
				Precision: 2,
			},
		},
		{
			name: "tree_child",
			query: analysis.Query{
				Source:    "wb:Sales",
				HeaderRow: 1,
				Layout:    "tree",
				Rows:      []string{"C1", "C2"},
				Value:     "C3",
				Aggregate: "sum",
				Precision: 2,
			},
			path:   []string{"West"},
			isTree: true,
		},
	}

	for _, tc := range queries {
		t.Run(tc.name, func(t *testing.T) {
			var want analysis.Result
			var err error
			if tc.isTree {
				want, err = analysis.RunTreeLevel(context.Background(), tc.query, src.fields, tc.path, src.scan, nil)
			} else {
				want, err = analysis.Run(context.Background(), tc.query, src.fields, src.scan, nil)
			}
			if err != nil {
				t.Fatalf("serial run failed: %v", err)
			}
			got, err := src.runQuery(context.Background(), tc.query, tc.path, tc.isTree, nil, nil)
			if err != nil {
				t.Fatalf("sharded run failed: %v", err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("sharded vs serial mismatch:\ngot =%+v\nwant=%+v", got, want)
			}
			if got.Scanned != totalDataRows {
				t.Fatalf("scanned = %d, want %d", got.Scanned, totalDataRows)
			}
		})
	}

	// CSV with accounting text amounts, leading-zero identifiers, and explicit "number" transform.
	csvPath := filepath.Join(t.TempDir(), "sharded_18k.csv")
	var csvBuf bytes.Buffer
	csvBuf.WriteString("Dept,Amount,Code,Note\n")
	for i := 0; i < totalDataRows; i++ {
		dept := "Ops"
		if i%2 == 0 {
			dept = "Sales"
		}
		amt := `"1,234.50"`
		if i%5 == 0 {
			amt = `"(234.50)"`
		}
		fmt.Fprintf(&csvBuf, "%s,%s,000%03d,office-%d\n", dept, amt, (i%99)+1, i%50)
	}
	if err := os.WriteFile(csvPath, csvBuf.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	csvApp := openAndIndexFirstSheet(t, csvPath)
	defer csvApp.Close()
	csvWB := csvApp.currentWorkbook()
	csvSrc, err := csvApp.source(csvWB, "wb:"+csvWB.Sheets[0].Name, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer csvSrc.close()

	csvQuery := analysis.Query{
		Source:    "wb:" + csvWB.Sheets[0].Name,
		HeaderRow: 1,
		Rows:      []string{"C1"},
		Transforms: []analysis.Transform{
			{ID: "D_code_num", Name: "CodeNum", Source: "C3", Op: "number"},
		},
		Metrics: []analysis.Metric{
			{Field: "C2", Aggregate: "sum"},
			{Field: "D_code_num", Aggregate: "sum"},
			{Field: "C4", Aggregate: "distinct"},
		},
		Precision: 2,
	}
	wantCSV, err := analysis.Run(context.Background(), csvQuery, csvSrc.fields, csvSrc.scan, nil)
	if err != nil {
		t.Fatal(err)
	}
	gotCSV, err := csvSrc.runQuery(context.Background(), csvQuery, nil, false, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotCSV, wantCSV) {
		t.Fatalf("CSV sharded vs serial mismatch:\ngot =%+v\nwant=%+v", gotCSV, wantCSV)
	}
	if gotCSV.InvalidConversions != 0 || gotCSV.InvalidNumbers != 0 {
		t.Fatalf("unexpected issues on CSV exact amounts/number transform: %+v", gotCSV)
	}
}

func TestEditCommitSkipsCalculationBookWithoutArraysOrFormulaChanges(t *testing.T) {
	isolateTestStorage(t)
	file := filepath.Join(t.TempDir(), "scalar_formula.xlsx")
	writeZipArchive(t, file, map[string]string{
		"[Content_Types].xml":        `<?xml version="1.0" encoding="UTF-8"?><Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/><Default Extension="xml" ContentType="application/xml"/><Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/><Override PartName="/xl/worksheets/sheet1.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/></Types>`,
		"_rels/.rels":                `<?xml version="1.0" encoding="UTF-8"?><Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="xl/workbook.xml"/></Relationships>`,
		"xl/workbook.xml":            `<?xml version="1.0" encoding="UTF-8"?><workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><sheets><sheet name="Sheet1" sheetId="1" r:id="rId1"/></sheets></workbook>`,
		"xl/_rels/workbook.xml.rels": `<?xml version="1.0" encoding="UTF-8"?><Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet1.xml"/></Relationships>`,
		"xl/worksheets/sheet1.xml":   `<?xml version="1.0" encoding="UTF-8"?><worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData><row r="1"><c r="A1"><v>10</v></c><c r="B1"><f>A1*2</f><v>20</v></c></row></sheetData></worksheet>`,
	})
	app := openAndIndexFirstSheet(t, file)
	defer app.Close()

	book := sourceBookID(app.currentWorkbook())
	opened := decodeResponse[editState](t, editHTTP(t, app, "start", editRequest{Book: book}, 200))
	doc := opened.Document.Key

	if app.edits.revision.Load() != nil {
		t.Fatal("calculation cache should be empty before any read/commit")
	}

	op := editdoc.Operation{
		Revision: opened.Document.Revision,
		Request:  fmt.Sprintf("%032x", 1),
		Action:   "change",
		Changes: []editdoc.Change{{
			Address: editdoc.Address{Sheet: "Sheet1", Row: 1, Col: 1},
			Value:   editdoc.Value{Kind: "number", Raw: "25"},
		}},
	}
	committed := decodeResponse[editCommitResult](t, editHTTP(t, app, "commit", editRequest{Document: doc, Operation: op}, 200))

	// Non-formula edit on a workbook with zero array formulas must NOT build CalculationBook during commit.
	if app.edits.revision.Load() != nil {
		t.Fatal("editCommit unnecessarily built CalculationBook for non-formula edit with zero array formulas")
	}

	// Lazy read of the dependent formula cell still builds CalculationBook on demand and recalculates B1=50.
	read := decodeResponse[struct {
		FormulaState     string         `json:"formulaState"`
		CalculatedResult *editdoc.Value `json:"calculatedResult"`
	}](t, editHTTP(t, app, "read", editRequest{Document: doc, Revision: committed.Document.Revision, Sheet: "Sheet1", Ref: "B1"}, 200))
	if read.FormulaState != "calculated" || read.CalculatedResult == nil || read.CalculatedResult.Raw != "50" {
		t.Fatalf("lazy recalculation after skipped commit failed: %+v", read)
	}
	if app.edits.revision.Load() == nil {
		t.Fatal("expected CalculationBook to populate lazily on /api/edits/read")
	}
}

func TestWriteJSONSetsExactContentLength(t *testing.T) {
	rec := httptest.NewRecorder()
	payload := map[string]any{"ok": true, "msg": "hello <world> & friends"}
	writeJSON(rec, payload)
	if rec.Code != 200 {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.Bytes()
	wantLen := strconv.Itoa(len(body))
	if got := rec.Header().Get("Content-Length"); got != wantLen {
		t.Fatalf("Content-Length = %q, want %q", got, wantLen)
	}
	if !strings.Contains(string(body), "hello <world> & friends") {
		t.Fatalf("HTML escaping changed: %s", string(body))
	}
}

func TestPreparePathForLaunchPrewarmsOpenAndActiveSheetIndex(t *testing.T) {
	isolateTestStorage(t)
	file := filepath.Join(t.TempDir(), "prewarm.xlsx")
	writeMultiSheetWorkbook(t, file)

	root, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	id, err := root.PreparePathForLaunch(file)
	if err != nil {
		t.Fatal(err)
	}
	session, err := root.sessionFor(id)
	if err != nil {
		t.Fatal(err)
	}

	// Wait for the eager background prewarm BEFORE making any HTTP request.
	session.app.waitLaunchPrewarm()
	wb := session.app.currentWorkbook()
	if wb == nil {
		t.Fatal("PreparePathForLaunch did not eagerly open existing file")
	}

	// Verify active sheet indexing was either already completed or started as an index job.
	activeMeta := wb.Sheets[0]
	session.app.mu.RLock()
	jobID := session.app.indexBySheet[activeMeta.Path]
	job := session.app.indexJobs[jobID]
	session.app.mu.RUnlock()
	if job != nil {
		select {
		case <-job.done:
		case <-time.After(10 * time.Second):
			t.Fatal("prewarmed active-sheet index job did not finish")
		}
	}
	if wb.GetCachedIndex(activeMeta.Path) == nil {
		t.Fatal("active sheet was not indexed by launch prewarm")
	}

	// Subsequent /api/status returns the already-opened workbook without reopening,
	// and POST /api/index/start immediately returns ready:true.
	statusRec := sessionCall(t, root, id, "GET", "/api/status", "")
	if statusRec.Code != 200 || !strings.Contains(statusRec.Body.String(), "prewarm.xlsx") {
		t.Fatalf("unexpected /api/status: %d %s", statusRec.Code, statusRec.Body.String())
	}
	if session.app.currentWorkbook() != wb {
		t.Fatal("/api/status reopened prewarmed workbook")
	}
	startRec := sessionCall(t, root, id, "POST", "/api/index/start", `{"sheet":"First"}`)
	if startRec.Code != 200 || !strings.Contains(startRec.Body.String(), `"ready":true`) {
		t.Fatalf("expected ready:true after prewarm, got %d %s", startRec.Code, startRec.Body.String())
	}

	// Immediate Close() while another launch prewarm is racing must drain cleanly without leaks/locks.
	root2, err := New()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := root2.PreparePathForLaunch(file); err != nil {
		t.Fatal(err)
	}
	root2.Close()
}

func TestIndexStatusWaitWakesImmediatelyOnCompletion(t *testing.T) {
	isolateTestStorage(t)
	app, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	job := &IndexJob{
		ID: "wait-job-1", Sheet: "First", Path: "xl/worksheets/sheet1.xml",
		Status: "running", Stage: "stage.task.decompressingEstablishingRowIndices",
		Started: time.Now(), cancel: cancel, ctx: ctx, done: make(chan struct{}),
	}
	app.mu.Lock()
	app.indexJobs[job.ID] = job
	app.mu.Unlock()

	go func() {
		time.Sleep(25 * time.Millisecond)
		job.mu.Lock()
		job.Status = "done"
		job.Progress = 100
		job.Stage = "stage.task.indexComplete"
		job.mu.Unlock()
		close(job.done)
	}()

	start := time.Now()
	res := featureCall(t, app, "GET", "/api/index/status?id=wait-job-1&wait=1", "")
	elapsed := time.Since(start)
	var body struct {
		Status   string  `json:"status"`
		Progress float64 `json:"progress"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Status != "done" || body.Progress != 100 {
		t.Fatalf("wait=1 returned %+v, want done/100", body)
	}
	if elapsed > 180*time.Millisecond {
		t.Fatalf("wait=1 did not wake promptly on job completion: %v", elapsed)
	}
}

func TestRowViewUnfilteredOneRTTAndZeroReopenViewAndLayout(t *testing.T) {
	isolateTestStorage(t)
	file := filepath.Join(t.TempDir(), "pane_and_cols.xlsx")
	writeZipArchive(t, file, map[string]string{
		"xl/workbook.xml":            `<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><sheets><sheet name="First" sheetId="1" r:id="s1"/></sheets></workbook>`,
		"xl/_rels/workbook.xml.rels": `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="s1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet1.xml"/></Relationships>`,
		"xl/worksheets/sheet1.xml":   `<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetViews><sheetView workbookViewId="0"><pane xSplit="2" ySplit="3" topLeftCell="C4" state="frozen"/></sheetView></sheetViews><cols><col min="2" max="4" width="12" hidden="1"/><col min="3" max="3" width="12" hidden="0"/></cols><sheetData><row r="1"><c r="A1"><v>1</v></c></row><row r="2" hidden="1"><c r="A2"><v>2</v></c></row><row r="3"><c r="A3"><v>3</v></c></row></sheetData></worksheet>`,
	})
	app := openAndIndexFirstSheet(t, file)
	defer app.Close()
	wb := app.currentWorkbook()
	meta, _ := wb.FindSheet("First")
	idx := wb.GetCachedIndex(meta.Path)

	// 1. Unfiltered POST /api/row-view/start completes synchronously in 1 RTT with inline view.
	reqBody, _ := json.Marshal(rowViewRequest{
		WorkbookKey: wb.Fingerprint,
		Book:        sourceBookID(wb),
		Sheet:       "First",
	})
	rec := featureCall(t, app, "POST", "/api/row-view/start", string(reqBody))
	var started struct {
		JobID  string `json:"jobId"`
		Status string `json:"status"`
		ViewID string `json:"viewId"`
		View   *struct {
			ID           string                  `json:"id"`
			Sheet        string                  `json:"sheet"`
			TotalRows    int                     `json:"totalRows"`
			HiddenRanges []workbook.AxisInterval `json:"hiddenRanges"`
			GroupCount   int                     `json:"groupCount"`
		} `json:"view"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &started); err != nil {
		t.Fatal(err)
	}
	if started.Status != "done" || started.JobID == "" || started.ViewID != started.JobID || started.View == nil {
		t.Fatalf("expected synchronous 1-RTT row-view response, got %s", rec.Body.String())
	}
	if started.View.ID != started.ViewID || started.View.TotalRows != 2 || len(started.View.HiddenRanges) != 1 || started.View.HiddenRanges[0] != (workbook.AxisInterval{Min: 2, Max: 2}) {
		t.Fatalf("unexpected inline RowViewState: %+v", started.View)
	}

	// 2. Remove cached XMLPath on disk to prove /api/view and /api/layout do NOT re-open sheet1.xml!
	if err := os.Remove(idx.XMLPath); err != nil {
		t.Fatal(err)
	}

	var pane struct {
		Rows   int    `json:"rows"`
		Cols   int    `json:"cols"`
		Source string `json:"source"`
	}
	if err := json.Unmarshal(featureCall(t, app, "GET", "/api/view?sheet=First", "").Body.Bytes(), &pane); err != nil {
		t.Fatal(err)
	}
	if pane.Rows != 3 || pane.Cols != 2 || pane.Source != "original" {
		t.Fatalf("/api/view did not read pane from cached SourceLayout: %+v", pane)
	}

	var layout sheetLayout
	if err := json.Unmarshal(featureCall(t, app, "GET", "/api/layout?sheet=First", "").Body.Bytes(), &layout); err != nil {
		t.Fatal(err)
	}
	wantHidden := []workbook.HiddenColumnRange{{Min: 2, Max: 2}, {Min: 4, Max: 4}}
	if !reflect.DeepEqual(layout.SourceHidden, wantHidden) {
		t.Fatalf("/api/layout SourceHidden = %+v, want %+v", layout.SourceHidden, wantHidden)
	}
}

func TestLegacyStructuredDraftArraysReadyCompatibility(t *testing.T) {
	isolateTestStorage(t)
	file := filepath.Join(t.TempDir(), "legacy_dynamic_array.xlsx")
	const (
		mainNS         = "http://schemas.openxmlformats.org/spreadsheetml/2006/main"
		dynamicArrayNS = "http://schemas.microsoft.com/office/spreadsheetml/2017/dynamicarray"
	)
	metaXML := `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` +
		`<metadata xmlns="` + mainNS + `">` +
		`<metadataTypes count="1"><metadataType name="XLDAPR" minSupportedVersion="120000" copy="1" pasteAll="1" pasteValues="1" merge="1" splitFirst="1" rowColShift="1" clearFormats="1" clearComments="1" assign="1" coerce="1" cellMeta="1"/></metadataTypes>` +
		`<futureMetadata name="XLDAPR" count="1"><bk><extLst><ext uri="{bdbb8cdc-fa1e-496e-a857-3c3f30c029c3}"><dynamicArrayProperties xmlns="` + dynamicArrayNS + `" fDynamic="1" fCollapsed="0"/></ext></extLst></bk></futureMetadata>` +
		`<cellMetadata count="1"><bk><rc t="1" v="0"/></bk></cellMetadata></metadata>`
	writeZipArchive(t, file, map[string]string{
		"[Content_Types].xml": `<?xml version="1.0" encoding="UTF-8"?><Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">` +
			`<Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>` +
			`<Default Extension="xml" ContentType="application/xml"/>` +
			`<Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/>` +
			`<Override PartName="/xl/worksheets/sheet1.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/>` +
			`<Override PartName="/xl/metadata.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheetMetadata+xml"/>` +
			`<Override PartName="/xl/tables/table1.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.table+xml"/>` +
			`</Types>`,
		"_rels/.rels":     `<?xml version="1.0" encoding="UTF-8"?><Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="xl/workbook.xml"/></Relationships>`,
		"xl/workbook.xml": `<?xml version="1.0" encoding="UTF-8"?><workbook xmlns="` + mainNS + `" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><sheets><sheet name="Sheet1" sheetId="1" r:id="rId1"/></sheets></workbook>`,
		"xl/_rels/workbook.xml.rels": `<?xml version="1.0" encoding="UTF-8"?><Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">` +
			`<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet1.xml"/>` +
			`<Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/sheetMetadata" Target="metadata.xml"/>` +
			`</Relationships>`,
		"xl/metadata.xml":                     metaXML,
		"xl/worksheets/_rels/sheet1.xml.rels": `<?xml version="1.0" encoding="UTF-8"?><Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="t1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/table" Target="../tables/table1.xml"/></Relationships>`,
		"xl/tables/table1.xml":                `<?xml version="1.0" encoding="UTF-8"?><table xmlns="` + mainNS + `" id="1" name="T1" displayName="T1" ref="E1:E2" totalsRowShown="0"><tableColumns count="1"><tableColumn id="1" name="Col"/></tableColumns></table>`,
		"xl/worksheets/sheet1.xml": `<?xml version="1.0" encoding="UTF-8"?><worksheet xmlns="` + mainNS + `" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">` +
			`<sheetData>` +
			`<row r="1">` +
			`<c r="A1"><v>1</v></c>` +
			`<c r="B1" cm="1"><f t="array" ref="B1">_xlfn.SEQUENCE(A1)</f><v>1</v></c>` +
			`<c r="C1"><f t="array" ref="C1">A1*2</f><v>2</v></c>` +
			`<c r="E1" t="inlineStr"><is><t>Col</t></is></c>` +
			`</row>` +
			`<row r="2"><c r="E2"><v>9</v></c></row>` +
			`</sheetData>` +
			`<tableParts count="1"><tablePart r:id="t1"/></tableParts>` +
			`</worksheet>`,
	})

	app := openAndIndexFirstSheet(t, file)
	defer app.Close()
	wb := app.currentWorkbook()

	// Build a legacy 1.23.0 persisted structured draft:
	// Semantics == editdoc.GridLayoutSemantics, GridEditing == true, ArraysReady == false, Arrays == 0.
	inspected, proof, err := editfile.Inspect(t.Context(), wb, "xlsx")
	if err != nil {
		t.Fatal(err)
	}
	if inspected.XLSX == nil || !inspected.XLSX.ArraysReady || !inspected.XLSX.Structured || inspected.XLSX.Sheets[0].Arrays != 2 {
		t.Fatalf("unexpected inspected layout: %+v", inspected.XLSX)
	}
	legacy := *inspected.XLSX
	legacy.ArraysReady = false
	legacy.Sheets = append([]editfile.XLSXSheet(nil), inspected.XLSX.Sheets...)
	for i := range legacy.Sheets {
		legacy.Sheets[i].Arrays = 0
	}
	rawLayout, err := json.Marshal(editfile.Layout{XLSX: &legacy})
	if err != nil {
		t.Fatal(err)
	}
	absPath, err := filepath.Abs(wb.Path)
	if err != nil {
		t.Fatal(err)
	}
	store, err := openEditDocuments()
	if err != nil {
		t.Fatal(err)
	}
	base := editdoc.Base{
		Source: checkpoint.Source{
			Path:        absPath,
			Book:        sourceBookID(wb),
			Fingerprint: wb.Fingerprint,
			Format:      "xlsx",
			Source:      "xlsx",
			Stamp:       proof,
		},
		Name:   workbookDisplayName(wb),
		Layout: rawLayout,
	}
	entry, err := editdoc.Create(t.Context(), store, base)
	_ = store.Close()
	if err != nil {
		t.Fatal(err)
	}
	if entry.Semantics < editdoc.GridLayoutSemantics {
		t.Fatalf("expected legacy Semantics >= %d, got %d", editdoc.GridLayoutSemantics, entry.Semantics)
	}

	// Cold in-memory edit controller (no rememberLayout) commits a scalar edit A1=3 directly.
	// documentEditLayout MUST upgrade the legacy layout (!ArraysReady) so the single-cell dynamic
	// array =SEQUENCE(A1) spills into B1:B3 and does NOT skip CalculationBook.
	op := editdoc.Operation{
		Revision: entry.Revision,
		Request:  fmt.Sprintf("%032x", 11),
		Action:   "change",
		Changes: []editdoc.Change{{
			Address: editdoc.Address{Sheet: "Sheet1", Row: 1, Col: 1},
			Value:   editdoc.Value{Kind: "number", Raw: "3"},
		}},
	}
	committed := decodeResponse[editCommitResult](t, editHTTP(t, app, "commit", editRequest{
		Document:  entry.Key,
		Operation: op,
	}, 200))

	// Verify read on dynamic array spill cells B1:B3 and CSE array C1.
	for _, tc := range []struct {
		ref  string
		want string
	}{
		{"B1", "1"},
		{"B2", "2"},
		{"B3", "3"},
		{"C1", "6"},
	} {
		read := decodeResponse[struct {
			Value            editdoc.Value  `json:"value"`
			FormulaState     string         `json:"formulaState"`
			CalculatedResult *editdoc.Value `json:"calculatedResult"`
		}](t, editHTTP(t, app, "read", editRequest{
			Document: entry.Key,
			Revision: committed.Document.Revision,
			Sheet:    "Sheet1",
			Ref:      tc.ref,
		}, 200))
		got := read.Value.Raw
		if read.CalculatedResult != nil {
			got = read.CalculatedResult.Raw
		}
		if got != tc.want {
			t.Fatalf("read %s = %q (state=%q value=%+v calc=%+v), want %q", tc.ref, got, read.FormulaState, read.Value, read.CalculatedResult, tc.want)
		}
	}

	// Save on a brand-new cold App (fresh editController without cached checked layout) must also
	// upgrade the legacy layout cleanly and pass WriteXLSX + VerifyXLSX without ErrBinding.
	app2 := openAndIndexFirstSheet(t, file)
	defer app2.Close()
	saved := decodeResponse[editArtifact](t, editHTTP(t, app2, "save", editRequest{
		Document: entry.Key,
		Revision: committed.Document.Revision,
	}, 200))
	if saved.Key == "" || saved.Format != "xlsx" {
		t.Fatalf("unexpected saved edit artifact: %+v", saved)
	}
}

func TestPreparePathForLaunchRestoreBlockersCancelAndDeepLink(t *testing.T) {
	isolateTestStorage(t)

	// 1. restoreBlockers must block while launchPath is pending (even before wb is published).
	root, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	deferred := filepath.Join(t.TempDir(), "pending_launch.xlsx")
	if _, err := root.PreparePathForLaunch(deferred); err != nil {
		t.Fatal(err)
	}
	blocker := root.restoreBlockers()
	if blocker == nil || !strings.Contains(blocker.Error(), "pending_launch.xlsx") {
		t.Fatalf("restoreBlockers() = %v, want blocker naming pending_launch.xlsx", blocker)
	}

	// 2. Active prewarm blocks restoreBlockers and ClearAllCaches/Close cancel cleanly without leaks.
	realFile := filepath.Join(t.TempDir(), "prewarm_lifecycle.xlsx")
	writeMultiSheetWorkbook(t, realFile)

	root2, err := New()
	if err != nil {
		t.Fatal(err)
	}
	id2, err := root2.PreparePathForLaunch(realFile)
	if err != nil {
		root2.Close()
		t.Fatal(err)
	}
	sess2, err := root2.sessionFor(id2)
	if err != nil {
		root2.Close()
		t.Fatal(err)
	}
	if b := root2.restoreBlockers(); b == nil || !strings.Contains(b.Error(), "prewarm_lifecycle.xlsx") {
		root2.Close()
		t.Fatalf("restoreBlockers() during active prewarm = %v, want blocker naming prewarm_lifecycle.xlsx", b)
	}
	if _, err := root2.ClearAllCaches(); err != nil {
		root2.Close()
		t.Fatalf("ClearAllCaches during active launch prewarm failed: %v", err)
	}
	// After ClearAllCaches closes browser sessions, prewarm must be drained and no workbook retained.
	sess2.app.waitLaunchPrewarm()
	if sess2.app.currentWorkbook() != nil {
		root2.Close()
		t.Fatal("ClearAllCaches leaked workbook on prewarmed child session")
	}
	if !root2.cacheMu.TryLock() {
		root2.Close()
		t.Fatal("cacheMu remained locked after ClearAllCaches during launch prewarm")
	}
	root2.cacheMu.Unlock()
	root2.Close()

	// 3. Deep-link ?sourceSheet= hygiene:
	// (a) Superseded running prewarm job for First is cancelled when Second is explicitly started.
	app3, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer app3.Close()
	if err := app3.OpenPath(realFile); err != nil {
		t.Fatal(err)
	}
	wb3 := app3.currentWorkbook()
	firstMeta, _ := wb3.FindSheet("First")
	prewarmCtx, prewarmCancel := context.WithCancel(context.Background())
	fakePrewarm := &IndexJob{
		ID:      "prewarm-first",
		Sheet:   firstMeta.Name,
		Path:    firstMeta.Path,
		Status:  "running",
		Stage:   "stage.task.decompressingEstablishingRowIndices",
		Started: time.Now(),
		prewarm: true,
		cancel:  prewarmCancel,
		ctx:     prewarmCtx,
		done:    make(chan struct{}),
	}
	app3.mu.Lock()
	app3.indexJobs[fakePrewarm.ID] = fakePrewarm
	app3.indexBySheet[firstMeta.Path] = fakePrewarm.ID
	app3.mu.Unlock()
	go func() {
		<-prewarmCtx.Done()
		close(fakePrewarm.done)
	}()

	startSecond := featureCall(t, app3, "POST", "/api/index/start", `{"sheet":"Second"}`)
	if startSecond.Code != 200 {
		t.Fatalf("deep-link /api/index/start Second failed: %d %s", startSecond.Code, startSecond.Body.String())
	}
	select {
	case <-fakePrewarm.done:
	case <-time.After(2 * time.Second):
		t.Fatal("superseded prewarm job for First was not cancelled when Second was explicitly requested")
	}

	// (b) If another sheet index is already started before prewarmActiveSheetIndex runs, prewarm skips.
	app4, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer app4.Close()
	if err := app4.OpenPath(realFile); err != nil {
		t.Fatal(err)
	}
	wb4 := app4.currentWorkbook()
	secondMeta, _ := wb4.FindSheet("Second")
	secCtx, secCancel := context.WithCancel(context.Background())
	defer secCancel()
	secJob := &IndexJob{
		ID:      "explicit-second",
		Sheet:   secondMeta.Name,
		Path:    secondMeta.Path,
		Status:  "running",
		Started: time.Now(),
		cancel:  secCancel,
		ctx:     secCtx,
		done:    make(chan struct{}),
	}
	app4.mu.Lock()
	app4.indexJobs[secJob.ID] = secJob
	app4.indexBySheet[secondMeta.Path] = secJob.ID
	app4.mu.Unlock()
	app4.prewarmActiveSheetIndex(context.Background())
	app4.mu.RLock()
	_, prewarmStarted := app4.indexBySheet[wb4.Sheets[0].Path]
	app4.mu.RUnlock()
	close(secJob.done)
	if prewarmStarted {
		t.Fatal("prewarmActiveSheetIndex started First even though Second index was already explicitly active")
	}
}

func TestZeroReopenViewAndLayoutForUnfrozenDefaultColumns(t *testing.T) {
	isolateTestStorage(t)
	file := filepath.Join(t.TempDir(), "unfrozen_default_cols.xlsx")
	writeZipArchive(t, file, map[string]string{
		"xl/workbook.xml":            `<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><sheets><sheet name="Plain" sheetId="1" r:id="s1"/></sheets></workbook>`,
		"xl/_rels/workbook.xml.rels": `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="s1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet1.xml"/></Relationships>`,
		"xl/worksheets/sheet1.xml":   `<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData><row r="1"><c r="A1"><v>42</v></c></row></sheetData></worksheet>`,
	})
	app := openAndIndexFirstSheet(t, file)
	defer app.Close()
	wb := app.currentWorkbook()
	meta, _ := wb.FindSheet("Plain")
	idx := wb.GetCachedIndex(meta.Path)

	srcLayout, err := wb.SourceLayout(meta, idx)
	if err != nil {
		t.Fatal(err)
	}
	if !srcLayout.PaneScanned || srcLayout.HasPane || !srcLayout.ColsScanned || len(srcLayout.ColStates) != 0 {
		t.Fatalf("expected unfrozen/default-col scanned layout, got %+v", srcLayout)
	}

	// 1. Delete idx.XMLPath and verify /api/view and /api/layout succeed from cache without reopening XML.
	if err := os.Remove(idx.XMLPath); err != nil {
		t.Fatal(err)
	}
	var pane struct {
		Rows   int    `json:"rows"`
		Cols   int    `json:"cols"`
		Source string `json:"source"`
	}
	if err := json.Unmarshal(featureCall(t, app, "GET", "/api/view?sheet=Plain", "").Body.Bytes(), &pane); err != nil {
		t.Fatal(err)
	}
	if pane.Rows != 0 || pane.Cols != 0 || pane.Source != "original" {
		t.Fatalf("unexpected /api/view for unfrozen sheet: %+v", pane)
	}
	var layout sheetLayout
	if err := json.Unmarshal(featureCall(t, app, "GET", "/api/layout?sheet=Plain", "").Body.Bytes(), &layout); err != nil {
		t.Fatal(err)
	}
	if len(layout.SourceHidden) != 0 {
		t.Fatalf("unexpected /api/layout SourceHidden for default-column sheet: %+v", layout.SourceHidden)
	}

	// 2. Write a decoy XML with frozen pane and hidden column at idx.XMLPath.
	// Because PaneScanned and ColsScanned are true, /api/view and /api/layout MUST NOT re-parse it!
	decoyXML := `<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetViews><sheetView workbookViewId="0"><pane xSplit="2" ySplit="3" topLeftCell="C4" state="frozen"/></sheetView></sheetViews><cols><col min="2" max="2" width="12" hidden="1"/></cols><sheetData><row r="1"><c r="A1"><v>42</v></c></row></sheetData></worksheet>`
	if err := os.WriteFile(idx.XMLPath, []byte(decoyXML), 0600); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(featureCall(t, app, "GET", "/api/view?sheet=Plain", "").Body.Bytes(), &pane); err != nil {
		t.Fatal(err)
	}
	if pane.Rows != 0 || pane.Cols != 0 {
		t.Fatalf("/api/view reopened idx.XMLPath despite PaneScanned=true: %+v", pane)
	}
	layout = sheetLayout{}
	if err := json.Unmarshal(featureCall(t, app, "GET", "/api/layout?sheet=Plain", "").Body.Bytes(), &layout); err != nil {
		t.Fatal(err)
	}
	if len(layout.SourceHidden) != 0 {
		t.Fatalf("/api/layout reopened idx.XMLPath despite ColsScanned=true: %+v", layout.SourceHidden)
	}

	// 3. Fallback when PaneScanned == false and ColsScanned == false in sidecar:
	// Create a valid cached workbook with frozen pane + hidden column, then strip PaneScanned/ColsScanned/HasPane/ColStates
	// in its sidecar (with valid checksum) and open a fresh App so SourceLayout loads the unscanned sidecar.
	fallbackFile := filepath.Join(t.TempDir(), "fallback_unscanned.xlsx")
	writeZipArchive(t, fallbackFile, map[string]string{
		"xl/workbook.xml":            `<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><sheets><sheet name="Plain" sheetId="1" r:id="s1"/></sheets></workbook>`,
		"xl/_rels/workbook.xml.rels": `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="s1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet1.xml"/></Relationships>`,
		"xl/worksheets/sheet1.xml":   decoyXML,
	})
	seedApp := openAndIndexFirstSheet(t, fallbackFile)
	seedCacheDir := seedApp.currentWorkbook().CacheDir
	seedApp.Close()

	matches, err := filepath.Glob(filepath.Join(seedCacheDir, "source-layout-v10-*.json"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("expected single source-layout-v10 sidecar, got %v err=%v", matches, err)
	}
	raw, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatal(err)
	}
	var cached struct {
		Version     int
		Fingerprint string
		Sheet       string
		Checksum    string
		Layout      workbook.SourceLayout
	}
	if err := json.Unmarshal(raw, &cached); err != nil {
		t.Fatal(err)
	}
	cached.Layout.PaneScanned = false
	cached.Layout.ColsScanned = false
	cached.Layout.HasPane = false
	cached.Layout.FrozenRows = 0
	cached.Layout.FrozenCols = 0
	cached.Layout.ColStates = nil
	cached.Checksum = ""
	unsigned, err := json.Marshal(cached)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(unsigned)
	cached.Checksum = hex.EncodeToString(sum[:])
	signed, err := json.Marshal(cached)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(matches[0], signed, 0600); err != nil {
		t.Fatal(err)
	}

	app2 := openAndIndexFirstSheet(t, fallbackFile)
	defer app2.Close()
	wb2 := app2.currentWorkbook()
	meta2, _ := wb2.FindSheet("Plain")
	idx2 := wb2.GetCachedIndex(meta2.Path)
	fallbackLayout, err := wb2.SourceLayout(meta2, idx2)
	if err != nil {
		t.Fatal(err)
	}
	if fallbackLayout.PaneScanned || fallbackLayout.ColsScanned {
		t.Fatalf("expected unscanned sidecar to be loaded, got %+v", fallbackLayout)
	}
	if err := json.Unmarshal(featureCall(t, app2, "GET", "/api/view?sheet=Plain", "").Body.Bytes(), &pane); err != nil {
		t.Fatal(err)
	}
	if pane.Rows != 3 || pane.Cols != 2 {
		t.Fatalf("/api/view did not fall back to XML when PaneScanned=false: %+v", pane)
	}
	layout = sheetLayout{}
	if err := json.Unmarshal(featureCall(t, app2, "GET", "/api/layout?sheet=Plain", "").Body.Bytes(), &layout); err != nil {
		t.Fatal(err)
	}
	wantFallbackHidden := []workbook.HiddenColumnRange{{Min: 2, Max: 2}}
	if !reflect.DeepEqual(layout.SourceHidden, wantFallbackHidden) {
		t.Fatalf("/api/layout did not fall back to SourceHiddenColumns when ColsScanned=false: got %+v, want %+v", layout.SourceHidden, wantFallbackHidden)
	}
}

func TestWriteJSONStatusEncodeError(t *testing.T) {
	for _, tc := range []struct {
		name    string
		payload any
	}{
		{"nan_scalar", math.NaN()},
		{"nan_in_map", map[string]any{"ok": true, "bad": math.NaN()}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			writeJSONStatus(rec, http.StatusOK, tc.payload)
			if rec.Code != http.StatusInternalServerError {
				t.Fatalf("status = %d, want 500", rec.Code)
			}
			body := rec.Body.Bytes()
			if got, want := rec.Header().Get("Content-Length"), strconv.Itoa(len(body)); got != want {
				t.Fatalf("Content-Length = %q, want %q", got, want)
			}
			var decoded map[string]string
			if err := json.Unmarshal(body, &decoded); err != nil {
				t.Fatalf("response body is not valid JSON (%q): %v", string(body), err)
			}
			if decoded["error"] == "" {
				t.Fatalf("expected non-empty error field, got %+v", decoded)
			}
		})
	}
}
