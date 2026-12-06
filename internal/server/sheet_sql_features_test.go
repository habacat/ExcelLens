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
	"excellens/internal/onlinedb"
	"excellens/internal/sheetsql"
	"excellens/internal/workbook"
)

func sqlSchemaHTTP(t *testing.T, a *App, req sheetSQLSchemaRequest) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	r := localTestConnection(httptest.NewRequest("POST", "/api/sheet/sql/schema", bytes.NewReader(body)))
	r.Header.Set("X-ExcelLens-Token", a.token)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	a.Handler().ServeHTTP(w, r)
	return w
}

func sqlRowStrings(o sheetSQLResult) [][]string {
	rows := make([][]string, 0, len(o.Rows))
	for _, r := range o.Rows {
		fields := make([]string, len(r.Values))
		for i, v := range r.Values {
			if v == nil {
				fields[i] = "<NULL>"
			} else {
				fields[i] = *v
			}
		}
		rows = append(rows, fields)
	}
	return rows
}

func TestSheetSQLCommentsDistinctCountDistinctWhereAndHaving(t *testing.T) {
	isolateTestStorage(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "sales.csv")
	csvData := strings.Join([]string{
		"org,code,amount,city",
		"A,001,10,北京",
		"A,001,10.00,北京市",
		"A,002,20,上海",
		"A,,30,深圳",
		"B,001,1000,广州",
		"B,003,1,000,",
		"C,004,1,南京",
		"C,005,0,南京",
		"C,006,0,南京",
	}, "\r\n")
	// Note: row with "1,000" needs CSV quoting so comma is inside the field.
	csvData = strings.Replace(csvData, "B,003,1,000,", `B,003,"1,000",`, 1)
	if err := os.WriteFile(path, []byte(csvData), 0600); err != nil {
		t.Fatal(err)
	}
	a, meta := recordOpen(t, path)
	book := sourceBookID(a.currentWorkbook())
	run := func(sql string) sheetSQLResult {
		t.Helper()
		return decodeResponse[sheetSQLResult](t, sqlHTTP(t, a, sheetSQLRequest{Book: book, Sheet: meta.Name, Header: 1, SQL: sql}))
	}

	// Comments + SELECT DISTINCT + numeric canonicalization + leading-zero text preservation.
	dist := run(`
		-- deduplicate org and amount
		SELECT DISTINCT /* block */ org, amount FROM sheet ORDER BY org, amount`)
	wantDist := [][]string{
		{"A", "10"},
		{"A", "20"},
		{"A", "30"},
		{"B", "1000"},
		{"C", "0"},
		{"C", "1"},
	}
	if got := sqlRowStrings(dist); !reflect.DeepEqual(got, wantDist) {
		t.Fatalf("DISTINCT rows: got %#v, want %#v", got, wantDist)
	}
	if !slices.Contains(dist.Plan.Operators, "distinct") || dist.Plan.Matched != 9 || dist.Plan.Returned != 6 {
		t.Fatalf("DISTINCT plan: %+v", dist.Plan)
	}
	// SELECT DISTINCT ORDER BY unprojected column must fail.
	if w := sqlHTTP(t, a, sheetSQLRequest{Book: book, Sheet: meta.Name, SQL: "SELECT DISTINCT org FROM sheet ORDER BY amount"}); w.Code != 400 {
		t.Fatalf("unprojected ORDER BY in DISTINCT returned %d", w.Code)
	}

	// COUNT(DISTINCT ...) skips NULL, preserves leading-zero strings, and canonicalizes numeric amounts.
	cd := run(`SELECT org, COUNT(DISTINCT code) AS uniq_code, COUNT(DISTINCT amount) AS uniq_amt, SUM(amount) AS total FROM sheet GROUP BY org ORDER BY org`)
	wantCD := [][]string{
		{"A", "2", "3", "70"},
		{"B", "2", "1", "2000"},
		{"C", "3", "2", "1"},
	}
	if got := sqlRowStrings(cd); !reflect.DeepEqual(got, wantCD) {
		t.Fatalf("COUNT(DISTINCT): got %#v, want %#v", got, wantCD)
	}

	// WHERE: IN, NOT IN (including SQL NULL semantics), BETWEEN, NOT BETWEEN, LIKE, NOT LIKE.
	inRes := run(`SELECT code FROM sheet WHERE org IN ('A', NULL) AND amount BETWEEN 10 AND 20 AND city LIKE '北_' ORDER BY _row`)
	if got := sqlRowStrings(inRes); !reflect.DeepEqual(got, [][]string{{"001"}}) {
		t.Fatalf("IN/BETWEEN/LIKE: got %#v", got)
	}
	// Standard SQL: NOT IN (..., NULL) yields UNKNOWN -> 0 rows.
	notInNull := run(`SELECT code FROM sheet WHERE org NOT IN ('Z', NULL)`)
	if len(notInNull.Rows) != 0 {
		t.Fatalf("NOT IN with NULL returned %#v", sqlRowStrings(notInNull))
	}
	notInRes := run(`SELECT DISTINCT org FROM sheet WHERE org NOT IN ('A', 'B') AND city NOT LIKE '上%' ORDER BY org`)
	if got := sqlRowStrings(notInRes); !reflect.DeepEqual(got, [][]string{{"C"}}) {
		t.Fatalf("NOT IN / NOT LIKE: got %#v", got)
	}
	// _row BETWEEN hits index-range and index-count fast paths.
	rowBetween := run(`SELECT COUNT(*) FROM sheet WHERE _row BETWEEN 2 AND 4`)
	if got := sqlRowStrings(rowBetween); !reflect.DeepEqual(got, [][]string{{"3"}}) || rowBetween.Plan.Reads[0].Access != "index-count" {
		t.Fatalf("_row BETWEEN index-count: %#v plan=%+v", got, rowBetween.Plan.Reads[0])
	}
	rowRange := run(`SELECT code FROM sheet WHERE _row BETWEEN 2 AND 3 ORDER BY _row`)
	if got := sqlRowStrings(rowRange); !reflect.DeepEqual(got, [][]string{{"001"}, {"001"}}) || rowRange.Plan.Reads[0].Access != "index-range" || rowRange.Plan.Reads[0].Scanned != 2 {
		t.Fatalf("_row BETWEEN index-range: %#v plan=%+v", got, rowRange.Plan.Reads[0])
	}

	// HAVING with aggregate alias, exact rational AVG (1/3 > 0.3), COUNT(DISTINCT), unprojected aggregate, and grouped column LIKE.
	hav := run(`SELECT org, AVG(amount) AS avg_amt, SUM(amount) AS total FROM sheet GROUP BY org HAVING avg_amt > 0.3 AND COUNT(DISTINCT code) >= 2 AND org LIKE '_' ORDER BY org`)
	wantHav := [][]string{
		{"A", "17.5", "70"},
		{"B", "1000", "2000"},
		{"C", "1/3", "1"},
	}
	if got := sqlRowStrings(hav); !reflect.DeepEqual(got, wantHav) {
		t.Fatalf("HAVING: got %#v, want %#v", got, wantHav)
	}
	if !slices.Contains(hav.Plan.Operators, "having") || !slices.Contains(hav.Plan.Operators, "aggregate") {
		t.Fatalf("HAVING operators: %+v", hav.Plan.Operators)
	}
	// Ungrouped HAVING filters out grand-total row when predicate is false.
	emptyHav := run(`SELECT COUNT(*) AS n FROM sheet WHERE org = 'MISSING' HAVING COUNT(*) > 0`)
	if len(emptyHav.Rows) != 0 {
		t.Fatalf("ungrouped HAVING should filter out 0-count row, got %#v", sqlRowStrings(emptyHav))
	}
	// HAVING without GROUP BY or aggregate must fail cleanly.
	if w := sqlHTTP(t, a, sheetSQLRequest{Book: book, Sheet: meta.Name, SQL: "SELECT org FROM sheet HAVING org = 'A'"}); w.Code != 400 {
		t.Fatalf("invalid HAVING returned %d", w.Code)
	}

	// CSV text-amount GROUP BY canonicalization: "10"/"10.00" and "1,000"/"1000" group together, "001" stays text.
	amtGroup := run(`SELECT amount, COUNT(*) AS n FROM sheet GROUP BY amount ORDER BY amount`)
	wantAmt := [][]string{
		{"0", "2"},
		{"1", "1"},
		{"10", "2"},
		{"20", "1"},
		{"30", "1"},
		{"1000", "2"},
	}
	if got := sqlRowStrings(amtGroup); !reflect.DeepEqual(got, wantAmt) {
		t.Fatalf("CSV text-amount GROUP BY: got %#v, want %#v", got, wantAmt)
	}
}

func TestSheetSQL8GroupByAnd10Aggregates(t *testing.T) {
	isolateTestStorage(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "wide.csv")
	csvData := strings.Join([]string{
		"g1,g2,g3,g4,g5,g6,g7,g8,v1,v2",
		"a,b,c,d,e,f,g,h,10,100",
		"a,b,c,d,e,f,g,h,20,200",
		"a,b,c,d,e,f,g,i,5,50",
	}, "\r\n")
	if err := os.WriteFile(path, []byte(csvData), 0600); err != nil {
		t.Fatal(err)
	}
	a, meta := recordOpen(t, path)
	book := sourceBookID(a.currentWorkbook())
	sql := `SELECT g1,g2,g3,g4,g5,g6,g7,g8,
		COUNT(*) AS m1, COUNT(v1) AS m2, COUNT(DISTINCT v1) AS m3,
		SUM(v1) AS m4, AVG(v1) AS m5, MIN(v1) AS m6, MAX(v1) AS m7,
		SUM(v2) AS m8, MIN(v2) AS m9, MAX(v2) AS m10
		FROM sheet
		GROUP BY g1,g2,g3,g4,g5,g6,g7,g8
		ORDER BY m4 DESC`
	res := decodeResponse[sheetSQLResult](t, sqlHTTP(t, a, sheetSQLRequest{Book: book, Sheet: meta.Name, Header: 1, SQL: sql}))
	want := [][]string{
		{"a", "b", "c", "d", "e", "f", "g", "h", "2", "2", "2", "30", "15", "10", "20", "300", "100", "200"},
		{"a", "b", "c", "d", "e", "f", "g", "i", "1", "1", "1", "5", "5", "5", "5", "50", "50", "50"},
	}
	if got := sqlRowStrings(res); !reflect.DeepEqual(got, want) {
		t.Fatalf("8 GROUP BY + 10 aggs: got %#v, want %#v", got, want)
	}
}

func TestSheetSQLRightJoinCompositeKeysQuotedAliasesAndDiagnostics(t *testing.T) {
	a, book := sqlTwoSheets(t)
	run := func(sql string) sheetSQLResult {
		t.Helper()
		return decodeResponse[sheetSQLResult](t, sqlHTTP(t, a, sheetSQLRequest{Book: book, Sheet: "First", SQL: sql}))
	}

	// RIGHT OUTER JOIN preserves unmatched right rows including NULL join keys.
	rj := run(`SELECT l._row AS lrow, r._row AS rrow, l.id AS lid, r.label FROM First l RIGHT OUTER JOIN Second r ON l.id = r.id ORDER BY r._row, l._row`)
	wantRJ := [][]string{
		{"2", "2", "001", "a"},
		{"3", "2", "001", "a"},
		{"2", "3", "001", "b"},
		{"3", "3", "001", "b"},
		{"4", "4", "", "empty"},
		{"<NULL>", "5", "<NULL>", "null"},
		{"<NULL>", "6", "<NULL>", "numeric"},
	}
	if got := sqlRowStrings(rj); !reflect.DeepEqual(got, wantRJ) {
		t.Fatalf("RIGHT JOIN: got %#v, want %#v", got, wantRJ)
	}
	if !slices.Contains(rj.Plan.Operators, "hash-right-join") || rj.Plan.BuildRows != 5 {
		t.Fatalf("RIGHT JOIN plan: %+v", rj.Plan)
	}
	// Filter unmatched right rows via WHERE l._row IS NULL.
	unmatchedR := run(`SELECT r.label FROM First l RIGHT JOIN Second r ON l.id = r.id WHERE l._row IS NULL ORDER BY r._row`)
	if got := sqlRowStrings(unmatchedR); !reflect.DeepEqual(got, [][]string{{"null"}, {"numeric"}}) {
		t.Fatalf("RIGHT JOIN unmatched: got %#v", got)
	}

	// AliasQuoted: quoted "a" vs "A" are distinct aliases; unquoted a vs A collide.
	qa := run(`SELECT "a".id, "A".label FROM First "a" JOIN Second "A" ON "a".id = "A".id WHERE "a"._row = 4`)
	if got := sqlRowStrings(qa); !reflect.DeepEqual(got, [][]string{{"", "empty"}}) {
		t.Fatalf("quoted case-sensitive aliases: got %#v", got)
	}
	if w := sqlHTTP(t, a, sheetSQLRequest{Book: book, Sheet: "First", SQL: `SELECT a.id FROM First a JOIN Second A ON a.id = A.id`}); w.Code != 400 {
		t.Fatalf("unquoted duplicate alias a/A returned %d", w.Code)
	}

	// Duplicate column names in scratch SQL result get disambiguated as "id" and "id (C2)".
	saved := decodeResponse[sheetSQLResult](t, sqlHTTP(t, a, sheetSQLRequest{
		Book: book, Sheet: "First", Output: "analysis", Name: "DupCols",
		SQL: `SELECT l.id AS id, r.id AS id FROM First l JOIN Second r ON l.id = r.id WHERE l._row = 4`,
	}))
	src, err := a.source(a.currentWorkbook(), "scratch:"+saved.SourceID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(src.fields) != 2 || src.fields[0].ID != "C1" || src.fields[0].Name != "id" || src.fields[1].ID != "C2" || src.fields[1].Name != "id (C2)" {
		t.Fatalf("scratch disambiguated fields: %+v", src.fields)
	}

	// Early-stopped UNION ALL must not emit phantom join operators from unexecuted branches.
	earlyUnion := run(`SELECT id FROM First UNION ALL SELECT l.id FROM First l JOIN Second r ON l.id = r.id LIMIT 1`)
	if len(earlyUnion.Rows) != 1 || slices.Contains(earlyUnion.Plan.Operators, "hash-join") {
		t.Fatalf("early-stopped UNION ALL leaked join operator: %+v", earlyUnion.Plan)
	}
	// UNION ALL supports ORDER BY _row when an output column is named/aliased _row.
	unionRow := run(`SELECT _row, id FROM First WHERE _row <= 3 UNION ALL SELECT _row, label FROM Second WHERE _row = 2 ORDER BY _row DESC, C2 ASC`)
	if got := sqlRowStrings(unionRow); !reflect.DeepEqual(got, [][]string{{"3", "001"}, {"2", "001"}, {"2", "a"}}) {
		t.Fatalf("UNION ALL ORDER BY _row: got %#v", got)
	}
}

func TestSheetSQLImplicitAliasBooleanSortCSVEditAndMalformedNumber(t *testing.T) {
	// 1. Implicit wildcard alias must not shadow unquoted C1 or _row in ORDER BY.
	isolateTestStorage(t)
	dir := t.TempDir()
	aliasCSV := filepath.Join(dir, "headers.csv")
	if err := os.WriteFile(aliasCSV, []byte("key,C1,_row\r\n1,30,100\r\n2,20,200\r\n3,10,300\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	a, meta := recordOpen(t, aliasCSV)
	book := sourceBookID(a.currentWorkbook())
	run := func(sql string) sheetSQLResult {
		t.Helper()
		return decodeResponse[sheetSQLResult](t, sqlHTTP(t, a, sheetSQLRequest{Book: book, Sheet: meta.Name, SQL: sql}))
	}
	grouped := run(`SELECT key, "C1", COUNT(*) AS n FROM sheet GROUP BY key, "C1" ORDER BY C1`)
	if grouped.Rows[0].Kinds != "aan" || *grouped.Rows[0].Values[0] != "1" {
		t.Fatalf("group binding or typed HTTP response: %+v", grouped.Rows)
	}
	for _, sql := range []string{
		`SELECT key AS C1, "C1" FROM sheet ORDER BY C1`,
		`SELECT key AS C1, "C1", COUNT(*) AS n FROM sheet GROUP BY key,"C1" ORDER BY C1`,
	} {
		if w := sqlHTTP(t, a, sheetSQLRequest{Book: book, Sheet: meta.Name, SQL: sql}); w.Code != 400 {
			t.Fatalf("ambiguous explicit alias: %d", w.Code)
		}
	}
	// ORDER BY C1 DESC -> sorts by col 1 (key: 3,2,1), NOT header "C1" (col 2)!
	byPos := run(`SELECT * FROM sheet ORDER BY C1 DESC`)
	if *byPos.Rows[0].Values[0] != "3" || *byPos.Rows[2].Values[0] != "1" {
		t.Fatalf("ORDER BY C1 was shadowed by wildcard header: %#v", sqlRowStrings(byPos))
	}
	// ORDER BY "C1" DESC -> sorts by quoted header "C1" (col 2: 30,20,10)!
	byQuoted := run(`SELECT * FROM sheet ORDER BY "C1" DESC`)
	if *byQuoted.Rows[0].Values[0] != "1" || *byQuoted.Rows[2].Values[0] != "3" {
		t.Fatalf(`ORDER BY "C1" did not sort by header: %#v`, sqlRowStrings(byQuoted))
	}
	// ORDER BY _row DESC -> sorts by worksheet row (4,3,2)!
	byRow := run(`SELECT * FROM sheet ORDER BY _row DESC`)
	if byRow.Rows[0].Number != 4 || byRow.Rows[2].Number != 2 {
		t.Fatalf("ORDER BY _row was shadowed by wildcard header: %+v", byRow.Rows)
	}
	// Explicit AS C1 DOES shadow positional C1.
	byExplicit := run(`SELECT C2 AS C1, C1 AS key FROM sheet ORDER BY C1 DESC`)
	if *byExplicit.Rows[0].Values[0] != "30" {
		t.Fatalf("explicit AS C1 failed to sort: %#v", sqlRowStrings(byExplicit))
	}

	// 2. CSV edit session consistency: SET col = '' normalizes to SQL NULL matching unmodified CSV empty fields.
	csvEdit := filepath.Join(dir, "empty.csv")
	if err := os.WriteFile(csvEdit, []byte("id,note\r\n001,hello\r\n002,\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	aCSV, metaCSV := recordOpen(t, csvEdit)
	bookCSV := sourceBookID(aCSV.currentWorkbook())
	st := decodeResponse[editState](t, editHTTP(t, aCSV, "start", editRequest{Book: bookCSV}, 200))
	reqCSV := sheetSQLRequest{Book: bookCSV, Sheet: metaCSV.Name, Document: &st.Document.Key, Revision: st.Document.Revision}
	reqCSV.SQL = "UPDATE sheet SET note = '' WHERE id = '001'"
	prev := decodeResponse[sheetSQLResult](t, sqlHTTP(t, aCSV, reqCSV))
	op := editdoc.Operation{Request: fmt.Sprintf("%032x", 1), Revision: reqCSV.Revision, Action: "change", Changes: prev.Changes}
	saved := decodeResponse[editCommitResult](t, editHTTP(t, aCSV, "commit", editRequest{Document: *reqCSV.Document, Operation: op}, 200))
	reqCSV.Revision = saved.Document.Revision
	reqCSV.SQL = "SELECT id FROM sheet WHERE note IS NULL ORDER BY id"
	nullRows := decodeResponse[sheetSQLResult](t, sqlHTTP(t, aCSV, reqCSV))
	if got := sqlRowStrings(nullRows); !reflect.DeepEqual(got, [][]string{{"001"}, {"002"}}) {
		t.Fatalf("CSV edited empty field should match IS NULL consistently: got %#v", got)
	}

	// 3. Malformed Type="n" guard and missing-formula real sheet coordinates in JOIN (read-only XLSX).
	sheetXML := func(rows ...string) string {
		var b strings.Builder
		b.WriteString(`<sheetData>`)
		for i, r := range rows {
			fmt.Fprintf(&b, `<row r="%d">%s</row>`, i+1, r)
		}
		return b.String() + `</sheetData>`
	}
	str := func(ref, v string) string {
		return fmt.Sprintf(`<c r="%s" t="inlineStr"><is><t xml:space="preserve">%s</t></is></c>`, ref, v)
	}
	boolCell := func(ref, v string) string { return fmt.Sprintf(`<c r="%s" t="b"><v>%s</v></c>`, ref, v) }
	sBad := sheetXML(
		str("A1", "id")+str("B1", "badnum"),
		str("A2", "1")+`<c r="B2" t="n"><v>not-a-number</v></c>`,
		str("A3", "2")+`<c r="B3"><v>42</v></c>`,
	)
	sSub := sheetXML(
		str("A1", "id")+str("B1", "calc"),
		str("A2", "1")+`<c r="B2"><f>A2+1</f></c>`,
	)
	badFile := editWorkbookFixture(t, map[string]string{"Main": sBad, "Sub": sSub}, "", "")
	aBad, _ := recordOpen(t, badFile)
	bookBad := sourceBookID(aBad.currentWorkbook())

	// Malformed numeric cell falls back to text 't' so saving to analysis & XLSX succeeds cleanly.
	malRes := decodeResponse[sheetSQLResult](t, sqlHTTP(t, aBad, sheetSQLRequest{
		Book: bookBad, Sheet: "Main", SQL: "SELECT id, badnum FROM Main ORDER BY _row", Output: "analysis", Name: "MalformedSafe",
	}))
	if malRes.SourceID == "" {
		t.Fatal("malformed numeric cell failed to save to analysis")
	}

	// Missing formula in JOIN reports real worksheet coordinate Sub!B2 instead of virtual slot.
	wErr := sqlHTTP(t, aBad, sheetSQLRequest{
		Book: bookBad, Sheet: "Main",
		SQL: "SELECT m.id, s.calc FROM Main m JOIN Sub s ON m.id = s.id WHERE s.calc > 0",
	})
	if wErr.Code != 400 || !strings.Contains(wErr.Body.String(), "Sub!B2") {
		t.Fatalf("expected real Sub!B2 diagnostic, got %d %s", wErr.Code, wErr.Body.String())
	}

	// 4. Boolean sorting/grouping consistency across unmodified XLSX ("0"/"1") and edited ("TRUE"/"FALSE").
	sBool := sheetXML(
		str("A1", "id")+str("B1", "flag"),
		str("A2", "1")+boolCell("B2", "1"),
		str("A3", "2")+boolCell("B3", "0"),
		str("A4", "3")+boolCell("B4", "1"),
	)
	boolFile := editWorkbookFixture(t, map[string]string{"Main": sBool}, "", "")
	aX, _ := recordOpen(t, boolFile)
	bookX := sourceBookID(aX.currentWorkbook())
	stX := decodeResponse[editState](t, editHTTP(t, aX, "start", editRequest{Book: bookX}, 200))
	reqX := sheetSQLRequest{Book: bookX, Sheet: "Main", Document: &stX.Document.Key, Revision: stX.Document.Revision}
	reqX.SQL = "UPDATE sheet SET flag = FALSE WHERE id = '3'"
	prevX := decodeResponse[sheetSQLResult](t, sqlHTTP(t, aX, reqX))
	opX := editdoc.Operation{Request: fmt.Sprintf("%032x", 2), Revision: reqX.Revision, Action: "change", Changes: prevX.Changes}
	savedX := decodeResponse[editCommitResult](t, editHTTP(t, aX, "commit", editRequest{Document: *reqX.Document, Operation: opX}, 200))
	reqX.Revision = savedX.Document.Revision
	reqX.SQL = "SELECT id, flag FROM Main ORDER BY flag ASC, id ASC"
	sortedBool := decodeResponse[sheetSQLResult](t, sqlHTTP(t, aX, reqX))
	// Row 2 ("0") and Row 3 (edited "FALSE") MUST both sort before Row 1 ("1").
	if got := sqlRowStrings(sortedBool); len(got) != 3 || got[0][0] != "2" || got[1][0] != "3" || got[2][0] != "1" {
		t.Fatalf("boolean sort inconsistent across raw 0/1 and edited FALSE/TRUE: %#v", got)
	}
	reqX.SQL = "SELECT flag, COUNT(*) AS n FROM Main GROUP BY flag ORDER BY flag ASC"
	groupedBool := decodeResponse[sheetSQLResult](t, sqlHTTP(t, aX, reqX))
	if got := sqlRowStrings(groupedBool); !reflect.DeepEqual(got, [][]string{{"FALSE", "2"}, {"TRUE", "1"}}) {
		t.Fatalf("boolean GROUP BY inconsistent: %#v", got)
	}
}

func TestSheetSQLUnionGrouped40MiBExportAndISODateXLSXGuard(t *testing.T) {
	// 1. Grouped UNION ALL materialization propagates 40 MiB budget (exceeding 4 MiB page cap).
	isolateTestStorage(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "big_union.csv")
	var b strings.Builder
	b.WriteString("k,v\r\n")
	payload := strings.Repeat("x", 1500)
	// 3,200 distinct groups * ~1.5 KB = ~4.8 MiB (> 4 MiB page limit, < 40 MiB workspace limit).
	for i := 0; i < 3200; i++ {
		fmt.Fprintf(&b, "k%04d_%s,1\r\n", i, payload)
	}
	if err := os.WriteFile(path, []byte(b.String()), 0600); err != nil {
		t.Fatal(err)
	}
	a, meta := recordOpen(t, path)
	book := sourceBookID(a.currentWorkbook())
	req := sheetSQLRequest{
		Book: book, Sheet: meta.Name, Output: "analysis", Name: "LargeUnion",
		SQL: "SELECT k, SUM(v) AS total FROM sheet GROUP BY k UNION ALL SELECT k, SUM(v) FROM sheet WHERE _row = 2 GROUP BY k",
	}
	res := decodeResponse[sheetSQLResult](t, sqlHTTP(t, a, req))
	if res.SourceID == "" {
		t.Fatal("grouped UNION ALL > 4 MiB export failed")
	}

	// 2. OOXML t="d" export guard: only timezone-free ISO-8601 dates use t="d";
	//    timezone-qualified or space-separated timestamps fall back to inlineStr.
	sheet := analysis.Sheet{
		SQLResult: true,
		Name:      "Dates",
		Columns:   []string{"d1", "d2", "d3", "d4", "d5"},
		Rows:      [][]string{{"2026-11-25", "2026-11-25T10:30:00", "2026-11-25T10:30:00Z", "2026-11-25T10:30:00+08:00", "2026-11-25 10:30:00"}},
		Kinds:     []string{"ddddd"},
	}
	rawXLSX, err := sqlXLSX(sheet)
	if err != nil {
		t.Fatal(err)
	}
	xml := exportCheckpointParts(t, rawXLSX)["xl/worksheets/sheet1.xml"]
	for _, want := range []string{
		`<c r="A2" t="d"><v>2026-11-25</v></c>`,
		`<c r="B2" t="d"><v>2026-11-25T10:30:00</v></c>`,
		`<c r="C2" t="inlineStr"><is><t xml:space="preserve">2026-11-25T10:30:00Z</t></is></c>`,
		`<c r="D2" t="inlineStr"><is><t xml:space="preserve">2026-11-25T10:30:00+08:00</t></is></c>`,
		`<c r="E2" t="inlineStr"><is><t xml:space="preserve">2026-11-25 10:30:00</t></is></c>`,
	} {
		if !strings.Contains(xml, want) {
			t.Fatalf("XLSX date guard missing %s in:\n%s", want, xml)
		}
	}
}

func TestSheetSQLSchemaEndpointAndPlanMetadata(t *testing.T) {
	isolateTestStorage(t)
	sheetXML := func(rows ...string) string {
		var b strings.Builder
		b.WriteString(`<sheetData>`)
		for i, r := range rows {
			fmt.Fprintf(&b, `<row r="%d">%s</row>`, i+1, r)
		}
		return b.String() + `</sheetData>`
	}
	str := func(ref, v string) string {
		return fmt.Sprintf(`<c r="%s" t="inlineStr"><is><t xml:space="preserve">%s</t></is></c>`, ref, v)
	}
	num := func(ref, v string) string { return fmt.Sprintf(`<c r="%s"><v>%s</v></c>`, ref, v) }
	s1 := sheetXML(
		str("A1", "id")+str("B1", "amount")+str("C1", "flag")+str("D1", "dt")+str("E1", "mix")+str("F1", "dup")+str("G1", "DUP")+str("H1", "emptycol"),
		str("A2", "001")+num("B2", "10.5")+`<c r="C2" t="b"><v>1</v></c>`+`<c r="D2" t="d"><v>2026-01-02</v></c>`+num("E2", "1")+str("F2", "x")+str("G2", "y"),
		str("A3", "002")+num("B3", "20")+`<c r="C3" t="b"><v>0</v></c>`+`<c r="D3" t="d"><v>2026-01-03</v></c>`+str("E3", "text")+str("F3", "x")+str("G3", "y"),
	)
	s2 := sheetXML(str("A1", "other"), str("A2", "val"))
	file := editWorkbookFixture(t, map[string]string{"First": s1, "Second": s2}, "", "")

	a, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if err := a.OpenPath(file); err != nil {
		t.Fatal(err)
	}
	wb := a.currentWorkbook()
	book := sourceBookID(wb)

	// Request schema for First ONLY: Second must NOT be indexed by this call.
	schema := decodeResponse[sqlSchemaResponse](t, sqlSchemaHTTP(t, a, sheetSQLSchemaRequest{Book: book, Sheet: "First", Header: 1}))
	if schema.Sheet != "First" || schema.Header != 1 || schema.TotalRows != 2 || schema.TotalColumns != 8 || schema.Truncated {
		t.Fatalf("schema metadata: %+v", schema)
	}
	if len(schema.Sheets) != 2 || !schema.Sheets[0].Indexed || schema.Sheets[1].Indexed {
		t.Fatalf("schema should only index requested sheet: %+v", schema.Sheets)
	}
	if wb.GetCachedIndex(wb.Sheets[1].Path) != nil {
		t.Fatal("Second sheet index was unexpectedly built")
	}
	wantCols := []sqlSchemaColumn{
		{Position: 1, Code: "C1", Name: "id", Type: "text"},
		{Position: 2, Code: "C2", Name: "amount", Type: "number"},
		{Position: 3, Code: "C3", Name: "flag", Type: "boolean"},
		{Position: 4, Code: "C4", Name: "dt", Type: "date"},
		{Position: 5, Code: "C5", Name: "mix", Type: "mixed"},
		{Position: 6, Code: "C6", Name: "dup", Duplicate: true, Type: "text"},
		{Position: 7, Code: "C7", Name: "DUP", Duplicate: true, Type: "text"},
		{Position: 8, Code: "C8", Name: "emptycol", Type: ""},
	}
	if !reflect.DeepEqual(schema.Columns, wantCols) {
		t.Fatalf("schema columns:\ngot  %+v\nwant %+v", schema.Columns, wantCols)
	}

	// Verify enhanced execution plan metadata (ColumnNames, TotalColumns, TotalRows, Matched, Returned).
	qRes := decodeResponse[sheetSQLResult](t, sqlHTTP(t, a, sheetSQLRequest{
		Book: book, Sheet: "First", SQL: "SELECT amount FROM First WHERE id = '001'",
	}))
	if len(qRes.Plan.Reads) != 1 {
		t.Fatalf("plan reads: %+v", qRes.Plan)
	}
	rd := qRes.Plan.Reads[0]
	if !reflect.DeepEqual(rd.Columns, []int{1, 2}) || !reflect.DeepEqual(rd.ColumnNames, []string{"id", "amount"}) ||
		rd.TotalColumns != 8 || rd.TotalRows != 2 || rd.Scanned != 2 || qRes.Plan.Matched != 1 || qRes.Plan.Returned != 1 {
		t.Fatalf("plan details: read=%+v plan=%+v", rd, qRes.Plan)
	}

	// Verify >512 columns truncates cleanly.
	wideCSV := filepath.Join(t.TempDir(), "wide520.csv")
	var hdr, row []string
	for i := 1; i <= 520; i++ {
		hdr = append(hdr, fmt.Sprintf("h%d", i))
		row = append(row, "1")
	}
	if err := os.WriteFile(wideCSV, []byte(strings.Join(hdr, ",")+"\r\n"+strings.Join(row, ",")+"\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	aWide, metaWide := recordOpen(t, wideCSV)
	wideSchema := decodeResponse[sqlSchemaResponse](t, sqlSchemaHTTP(t, aWide, sheetSQLSchemaRequest{
		Book: sourceBookID(aWide.currentWorkbook()), Sheet: metaWide.Name,
	}))
	if !wideSchema.Truncated || wideSchema.TotalColumns != 520 || len(wideSchema.Columns) != 512 {
		t.Fatalf("wide schema truncation: %+v (len=%d)", wideSchema, len(wideSchema.Columns))
	}

	// Verify online database schema response matches exact same JSON contract.
	t1 := onlinedb.TableRef{Schema: "public", Name: "orders"}
	t2 := onlinedb.TableRef{Schema: "public", Name: "clients"}
	online := buildOnlineSQLSchemaResponse(t1, []onlinedb.TableRef{t1, t2}, onlinedb.ReadDefinition{
		Columns: []onlinedb.Column{
			{Name: "id", Type: "INT8"},
			{Name: "amount", Type: "NUMERIC"},
			{Name: "ID", Type: "VARCHAR"},
		},
	})
	if online.Sheet != "public.orders" || online.Header != 1 || online.TotalColumns != 3 || len(online.Sheets) != 2 ||
		online.Sheets[0].Name != "public.orders" || online.Sheets[1].Name != "public.clients" ||
		!online.Columns[0].Duplicate || online.Columns[1].Duplicate || !online.Columns[2].Duplicate ||
		online.Columns[1].Code != "C2" || online.Columns[1].Type != "NUMERIC" {
		t.Fatalf("online schema contract: %+v", online)
	}
	noSchema := buildOnlineSQLSchemaResponse(onlinedb.TableRef{Name: "orders"}, []onlinedb.TableRef{{Name: "orders"}}, onlinedb.ReadDefinition{})
	if noSchema.Sheet != "orders" || len(noSchema.Sheets) != 1 || noSchema.Sheets[0].Name != "orders" {
		t.Fatalf("online schema empty schema contract: %+v", noSchema)
	}

	// Verify ExactNum.ExactString matches ExactDecimalString across boundary fixed128 values.
	for _, raw := range []string{"0", "-0", "10.50", "-0.005", "9007199254740993.125", "1e2", "1e-18", "170141183460469231731687303715884105727", "-170141183460469231731687303715884105728", "1/3"} {
		n, ok := analysis.ParseExactNum(raw, false)
		if !ok {
			t.Fatalf("ParseExactNum(%q) failed", raw)
		}
		wantStr := analysis.ExactDecimalString(n.Rat())
		if gotStr := n.ExactString(); gotStr != wantStr {
			t.Fatalf("ExactString(%q) = %q, want %q", raw, gotStr, wantStr)
		}
	}
	_ = workbook.CellData{}
}

func TestSheetSQLJoinPredicatePushdownAndAdaptiveBuild(t *testing.T) {
	// 1. Predicate pushdown across INNER / LEFT / RIGHT JOIN + anti-join parity.
	a, book := sqlTwoSheets(t)
	run := func(sql string) sheetSQLResult {
		t.Helper()
		return decodeResponse[sheetSQLResult](t, sqlHTTP(t, a, sheetSQLRequest{Book: book, Sheet: "First", SQL: sql}))
	}

	// INNER JOIN: pushes both l.amount > 1 and r.label = 'a'; shrinks BuildRows to 1.
	inner := run(`SELECT l.id FROM First l INNER JOIN Second r ON l.id = r.id WHERE l.amount > 1 AND r.label = 'a' ORDER BY l._row`)
	if got := sqlRowStrings(inner); !reflect.DeepEqual(got, [][]string{{"001"}}) {
		t.Fatalf("INNER pushdown rows: got %#v", got)
	}
	if !slices.Contains(inner.Plan.Operators, "predicate-pushdown") || !slices.Contains(inner.Plan.Operators, "hash-join") || inner.Plan.BuildRows != 1 {
		t.Fatalf("INNER pushdown plan: %+v", inner.Plan)
	}

	// LEFT JOIN anti-join: pushes l.amount > 1 to left, keeps r.label IS NULL post-join!
	leftAnti := run(`SELECT l._row, l.id FROM First l LEFT JOIN Second r ON l.id = r.id WHERE l.amount > 1 AND r.label IS NULL ORDER BY l._row`)
	if got := sqlRowStrings(leftAnti); !reflect.DeepEqual(got, [][]string{{"5", "<NULL>"}, {"6", "10"}}) {
		t.Fatalf("LEFT anti-join pushdown rows: got %#v", got)
	}
	if !slices.Contains(leftAnti.Plan.Operators, "predicate-pushdown") || !slices.Contains(leftAnti.Plan.Operators, "hash-left-join") {
		t.Fatalf("LEFT anti-join plan: %+v", leftAnti.Plan)
	}

	// LEFT JOIN with NULL-rejecting right predicate: outer-to-inner pushdown shrinks BuildRows to 1.
	leftNullRej := run(`SELECT l._row, r.label FROM First l LEFT JOIN Second r ON l.id = r.id WHERE r.label = 'b' ORDER BY l._row`)
	if got := sqlRowStrings(leftNullRej); !reflect.DeepEqual(got, [][]string{{"2", "b"}, {"3", "b"}}) {
		t.Fatalf("LEFT NULL-rejecting rows: got %#v", got)
	}
	if !slices.Contains(leftNullRej.Plan.Operators, "predicate-pushdown") || leftNullRej.Plan.BuildRows != 1 {
		t.Fatalf("LEFT NULL-rejecting plan: %+v", leftNullRej.Plan)
	}

	// RIGHT JOIN anti-join: pushes r.label IN (...) to right (BuildRows == 3), keeps l._row IS NULL post-join!
	rightAnti := run(`SELECT r.label FROM First l RIGHT JOIN Second r ON l.id = r.id WHERE r.label IN ('a', 'null', 'numeric') AND l._row IS NULL ORDER BY r._row`)
	if got := sqlRowStrings(rightAnti); !reflect.DeepEqual(got, [][]string{{"null"}, {"numeric"}}) {
		t.Fatalf("RIGHT anti-join pushdown rows: got %#v", got)
	}
	if !slices.Contains(rightAnti.Plan.Operators, "predicate-pushdown") || !slices.Contains(rightAnti.Plan.Operators, "hash-right-join") || rightAnti.Plan.BuildRows != 3 {
		t.Fatalf("RIGHT anti-join plan: %+v", rightAnti.Plan)
	}

	// RIGHT JOIN with NULL-rejecting left predicate: matches only row 4 ("" -> "empty").
	rightNullRej := run(`SELECT r.label FROM First l RIGHT JOIN Second r ON l.id = r.id WHERE l.amount = 2`)
	if got := sqlRowStrings(rightNullRej); !reflect.DeepEqual(got, [][]string{{"empty"}}) {
		t.Fatalf("RIGHT NULL-rejecting rows: got %#v", got)
	}

	// 2. Cost-based adaptive build-side selection: Small (10 rows) INNER JOIN Big (50,000 rows).
	isolateTestStorage(t)
	var smallXML, bigXML strings.Builder
	smallXML.WriteString(`<sheetData><row r="1"><c r="A1" t="inlineStr"><is><t>id</t></is></c><c r="B1" t="inlineStr"><is><t>tag</t></is></c></row>`)
	for i := 1; i <= 10; i++ {
		fmt.Fprintf(&smallXML, `<row r="%d"><c r="A%d"><v>%d</v></c><c r="B%d" t="inlineStr"><is><t>S%02d</t></is></c></row>`, i+1, i+1, i, i+1, i)
	}
	smallXML.WriteString(`</sheetData>`)

	bigXML.WriteString(`<sheetData><row r="1"><c r="A1" t="inlineStr"><is><t>id</t></is></c><c r="B1" t="inlineStr"><is><t>val</t></is></c></row>`)
	for i := 1; i <= 50000; i++ {
		// Each id 1..500 appears exactly 100 times in Big.
		fmt.Fprintf(&bigXML, `<row r="%d"><c r="A%d"><v>%d</v></c><c r="B%d"><v>%d</v></c></row>`, i+1, i+1, ((i-1)%500)+1, i+1, ((i-1)/500)+1)
	}
	bigXML.WriteString(`</sheetData>`)

	adaptivePath := filepath.Join(t.TempDir(), "adaptive.xlsx")
	if err := os.WriteFile(adaptivePath, buildTwoSheetXLSXBytes(smallXML.String(), bigXML.String()), 0600); err != nil {
		t.Fatal(err)
	}
	a2, _ := recordOpen(t, adaptivePath)
	book2 := sourceBookID(a2.currentWorkbook())
	run2 := func(sql string) sheetSQLResult {
		t.Helper()
		return decodeResponse[sheetSQLResult](t, sqlHTTP(t, a2, sheetSQLRequest{Book: book2, Sheet: "Small", SQL: sql}))
	}

	// ORDER BY makes query order-insensitive: Small(10) on left MUST become build side (BuildRows == 10, NOT 50,000!).
	fwd := run2(`SELECT s.id, s.tag, b.val FROM Small s INNER JOIN Big b ON s.id = b.id ORDER BY s.id ASC, b._row ASC LIMIT 25`)
	rev := run2(`SELECT s.id, s.tag, b.val FROM Big b INNER JOIN Small s ON b.id = s.id ORDER BY s.id ASC, b._row ASC LIMIT 25`)
	if fwd.Plan.BuildRows != 10 || rev.Plan.BuildRows != 10 {
		t.Fatalf("adaptive build failed: fwd.BuildRows=%d rev.BuildRows=%d (want 10)", fwd.Plan.BuildRows, rev.Plan.BuildRows)
	}
	if !reflect.DeepEqual(sqlRowStrings(fwd), sqlRowStrings(rev)) || len(fwd.Rows) != 25 {
		t.Fatalf("adaptive join output mismatch: fwd=%#v rev=%#v", sqlRowStrings(fwd), sqlRowStrings(rev))
	}

	// GROUP BY + SUM/AVG/COUNT is also order-insensitive and builds on Small(10).
	grp := run2(`SELECT s.id, COUNT(*) AS n, SUM(b.val) AS total, AVG(b.val) AS avg_val FROM Small s INNER JOIN Big b ON s.id = b.id GROUP BY s.id ORDER BY s.id ASC`)
	if grp.Plan.BuildRows != 10 || len(grp.Rows) != 10 {
		t.Fatalf("adaptive GROUP BY plan: %+v rows=%d", grp.Plan, len(grp.Rows))
	}
	// Sum of 1..100 is 5050, avg is 50.5.
	if got := sqlRowStrings(grp); got[0][1] != "100" || got[0][2] != "5050" || got[0][3] != "50.5" {
		t.Fatalf("adaptive GROUP BY row 0: %#v", got[0])
	}

	// SELECT DISTINCT is also order-insensitive and builds on Small(10).
	dist := run2(`SELECT DISTINCT s.tag FROM Small s INNER JOIN Big b ON s.id = b.id ORDER BY s.tag ASC`)
	if dist.Plan.BuildRows != 10 || len(dist.Rows) != 10 || *dist.Rows[0].Values[0] != "S01" || *dist.Rows[9].Values[0] != "S10" {
		t.Fatalf("adaptive DISTINCT: plan=%+v rows=%#v", dist.Plan, sqlRowStrings(dist))
	}
}

func TestSheetSQLAuditEdgeCases(t *testing.T) {
	isolateTestStorage(t)
	sheetXML := func(rows ...string) string {
		var b strings.Builder
		b.WriteString(`<sheetData>`)
		for i, r := range rows {
			fmt.Fprintf(&b, `<row r="%d">%s</row>`, i+1, r)
		}
		return b.String() + `</sheetData>`
	}
	str := func(ref, v string) string {
		return fmt.Sprintf(`<c r="%s" t="inlineStr"><is><t xml:space="preserve">%s</t></is></c>`, ref, v)
	}
	num := func(ref, v string) string { return fmt.Sprintf(`<c r="%s"><v>%s</v></c>`, ref, v) }

	// Native XLSX sheet mixing NULL, "", "001", 1, 1.00, 10, regex metacharacters, and UTF-8.
	sMain := sheetXML(
		str("A1", "k")+str("B1", "n")+str("C1", "txt"),
		str("A2", "001")+num("B2", "1")+str("C2", "a[b](c).*+?^$\\{}|"),
		str("A3", "001")+num("B3", "1.00")+str("C3", "上海💰总计"),
		str("A4", "")+num("B4", "10")+str("C4", ""),
		num("B5", "20")+str("C5", "plain"),
		num("A6", "1")+num("B6", "30"),
	)
	file := editWorkbookFixture(t, map[string]string{"Main": sMain}, "", "")
	a, _ := recordOpen(t, file)
	book := sourceBookID(a.currentWorkbook())
	run := func(sql string) sheetSQLResult {
		t.Helper()
		return decodeResponse[sheetSQLResult](t, sqlHTTP(t, a, sheetSQLRequest{Book: book, Sheet: "Main", SQL: sql}))
	}

	// 1. NOT IN with NULL and type mismatch consistency (numeric cell vs text list must NOT match!).
	if got := sqlRowStrings(run(`SELECT n FROM Main WHERE n NOT IN (1, NULL)`)); len(got) != 0 {
		t.Fatalf("NOT IN with NULL returned %#v", got)
	}
	if got := sqlRowStrings(run(`SELECT n FROM Main WHERE n NOT IN ('a', 'b')`)); len(got) != 0 {
		t.Fatalf("numeric NOT IN text list should match != semantics (0 rows), got %#v", got)
	}
	if got := sqlRowStrings(run(`SELECT n FROM Main WHERE n NOT IN (1, 20, 30)`)); !reflect.DeepEqual(got, [][]string{{"10"}}) {
		t.Fatalf("numeric NOT IN valid list: got %#v", got)
	}
	if got := sqlRowStrings(run(`SELECT COUNT(*) AS c FROM Main HAVING c NOT IN ('a')`)); len(got) != 0 {
		t.Fatalf("HAVING numeric NOT IN text should return 0 rows, got %#v", got)
	}

	// 2. BETWEEN / NOT BETWEEN with reversed bounds (10 AND 5).
	if got := sqlRowStrings(run(`SELECT n FROM Main WHERE n BETWEEN 10 AND 5`)); len(got) != 0 {
		t.Fatalf("reversed BETWEEN returned %#v", got)
	}
	if got := sqlRowStrings(run(`SELECT n FROM Main WHERE n NOT BETWEEN 10 AND 5 ORDER BY n`)); len(got) != 5 {
		t.Fatalf("reversed NOT BETWEEN on 5 numeric rows: got %#v", got)
	}
	if got := sqlRowStrings(run(`SELECT COUNT(*) FROM Main WHERE _row BETWEEN 5 AND 2`)); !reflect.DeepEqual(got, [][]string{{"0"}}) {
		t.Fatalf("reversed _row BETWEEN count: got %#v", got)
	}

	// 3. LIKE / NOT LIKE: regex metacharacters are literal, empty string, multi-byte UTF-8.
	if got := sqlRowStrings(run(`SELECT txt FROM Main WHERE txt LIKE 'a[b](c).*+?^$\{}|'`)); len(got) != 1 || got[0][0] != `a[b](c).*+?^$\{}|` {
		t.Fatalf("LIKE regex metacharacters failed: got %#v", got)
	}
	if got := sqlRowStrings(run(`SELECT txt FROM Main WHERE txt LIKE '.*'`)); len(got) != 0 {
		t.Fatalf("LIKE treated .* as regex: got %#v", got)
	}
	if got := sqlRowStrings(run(`SELECT txt FROM Main WHERE txt LIKE '上_💰%'`)); !reflect.DeepEqual(got, [][]string{{"上海💰总计"}}) {
		t.Fatalf("LIKE UTF-8 rune matching failed: got %#v", got)
	}
	if got := sqlRowStrings(run(`SELECT txt FROM Main WHERE txt LIKE '上__💰%'`)); len(got) != 0 {
		t.Fatalf("LIKE UTF-8 _ counted bytes instead of runes: got %#v", got)
	}
	if got := sqlRowStrings(run(`SELECT _row FROM Main WHERE txt LIKE ''`)); !reflect.DeepEqual(got, [][]string{{"4"}}) {
		t.Fatalf("LIKE empty string: got %#v", got)
	}
	if got := sqlRowStrings(run(`SELECT _row FROM Main WHERE txt LIKE '_' AND _row = 4`)); len(got) != 0 {
		t.Fatalf("empty string matched LIKE '_': got %#v", got)
	}

	// 4. HAVING without GROUP BY (alias, aggregate function, NULL aggregate).
	if got := sqlRowStrings(run(`SELECT COUNT(*) AS n FROM Main HAVING n > 4`)); !reflect.DeepEqual(got, [][]string{{"5"}}) {
		t.Fatalf("ungrouped HAVING alias: got %#v", got)
	}
	if got := sqlRowStrings(run(`SELECT COUNT(*) FROM Main HAVING COUNT(*) > 10`)); len(got) != 0 {
		t.Fatalf("ungrouped HAVING false: got %#v", got)
	}
	if got := sqlRowStrings(run(`SELECT SUM(n) AS s FROM Main WHERE _row > 999 HAVING s IS NULL`)); !reflect.DeepEqual(got, [][]string{{"<NULL>"}}) {
		t.Fatalf("ungrouped HAVING SUM IS NULL: got %#v", got)
	}

	// 5. SELECT DISTINCT + ORDER BY + LIMIT/OFFSET + NULL + "" + '001' vs numeric 1.
	// Distinct values of k: <NULL> (row 5), 1 (num, row 6), "" (row 4), "001" (rows 2,3).
	distAll := run(`SELECT DISTINCT k FROM Main ORDER BY k ASC`)
	wantAll := [][]string{{"<NULL>"}, {"1"}, {""}, {"001"}}
	if got := sqlRowStrings(distAll); !reflect.DeepEqual(got, wantAll) {
		t.Fatalf("DISTINCT mixed types: got %#v, want %#v", got, wantAll)
	}
	distWin := run(`SELECT DISTINCT k FROM Main ORDER BY k ASC LIMIT 2 OFFSET 1`)
	if got := sqlRowStrings(distWin); !reflect.DeepEqual(got, [][]string{{"1"}, {""}}) {
		t.Fatalf("DISTINCT LIMIT/OFFSET: got %#v", got)
	}
	// Numeric 1 and 1.00 coalesce in DISTINCT.
	distNum := run(`SELECT DISTINCT n FROM Main ORDER BY n ASC`)
	if got := sqlRowStrings(distNum); !reflect.DeepEqual(got, [][]string{{"1"}, {"10"}, {"20"}, {"30"}}) {
		t.Fatalf("DISTINCT numeric canonicalization: got %#v", got)
	}

	// 6. ExactAverage fixed128 fast path matches *big.Rat identically across edge cases.
	for _, tc := range []struct {
		sum   string
		count int64
	}{
		{"0", 5},
		{"70", 4},
		{"-1.5", 6},
		{"5050", 100},
		{"1", 3},
		{"-1", 3},
		{"123456789012.345", 25},
		{"9007199254740993.125", 8},
		{"1e-18", 2},
		{"300", 600},
	} {
		n, ok := analysis.ParseExactNum(tc.sum, false)
		if !ok {
			t.Fatalf("ParseExactNum(%q) failed", tc.sum)
		}
		gotNum, gotText, err := analysis.ExactAverage(n, tc.count)
		if err != nil {
			t.Fatalf("ExactAverage(%q, %d): %v", tc.sum, tc.count, err)
		}
		wantRat := n.Rat()
		wantRat.Quo(wantRat, big.NewRat(tc.count, 1))
		wantText := analysis.ExactDecimalString(wantRat)
		if gotText != wantText || gotNum.Rat().Cmp(wantRat) != 0 {
			t.Fatalf("ExactAverage(%q, %d) = %q (%v), want %q (%v)", tc.sum, tc.count, gotText, gotNum.Rat(), wantText, wantRat)
		}
	}
}

func TestSheetSQLRound2ReviewFixes(t *testing.T) {
	sheetXML := func(rows ...string) string {
		var b strings.Builder
		b.WriteString(`<sheetData>`)
		for i, r := range rows {
			fmt.Fprintf(&b, `<row r="%d">%s</row>`, i+1, r)
		}
		return b.String() + `</sheetData>`
	}
	str := func(ref, v string) string {
		return fmt.Sprintf(`<c r="%s" t="inlineStr"><is><t xml:space="preserve">%s</t></is></c>`, ref, v)
	}
	num := func(ref, v string) string { return fmt.Sprintf(`<c r="%s"><v>%s</v></c>`, ref, v) }

	// 1. [P0-1] Local workbook rejects schema.table qualifier while preserving quoted "2024.01" sheet names.
	isolateTestStorage(t)
	sDot := sheetXML(str("A1", "a")+str("B1", "v"), str("A2", "x")+num("B2", "1"))
	sSecond := sheetXML(str("A1", "a")+str("B1", "b"), str("A2", "y")+num("B2", "2"))
	dotFile := editWorkbookFixture(t, map[string]string{"2024.01": sDot, "Second": sSecond}, "", "")
	aDot, _ := recordOpen(t, dotFile)
	bookDot := sourceBookID(aDot.currentWorkbook())
	if got := sqlRowStrings(decodeResponse[sheetSQLResult](t, sqlHTTP(t, aDot, sheetSQLRequest{
		Book: bookDot, Sheet: "2024.01", SQL: `SELECT a, v FROM "2024.01"`,
	}))); !reflect.DeepEqual(got, [][]string{{"x", "1"}}) {
		t.Fatalf(`quoted dotted sheet "2024.01" failed: %#v`, got)
	}
	if w := sqlHTTP(t, aDot, sheetSQLRequest{Book: bookDot, Sheet: "2024.01", SQL: `SELECT * FROM public.Second`}); w.Code != 400 {
		t.Fatalf("schema-qualified local workbook query returned %d, want 400", w.Code)
	}

	// 2. [P1-5] resolveUnionOrder detects unquoted alias vs unaliased column collisions.
	if w := sqlHTTP(t, aDot, sheetSQLRequest{
		Book: bookDot, Sheet: "2024.01",
		SQL: `SELECT a AS v, v FROM "2024.01" UNION ALL SELECT a, b FROM Second ORDER BY v`,
	}); w.Code != 400 {
		t.Fatalf("ambiguous UNION ALL alias/column ORDER BY v returned %d, want 400", w.Code)
	}
	// Unique explicit AS C1 still wins over positional C1.
	uExplicit := decodeResponse[sheetSQLResult](t, sqlHTTP(t, aDot, sheetSQLRequest{
		Book: bookDot, Sheet: "2024.01",
		SQL: `SELECT C2 AS C1, C1 AS k FROM "2024.01" UNION ALL SELECT C2, C1 FROM Second ORDER BY C1 DESC`,
	}))
	if got := sqlRowStrings(uExplicit); !reflect.DeepEqual(got, [][]string{{"2", "y"}, {"1", "x"}}) {
		t.Fatalf("UNION ALL unique explicit AS C1: got %#v", got)
	}
	// Explicit AS C1 colliding with unaliased header "C1" must fail as ambiguous.
	sC1 := sheetXML(str("A1", "a")+str("B1", "C1"), str("A2", "x")+num("B2", "1"))
	c1File := editWorkbookFixture(t, map[string]string{"First": sC1, "Second": sSecond}, "", "")
	aC1, _ := recordOpen(t, c1File)
	if w := sqlHTTP(t, aC1, sheetSQLRequest{
		Book: sourceBookID(aC1.currentWorkbook()), Sheet: "First",
		SQL: `SELECT a AS C1, "C1" FROM First UNION ALL SELECT a, b FROM Second ORDER BY C1`,
	}); w.Code != 400 {
		t.Fatalf("ambiguous UNION ALL AS C1 + header C1 returned %d, want 400", w.Code)
	}

	// 3. [P1-1] Live DB subnormal / >1e308 numeric guard when saving to analysis/XLSX.
	subnormal := onlinedb.Value{Kind: onlinedb.Number, Raw: "5e-324"}
	overflow := onlinedb.Value{Kind: onlinedb.Number, Raw: "1e309"}
	underflow := onlinedb.Value{Kind: onlinedb.Number, Raw: "-1e-309"}
	normal := onlinedb.Value{Kind: onlinedb.Number, Raw: "123.45"}
	if sanitizeLiveSQLValueKind(subnormal, true) != onlinedb.Text ||
		sanitizeLiveSQLValueKind(overflow, true) != onlinedb.Text ||
		sanitizeLiveSQLValueKind(underflow, true) != onlinedb.Text ||
		sanitizeLiveSQLValueKind(normal, true) != onlinedb.Number ||
		sanitizeLiveSQLValueKind(subnormal, false) != onlinedb.Number {
		t.Fatal("sanitizeLiveSQLValueKind failed on subnormal/overflow boundary")
	}
	vals := []onlinedb.Value{subnormal, overflow, normal}
	ptrs := make([]*string, len(vals))
	var kBuf strings.Builder
	for i, v := range vals {
		raw := v.Raw
		ptrs[i] = &raw
		kBuf.WriteByte(sanitizeLiveSQLValueKind(v, true))
	}
	liveSheet, err := sqlOutputSheet(sheetSQLResult{
		Command: "SELECT",
		sqlPage: sqlPage{
			Columns: []string{"sub", "big", "ok"},
			Rows:    []sqlResultRow{{Values: ptrs, Kinds: kBuf.String()}},
		},
	}, "LiveNumbers")
	if err != nil {
		t.Fatalf("sqlOutputSheet failed: %v", err)
	}
	if liveSheet.Kinds[0] != "ttn" {
		t.Fatalf("liveSheet kinds = %q, want ttn", liveSheet.Kinds[0])
	}
	if _, err := sqlXLSX(liveSheet); err != nil {
		t.Fatalf("sqlXLSX failed on sanitized live DB numbers: %v", err)
	}
	liveSheet.ID = "sql-live-numbers"
	liveSheet.Updated = "2026-12-03T00:00:00Z"
	wsTest := analysis.Workspace{Version: 9, Sheets: []analysis.Sheet{liveSheet}}
	if err := analysis.ValidateWorkspace(wsTest); err != nil {
		t.Fatalf("analysis.ValidateWorkspace failed on sanitized live DB numbers: %v", err)
	}

	// 4. [P1-2] UNION ALL + GROUP BY > 4 MiB intermediate text with outer ORDER BY ... LIMIT 10 succeeds.
	isolateTestStorage(t)
	bigPath := filepath.Join(t.TempDir(), "big_union_paged.csv")
	var b strings.Builder
	b.WriteString("k,v\r\n")
	payload := strings.Repeat("x", 1500)
	for i := 0; i < 3200; i++ {
		fmt.Fprintf(&b, "k%04d_%s,1\r\n", i, payload)
	}
	if err := os.WriteFile(bigPath, []byte(b.String()), 0600); err != nil {
		t.Fatal(err)
	}
	aBig, metaBig := recordOpen(t, bigPath)
	pagedUnion := decodeResponse[sheetSQLResult](t, sqlHTTP(t, aBig, sheetSQLRequest{
		Book:  sourceBookID(aBig.currentWorkbook()),
		Sheet: metaBig.Name,
		SQL:   `SELECT k, SUM(v) AS total FROM sheet GROUP BY k UNION ALL SELECT k, SUM(v) FROM sheet WHERE _row = 2 GROUP BY k ORDER BY k DESC LIMIT 10`,
	}))
	if len(pagedUnion.Rows) != 10 || !strings.HasPrefix(*pagedUnion.Rows[0].Values[0], "k3199_") {
		t.Fatalf("UNION ALL + GROUP BY > 4 MiB with outer LIMIT 10 failed: len=%d first=%v", len(pagedUnion.Rows), pagedUnion.Rows)
	}

	// 5. [P1-6 & P2-12] JOIN predicate pushdown error parity on unjoined rows with uncached formulas.
	isolateTestStorage(t)
	sFirst := sheetXML(
		str("A1", "id")+str("B1", "lcalc"),
		str("A2", "1")+num("B2", "5"),
		str("A3", "888")+`<c r="B3"><f>A3+1</f></c>`,
	)
	sSecondOK := sheetXML(
		str("A1", "id")+str("B1", "calc"),
		str("A2", "1")+num("B2", "10"),
		str("A3", "999")+`<c r="B3"><f>A3+1</f></c>`,
	)
	sSecondMatchErr := sheetXML(
		str("A1", "id")+str("B1", "calc"),
		str("A2", "1")+`<c r="B2"><f>A2+1</f></c>`,
		str("A3", "999")+num("B3", "20"),
	)
	joinFile := editWorkbookFixture(t, map[string]string{
		"First":  sFirst,
		"Second": sSecondOK,
		"Bad":    sSecondMatchErr,
	}, "", "")
	aJoin, _ := recordOpen(t, joinFile)
	bookJoin := sourceBookID(aJoin.currentWorkbook())

	// Unjoined uncached formula on build side (Second!B3) must NOT fail INNER JOIN or LEFT JOIN.
	for _, sqlQ := range []string{
		`SELECT l.id, r.calc FROM First l INNER JOIN Second r ON l.id = r.id WHERE r.calc > 0`,
		`SELECT l.id, r.calc FROM First l LEFT JOIN Second r ON l.id = r.id WHERE r.calc > 0`,
		`SELECT l.id, r.calc FROM First l INNER JOIN Second r ON l.id = r.id WHERE l.lcalc > 0 AND r.calc > 0`,
	} {
		res := decodeResponse[sheetSQLResult](t, sqlHTTP(t, aJoin, sheetSQLRequest{
			Book: bookJoin, Sheet: "First", SQL: sqlQ,
		}))
		if got := sqlRowStrings(res); !reflect.DeepEqual(got, [][]string{{"1", "10"}}) {
			t.Fatalf("%s: got %#v, want [[1 10]]", sqlQ, got)
		}
		// Outer->inner simplification logs effective "hash-join" operator.
		if !slices.Contains(res.Plan.Operators, "hash-join") {
			t.Fatalf("%s: expected hash-join operator, got %+v", sqlQ, res.Plan.Operators)
		}
	}
	// Matching row with uncached formula (Bad!B2) MUST still fail with exact coordinate Bad!B2.
	wMatchErr := sqlHTTP(t, aJoin, sheetSQLRequest{
		Book: bookJoin, Sheet: "First",
		SQL: `SELECT l.id, r.calc FROM First l INNER JOIN Bad r ON l.id = r.id WHERE r.calc > 0`,
	})
	if wMatchErr.Code != 400 || !strings.Contains(wMatchErr.Body.String(), "Bad!B2") {
		t.Fatalf("expected Bad!B2 error on matched row, got %d %s", wMatchErr.Code, wMatchErr.Body.String())
	}
	// Empty build side: predicate on uncached-formula column defers the unmatched
	// error and still returns 0 rows; predicate on clean column short-circuits probe.
	emptyDeferred := decodeResponse[sheetSQLResult](t, sqlHTTP(t, aJoin, sheetSQLRequest{
		Book: bookJoin, Sheet: "First",
		SQL: `SELECT l.id, r.calc FROM First l INNER JOIN Second r ON l.id = r.id WHERE r.calc = 99999`,
	}))
	if len(emptyDeferred.Rows) != 0 {
		t.Fatalf("empty deferred inner join unexpected: rows=%d plan=%+v", len(emptyDeferred.Rows), emptyDeferred.Plan)
	}
	emptyBuild := decodeResponse[sheetSQLResult](t, sqlHTTP(t, aJoin, sheetSQLRequest{
		Book: bookJoin, Sheet: "First",
		SQL: `SELECT l.id, r.calc FROM First l INNER JOIN Second r ON l.id = r.id WHERE r.id = 'missing'`,
	}))
	if len(emptyBuild.Rows) != 0 || emptyBuild.Plan.BuildRows != 0 || len(emptyBuild.Plan.Reads) != 1 {
		t.Fatalf("empty build inner join did not short-circuit probe: rows=%d plan=%+v", len(emptyBuild.Rows), emptyBuild.Plan)
	}

	// 6. [P2-8] Header bounds checked after applySQLProjection & overlay-adjusted active sheet rows/cols in schema.
	isolateTestStorage(t)
	smallFile := editWorkbookFixture(t, map[string]string{
		"Main": sheetXML(str("A1", "id"), str("A2", "1")),
	}, "", "")
	aProj, _ := recordOpen(t, smallFile)
	bookProj := sourceBookID(aProj.currentWorkbook())
	stProj := decodeResponse[editState](t, editHTTP(t, aProj, "start", editRequest{Book: bookProj}, 200))
	opProj := editdoc.Operation{
		Request:  fmt.Sprintf("%032x", 10),
		Revision: stProj.Document.Revision,
		Action:   "change",
		Changes: []editdoc.Change{
			{Address: editdoc.Address{Sheet: "Main", Row: 4, Col: 1}, Value: editdoc.Value{Kind: "text", Raw: "new_hdr"}},
			{Address: editdoc.Address{Sheet: "Main", Row: 4, Col: 3}, Value: editdoc.Value{Kind: "text", Raw: "extra_col"}},
			{Address: editdoc.Address{Sheet: "Main", Row: 5, Col: 1}, Value: editdoc.Value{Kind: "text", Raw: "val5"}},
		},
	}
	savedProj := decodeResponse[editCommitResult](t, editHTTP(t, aProj, "commit", editRequest{Document: stProj.Document.Key, Operation: opProj}, 200))
	projSchema := decodeResponse[sqlSchemaResponse](t, sqlSchemaHTTP(t, aProj, sheetSQLSchemaRequest{
		Book: bookProj, Sheet: "Main", Header: 4, Document: &stProj.Document.Key, Revision: savedProj.Document.Revision,
	}))
	if projSchema.Header != 4 || projSchema.TotalRows != 1 || projSchema.TotalColumns != 3 ||
		projSchema.Sheets[0].Rows != 5 || projSchema.Sheets[0].Columns != 3 ||
		projSchema.Columns[0].Name != "new_hdr" || projSchema.Columns[2].Name != "extra_col" {
		t.Fatalf("projected schema mismatch: %+v", projSchema)
	}
	projQuery := decodeResponse[sheetSQLResult](t, sqlHTTP(t, aProj, sheetSQLRequest{
		Book: bookProj, Sheet: "Main", Header: 4, Document: &stProj.Document.Key, Revision: savedProj.Document.Revision,
		SQL: `SELECT new_hdr FROM Main`,
	}))
	if got := sqlRowStrings(projQuery); !reflect.DeepEqual(got, [][]string{{"val5"}}) {
		t.Fatalf("projected header query mismatch: %#v", got)
	}
	viewBody, _ := json.Marshal(map[string]any{
		"book":     bookProj,
		"action":   "save",
		"document": stProj.Document.Key,
		"revision": fmt.Sprintf("%d", savedProj.Document.Revision),
		"view":     sqlSavedView{Name: "OverlayHdr", Sheet: "Main", SQL: "SELECT new_hdr FROM Main", Header: 4},
	})
	if w := featureCall(t, aProj, "POST", "/api/sheet/sql/views", string(viewBody)); w.Code != 200 {
		t.Fatalf("projected view save failed: %d %s", w.Code, w.Body.String())
	}

	// 7. [P2-13] packJoinCellPtr packs all standard SourceTypes inline and overflows custom types cleanly.
	var extras []sqlCell
	for _, typ := range joinTypeStrings {
		for _, src := range joinSrcStrings {
			for _, miss := range []bool{false, true} {
				orig := sqlCell{raw: "v", typ: typ, sourceType: src, cacheMissing: miss}
				packed, overflowed := packJoinCellPtr(&orig, &extras)
				if overflowed || len(extras) != 0 {
					t.Fatalf("standard cell (%q, %q, %v) overflowed unexpectedly", typ, src, miss)
				}
				if got := unpackJoinCell(packed, extras); got != orig {
					t.Fatalf("round-trip mismatch: got %+v want %+v", got, orig)
				}
			}
		}
	}
	custom := sqlCell{raw: "x", typ: "s", sourceType: "custom-type", cacheMissing: true}
	packedCustom, overflowed := packJoinCellPtr(&custom, &extras)
	if !overflowed || len(extras) != 1 || unpackJoinCell(packedCustom, extras) != custom {
		t.Fatalf("custom cell overflow failed: overflow=%v extras=%+v", overflowed, extras)
	}

	// 8. [Opt 3] parseFastExactFixed exact parity against analysis.ParseExactNum.
	for _, rejectLZ := range []bool{false, true} {
		for _, raw := range []string{
			"", "+", "-", ".", "+.", "-.", "0", "-0", "+0", "0.0", "-0.000", "0.", ".0", ".5", "-.5",
			"100.", "100.000", "12.3400", "1.050", "00", "01", "-00", "+01", "0.50", "00.5",
			"1e5", "1.5e2", "1.5e0", "123456789012345678", "1234567890123456789",
			"123456789012345678.00", "0.000000000000000001", "1..0", "1.2.0", "100.a00", "abc",
		} {
			got, ok := parseFastExactFixed(raw, rejectLZ)
			want, wantOK := analysis.ParseExactNum(raw, rejectLZ)
			if ok {
				if !wantOK || got.Cmp(want) != 0 {
					t.Fatalf("parseFastExactFixed(%q, %v) = (%v, true), want (%v, %v)", raw, rejectLZ, got.ExactString(), want.ExactString(), wantOK)
				}
				gLo, gHi, gSc, gF := got.CanonicalFixed()
				wLo, wHi, wSc, wF := want.CanonicalFixed()
				if !gF || !wF || gLo != wLo || gHi != wHi || gSc != wSc {
					t.Fatalf("canonical mismatch for %q: (%d,%d,%d) vs (%d,%d,%d)", raw, gLo, gHi, gSc, wLo, wHi, wSc)
				}
			}
		}
	}
}

func TestSheetSQLPredicatesPackedKeysTopKAndUnionPassThrough(t *testing.T) {
	// 1. O(1) IN / NOT IN 3-valued NULL, cross-type, textAmounts, and >59-bit/negative numbers.
	inCases := []struct {
		name        string
		op          string
		lits        []sheetsql.Literal
		cell        sqlCell
		ok          bool
		textAmounts bool
		want        bool
	}{
		{"in_text_hit", "IN", []sheetsql.Literal{{Kind: "text", Text: "a"}, {Kind: "text", Text: "b"}}, sqlCell{typ: "s", raw: "b"}, true, false, true},
		{"in_text_with_null_hit", "IN", []sheetsql.Literal{{Kind: "null"}, {Kind: "text", Text: "a"}}, sqlCell{typ: "s", raw: "a"}, true, false, true},
		{"not_in_text_with_null_miss", "NOT IN", []sheetsql.Literal{{Kind: "null"}, {Kind: "text", Text: "b"}}, sqlCell{typ: "s", raw: "a"}, true, false, false},
		{"not_in_text_with_null_hit", "NOT IN", []sheetsql.Literal{{Kind: "null"}, {Kind: "text", Text: "a"}}, sqlCell{typ: "s", raw: "a"}, true, false, false},
		{"not_in_text_clean_miss", "NOT IN", []sheetsql.Literal{{Kind: "text", Text: "b"}, {Kind: "text", Text: "c"}}, sqlCell{typ: "s", raw: "a"}, true, false, true},
		{"not_in_mixed_text_amount_true", "NOT IN", []sheetsql.Literal{{Kind: "text", Text: "foo"}, {Kind: "number", Text: "200"}}, sqlCell{typ: "inlineStr", raw: "100"}, true, true, true},
		{"in_mixed_text_amount_hit", "IN", []sheetsql.Literal{{Kind: "text", Text: "foo"}, {Kind: "number", Text: "100.00"}}, sqlCell{typ: "inlineStr", raw: "100"}, true, true, true},
		{"not_in_mixed_text_non_num", "NOT IN", []sheetsql.Literal{{Kind: "text", Text: "foo"}, {Kind: "number", Text: "200"}}, sqlCell{typ: "inlineStr", raw: "bar"}, true, true, false},
		{"in_num_packed_decimal", "IN", []sheetsql.Literal{{Kind: "number", Text: "12.50"}, {Kind: "number", Text: "-7.25"}, {Kind: "number", Text: "9007199254740993.125"}}, sqlCell{typ: "n", raw: "12.5"}, true, false, true},
		{"in_num_neg", "IN", []sheetsql.Literal{{Kind: "number", Text: "12.50"}, {Kind: "number", Text: "-7.25"}}, sqlCell{typ: "n", raw: "-7.250"}, true, false, true},
		{"in_num_large", "IN", []sheetsql.Literal{{Kind: "number", Text: "9007199254740993.125"}}, sqlCell{typ: "n", raw: "9007199254740993.1250"}, true, false, true},
		{"in_bool_hit", "IN", []sheetsql.Literal{{Kind: "boolean", Text: "true"}, {Kind: "null"}}, sqlCell{typ: "b", raw: "1"}, true, false, true},
		{"not_in_bool_mixed_unknown", "NOT IN", []sheetsql.Literal{{Kind: "boolean", Text: "false"}, {Kind: "text", Text: "TRUE"}}, sqlCell{typ: "b", raw: "1"}, true, false, false},
		{"not_in_null_cell", "NOT IN", []sheetsql.Literal{{Kind: "text", Text: "a"}}, sqlCell{}, false, false, false},
	}
	for _, tc := range inCases {
		pred, err := compileSQLTest(1, sheetsql.Condition{Op: tc.op, Values: tc.lits})
		if err != nil {
			t.Fatalf("%s: compileSQLTest: %v", tc.name, err)
		}
		if got := evalSQLTestOnCellPtr(&tc.cell, tc.ok, tc.textAmounts, &pred); got != tc.want {
			t.Fatalf("%s: got %v want %v", tc.name, got, tc.want)
		}
	}

	// 2. Multi-wildcard LIKE and UTF-8 underscore matching.
	likeCases := []struct {
		pattern, text string
		want          bool
	}{
		{"foo%bar%baz", "fooXXbarYYbaz", true},
		{"foo%bar%baz", "fooXXbarYYba", false},
		{"foo%bar%baz", "XfooXXbarYYbaz", false},
		{"%a%b%", "xayb", true},
		{"%a%b%", "xbya", false},
		{"a%%b", "ab", true},
		{"a%%b", "a", false},
		{"a%%b", "aba", false},
		{"甲_乙%丙", "甲中乙123丙", true},
		{"甲_乙%丙", "甲乙123丙", false},
	}
	for _, tc := range likeCases {
		p := compileSQLLike(tc.pattern)
		if got := p.matches(tc.text); got != tc.want {
			t.Fatalf("LIKE(%q, %q) = %v want %v", tc.pattern, tc.text, got, tc.want)
		}
	}

	// 3. isPlainExactDecimal soundness against analysis.ParseResultNumber.
	for _, s := range []string{
		"", "+", "-", ".", "+.", "-.", "0", "-0", "+0.0", ".5", "5.", "1..2",
		"9007199254740993.125", "-123456789012345678901234567890123456",
		"1234567890123456789012345678901234567", "1e5", "1,000", " 12", "12 ", "abc",
	} {
		if isPlainExactDecimal(s) {
			if _, ok := analysis.ParseResultNumber(s); !ok {
				t.Fatalf("isPlainExactDecimal(%q) = true, but ParseResultNumber rejected it", s)
			}
		}
	}

	// 4. GROUP BY packed numeric keys + COUNT(DISTINCT) + ORDER BY LIMIT Top-K stability + UNION ALL pass-through sink.
	isolateTestStorage(t)
	app, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	var csv strings.Builder
	csv.WriteString("grp,val\n")
	for i := 0; i < 400; i++ {
		// 100 distinct decimal groups (0.25 .. 25.00), 4 rows each, with equal counts to test Top-K tie-break stability.
		g := i % 100
		fmt.Fprintf(&csv, "%d.%02d,%d.5\n", g/4, (g%4)*25, i%10)
	}
	path := filepath.Join(t.TempDir(), "agg.csv")
	if err := os.WriteFile(path, []byte(csv.String()), 0600); err != nil {
		t.Fatal(err)
	}
	if err := app.OpenPath(path); err != nil {
		t.Fatal(err)
	}
	wb := app.currentWorkbook()
	if _, err := wb.BuildIndex(wb.Sheets[0], nil, nil); err != nil {
		t.Fatal(err)
	}
	runSQL := func(q string) sheetSQLResult {
		t.Helper()
		return decodeResponse[sheetSQLResult](t, sqlHTTP(t, app, sheetSQLRequest{Book: sourceBookID(wb), Sheet: wb.Sheets[0].Name, Header: 1, SQL: q}))
	}
	// Top-K heap path (100 groups, LIMIT 5 -> 5 < 100/4=25) with tied sort keys.
	qTopK := "SELECT grp, COUNT(*) AS cnt, COUNT(DISTINCT val) AS dv FROM sheet GROUP BY grp ORDER BY cnt DESC LIMIT 5 OFFSET 2"
	res := runSQL(qTopK)
	if len(res.Rows) != 5 {
		t.Fatalf("expected 5 Top-K rows, got %d", len(res.Rows))
	}
	// Verify exact match against full-sort result (LIMIT 100 -> takes full sort, slice [2:7]).
	resFull := runSQL("SELECT grp, COUNT(*) AS cnt, COUNT(DISTINCT val) AS dv FROM sheet GROUP BY grp ORDER BY cnt DESC LIMIT 100")
	for i := range 5 {
		gotG, wantG := *res.Rows[i].Values[0], *resFull.Rows[i+2].Values[0]
		gotDV, wantDV := *res.Rows[i].Values[2], *resFull.Rows[i+2].Values[2]
		if gotG != wantG || gotDV != wantDV {
			t.Fatalf("Top-K mismatch at %d: got (%s, dv=%s) want (%s, dv=%s)", i, gotG, gotDV, wantG, wantDV)
		}
	}

	// UNION ALL pass-through streaming to s.sink with OFFSET + LIMIT.
	unionSQL := "SELECT grp, val FROM sheet WHERE grp BETWEEN 0 AND 1 UNION ALL SELECT grp, val FROM sheet WHERE grp BETWEEN 2 AND 3 LIMIT 15 OFFSET 5"
	wantUnion := runSQL(unionSQL)
	stmt, err := sheetsql.Parse(unionSQL)
	if err != nil {
		t.Fatal(err)
	}
	binder := sqlBinder{app: app, wb: wb, req: sheetSQLRequest{SQL: unionSQL, Book: sourceBookID(wb), Sheet: wb.Sheets[0].Name, Header: 1}, plan: &sqlExecutionPlan{}}
	src, bound, err := binder.bind(t.Context(), stmt)
	if err != nil {
		t.Fatal(err)
	}
	var streamed []sqlResultRow
	src.strictOutput = true
	src.sink = func(row sqlResultRow) error {
		cp := sqlResultRow{Kinds: row.Kinds, Values: make([]*string, len(row.Values))}
		for i, p := range row.Values {
			if p != nil {
				s := *p
				cp.Values[i] = &s
			}
		}
		streamed = append(streamed, cp)
		return nil
	}
	if _, err := src.execute(t.Context(), bound, 0); err != nil {
		t.Fatal(err)
	}
	if len(streamed) != len(wantUnion.Rows) {
		t.Fatalf("UNION ALL pass-through count=%d want %d", len(streamed), len(wantUnion.Rows))
	}
	for i := range streamed {
		if streamed[i].Kinds != wantUnion.Rows[i].Kinds || *streamed[i].Values[0] != *wantUnion.Rows[i].Values[0] || *streamed[i].Values[1] != *wantUnion.Rows[i].Values[1] {
			t.Fatalf("UNION ALL pass-through row %d mismatch", i)
		}
	}
}
