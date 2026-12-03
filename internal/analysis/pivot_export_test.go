package analysis

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"excellens/internal/formats"
)

func TestExportPivotXLSXPre1900DatesFallbackToInlineStr(t *testing.T) {
	grid := PivotTable{
		Headers:  []string{"d1", "d2", "d3", "d4", "d5", "d6", "d7", "num"},
		Rows:     [][]string{{"0001-01-01", "1899-12-31", "1899-12-31T23:59:59", "1900-01-01", "2026-11-25", "9999-12-31T23:59:59", "2026-11-25T10:30:00Z", "42.5"}},
		SQLKinds: []string{"dddddddn"},
		// NumericValues intentionally nil when SQLKinds is provided.
	}
	var out bytes.Buffer
	if err := ExportPivotXLSX(&out, grid); err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(out.Bytes()), int64(out.Len()))
	if err != nil {
		t.Fatal(err)
	}
	var sheetXML string
	for _, f := range zr.File {
		if f.Name == "xl/worksheets/sheet1.xml" {
			rc, err := f.Open()
			if err != nil {
				t.Fatal(err)
			}
			raw, _ := io.ReadAll(rc)
			_ = rc.Close()
			sheetXML = string(raw)
		}
	}
	for _, want := range []string{
		`<c r="A2" t="inlineStr"><is><t xml:space="preserve">0001-01-01</t></is></c>`,
		`<c r="B2" t="inlineStr"><is><t xml:space="preserve">1899-12-31</t></is></c>`,
		`<c r="C2" t="inlineStr"><is><t xml:space="preserve">1899-12-31T23:59:59</t></is></c>`,
		`<c r="D2" t="d"><v>1900-01-01</v></c>`,
		`<c r="E2" t="d"><v>2026-11-25</v></c>`,
		`<c r="F2" t="d"><v>9999-12-31T23:59:59</v></c>`,
		`<c r="G2" t="inlineStr"><is><t xml:space="preserve">2026-11-25T10:30:00Z</t></is></c>`,
		`<c r="H2"><v>42.5</v></c>`,
	} {
		if !strings.Contains(sheetXML, want) {
			t.Fatalf("missing %s in:\n%s", want, sheetXML)
		}
	}
}

func TestNumericSafeFastPathParity(t *testing.T) {
	cases := []string{
		"", "+", "-", ".", "+.", "-.", "..", "1..2", "1.2.3",
		"0", "-0", "+0", "0.", ".0", "0.000", "-000.000", "+000.000",
		"1", "-1", "+1", "123.45", "-123.45", "+123.45", ".5", "-.5", "100.",
		"123456789012345",
		"-123456789012345",
		"1234567890123456",
		"1000000000000000",
		"1.00000000000000",
		"1.000000000000000",
		"0.000000000000000001",
		"0000000000000000123",
		"0000000000000000123456789012345",
		"00000000000000001234567890123456",
		"0." + strings.Repeat("0", 297) + "1",
		"0." + strings.Repeat("0", 298) + "1",
		"0." + strings.Repeat("0", 307) + "3",
		"0." + strings.Repeat("0", 308) + "1",
		"0." + strings.Repeat("0", 600) + "1",
		"1e5", "-1E-5", "9.99999999999999e307", "1e308", "2.2250738585072014e-308", "1e-309",
		"1234567890123456e1", "1.2.3e4", ".e4", "1e", "1e+",
		"1/3", "abc", " 123", "123 ", "1,000", "NaN", "Infinity", "123\n",
	}
	for _, s := range cases {
		got := numericSafe(s)
		want := numericSafeSlow(s)
		if got != want {
			t.Errorf("numericSafe(%q) = %v, want %v", s, got, want)
		}
	}
	for _, fast := range []string{"0", "42", "-12345.6789", "123456789012345", "1234567890123456", "1/3", "not-a-num"} {
		allocs := testing.AllocsPerRun(50, func() {
			_ = numericSafe(fast)
		})
		if allocs != 0 {
			t.Errorf("numericSafe(%q) allocated %.0f times, want 0", fast, allocs)
		}
	}
}

func TestAppendXMLValueParity(t *testing.T) {
	refXMLValue := func(s string) string {
		var b strings.Builder
		for _, r := range s {
			if r == 9 || r == 10 || r == 13 || r >= 32 && r <= 0xD7FF || r >= 0xE000 && r <= 0xFFFD || r >= 0x10000 && r <= 0x10FFFF {
				b.WriteRune(r)
			}
		}
		var escaped strings.Builder
		_ = xml.EscapeText(&escaped, []byte(b.String()))
		return escaped.String()
	}
	var allASCII bytes.Buffer
	for b := 0; b < 128; b++ {
		allASCII.WriteByte(byte(b))
	}
	samples := []string{
		"",
		"plain ASCII 12345",
		`a&b<c>d"e'f`,
		"tab\tnewline\ncr\rdel\x7fnull\x00bell\x07",
		allASCII.String(),
		"上海💰总计<>&\"'",
		"valid\ufffdreplacement",
		"drop\ufffeand\uffffchars",
		"bad\xffutf8\xfeend",
	}
	for _, s := range samples {
		got := string(appendXMLValue(nil, s))
		want := refXMLValue(s)
		if got != want {
			t.Errorf("appendXMLValue(%q):\ngot:  %q\nwant: %q", s, got, want)
		}
		gotChecked, ok := appendXMLValueChecked(nil, s)
		if ok != utf8.ValidString(s) {
			t.Errorf("appendXMLValueChecked(%q) ok=%v, want %v", s, ok, utf8.ValidString(s))
		}
		if ok && string(gotChecked) != want {
			t.Errorf("appendXMLValueChecked(%q):\ngot:  %q\nwant: %q", s, string(gotChecked), want)
		}
	}
}

func TestExcelISODateSafeParity(t *testing.T) {
	refPattern := regexp.MustCompile(`^\d{4}-\d{2}-\d{2}(?:T\d{2}:\d{2}:\d{2}(?:\.\d{1,9})?)?$`)
	refISODateSafe := func(s string) bool {
		if len(s) < 10 || !refPattern.MatchString(s) {
			return false
		}
		layout := "2006-01-02"
		if len(s) > 10 {
			layout = "2006-01-02T15:04:05.999999999"
		}
		tm, err := time.Parse(layout, s)
		return err == nil && tm.Year() >= 1900 && tm.Year() <= 9999
	}
	cases := []string{
		"",
		"2024-01-1",
		"2024-1-01",
		"0001-01-01",
		"1899-12-31",
		"1899-12-31T23:59:59",
		"1900-01-01",
		"1900-02-28",
		"1900-02-29",
		"2000-02-29",
		"2023-02-29",
		"2024-02-29",
		"2100-02-29",
		"2400-02-29",
		"2024-00-10",
		"2024-13-10",
		"2024-01-00",
		"2024-01-32",
		"2024-04-30",
		"2024-04-31",
		"2024-06-31",
		"2024-09-31",
		"2024-11-31",
		"9999-12-31",
		"9999-12-31T23:59:59",
		"9999-12-31T23:59:59.999999999",
		"2024-02-29T00:00:00",
		"2024-02-29T23:59:59",
		"2024-02-29T24:00:00",
		"2024-02-29T23:60:00",
		"2024-02-29T23:59:60",
		"2024-02-29t12:00:00",
		"2024-02-29 12:00:00",
		"2024-02-29T12:00:00.",
		"2024-02-29T12:00:00.1",
		"2024-02-29T12:00:00.123456789",
		"2024-02-29T12:00:00.1234567890",
		"2024-02-29T12:00:00.12a",
		"2024-02-29T12:00:00Z",
		"2024-02-29T12:00:00+08:00",
		"2024-02-29T12:00:00-05:00",
		"2024/02/29",
		"2024-02-29T12-00-00",
	}
	for _, s := range cases {
		got := excelISODateSafe(s)
		want := refISODateSafe(s)
		if got != want {
			t.Errorf("excelISODateSafe(%q) = %v, want %v", s, got, want)
		}
	}
	for _, fast := range []string{"2026-11-25", "2024-02-29T12:34:56.789", "1900-02-29", "2026-11-25T10:30:00Z"} {
		allocs := testing.AllocsPerRun(50, func() {
			_ = excelISODateSafe(fast)
		})
		if allocs != 0 {
			t.Errorf("excelISODateSafe(%q) allocated %.0f times, want 0", fast, allocs)
		}
	}
}

func TestAppendValidatedSQLXMLParity(t *testing.T) {
	refEscapedCode := regexp.MustCompile(`(?i)_x[[:xdigit:]]{4}_`)
	refValid := func(s string) bool {
		units := 0
		for i := 0; i < len(s); {
			r, size := utf8.DecodeRuneInString(s[i:])
			if r == utf8.RuneError && size == 1 || r < 32 && r != 9 && r != 10 && r != 13 || r == 0xfffe || r == 0xffff {
				return false
			}
			units++
			if r > 0xffff {
				units++
			}
			if units > formats.ExcelCellTextUnits {
				return false
			}
			i += size
		}
		return !strings.Contains(s, "_") || !refEscapedCode.MatchString(s)
	}
	cases := []string{
		"",
		"plain ASCII 12345",
		`a&b<c>d"e'f` + "\t\n\r\x7f",
		"上海💰总计<>&\"'",
		"valid\ufffdreplacement",
		"ctrl\x00null",
		"ctrl\x07bell",
		"ctrl\x1funit",
		"nonchar\ufffe",
		"nonchar\uffff",
		"bad\xffutf8",
		"_x0000_",
		"_X00aF_",
		"prefix__x1234_suffix",
		"_x000_x0000_",
		"_x000_",
		"_x00000_",
		"_x000g_",
		"_y0000_",
		"under_score_ok",
		strings.Repeat("a", formats.ExcelCellTextUnits),
		strings.Repeat("a", formats.ExcelCellTextUnits+1),
		strings.Repeat("中", formats.ExcelCellTextUnits),
		strings.Repeat("中", formats.ExcelCellTextUnits+1),
		strings.Repeat("😀", formats.ExcelCellTextUnits/2) + "a",
		strings.Repeat("😀", formats.ExcelCellTextUnits/2+1),
	}
	for _, s := range cases {
		wantOK := refValid(s)
		if got := validSQLXLSXText(s); got != wantOK {
			t.Errorf("validSQLXLSXText(len=%d) = %v, want %v", len(s), got, wantOK)
		}
		gotBuf, gotOK := appendValidatedSQLXML(nil, s)
		if gotOK != wantOK {
			t.Errorf("appendValidatedSQLXML(len=%d) ok = %v, want %v", len(s), gotOK, wantOK)
		}
		if wantOK {
			wantXML := string(appendXMLValue(nil, s))
			if string(gotBuf) != wantXML {
				t.Errorf("appendValidatedSQLXML(len=%d) output mismatch", len(s))
			}
		}
	}
}

func TestSQLXLSXWriterRollbackOnInvalidCell(t *testing.T) {
	var out bytes.Buffer
	w, err := NewSQLXLSXWriter(&out, []string{"a", "b"})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.WriteRow([]string{"ok", "123"}, "tn"); err != nil {
		t.Fatal(err)
	}
	if err := w.WriteRow([]string{"bad_row_col1", "_x000D_"}, "tt"); err == nil {
		t.Fatal("expected error for _x000D_")
	}
	if err := w.WriteRow([]string{"after", "456"}, "tn"); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(out.Bytes()), int64(out.Len()))
	if err != nil {
		t.Fatal(err)
	}
	rc, err := zr.Open("xl/worksheets/sheet1.xml")
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	raw, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	xmlText := string(raw)
	if strings.Contains(xmlText, "bad_row_col1") {
		t.Fatalf("failed WriteRow leaked partial XML into sheet:\n%s", xmlText)
	}
	if !strings.Contains(xmlText, `<row r="3"><c r="A3" t="inlineStr"><is><t xml:space="preserve">after</t></is></c><c r="B3"><v>456</v></c></row>`) {
		t.Fatalf("missing valid row 3 after rollback:\n%s", xmlText)
	}
}

func BenchmarkExportPivotXLSX(b *testing.B) {
	const numRows = 5000
	headers := []string{"org", "code", "region", "date", "flag", "amount", "qty", "note"}
	rows := make([][]string, numRows)
	kinds := make([]string, numRows)
	for i := 0; i < numRows; i++ {
		rows[i] = []string{
			fmt.Sprintf("ORG-%02d", i%50),
			fmt.Sprintf("%06d", i),
			"华东区",
			"2026-11-25",
			"1",
			fmt.Sprintf("%d.%02d", (i*73)%100000, i%100),
			fmt.Sprintf("%d", i%1000),
			"standard entry & <ok>",
		}
		kinds[i] = "tttdbnnt"
	}
	grid := PivotTable{Headers: headers, Rows: rows, SQLKinds: kinds}
	var sink bytes.Buffer
	sink.Grow(1 << 20)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		sink.Reset()
		if err := ExportPivotXLSX(&sink, grid); err != nil {
			b.Fatal(err)
		}
	}
}
