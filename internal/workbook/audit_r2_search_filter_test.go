package workbook

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"excellens/internal/conditional"
	"excellens/internal/formats"
)

func buildAuditXLSX(t *testing.T, sstStrings []string, stylesXML, sheetBody string) (*Workbook, *SheetIndex) {
	t.Helper()
	isolateTestStorage(t)
	file := filepath.Join(t.TempDir(), "audit_r2.xlsx")

	var sst bytes.Buffer
	sst.WriteString(`<?xml version="1.0" encoding="UTF-8"?><sst xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">`)
	for _, s := range sstStrings {
		fmt.Fprintf(&sst, `<si><t>%s</t></si>`, s)
	}
	sst.WriteString(`</sst>`)

	if stylesXML == "" {
		stylesXML = `<?xml version="1.0" encoding="UTF-8"?>
<styleSheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">
  <numFmts count="2">
    <numFmt numFmtId="164" formatCode="yyyy-mm-dd"/>
    <numFmt numFmtId="165" formatCode="&quot;USD&quot;#,##0.00"/>
  </numFmts>
  <fonts count="1"><font><sz val="11"/><name val="Calibri"/></font></fonts>
  <fills count="1"><fill><patternFill patternType="none"/></fill></fills>
  <borders count="1"><border/></borders>
  <cellXfs count="3">
    <xf numFmtId="0" fontId="0" fillId="0" borderId="0"/>
    <xf numFmtId="164" fontId="0" fillId="0" borderId="0" applyNumberFormat="1"/>
    <xf numFmtId="165" fontId="0" fillId="0" borderId="0" applyNumberFormat="1"/>
  </cellXfs>
</styleSheet>`
	}

	sheetXML := `<?xml version="1.0" encoding="UTF-8"?><worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData>` +
		sheetBody + `</sheetData></worksheet>`

	parts := map[string][]byte{
		"xl/workbook.xml":            []byte(`<workbook xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><sheets><sheet name="Sheet1" sheetId="1" r:id="s1"/></sheets></workbook>`),
		"xl/_rels/workbook.xml.rels": []byte(`<Relationships><Relationship Id="s1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet1.xml"/></Relationships>`),
		"xl/sharedStrings.xml":       sst.Bytes(),
		"xl/styles.xml":              []byte(stylesXML),
		"xl/worksheets/sheet1.xml":   []byte(sheetXML),
	}

	f, err := os.Create(file)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for name, content := range parts {
		e, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.Write(content); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	w, err := OpenWorkbook(file)
	if err != nil {
		t.Fatal(err)
	}
	idx, err := w.BuildIndex(w.Sheets[0], nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(idx.ReleaseMapping)
	return w, idx
}

func TestAuditR2SearchRowStyleAndEmptyStyleOverride(t *testing.T) {
	// [HIGH-1]: <row s="1"> sets date format yyyy-mm-dd (45000 -> 2023-03-15);
	// explicit empty s="" resets style to 0 (General) matching readRowFromFile;
	// out-of-bounds <row s="999"> clamps to 0.
	sheetBody := strings.Join([]string{
		`<row r="1"><c r="A1" t="s"><v>0</v></c></row>`,
		`<row r="2" s="1"><c r="A2"><v>45000</v></c><c r="B2" s=""><v>45000</v></c><c r="C2" s="2"><v>1234.5</v></c></row>`,
		`<row r="3" s="999"><c r="A3"><v>45000</v></c></row>`,
	}, "")
	w, idx := buildAuditXLSX(t, []string{"Header"}, "", sheetBody)

	// Date format inherited from <row s="1"> must match A2 ONLY (not B2 with s="" and not A3 with s="999").
	hits, trunc, err := w.SearchSheet(idx, "Sheet1", "2023-03-15", "value", 10, nil, nil)
	if err != nil || trunc {
		t.Fatalf("SearchSheet date err=%v trunc=%v", err, trunc)
	}
	if len(hits) != 1 || hits[0].Ref != "A2" || hits[0].Value != "2023-03-15" {
		t.Fatalf("expected single hit A2=2023-03-15, got %+v", hits)
	}

	// Raw search "45000" matches A2 (formatted), B2 (General "45000"), A3 (General "45000").
	rawHits, _, err := w.SearchSheet(idx, "Sheet1", "45000", "value", 10, nil, nil)
	if err != nil {
		t.Fatalf("SearchSheet raw err=%v", err)
	}
	wantRaw, _, err := w.searchSheetLegacy(idx, "Sheet1", "45000", "value", 10, nil, nil)
	if err != nil {
		t.Fatalf("legacy err=%v", err)
	}
	if !reflect.DeepEqual(rawHits, wantRaw) {
		t.Fatalf("row style raw hits mismatch:\ngot:  %+v\nwant: %+v", rawHits, wantRaw)
	}

	// Filter also obeys s="" override on <row s="1">.
	rows, err := w.FilterSheetWithOptions(idx, []FilterRule{{Column: 2, Operator: "equals", Value: "45000"}}, FilterOptions{HeaderRow: 1}, nil, nil)
	if err != nil {
		t.Fatalf("FilterSheetWithOptions err=%v", err)
	}
	if !slices.Equal(rows, []int{0, 1}) {
		t.Fatalf("expected header+row2 for B2 s=\"\" override, got %v", rows)
	}
}

func TestAuditR2SearchFormulaModeFormattingTrimAndSharedSentinel(t *testing.T) {
	// [MEDIUM-1]:
	// - Format numeric cached values with cell/row Style and normalize -0 -> "0".
	// - TrimSpace on <f> body (including whitespace-only <f t="shared" si="0">   </f>).
	// - Check t="shared" before resolving si, and emit missing-anchor sentinel.
	sheetBody := strings.Join([]string{
		`<row r="1"><c r="A1"><f t="shared" si="0" ref="A1:A3"> SUM(B1:C1) </f><v>1234.5</v></c></row>`,
		`<row r="2" s="2"><c r="A2"><f t="shared" si="0">   </f><v>1234.5</v></c><c r="B2" s=""><f> C2*1 </f><v>-0</v></c></row>`,
		`<row r="3"><c r="A3" s="2"><f si="0"/><v>50</v></c><c r="B3"><f t="shared" si="99"/><v>7</v></c></row>`,
	}, "")
	w, idx := buildAuditXLSX(t, nil, "", sheetBody)

	// 1. Trimmed explicit formula + whitespace-only shared follower + row-level style formatting.
	hits, _, err := w.SearchSheet(idx, "Sheet1", "SUM(", "formula", 10, nil, nil)
	if err != nil {
		t.Fatalf("formula SUM( err=%v", err)
	}
	if len(hits) != 2 {
		t.Fatalf("expected 2 SUM( hits (A1 anchor + A2 whitespace-only shared follower, NOT A3 without t=shared), got %+v", hits)
	}
	if hits[0].Ref != "A1" || hits[0].Formula != "=SUM(B1:C1)" || hits[0].Value != "1234.5" {
		t.Fatalf("A1 hit mismatch: %+v", hits[0])
	}
	if hits[1].Ref != "A2" || hits[1].Formula != "=SUM(B2:C2)" || hits[1].Value != "USD1,234.50" {
		t.Fatalf("A2 hit mismatch (expected row style USD1,234.50 & resolved shared formula): %+v", hits[1])
	}

	// 2. Reference search on B2 hits A2 and formats cached value with row style.
	refHits, _, err := w.SearchSheet(idx, "Sheet1", "B2", "reference", 10, nil, nil)
	if err != nil {
		t.Fatalf("reference B2 err=%v", err)
	}
	if len(refHits) != 1 || refHits[0].Ref != "A2" || refHits[0].Formula != "=SUM(B2:C2)" || refHits[0].Value != "USD1,234.50" {
		t.Fatalf("reference B2 hit mismatch: %+v", refHits)
	}

	// 3. Trimmed formula with -0 normalized to "0".
	negZeroHits, _, err := w.SearchSheet(idx, "Sheet1", "C2*1", "formula", 10, nil, nil)
	if err != nil {
		t.Fatalf("formula C2*1 err=%v", err)
	}
	if len(negZeroHits) != 1 || negZeroHits[0].Ref != "B2" || negZeroHits[0].Formula != "=C2*1" || negZeroHits[0].Value != "0" {
		t.Fatalf("B2 -0 normalization mismatch: %+v", negZeroHits)
	}

	// 4. Missing shared anchor emits sentinel matching reader.go.
	missingHits, _, err := w.SearchSheet(idx, "Sheet1", "未找到主公式", "formula", 10, nil, nil)
	if err != nil {
		t.Fatalf("missing anchor search err=%v", err)
	}
	if len(missingHits) != 1 || missingHits[0].Ref != "B3" || missingHits[0].Formula != "[共享公式组 si=99：未找到主公式]" {
		t.Fatalf("missing shared anchor sentinel mismatch: %+v", missingHits)
	}
}

func TestAuditR2SearchBlockAndRowMayMatchPIAndMultiT(t *testing.T) {
	// [MEDIUM-2]: Enough rows (>= 16) to engage blockMayMatch AND rowInnerMayMatch.
	var sb strings.Builder
	for r := 1; r <= 24; r++ {
		switch r {
		case 10:
			fmt.Fprintf(&sb, `<row r="%d"><c r="A%d" t="str"><v>alpha<?pi target?>beta</v></c></row>`, r, r)
		case 11:
			fmt.Fprintf(&sb, `<row r="%d"><c r="A%d" t="inlineStr"><is><t>gamma<?pi?>delta</t></is></c></row>`, r, r)
		case 12:
			fmt.Fprintf(&sb, `<row r="%d"><c r="A%d" t="inlineStr"><is><t>multi-</t><t>t-needle</t></is></c></row>`, r, r)
		default:
			fmt.Fprintf(&sb, `<row r="%d"><c r="A%d" t="inlineStr"><is><t>plain-row-%d</t></is></c></row>`, r, r, r)
		}
	}
	w, idx := buildAuditXLSX(t, nil, "", sb.String())

	for _, tc := range []struct {
		query   string
		wantRef string
		wantVal string
	}{
		{"alphabeta", "A10", "alphabeta"},
		{"gammadelta", "A11", "gammadelta"},
		{"multi-t-needle", "A12", "multi-t-needle"},
	} {
		hits, _, err := w.SearchSheet(idx, "Sheet1", tc.query, "value", 10, nil, nil)
		if err != nil {
			t.Fatalf("query=%q err=%v", tc.query, err)
		}
		if len(hits) != 1 || hits[0].Ref != tc.wantRef || hits[0].Value != tc.wantVal {
			t.Fatalf("query=%q got=%+v want Ref=%s Value=%s", tc.query, hits, tc.wantRef, tc.wantVal)
		}
	}

	// Verify plain single-<t> inlineStr block still fast-rejects without tripping on <row>.
	matcher, err := newSearchMatcher("Sheet1", "absent-xyz-token", "value")
	if err != nil {
		t.Fatal(err)
	}
	plan := newXLSXSearchPlan(w, idx, "Sheet1", "value", matcher, 100)
	plainBlock := []byte(`<row r="1"><c r="A1" t="inlineStr"><is><t>North</t></is></c></row><row r="2"><c r="A2" t="inlineStr"><is><t>South</t></is></c></row>`)
	if plan.blockMayMatch(plainBlock) {
		t.Fatal("plain single-<t> inlineStr block should fast-reject cleanly")
	}
	if !plan.blockMayMatch([]byte(`<row r="1"><c r="A1" t="inlineStr"><is><t>foo</t><t>bar</t></is></c></row>`)) {
		t.Fatal("multi-<t> inlineStr block must NOT fast-reject")
	}
	if !plan.blockMayMatch([]byte(`<row r="1"><c r="A1"><v>foo<?pi?>bar</v></c></row>`)) {
		t.Fatal("processing instruction block must NOT fast-reject")
	}
}

func TestSearchLongInlineRunsAcrossTile(t *testing.T) {
	// Keep each cell inside Excel's character limit. UTF-8 text spans a
	// 64 KiB search tile between the opening <is> and the first </t>.
	var sheet strings.Builder
	sheet.WriteString(`<row r="1"><c r="A1" t="inlineStr"><is><r><t>`)
	sheet.WriteString(strings.Repeat("界", 24000))
	sheet.WriteString(`needle-</t></r><r><t>tail</t></r></is></c></row>`)
	for r := 2; r <= 12; r++ {
		fmt.Fprintf(&sheet, `<row r="%d"><c><v>1</v></c></row>`, r)
	}
	w, idx := buildAuditXLSX(t, nil, "", sheet.String())
	hits, _, err := w.SearchSheet(idx, "Sheet1", "needle-tail", "value", 10, nil, nil)
	if err != nil || len(hits) != 1 || hits[0].Ref != "A1" || !strings.HasSuffix(hits[0].Value, "needle-tail") {
		t.Fatalf("cross-run search returned %d hits, err=%v", len(hits), err)
	}
}

func TestAuditR2SearchSelfClosingAndMissingVInvalidSST(t *testing.T) {
	sheetBody := strings.Join([]string{
		`<row r="1"><c r="A1" t="s"><v>0</v></c></row>`,
		`<row r="2"><c r="A2" t="s"/><c r="B2" t="s"><f>A1</f></c></row>`,
	}, "")
	w, idx := buildAuditXLSX(t, []string{"Valid"}, "", sheetBody)

	hits, _, err := w.SearchSheet(idx, "Sheet1", "[共享字符串索引无效]", "value", 10, nil, nil)
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	want, _, err := w.searchSheetLegacy(idx, "Sheet1", "[共享字符串索引无效]", "value", 10, nil, nil)
	if err != nil {
		t.Fatalf("legacy err=%v", err)
	}
	if len(hits) != 2 || !reflect.DeepEqual(hits, want) {
		t.Fatalf("invalid SST without <v> mismatch:\ngot:  %+v\nwant: %+v", hits, want)
	}
}

func TestAuditR2StrictCellRefValidationSearchAndFilter(t *testing.T) {
	validCases := map[string]int{
		"A1":         1,
		"z9":         26,
		"AA10":       27,
		"XFD1048576": formats.ExcelColumns,
	}
	for ref, want := range validCases {
		if got := parseStrictCellRefColBytes([]byte(ref)); got != want {
			t.Fatalf("parseStrictCellRefColBytes(%q) = %d, want %d", ref, got, want)
		}
	}
	invalidCases := []string{"", "A", "1", "A0", "A00", "Afoo", "A1foo", "XFE1", "AAAA1", "$A$1", " A1", "A1 ", "A-1"}
	for _, ref := range invalidCases {
		if got := parseStrictCellRefColBytes([]byte(ref)); got != 0 {
			t.Fatalf("parseStrictCellRefColBytes(%q) = %d, want 0", ref, got)
		}
	}

	for _, badRef := range []string{"A0", "Afoo"} {
		t.Run(badRef, func(t *testing.T) {
			sheetBody := fmt.Sprintf(`<row r="1"><c r="%s"><v>12345</v></c></row>`, badRef)
			w, idx := buildAuditXLSX(t, nil, "", sheetBody)

			if _, _, err := w.SearchSheet(idx, "Sheet1", "12345", "value", 10, nil, nil); err == nil {
				t.Fatalf("SearchSheet accepted invalid ref %q", badRef)
			}
			if _, err := w.FilterSheetWithOptions(idx, []FilterRule{{Column: 1, Operator: "equals", Value: "12345"}}, FilterOptions{}, nil, nil); err == nil {
				t.Fatalf("FilterSheetWithOptions accepted invalid ref %q", badRef)
			}
		})
	}
}

func TestAuditR2FilterNonMonotonicCellsEntityNegZeroWhitespaceAndDictBranch(t *testing.T) {
	// [MEDIUM-3] non-monotonic <c> order (C2 before A2) & trailing <mc:AlternateContent>
	// [LOW/MEDIUM-4] entity-encoded negative zero &#45;0
	// [LOW/MEDIUM-6] \v and \f ASCII whitespace in parseFilterNumber
	sheetBody := strings.Join([]string{
		`<row r="1"><c r="A1" t="inlineStr"><is><t>Name</t></is></c><c r="B1" t="inlineStr"><is><t>Val</t></is></c><c r="C1" t="inlineStr"><is><t>Extra</t></is></c></row>`,
		`<row r="2"><c r="C2"><v>999</v></c><c r="B2"><v>&#45;0</v></c><c r="A2" t="inlineStr"><is><t>OutOfOrderHit</t></is></c></row>`,
		`<row r="3"><c r="A3" t="inlineStr"><is><t>AltHit</t></is></c><c r="C3"><v>5</v></c><mc:AlternateContent xmlns:mc="http://schemas.openxmlformats.org/markup-compatibility/2006"><mc:Choice Requires="x"><c r="D3"><v>1</v></c></mc:Choice></mc:AlternateContent></row>`,
	}, "")
	w, idx := buildAuditXLSX(t, nil, "", sheetBody)

	// Filter on Col 1 (phase1Last=1 < C2=3): must NOT break early at C2!
	got, err := w.FilterSheetWithOptions(idx, []FilterRule{{Column: 1, Operator: "equals", Value: "outoforderhit"}}, FilterOptions{HeaderRow: 1}, nil, nil)
	if err != nil {
		t.Fatalf("non-monotonic filter err=%v", err)
	}
	if !slices.Equal(got, []int{0, 1}) {
		t.Fatalf("non-monotonic filter missed A2 after C2: got %v", got)
	}

	// Trailing mc:AlternateContent after phase1Last must fall back cleanly instead of breaking early.
	gotAlt, err := w.FilterSheetWithOptions(idx, []FilterRule{{Column: 1, Operator: "equals", Value: "althit"}}, FilterOptions{HeaderRow: 1}, nil, nil)
	if err != nil {
		t.Fatalf("mc:AlternateContent filter err=%v", err)
	}
	if !slices.Equal(gotAlt, []int{0, 2}) {
		t.Fatalf("mc:AlternateContent filter got %v, want [0 2]", gotAlt)
	}

	// Entity-encoded negative zero &#45;0 under General style must format to "0" (not "-0").
	gotZero, err := w.FilterSheetWithOptions(idx, []FilterRule{{Column: 2, Operator: "contains", Value: "-"}}, FilterOptions{HeaderRow: 1}, nil, nil)
	if err != nil {
		t.Fatalf("entity -0 filter err=%v", err)
	}
	if !slices.Equal(gotZero, []int{0}) {
		t.Fatalf("entity &#45;0 should format to \"0\" (not contain \"-\"), got %v", gotZero)
	}

	// \v and \f ASCII whitespace in parseFilterNumber and parseFilterNumberBytes.
	for _, s := range []string{"\v123.5\f", "\f-42\v", "\v  1,234.50 \f"} {
		v1, ok1 := parseFilterNumber(s)
		v2, ok2 := parseFilterNumberBytes([]byte(s))
		if !ok1 || !ok2 || v1 != v2 {
			t.Fatalf("parseFilterNumber(%q) = (%g,%v) bytes=(%g,%v)", s, v1, ok1, v2, ok2)
		}
	}

	// Dictionary branch must NOT publish empty/corrupt builders for uncached sort columns.
	// Build a >=1024-row sheet, warm Col 1 only, then run serial dictionary scan with uncached Col 2 sort.
	origMin := parallelFilterMinRows
	defer func() { parallelFilterMinRows = origMin }()
	parallelFilterMinRows = 1 << 30
	var large bytes.Buffer
	large.WriteString("Cat,Amt\n")
	for i := 1; i <= 1200; i++ {
		fmt.Fprintf(&large, "C%d,%d\n", i%4, 1201-i)
	}
	cw, cidx := openIndexText(t, "dict_pub.csv", large.Bytes())
	t.Cleanup(cidx.ReleaseMapping)
	// Warm Col 1 only.
	if _, _, err := cw.DistinctColumnValues(cidx, 1, 1, 100, nil); err != nil {
		t.Fatal(err)
	}
	// Run filter on warm Col 1 + sort on cold Col 2 via serial scanner.scan (using small matched count < 512).
	scanner, err := newFilterScanner(cw, cidx, []FilterRule{{Column: 1, Operator: "equals", Value: "C0"}}, []SortKey{{Column: 2, Mode: "number"}}, true, false)
	if err != nil {
		t.Fatal(err)
	}
	defer scanner.close()
	if err := scanner.scan(context.Background(), 0, 1, func(int, bool) error { return nil }, nil); err != nil {
		t.Fatal(err)
	}
	// Col 2 must NOT have been published by the dictionary branch with empty/unpopulated entries!
	if _, cached := cw.cachedColumns(cidx, []int{2}); cached {
		t.Fatal("dictionary branch must not publish unpopulated builder for uncached sort column 2")
	}
}

func TestAuditR2FilterParallelSortBoundedStreamingAndErrorCancel(t *testing.T) {
	// [HIGH-3]: Exercise BOTH filterRowOrderParallel and filterDictSortParallel
	// with tight chunk row & byte caps (forcing multi-chunk streaming AND
	// early-stop + consumer remainder drain), plus immediate worker error cancellation.
	origMin := parallelFilterMinRows
	origDictChunk := parallelDictSortChunkRows
	origByteCap := parallelSortChunkByteCapOverride
	defer func() {
		parallelFilterMinRows = origMin
		parallelDictSortChunkRows = origDictChunk
		parallelSortChunkByteCapOverride = origByteCap
	}()

	isolateTestStorage(t)
	var csvBuf bytes.Buffer
	csvBuf.WriteString("Group,Tag,Payload\n")
	payloadPad := strings.Repeat("P", 256)
	for i := 1; i <= 2500; i++ {
		fmt.Fprintf(&csvBuf, "G%d,T%d,%s-%05d\n", i%2, i%5, payloadPad, 2501-i)
	}
	cw, cidx := openIndexText(t, "bounded_sort.csv", csvBuf.Bytes())
	t.Cleanup(cidx.ReleaseMapping)

	rules := []FilterRule{{Column: 1, Operator: "equals", Value: "G0"}}
	opts := FilterOptions{
		HeaderRow: 1,
		SortKeys:  []SortKey{{Column: 3, Mode: "text", Descending: false}},
	}

	// Reference serial order.
	cw.clearColumnCache()
	parallelFilterMinRows = 1 << 30
	want, err := cw.FilterSheetWithOptions(cidx, rules, opts, nil, nil)
	if err != nil {
		t.Fatalf("serial err=%v", err)
	}

	// Parallel cold scan with tiny byte cap (forces early stop + remainder drain + column dict continuity).
	cw.clearColumnCache()
	parallelFilterMinRows = 512
	parallelSortChunkByteCapOverride = 16 << 10 // 16 KiB per chunk -> triggers early stop on 256B payloads!
	gotParallel, err := cw.FilterSheetWithOptions(cidx, rules, opts, nil, nil)
	if err != nil {
		t.Fatalf("bounded parallel err=%v", err)
	}
	if !slices.Equal(gotParallel, want) {
		t.Fatalf("bounded filterRowOrderParallel mismatch: len=%d vs %d", len(gotParallel), len(want))
	}
	// Verify column cache published cleanly even after early-stop drain!
	if _, cached := cw.cachedColumns(cidx, []int{1}); !cached {
		t.Fatal("expected filter column 1 dictionary cache to remain complete after early-stop drain")
	}

	// Warm filter + cold sort -> exercises bounded streaming filterDictSortParallel with 256-row sub-chunks & 16 KiB byte cap!
	parallelDictSortChunkRows = 256
	gotDictSort, err := cw.FilterSheetWithOptions(cidx, rules, opts, nil, nil)
	if err != nil {
		t.Fatalf("bounded filterDictSortParallel err=%v", err)
	}
	if !slices.Equal(gotDictSort, want) {
		t.Fatalf("bounded filterDictSortParallel mismatch: len=%d vs %d", len(gotDictSort), len(want))
	}

	// Worker error cancellation: inject a corrupt ELNROW03 row near the end of a multi-chunk file
	// and verify the real framing error is returned (NOT context.Canceled) in both parallel paths!
	t.Run("error-not-masked-by-cancel", func(t *testing.T) {
		dir := t.TempDir()
		rowsPath := filepath.Join(dir, "corrupt.rows")
		f, err := os.Create(rowsPath)
		if err != nil {
			t.Fatal(err)
		}
		ew, err := newExternalRowWriter(f)
		if err != nil {
			t.Fatal(err)
		}
		defer ew.offsets.Close()
		if err := ew.row([]string{"G", "V"}); err != nil {
			t.Fatal(err)
		}
		for i := 1; i <= 2000; i++ {
			if err := ew.row([]string{"G0", fmt.Sprintf("V%05d", i)}); err != nil {
				t.Fatal(err)
			}
		}
		// Append a corrupt dense row (claims 2 cols, truncated after 1).
		badStart := ew.count
		badRec := append(binary.AppendUvarint(nil, denseTextRowFlag|2), 1, 'x')
		if err := ew.writeDirect(badRec); err != nil {
			t.Fatal(err)
		}
		ew.rows++
		if err := ew.complete(badStart); err != nil {
			t.Fatal(err)
		}
		if err := ew.finish(); err != nil {
			t.Fatal(err)
		}
		_ = f.Close()

		idxPath := filepath.Join(dir, "corrupt.idx")
		rawIdx := &SheetIndex{XMLPath: rowsPath, IndexPath: idxPath, Dimension: ew.dimension(), MaxRow: ew.rows, MaxCol: ew.cols, XMLSize: ew.count, RowIndex: NewRowIndex(ew.offsets.Rows()), HyperlinkStart: -1}
		if err := writeIndex(rawIdx, ew.offsets.Count(), ew.offsets.SpillFile()); err != nil {
			t.Fatal(err)
		}
		rawIdx.ReleaseMapping()
		loaded, err := loadIndex(idxPath, rowsPath, "CSV")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(loaded.ReleaseMapping)
		wb := &Workbook{CacheDir: t.TempDir(), Sheets: []SheetMeta{{Name: "CSV"}}}

		parallelFilterMinRows = 512
		parallelSortChunkByteCapOverride = 0
		_, err = wb.FilterSheetWithOptions(loaded, []FilterRule{{Column: 1, Operator: "equals", Value: "G0"}}, FilterOptions{
			HeaderRow: 1,
			SortKeys:  []SortKey{{Column: 2, Mode: "text"}},
		}, nil, nil)
		if err == nil {
			t.Fatal("expected error for corrupt row in filterRowOrderParallel")
		}
		if errors.Is(err, context.Canceled) {
			t.Fatalf("real worker error was masked by context.Canceled: %v", err)
		}

		// Also exercise filterDictSortParallel error cancellation by warming Col 1 cache.
		colCache := beginColumnCache(loaded.RowCount())
		for i := 0; i < loaded.RowCount(); i++ {
			colCache = writeColumnCacheBytes(colCache, i, []byte("G0"), 2)
		}
		wb.cacheColumn(loaded, 1, colCache)
		parallelDictSortChunkRows = 256
		_, err = wb.FilterSheetWithOptions(loaded, []FilterRule{{Column: 1, Operator: "equals", Value: "G0"}}, FilterOptions{
			HeaderRow: 1,
			SortKeys:  []SortKey{{Column: 2, Mode: "text"}},
		}, nil, nil)
		if err == nil {
			t.Fatal("expected error for corrupt row in filterDictSortParallel")
		}
		if errors.Is(err, context.Canceled) {
			t.Fatalf("filterDictSortParallel worker error was masked by context.Canceled: %v", err)
		}
	})
}

func TestAuditR2ConditionalStatsParallelErrorPrecedenceAndParity(t *testing.T) {
	origMin := statParallelMinRows
	defer func() { statParallelMinRows = origMin }()

	// Build a multi-chunk conditional formatting XLSX with diverse edge cases.
	const n = 9000 // > 2 * statDecodeChunkRows (4096) so parallel workers run concurrently!
	isolateTestStorage(t)
	source := filepath.Join(t.TempDir(), "cf_audit.xlsx")
	f, err := os.Create(source)
	if err != nil {
		t.Fatal(err)
	}
	z := zip.NewWriter(f)
	writePart := func(name, body string) {
		w, err := z.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	writePart("[Content_Types].xml", `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="xml" ContentType="application/xml"/><Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/></Types>`)
	writePart("xl/workbook.xml", `<workbook xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><sheets><sheet name="Ledger" sheetId="1" r:id="rId1"/></sheets></workbook>`)
	writePart("xl/_rels/workbook.xml.rels", `<Relationships><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet1.xml"/></Relationships>`)
	writePart("xl/sharedStrings.xml", `<sst xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><si><t>SSTKey</t></si><si><t>中文AbC</t></si></sst>`)
	writePart("xl/styles.xml", conditionalStylesFixture)

	var sh strings.Builder
	sh.WriteString(`<worksheet><sheetData>`)
	for i := 0; i < n; i++ {
		row := i + 2
		// Leave a physical row gap at i == 100
		if i == 100 {
			continue
		}
		switch i {
		case 10:
			// XML entity + rich text fallback inside parallel fast scanner
			fmt.Fprintf(&sh, `<row r="%d"><c r="A%d" t="inlineStr"><is><r><t>Rich</t></r><r><t>&amp;Key</t></r></is></c><c r="B%d"><v>1</v></c><c r="C%d"><v>3.5</v></c></row>`, row, row, row, row)
		case 11:
			// SST key + negative zero
			fmt.Fprintf(&sh, `<row r="%d"><c r="A%d" t="s"><v>0</v></c><c r="B%d"><v>-0</v></c><c r="C%d"><v>4.25</v></c></row>`, row, row, row, row)
		case 12:
			// Non-ASCII SST key
			fmt.Fprintf(&sh, `<row r="%d"><c r="A%d" t="s"><v>1</v></c><c r="B%d"><v>1</v></c><c r="C%d"><v>5.5</v></c></row>`, row, row, row, row)
		case 13:
			// Sum column #DIV/0! error (COUNTIF must remain clean; SUMIF reports #DIV/0!)
			fmt.Fprintf(&sh, `<row r="%d"><c r="A%d" t="inlineStr"><is><t>ErrDiv</t></is></c><c r="B%d"><v>1</v></c><c r="C%d" t="e"><v>#DIV/0!</v></c></row>`, row, row, row, row)
		case 14:
			// Sum column CacheMissing formula (COUNTIF clean; SUMIF Unknown)
			fmt.Fprintf(&sh, `<row r="%d"><c r="A%d" t="inlineStr"><is><t>ErrMiss</t></is></c><c r="B%d"><v>1</v></c><c r="C%d"><f>A1</f></c></row>`, row, row, row, row)
		case 15:
			// Numeric text key matching numeric cell
			fmt.Fprintf(&sh, `<row r="%d"><c r="A%d" t="inlineStr"><is><t> 777 </t></is></c><c r="B%d"><v>1</v></c><c r="C%d"><v>2</v></c></row>`, row, row, row, row)
		case 16:
			fmt.Fprintf(&sh, `<row r="%d"><c r="A%d"><v>777</v></c><c r="B%d"><v>1</v></c><c r="C%d"><v>8</v></c></row>`, row, row, row, row)
		default:
			fmt.Fprintf(&sh, `<row r="%d"><c r="A%d" t="inlineStr"><is><t>K%d</t></is></c><c r="B%d"><v>%d</v></c><c r="C%d"><v>%.2f</v></c></row>`, row, row, i%100, row, i%2, row, 1.25+float64(i%5)*0.1)
		}
	}
	sh.WriteString(`</sheetData>`)
	formulas := []string{
		`COUNTIF($A:$A,$A2)>1`,
		`SUMIF($A:$A,$A2,$C:$C)>5`,
		`COUNTIFS($A:$A,$A2,$B:$B,$B2)>1`,
		`SUMIFS($C:$C,$A:$A,$A2,$B:$B,$B2)>5`,
		`MATCH($A2,$A:$A,0)=ROW()`,
		`SUMIF($B:$B,">0",$C:$C)>10`,
	}
	for i, formula := range formulas {
		col := string(rune('F' + i))
		fmt.Fprintf(&sh, `<conditionalFormatting sqref="%s2:%s%d"><cfRule type="expression" priority="%d" dxfId="0"><formula>%s</formula></cfRule></conditionalFormatting>`, col, col, n+1, i+1, formula)
	}
	sh.WriteString(`</worksheet>`)
	writePart("xl/worksheets/sheet1.xml", sh.String())
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	w, err := OpenWorkbook(source)
	if err != nil {
		t.Fatal(err)
	}
	idx, err := w.BuildIndex(w.Sheets[0], nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(idx.ReleaseMapping)

	// 1. Differential parity: serial vs parallel pre-encoded stats produce identical viewport presentations!
	probeRows := []int{2, 12, 13, 14, 15, 16, 17, 18, 4100, 8200}
	opts := RowReadOptions{ConditionalFormats: true, ConditionalStatsReadOnly: true}

	_ = ClearWorkbookConditionalStats(w.Fingerprint)
	statParallelMinRows = 1 << 30
	if err := w.PrepareConditionalStatistics(context.Background(), w.Sheets[0], idx, nil); err != nil {
		t.Fatalf("serial PrepareConditionalStatistics err=%v", err)
	}
	serialRows, err := w.ReadRowsByNumbersWithOptionsContext(context.Background(), idx, probeRows, 6, 11, opts)
	if err != nil {
		t.Fatalf("serial viewport err=%v", err)
	}

	_ = ClearWorkbookConditionalStats(w.Fingerprint)
	statParallelMinRows = 64
	if err := w.PrepareConditionalStatistics(context.Background(), w.Sheets[0], idx, nil); err != nil {
		t.Fatalf("parallel PrepareConditionalStatistics err=%v", err)
	}
	parallelRows, err := w.ReadRowsByNumbersWithOptionsContext(context.Background(), idx, probeRows, 6, 11, opts)
	if err != nil {
		t.Fatalf("parallel viewport err=%v", err)
	}
	if !reflect.DeepEqual(parallelRows, serialRows) {
		t.Fatalf("parallel vs serial conditional viewport mismatch:\nparallel=%+v\nserial=%+v", parallelRows, serialRows)
	}

	// 2. [HIGH-4]: ErrDiskLimit / ErrBudgetExceeded must NEVER be masked by context.Canceled
	// when consumer cancels workers mid-build!
	_ = ClearWorkbookConditionalStats(w.Fingerprint)
	statParallelMinRows = 64
	err = w.PrepareConditionalStatisticsWithPolicy(context.Background(), w.Sheets[0], idx, 4096, nil, nil)
	if !errors.Is(err, conditional.ErrBudgetExceeded) && !errors.Is(err, conditional.ErrDiskLimit) {
		t.Fatalf("expected ErrBudgetExceeded/ErrDiskLimit (not masked by context.Canceled), got: %v", err)
	}
}

func TestAuditR2SearchAnchorScoringAndExternalDenseBlockWalk(t *testing.T) {
	// Anchor scoring demotes common tabular delimiters ('-', '_', '/', ':', '.', ',').
	q1 := newSearchTextQuery("audit-tail-end-marker")
	if q1.anchorLower == '-' {
		t.Fatalf("expected rare letter anchor instead of '-', got %q", q1.anchorLower)
	}
	q2 := newSearchTextQuery("audit-tail-end")
	if q2.anchorLower != 'u' {
		t.Fatalf("expected anchor 'u' for audit-tail-end, got %q", q2.anchorLower)
	}
	// Verify O(N) uppercase-only haystack correctness for containsASCIIBytes / containsASCIIStr.
	bigUpper := bytes.Repeat([]byte("UUUUUUUUUU"), 1000)
	if q2.containsBytes(bigUpper) || q2.contains(string(bigUpper)) {
		t.Fatal("unexpected match in repeated U buffer")
	}
	bigHit := append(append([]byte(nil), bigUpper...), []byte("AUDIT-TAIL-END")...)
	if !q2.containsBytes(bigHit) || !q2.contains(string(bigHit)) {
		t.Fatal("missed match at tail of repeated U buffer")
	}

	// Verify search_external dense block walk still rejects malformed framing in a no-match block.
	dir := t.TempDir()
	rowsPath := filepath.Join(dir, "bad_dense_search.rows")
	f, err := os.Create(rowsPath)
	if err != nil {
		t.Fatal(err)
	}
	ew, err := newExternalRowWriter(f)
	if err != nil {
		t.Fatal(err)
	}
	defer ew.offsets.Close()
	for i := 1; i <= 50; i++ {
		if err := ew.row([]string{"ok", fmt.Sprintf("r%d", i)}); err != nil {
			t.Fatal(err)
		}
	}
	// Inject a row with 1 extra trailing byte inside the same 1 MiB no-match block.
	badStart := ew.count
	trailing := append(binary.AppendUvarint(nil, denseTextRowFlag|1), 1, 'a', 0)
	if err := ew.writeDirect(trailing); err != nil {
		t.Fatal(err)
	}
	ew.rows++
	if err := ew.complete(badStart); err != nil {
		t.Fatal(err)
	}
	if err := ew.finish(); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	idxPath := filepath.Join(dir, "bad_dense_search.idx")
	rawIdx := &SheetIndex{XMLPath: rowsPath, IndexPath: idxPath, Dimension: ew.dimension(), MaxRow: ew.rows, MaxCol: ew.cols, XMLSize: ew.count, RowIndex: NewRowIndex(ew.offsets.Rows()), HyperlinkStart: -1}
	if err := writeIndex(rawIdx, ew.offsets.Count(), ew.offsets.SpillFile()); err != nil {
		t.Fatal(err)
	}
	rawIdx.ReleaseMapping()
	loaded, err := loadIndex(idxPath, rowsPath, "CSV")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(loaded.ReleaseMapping)
	wb := &Workbook{CacheDir: t.TempDir(), Sheets: []SheetMeta{{Name: "CSV"}}}

	if _, _, err := wb.SearchSheet(loaded, "CSV", "absent-needle-xyz", "value", 10, nil, nil); err == nil {
		t.Fatal("expected framing error for trailing byte inside no-match dense block")
	}
}

func TestAuditR2HasSSTIndexBytesSWARAndBoundaries(t *testing.T) {
	digitsList := [][]byte{
		[]byte("0"),
		[]byte("7"),
		[]byte("41"),
		[]byte("123"),
		[]byte("123456"),
	}
	for _, digits := range digitsList {
		exact := ">" + string(digits) + "<"
		leadZero := ">000" + string(digits) + "<"
		// Test every starting alignment 0..42 (spans 32-byte SWAR + scalar tail) and tail length 0..42.
		for padLeft := 0; padLeft <= 42; padLeft++ {
			for padRight := 0; padRight <= 42; padRight++ {
				left := strings.Repeat("x", padLeft)
				right := strings.Repeat("y", padRight)
				if !hasSSTIndexBytes([]byte(left+exact+right), digits) {
					t.Fatalf("digits=%q exact missed at padLeft=%d padRight=%d", digits, padLeft, padRight)
				}
				if !hasSSTIndexBytes([]byte(left+leadZero+right), digits) {
					t.Fatalf("digits=%q leadZero missed at padLeft=%d padRight=%d", digits, padLeft, padRight)
				}
			}
		}
	}

	// False-positive traps including Mycroft borrow neighbor bytes:
	// '4'^'4' == 0 followed by '5'^'4' == 1 -> must NOT false-match ">451<" for digits "41".
	negatives := []struct {
		hay    string
		digits string
	}{
		{`<row r="410001"><c r="A410001"><v>4451</v></c><c r="B410001"><v>451</v></c><c r="C410001"><v>141</v></c><c r="D410001"><v>123.41</v></c></row>`, "41"},
		{strings.Repeat(`<c r="A1"><v>451</v></c>`, 10), "41"},
		{strings.Repeat(`<c r="A1"><v>87</v></c>`, 10), "7"},
		{strings.Repeat(`<c r="A1"><v>10</v></c>`, 10), "0"},
		{`<v>9123</v><v>0124</v><v>1230</v>`, "123"},
		{`41<`, "41"},
		{`>41`, "41"},
		{`0<`, "0"},
		{`>0`, "0"},
	}
	for _, tc := range negatives {
		if hasSSTIndexBytes([]byte(tc.hay), []byte(tc.digits)) {
			t.Fatalf("unexpected positive for digits=%q in %q", tc.digits, tc.hay)
		}
	}
}

func TestAuditR2FastXLSXTagAttrsAndRowDigitsMismatch(t *testing.T) {
	// Exercise fused <c r="..."> attribute combinations (s="", s="2", s="2" t="s",
	// s="2" t="inlineStr", mismatched cell row digits inside <row r="2">).
	sheet := `<row r="1"><c r="A1" t="s"><v>0</v></c><c r="B1" t="s"><v>1</v></c><c r="C1" t="s"><v>2</v></c></row>` +
		`<row r="2" s="2"><c r="A2" s="" t="inlineStr"><is><t>Keep</t></is></c><c r="B9" s="2" t="s"><v>3</v></c><c r="C2" s="2"><v>12</v></c></row>` +
		`<row r="3"><c r="A3" s="2" t="inlineStr"><is><t>Keep</t></is></c><c r="B3" s="2" t="s"><v>4</v></c><c r="C3" s=""><v>12</v></c></row>`
	w, idx := buildAuditXLSX(t, []string{"K", "S", "V", "Alpha", "Beta"}, "", sheet)

	// Filter col 1 == "Keep" AND col 3 == "USD12.00" (row 2 C2 has s="2" -> USD12.00; row 3 C3 has s="" -> "12").
	rules := []FilterRule{
		{Column: 1, Operator: "equals", Value: "keep"},
		{Column: 3, Operator: "equals", Value: "USD12.00"},
	}
	got, err := w.FilterSheetWithOptions(idx, rules, FilterOptions{HeaderRow: 1}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []int{0, 1}) {
		t.Fatalf("fused tag attr filter got %v, want [0 1]", got)
	}
	// Filter col 2 == "Alpha" (cell B9 inside <row r="2"> has different row digits from row header r="2").
	got2, err := w.FilterSheetWithOptions(idx, []FilterRule{{Column: 2, Operator: "equals", Value: "alpha"}}, FilterOptions{HeaderRow: 1}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got2, []int{0, 1}) {
		t.Fatalf("mismatched rowDigits filter got %v, want [0 1]", got2)
	}
}
