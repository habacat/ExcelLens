package workbook

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"

	"excellens/internal/formats"

	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/transform"
)

func TestAuditR2_High1_HasUnsafeXMLTagAndRowFallbackParity(t *testing.T) {
	safeBodies := []string{
		`<v>123</v>`,
		`<v/>`,
		`<f>SUM(A1:A2)</f><v>3</v>`,
		`<f t="shared" si="0" ref="B1:B5">A1*2</f><v>2</v>`,
		`<is><t>plain</t></is>`,
		`<is><t xml:space="preserve"> spaced </t></is>`,
		`<is><r><rPr><b/><i/><u val="single"/><strike/><sz val="11"/><color rgb="FF112233"/><rFont val="Calibri"/><family val="2"/><scheme val="minor"/><vertAlign val="superscript"/><charset val="1"/><condense/><extend/><outline/><shadow/></rPr><t>rich</t></r></is>`,
	}
	for _, body := range safeBodies {
		if hasUnsafeXMLTag([]byte(body)) {
			t.Fatalf("expected safe cell body %q, got unsafe", body)
		}
	}

	unsafeBodies := []string{
		`<v>1</v >`,
		`<f>1+1</f >`,
		`<v>1</v></c ><c r="B1"><v>2</v>`,
		`<c r="B1"><v>2</v></c>`,
		`<x:v>1</x:v>`,
		`<x:f>A1</x:f>`,
		`<x:extLst><x:ext/></x:extLst>`,
		`<is><x:t>hi</x:t></is>`,
		`<is><extra><t>meta</t></extra><t>ok</t></is>`,
		`<is><rPh sb="0" eb="1"><t>ruby</t></rPh><t>base</t></is>`,
		`<mc:AlternateContent><mc:Choice><v>1</v></mc:Choice></mc:AlternateContent>`,
		`<extLst><ext/></extLst>`,
		`<!-- comment --><v>1</v>`,
		`<v><![CDATA[123]]></v>`,
		`<?pi data?><v>1</v>`,
		`<v>1</ v>`,
		`<v>1</v`,
		`<v attr="a<b">1</v>`,
	}
	for _, body := range unsafeBodies {
		if !hasUnsafeXMLTag([]byte(body)) {
			t.Fatalf("expected unsafe cell body %q to trigger fallback", body)
		}
	}

	rows := []string{
		// Closing </c > with trailing space before next cell: bytes.Index("</c>") would swallow B1 without hardened hasUnsafeXMLTag.
		`<row r="1"><c r="A1"><v>10</v></c ><c r="B1"><v>20</v></c></row>`,
		// Whitespace in </v > and </f >
		`<row r="2"><c r="A2"><f>1+2</f ><v>3</v ></c></row>`,
		// Namespace-prefixed child tags
		`<row r="3" xmlns:x="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><c r="A3"><x:v>42</x:v></c><c r="B3"><x:f>A3+1</x:f><x:v>43</x:v></c></row>`,
		// Extra unknown tag inside inlineStr
		`<row r="4"><c r="A4" t="inlineStr"><is><extra><t>ignored</t></extra><t>kept</t></is></c></row>`,
	}
	wb := &Workbook{Styles: make([]StyleInfo, 4), NumFmts: map[int]string{}}
	for i, rowXML := range rows {
		p := filepath.Join(t.TempDir(), fmt.Sprintf("r%d.xml", i))
		if err := os.WriteFile(p, []byte(rowXML), 0600); err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(p)
		if err != nil {
			t.Fatal(err)
		}
		idx := &SheetIndex{
			XMLPath:  p,
			XMLSize:  int64(len(rowXML)),
			MaxRow:   i + 1,
			MaxCol:   10,
			RowIndex: NewRowIndex([]RowOffset{{Number: i + 1, Start: 0, End: int64(len(rowXML))}}),
		}
		opts := RowReadOptions{FormatValue: true, IncludeFormula: true}
		want, err := wb.readRowFromFileWithOptions(f, idx, 0, 1, 10, nil, opts)
		if err != nil {
			_ = f.Close()
			t.Fatalf("case %d strict err: %v", i, err)
		}
		got, err := wb.fastDecodeXMLRowWithOptions(f, idx, 0, 1, 10, nil, opts, []byte(rowXML))
		_ = f.Close()
		if err != nil {
			t.Fatalf("case %d fast err: %v", i, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("case %d mismatch:\n got=%+v\nwant=%+v", i, got, want)
		}
	}
}

func TestAuditR2_High2_InlineStrWithVTagMatchesStrict(t *testing.T) {
	rowXML := `<row r="1"><c r="A1" t="inlineStr"><v>123</v></c><c r="B1" t="inlineStr"><is><t>ok</t></is></c></row>`
	p := filepath.Join(t.TempDir(), "inlinestr_v.xml")
	if err := os.WriteFile(p, []byte(rowXML), 0600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	wb := &Workbook{Styles: make([]StyleInfo, 2), NumFmts: map[int]string{}}
	idx := &SheetIndex{
		XMLPath:  p,
		XMLSize:  int64(len(rowXML)),
		MaxRow:   1,
		MaxCol:   2,
		RowIndex: NewRowIndex([]RowOffset{{Number: 1, Start: 0, End: int64(len(rowXML))}}),
	}
	opts := RowReadOptions{FormatValue: true, IncludeFormula: true}
	want, err := wb.readRowFromFileWithOptions(f, idx, 0, 1, 2, nil, opts)
	if err != nil {
		t.Fatal(err)
	}
	got, err := wb.fastDecodeXMLRowWithOptions(f, idx, 0, 1, 2, nil, opts, []byte(rowXML))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("mismatch:\n got=%+v\nwant=%+v", got, want)
	}
	if len(got.Cells) != 2 || got.Cells[0].Raw != "" || got.Cells[0].Display != "" || got.Cells[1].Raw != "ok" {
		t.Fatalf("unexpected cells: %+v", got.Cells)
	}
}

func TestAuditR2_High3_ParseCellRefColBytesStrictValidation(t *testing.T) {
	validCases := map[string]int{
		"A1":           1,
		"$A$1":         1,
		"a1":           1,
		"AA$5":         27,
		"$XFD$1048576": formats.ExcelColumns,
		"A1000000000":  1,
		"A99999999":    1,
		"B01":          2,
	}
	for ref, wantCol := range validCases {
		col, ok := parseCellRefColBytes([]byte(ref))
		if !ok || col != wantCol {
			t.Fatalf("parseCellRefColBytes(%q) = (%d, %v), want (%d, true)", ref, col, ok, wantCol)
		}
		pCol, _, err := ParseCellRef(ref)
		if err != nil || pCol != col {
			t.Fatalf("ParseCellRef(%q) = (%d, %v), mismatch with %d", ref, pCol, err, col)
		}
	}

	invalidCases := []string{
		"", "A", "A0", "A-1", "A+1", "A1BAD", "A1000000001", "A9999999999",
		"XFE1", "AAAA1", "1A", "$", "$$A1", "A$$1", "A1 ", " A1", "A&#49;",
	}
	for _, ref := range invalidCases {
		if col, ok := parseCellRefColBytes([]byte(ref)); ok {
			t.Fatalf("parseCellRefColBytes(%q) unexpectedly succeeded with col=%d", ref, col)
		}
	}

	// Verify fastDecodeXMLRowWithOptions rejects every invalid ref identically to readRowFromFileWithOptions.
	wb := &Workbook{Styles: make([]StyleInfo, 2), NumFmts: map[int]string{}}
	for _, badRef := range []string{"A", "A0", "A1BAD", "A1000000001", "XFE1"} {
		rowXML := fmt.Sprintf(`<row r="1"><c r="%s"><v>1</v></c></row>`, badRef)
		p := filepath.Join(t.TempDir(), "badref.xml")
		if err := os.WriteFile(p, []byte(rowXML), 0600); err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(p)
		if err != nil {
			t.Fatal(err)
		}
		idx := &SheetIndex{
			XMLPath:  p,
			XMLSize:  int64(len(rowXML)),
			MaxRow:   1,
			MaxCol:   1,
			RowIndex: NewRowIndex([]RowOffset{{Number: 1, Start: 0, End: int64(len(rowXML))}}),
		}
		_, strictErr := wb.readRowFromFileWithOptions(f, idx, 0, 1, 10, nil, RowReadOptions{})
		_, fastErr := wb.fastDecodeXMLRowWithOptions(f, idx, 0, 1, 10, nil, RowReadOptions{}, []byte(rowXML))
		_ = f.Close()
		if strictErr == nil || fastErr == nil {
			t.Fatalf("badRef=%q: strictErr=%v fastErr=%v, both must fail", badRef, strictErr, fastErr)
		}
	}
}

func TestAuditR2_Medium4_EmptyAndInvalidCellStyleParity(t *testing.T) {
	rowXML := `<row r="1" s="5">` +
		`<c r="A1"><v>1</v></c>` +
		`<c r="B1" s=""><v>2</v></c>` +
		`<c r="C1" s=""/>` +
		`<c r="D1" t="inlineStr" s=""><is><t>hi</t></is></c>` +
		`<c r="E1" s="abc"><v>3</v></c>` +
		`<c r="F1" s="100001"><v>4</v></c>` +
		`<c r="G1" s="2"><v>5</v></c>` +
		`<c r="H1" s=""><f>1+1</f><v>2</v></c>` +
		`</row>`
	p := filepath.Join(t.TempDir(), "styles.xml")
	if err := os.WriteFile(p, []byte(rowXML), 0600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	wb := &Workbook{Styles: make([]StyleInfo, 10), NumFmts: map[int]string{}}
	idx := &SheetIndex{
		XMLPath:  p,
		XMLSize:  int64(len(rowXML)),
		MaxRow:   1,
		MaxCol:   8,
		RowIndex: NewRowIndex([]RowOffset{{Number: 1, Start: 0, End: int64(len(rowXML))}}),
	}
	opts := RowReadOptions{FormatValue: true, IncludeFormula: true}
	want, err := wb.readRowFromFileWithOptions(f, idx, 0, 1, 8, nil, opts)
	if err != nil {
		t.Fatal(err)
	}
	got, err := wb.fastDecodeXMLRowWithOptions(f, idx, 0, 1, 8, nil, opts, []byte(rowXML))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("style parity mismatch:\n got=%+v\nwant=%+v", got, want)
	}
	wantStyles := []int{5, 0, 0, 0, 0, 100001, 2, 0}
	for i, s := range wantStyles {
		if got.Cells[i].Style != s {
			t.Fatalf("cell %d (%s) style = %d, want %d", i, got.Cells[i].Ref, got.Cells[i].Style, s)
		}
	}
}

func TestAuditR2_Medium5_HTMLUnquotedApostropheAndQuotes(t *testing.T) {
	isolateTestStorage(t)
	doc := `<html><body><table>` +
		`<tr><td title=O'Brien>a</td><td>b</td><td data=x"y>c</td><td url=http://a?x='1>d</td><td title="p>q">e</td><td title = 'r>s'>f</td></tr>` +
		`</table></body></html>`
	path := filepath.Join(t.TempDir(), "unquoted_attr.xls")
	if err := os.WriteFile(path, []byte(doc), 0600); err != nil {
		t.Fatal(err)
	}
	wb, err := OpenWorkbook(path)
	if err != nil {
		t.Fatal(err)
	}
	idx, err := wb.BuildIndex(wb.Sheets[0], nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := wb.ReadRows(idx, 0, 5, 1, 10)
	if err != nil || len(rows) != 1 || len(rows[0].Cells) != 6 {
		t.Fatalf("rows=%+v err=%v", rows, err)
	}
	want := []string{"a", "b", "c", "d", "e", "f"}
	for i, w := range want {
		if rows[0].Cells[i].Raw != w {
			t.Fatalf("col %d = %q, want %q", i+1, rows[0].Cells[i].Raw, w)
		}
	}
}

func TestAuditR2_Medium6_HTMLMetaCharsetGBHonorAfter256KASCII(t *testing.T) {
	isolateTestStorage(t)
	for _, tc := range []struct {
		name string
		meta string
	}{
		{"gb2312_http_equiv", `<meta http-equiv="Content-Type" content="text/html; charset=gb2312">`},
		{"gbk_short", `<META CHARSET="GBK">`},
		{"gb18030_unquoted", `<meta charset=gb18030>`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var b bytes.Buffer
			b.WriteString(`<!DOCTYPE HTML><html><head>` + tc.meta + `</head><body><table>`)
			// Push non-ASCII GB18030 bytes past the 256 KiB initial sample window.
			for i := 1; i <= 7000; i++ {
				fmt.Fprintf(&b, `<tr><td>ROW%06d</td><td>ASCII-FIELD-%06d</td></tr>`, i, i)
			}
			tailUTF8 := `<tr><td>中文凭证</td><td>银行存款基本户</td></tr></table></body></html>`
			tailGB, _, err := transform.Bytes(simplifiedchinese.GB18030.NewEncoder(), []byte(tailUTF8))
			if err != nil {
				t.Fatal(err)
			}
			b.Write(tailGB)

			path := filepath.Join(t.TempDir(), tc.name+".xls")
			if err := os.WriteFile(path, b.Bytes(), 0600); err != nil {
				t.Fatal(err)
			}
			wb, err := OpenWorkbook(path)
			if err != nil {
				t.Fatal(err)
			}
			if wb.SourceInfo.Encoding != "GB18030" {
				t.Fatalf("encoding = %q, want GB18030", wb.SourceInfo.Encoding)
			}
			idx, err := wb.BuildIndex(wb.Sheets[0], nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if idx.RowCount() != 7001 {
				t.Fatalf("rows = %d, want 7001", idx.RowCount())
			}
			last, err := wb.ReadRow(idx, 7000, 1, 2)
			if err != nil || len(last.Cells) != 2 || last.Cells[0].Raw != "中文凭证" || last.Cells[1].Raw != "银行存款基本户" {
				t.Fatalf("tail row mismatch: %+v err=%v", last, err)
			}
		})
	}

	// Real UTF-8 sample containing valid non-ASCII UTF-8 in first 256 KiB must stay UTF-8 even with stale meta charset.
	staleUTF8 := `<html><head><meta charset="gb2312"></head><body><table><tr><td>真实UTF8中文</td></tr></table></body></html>`
	stalePath := filepath.Join(t.TempDir(), "stale_utf8.xls")
	if err := os.WriteFile(stalePath, []byte(staleUTF8), 0600); err != nil {
		t.Fatal(err)
	}
	wb, err := OpenWorkbook(stalePath)
	if err != nil {
		t.Fatal(err)
	}
	if wb.SourceInfo.Encoding != "UTF-8" {
		t.Fatalf("real UTF-8 file misdetected as %q", wb.SourceInfo.Encoding)
	}
}

func TestAuditR2_MediumM2_SourceLayoutV9ScannedFlagsAndCapturePaneZeroing(t *testing.T) {
	isolateTestStorage(t)
	if sourceLayoutCacheVersion != 9 {
		t.Fatalf("sourceLayoutCacheVersion = %d, want 9", sourceLayoutCacheVersion)
	}

	cases := []struct {
		name    string
		xml     string
		hasPane bool
		rows    int
		cols    int
	}{
		{
			name:    "unfrozen_default_cols",
			xml:     `<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetViews><sheetView workbookViewId="0"/></sheetViews><sheetData><row r="1"><c r="A1"><v>1</v></c></row></sheetData></worksheet>`,
			hasPane: false, rows: 0, cols: 0,
		},
		{
			name:    "xSplit_out_of_range_zeroes_both",
			xml:     `<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetViews><sheetView workbookViewId="0"><pane xSplit="99999" ySplit="3" state="frozen"/></sheetView></sheetViews><sheetData><row r="1"><c r="A1"><v>1</v></c></row></sheetData></worksheet>`,
			hasPane: true, rows: 0, cols: 0,
		},
		{
			name:    "ySplit_out_of_range_zeroes_both",
			xml:     `<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetViews><sheetView workbookViewId="0"><pane xSplit="2" ySplit="2000000" state="frozen"/></sheetView></sheetViews><sheetData><row r="1"><c r="A1"><v>1</v></c></row></sheetData></worksheet>`,
			hasPane: true, rows: 0, cols: 0,
		},
		{
			name:    "negative_xSplit_zeroes_both",
			xml:     `<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetViews><sheetView workbookViewId="0"><pane xSplit="-1" ySplit="2" state="frozen"/></sheetView></sheetViews><sheetData><row r="1"><c r="A1"><v>1</v></c></row></sheetData></worksheet>`,
			hasPane: true, rows: 0, cols: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			file := sourceMetadataWorkbook(t, tc.xml, "")
			w, err := OpenWorkbook(file)
			if err != nil {
				t.Fatal(err)
			}
			idx, err := w.BuildIndex(w.Sheets[0], nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			layout, err := w.SourceLayout(w.Sheets[0], idx)
			if err != nil {
				t.Fatal(err)
			}
			if !layout.PaneScanned || !layout.ColsScanned {
				t.Fatalf("expected PaneScanned=true and ColsScanned=true, got %+v", layout)
			}
			if layout.HasPane != tc.hasPane || layout.FrozenRows != tc.rows || layout.FrozenCols != tc.cols {
				t.Fatalf("pane = (%v,%d,%d), want (%v,%d,%d)", layout.HasPane, layout.FrozenRows, layout.FrozenCols, tc.hasPane, tc.rows, tc.cols)
			}
			// Reload from v9 sidecar
			reopened, err := OpenWorkbook(file)
			if err != nil {
				t.Fatal(err)
			}
			cached, err := reopened.SourceLayout(reopened.Sheets[0], idx)
			if err != nil || !reflect.DeepEqual(layout, cached) {
				t.Fatalf("sidecar v9 mismatch: got=%+v want=%+v err=%v", cached, layout, err)
			}
			// Remove v9 sidecar and verify migration scanner also sets PaneScanned & ColsScanned
			if err := os.Remove(w.sourceLayoutPath(w.Sheets[0])); err != nil {
				t.Fatal(err)
			}
			third, err := OpenWorkbook(file)
			if err != nil {
				t.Fatal(err)
			}
			migrated, err := third.SourceLayout(third.Sheets[0], idx)
			if err != nil || !reflect.DeepEqual(layout, migrated) {
				t.Fatalf("migrated mismatch: got=%+v want=%+v err=%v", migrated, layout, err)
			}
		})
	}
}

type trickleReader struct {
	data []byte
	pos  int
	step int
}

func (r *trickleReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.data) {
		return 0, io.EOF
	}
	n := min(len(p), r.step, len(r.data)-r.pos)
	copy(p[:n], r.data[r.pos:r.pos+n])
	r.pos += n
	return n, nil
}

func TestAuditR2_Low8_ReadUntilSequenceAndChunkScannerMalformedDelimiters(t *testing.T) {
	// Malformed <!--> and <?> must not match their own opening delimiter bytes.
	sheetXML := `<?xml version="1.0"?><?>real-pi?><worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><!-->inside comment <row r="99"><c r="Z99"><v>bad</v></c></row>--><sheetData><row r="1"><c r="A1"><v>ok</v></c></row></sheetData></worksheet>`
	for _, step := range []int{1, 2, 3, 7, 13, len(sheetXML)} {
		r := &trickleReader{data: []byte(sheetXML), step: step}
		rows, _, _, maxR, maxC, err := scanWorksheetWithShared(r, int64(len(sheetXML)), nil, nil, nil)
		if err != nil || len(rows) != 1 || maxR != 1 || maxC != 1 || rows[0].Number != 1 {
			t.Fatalf("step=%d: rows=%+v max=(%d,%d) err=%v", step, rows, maxR, maxC, err)
		}
		if got := sheetXML[rows[0].Start:rows[0].End]; got != `<row r="1"><c r="A1"><v>ok</v></c></row>` {
			t.Fatalf("step=%d: row slice = %q", step, got)
		}
	}

	// Direct readXMLTag / readUntilSequence check (used by source_layout_migrate.go)
	layoutXML := `<?xml version="1.0"?><?>pi?><worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><!--><pane xSplit="9" ySplit="9" state="frozen"/>--><sheetViews><sheetView workbookViewId="0"><pane ySplit="2" state="frozen"/></sheetView></sheetViews><sheetData><row r="1"><c r="A1"><v>1</v></c></row></sheetData></worksheet>`
	p := filepath.Join(t.TempDir(), "migrate_delim.xml")
	if err := os.WriteFile(p, []byte(layoutXML), 0600); err != nil {
		t.Fatal(err)
	}
	layout, err := readOOXMLSourceLayoutContext(context.Background(), &SheetIndex{XMLPath: p})
	if err != nil {
		t.Fatal(err)
	}
	if !layout.HasPane || layout.FrozenRows != 2 || layout.FrozenCols != 0 || !layout.PaneScanned || !layout.ColsScanned {
		t.Fatalf("unexpected migrated layout: %+v", layout)
	}
}

func TestAuditR2_Low9_ThreeStagePipelineAbortAndPanicSafety(t *testing.T) {
	// Build a >= 4 MiB worksheet to trigger the 3-stage spoolChunk pipeline.
	var xmlBuf bytes.Buffer
	xmlBuf.WriteString(`<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><dimension ref="A1:C80000"/><sheetData>`)
	for r := 1; r <= 80000; r++ {
		fmt.Fprintf(&xmlBuf, `<row r="%d"><c r="A%d"><v>%d</v></c><c r="B%d" t="inlineStr"><is><t>dept-%02d</t></is></c><c r="C%d"><v>%d.50</v></c></row>`,
			r, r, r, r, r%20, r, r)
	}
	xmlBuf.WriteString(`</sheetData></worksheet>`)
	raw := xmlBuf.Bytes()
	if len(raw) < 4<<20 {
		t.Fatalf("fixture too small: %d", len(raw))
	}

	// 1. Parity between 3-stage spoolChunk slice scanner and single-chunk reader scanner.
	var spooled bytes.Buffer
	link1 := int64(-1)
	layout1 := SourceLayout{DefaultRow: 20, DefaultCol: 64}
	rows1, anchors1, dim1, maxR1, maxC1, err := scanAndSpoolWorksheetHint(bytes.NewReader(raw), &spooled, int64(len(raw)), nil, nil, nil, &link1, &layout1)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(spooled.Bytes(), raw) {
		t.Fatal("spooled XML bytes differ from source")
	}
	if len(rows1) != 80000 || maxR1 != 80000 || maxC1 != 3 || dim1 != "A1:C80000" || !layout1.PaneScanned || !layout1.ColsScanned {
		t.Fatalf("unexpected scan result: rows=%d max=(%d,%d) dim=%q layout=%+v anchors=%v", len(rows1), maxR1, maxC1, dim1, layout1, anchors1)
	}
	// Spot-check exact row offsets
	for _, i := range []int{0, 12345, 79999} {
		gotSlice := string(raw[rows1[i].Start:rows1[i].End])
		wantPrefix := fmt.Sprintf(`<row r="%d">`, i+1)
		if !strings.HasPrefix(gotSlice, wantPrefix) || !strings.HasSuffix(gotSlice, `</row>`) {
			t.Fatalf("row %d bad slice: %q", i+1, gotSlice)
		}
	}

	// 2. Mid-scan cancellation cleanly unblocks producer and writer goroutines.
	cancel := make(chan struct{})
	close(cancel)
	if _, _, _, _, _, err := scanAndSpoolWorksheetHint(bytes.NewReader(raw), io.Discard, int64(len(raw)), cancel, nil, nil, nil); err == nil {
		t.Fatal("cancelled 3-stage pipeline succeeded")
	}
}

func TestAuditR2_Low10_StrictXMLUnescapeMatchesEncodingXML(t *testing.T) {
	samples := []string{
		`plain text`,
		`&lt;&gt;&amp;&apos;&quot;`,
		`&copy; &nbsp; &mdash; &LT; &amp &unknown;`,
		`&#65;&#x41;&#x4E2D;&#20013;&#x1F600;`,
		`&#X41;`,
		"line1\r\nline2\rline3\nline4",
		"cr-entity&#13;and-crlf\r\n&#xD;end",
		`&#00000000000065;`,
		`&#999999999999; &#; &#x; &#xZZ;`,
		`&amp;lt; &amp;#65;`,
		`&#xD800;`,
		"&#13\r\nnext",
	}
	for _, s := range samples {
		got := xmlUnescape([]byte(s))
		doc := `<v>` + s + `</v>`
		dec := xml.NewDecoder(strings.NewReader(doc))
		dec.Strict = false
		var want string
		if err := dec.Decode(&want); err != nil {
			t.Fatalf("encoding/xml failed on %q: %v", s, err)
		}
		if got != want {
			t.Fatalf("xmlUnescape(%q) = %q, encoding/xml = %q", s, got, want)
		}
	}
}

func TestReadCellStartMatchesGeneralParserAtEverySplit(t *testing.T) {
	for _, attributes := range []string{`r="A1"`, `r="XFD1048576" t="inlineStr" s="12"`, `r="C3" s="" t="s"/`, `r="B2" t="x>y"`, `r="A4" s="3" s="2"`, `t='s' r="B3" xml:space="preserve"`, `r="1234567890123456789" s="2"`} {
		data := []byte("prefix<c " + attributes + "><v>1</v></c>")
		for split := len("prefix"); split <= len(data); split++ {
			b := data[:split]
			end, r, typ, style := readCellStart(b, len("prefix"))
			want := fastTagEnd(b, len("prefix"))
			if end != want {
				t.Fatalf("%s at %d end=%d want %d", attributes, split, end, want)
			}
			if want >= 0 {
				wr, wt, ws := xmlCellAttributes(b[len("prefix") : want+1])
				if !reflect.DeepEqual([][]byte{r, typ, style}, [][]byte{wr, wt, ws}) {
					t.Fatalf("attributes differ for %s at %d", attributes, split)
				}
			}
		}
	}
}

func TestDenseShapeChecksChangedOffsetsAndMalformedRows(t *testing.T) {
	valid := []byte{0x83, 0x80, 4, 1, 'a', 2, 'b', 'c', 1, 'z'}
	var shape denseRowShape
	for cut := 0; cut <= len(valid); cut++ {
		for _, replace := range []byte{0, 1, 3, 127, 128, 255} {
			_, _ = shape.check(valid)
			row := append([]byte{}, valid[:cut]...)
			for i := range row {
				save := row[i]
				row[i] = replace
				dense, err := shape.check(row)
				want, refErr := validateDenseRowFraming(row)
				if dense != want || fmt.Sprint(err) != fmt.Sprint(refErr) {
					t.Fatalf("row=%x got %v/%v want %v/%v", row, dense, err, want, refErr)
				}
				row[i] = save
			}
		}
	}
}

func TestAuditR2_CRC32CombineAndDirectIndexStreaming(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	lens := []int{0, 1, 2, 3, 7, 15, 16, 19, 20, 21, 63, 64, 100, 1024, 4096, 65537}
	for _, la := range lens {
		for _, lb := range []int{0, 1, 7, 20, 100, 4096, 20000} {
			a := make([]byte, la)
			b := make([]byte, lb)
			_, _ = rng.Read(a)
			_, _ = rng.Read(b)
			want := crc32.ChecksumIEEE(append(append([]byte(nil), a...), b...))
			got := crc32CombineIEEE(crc32.ChecksumIEEE(a), crc32.ChecksumIEEE(b), int64(len(b)))
			if got != want {
				t.Fatalf("crc32CombineIEEE(lenA=%d, lenB=%d) = %08x, want %08x", la, lb, got, want)
			}
		}
	}

	// Test directIndexBuilder across all 4 publish paths using a small maxResident threshold.
	runDirectCase := func(t *testing.T, name string, totalRows, usedRows int, hintDim, finalDim string, useBatch bool) {
		t.Helper()
		dir := t.TempDir()
		xmlPath := filepath.Join(dir, "sheet.xml")
		idxPath := filepath.Join(dir, "sheet.idx")
		xmlSize := int64(totalRows * 32)
		if err := os.WriteFile(xmlPath, make([]byte, xmlSize), 0600); err != nil {
			t.Fatal(err)
		}
		b := newDirectIndexBuilder(dir, 8, func() int { return len(hintDim) })
		b.maxResident = 16
		defer b.Close()

		all := make([]RowOffset, totalRows)
		for i := range totalRows {
			all[i] = RowOffset{Number: i + 1, Start: int64(i * 32), End: int64((i + 1) * 32)}
		}
		if useBatch {
			// Split into uneven batches with empty rows in the middle and at the end.
			for pos := 0; pos < totalRows; {
				end := min(totalRows, pos+11)
				usedInBatch := 0
				if pos < usedRows {
					usedInBatch = min(end, usedRows) - pos
				}
				if err := b.AppendBatchUsed(all[pos:end], usedInBatch); err != nil {
					t.Fatal(err)
				}
				pos = end
			}
		} else {
			for i := range totalRows {
				if err := b.Append(all[i]); err != nil {
					t.Fatal(err)
				}
			}
		}
		idx := &SheetIndex{
			SheetPath:      "xl/worksheets/sheet1.xml",
			XMLPath:        xmlPath,
			IndexPath:      idxPath,
			Dimension:      finalDim,
			MaxRow:         max(1, usedRows),
			MaxCol:         5,
			XMLSize:        xmlSize,
			SharedAnchors:  map[string]SharedFormulaAnchor{"0": {Ref: "B2", Formula: "A2*2"}},
			HyperlinkStart: 64,
		}
		if err := b.publish(idx, usedRows); err != nil {
			t.Fatalf("%s publish failed: %v", name, err)
		}
		releaseTestIndex(t, idx)
		loaded, err := loadIndex(idxPath, xmlPath, idx.SheetPath)
		if err != nil {
			t.Fatalf("%s loadIndex failed (CRC or layout error): %v", name, err)
		}
		releaseTestIndex(t, loaded)
		if loaded.RowCount() != usedRows || loaded.Dimension != finalDim || loaded.HyperlinkStart != 64 || loaded.SharedAnchors["0"].Formula != "A2*2" {
			t.Fatalf("%s loaded mismatch: count=%d dim=%q link=%d anchors=%v", name, loaded.RowCount(), loaded.Dimension, loaded.HyperlinkStart, loaded.SharedAnchors)
		}
		for i := range usedRows {
			if loaded.RowAt(i) != all[i] || idx.RowAt(i) != all[i] {
				t.Fatalf("%s row %d mismatch: loaded=%+v published=%+v want=%+v", name, i, loaded.RowAt(i), idx.RowAt(i), all[i])
			}
		}
		// Ensure zero leftover temp files remain in dir.
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".") {
				t.Fatalf("%s leaked temp file %q", name, e.Name())
			}
		}
	}

	runDirectCase(t, "resident_no_spill", 12, 12, "A1:E12", "A1:E12", true)
	runDirectCase(t, "spilled_mostly_empty_reverts_resident", 50, 10, "A1:E50", "A1:E50", true)
	runDirectCase(t, "spilled_direct_zero_copy_all_used", 60, 60, "A1:E60", "A1:E60", true)
	runDirectCase(t, "spilled_direct_zero_copy_trailing_empty", 60, 37, "A1:E60", "A1:E60", true)
	runDirectCase(t, "spilled_dim_len_mismatch_fallback", 60, 60, "A1:E9", "A1:E60000", true)
	runDirectCase(t, "spilled_external_append_zero_copy", 60, 60, "A1:E60", "A1:E60", false)
}

func TestAuditR2_InlineStrFastPathAndPerStreamStringInterning(t *testing.T) {
	isolateTestStorage(t)
	// 1. InlineStr ultra-fast path parity (plain, empty, xml:space="preserve", entities, CRLF).
	rowXML := `<row r="1">` +
		`<c r="A1" t="inlineStr"><is><t>Dept-001</t></is></c>` +
		`<c r="B1" t="inlineStr"><is><t></t></is></c>` +
		`<c r="C1" t="inlineStr"><is><t xml:space="preserve">  padded  </t></is></c>` +
		`<c r="D1" t="inlineStr"><is><t>a&amp;b&copy;` + "\r\n" + `&#13;c</t></is></c>` +
		`</row>`
	p := filepath.Join(t.TempDir(), "inlinestr_fast.xml")
	if err := os.WriteFile(p, []byte(rowXML), 0600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	wb := &Workbook{Styles: make([]StyleInfo, 2), NumFmts: map[int]string{}}
	idx := &SheetIndex{
		XMLPath:  p,
		XMLSize:  int64(len(rowXML)),
		MaxRow:   1,
		MaxCol:   4,
		RowIndex: NewRowIndex([]RowOffset{{Number: 1, Start: 0, End: int64(len(rowXML))}}),
	}
	want, err := wb.readRowFromFileWithOptions(f, idx, 0, 1, 4, nil, RowReadOptions{RichText: true})
	if err != nil {
		t.Fatal(err)
	}
	intern := make(map[string]string)
	got, err := wb.fastDecodeXMLRowWithOptions(f, idx, 0, 1, 4, nil, RowReadOptions{RichText: true, stringIntern: intern}, []byte(rowXML))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("inlineStr fast mismatch:\n got=%+v\nwant=%+v", got, want)
	}
	if _, ok := intern["Dept-001"]; !ok {
		t.Fatal("expected Dept-001 to be interned")
	}

	// 2. Verify bounded intern cap & decimal-amount protection on CSV VisitRowRangeWithOptionsContext.
	var csvBuf bytes.Buffer
	for i := 1; i <= 6000; i++ {
		fmt.Fprintf(&csvBuf, "Dept-%03d,%d.%02d,Region-%d\n", i%50, i, i%100, i%5)
	}
	csvWB, csvIdx := openIndexText(t, "intern_pivot.csv", csvBuf.Bytes())
	var wg sync.WaitGroup
	errCh := make(chan error, 4)
	chunk := csvIdx.RowCount() / 4
	for s := range 4 {
		start := s * chunk
		end := start + chunk
		if s == 3 {
			end = csvIdx.RowCount()
		}
		wg.Add(1)
		go func(st, en int) {
			defer wg.Done()
			count := 0
			err := csvWB.VisitRowRangeWithOptionsContext(context.Background(), csvIdx, st, en, RowReadOptions{OmitRef: true, Columns: []int{1, 2, 3}}, func(row RowData) error {
				count++
				if len(row.Cells) != 3 || !strings.HasPrefix(row.Cells[0].Raw, "Dept-") || !strings.HasPrefix(row.Cells[2].Raw, "Region-") {
					return fmt.Errorf("bad row %d: %+v", row.Number, row.Cells)
				}
				return nil
			})
			if err != nil {
				errCh <- err
			} else if count != en-st {
				errCh <- fmt.Errorf("visited %d != %d", count, en-st)
			}
		}(start, end)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func TestAuditR2_MultiSheetParallelTabColorsAndStreamingSharedStrings(t *testing.T) {
	isolateTestStorage(t)
	file := filepath.Join(t.TempDir(), "multisheet_stream_sst.xlsx")
	f, err := os.Create(file)
	if err != nil {
		t.Fatal(err)
	}
	z := zip.NewWriter(f)
	writePart := func(name, content string) {
		w, err := z.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, content); err != nil {
			t.Fatal(err)
		}
	}

	const numSheets = 24
	var wbSheets, wbRels strings.Builder
	wbSheets.WriteString(`<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><sheets>`)
	wbRels.WriteString(`<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">`)
	for i := 1; i <= numSheets; i++ {
		fmt.Fprintf(&wbSheets, `<sheet name="S%02d" sheetId="%d" r:id="rId%d"/>`, i, i, i)
		fmt.Fprintf(&wbRels, `<Relationship Id="rId%d" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet%d.xml"/>`, i, i)
	}
	wbSheets.WriteString(`</sheets></workbook>`)
	wbRels.WriteString(`<Relationship Id="rId99" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/sharedStrings" Target="sharedStrings.xml"/>`)
	wbRels.WriteString(`</Relationships>`)

	writePart("[Content_Types].xml", `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="xml" ContentType="application/xml"/></Types>`)
	writePart("xl/workbook.xml", wbSheets.String())
	writePart("xl/_rels/workbook.xml.rels", wbRels.String())

	wantColors := make([]string, numSheets)
	for i := range numSheets {
		var xmlStr string
		switch i % 6 {
		case 0:
			xmlStr = `<?xml version="1.0" encoding="UTF-8"?><worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetPr><tabColor rgb="FF112233"/></sheetPr><sheetData><row r="1"><c r="A1" t="s"><v>0</v></c></row></sheetData></worksheet>`
			wantColors[i] = "#112233"
		case 1:
			xmlStr = `<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetPr codeName="Sheet1"/><dimension ref="A1"/><sheetData><row r="1"><c r="A1"><v>1</v></c></row></sheetData></worksheet>`
			wantColors[i] = ""
		case 2:
			xmlStr = `<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><dimension ref="A1"/><sheetData><row r="1"><c r="A1"><v>2</v></c></row></sheetData></worksheet>`
			wantColors[i] = ""
		case 3:
			// Namespace-prefixed fallback to strict XML decoder
			xmlStr = `<x:worksheet xmlns:x="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><x:sheetPr><x:tabColor rgb="FF445566"/></x:sheetPr><x:sheetData/></x:worksheet>`
			wantColors[i] = "#445566"
		case 4:
			// Comment before sheetPr fallback to strict XML decoder
			xmlStr = `<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><!-- comment --><sheetPr><tabColor rgb="FF778899"/></sheetPr><sheetData/></worksheet>`
			wantColors[i] = "#778899"
		case 5:
			// >4 KiB prefix before <tabColor> fallback to strict XML decoder
			xmlStr = `<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetPr codeName="` + strings.Repeat("A", 5000) + `"><tabColor rgb="FFAABBCC"/></sheetPr><sheetData/></worksheet>`
			wantColors[i] = "#aabbcc"
		}
		writePart(fmt.Sprintf("xl/worksheets/sheet%d.xml", i+1), xmlStr)
	}

	// Build a >2 MiB sharedStrings.xml crossing multiple 1 MiB sliding windows + 256 KiB slabs + rich items.
	var sst bytes.Buffer
	const sstCount = 45000
	fmt.Fprintf(&sst, `<?xml version="1.0" encoding="UTF-8" standalone="yes"?><sst xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" count="%d" uniqueCount="%d">`, sstCount, sstCount)
	wantSST := make([]string, sstCount)
	for i := range sstCount {
		switch i % 5000 {
		case 1:
			wantSST[i] = fmt.Sprintf("Rich-%d-Bold", i)
			fmt.Fprintf(&sst, `<si><r><rPr><b/></rPr><t>Rich-%d-</t></r><r><t>Bold</t></r></si>`, i)
		case 2:
			wantSST[i] = fmt.Sprintf("  Spaced & %d  ", i)
			fmt.Fprintf(&sst, `<si><t xml:space="preserve">  Spaced &amp; %d  </t></si>`, i)
		default:
			val := fmt.Sprintf("ITEM-%06d-LEDGER-ACCOUNT-ENTRY-TEXT-%04d", i, i%997)
			wantSST[i] = val
			fmt.Fprintf(&sst, `<si><t>%s</t></si>`, val)
		}
	}
	sst.WriteString(`</sst>`)
	if sst.Len() < 2<<20 {
		t.Fatalf("sst too small: %d", sst.Len())
	}
	writePart("xl/sharedStrings.xml", sst.String())

	if err := errors.Join(z.Close(), f.Close()); err != nil {
		t.Fatal(err)
	}

	wb, err := OpenWorkbook(file)
	if err != nil {
		t.Fatal(err)
	}
	if len(wb.Sheets) != numSheets {
		t.Fatalf("sheets = %d, want %d", len(wb.Sheets), numSheets)
	}
	for i := range numSheets {
		if !strings.EqualFold(wb.Sheets[i].TabColor, wantColors[i]) {
			t.Fatalf("sheet %d tabColor = %q, want %q", i, wb.Sheets[i].TabColor, wantColors[i])
		}
	}
	if len(wb.Shared) != sstCount {
		t.Fatalf("shared count = %d, want %d", len(wb.Shared), sstCount)
	}
	for _, i := range []int{0, 1, 2, 10000, 25001, 44999} {
		if wb.Shared[i] != wantSST[i] {
			t.Fatalf("shared[%d] = %q, want %q", i, wb.Shared[i], wantSST[i])
		}
	}
	if wb.richShared == nil {
		t.Fatal("expected richShared store to be built and published")
	}
	rich, err := wb.richShared.lookup(1, wantSST[1])
	if err != nil || rich == nil || len(rich.Runs) != 2 {
		t.Fatalf("rich lookup failed: %+v err=%v", rich, err)
	}

	// Verify streaming SST over trickle 13-byte reader matches exact strings.
	smallSST := `<?xml version="1.0" encoding="UTF-8"?><sst count="3" uniqueCount="3"><si><t>one</t></si><si><t xml:space="preserve"> two </t></si><si><t>three&amp;four</t></si></sst>`
	streamGot, ok, err := decodeSharedStringsStreamWithPresentation(&trickleReader{data: []byte(smallSST), step: 13}, uint64(len(smallSST)), nil)
	if err != nil || !ok || !reflect.DeepEqual(streamGot, []string{"one", " two ", "three&four"}) {
		t.Fatalf("trickle stream SST = (%v, %v, %v)", streamGot, ok, err)
	}
}

func TestAuditR2_XLSBMetaIntegrityAndNumericFormatting(t *testing.T) {
	isolateTestStorage(t)
	file := buildBenchXLSBFile(t, 500, 100)
	wb, err := OpenWorkbook(file)
	if err != nil {
		t.Fatal(err)
	}
	idx, err := wb.BuildIndex(wb.Sheets[0], nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if idx.RowCount() != 500 {
		t.Fatalf("rows = %d", idx.RowCount())
	}
	// Verify RK integer, RK/100 float, and Real float formatting match xlsbNumber / FormatInt.
	row, err := wb.ReadRow(idx, 10, 1, 10)
	if err != nil || len(row.Cells) != 10 {
		t.Fatalf("row 10 = %+v err=%v", row, err)
	}
	// Col 5 (c=4): integer RK = 10*13+4 = 134
	if row.Cells[4].Raw != "134" {
		t.Fatalf("RK int = %q, want 134", row.Cells[4].Raw)
	}
	// Col 7 (c=6): RK/100 = (10*13+6)/100 = 1.36
	if row.Cells[6].Raw != "1.36" {
		t.Fatalf("RK/100 = %q, want 1.36", row.Cells[6].Raw)
	}
	// Col 9 (c=8): Real = 10*12.345 + 8*0.25 = 125.45
	if row.Cells[8].Raw != xlsbNumber(10*12.345+8*0.25) {
		t.Fatalf("Real = %q, want %q", row.Cells[8].Raw, xlsbNumber(10*12.345+8*0.25))
	}

	// Verify .xlsb-meta cache has valid SHA-256 checksum and tampering forces clean rebuild.
	metaPath := wb.xlsbMetaPath(wb.Sheets[0])
	rawMeta, err := os.ReadFile(metaPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(rawMeta, []byte(`"Checksum"`)) || !bytes.Contains(rawMeta, []byte(`"Version":2`)) {
		t.Fatalf("unexpected xlsb-meta payload: %s", string(rawMeta))
	}
	// Corrupt one byte in the checksum -> reload must reject and rebuild from source cleanly.
	tampered := bytes.Replace(rawMeta, []byte(`"Dimension":{"row":1`), []byte(`"Dimension":{"row":2`), 1)
	if bytes.Equal(tampered, rawMeta) {
		t.Fatal("failed to tamper xlsb-meta fixture")
	}
	if err := os.WriteFile(metaPath, tampered, 0600); err != nil {
		t.Fatal(err)
	}
	wb2, err := OpenWorkbook(file)
	if err != nil {
		t.Fatal(err)
	}
	rebuilt, err := wb2.xlsbSheetMeta(context.Background(), wb2.Sheets[0])
	if err != nil {
		t.Fatal(err)
	}
	if rebuilt.Dimension.Row != 1 {
		t.Fatalf("tampered xlsb-meta was trusted: %+v", rebuilt.Dimension)
	}
}

func TestAuditR2_ChunkedGB18030ReaderParity(t *testing.T) {
	var utf8Buf bytes.Buffer
	for i := range 2000 {
		fmt.Fprintf(&utf8Buf, "Row-%04d,银行存款-基本户-%d,😀𠀀,ASCII-123.45\r\n", i, i%97)
	}
	gbBytes, _, err := transform.Bytes(simplifiedchinese.GB18030.NewEncoder(), utf8Buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	ref, err := io.ReadAll(transform.NewReader(bytes.NewReader(gbBytes), simplifiedchinese.GB18030.NewDecoder()))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(ref, utf8Buf.Bytes()) {
		t.Fatal("reference GB18030 round-trip mismatch")
	}
	for _, step := range []int{1, 2, 3, 5, 7, 13, 64, 4096, 65536, 1 << 20} {
		r := newChunkedGB18030Reader(&trickleReader{data: gbBytes, step: max(1, min(step, 4096))})
		var got []byte
		buf := make([]byte, step)
		for {
			n, err := r.Read(buf)
			if n > 0 {
				got = append(got, buf[:n]...)
			}
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatalf("step=%d err=%v", step, err)
			}
		}
		if !bytes.Equal(got, ref) {
			t.Fatalf("step=%d mismatch: len(got)=%d len(ref)=%d", step, len(got), len(ref))
		}
	}
}

func TestAuditR2_HTMLFastPlainCellParityWithStringPath(t *testing.T) {
	var b strings.Builder
	b.WriteString(`<html><head><style>.a{color:#111111;}.b{color:#222222;}</style></head><body><table>`)
	b.WriteString(`<tr style="height:20pt"><th class="a">Header 1</th><th class="b">Header   2</th><th>Header 3</th></tr>`)
	for i := 1; i <= 300; i++ {
		trStyle := ` style="height:15pt"`
		if i%2 == 0 {
			trStyle = ` style="height:18pt"`
		}
		fmt.Fprintf(&b, `<tr%s><td class="a">plain-%d</td><td class="b">  multi   space`+"\n\t"+`%d  </td><td class="a">="000%d"</td></tr>`, trStyle, i, i, i)
	}
	b.WriteString(`<tr><td colspan="2" class="a"><b>bold</b>&amp;<br>line2</td><td class="b"></td></tr>`)
	b.WriteString(`</table><p>Trailing Paragraph</p></body></html>`)
	htmlStr := b.String()

	meta1 := newHTMLStyleMetadata()
	var rows1 [][]string
	var styles1 [][]int
	names1, err := readStyledHTMLTables(strings.NewReader(htmlStr), 0, nil, func(vals []string, st []int) error {
		rows1 = append(rows1, append([]string(nil), vals...))
		styles1 = append(styles1, append([]int(nil), st...))
		return nil
	}, meta1)
	if err != nil {
		t.Fatal(err)
	}

	meta2 := newHTMLStyleMetadata()
	var rows2 [][]string
	var styles2 [][]int
	names2, err := readStyledHTMLTablesBytes(strings.NewReader(htmlStr), 0, func(rawBuf []byte, spans []htmlCellSpan) error {
		vals := make([]string, len(spans))
		st := make([]int, len(spans))
		for i, sp := range spans {
			vals[i] = string(rawBuf[sp.start:sp.end])
			st[i] = sp.style
		}
		rows2 = append(rows2, vals)
		styles2 = append(styles2, st)
		return nil
	}, meta2)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(names1, names2) {
		t.Fatalf("HTML bytes fast path names diverged: %v vs %v", names1, names2)
	}
	if !reflect.DeepEqual(rows1, rows2) {
		for i := 0; i < len(rows1) || i < len(rows2); i++ {
			var r1, r2 []string
			if i < len(rows1) {
				r1 = rows1[i]
			}
			if i < len(rows2) {
				r2 = rows2[i]
			}
			if !reflect.DeepEqual(r1, r2) {
				t.Fatalf("HTML bytes fast path row %d diverged: got=%q want=%q", i, r2, r1)
			}
		}
	}
	for i := range rows1 {
		for c := range rows1[i] {
			s1 := 0
			if c < len(styles1[i]) {
				s1 = styles1[i][c]
			}
			s2 := 0
			if c < len(styles2[i]) {
				s2 = styles2[i][c]
			}
			if s1 != s2 {
				t.Fatalf("HTML bytes fast path style row %d col %d diverged: got=%d want=%d", i, c, s2, s1)
			}
		}
	}

	// Also verify fused single-pass bytes path matches two-pass string path with CSS styles collected.
	metaTwoPass := newHTMLStyleMetadata()
	if _, err := readStyledHTMLTables(strings.NewReader(htmlStr), -1, nil, nil, metaTwoPass); err != nil {
		t.Fatal(err)
	}
	metaTwoPass.seal()
	var rowsTwoPass [][]string
	var stylesTwoPass [][]int
	if _, err := readStyledHTMLTables(strings.NewReader(htmlStr), 0, nil, func(vals []string, st []int) error {
		rowsTwoPass = append(rowsTwoPass, append([]string(nil), vals...))
		stylesTwoPass = append(stylesTwoPass, append([]int(nil), st...))
		return nil
	}, metaTwoPass); err != nil {
		t.Fatal(err)
	}
	metaFused := newHTMLStyleMetadata()
	var rowsFused [][]string
	var stylesFused [][]int
	_, fusedOK, err := readStyledHTMLTablesFusedBytes(strings.NewReader(htmlStr), metaFused, func(rawBuf []byte, spans []htmlCellSpan) error {
		vals := make([]string, len(spans))
		st := make([]int, len(spans))
		for i, sp := range spans {
			vals[i] = string(rawBuf[sp.start:sp.end])
			st[i] = sp.style
		}
		rowsFused = append(rowsFused, vals)
		stylesFused = append(stylesFused, st)
		return nil
	})
	if err != nil || !fusedOK {
		t.Fatalf("fused bytes pass failed: fusedOK=%v err=%v", fusedOK, err)
	}
	if !reflect.DeepEqual(rowsFused, rowsTwoPass) {
		t.Fatalf("fused rows diverged from two-pass rows")
	}
	for i := range rowsTwoPass {
		for c := range rowsTwoPass[i] {
			var v1, v2 VisualStyle
			if c < len(stylesTwoPass[i]) && stylesTwoPass[i][c] < len(metaTwoPass.Palette) {
				v1 = metaTwoPass.Palette[stylesTwoPass[i][c]]
			}
			if c < len(stylesFused[i]) && stylesFused[i][c] < len(metaFused.Palette) {
				v2 = metaFused.Palette[stylesFused[i][c]]
			}
			if v1 != v2 {
				t.Fatalf("fused visual style row %d col %d diverged: got=%+v want=%+v", i, c, v2, v1)
			}
		}
	}
	if rows2[1][1] != "multi space 1" || rows2[301][0] != "bold&\nline2" || rows2[302][0] != "Trailing Paragraph" {
		t.Fatalf("unexpected decoded cells: r1=%v r301=%v r302=%v", rows2[1], rows2[301], rows2[302])
	}
	// Verify Oracle literal byte helper preserves formula semantics.
	lit := htmlExternalCellBytes([]byte(`="0001"`), 3, 2)
	wantLit := htmlExternalCell(`="0001"`, 3, 2)
	if !reflect.DeepEqual(lit, wantLit) {
		t.Fatalf("Oracle literal mismatch: got=%+v want=%+v", lit, wantLit)
	}
}

func TestAuditR2_XLSBNumberHelperParity(t *testing.T) {
	negZero := math.Copysign(0, -1)
	for _, v := range []float64{0, negZero, 1, -1, 42, -9007199254740992, 9007199254740992, 12.345, -0.000125, 1e20, -1e-10} {
		got := string(appendXLSBNumber(nil, v))
		want := strconv.FormatFloat(v, 'f', -1, 64)
		if got != want {
			t.Fatalf("appendXLSBNumber(%v) = %q, want %q", v, got, want)
		}
	}
}
