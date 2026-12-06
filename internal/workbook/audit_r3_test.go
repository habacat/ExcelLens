package workbook

import (
	"archive/zip"
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"unicode/utf16"
)

func TestAuditR3ReferenceSearchBoundariesAndCaseFolding(t *testing.T) {
	sheetBody := strings.Join([]string{
		`<row r="1"><c r="A1"><f>Sheet1!A1</f><v>1</v></c></row>`,
		`<row r="2"><c r="A2"><f>SUM('Sheet1'!$A$1)</f><v>1</v></c></row>`,
		`<row r="3"><c r="A3"><f>OtherSheet1!A1</f><v>1</v></c></row>`,
		`<row r="4"><c r="A4"><f>[Book.xlsx]Sheet1!A1</f><v>1</v></c></row>`,
		`<row r="5"><c r="A5"><f>Sheet1:Sheet3!A1</f><v>1</v></c></row>`,
		`<row r="6"><c r="A6"><f>'İ'!A1</f><v>1</v></c></row>`,
		`<row r="7"><c r="A7"><f>i!A1</f><v>1</v></c></row>`,
		`<row r="8"><c r="A8"><f>K!A1</f><v>1</v></c></row>`,
	}, "")
	w, idx := buildAuditXLSX(t, nil, "", sheetBody)

	hits, _, err := w.SearchSheet(idx, "Other", "Sheet1!A1", "reference", 20, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var refs []string
	for _, h := range hits {
		refs = append(refs, h.Ref)
	}
	if !reflect.DeepEqual(refs, []string{"A1", "A2"}) {
		t.Fatalf("Sheet1!A1 hits = %v, want [A1 A2]", refs)
	}

	// Dotted capital İ must NOT fold to ASCII 'i' under Excel SimpleFold rules.
	iDotHits, _, err := w.SearchSheet(idx, "Other", "'İ'!A1", "reference", 20, nil, nil)
	if err != nil || len(iDotHits) != 1 || iDotHits[0].Ref != "A6" {
		t.Fatalf("'İ'!A1 hits = %+v (err=%v), want [A6]", iDotHits, err)
	}
	// Kelvin sign U+212A folds to 'K'.
	kelvinHits, _, err := w.SearchSheet(idx, "Other", "'K'!A1", "reference", 20, nil, nil)
	if err != nil || len(kelvinHits) != 1 || kelvinHits[0].Ref != "A8" {
		t.Fatalf("'K'!A1 hits = %+v (err=%v), want [A8]", kelvinHits, err)
	}
}

func TestAuditR3FilterStrictNumbersAndAccountingPercentSort(t *testing.T) {
	sheetBody := strings.Join([]string{
		`<row r="1"><c r="A1" t="inlineStr"><is><t>val</t></is></c></row>`,
		`<row r="2"><c r="A2" t="inlineStr"><is><t>2024_01</t></is></c></row>`,
		`<row r="3"><c r="A3" t="inlineStr"><is><t>0x1p2</t></is></c></row>`,
		`<row r="4"><c r="A4" t="inlineStr"><is><t>-30%</t></is></c></row>`,
		`<row r="5"><c r="A5" t="inlineStr"><is><t>(25%)</t></is></c></row>`,
		`<row r="6"><c r="A6" t="inlineStr"><is><t>-20%</t></is></c></row>`,
	}, "")
	w, idx := buildAuditXLSX(t, nil, "", sheetBody)
	w.Format = "csv" // enable TextAmounts path

	matched, err := w.FilterSheetWithOptions(idx, []FilterRule{{Column: 1, Operator: "gt", Value: "0"}}, FilterOptions{HeaderRow: 1}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Header row 1 is retained at position 0; no data rows (2024_01 / 0x1p2) may match numeric > 0.
	if len(matched) != 1 || idx.RowAt(matched[0]).Number != 1 {
		t.Fatalf("Go numeric literals 2024_01 / 0x1p2 must not match numeric > 0, got positions %v", matched)
	}

	sorted, err := w.FilterSheetWithOptions(idx, nil, FilterOptions{
		HeaderRow: 1,
		SortKeys:  []SortKey{{Column: 1, Mode: "number"}},
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var order []int
	for _, pos := range sorted {
		order = append(order, idx.RowAt(pos).Number)
	}
	// Header 1, then rows 4 (-0.30), 5 (-0.25 from "(25%)"), 6 (-0.20) must precede non-numeric rows 2, 3.
	if len(order) < 4 || order[0] != 1 || order[1] != 4 || order[2] != 5 || order[3] != 6 {
		t.Fatalf("accounting percent sort order = %v, want [1 4 5 6 ...]", order)
	}
}

func TestAuditR3DuplicatesFormattedAndSharedFormulaEdgeCases(t *testing.T) {
	sheetBody := strings.Join([]string{
		`<row r="1"><c s="1"><v>45000</v></c><c><f t="shared" ref="B1:B3" si="0">A1+1</f><v>45001</v></c></row>`,
		`<row r="2"><c r="A2" s="1"><v>45000</v></c><c r="B2"><f t="shared" si="0"> </f><v>45001</v></c></row>`,
		`<row r="3"><c r="A3" s="1"><v>45100</v></c><c r="B3"><f t="&#115;hared" si="0"/><v>45101</v></c></row>`,
	}, "")
	w, idx := buildAuditXLSX(t, nil, "", sheetBody)

	dup, err := w.InspectSelection(context.Background(), idx, InspectOptions{
		Mode:     "duplicates",
		FirstRow: 1,
		LastRow:  3,
		FirstCol: 1,
		LastCol:  1,
		Limit:    10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(dup.Matches) != 2 || dup.Matches[0].Value != "2023-03-15" || dup.Matches[1].Value != "2023-03-15" {
		t.Fatalf("duplicate date formatting failed: %+v", dup.Matches)
	}

	rows, err := w.ReadRowsWithOptionsContext(context.Background(), idx, 0, 3, 1, 2, RowReadOptions{FormatValue: true, IncludeFormula: true})
	if err != nil {
		t.Fatal(err)
	}
	if rows[0].Cells[1].Formula != "=A1+1" || rows[1].Cells[1].Formula != "=A2+1" || rows[2].Cells[1].Formula != "=A3+1" {
		t.Fatalf("shared formula translation failed: r1=%q r2=%q r3=%q", rows[0].Cells[1].Formula, rows[1].Cells[1].Formula, rows[2].Cells[1].Formula)
	}
}

func TestAuditR3WorkbookNameFoldingAndODSUnformattedDisplay(t *testing.T) {
	global := map[string]string{}
	local := map[string]map[string]string{}
	registerWorkbookName(global, local, "", "İtem", "$A$1")
	registerWorkbookName(global, local, "", "item", "$A$2")
	registerWorkbookName(global, local, "", "Key", "$B$1")
	if global[foldWorkbookNameKey("İtem")] != "$A$1" || global["item"] != "$A$2" || global["key"] != "$B$1" {
		t.Fatalf("foldWorkbookNameKey collision or miss: %+v", global)
	}

	// ODS FormatValue=false must retain <text:p> display string on non-numeric cells.
	isolateTestStorage(t)
	odsPath := filepath.Join(t.TempDir(), "date_display.ods")
	f, err := os.Create(odsPath)
	if err != nil {
		t.Fatal(err)
	}
	z := zip.NewWriter(f)
	e, _ := z.Create("mimetype")
	_, _ = e.Write([]byte(odsMIME))
	e, _ = z.Create("content.xml")
	_, _ = e.Write([]byte(`<office:document-content xmlns:office="` + odsOffice + `" xmlns:table="` + odsTable + `" xmlns:text="` + odsText + `"><office:body><office:spreadsheet><table:table table:name="S1"><table:table-row><table:table-cell office:value-type="date" office:date-value="2026-11-21"><text:p>2026年11月21日</text:p></table:table-cell></table:table-row></table:table></office:spreadsheet></office:body></office:document-content>`))
	_ = z.Close()
	_ = f.Close()

	odsWB, err := OpenWorkbook(odsPath)
	if err != nil {
		t.Fatal(err)
	}
	odsIdx, err := odsWB.BuildIndex(odsWB.Sheets[0], nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(odsIdx.ReleaseMapping)
	rows, err := odsWB.ReadRowsWithOptionsContext(context.Background(), odsIdx, 0, 1, 1, 1, RowReadOptions{FormatValue: false})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || len(rows[0].Cells) != 1 || rows[0].Cells[0].Display != "2026年11月21日" || rows[0].Cells[0].Raw != "2026-11-21" {
		t.Fatalf("ODS unformatted read lost <text:p> display: %+v", rows)
	}
}

func TestAuditR3BIFFEmptyFormulaStringContinueAndChartSubstreamMerges(t *testing.T) {
	isolateTestStorage(t)
	path := filepath.Join(t.TempDir(), "biff_audit.xls")

	bof := []byte{0, 6, 5, 0, 0, 0, 0, 0}
	wb := appendBIFF(nil, 0x0809, bof)
	font := make([]byte, 16)
	binary.LittleEndian.PutUint16(font[0:], 220)
	binary.LittleEndian.PutUint16(font[6:], 400)
	font[14] = 1
	wb = appendBIFF(wb, 0x0031, font)
	xf := make([]byte, 20)
	wb = appendBIFF(wb, 0x00E0, xf)
	bounds := make([]byte, 6)
	bounds = append(bounds, 2, 0, 'S', '1')
	boundsPos := len(wb) + 4
	wb = appendBIFF(wb, 0x0085, bounds)
	wb = appendBIFF(wb, 0x000A, nil)
	binary.LittleEndian.PutUint32(wb[boundsPos:], uint32(len(wb)))

	// Worksheet BOF.
	wb = appendBIFF(wb, 0x0809, []byte{0, 6, 0x10, 0, 0, 0, 0, 0})

	// 1. Formula at row 0, col 0 (A1) with FormulaValue byte[0]=0x03 (cached empty string, NOT missing).
	tokEmpty := []byte{0x17, 0, 0}
	fEmpty := make([]byte, 22)
	binary.LittleEndian.PutUint16(fEmpty[0:], 0)
	binary.LittleEndian.PutUint16(fEmpty[2:], 0)
	fEmpty[6] = 0x03
	fEmpty[12] = 0xFF
	fEmpty[13] = 0xFF
	binary.LittleEndian.PutUint16(fEmpty[20:], uint16(len(tokEmpty)))
	wb = appendBIFF(wb, 0x0006, append(fEmpty, tokEmpty...))

	// 2. Formula at row 1, col 0 (A2) with FormulaValue byte[0]=0x00 followed by STRING + CONTINUE.
	fStr := make([]byte, 22)
	binary.LittleEndian.PutUint16(fStr[0:], 1)
	binary.LittleEndian.PutUint16(fStr[2:], 0)
	fStr[6] = 0x00
	fStr[12] = 0xFF
	fStr[13] = 0xFF
	binary.LittleEndian.PutUint16(fStr[20:], uint16(len(tokEmpty)))
	wb = appendBIFF(wb, 0x0006, append(fStr, tokEmpty...))
	strPart1 := []byte{6, 0, 0, 'A', 'B', 'C'}
	contPart := []byte{1}
	for _, u := range utf16.Encode([]rune("中文!")) {
		contPart = binary.LittleEndian.AppendUint16(contPart, u)
	}
	wb = appendBIFF(wb, 0x0207, strPart1)
	wb = appendBIFF(wb, 0x003C, contPart)

	// 3. Embedded chart substream BOF(type=0x0020)..EOF inside worksheet BEFORE MERGECELLS.
	wb = appendBIFF(wb, 0x0809, []byte{0, 6, 0x20, 0, 0, 0, 0, 0})
	wb = appendBIFF(wb, 0x000A, nil)

	// 4. MERGECELLS (0x00E5) merging D1:E2 (rows 0..1, cols 3..4) placed after chart substream.
	mergePayload := make([]byte, 10)
	binary.LittleEndian.PutUint16(mergePayload[0:], 1)
	binary.LittleEndian.PutUint16(mergePayload[2:], 0)
	binary.LittleEndian.PutUint16(mergePayload[4:], 1)
	binary.LittleEndian.PutUint16(mergePayload[6:], 3)
	binary.LittleEndian.PutUint16(mergePayload[8:], 4)
	wb = appendBIFF(wb, 0x00E5, mergePayload)
	wb = appendBIFF(wb, 0x000A, nil)

	writeBIFFCFBFixture(t, path, wb)

	w, err := OpenWorkbook(path)
	if err != nil {
		t.Fatal(err)
	}
	idx, err := w.BuildIndex(w.Sheets[0], nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(idx.ReleaseMapping)

	rows, err := w.ReadRowsByNumbersWithOptionsContext(context.Background(), idx, []int{1, 2}, 1, 1, RowReadOptions{FormatValue: true, IncludeFormula: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows[0].Cells) != 1 || rows[0].Cells[0].CacheMissing || rows[0].Cells[0].Raw != "" || rows[0].Cells[0].Type != "inlineStr" {
		t.Fatalf("BIFF 0x03 empty cached formula string misdecoded: %+v", rows[0].Cells)
	}
	if len(rows[1].Cells) != 1 || rows[1].Cells[0].CacheMissing || rows[1].Cells[0].Raw != "ABC中文!" {
		t.Fatalf("BIFF CONTINUE formula string misdecoded: %+v", rows[1].Cells)
	}

	layout, err := w.SourceLayoutContext(context.Background(), w.Sheets[0], idx)
	if err != nil {
		t.Fatal(err)
	}
	if len(layout.Merges) != 1 || layout.Merges[0].Row != 1 || layout.Merges[0].EndRow != 2 || layout.Merges[0].Col != 4 || layout.Merges[0].EndCol != 5 {
		t.Fatalf("BIFF embedded chart EOF truncated worksheet MERGECELLS: %+v", layout.Merges)
	}
}
