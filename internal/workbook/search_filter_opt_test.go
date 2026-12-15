package workbook

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"excellens/internal/formats"
)

func TestFilterOperatorsZeroAllocMatchesReference(t *testing.T) {
	refMatch := func(cell CellData, exists bool, rule FilterRule) bool {
		val := ""
		if exists {
			val = filterValue(cell)
		}
		trimmed := strings.TrimSpace(rule.Value)
		needle := strings.ToLower(trimmed)
		switch rule.Operator {
		case "in":
			for _, v := range rule.Values {
				if strings.EqualFold(val, v) {
					return true
				}
			}
			return false
		case "blank":
			return !exists || strings.TrimSpace(val) == ""
		case "notBlank":
			return exists && strings.TrimSpace(val) != ""
		case "contains":
			return strings.Contains(strings.ToLower(val), needle)
		case "notContains":
			return !strings.Contains(strings.ToLower(val), needle)
		case "startsWith":
			return strings.HasPrefix(strings.ToLower(val), needle)
		case "endsWith":
			return strings.HasSuffix(strings.ToLower(val), needle)
		case "equals", "notEquals", "gt", "gte", "lt", "lte":
			rn, hasRN := parseFilterNumber(trimmed)
			var ln float64
			var hasLN bool
			if hasRN && !isTextCell(cell) {
				ln, hasLN = parseFilterNumber(val)
			}
			if rule.Operator == "equals" || rule.Operator == "notEquals" {
				var eq bool
				if hasLN {
					eq = compareFilterNumeric(val, rule.Value, ln, rn) == 0
				} else {
					eq = strings.ToLower(val) == needle
				}
				if rule.Operator == "equals" {
					return eq
				}
				return !eq
			}
			if !hasLN {
				return false
			}
			cmp := compareFilterNumeric(val, rule.Value, ln, rn)
			switch rule.Operator {
			case "gt":
				return cmp > 0
			case "gte":
				return cmp >= 0
			case "lt":
				return cmp < 0
			default:
				return cmp <= 0
			}
		}
		return false
	}

	cells := []struct {
		cell   CellData
		exists bool
	}{
		{CellData{}, false},
		{CellData{Type: "inlineStr", Display: "", Raw: ""}, true},
		{CellData{Type: "inlineStr", Display: "   \t ", Raw: "   \t "}, true},
		{CellData{Type: "inlineStr", Display: "\u3000", Raw: "\u3000"}, true},
		{CellData{Type: "inlineStr", Display: "Group1", Raw: "Group1"}, true},
		{CellData{Type: "inlineStr", Display: "Batch1", Raw: "Batch1"}, true},
		{CellData{Type: "inlineStr", Display: "K码", Raw: "K码"}, true},
		{CellData{Type: "inlineStr", Display: "k码", Raw: "k码"}, true},
		{CellData{Type: "inlineStr", Display: "İabc", Raw: "İabc"}, true},
		{CellData{Type: "inlineStr", Display: "abcİ", Raw: "abcİ"}, true},
		{CellData{Type: "inlineStr", Display: "long ſ", Raw: "long ſ"}, true},
		{CellData{Type: "inlineStr", Display: "K", Raw: "K"}, true},
		{CellData{Type: "inlineStr", Display: "İ", Raw: "İ"}, true},
		{CellData{Type: "inlineStr", Display: "费用报销 Ledger", Raw: "费用报销 Ledger"}, true},
		{CellData{Type: "n", Display: "9007199254740993", Raw: "9007199254740993"}, true},
		{CellData{Type: "n", Display: "9007199254740992", Raw: "9007199254740992"}, true},
		{CellData{Type: "n", Display: "￥1,234.50", Raw: "1234.5"}, true},
		{CellData{Type: "n", Display: "(2.50)", Raw: "-2.5"}, true},
		{CellData{Type: "n", Display: "12.5%", Raw: "0.125"}, true},
		{CellData{Type: "n", Display: "-0", Raw: "-0"}, true},
	}
	rules := []FilterRule{
		{Operator: "equals", Value: "group1"},
		{Operator: "notEquals", Value: "group1"},
		{Operator: "equals", Value: "k"},
		{Operator: "equals", Value: "i"},
		{Operator: "equals", Value: "9007199254740993"},
		{Operator: "equals", Value: "1234.5"},
		{Operator: "equals", Value: "-2.5"},
		{Operator: "equals", Value: "12.5%"},
		{Operator: "in", Values: []string{"BATCH1", "LONG S", "k", "K码"}},
		{Operator: "contains", Value: "ledger"},
		{Operator: "notContains", Value: "k"},
		{Operator: "startsWith", Value: "k"},
		{Operator: "startsWith", Value: "i"},
		{Operator: "endsWith", Value: "i"},
		{Operator: "endsWith", Value: "er"},
		{Operator: "gt", Value: "9007199254740992"},
		{Operator: "gte", Value: "12.5"},
		{Operator: "lt", Value: "0"},
		{Operator: "lte", Value: "1234.50"},
		{Operator: "blank"},
		{Operator: "notBlank"},
	}

	for _, rule := range rules {
		compiled := compileFilterRule(rule, 0)
		for _, tc := range cells {
			want := refMatch(tc.cell, tc.exists, rule)
			if got := compiled.matches(tc.cell, tc.exists); got != want {
				t.Fatalf("matchCompiledFilter op=%s val=%q cell=%+v exists=%v: got=%v want=%v", rule.Operator, rule.Value, tc.cell, tc.exists, got, want)
			}
			rawBytes := []byte(filterValue(tc.cell))
			if got := compiled.matchesBytes(rawBytes, isTextCell(tc.cell), tc.exists); got != want {
				t.Fatalf("matchCompiledFilterBytes op=%s val=%q cell=%+v exists=%v: got=%v want=%v", rule.Operator, rule.Value, tc.cell, tc.exists, got, want)
			}
		}
	}
}

func buildDifferentialXLSX(t *testing.T, rows int) (*Workbook, *SheetIndex) {
	t.Helper()
	isolateTestStorage(t)
	file := filepath.Join(t.TempDir(), "diff_opt.xlsx")

	var sst bytes.Buffer
	sst.WriteString(`<?xml version="1.0" encoding="UTF-8"?><sst xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">`)
	sharedStrings := []string{
		"Region", "Status", "Amount", "Date", "Note", "Formula",
		"North", "South", "East", "West",
		"Open", "Closed", "Pending", "Review",
		"Unique-SST-Tail-Marker",
		"Multi-Match-Alpha",
		"Multi-Match-Beta",
		"温度 Kelvin 报告",
		"城市 İstanbul 明细",
		"希腊 Σ 符号",
	}
	for _, s := range sharedStrings {
		fmt.Fprintf(&sst, `<si><t>%s</t></si>`, s)
	}
	sst.WriteString(`</sst>`)

	stylesXML := `<?xml version="1.0" encoding="UTF-8"?>
<styleSheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">
  <numFmts count="3">
    <numFmt numFmtId="164" formatCode="yyyy-mm-dd"/>
    <numFmt numFmtId="165" formatCode="&quot;USD&quot;#,##0.00"/>
    <numFmt numFmtId="166" formatCode="0.00%"/>
  </numFmts>
  <fonts count="1"><font><sz val="11"/><name val="Calibri"/></font></fonts>
  <fills count="1"><fill><patternFill patternType="none"/></fill></fills>
  <borders count="1"><border/></borders>
  <cellXfs count="4">
    <xf numFmtId="0" fontId="0" fillId="0" borderId="0"/>
    <xf numFmtId="164" fontId="0" fillId="0" borderId="0" applyNumberFormat="1"/>
    <xf numFmtId="165" fontId="0" fillId="0" borderId="0" applyNumberFormat="1"/>
    <xf numFmtId="166" fontId="0" fillId="0" borderId="0" applyNumberFormat="1"/>
  </cellXfs>
</styleSheet>`

	var sheet bytes.Buffer
	sheet.WriteString(`<?xml version="1.0" encoding="UTF-8"?><worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData>`)
	// Header row
	sheet.WriteString(`<row r="1"><c r="A1" t="s"><v>0</v></c><c r="B1" t="s"><v>1</v></c><c r="C1" t="s"><v>2</v></c><c r="D1" t="s"><v>3</v></c><c r="E1" t="s"><v>4</v></c><c r="F1" t="s"><v>5</v></c></row>`)
	for i := 2; i <= rows; i++ {
		reg := 6 + (i % 4)
		st := 10 + ((i / 4) % 4)
		amt := float64((i*73)%50000) + float64(i%100)/100.0
		dateSerial := 45000 + (i % 400)
		fmt.Fprintf(&sheet, `<row r="%d">`, i)
		fmt.Fprintf(&sheet, `<c r="A%d" t="s"><v>%d</v></c>`, i, reg)
		fmt.Fprintf(&sheet, `<c r="B%d" t="s"><v>%d</v></c>`, i, st)
		switch i {
		case 10:
			// Negative zero under General style -> formats to "0"
			fmt.Fprintf(&sheet, `<c r="C%d"><v>-0</v></c>`, i)
		case 20:
			// Formatted currency "USD"#,##0.00
			fmt.Fprintf(&sheet, `<c r="C%d" s="2"><v>1234.5</v></c>`, i)
		case 30:
			// Formatted percent
			fmt.Fprintf(&sheet, `<c r="C%d" s="3"><v>0.125</v></c>`, i)
		default:
			fmt.Fprintf(&sheet, `<c r="C%d"><v>%.2f</v></c>`, i, amt)
		}
		fmt.Fprintf(&sheet, `<c r="D%d" s="1"><v>%d</v></c>`, i, dateSerial)

		// Column E: varied inlineStr, SST, boolean, rich text, entity, CDATA, rPh
		switch {
		case i == rows:
			// Unique SST tail marker
			fmt.Fprintf(&sheet, `<c r="E%d" t="s"><v>14</v></c>`, i)
		case i == rows-1:
			// Unique inlineStr tail marker
			fmt.Fprintf(&sheet, `<c r="E%d" t="inlineStr"><is><t>Audit-Tail-End-Inline</t></is></c>`, i)
		case i == 100 || i == 4500:
			// Multi-match SST
			fmt.Fprintf(&sheet, `<c r="E%d" t="s"><v>%d</v></c>`, i, 15+(i/4500))
		case i == 250:
			// Split rich-text inlineStr
			fmt.Fprintf(&sheet, `<c r="E%d" t="inlineStr"><is><r><t>Split-</t></r><r><t>Rich-Token</t></r></is></c>`, i)
		case i == 251:
			// XML entity inlineStr
			fmt.Fprintf(&sheet, `<c r="E%d" t="inlineStr"><is><t>Entity&amp;Check&#x5A;</t></is></c>`, i)
		case i == 252:
			// CDATA + phonetic annotation
			fmt.Fprintf(&sheet, `<c r="E%d" t="inlineStr"><is><t><![CDATA[<CDATA>&Token]]></t><rPh sb="0" eb="2"><t>hidden-phonetic</t></rPh></is></c>`, i)
		case i == 253:
			// Boolean TRUE
			fmt.Fprintf(&sheet, `<c r="E%d" t="b"><v>1</v></c>`, i)
		case i == 254:
			// Boolean FALSE
			fmt.Fprintf(&sheet, `<c r="E%d" t="b"><v>0</v></c>`, i)
		case i == 255:
			// Kelvin SST
			fmt.Fprintf(&sheet, `<c r="E%d" t="s"><v>17</v></c>`, i)
		case i == 256:
			// Dotted I SST
			fmt.Fprintf(&sheet, `<c r="E%d" t="s"><v>18</v></c>`, i)
		case i == 257:
			// Greek Sigma SST
			fmt.Fprintf(&sheet, `<c r="E%d" t="s"><v>19</v></c>`, i)
		case i == 258:
			// Out-of-bounds SST index
			fmt.Fprintf(&sheet, `<c r="E%d" t="s"><v>9999</v></c>`, i)
		case i%17 == 0:
			// Blank cell omitted
		default:
			fmt.Fprintf(&sheet, `<c r="E%d" t="inlineStr"><is><t>费用报销 Row-%05d</t></is></c>`, i, i)
		}

		// Column F: shared formulas + explicit formula
		switch i {
		case 2:
			fmt.Fprintf(&sheet, `<c r="F2"><f t="shared" si="0" ref="F2:F%d">C2*2</f><v>10</v></c>`, rows)
		case 4500:
			fmt.Fprintf(&sheet, `<c r="F%d"><f>SUM(C%d:D%d)</f><v>999</v></c>`, i, i, i)
		default:
			fmt.Fprintf(&sheet, `<c r="F%d"><f t="shared" si="0"/><v>%d</v></c>`, i, i)
		}
		sheet.WriteString(`</row>`)
	}
	sheet.WriteString(`</sheetData></worksheet>`)

	parts := map[string][]byte{
		"xl/workbook.xml":            []byte(`<workbook xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><sheets><sheet name="Ledger" sheetId="1" r:id="s1"/></sheets></workbook>`),
		"xl/_rels/workbook.xml.rels": []byte(`<Relationships><Relationship Id="s1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet1.xml"/></Relationships>`),
		"xl/sharedStrings.xml":       sst.Bytes(),
		"xl/styles.xml":              []byte(stylesXML),
		"xl/worksheets/sheet1.xml":   sheet.Bytes(),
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

func TestParallelSearchDifferentialXLSXAndCSV(t *testing.T) {
	origMin := parallelSearchMinRows
	defer func() { parallelSearchMinRows = origMin }()

	const rows = 9000
	w, idx := buildDifferentialXLSX(t, rows)

	queries := []struct {
		mode  string
		query string
		limit int
	}{
		{"value", "unique-sst-tail-marker", 10},
		{"value", "audit-tail-end-inline", 10},
		{"value", "multi-match", 10},
		{"value", "split-rich-token", 10},
		{"value", "entity&checkz", 10},
		{"value", "<cdata>&token", 10},
		{"value", "hidden-phonetic", 10},
		{"value", "true", 10},
		{"value", "false", 10},
		{"value", "usd1,234.50", 10},
		{"value", "12.50%", 10},
		{"value", "2023-03-29", 20},
		{"value", "kelvin", 10},
		{"value", "istanbul", 10},
		{"value", "σ", 10},
		{"value", "共享字符串索引无效", 10},
		{"value", "row-0", 5},
		{"value", "no-such-value-anywhere", 10},
		{"formula", "SUM(", 10},
		{"formula", "C4500", 10},
		{"reference", "C4500", 10},
		{"reference", "C100", 10},
	}

	for _, tc := range queries {
		t.Run("xlsx/"+tc.mode+"/"+tc.query, func(t *testing.T) {
			parallelSearchMinRows = 1 << 30
			serialState, err := w.SearchSheetResumable(context.Background(), idx, "Ledger", tc.query, tc.mode, tc.limit, SearchCheckpoint{}, nil, nil)
			if err != nil {
				t.Fatalf("serial err: %v", err)
			}
			parallelSearchMinRows = 1024
			parState, err := w.SearchSheetResumable(context.Background(), idx, "Ledger", tc.query, tc.mode, tc.limit, SearchCheckpoint{}, nil, nil)
			if err != nil {
				t.Fatalf("parallel err: %v", err)
			}
			if !reflect.DeepEqual(parState, serialState) {
				t.Fatalf("serial vs parallel mismatch:\nserial:   %+v\nparallel: %+v", serialState, parState)
			}
			// Cross-check against reference legacy decoder for non-truncated queries.
			if !serialState.Truncated {
				legacyHits, legacyTrunc, err := w.searchSheetLegacy(idx, "Ledger", tc.query, tc.mode, tc.limit, nil, nil)
				if err != nil {
					t.Fatalf("legacy err: %v", err)
				}
				if legacyTrunc != serialState.Truncated || !reflect.DeepEqual(serialState.Matches, legacyHits) {
					t.Fatalf("fast vs legacy mismatch:\nfast:   %+v\nlegacy: %+v", serialState.Matches, legacyHits)
				}
			}
		})
	}

	// Verify checkpoint pause & resume in parallel mode matches serial identically.
	t.Run("xlsx/parallel-checkpoint-resume", func(t *testing.T) {
		parallelSearchMinRows = 1024
		want, err := w.SearchSheetResumable(context.Background(), idx, "Ledger", "multi-match", "value", 500, SearchCheckpoint{}, nil, nil)
		if err != nil || len(want.Matches) != 2 {
			t.Fatalf("want=%+v err=%v", want, err)
		}
		stopErr := errors.New("pause-4096")
		var saved SearchCheckpoint
		_, err = w.SearchSheetResumable(context.Background(), idx, "Ledger", "multi-match", "value", 500, SearchCheckpoint{}, func(st SearchCheckpoint) error {
			if st.Next == formats.CheckpointSearchRows && !st.Complete {
				saved = st
				return stopErr
			}
			return nil
		}, nil)
		if !errors.Is(err, stopErr) || saved.Next != formats.CheckpointSearchRows || len(saved.Matches) != 1 {
			t.Fatalf("checkpoint pause mismatch: saved=%+v err=%v", saved, err)
		}
		resumed, err := w.SearchSheetResumable(context.Background(), idx, "Ledger", "multi-match", "value", 500, saved, nil, nil)
		if err != nil || !reflect.DeepEqual(resumed, want) {
			t.Fatalf("resumed mismatch:\ngot:  %+v\nwant: %+v\nerr:  %v", resumed, want, err)
		}
	})

	// Verify StreamSearch event stream is identical between serial and parallel.
	t.Run("xlsx/stream-search-parity", func(t *testing.T) {
		runStream := func(minRows int) ([]SearchResult, int) {
			parallelSearchMinRows = minRows
			var hits []SearchResult
			rowCalls := 0
			lastNext := 0
			err := w.StreamSearch(context.Background(), idx, "Ledger", "multi-match", "value", 0, func(h SearchResult) error {
				hits = append(hits, h)
				return nil
			}, func(next int, complete bool) error {
				rowCalls++
				if next != lastNext+1 {
					t.Fatalf("non-monotonic row next=%d prev=%d", next, lastNext)
				}
				lastNext = next
				if complete != (next == idx.RowCount()) {
					t.Fatalf("bad complete flag at next=%d", next)
				}
				return nil
			}, nil)
			if err != nil {
				t.Fatal(err)
			}
			return hits, rowCalls
		}
		sHits, sRows := runStream(1 << 30)
		pHits, pRows := runStream(1024)
		if sRows != pRows || !reflect.DeepEqual(sHits, pHits) {
			t.Fatalf("stream mismatch: rows=%d/%d hits=%+v/%+v", sRows, pRows, sHits, pHits)
		}
	})

	// CSV (ELNROW03) serial vs parallel differential test.
	t.Run("csv/serial-vs-parallel", func(t *testing.T) {
		isolateTestStorage(t)
		var buf bytes.Buffer
		buf.WriteString("ID,Group,Batch,Amount,Note\n")
		for i := 1; i <= 9000; i++ {
			note := "费用报销 Mixed CASE Ledger"
			switch i {
			case 120:
				note = "温度 Kelvin 记录"
			case 300:
				note = "城市 İstanbul 记录"
			case 4500:
				note = "Multi-Hit-CSV"
			case 8999:
				note = "Multi-Hit-CSV"
			case 9000:
				note = "Audit-Tail-End-CSV"
			}
			fmt.Fprintf(&buf, "%08d,Group%d,Batch%d,%d.25,%s\n", i, i%4, (i/4)%2, i*13, note)
		}
		cw, cidx := openIndexText(t, "diff.csv", buf.Bytes())
		t.Cleanup(cidx.ReleaseMapping)

		for _, q := range []struct {
			needle string
			limit  int
		}{
			{"audit-tail-end-csv", 10},
			{"multi-hit-csv", 10},
			{"multi-hit-csv", 1},
			{"kelvin", 10},
			{"istanbul", 10},
			{"费用报销", 5},
			{"00008999", 10},
			{"absent-token", 10},
		} {
			parallelSearchMinRows = 1 << 30
			sState, err := cw.SearchSheetResumable(context.Background(), cidx, cw.Sheets[0].Name, q.needle, "value", q.limit, SearchCheckpoint{}, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			parallelSearchMinRows = 1024
			pState, err := cw.SearchSheetResumable(context.Background(), cidx, cw.Sheets[0].Name, q.needle, "value", q.limit, SearchCheckpoint{}, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(pState, sState) {
				t.Fatalf("csv %q limit=%d mismatch:\nserial:   %+v\nparallel: %+v", q.needle, q.limit, sState, pState)
			}
		}
	})
}

func TestDenseStreamSearchBatchOrderAndCancellation(t *testing.T) {
	orig := parallelSearchMinRows
	parallelSearchMinRows = 1
	t.Cleanup(func() { parallelSearchMinRows = orig })
	isolateTestStorage(t)
	const rows = 9000
	value := "needle" + strings.Repeat("x", 1024)
	w, idx := openIndexText(t, "dense.csv", []byte(strings.Repeat(value+","+value+"\n", rows)))
	t.Cleanup(idx.ReleaseMapping)
	for _, stop := range []int{0, 513, 8201} {
		halt := errors.New("receiver stopped")
		delivered, completed := 0, 0
		var refs []string
		err := w.StreamSearch(t.Context(), idx, w.Sheets[0].Name, "needle", "value", 0, func(hit SearchResult) error {
			if hit.Row != delivered/2+1 || hit.Col != delivered%2+1 || hit.Value != value || completed != delivered/2 {
				t.Fatalf("out-of-order hit %d at %s after %d complete rows", delivered, hit.Ref, completed)
			}
			refs = append(refs, hit.Ref)
			delivered++
			if delivered == stop {
				return halt
			}
			return nil
		}, func(next int, done bool) error {
			completed++
			if next != completed || delivered != next*2 || done != (next == rows) {
				t.Fatalf("invalid cursor %d after %d hits", next, delivered)
			}
			return nil
		}, nil)
		if stop == 0 && (err != nil || delivered != rows*2) || stop != 0 && (!errors.Is(err, halt) || delivered != stop) {
			t.Fatalf("stop=%d hits=%d err=%v", stop, delivered, err)
		}
		// Retaining the address after later batches must be safe even when
		// the worker reuses its row storage or finishes early.
		for i, ref := range refs {
			if want := fmt.Sprintf("%c%d", 'A'+i%2, i/2+1); ref != want {
				t.Fatalf("retained address %d: got %q, want %q", i, ref, want)
			}
		}
	}
}

func TestParallelFilterSortAndLateMaterializationDifferential(t *testing.T) {
	origMin := parallelFilterMinRows
	defer func() { parallelFilterMinRows = origMin }()

	const rows = 5000
	w, idx := buildDifferentialXLSX(t, rows)

	// Build matching 5000-row CSV workbook as well.
	isolateTestStorage(t)
	var csvBuf bytes.Buffer
	csvBuf.WriteString("Region,Status,Amount,Date,Note\n")
	regions := []string{"North", "South", "East", "West"}
	statuses := []string{"Open", "Closed", "Pending", "Review"}
	for i := 2; i <= rows; i++ {
		note := fmt.Sprintf("Note-%05d", i)
		if i%19 == 0 {
			note = ""
		}
		fmt.Fprintf(&csvBuf, "%s,%s,%.2f,2024-%02d-%02d,%s\n",
			regions[i%4], statuses[(i/4)%4], float64((i*73)%50000)+float64(i%100)/100.0,
			1+(i%12), 1+(i%28), note)
	}
	cw, cidx := openIndexText(t, "filter_diff.csv", csvBuf.Bytes())
	t.Cleanup(cidx.ReleaseMapping)

	type filterCase struct {
		name  string
		rules []FilterRule
		opts  FilterOptions
	}
	xlsxCases := []filterCase{
		{
			name:  "selective-sst-filter-only",
			rules: []FilterRule{{Column: 1, Operator: "equals", Value: "north"}, {Column: 2, Operator: "in", Values: []string{"OPEN", "PENDING"}}},
			opts:  FilterOptions{HeaderRow: 1},
		},
		{
			name:  "selective-sst-filter-plus-2key-sort-numeric",
			rules: []FilterRule{{Column: 1, Operator: "equals", Value: "south"}, {Column: 2, Operator: "equals", Value: "closed"}},
			opts:  FilterOptions{HeaderRow: 1, SortKeys: []SortKey{{Column: 3, Descending: true}, {Column: 4, Descending: false}}},
		},
		{
			name:  "numeric-and-text-filter-plus-text-sort",
			rules: []FilterRule{{Column: 3, Operator: "gt", Value: "40000"}, {Column: 5, Operator: "notBlank"}},
			opts:  FilterOptions{HeaderRow: 1, SortKeys: []SortKey{{Column: 5, Mode: "text", Descending: false}, {Column: 3, Mode: "number", Descending: true}}},
		},
		{
			name:  "pure-2key-sort-no-rules",
			rules: nil,
			opts:  FilterOptions{HeaderRow: 1, SortKeys: []SortKey{{Column: 3, Descending: true}, {Column: 5, Mode: "natural"}}},
		},
		{
			name:  "no-header-formatted-filter",
			rules: []FilterRule{{Column: 1, Operator: "startsWith", Value: "e"}, {Column: 3, Operator: "lte", Value: "5000"}},
			opts:  FilterOptions{HeaderRow: 0, SortKeys: []SortKey{{Column: 4, Descending: true}}},
		},
	}

	runModes := func(t *testing.T, wb *Workbook, sidx *SheetIndex, tc filterCase) {
		t.Helper()
		// Mode 1: cold serial
		wb.clearColumnCache()
		parallelFilterMinRows = 1 << 30
		coldSerial, err := wb.FilterSheetWithOptions(sidx, tc.rules, tc.opts, nil, nil)
		if err != nil {
			t.Fatalf("cold serial err: %v", err)
		}

		// Mode 2: cold parallel
		wb.clearColumnCache()
		parallelFilterMinRows = 1024
		coldParallel, err := wb.FilterSheetWithOptions(sidx, tc.rules, tc.opts, nil, nil)
		if err != nil {
			t.Fatalf("cold parallel err: %v", err)
		}
		if !slices.Equal(coldParallel, coldSerial) {
			t.Fatalf("cold parallel != cold serial: len=%d vs %d", len(coldParallel), len(coldSerial))
		}

		// Mode 3: warm filter columns + cold sort columns (unlocks dictionary-with-sort!)
		if len(tc.rules) > 0 && len(tc.opts.SortKeys) > 0 {
			// Verify filter columns cached (if low cardinality) and sort-only columns were NOT cached.
			sortOnly := map[int]bool{}
			for _, k := range tc.opts.SortKeys {
				sortOnly[k.Column] = true
			}
			for _, r := range tc.rules {
				delete(sortOnly, r.Column)
			}
			for col := range sortOnly {
				if _, ok := wb.cachedColumns(sidx, []int{col}); ok {
					t.Fatalf("sort-only column %d should not be eagerly cached during selective filter+sort", col)
				}
			}
			parallelFilterMinRows = 1024
			warmFilterColdSort, err := wb.FilterSheetWithOptions(sidx, tc.rules, tc.opts, nil, nil)
			if err != nil {
				t.Fatalf("warm filter + cold sort err: %v", err)
			}
			if !slices.Equal(warmFilterColdSort, coldSerial) {
				t.Fatalf("warm filter + cold sort != cold serial: len=%d vs %d", len(warmFilterColdSort), len(coldSerial))
			}
		}

		// Mode 4: fully warm (populate sort columns via Distinct, then re-run)
		for _, k := range tc.opts.SortKeys {
			_, _, _ = wb.DistinctColumnValues(sidx, k.Column, 0, 10000, nil)
		}
		fullyWarm, err := wb.FilterSheetWithOptions(sidx, tc.rules, tc.opts, nil, nil)
		if err != nil {
			t.Fatalf("fully warm err: %v", err)
		}
		if !slices.Equal(fullyWarm, coldSerial) {
			t.Fatalf("fully warm != cold serial: len=%d vs %d", len(fullyWarm), len(coldSerial))
		}
	}

	for _, tc := range xlsxCases {
		t.Run("xlsx/"+tc.name, func(t *testing.T) {
			runModes(t, w, idx, tc)
		})
	}

	csvCases := []filterCase{
		{
			name:  "csv-filter-only",
			rules: []FilterRule{{Column: 1, Operator: "equals", Value: "east"}, {Column: 2, Operator: "in", Values: []string{"REVIEW", "OPEN"}}},
			opts:  FilterOptions{HeaderRow: 1},
		},
		{
			name:  "csv-filter-plus-2key-sort-number",
			rules: []FilterRule{{Column: 1, Operator: "equals", Value: "west"}, {Column: 5, Operator: "notBlank"}},
			opts:  FilterOptions{HeaderRow: 1, SortKeys: []SortKey{{Column: 3, Mode: "number", Descending: true}, {Column: 4, Mode: "text"}}},
		},
		{
			name:  "csv-pure-sort-2key",
			rules: nil,
			opts:  FilterOptions{HeaderRow: 1, SortKeys: []SortKey{{Column: 3, Mode: "number", Descending: true}, {Column: 5, Mode: "natural"}}},
		},
	}
	for _, tc := range csvCases {
		t.Run("csv/"+tc.name, func(t *testing.T) {
			runModes(t, cw, cidx, tc)
		})
	}
}

func TestAdvancedParallelResumeTruncateAndDeliverInOrder(t *testing.T) {
	savedMin := parallelSearchMinRows
	t.Cleanup(func() { parallelSearchMinRows = savedMin })
	w, idx := buildDifferentialXLSX(t, 12341)
	for _, query := range []string{`E:"multi-match" OR E:"Split-Rich-Token"`, `C>40000 AND NOT E IS EMPTY`, `formula:"SUM" OR raw:"001"`, `E IS EMPTY`, `sheet:"Ledger" AND A IN (North,South,East,West,other,a,b,c,d)`} {
		for _, limit := range []int{7, 10000} {
			parallelSearchMinRows = 1 << 30
			want, err := w.SearchSheetResumable(t.Context(), idx, "Ledger", query, "advanced", limit, SearchCheckpoint{}, nil, nil)
			if err != nil {
				t.Fatal(query, err)
			}
			parallelSearchMinRows = 1
			got, err := w.SearchSheetResumable(t.Context(), idx, "Ledger", query, "advanced", limit, SearchCheckpoint{}, nil, nil)
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("query %s limit %d: serial %d/%d parallel %d/%d %v", query, limit, len(want.Matches), want.Next, len(got.Matches), got.Next, err)
			}
		}
	}
	const query = `E:"multi-match"`
	saved, want := pauseSearch(t, w, idx, query, "advanced")
	got, err := w.SearchSheetResumable(t.Context(), idx, w.Sheets[0].Name, query, "advanced", 500, saved, nil, nil)
	if err != nil || !reflect.DeepEqual(got, want) || len(got.Matches) != 2 {
		t.Fatal(err, got)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := 0
	err = w.StreamSearch(ctx, idx, "Ledger", `sheet:"Ledger"`, "advanced", 0, func(h SearchResult) error {
		if h.Row != done+1 {
			t.Fatalf("callback got %d after %d", h.Row, done)
		}
		return nil
	}, func(next int, complete bool) error {
		done = next
		if next == 70 {
			cancel()
		}
		return nil
	}, nil)
	if !errors.Is(err, context.Canceled) || done > 134 {
		t.Fatal("late callback after cancellation", done, err)
	}
}

func TestCheckpointStreamStopsAtHitRowsAndExactRecoveryBoundaries(t *testing.T) {
	orig := parallelSearchMinRows
	t.Cleanup(func() { parallelSearchMinRows = orig })
	isolateTestStorage(t)
	var csv strings.Builder
	for row := 1; row <= 12300; row++ {
		if row == 4096 || row == 4200 || row == 12111 {
			csv.WriteString("hit,hit\n")
		} else {
			csv.WriteString("plain,blank\n")
		}
	}
	w, idx := openIndexText(t, "sparse.csv", []byte(csv.String()))
	t.Cleanup(idx.ReleaseMapping)
	for _, minRows := range []int{1, 1 << 30} {
		parallelSearchMinRows = minRows
		for _, mode := range []string{"value", "advanced"} {
			var next, counts []int
			hits := 0
			err := w.StreamSearchCheckpoints(t.Context(), idx, "CSV", "hit", mode, 33, func(h SearchResult) error { hits++; return nil }, func(n int, done bool) error {
				if done != (n == 12300) {
					t.Fatal(n, done)
				}
				next = append(next, n)
				counts = append(counts, hits)
				return nil
			}, nil)
			want := []int{1, 2, 2, 3, 3, 3}
			if mode == "value" {
				for i := range want {
					want[i] *= 2
				}
			}
			if err != nil || !slices.Equal(next, []int{4096, 4200, 8192, 12111, 12288, 12300}) || !slices.Equal(counts, want) {
				t.Fatal(minRows, mode, next, counts, err)
			}
		}
	}
}

func TestParallelSearchLastRowFillsBatchAndCommitsOnlyOnce(t *testing.T) {
	orig := parallelSearchMinRows
	parallelSearchMinRows = 1
	t.Cleanup(func() { parallelSearchMinRows = orig })
	isolateTestStorage(t)
	const rows = 9301
	// This final hit alone fills a batch. The worker still has to deliver its
	// terminal message after flushing the batch, without a second commit.
	value := "needle" + strings.Repeat("z", 256<<10)
	w, idx := openIndexText(t, "last.csv", []byte(strings.Repeat("no,hit\n", rows-1)+value+",tail\n"))
	t.Cleanup(idx.ReleaseMapping)
	for _, mode := range []string{"value", "advanced"} {
		var saved []int
		got, err := w.SearchSheetResumable(t.Context(), idx, "Ledger", "needle", mode, 10, SearchCheckpoint{}, func(cp SearchCheckpoint) error {
			saved = append(saved, cp.Next)
			if cp.Complete != (cp.Next == rows) {
				t.Fatal(cp.Next, cp.Complete)
			}
			return nil
		}, nil)
		if err != nil || !got.Complete || got.Truncated || len(got.Matches) != 1 || got.Matches[0].Ref != "A9301" || !slices.Equal(saved, []int{4096, 8192, rows}) {
			t.Fatal(mode, saved, err, len(got.Matches))
		}
	}
}
