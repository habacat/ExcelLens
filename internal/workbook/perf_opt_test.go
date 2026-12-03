package workbook

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/csv"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"excellens/internal/fileidentity"
)

func TestSearchMixedCJKASCIIAndUnicodeFold(t *testing.T) {
	queries := []string{
		"北京abc",
		"订单a001",
		"i北京",
		"北京i",
		"ii北京",
		"k北京",
		"北京k",
		"a北京kkk",
		"北京a上海",
		"café",
	}
	haystacks := []string{
		"",
		"北京",
		"北京ABC",
		"prefix-北京aBc-suffix",
		"订单A001",
		"订单a001",
		"订单B001",
		"\u0130北京", // İ北京
		"北京\u0130", // 北京İ
		"\u0130i北京",
		"i\u0130北京",
		"\u212a北京", // K北京
		"北京\u212a", // 北京K
		"a北京\u212a\u212a\u212a",
		"A北京\u212akK",
		"北京A上海",
		"北京b上海",
		"CAFÉ",
		"café",
	}

	for _, rawQ := range queries {
		q := newSearchTextQuery(rawQ)
		if rawQ == "café" {
			if q.mixedASCII || q.asciiNeedle || q.literal {
				t.Fatalf("query %q unexpectedly enabled fast flags: %+v", rawQ, q)
			}
		} else if !q.mixedASCII || q.litAnchor == "" {
			t.Fatalf("query %q expected mixedASCII with litAnchor, got %+v", rawQ, q)
		}
		for _, h := range haystacks {
			want := strings.Contains(strings.ToLower(h), rawQ)
			if got := q.contains(h); got != want {
				t.Errorf("contains(%q, %q) = %v, want %v", rawQ, h, got, want)
			}
			if got := q.containsBytes([]byte(h)); got != want {
				t.Errorf("containsBytes(%q, %q) = %v, want %v", rawQ, h, got, want)
			}
		}
	}

	// End-to-end CSV + XLSX mixed CJK+ASCII search (including custom number format guard).
	isolateTestStorage(t)
	dir := t.TempDir()

	csvPath := filepath.Join(dir, "mixed.csv")
	var csvBuf strings.Builder
	csvBuf.WriteString("ID,Title,Note\n")
	for i := 1; i <= 2500; i++ {
		switch i {
		case 2400:
			csvBuf.WriteString("2400,订单A001,普通\n")
		case 2450:
			csvBuf.WriteString("2450,普通,北京\u0130测试\n")
		default:
			fmt.Fprintf(&csvBuf, "%d,常规条目,说明%d\n", i, i)
		}
	}
	if err := os.WriteFile(csvPath, []byte(csvBuf.String()), 0600); err != nil {
		t.Fatal(err)
	}
	wbCSV, err := OpenWorkbook(csvPath)
	if err != nil {
		t.Fatal(err)
	}
	idxCSV, err := wbCSV.BuildIndex(wbCSV.Sheets[0], nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		query   string
		wantRow int
	}{
		{"订单a001", 2401},
		{"北京i", 2451},
	} {
		matcher, err := newSearchMatcher(wbCSV.Sheets[0].Name, tc.query, "value")
		if err != nil {
			t.Fatal(err)
		}
		plan := newExternalSearchPlan(wbCSV, wbCSV.Sheets[0].Name, "value", matcher)
		if !plan.canRowReject {
			t.Fatalf("CSV plan.canRowReject = false for %q, want true", tc.query)
		}
		hits, _, err := wbCSV.SearchSheet(idxCSV, wbCSV.Sheets[0].Name, tc.query, "value", 10, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(hits) != 1 || hits[0].Row != tc.wantRow {
			t.Fatalf("CSV search(%q) = %+v, want row %d", tc.query, hits, tc.wantRow)
		}
	}

	// XLSX: standard styles allow canFastRejectRow for mixedASCII, while a custom
	// numeric format containing the ASCII letters disables fast reject so formatted
	// numbers are still found.
	xlsxPath := filepath.Join(dir, "mixed_fmt.xlsx")
	buildXLSX := func(path string) {
		f, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		z := zip.NewWriter(f)
		writePart := func(name, body string) {
			w, err := z.Create(name)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := io.WriteString(w, body); err != nil {
				t.Fatal(err)
			}
		}
		writePart("[Content_Types].xml", `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="xml" ContentType="application/xml"/><Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/></Types>`)
		writePart("xl/workbook.xml", `<workbook xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><sheets><sheet name="S1" sheetId="1" r:id="rId1"/></sheets></workbook>`)
		writePart("xl/_rels/workbook.xml.rels", `<Relationships xmlns="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet1.xml"/></Relationships>`)
		writePart("xl/styles.xml", `<styleSheet><numFmts count="1"><numFmt numFmtId="164" formatCode="&quot;订单&quot;0&quot;A&quot;"/></numFmts><cellXfs count="2"><xf numFmtId="0"/><xf numFmtId="164"/></cellXfs></styleSheet>`)
		writePart("xl/worksheets/sheet1.xml", `<worksheet><sheetData>`+
			`<row r="1"><c r="A1" t="inlineStr"><is><t>北京XYZ</t></is></c></row>`+
			`<row r="2"><c r="A2" s="1"><v>7</v></c></row>`+
			`</sheetData></worksheet>`)
		if err := z.Close(); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
	buildXLSX(xlsxPath)
	wbX, err := OpenWorkbook(xlsxPath)
	if err != nil {
		t.Fatal(err)
	}
	idxX, err := wbX.BuildIndex(wbX.Sheets[0], nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	mFast, err := newSearchMatcher("S1", "北京xyz", "value")
	if err != nil {
		t.Fatal(err)
	}
	pFast := newXLSXSearchPlan(wbX, idxX, "S1", "value", mFast, idxX.RowCount())
	if !pFast.canFastRejectRow {
		t.Fatalf("expected canFastRejectRow=true for mixedASCII query without matching style letters")
	}
	hits, _, err := wbX.SearchSheet(idxX, "S1", "北京xyz", "value", 10, nil, nil)
	if err != nil || len(hits) != 1 || hits[0].Row != 1 {
		t.Fatalf("XLSX mixedASCII search = %+v, err=%v", hits, err)
	}
	mFmt, err := newSearchMatcher("S1", "订单7a", "value")
	if err != nil {
		t.Fatal(err)
	}
	pFmt := newXLSXSearchPlan(wbX, idxX, "S1", "value", mFmt, idxX.RowCount())
	if pFmt.canFastRejectRow {
		t.Fatalf("expected canFastRejectRow=false when custom numFmt can emit letter 'a'")
	}
	hits, _, err = wbX.SearchSheet(idxX, "S1", "订单7a", "value", 10, nil, nil)
	if err != nil || len(hits) != 1 || hits[0].Row != 2 {
		t.Fatalf("XLSX formatted mixedASCII search = %+v, err=%v", hits, err)
	}
}

func TestHasSplitInlineTextAndBlockMayMatch(t *testing.T) {
	// Pure SST row without <is> short-circuits immediately.
	pureSST := []byte(`<row r="1"><c r="A1" t="s"><v>12</v></c><c r="B1"><v>99.5</v></c></row>`)
	if hasSplitInlineText(pureSST, true) {
		t.Fatal("pure SST row must not trigger hasSplitInlineText")
	}

	// Single <is><t>...</t></is> at every byte alignment 0..64 exercises all SWAR lanes + tail.
	for pad := 0; pad <= 64; pad++ {
		row := []byte(strings.Repeat(" ", pad) + `<row r="1"><c r="A1" t="inlineStr"><is><t>hello</t></is></c></row>`)
		if hasSplitInlineText(row, true) {
			t.Fatalf("pad=%d: simple inlineStr falsely flagged as split", pad)
		}
		split := []byte(strings.Repeat(" ", pad) + `<row r="1"><c r="A1" t="inlineStr"><is><r><t>he</t></r><r><t>llo</t></r></is></c></row>`)
		if !hasSplitInlineText(split, true) {
			t.Fatalf("pad=%d: split rich-text inlineStr was missed", pad)
		}
		spacedClose := []byte(strings.Repeat(" ", pad) + `<row r="1"><c r="A1" t="inlineStr"><is><t>hello</t ></is></c></row>`)
		if !hasSplitInlineText(spacedClose, true) {
			t.Fatalf("pad=%d: </t > close tag was missed", pad)
		}
	}

	// Cross-tile <is><r><t>...72KB...</t></r></is>: Tile 0 has <is>, Tile 1 has </t></r> without <is>.
	q := newSearchTextQuery("needle-xyz")
	plan := xlsxSearchPlan{
		matcher:          searchMatcher{query: q},
		matchedSSTCount:  1,
		singleMatchedSST: 42,
		singleSSTDigits:  []byte("42"),
		canFastRejectRow: true,
	}
	crossTile := []byte(`<row r="1"><c r="A1" t="inlineStr"><is><r><t>` + strings.Repeat("a", 70<<10) + `</t></r><r><t>needle-xyz</t></r></is></c></row>`)
	if !plan.blockMayMatch(crossTile) {
		t.Fatal("blockMayMatch missed cross-tile split inlineStr")
	}
	// Numeric-only span containing <v>42</v> but no t="s" or t='s' skips SST match.
	noSSTAttr := []byte(`<row r="1"><c r="A1"><v>42</v></c></row>`)
	if plan.blockMayMatch(noSSTAttr) {
		t.Fatal("blockMayMatch falsely matched numeric <v>42</v> without t=\"s\" attribute")
	}
	withSSTAttr := []byte(`<row r="1"><c r="A1" t="s"><v>42</v></c></row>`)
	if !plan.blockMayMatch(withSSTAttr) {
		t.Fatal("blockMayMatch missed SST cell with t=\"s\" and <v>42</v>")
	}
}

func TestStreamInternStateBypassAndRecovery(t *testing.T) {
	st := streamInternState{m: make(map[string]string, 128)}
	for i := 0; i < maxStreamInternSoftCap; i++ {
		key := fmt.Sprintf("K%04d", i)
		if got := st.intern([]byte(key)); got != key {
			t.Fatalf("intern(%q) = %q", key, got)
		}
	}
	if len(st.m) != maxStreamInternSoftCap {
		t.Fatalf("len(st.m) = %d, want %d", len(st.m), maxStreamInternSoftCap)
	}
	// Trigger streamInternMissLimit consecutive decimal misses -> enters bypass.
	for i := 0; i < streamInternMissLimit; i++ {
		val := fmt.Sprintf("100.%04d", i)
		if got := st.intern([]byte(val)); got != val {
			t.Fatalf("intern(%q) = %q", val, got)
		}
	}
	if st.skipLeft != streamInternBypassCount {
		t.Fatalf("skipLeft = %d, want %d", st.skipLeft, streamInternBypassCount)
	}
	// While bypassing, map does not grow even for non-decimal keys, and exact values return.
	sizeBefore := len(st.m)
	for i := 0; i < streamInternBypassCount; i++ {
		val := fmt.Sprintf("BYPASS%d", i)
		if got := st.intern([]byte(val)); got != val {
			t.Fatalf("bypass intern(%q) = %q", val, got)
		}
	}
	if len(st.m) != sizeBefore {
		t.Fatalf("map grew during bypass: %d -> %d", sizeBefore, len(st.m))
	}
	if st.skipLeft != 0 {
		t.Fatalf("skipLeft = %d, want 0 after bypass drain", st.skipLeft)
	}
	// A subsequent hit resets missStreak to 0.
	if got := st.intern([]byte("K0001")); got != "K0001" {
		t.Fatalf("intern hit = %q, want K0001", got)
	}
	if st.missStreak != 0 {
		t.Fatalf("missStreak = %d after hit, want 0", st.missStreak)
	}
}

func TestXLSBSSTSingleEntryCacheAndAppendNumberParity(t *testing.T) {
	// 1. Build a tiny valid ELNSST01 file with plain + rich entries and verify
	//    repeated and alternating lookups through the in-memory 1-entry cache.
	dir := t.TempDir()
	path := filepath.Join(dir, "sst.bin")
	entries := []xlsbString{
		{text: "Alpha"},
		{text: "BetaRich", rich: []byte{1, 0, 2, 0}},
		{text: ""},
	}
	var buf bytes.Buffer
	var hdr [xlsbSSTHeaderBytes]byte
	buf.Write(hdr[:])
	offs := make([]uint64, len(entries))
	for i, e := range entries {
		offs[i] = uint64(buf.Len())
		var rec [8]byte
		binary.LittleEndian.PutUint32(rec[0:4], uint32(len(e.text)))
		binary.LittleEndian.PutUint32(rec[4:8], uint32(len(e.rich)))
		buf.Write(rec[:])
		buf.WriteString(e.text)
		buf.Write(e.rich)
	}
	offPos := uint64(buf.Len())
	for _, o := range offs {
		var u [8]byte
		binary.LittleEndian.PutUint64(u[:], o)
		buf.Write(u[:])
	}
	raw := buf.Bytes()
	copy(raw[:8], xlsbSSTMagic)
	binary.LittleEndian.PutUint64(raw[8:16], uint64(len(entries)))
	binary.LittleEndian.PutUint64(raw[16:24], offPos)
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	sst, err := openXLSBSSTFileWithLimit(path, xlsbSSTInMemoryLimit)
	if err != nil {
		t.Fatal(err)
	}
	defer sst.close()
	for _, id := range []uint32{1, 1, 0, 0, 2, 2, 1} {
		got, err := sst.get(id)
		if err != nil {
			t.Fatalf("get(%d) error: %v", id, err)
		}
		want := entries[id]
		if got.text != want.text || !bytes.Equal(got.rich, want.rich) {
			t.Fatalf("get(%d) = %+v, want %+v", id, got, want)
		}
		if !sst.lastValid || sst.lastID != id {
			t.Fatalf("single-entry cache mismatch after get(%d): valid=%v lastID=%d", id, sst.lastValid, sst.lastID)
		}
	}
	if _, err := sst.get(uint32(len(entries))); err == nil {
		t.Fatal("expected error for out-of-range SST id")
	}

	// 2. Verify appendXLSBNumber matches xlsbNumber byte-for-byte on edge floats.
	negZero := math.Copysign(0, -1)
	nums := []float64{
		0, negZero, 1, -1, 42, -999999,
		1e15, -1e15,
		9007199254740992, -9007199254740992,
		9007199254740994, -9007199254740994,
		12345.6789, -0.000125, 1e-10, 1e20,
		math.NaN(), math.Inf(1), math.Inf(-1),
	}
	var dst []byte
	for _, v := range nums {
		want := xlsbNumber(v)
		dst = appendXLSBNumber(dst[:0], v)
		if string(dst) != want {
			t.Errorf("appendXLSBNumber(%v) = %q, want %q", v, string(dst), want)
		}
	}
}

func TestParallelFilterLazyCacheTargetsAndWarmDictionaryBlocks(t *testing.T) {
	isolateTestStorage(t)
	prevMin := lazyCacheTargetMinBytes
	lazyCacheTargetMinBytes = 1024 // trigger lazy cache targets on modest row count
	defer func() { lazyCacheTargetMinBytes = prevMin }()

	// 40,000 rows: col 1 = low-cardinality (4 values), col 2 = high-cardinality
	// (25,000 unique values > chunk abort limit 16,384), col 3 = numeric sort key.
	const dataRows = 40000
	dir := t.TempDir()
	csvPath := filepath.Join(dir, "lazy_dict.csv")
	f, err := os.Create(csvPath)
	if err != nil {
		t.Fatal(err)
	}
	bw := bufio.NewWriterSize(f, 256<<10)
	_, _ = bw.WriteString("Dept,UniqueCode,Score\n")
	depts := [4]string{"North", "South", "East", "West"}
	for i := 0; i < dataRows; i++ {
		fmt.Fprintf(bw, "%s,CODE-%06d,%d\n", depts[i&3], i, (i*17)%1000)
	}
	if err := bw.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	wb, err := OpenWorkbook(csvPath)
	if err != nil {
		t.Fatal(err)
	}
	idx, err := wb.BuildIndex(wb.Sheets[0], nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	// High-cardinality column: lazy target aborts cleanly without publishing a column cache.
	highRules := []FilterRule{{Column: 2, Operator: "equals", Value: "CODE-039999"}}
	highPos, err := wb.FilterSheetWithOptions(idx, highRules, FilterOptions{HeaderRow: 1}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(highPos) != 2 {
		t.Fatalf("high-cardinality filter len = %d, want 2 (header + 1 match)", len(highPos))
	}
	if views, _ := wb.cachedColumns(idx, []int{2}); views[0] != nil {
		t.Fatal("high-cardinality column must not publish cachedColumn")
	}

	// Low-cardinality column: cold parallel scan populates lazy target & publishes cache,
	// then warm dictionary scan (both unsorted >256 hits and sorted) must match exactly.
	lowRules := []FilterRule{{Column: 1, Operator: "equals", Value: "East"}}
	coldPos, err := wb.FilterSheetWithOptions(idx, lowRules, FilterOptions{HeaderRow: 1}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	wantLow := 1 + dataRows/4
	if len(coldPos) != wantLow {
		t.Fatalf("cold low-card len = %d, want %d", len(coldPos), wantLow)
	}
	if views, all := wb.cachedColumns(idx, []int{1}); !all || views[0] == nil {
		t.Fatal("low-cardinality column failed to publish cachedColumn via lazyCacheTargets")
	}
	// Warm unsorted filter (exercises 64-row bitmask + checkHeader short-circuit + 256-batch AddBatchContext).
	warmPos, err := wb.FilterSheetWithOptions(idx, lowRules, FilterOptions{HeaderRow: 1}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(warmPos) != len(coldPos) {
		t.Fatalf("warm unsorted len = %d, want %d", len(warmPos), len(coldPos))
	}
	for i := range coldPos {
		if warmPos[i] != coldPos[i] {
			t.Fatalf("warm unsorted pos[%d] = %d, want %d", i, warmPos[i], coldPos[i])
		}
	}
	// Warm dictionary-filtered + sorted (exercises filterDictSortParallel with pre-sized vals).
	sortRules := []FilterRule{{Column: 1, Operator: "equals", Value: "West"}}
	sortOpts := FilterOptions{
		HeaderRow: 1,
		SortKeys:  []SortKey{{Column: 3, Descending: true, Mode: "number"}},
	}
	warmSorted, err := wb.FilterSheetWithOptions(idx, sortRules, sortOpts, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(warmSorted) != wantLow {
		t.Fatalf("warm sorted len = %d, want %d", len(warmSorted), wantLow)
	}
	if warmSorted[0] != 0 {
		t.Fatalf("warm sorted header pos = %d, want 0", warmSorted[0])
	}
	rows, err := wb.ReadRowsByIndices(idx, warmSorted[1:21], 1, 3)
	if err != nil {
		t.Fatal(err)
	}
	prev := math.Inf(1)
	for _, r := range rows {
		var raw string
		for _, c := range r.Cells {
			if c.Col == 3 {
				raw = c.Raw
				break
			}
		}
		v, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			t.Fatalf("bad numeric sort cell %q: %v", raw, err)
		}
		if v > prev {
			t.Fatalf("sort desc violation: %v > %v", v, prev)
		}
		prev = v
	}
}

func TestSearchUnicodeFoldTileOverlapBoundary(t *testing.T) {
	// 33 Kelvin signs ('K', U+212A) = 99 UTF-8 bytes, whereas the ASCII query
	// is 33 bytes ("kkk..."). Previously overlap=max(64, 33+16)=64 missed matches
	// straddling the 64 KiB tile boundary (e.g. starting at 65536-75, ending at
	// 65536+24). Verify both pure-ASCII and mixedASCII queries, plus U+0130 ('İ').
	const tileBoundary = 64 << 10
	cases := []struct {
		name  string
		query string
		match string
	}{
		{
			name:  "ascii-33-kelvin",
			query: strings.Repeat("k", 33),
			match: strings.Repeat("\u212a", 33),
		},
		{
			name:  "mixed-cjk-33-kelvin",
			query: "审计" + strings.Repeat("k", 33),
			match: "审计" + strings.Repeat("\u212a", 33),
		},
		{
			name:  "ascii-40-dot-i",
			query: strings.Repeat("i", 40),
			match: strings.Repeat("\u0130", 40),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q := newSearchTextQuery(tc.query)
			plan := xlsxSearchPlan{
				matcher:           searchMatcher{query: q},
				sharedPrecomputed: true,
				canFastRejectRow:  true,
			}
			// Position the match so its start is before tileBoundary-64 (old overlap)
			// and its end is past tileBoundary, guaranteeing neither [0, 64KiB) nor
			// [64KiB-64, ...) would contain the entire match.
			prefixLen := tileBoundary - len(tc.match) + 20
			span := []byte(`<row r="1"><c r="A1" t="inlineStr"><is><t>` +
				strings.Repeat("x", prefixLen-42) +
				tc.match +
				strings.Repeat("y", 2048) +
				`</t></is></c></row>`)
			if !plan.blockMayMatch(span) {
				t.Fatalf("blockMayMatch missed %s straddling 64 KiB tile boundary", tc.name)
			}
		})
	}

	// End-to-end XLSX SearchSheet over >= 16 rows so blockMayMatch engages.
	isolateTestStorage(t)
	xlsxPath := filepath.Join(t.TempDir(), "kelvin_tile.xlsx")
	kelvin33 := strings.Repeat("\u212a", 33)
	mixed33 := "审计" + kelvin33
	var sheet strings.Builder
	sheet.WriteString(`<worksheet><sheetData>`)
	rowNum := 1
	for sheet.Len() < tileBoundary-120 {
		fmt.Fprintf(&sheet, `<row r="%d"><c r="A%d" t="inlineStr"><is><t>%s</t></is></c></row>`,
			rowNum, rowNum, strings.Repeat("p", 3800))
		rowNum++
	}
	// Straddle the 64 KiB boundary with the Kelvin cell.
	pad := max(0, (tileBoundary-len(mixed33)+20)-(sheet.Len()+44))
	kelvinRow := rowNum
	fmt.Fprintf(&sheet, `<row r="%d"><c r="A%d" t="inlineStr"><is><t>%s%s</t></is></c></row>`,
		rowNum, rowNum, strings.Repeat("z", pad), mixed33)
	rowNum++
	for i := 0; i < 16; i++ {
		fmt.Fprintf(&sheet, `<row r="%d"><c r="A%d" t="inlineStr"><is><t>tail-%d</t></is></c></row>`, rowNum, rowNum, i)
		rowNum++
	}
	sheet.WriteString(`</sheetData></worksheet>`)
	writeMinimalXLSX(t, xlsxPath, "", sheet.String())

	wb, err := OpenWorkbook(xlsxPath)
	if err != nil {
		t.Fatal(err)
	}
	idx, err := wb.BuildIndex(wb.Sheets[0], nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.ReleaseMapping()

	for _, q := range []string{strings.Repeat("k", 33), "审计" + strings.Repeat("k", 33)} {
		hits, _, err := wb.SearchSheet(idx, wb.Sheets[0].Name, q, "value", 10, nil, nil)
		if err != nil {
			t.Fatalf("SearchSheet(%q) err: %v", q, err)
		}
		if len(hits) != 1 || hits[0].Row != kelvinRow {
			t.Fatalf("SearchSheet(%q) = %+v, want single hit on row %d", q, hits, kelvinRow)
		}
	}
}

func TestInlineStrWithVTagNeverReadsV(t *testing.T) {
	isolateTestStorage(t)
	xlsxPath := filepath.Join(t.TempDir(), "inlinestr_v_guard.xlsx")
	sheet := `<worksheet><sheetData>` +
		`<row r="1"><c r="A1" t="inlineStr"><v>123</v></c></row>` +
		`<row r="2"><c r="A2" t="inlineStr"><is><t>123</t></is></c></row>` +
		`<row r="3"><c r="A3"><v>123</v></c></row>` +
		`<row r="4"><c r="A4" t="inlineStr"><f>1+2</f><v>123</v></c></row>` +
		`</sheetData></worksheet>`
	writeMinimalXLSX(t, xlsxPath, "", sheet)

	wb, err := OpenWorkbook(xlsxPath)
	if err != nil {
		t.Fatal(err)
	}
	idx, err := wb.BuildIndex(wb.Sheets[0], nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.ReleaseMapping()

	// Verify strict XML / ReadRows baseline: A1 and A4 have empty Raw/Display.
	rows, err := wb.ReadRowsContext(context.Background(), idx, 0, 4, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 4 {
		t.Fatalf("ReadRows len = %d, want 4", len(rows))
	}
	if len(rows[0].Cells) != 1 || rows[0].Cells[0].Raw != "" || rows[0].Cells[0].Display != "" {
		t.Fatalf("row 1 cell = %+v, want blank inlineStr", rows[0].Cells)
	}
	if len(rows[3].Cells) != 1 || rows[3].Cells[0].Raw != "" || rows[3].Cells[0].Display != "" {
		t.Fatalf("row 4 cell = %+v, want blank inlineStr", rows[3].Cells)
	}

	// FilterSheet: equals "123" and contains "123" must match ONLY rows 2 and 3 (positions 1, 2).
	for _, op := range []string{"equals", "contains"} {
		pos, err := wb.FilterSheetWithOptions(idx, []FilterRule{{Column: 1, Operator: op, Value: "123"}}, FilterOptions{}, nil, nil)
		if err != nil {
			t.Fatalf("FilterSheet(%s) err: %v", op, err)
		}
		if len(pos) != 2 || pos[0] != 1 || pos[1] != 2 {
			t.Fatalf("FilterSheet(%s, 123) = %v, want [1 2]", op, pos)
		}
	}
	// FilterSheet: blank must match rows 1 and 4 (positions 0, 3).
	emptyPos, err := wb.FilterSheetWithOptions(idx, []FilterRule{{Column: 1, Operator: "blank"}}, FilterOptions{}, nil, nil)
	if err != nil {
		t.Fatalf("FilterSheet(blank) err: %v", err)
	}
	if len(emptyPos) != 2 || emptyPos[0] != 0 || emptyPos[1] != 3 {
		t.Fatalf("FilterSheet(blank) = %v, want [0 3]", emptyPos)
	}

	// SearchSheet: "123" must find ONLY A2 and A3, NEVER A1 or A4.
	hits, _, err := wb.SearchSheet(idx, wb.Sheets[0].Name, "123", "value", 10, nil, nil)
	if err != nil {
		t.Fatalf("SearchSheet(123) err: %v", err)
	}
	if len(hits) != 2 || hits[0].Ref != "A2" || hits[1].Ref != "A3" {
		t.Fatalf("SearchSheet(123) = %+v, want [A2, A3]", hits)
	}
}

func TestSearchXLSXPureCJKFastRejectAndCustomNumFmtGuard(t *testing.T) {
	isolateTestStorage(t)
	dir := t.TempDir()

	// (a) Plain XLSX (standard ASCII styles) with Chinese "审计": must enable canFastRejectRow.
	plainPath := filepath.Join(dir, "plain_cjk.xlsx")
	var plainSheet strings.Builder
	plainSheet.WriteString(`<worksheet><sheetData>`)
	for r := 1; r <= 200; r++ {
		if r == 199 {
			fmt.Fprintf(&plainSheet, `<row r="%d"><c r="A%d" t="inlineStr"><is><t>季度审计复核</t></is></c><c r="B%d"><v>1234.56</v></c></row>`, r, r, r)
		} else {
			fmt.Fprintf(&plainSheet, `<row r="%d"><c r="A%d" t="inlineStr"><is><t>普通业务记录%d</t></is></c><c r="B%d"><v>%d</v></c></row>`, r, r, r, r, r)
		}
	}
	plainSheet.WriteString(`</sheetData></worksheet>`)
	writeMinimalXLSX(t, plainPath, `<styleSheet><cellXfs count="2"><xf numFmtId="0"/><xf numFmtId="4"/></cellXfs></styleSheet>`, plainSheet.String())

	wbPlain, err := OpenWorkbook(plainPath)
	if err != nil {
		t.Fatal(err)
	}
	idxPlain, err := wbPlain.BuildIndex(wbPlain.Sheets[0], nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer idxPlain.ReleaseMapping()

	mPlain, err := newSearchMatcher(wbPlain.Sheets[0].Name, "审计", "value")
	if err != nil {
		t.Fatal(err)
	}
	planPlain := newXLSXSearchPlan(wbPlain, idxPlain, wbPlain.Sheets[0].Name, "value", mPlain, idxPlain.RowCount())
	if planPlain.styleTable.NumericFormatCanMatchNonASCII() {
		t.Fatal("plain ASCII-style XLSX reported NumericFormatCanMatchNonASCII=true")
	}
	if !planPlain.canFastRejectRow {
		t.Fatal("plain XLSX with Chinese literal query must enable canFastRejectRow")
	}
	hits, _, err := wbPlain.SearchSheet(idxPlain, wbPlain.Sheets[0].Name, "审计", "value", 10, nil, nil)
	if err != nil || len(hits) != 1 || hits[0].Row != 199 {
		t.Fatalf("plain CJK SearchSheet = %+v, err=%v; want single hit row 199", hits, err)
	}

	// (b) XLSX with custom number format 0"审计": must set NumericFormatCanMatchNonASCII=true,
	// disable fast-reject, and STILL find formatted numeric cells!
	fmtPath := filepath.Join(dir, "custom_cjk_numfmt.xlsx")
	fmtStyles := `<styleSheet><numFmts count="1"><numFmt numFmtId="164" formatCode="0&quot;审计&quot;"/></numFmts><cellXfs count="2"><xf numFmtId="0"/><xf numFmtId="164"/></cellXfs></styleSheet>`
	fmtSheet := `<worksheet><sheetData>` +
		`<row r="1"><c r="A1"><v>10</v></c></row>` +
		`<row r="2"><c r="A2" s="1"><v>42</v></c></row>` +
		`</sheetData></worksheet>`
	writeMinimalXLSX(t, fmtPath, fmtStyles, fmtSheet)

	wbFmt, err := OpenWorkbook(fmtPath)
	if err != nil {
		t.Fatal(err)
	}
	idxFmt, err := wbFmt.BuildIndex(wbFmt.Sheets[0], nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer idxFmt.ReleaseMapping()

	mFmt, err := newSearchMatcher(wbFmt.Sheets[0].Name, "审计", "value")
	if err != nil {
		t.Fatal(err)
	}
	planFmt := newXLSXSearchPlan(wbFmt, idxFmt, wbFmt.Sheets[0].Name, "value", mFmt, idxFmt.RowCount())
	if !planFmt.styleTable.NumericFormatCanMatchNonASCII() {
		t.Fatal("custom CJK numFmt XLSX must report NumericFormatCanMatchNonASCII=true")
	}
	if planFmt.canFastRejectRow {
		t.Fatal("custom CJK numFmt XLSX must disable canFastRejectRow")
	}
	hits, _, err = wbFmt.SearchSheet(idxFmt, wbFmt.Sheets[0].Name, "审计", "value", 10, nil, nil)
	if err != nil || len(hits) != 1 || hits[0].Row != 2 || hits[0].Value != "42审计" {
		t.Fatalf("formatted CJK SearchSheet = %+v, err=%v; want row 2 value 42审计", hits, err)
	}
}

func TestHasSSTTypeAttrSWARAlignments(t *testing.T) {
	if hasSSTTypeAttr(nil) || hasSSTTypeAttr([]byte("")) || hasSSTTypeAttr([]byte(`"s`)) {
		t.Fatal("short inputs falsely matched hasSSTTypeAttr")
	}
	for pad := 0; pad <= 64; pad++ {
		prefix := strings.Repeat("x", pad)
		// Positive cases: "s" and 's' at every alignment.
		for _, needle := range []string{`"s"`, `'s'`, `t="s"`, `t='s'`} {
			in := []byte(prefix + needle + " tail")
			if !hasSSTTypeAttr(in) {
				t.Fatalf("pad=%d: missed %q", pad, needle)
			}
			inEnd := []byte(prefix + needle)
			if !hasSSTTypeAttr(inEnd) {
				t.Fatalf("pad=%d: missed trailing %q", pad, needle)
			}
		}
		// Negative cases including SWAR borrow/mask edge cases (`"#s#`, `&s&`, `'#s'`, `"s'`, `'s"`, inlineStr).
		negatives := []string{
			`<c r="A1" t="inlineStr"><is><t>North</t></is></c>`,
			`"#s#"`,
			`&s&`,
			`"s'`,
			`'s"`,
			`it's fine`,
			`"str"`,
			`'str'`,
			`"S"`,
		}
		for _, neg := range negatives {
			in := []byte(prefix + neg + " tail")
			if hasSSTTypeAttr(in) {
				t.Fatalf("pad=%d: falsely matched %q", pad, neg)
			}
		}
	}
}

func TestVisitDenseExternalRowsContextParity(t *testing.T) {
	isolateTestStorage(t)
	dir := t.TempDir()

	// 1. Dense CSV with blanks, UTF-8 Chinese, trailing empties, out-of-order & duplicate columns.
	densePath := filepath.Join(dir, "dense.csv")
	var denseBuf strings.Builder
	denseBuf.WriteString("ID,Dept,Note,Amount,Extra\n")
	for i := 1; i <= 500; i++ {
		switch i % 5 {
		case 0:
			// Sparse / mostly blank row.
			fmt.Fprintf(&denseBuf, ",,,%d.00,\n", i)
		case 1:
			// Completely empty fields row (empty record).
			denseBuf.WriteString(",,,,\n")
		default:
			fmt.Fprintf(&denseBuf, "%05d,部门%d,\"说明,%d\",%d.25,tail-%d\n", i, i%7, i, i*13, i)
		}
	}
	if err := os.WriteFile(densePath, []byte(denseBuf.String()), 0600); err != nil {
		t.Fatal(err)
	}
	wbDense, err := OpenWorkbook(densePath)
	if err != nil {
		t.Fatal(err)
	}
	idxDense, err := wbDense.BuildIndex(wbDense.Sheets[0], nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer idxDense.ReleaseMapping()
	if !wbDense.CanVisitDenseExternalRows(idxDense) {
		t.Fatal("CanVisitDenseExternalRows = false for CSV, want true")
	}

	assertParity := func(t *testing.T, wb *Workbook, idx *SheetIndex, startPos, endPos int, cols []int) {
		t.Helper()
		type rowSnap struct {
			num     int
			vals    []string
			present []bool
		}
		var got []rowSnap
		err := wb.VisitDenseExternalRowsContext(context.Background(), idx, startPos, endPos, cols, func(rowNumber int, raw [][]byte, present []bool) error {
			vals := make([]string, len(raw))
			pres := make([]bool, len(present))
			for i := range raw {
				vals[i] = string(raw[i])
			}
			copy(pres, present)
			got = append(got, rowSnap{num: rowNumber, vals: vals, present: pres})
			return nil
		})
		if err != nil {
			t.Fatalf("VisitDenseExternalRowsContext err: %v", err)
		}

		var want []rowSnap
		err = wb.VisitRowRangeWithOptionsContext(context.Background(), idx, startPos, endPos, RowReadOptions{Columns: cols, OmitRef: true}, func(row RowData) error {
			byCol := make(map[int]string, len(row.Cells))
			for _, c := range row.Cells {
				byCol[c.Col] = c.Raw
			}
			vals := make([]string, len(cols))
			pres := make([]bool, len(cols))
			for i, col := range cols {
				if v, ok := byCol[col]; ok {
					vals[i] = v
					pres[i] = true
				}
			}
			want = append(want, rowSnap{num: row.Number, vals: vals, present: pres})
			return nil
		})
		if err != nil {
			t.Fatalf("VisitRowRangeWithOptionsContext err: %v", err)
		}
		if len(got) != len(want) {
			t.Fatalf("row count mismatch: got=%d want=%d", len(got), len(want))
		}
		for i := range got {
			if got[i].num != want[i].num {
				t.Fatalf("row[%d].num = %d, want %d", i, got[i].num, want[i].num)
			}
			for j := range cols {
				if got[i].present[j] != want[i].present[j] || got[i].vals[j] != want[i].vals[j] {
					t.Fatalf("row %d slot %d (col %d): got=(%q,%v) want=(%q,%v)",
						got[i].num, j, cols[j], got[i].vals[j], got[i].present[j], want[i].vals[j], want[i].present[j])
				}
			}
		}
	}

	assertParity(t, wbDense, idxDense, 0, idxDense.RowCount(), []int{4, 1, 3})
	assertParity(t, wbDense, idxDense, 50, 250, []int{2, 4, 2}) // duplicate columns + subrange

	// 2. Wide >127-column CSV (non-dense ELNROW03 >127 cols + sparse rows).
	widePath := filepath.Join(dir, "wide150.csv")
	var wideBuf strings.Builder
	for r := 1; r <= 40; r++ {
		for c := 1; c <= 150; c++ {
			if c > 1 {
				wideBuf.WriteByte(',')
			}
			if r%4 == 0 && c != 1 && c != 140 {
				continue // sparse row
			}
			fmt.Fprintf(&wideBuf, "R%dC%d", r, c)
		}
		wideBuf.WriteByte('\n')
	}
	if err := os.WriteFile(widePath, []byte(wideBuf.String()), 0600); err != nil {
		t.Fatal(err)
	}
	wbWide, err := OpenWorkbook(widePath)
	if err != nil {
		t.Fatal(err)
	}
	idxWide, err := wbWide.BuildIndex(wbWide.Sheets[0], nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer idxWide.ReleaseMapping()
	assertParity(t, wbWide, idxWide, 0, idxWide.RowCount(), []int{1, 75, 140, 150})

	// 3. Cancellation check.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := wbDense.VisitDenseExternalRowsContext(ctx, idxDense, 0, idxDense.RowCount(), []int{1}, func(int, [][]byte, []bool) error {
		return nil
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled VisitDenseExternalRowsContext err = %v, want context.Canceled", err)
	}

	// 4. Non-text workbook returns CanVisitDenseExternalRows == false.
	xlsxPath := filepath.Join(dir, "not_text.xlsx")
	writeMinimalXLSX(t, xlsxPath, "", `<worksheet><sheetData><row r="1"><c r="A1"><v>1</v></c></row></sheetData></worksheet>`)
	wbX, err := OpenWorkbook(xlsxPath)
	if err != nil {
		t.Fatal(err)
	}
	idxX, err := wbX.BuildIndex(wbX.Sheets[0], nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer idxX.ReleaseMapping()
	if wbX.CanVisitDenseExternalRows(idxX) {
		t.Fatal("CanVisitDenseExternalRows = true for XLSX, want false")
	}
}

func TestNewTextUploadHasherParityAndRecall(t *testing.T) {
	if h, commit := NewTextUploadHasher(".xlsx"); h != nil || commit != nil {
		t.Fatal("expected nil hasher/commit for .xlsx")
	}
	if h, commit := NewTextUploadHasher(".xlsb"); h != nil || commit != nil {
		t.Fatal("expected nil hasher/commit for .xlsb")
	}

	isolateTestStorage(t)
	dir := t.TempDir()
	for _, tc := range []struct {
		ext         string
		filename    string
		cacheFormat string
		content     string
	}{
		{".csv", "upload.csv", "csv:text-layout-v3", "id,dept,amount\n1,审计,100.00\n"},
		{"TSV", "upload.tsv", "tsv:text-layout-v3", "id\tdept\tamount\n1\t审计\t100.00\n"},
		{".TXT", "upload.txt", "txt:text-layout-v3", "id|dept|amount\n1|审计|100.00\n"},
	} {
		h, commit := NewTextUploadHasher(tc.ext)
		if h == nil || commit == nil {
			t.Fatalf("NewTextUploadHasher(%q) returned nil", tc.ext)
		}
		f, err := CreateUploadFile(dir, filepath.Ext(tc.filename))
		if err != nil {
			t.Fatal(err)
		}
		path := f.Name()
		if _, err := io.WriteString(io.MultiWriter(f, h), tc.content); err != nil {
			f.Close()
			t.Fatal(err)
		}
		wantDigest := hex.EncodeToString(h.Sum(nil))
		if err := commit(f, int64(len(tc.content))); err != nil {
			t.Fatal(err)
		}

		fp, _, err := fileidentity.Fingerprint(path, tc.cacheFormat)
		if err != nil {
			t.Fatalf("Fingerprint(%s) err: %v", tc.filename, err)
		}
		if fp != wantDigest {
			t.Fatalf("%s digest = %q, want %q", tc.filename, fp, wantDigest)
		}

		// Verify fileidentity.Recall hit on stable platforms.
		probe, stable, err := fileidentity.Open(path)
		if err == nil {
			info, statErr := probe.Stat()
			if statErr == nil && stable {
				if stamp, ok := fileidentity.Revision(probe, info); ok {
					if recalled, hit := fileidentity.Recall(stamp, tc.cacheFormat); !hit || recalled != wantDigest {
						probe.Close()
						t.Fatalf("%s Recall = (%q, %v), want (%q, true)", tc.filename, recalled, hit, wantDigest)
					}
				}
			}
			probe.Close()
		}

		wb, err := OpenWorkbook(path)
		if err != nil {
			t.Fatalf("OpenWorkbook(%s) err: %v", tc.filename, err)
		}
		if wb.Fingerprint != wantDigest {
			t.Fatalf("%s OpenWorkbook.Fingerprint = %q, want %q", tc.filename, wb.Fingerprint, wantDigest)
		}
	}
}

func TestParallelCSVIndexByteForByteParityAndFallbacks(t *testing.T) {
	if runtime.GOMAXPROCS(0) < 2 {
		prev := runtime.GOMAXPROCS(2)
		defer runtime.GOMAXPROCS(prev)
	}
	isolateTestStorage(t)

	buildBoth := func(t *testing.T, path string) (parRows, parIdx, serRows, serIdx []byte, parCount, serCount int) {
		t.Helper()
		wbPar, err := OpenWorkbook(path)
		if err != nil {
			t.Fatal(err)
		}
		wbPar.CacheDir = t.TempDir()
		disableParallelCSVIndex = false
		idxPar, err := wbPar.BuildIndex(wbPar.Sheets[0], nil, nil)
		if err != nil {
			t.Fatalf("parallel BuildIndex err: %v", err)
		}
		parCount = idxPar.RowCount()
		idxPar.ReleaseMapping()
		parRows, err = os.ReadFile(idxPar.XMLPath)
		if err != nil {
			t.Fatal(err)
		}
		parIdx, err = os.ReadFile(idxPar.IndexPath)
		if err != nil {
			t.Fatal(err)
		}

		wbSer, err := OpenWorkbook(path)
		if err != nil {
			t.Fatal(err)
		}
		wbSer.CacheDir = t.TempDir()
		disableParallelCSVIndex = true
		defer func() { disableParallelCSVIndex = false }()
		idxSer, err := wbSer.BuildIndex(wbSer.Sheets[0], nil, nil)
		if err != nil {
			t.Fatalf("serial BuildIndex err: %v", err)
		}
		serCount = idxSer.RowCount()
		idxSer.ReleaseMapping()
		serRows, err = os.ReadFile(idxSer.XMLPath)
		if err != nil {
			t.Fatal(err)
		}
		serIdx, err = os.ReadFile(idxSer.IndexPath)
		if err != nil {
			t.Fatal(err)
		}
		return parRows, parIdx, serRows, serIdx, parCount, serCount
	}

	// Test 1: 100K-row quoted CSV (>2 MiB) -> byte-for-byte identical .rows and .idx!
	t.Run("100k-quoted-byte-identical", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "quoted100k.csv")
		f, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		bw := bufio.NewWriterSize(f, 256<<10)
		_, _ = bw.WriteString("id,dept,note,amount,tag\n")
		for i := 1; i <= 100000; i++ {
			switch i % 7 {
			case 0:
				fmt.Fprintf(bw, "%08d,\"Dept, %d\",\"He said \"\"ok\"\" #%d\",%d.50,\n", i, i%20, i, i*3)
			case 3:
				// Sparse row mixed with dense rows.
				fmt.Fprintf(bw, ",,,%d.00,\n", i)
			default:
				fmt.Fprintf(bw, "%08d,审计部%d,note-%d,%d.25,OK\n", i, i%10, i, i*7)
			}
		}
		if err := bw.Flush(); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		st, _ := os.Stat(path)
		if st.Size() < 2<<20 {
			t.Fatalf("test file too small (%d bytes < 2 MiB)", st.Size())
		}

		parRows, parIdx, serRows, serIdx, parCount, serCount := buildBoth(t, path)
		if parCount != 100001 || serCount != 100001 {
			t.Fatalf("row count mismatch: par=%d ser=%d want=100001", parCount, serCount)
		}
		if !bytes.Equal(parRows, serRows) {
			t.Fatalf(".rows differs between parallel (%d B) and serial (%d B)", len(parRows), len(serRows))
		}
		if !bytes.Equal(parIdx, serIdx) {
			t.Fatalf(".idx (XLIDX009) differs between parallel (%d B) and serial (%d B)", len(parIdx), len(serIdx))
		}
	})

	// Test 2: Multiline quoted CSV (>3 MiB) straddling chunk boundaries (chunk 0 AND chunk 2!).
	for _, tc := range []struct {
		name      string
		targetOff int
	}{
		{"multiline-chunk0-boundary", (512 << 10) - 20},
		{"multiline-chunk2-1mib-boundary", (1 << 20) - 20},
		{"multiline-chunk4-2mib-boundary", (2 << 20) - 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), tc.name+".csv")
			var buf bytes.Buffer
			buf.WriteString("id,title,memo,amount\n")
			row := 1
			injected := false
			for buf.Len() < (3<<20)+(256<<10) {
				if !injected && buf.Len() >= tc.targetOff {
					// Multiline quoted field straddling the chunk boundary.
					fmt.Fprintf(&buf, "%08d,\"BoundaryStart\nLineTwoInsideQuote\nLineThree\"\"Escaped\"\"\",memo-%d,%d.99\n", row, row, row)
					injected = true
				} else {
					fmt.Fprintf(&buf, "%08d,DEPT-%02d,regular-ledger-row-%07d,%d.50\n", row, row%16, row, row*11)
				}
				row++
			}
			if !injected {
				t.Fatal("failed to inject multiline record")
			}
			if err := os.WriteFile(path, buf.Bytes(), 0600); err != nil {
				t.Fatal(err)
			}
			parRows, parIdx, serRows, serIdx, parCount, serCount := buildBoth(t, path)
			if parCount != serCount {
				t.Fatalf("multiline fallback row count mismatch: par=%d ser=%d", parCount, serCount)
			}
			if !bytes.Equal(parRows, serRows) {
				t.Fatalf("multiline fallback .rows differs: par=%d B, ser=%d B", len(parRows), len(serRows))
			}
			if !bytes.Equal(parIdx, serIdx) {
				t.Fatalf("multiline fallback .idx differs: par=%d B, ser=%d B", len(parIdx), len(serIdx))
			}
		})
	}

	// Test 3: Edge cases — UTF-8 BOM, CRLF, no trailing newline, trailing empty lines.
	t.Run("bom-crlf-no-trailing-nl-and-blanks", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "edge.csv")
		var buf bytes.Buffer
		buf.Write([]byte{0xEF, 0xBB, 0xBF}) // UTF-8 BOM
		buf.WriteString("a,b,c,d\r\n\r\n")  // blank CRLF line
		row := 1
		for buf.Len() < (2<<20)+(128<<10) {
			if row%500 == 0 {
				buf.WriteString("\r\n\n") // blank CRLF + LF lines
			}
			fmt.Fprintf(&buf, "%08d,\"quoted-%d\",审计-%d,%d.00\r\n", row, row, row, row)
			row++
		}
		// Final line with NO trailing newline and quoted field.
		buf.WriteString(`99999999,"last,field",final,42.00`)
		if err := os.WriteFile(path, buf.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
		parRows, parIdx, serRows, serIdx, parCount, serCount := buildBoth(t, path)
		if parCount != serCount {
			t.Fatalf("edge row count mismatch: par=%d ser=%d", parCount, serCount)
		}
		if !bytes.Equal(parRows, serRows) || !bytes.Equal(parIdx, serIdx) {
			t.Fatal("edge case .rows or .idx differed between parallel and serial")
		}
	})

	// Test 4: Invalid UTF-8 byte in chunk 2 triggers fallback and returns exact UTF-8 error.
	t.Run("invalid-utf8-in-chunk2", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "bad_utf8.csv")
		var buf bytes.Buffer
		buf.WriteString("id,val,note\n")
		row := 1
		injected := false
		for buf.Len() < (2<<20)+(256<<10) {
			if !injected && buf.Len() >= (1<<20)+1024 {
				buf.WriteString("999,")
				buf.Write([]byte{0xFF, 0xFE}) // invalid UTF-8 in col 2
				buf.WriteString(",bad\n")
				injected = true
			} else {
				fmt.Fprintf(&buf, "%08d,normal-value-%06d,padding-text-for-chunk-fill\n", row, row)
			}
			row++
		}
		if err := os.WriteFile(path, buf.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
		wb, err := OpenWorkbook(path)
		if err != nil {
			t.Fatal(err)
		}
		wb.CacheDir = t.TempDir()
		if _, err := wb.BuildIndex(wb.Sheets[0], nil, nil); err == nil || !strings.Contains(err.Error(), "非法 UTF-8") {
			t.Fatalf("BuildIndex err = %v, want 非法 UTF-8 error", err)
		}
	})

	t.Run("fallback-preserves-physical-error-lines", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "invalid.csv")
		const records = 42000
		data := "id,note\r\n" + strings.Repeat("1,"+strings.Repeat("a", 60)+"\r\n\r\n", records) + "2,\"first line\nsecond\"x\n"
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		wb, err := OpenWorkbook(path)
		if err != nil {
			t.Fatal(err)
		}
		wb.CacheDir = t.TempDir()
		_, err = wb.BuildIndex(wb.Sheets[0], nil, nil)
		var parseErr *csv.ParseError
		const firstLine = 2 + 2*records
		if !errors.As(err, &parseErr) || parseErr.StartLine != firstLine || parseErr.Line != firstLine+1 {
			t.Fatalf("want source lines %d–%d, got %v", firstLine, firstLine+1, err)
		}
	})

	// Test 5: Cancellation mid-index stops cleanly without deadlock or goroutine leak.
	t.Run("cancel-mid-index", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "cancel.csv")
		var buf bytes.Buffer
		buf.WriteString("id,dept,note\n")
		for i := 1; i <= 120000; i++ {
			fmt.Fprintf(&buf, "%08d,DEPT-%02d,row-payload-data-%08d\n", i, i%10, i)
		}
		if err := os.WriteFile(path, buf.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
		wb, err := OpenWorkbook(path)
		if err != nil {
			t.Fatal(err)
		}
		wb.CacheDir = t.TempDir()
		cancel := make(chan struct{})
		canceled := false
		progress := func(done, total int64, _ string) {
			if !canceled && done > 0 && done < total {
				canceled = true
				close(cancel)
			}
		}
		if _, err := wb.BuildIndex(wb.Sheets[0], progress, cancel); err == nil || (!strings.Contains(err.Error(), "取消") && !strings.Contains(err.Error(), "cancelled")) {
			t.Fatalf("mid-stream cancelled BuildIndex err = %v, want cancel error", err)
		}
		if !canceled {
			t.Fatal("expected mid-stream progress callback to trigger cancellation")
		}
	})
}

func BenchmarkScaleXLSX100kChineseSearch(b *testing.B) {
	dir := b.TempDir()
	path := filepath.Join(dir, "cjk100k.xlsx")
	f, err := os.Create(path)
	if err != nil {
		b.Fatal(err)
	}
	z := zip.NewWriter(f)
	writePart := func(name, body string) {
		w, err := z.Create(name)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := io.WriteString(w, body); err != nil {
			b.Fatal(err)
		}
	}
	writePart("[Content_Types].xml", `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="xml" ContentType="application/xml"/><Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/></Types>`)
	writePart("xl/workbook.xml", `<workbook xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><sheets><sheet name="Ledger" sheetId="1" r:id="rId1"/></sheets></workbook>`)
	writePart("xl/_rels/workbook.xml.rels", `<Relationships xmlns="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet1.xml"/></Relationships>`)
	writePart("xl/styles.xml", `<styleSheet><cellXfs count="2"><xf numFmtId="0"/><xf numFmtId="4"/></cellXfs></styleSheet>`)
	sw, err := z.Create("xl/worksheets/sheet1.xml")
	if err != nil {
		b.Fatal(err)
	}
	bw := bufio.NewWriterSize(sw, 256<<10)
	_, _ = bw.WriteString(`<worksheet><sheetData>`)
	for r := 1; r <= 100000; r++ {
		if r == 100000 {
			fmt.Fprintf(bw, `<row r="%d"><c r="A%d" t="inlineStr"><is><t>季度审计终审标记</t></is></c><c r="B%d" s="1"><v>9999.50</v></c></row>`, r, r, r)
		} else {
			fmt.Fprintf(bw, `<row r="%d"><c r="A%d" t="inlineStr"><is><t>华北区财务明细记录</t></is></c><c r="B%d" s="1"><v>%d.25</v></c><c r="C%d" t="inlineStr"><is><t>正常入账</t></is></c></row>`, r, r, r, r, r)
		}
	}
	_, _ = bw.WriteString(`</sheetData></worksheet>`)
	if err := bw.Flush(); err != nil {
		b.Fatal(err)
	}
	if err := z.Close(); err != nil {
		b.Fatal(err)
	}
	if err := f.Close(); err != nil {
		b.Fatal(err)
	}
	wb, err := OpenWorkbook(path)
	if err != nil {
		b.Fatal(err)
	}
	wb.CacheDir = b.TempDir()
	idx, err := wb.BuildIndex(wb.Sheets[0], nil, nil)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(idx.ReleaseMapping)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		hits, trunc, err := wb.SearchSheet(idx, "Ledger", "审计终审", "value", 10, nil, nil)
		if err != nil || trunc || len(hits) != 1 || hits[0].Row != 100000 {
			b.Fatalf("hits=%+v trunc=%v err=%v", hits, trunc, err)
		}
	}
}

func writeMinimalXLSX(t *testing.T, path, stylesXML, sheetXML string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	z := zip.NewWriter(f)
	writePart := func(name, body string) {
		w, err := z.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, body); err != nil {
			t.Fatal(err)
		}
	}
	writePart("[Content_Types].xml", `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="xml" ContentType="application/xml"/><Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/></Types>`)
	writePart("xl/workbook.xml", `<workbook xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><sheets><sheet name="S1" sheetId="1" r:id="rId1"/></sheets></workbook>`)
	writePart("xl/_rels/workbook.xml.rels", `<Relationships xmlns="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet1.xml"/></Relationships>`)
	if stylesXML != "" {
		writePart("xl/styles.xml", stylesXML)
	}
	writePart("xl/worksheets/sheet1.xml", sheetXML)
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}
