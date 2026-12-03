package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"excellens/internal/analysis"
	"excellens/internal/editdoc"
)

func sqlTwoSheets(t *testing.T) (*App, string) {
	t.Helper()
	isolateTestStorage(t)
	sheet := func(rows ...string) string {
		var b strings.Builder
		b.WriteString(`<sheetData>`)
		for i, r := range rows {
			fmt.Fprintf(&b, `<row r="%d">%s</row>`, i+1, r)
		}
		return b.String() + "</sheetData>"
	}
	str := func(ref, raw string) string {
		return fmt.Sprintf(`<c r="%s" t="inlineStr"><is><t xml:space="preserve">%s</t></is></c>`, ref, raw)
	}
	num := func(ref, raw string) string { return fmt.Sprintf(`<c r="%s"><v>%s</v></c>`, ref, raw) }
	first := sheet(str("A1", "id")+str("B1", "amount"), str("A2", "001")+num("B2", "9007199254740993.125"), str("A3", "001")+num("B3", "0.875"), str("A4", "")+num("B4", "2"), num("B5", "3"), str("A6", "10")+num("B6", "4"))
	second := sheet(str("A1", "id")+str("B1", "label"), str("A2", "001")+str("B2", "a"), str("A3", "001")+str("B3", "b"), str("A4", "")+str("B4", "empty"), str("B5", "null"), num("A6", "10")+str("B6", "numeric"))
	file := editWorkbookFixture(t, map[string]string{"First": first, "Second": second}, "", "")
	a, _ := recordOpen(t, file)
	return a, sourceBookID(a.currentWorkbook())
}

func sqlHTTP(t *testing.T, a *App, req sheetSQLRequest) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	r := localTestConnection(httptest.NewRequest("POST", "/api/sheet/sql", bytes.NewReader(body)))
	r.Header.Set("X-ExcelLens-Token", a.token)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	a.Handler().ServeHTTP(w, r)
	return w
}
func TestSQLJoinedValuesAndUnionSemantics(t *testing.T) {
	a, book := sqlTwoSheets(t)
	run := func(q string) sheetSQLResult {
		return decodeResponse[sheetSQLResult](t, sqlHTTP(t, a, sheetSQLRequest{Book: book, Sheet: "First", SQL: q}))
	}
	values := func(o sheetSQLResult) [][]string {
		var rows [][]string
		for _, r := range o.Rows {
			var fields []string
			for _, v := range r.Values {
				if v == nil {
					fields = append(fields, "<NULL>")
				} else {
					fields = append(fields, *v)
				}
			}
			rows = append(rows, fields)
		}
		return rows
	}
	join := " FROM First AS l LEFT JOIN Second AS r ON l.id = r.id"
	out := run("SELECT l._row,r._row,l.id,r.label" + join + " ORDER BY l._row,r._row")
	want := [][]string{{"2", "2", "001", "a"}, {"2", "3", "001", "b"}, {"3", "2", "001", "a"}, {"3", "3", "001", "b"}, {"4", "4", "", "empty"}, {"5", "<NULL>", "<NULL>", "<NULL>"}, {"6", "<NULL>", "10", "<NULL>"}}
	if got := values(out); !reflect.DeepEqual(got, want) {
		t.Fatalf("join: %#v", got)
	}
	if out.Rows[0].Number != 0 || len(out.Plan.Reads) != 2 {
		t.Fatal(out.Plan)
	}
	grouped := run("SELECT r.label,SUM(l.amount) AS total,COUNT(*) AS n" + join + " GROUP BY r.label ORDER BY total DESC")
	if got := values(grouped); !reflect.DeepEqual(got, [][]string{{"a", "9007199254740994", "2"}, {"b", "9007199254740994", "2"}, {"<NULL>", "7", "2"}, {"empty", "2", "1"}}) {
		t.Fatalf("groups: %#v", got)
	}
	union := run("SELECT amount AS v FROM First WHERE _row = 3 UNION ALL SELECT C1 FROM Second WHERE _row = 6 ORDER BY v DESC LIMIT 2")
	if got := values(union); !reflect.DeepEqual(got, [][]string{{"10"}, {"0.875"}}) {
		t.Fatalf("union: %#v", got)
	}
	if got := values(run("SELECT id,COUNT(id) AS n FROM First GROUP BY id ORDER BY id")); !reflect.DeepEqual(got, [][]string{{"<NULL>", "0"}, {"", "1"}, {"001", "2"}, {"10", "1"}}) {
		t.Fatalf("NULL and empty groups: %#v", got)
	}
	for _, bad := range []string{"SELECT id" + join, "SELECT a.id FROM First a JOIN Second a ON a.id=a.id", "SELECT C1 FROM First UNION ALL SELECT C1,C2 FROM Second", "SELECT x.id FROM First l", "SELECT id FROM First UNION SELECT id FROM Second"} {
		if w := sqlHTTP(t, a, sheetSQLRequest{Book: book, Sheet: "First", SQL: bad}); w.Code == 200 {
			t.Fatalf("invalid query succeeded: %s", bad)
		}
	}
}

func TestSQLJoinReadsConfirmedRevision(t *testing.T) {
	a, book := sqlTwoSheets(t)
	file := a.currentWorkbook().Path
	original, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	state := decodeResponse[editState](t, editHTTP(t, a, "start", editRequest{Book: book}, 200))
	req := sheetSQLRequest{Book: book, Sheet: "First", Document: &state.Document.Key, Revision: state.Document.Revision}
	for i, tc := range []struct{ literal, want string }{{"''", "empty"}, {"NULL", ""}, {"'001'", "a"}} {
		req.SQL = "UPDATE sheet SET id=" + tc.literal + " WHERE _row=5"
		preview := decodeResponse[sheetSQLResult](t, sqlHTTP(t, a, req))
		if preview.Matched != 1 || len(preview.Changes) != 1 {
			t.Fatal(preview)
		}
		op := editdoc.Operation{Request: fmt.Sprintf("%032x", i+1), Revision: req.Revision, Action: "change", Changes: preview.Changes}
		saved := decodeResponse[editCommitResult](t, editHTTP(t, a, "commit", editRequest{Document: *req.Document, Operation: op}, 200))
		req.SQL = "SELECT r.label FROM First l LEFT JOIN Second r ON l.id=r.id WHERE l._row=5 ORDER BY r._row"
		if w := sqlHTTP(t, a, req); w.Code != 409 {
			t.Fatalf("stale revision returned %d", w.Code)
		}
		req.Revision = saved.Document.Revision
		out := decodeResponse[sheetSQLResult](t, sqlHTTP(t, a, req))
		if len(out.Rows) == 0 {
			t.Fatal(out)
		}
		got := out.Rows[0].Values[0]
		if tc.literal == "NULL" && got != nil || tc.literal != "NULL" && (got == nil || *got != tc.want) {
			t.Fatal(tc, out)
		}
	}
	if current, err := os.ReadFile(file); err != nil || !bytes.Equal(original, current) {
		t.Fatal("source changed", err)
	}
}

func TestSQLIndexRangesAndJoinProjection(t *testing.T) {
	a, book := sqlTwoSheets(t)
	query := func(q string) sheetSQLResult {
		t.Helper()
		return decodeResponse[sheetSQLResult](t, sqlHTTP(t, a, sheetSQLRequest{Book: book, Sheet: "First", SQL: q}))
	}
	for _, tc := range []struct{ filter, count string }{
		{"_row >= 2.25 AND _row < 5", "2"}, {"_row = 3.5", "0"}, {"_row < -0.5", "0"}, {"_row > 1e50", "0"},
	} {
		got := query("SELECT COUNT(*) FROM sheet WHERE " + tc.filter)
		if *got.Rows[0].Values[0] != tc.count || len(got.Plan.Reads) != 1 || got.Plan.Reads[0].Access != "index-count" || got.Plan.Reads[0].Scanned != 0 {
			t.Fatal(tc, got)
		}
	}
	got := query("SELECT r.label FROM First l LEFT JOIN Second r ON l.id=r.id WHERE l._row=2 AND r._row=3")
	if len(got.Rows) != 1 || *got.Rows[0].Values[0] != "b" || len(got.Plan.Reads) != 2 {
		t.Fatal(got)
	}
	for i, want := range [][]int{{1, 2}, {1}} {
		read := got.Plan.Reads[i]
		if read.Access != "index-row" || read.Scanned != 1 || !reflect.DeepEqual(read.Columns, want) {
			t.Fatalf("read %d: %#v", i, read)
		}
	}
	unmatched := query("SELECT l._row FROM First l LEFT JOIN Second r ON l.id=r.id WHERE r._row IS NULL ORDER BY l._row")
	if len(unmatched.Rows) != 2 || *unmatched.Rows[0].Values[0] != "5" || *unmatched.Rows[1].Values[0] != "6" {
		t.Fatal(unmatched)
	}
}

func TestSQLReusableExactResultsAndLimits(t *testing.T) {
	isolateTestStorage(t)
	file := filepath.Join(t.TempDir(), "ledger.csv")
	data := "amount,part\n1e300,1\n1e-300,0\n0,0\n" + strings.Repeat("0,0\n", analysis.MaxSheetRows)
	if err := os.WriteFile(file, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	a, meta := recordOpen(t, file)
	req := sheetSQLRequest{Book: sourceBookID(a.currentWorkbook()), Sheet: meta.Name, Output: "analysis", Name: "Amounts",
		SQL: "SELECT SUM(amount) AS v FROM sheet WHERE _row <= 4 UNION ALL SELECT AVG(part) FROM sheet WHERE _row <= 4 ORDER BY v"}
	out := decodeResponse[sheetSQLResult](t, sqlHTTP(t, a, req))
	ws, err := a.loadAnalysis(a.currentWorkbook())
	if err != nil {
		t.Fatal(err)
	}
	sheet := ws.Sheet(out.SourceID)
	if sheet == nil || len(sheet.Rows) != 2 || sheet.Rows[0][0] != "1/3" {
		t.Fatal(sheet)
	}
	want := new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(300), nil))
	want.Add(want, new(big.Rat).Inv(new(big.Rat).Set(want)))
	if got, ok := new(big.Rat).SetString(sheet.Rows[1][0]); !ok || got.Cmp(want) != 0 {
		t.Fatal(sheet.Rows[1])
	}
	src, err := a.source(a.currentWorkbook(), "scratch:"+sheet.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	q := analysis.Query{Source: "scratch:" + sheet.ID, Metrics: []analysis.Metric{{Field: "C1", Aggregate: "sum"}}}
	result, err := analysis.Run(t.Context(), q, src.fields, src.scan, nil)
	if err != nil {
		t.Fatal(err)
	}
	want.Add(want, big.NewRat(1, 3))
	if n, ok := new(big.Rat).SetString(result.MetricGrand[0].Exact); !ok || n.Cmp(want) != 0 {
		t.Fatal(result.MetricGrand)
	}
	req.SQL = "SELECT amount FROM sheet"
	req.Output = "analysis"
	if w := sqlHTTP(t, a, req); w.Code != 400 {
		t.Fatalf("workspace accepted oversized result: %d", w.Code)
	}
	req.Output = "xlsx"
	w := sqlHTTP(t, a, req)
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	xml := exportCheckpointParts(t, w.Body.Bytes())["xl/worksheets/sheet1.xml"]
	if strings.Count(xml, "<row ") != analysis.MaxSheetRows+4 {
		t.Fatalf("streamed rows: %d", strings.Count(xml, "<row "))
	}
	req.SQL += " LIMIT 10000"
	req.Output = "analysis"
	saved := decodeResponse[sheetSQLResult](t, sqlHTTP(t, a, req))
	ws, err = a.loadAnalysis(a.currentWorkbook())
	if err != nil || len(ws.Sheets) != 2 || len(ws.Sheet(saved.SourceID).Rows) != 10000 {
		t.Fatal("bounded result", err)
	}
}

func TestSQLFullResultReuseKeepsTypesAndCaps(t *testing.T) {
	a, book := sqlTwoSheets(t)
	req := sheetSQLRequest{Book: book, Sheet: "First", SQL: "SELECT id,amount FROM First", Name: "Snapshot", Output: "analysis"}
	out := decodeResponse[sheetSQLResult](t, sqlHTTP(t, a, req))
	ws, err := a.loadAnalysis(a.currentWorkbook())
	if err != nil {
		t.Fatal(err)
	}
	sh := ws.Sheet(out.SourceID)
	if sh == nil || !sh.SQLResult || ws.Version != 10 || sh.Lineage == nil || sh.Lineage.SQL != req.SQL || sh.Lineage.Sources[0].Name != "First" || sh.Lineage.Fingerprint != a.currentWorkbook().Fingerprint || len(sh.Lineage.ResultSHA256) != 64 || len(sh.Rows) != 5 {
		t.Fatal(ws, out)
	}
	for _, tc := range []struct {
		row             int
		text            string
		exists, numeric bool
	}{{0, "001", true, false}, {2, "", true, false}, {3, "", false, false}, {4, "10", true, false}} {
		v, _, ok := sh.SourceValue(tc.row, 0)
		if ok != tc.exists || v.Numeric != tc.numeric || v.Text != tc.text {
			t.Fatal(tc, v, ok)
		}
	}
	src, e := a.source(a.currentWorkbook(), "scratch:"+out.SourceID, 1)
	if e != nil {
		t.Fatal(e)
	}
	q := analysis.Query{Source: "scratch:" + out.SourceID, Metrics: []analysis.Metric{{Field: "C2", Aggregate: "sum"}}}
	result, e := analysis.Run(t.Context(), q, src.fields, src.scan, nil)
	if e != nil || result.MetricGrand[0].Exact != "9007199254741003" {
		t.Fatal(result.MetricGrand, e)
	}
	repeat := decodeResponse[sheetSQLResult](t, sqlHTTP(t, a, req))
	if repeat.SourceID != out.SourceID {
		t.Fatal("retry created a second snapshot")
	}
	if sh.Edit(0, 0, "0") == nil {
		t.Fatal("typed snapshot allowed editing")
	}
	req.Output = "xlsx"
	w := sqlHTTP(t, a, req)
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	parts := exportCheckpointParts(t, w.Body.Bytes())
	xml := parts["xl/worksheets/sheet1.xml"]
	if !strings.Contains(xml, `<c r="A4" t="inlineStr">`) || strings.Contains(xml, `<c r="A5"`) || !strings.Contains(xml, "9007199254740993.125") {
		t.Fatal(xml)
	}
}

func TestSQLUnionPlansKeepRepeatedAggregatesAndSkippedBranches(t *testing.T) {
	a, book := sqlTwoSheets(t)
	run := func(limit string) *sqlExecutionPlan {
		req := sheetSQLRequest{Book: book, Sheet: "First", SQL: "SELECT id,COUNT(*) FROM First GROUP BY id UNION ALL SELECT id,COUNT(*) FROM First GROUP BY id" + limit}
		return decodeResponse[sheetSQLResult](t, sqlHTTP(t, a, req)).Plan
	}
	p := run("")
	if len(p.Branches) != 2 || !slices.Contains(p.Operators, "union-all") {
		t.Fatal(p)
	}
	for _, b := range p.Branches {
		if !b.Executed || !slices.Contains(b.Operators, "aggregate") || len(b.Reads) != 1 || b.Returned == 0 {
			t.Fatal(b)
		}
	}
	p = run(" LIMIT 1")
	if p.Branches[1].Executed {
		t.Fatal(p.Branches)
	}
}
