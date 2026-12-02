package editfile

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"excellens/internal/editdoc"
	"excellens/internal/workbook"
)

func TestStreamingScannerFallbackAndAdversarialXML(t *testing.T) {
	isolateEditFileStorage(t)

	// 1. Adversarial invalid XML inside <sheetData> (after normal turbo-path rows).
	prefixRows := `<row r="1"><c r="A1" s="1"><v>10</v></c></row><row r="2"><c r="A2" t="s"><v>0</v></c></row>`
	invalidCases := []struct {
		name string
		row3 string
	}{
		{"duplicate row attr", `<row r="3" r="3"><c r="A3"><v>1</v></c></row>`},
		{"duplicate cell attr", `<row r="3"><c r="A3" s="1" s="1"><v>1</v></c></row>`},
		{"unknown cell attr", `<row r="3"><c r="A3" foo="1"><v>1</v></c></row>`},
		{"lowercase cell ref", `<row r="3"><c r="a3"><v>1</v></c></row>`},
		{"leading zero cell ref", `<row r="3"><c r="A03"><v>1</v></c></row>`},
		{"dollar cell ref", `<row r="3"><c r="$A$3"><v>1</v></c></row>`},
		{"out of order cols", `<row r="3"><c r="B3"><v>1</v></c><c r="A3"><v>2</v></c></row>`},
		{"out of order rows", `<row r="2"><c r="A2"><v>1</v></c></row>`},
		{"pi in sheetData", `<?custom pi?><row r="3"><c r="A3"><v>1</v></c></row>`},
		{"directive in sheetData", `<!DOCTYPE bad><row r="3"><c r="A3"><v>1</v></c></row>`},
		{"extLst inside cell", `<row r="3"><c r="A3"><v>1</v><extLst/></c></row>`},
		{"rPh inside inlineStr", `<row r="3"><c r="A3" t="inlineStr"><is><t>hi</t><rPh sb="0" eb="1"><t>x</t></rPh></is></c></row>`},
		{"unknown entity in v", `<row r="3"><c r="A3"><v>&bogus;</v></c></row>`},
		{"invalid number in v", `<row r="3"><c r="A3"><v>12..34</v></c></row>`},
		{"out of range sst index", `<row r="3"><c r="A3" t="s"><v>99</v></c></row>`},
		{"bad bool value", `<row r="3"><c r="A3" t="b"><v>2</v></c></row>`},
		{"mismatched end tag", `<row r="3"><c r="A3"><v>1</c></v></row>`},
		{"non-whitespace charData in row", `<row r="3">stray<c r="A3"><v>1</v></c></row>`},
		{"xmlns non-main in sheetData", `<row r="3" xmlns="urn:other"><c r="A3"><v>1</v></c></row>`},
		{"unquoted attr value", `<row r="3"><c r="A3" s=1><v>1</v></c></row>`},
		{"double dash inside comment", `<!-- bad -- comment --><row r="3"><c r="A3"><v>1</v></c></row>`},
		{"triple dash closing comment", `<!-- bad ---><row r="3"><c r="A3"><v>1</v></c></row>`},
		{"unclosed short comment", `<!---><row r="3"><c r="A3"><v>1</v></c></row>`},
		{"unescaped cdata end in inlineStr", `<row r="3"><c r="A3" t="inlineStr"><is><t>bad]]>text</t></is></c></row>`},
		{"unescaped cdata end after entity", `<row r="3"><c r="A3" t="inlineStr"><is><t>a&amp;b]]>c</t></is></c></row>`},
		{"unescaped cdata end in v", `<row r="3"><c r="A3"><v>1]]>2</v></c></row>`},
		{"control byte in turbo inlineStr", `<row r="3"><c r="A3" t="inlineStr"><is><t>bad` + "\x01" + `ctrl</t></is></c></row>`},
		{"invalid utf8 in turbo inlineStr", `<row r="3"><c r="A3" t="inlineStr"><is><t>bad` + "\xff" + `utf8</t></is></c></row>`},
	}
	for _, tc := range invalidCases {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			path := writeEditBook(t, func(parts map[string]string) {
				parts["xl/worksheets/sheet1.xml"] = `<worksheet xmlns="` + mainNS + `"><sheetData>` + prefixRows + tc.row3 + `</sheetData></worksheet>`
			})
			wb, err := workbook.OpenWorkbook(path)
			if err != nil {
				// Some malformed XML is already rejected by workbook.OpenWorkbook; that's also fine.
				return
			}
			defer wb.ClearIndexes()
			f, err := workbook.OpenEditSource(path)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			if _, _, err := InspectXLSX(t.Context(), f, wb); !errors.Is(err, ErrXLSX) {
				t.Fatalf("%s: expected ErrXLSX, got %v", tc.name, err)
			}
		})
	}

	// 2. Valid exotic constructs that trigger fallback seamlessly:
	//    CDATA, inline comments inside <v>, single quotes, CRLF, comment containing "</sheetData>",
	//    and xmlns:q redeclaration on a row!
	t.Run("valid_exotic_fallback_and_fastskip_comment", func(t *testing.T) {
		var rows strings.Builder
		rows.WriteString(`<row r="1"><c r="A1" s="1"><v>10</v></c></row>`)
		rows.WriteString(`<row r='2'><c r='A2'><v>12<!-- mid -->34</v></c><c r='B2' t='inlineStr'><is><t><![CDATA[a < b & c]]></t></is></c></row>`)
		rows.WriteString(`<q:row xmlns:q="` + mainNS + `" r="3"><q:c r="A3"><q:v><![CDATA[56.75]]></q:v></q:c><q:c r="B3" t="inlineStr"><q:is><q:t>line1` + "\r\n" + `line2&#xD;` + "\n" + `end</q:t></q:is></q:c></q:row>`)
		rows.WriteString(`<!-- fake </sheetData> inside comment -->`)
		rows.WriteString(`<row r="4"><c r="A4"><v>99</v></c></row>`)
		path := writeEditBook(t, func(parts map[string]string) {
			parts["xl/worksheets/sheet1.xml"] = `<worksheet xmlns="` + mainNS + `"><dimension ref="A1:D4"/><sheetData>` + rows.String() + `</sheetData><mergeCells count="1"><mergeCell ref="C1:D1"/></mergeCells></worksheet>`
		})
		wb, err := workbook.OpenWorkbook(path)
		if err != nil {
			t.Fatal(err)
		}
		defer wb.ClearIndexes()
		f, err := workbook.OpenEditSource(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		layout, proof, err := InspectXLSX(t.Context(), f, wb)
		if err != nil {
			t.Fatal(err)
		}
		a := func(r, c int) editdoc.Address { return editdoc.Address{Sheet: "数据", Row: r, Col: c} }
		got, err := ReadXLSXCells(t.Context(), f, layout, []editdoc.Address{a(1, 4), a(2, 1), a(2, 2), a(3, 1), a(3, 2)})
		if err != nil {
			t.Fatal(err)
		}
		if got[a(1, 4)].ReadOnly != lockMergedMember {
			t.Fatalf("fast-skip missed mergeCells after fake </sheetData> comment: %+v", got[a(1, 4)])
		}
		if got[a(2, 1)].Value.Raw != "1234" || got[a(2, 2)].Value.Raw != "a < b & c" || got[a(3, 1)].Value.Raw != "56.75" || got[a(3, 2)].Value.Raw != "line1\nline2\r\nend" {
			t.Fatalf("unexpected exotic values: %+v", got)
		}
		edits := map[editdoc.Address]editdoc.Value{
			a(2, 1):  {Style: "1"},
			a(10, 8): {Kind: "number", Raw: "42"},
		}
		out, err := os.Create(filepath.Join(t.TempDir(), "exotic.xlsx"))
		if err != nil {
			t.Fatal(err)
		}
		defer out.Close()
		res, err := WriteXLSX(t.Context(), out, f, layout, proof, edits, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := VerifyXLSX(t.Context(), out, res); err != nil {
			t.Fatal(err)
		}
	})

	// 3. Entity and UTF-8 straddling 256 KiB streaming buffer boundary.
	t.Run("entity_across_256k_boundary", func(t *testing.T) {
		var rows strings.Builder
		for r := 1; r <= 3000; r++ {
			fmt.Fprintf(&rows, `<row r="%d"><c r="A%d" t="inlineStr"><is><t>item-%05d &amp; 中文&#x20;ok</t></is></c><c r="B%d"><v>%d.5</v></c></row>`, r, r, r, r, r)
		}
		path := writeEditBook(t, func(parts map[string]string) {
			parts["xl/worksheets/sheet1.xml"] = `<worksheet xmlns="` + mainNS + `"><dimension ref="A1:B3000"/><sheetData>` + rows.String() + `</sheetData></worksheet>`
		})
		wb, err := workbook.OpenWorkbook(path)
		if err != nil {
			t.Fatal(err)
		}
		defer wb.ClearIndexes()
		f, err := workbook.OpenEditSource(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		layout, proof, err := InspectXLSX(t.Context(), f, wb)
		if err != nil {
			t.Fatal(err)
		}
		target := editdoc.Address{Sheet: "数据", Row: 2999, Col: 1}
		cells, err := ReadXLSXCells(t.Context(), f, layout, []editdoc.Address{target})
		if err != nil || cells[target].Value.Raw != "item-02999 & 中文 ok" {
			t.Fatalf("boundary entity mismatch: %+v %v", cells, err)
		}
		out, err := os.Create(filepath.Join(t.TempDir(), "boundary.xlsx"))
		if err != nil {
			t.Fatal(err)
		}
		defer out.Close()
		res, err := WriteXLSX(t.Context(), out, f, layout, proof, map[editdoc.Address]editdoc.Value{
			target: {Kind: "text", Raw: "updated & ok"},
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := VerifyXLSX(t.Context(), out, res); err != nil {
			t.Fatal(err)
		}
	})
}

func TestXLSXSheetArraysTrackingAndUpgradeGridLayoutSeal(t *testing.T) {
	isolateEditFileStorage(t)
	path := writeEditBook(t, func(parts map[string]string) {
		structuredFixture(parts)
		k := "xl/worksheets/sheet5.xml"
		parts[k] = strings.Replace(parts[k], "</sheetData>",
			`<row r="3"><c r="A3" s="1"><f t="array" ref="A3:B3">A1:B1</f><v>1</v></c><c r="B3"><v>2</v></c><c r="C3"><f t="array" ref="C3">1+1</f><v>2</v></c></row></sheetData>`, 1)
	})
	wb, err := workbook.OpenWorkbook(path)
	if err != nil {
		t.Fatal(err)
	}
	defer wb.ClearIndexes()
	f, err := workbook.OpenEditSource(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	layout, proof, err := InspectXLSX(t.Context(), f, wb)
	if err != nil {
		t.Fatal(err)
	}
	var editIdx int
	for i, s := range layout.Sheets {
		if s.Name == "Edit" {
			editIdx = i
		}
	}
	if layout.Sheets[editIdx].Arrays != 2 || !layout.ArraysReady {
		t.Fatalf("expected Arrays=2 and ArraysReady=true on Edit sheet, got %+v ready=%v", layout.Sheets[editIdx], layout.ArraysReady)
	}
	// Simulate legacy 1.23.0 layout missing ArraysReady, Arrays & seal.
	legacy := layout
	legacy.ArraysReady = false
	legacy.checkedSource = ""
	legacy.checkedLayout = [32]byte{}
	legacy.checkedTails = nil
	legacy.Sheets = append([]XLSXSheet(nil), layout.Sheets...)
	legacy.Sheets[editIdx].Arrays = 0

	// Legacy 1.23.0 layout works directly with ReadXLSXCells, NewCalculationBook, and WriteXLSX+VerifyXLSX.
	if cells, err := ReadXLSXCells(t.Context(), f, legacy, []editdoc.Address{{Sheet: "Edit", Row: 3, Col: 3}}); err != nil || cells[editdoc.Address{Sheet: "Edit", Row: 3, Col: 3}].Value.Raw != "=1+1" {
		t.Fatalf("ReadXLSXCells on legacy layout failed: %+v %v", cells, err)
	}
	if book, err := NewCalculationBook(t.Context(), f, legacy); err != nil || len(book.arrays) == 0 {
		t.Fatalf("NewCalculationBook on legacy layout failed: err=%v arrays=%d", err, len(book.arrays))
	}
	legacyOut, err := os.Create(filepath.Join(t.TempDir(), "legacy_array_edit.xlsx"))
	if err != nil {
		t.Fatal(err)
	}
	defer legacyOut.Close()
	legacyRes, err := WriteXLSX(t.Context(), legacyOut, f, legacy, proof, map[editdoc.Address]editdoc.Value{
		{Sheet: "Edit", Row: 3, Col: 3}: {Kind: "number", Raw: "5"},
	}, nil)
	if err != nil {
		t.Fatalf("WriteXLSX on legacy layout failed: %v", err)
	}
	if !legacyRes.Layout.ArraysReady || legacyRes.Layout.Sheets[editIdx].Arrays != 1 {
		t.Fatalf("legacy WriteXLSX did not upgrade ArraysReady/Arrays: ready=%v arrays=%d", legacyRes.Layout.ArraysReady, legacyRes.Layout.Sheets[editIdx].Arrays)
	}
	if err := VerifyXLSX(t.Context(), legacyOut, legacyRes); err != nil {
		t.Fatalf("VerifyXLSX on legacy output failed: %v", err)
	}

	// Upgrade via UpgradeGridLayout restores Arrays, ArraysReady, seal, and cached tails.
	upgraded, err := UpgradeGridLayout(t.Context(), f, legacy)
	if err != nil {
		t.Fatal(err)
	}
	if !upgraded.ArraysReady || upgraded.Sheets[editIdx].Arrays != 2 || upgraded.checkedSource != proof || upgraded.checkedLayout != upgraded.signature() {
		t.Fatalf("UpgradeGridLayout did not preserve Arrays/ArraysReady/seal: %+v ready=%v", upgraded.Sheets[editIdx], upgraded.ArraysReady)
	}
	// Overwriting single-cell array formula C3 with a literal decrements Arrays to 1 and VerifyXLSX passes.
	out, err := os.Create(filepath.Join(t.TempDir(), "array_edit.xlsx"))
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	edits := map[editdoc.Address]editdoc.Value{
		{Sheet: "Edit", Row: 3, Col: 3}: {Kind: "number", Raw: "5"},
	}
	res, err := WriteXLSX(t.Context(), out, f, upgraded, proof, edits, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Layout.Sheets[editIdx].Arrays != 1 {
		t.Fatalf("expected Arrays=1 after replacing single-cell array with number, got %d", res.Layout.Sheets[editIdx].Arrays)
	}
	if err := VerifyXLSX(t.Context(), out, res); err != nil {
		t.Fatal(err)
	}
}

func TestLargeMultiSheetConcurrentRaceAndFusedFormulaWriteVerify(t *testing.T) {
	isolateEditFileStorage(t)
	// >1 MiB per sheet (2 sheets, structured + 200 formulas on Sheet1) so parallel
	// inspectWorksheets, opc asyncChunkWriter, fused writeXLSX, and parallel VerifyWith
	// all exercise concurrently under -race.
	path := buildLarge100KXLSX(t, 8_000, 5, true, 200)
	wb, err := workbook.OpenWorkbook(path)
	if err != nil {
		t.Fatal(err)
	}
	defer wb.ClearIndexes()
	f, err := workbook.OpenEditSource(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	layout, proof, err := InspectXLSX(t.Context(), f, wb)
	if err != nil {
		t.Fatal(err)
	}
	if layout.Sheets[0].Formulas != 200 || layout.Sheets[0].Arrays != 0 {
		t.Fatalf("unexpected sheet0 summary: %+v", layout.Sheets[0])
	}
	addr := editdoc.Address{Sheet: "Sheet1", Row: 5, Col: 3}
	cells, err := ReadXLSXCells(t.Context(), f, layout, []editdoc.Address{addr})
	if err != nil || cells[addr].Value.Raw != "65.25" {
		t.Fatalf("ReadXLSXCells: %+v %v", cells, err)
	}
	edits := map[editdoc.Address]editdoc.Value{
		addr:                              {Kind: "number", Raw: "1234.5"},
		{Sheet: "Sheet1", Row: 1, Col: 5}: {Style: "0"}, // style-only edit on a formula cell!
	}
	outputs, err := OpenOutputs(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer outputs.Close()
	docID := "0123456789abcdef0123456789abcdef"
	art, err := outputs.Publish(t.Context(), docID, Artifact{
		Key: "2-xlsx", Revision: 2, Format: "xlsx", Name: "copy.xlsx",
	}, func(dst io.Writer, a *Artifact) (func(*os.File) error, error) {
		res, err := WriteXLSX(t.Context(), dst, f, layout, proof, edits, nil)
		if err != nil {
			return nil, err
		}
		if res.FormulasPending != 200 {
			return nil, fmt.Errorf("expected 200 pending formulas, got %d", res.FormulasPending)
		}
		return func(out *os.File) error {
			return VerifyXLSX(t.Context(), out, res)
		}, nil
	}, func() error { return VerifySource(t.Context(), f, proof) })
	if err != nil {
		t.Fatal(err)
	}
	saved, _, err := outputs.Open(t.Context(), docID, art.Key)
	if err != nil {
		t.Fatal(err)
	}
	defer saved.Close()
	st, err := saved.Stat()
	if err != nil {
		t.Fatal(err)
	}
	p, err := openXLSXPackage(saved, st.Size())
	if err != nil {
		t.Fatal(err)
	}
	rawSheet1, err := p.readPart(t.Context(), "xl/worksheets/sheet1.xml")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(rawSheet1, []byte(`<v>1234.5</v>`)) {
		t.Fatal("missing edited cell in output")
	}

	// Also verify streaming ruleScan.patches (with openTag) + list reference
	// verification in VerifyXLSX on a plain workbook while sheet2 stays untouched.
	plainPath := writeEditBook(t, func(parts map[string]string) {
		parts["xl/worksheets/sheet1.xml"] = `<worksheet xmlns="` + mainNS + `"><dimension ref="A1:D2"/><sheetData><row r="1"><c r="A1"><v>1</v></c><c r="D1" t="inlineStr"><is><t>OptA</t></is></c></row><row r="2"><c r="D2" t="inlineStr"><is><t>OptB</t></is></c></row></sheetData><dataValidations count="1"><dataValidation type="whole" operator="between" sqref="B1"><formula1>1</formula1><formula2>10</formula2></dataValidation></dataValidations></worksheet>`
		parts["xl/worksheets/sheet2.xml"] = `<worksheet xmlns="` + mainNS + `"><sheetData><row r="1"><c r="A1" t="inlineStr"><is><t>Untouched</t></is></c></row></sheetData></worksheet>`
	})
	pwb, err := workbook.OpenWorkbook(plainPath)
	if err != nil {
		t.Fatal(err)
	}
	defer pwb.ClearIndexes()
	pf, err := workbook.OpenEditSource(plainPath)
	if err != nil {
		t.Fatal(err)
	}
	defer pf.Close()
	pl, pproof, err := InspectXLSX(t.Context(), pf, pwb)
	if err != nil {
		t.Fatal(err)
	}
	ruleEdit := editdoc.Rule{
		Area:       editdoc.Area{Start: editdoc.Address{Sheet: "数据", Row: 2, Col: 1}, EndRow: 2, EndCol: 1},
		Type:       "list",
		AllowBlank: true,
		First:      "$D$1:$D$2",
		Reference:  true,
	}
	outPlain, err := os.Create(filepath.Join(t.TempDir(), "plain_rules.xlsx"))
	if err != nil {
		t.Fatal(err)
	}
	defer outPlain.Close()
	pres, err := WriteXLSX(t.Context(), outPlain, pf, pl, pproof, map[editdoc.Address]editdoc.Value{
		{Sheet: "数据", Row: 1, Col: 1}: {Kind: "number", Raw: "5"},
	}, []editdoc.Rule{ruleEdit})
	if err != nil {
		t.Fatal(err)
	}
	if pres.Changed["xl/worksheets/sheet2.xml"] {
		t.Fatal("expected sheet2 to remain untouched")
	}
	if err := VerifyXLSX(t.Context(), outPlain, pres); err != nil {
		t.Fatal(err)
	}
}

func TestReadElementTextUTF8AndCDATAEndAcross256KiBBoundary(t *testing.T) {
	const bufSize = 256 << 10
	runes := []struct {
		name string
		text string
	}{
		{"2byte_e_acute", "é"},
		{"3byte_cjk", "中"},
		{"4byte_emoji", "😀"},
	}
	for _, rc := range runes {
		rLen := len(rc.text)
		// offset = how many bytes of the rune sit before the 256 KiB boundary:
		// offset == rLen means complete rune ending exactly at byte 256 KiB;
		// offset 1..rLen-1 means rune split mid-sequence across the 256 KiB boundary.
		for before := 1; before <= rLen; before++ {
			mode := "split"
			if before == rLen {
				mode = "complete"
			}
			t.Run(fmt.Sprintf("%s_%s_%d", rc.name, mode, before), func(t *testing.T) {
				padLen := bufSize - before
				var xmlBuf bytes.Buffer
				xmlBuf.Grow(bufSize + 64)
				xmlBuf.Write(bytes.Repeat([]byte("a"), padLen))
				xmlBuf.WriteString(rc.text)
				xmlBuf.WriteString("TAIL</t>")
				want := strings.Repeat("a", padLen) + rc.text + "TAIL"

				// Feed in chunks that force a refill right at exact 256 KiB.
				sbr, release := newSheetBufReader(t.Context(), bytes.NewReader(xmlBuf.Bytes()), int64(xmlBuf.Len()+64), int64(xmlBuf.Len()))
				defer release()
				out, _, _, fb, err := sbr.readElementText(nil, 0, []byte("t"))
				if err != nil {
					t.Fatalf("readElementText err: %v", err)
				}
				if fb {
					t.Fatalf("unexpected fallback for %s (before=%d)", rc.name, before)
				}
				if string(out) != want {
					t.Fatalf("decoded mismatch: len=%d want %d tail=%q", len(out), len(want), string(out[max(0, len(out)-16):]))
				}
			})
		}
	}

	// Verify "]]>" split across exact 256 KiB boundary is still rejected (fallback=true).
	for _, before := range []int{1, 2} {
		t.Run(fmt.Sprintf("cdata_end_split_%d", before), func(t *testing.T) {
			padLen := bufSize - before
			var xmlBuf bytes.Buffer
			xmlBuf.Write(bytes.Repeat([]byte("a"), padLen))
			xmlBuf.WriteString("]]>tail</t>")
			sbr, release := newSheetBufReader(t.Context(), bytes.NewReader(xmlBuf.Bytes()), int64(xmlBuf.Len()+64), int64(xmlBuf.Len()))
			defer release()
			_, _, _, fb, err := sbr.readElementText(nil, 0, []byte("t"))
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if !fb {
				t.Fatalf("expected fallback=true for split ]]> (before=%d)", before)
			}
		})
	}
}

func TestSkipToCloseSheetDataCDATAAndPI(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{
			name: "cdata_containing_close_and_comment_start",
			body: `<row r="2"><c r="A2" t="inlineStr"><is><t><![CDATA[</sheetData><!-- not a comment]]></t></is></c></row></sheetData><mergeCells count="1"><mergeCell ref="A1:B1"/></mergeCells>`,
		},
		{
			name: "pi_containing_close_and_comment_start",
			body: `<?custom </sheetData> <!-- ?>` + `<row r="2"><c r="A2"><v>1</v></c></row></sheetData><after/>`,
		},
		{
			name: "comment_containing_cdata_and_close",
			body: `<!-- <![CDATA[ </sheetData> --><row r="2"><c r="A2"><v>1</v></c></row></sheetData><after/>`,
		},
		{
			name: "cdata_across_256k_refill",
			body: strings.Repeat("x", (256<<10)-5) + `<![CDATA[</sheetData><!-- ]]><row r="2"/></sheetData><after/>`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sbr, release := newSheetBufReader(t.Context(), strings.NewReader(tc.body), int64(len(tc.body)+64), int64(len(tc.body)))
			defer release()
			found, err := sbr.skipToCloseSheetData([]byte("sheetData"))
			if err != nil || !found {
				t.Fatalf("skipToCloseSheetData: found=%v err=%v", found, err)
			}
			rest, err := io.ReadAll(sbr)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.HasPrefix(rest, []byte("</sheetData><")) {
				t.Fatalf("landed at wrong position: %q", string(rest[:min(len(rest), 40)]))
			}
		})
	}
}

func TestSkipElementTextStrictXML10Parity(t *testing.T) {
	cases := []struct {
		name   string
		body   string
		wantFB bool
	}{
		{"plain_ascii", "12345.67</v>", false},
		{"valid_utf8", "中文é😀\t\n\r</t>", false},
		{"valid_empty_comment", "a<!---->b</v>", false},
		{"entity_fallback", "a&amp;b</t>", true},
		{"bogus_entity_fallback", "&bogus;</v>", true},
		{"control_nul_fallback", "a\x00b</v>", true},
		{"control_vt_fallback", "a\x0bb</t>", true},
		{"invalid_utf8_fallback", "a\xffb</t>", true},
		{"unescaped_cdata_end_fallback", "a]]>b</t>", true},
		{"invalid_comment_double_dash", "a<!-- -- -->b</v>", true},
		{"invalid_comment_unclosed", "a<!--->b</v>", true},
		{"split_cdata_end_across_256k", strings.Repeat("a", (256<<10)-2) + "]]>b</t>", true},
		{"valid_utf8_across_256k", strings.Repeat("a", (256<<10)-2) + "😀ok</t>", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			closeTag := "v"
			if strings.HasSuffix(tc.body, "</t>") {
				closeTag = "t"
			}
			sbr, release := newSheetBufReader(t.Context(), strings.NewReader(tc.body), int64(len(tc.body)+64), int64(len(tc.body)))
			defer release()
			fb, err := sbr.skipElementText([]byte(closeTag))
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if fb != tc.wantFB {
				t.Fatalf("fallback=%v want %v", fb, tc.wantFB)
			}
		})
	}
}

func TestSinglePassPromotionCachedTailEarlyStopAndUnsealedPlainVerify(t *testing.T) {
	isolateEditFileStorage(t)

	// 1. Multi-sheet workbook: Sheet1 has plain inlineStr + tail <mergeCells> + <sheetProtection> (0 formulas),
	//    Sheet2 has cross-sheet formula =数据!A1+1. Single-pass promotion discovers Structured on Sheet1
	//    and rescans only formula-bearing Sheet2 to capture cross-sheet Inputs.
	path := writeEditBook(t, func(parts map[string]string) {
		var rows strings.Builder
		rows.WriteString(`<row r="1" spans="1:3"><c r="A1" s="1"><v>10</v></c><c r="B1" t="inlineStr"><is><t>中文-é-😀</t></is></c><c r="C1" t="inlineStr"><is><t>a]]&gt;b</t></is></c></row>`)
		for r := 2; r <= 40; r++ {
			fmt.Fprintf(&rows, `<row r="%d" spans="1:3"><c r="A%d"><v>%d</v></c><c r="B%d" t="inlineStr"><is><t>row-%d</t></is></c><c r="C%d" t="inlineStr"/></row>`, r, r, r, r, r, r)
		}
		parts["xl/worksheets/sheet1.xml"] = `<worksheet xmlns="` + mainNS + `"><dimension ref="A1:C40"/><sheetData>` + rows.String() + `</sheetData><sheetProtection sheet="1"/><mergeCells count="1"><mergeCell ref="B1:C1"/></mergeCells></worksheet>`
		parts["xl/worksheets/sheet2.xml"] = `<worksheet xmlns="` + mainNS + `"><dimension ref="A1:A1"/><sheetData><row r="1"><c r="A1"><f>数据!A1+1</f><v>11</v></c></row></sheetData></worksheet>`
	})
	wb, err := workbook.OpenWorkbook(path)
	if err != nil {
		t.Fatal(err)
	}
	defer wb.ClearIndexes()
	f, err := workbook.OpenEditSource(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	layout, proof, err := InspectXLSX(t.Context(), f, wb)
	if err != nil {
		t.Fatal(err)
	}
	if !layout.Structured || !layout.ArraysReady {
		t.Fatalf("expected Structured=true ArraysReady=true, got %+v", layout)
	}
	if gotDeps := layout.Inputs["摘要"]; len(gotDeps) != 1 || gotDeps[0] != "数据" {
		t.Fatalf("expected 摘要 dependency on 数据, got %+v", layout.Inputs)
	}
	if !layout.checkedTails["数据"].validTail || !layout.checkedTails["数据"].protected || len(layout.checkedTails["数据"].merges) != 1 {
		t.Fatalf("unexpected cached tail: %+v", layout.checkedTails["数据"])
	}

	// ReadXLSXCells with cached tail early-stop vs without cached tail must match identically!
	targets := []editdoc.Address{
		{Sheet: "数据", Row: 1, Col: 1},
		{Sheet: "数据", Row: 1, Col: 2},
		{Sheet: "数据", Row: 1, Col: 3},
	}
	fastCells, err := ReadXLSXCells(t.Context(), f, layout, targets)
	if err != nil {
		t.Fatal(err)
	}
	noTail := layout
	noTail.checkedTails = nil
	fullCells, err := ReadXLSXCells(t.Context(), f, noTail, targets)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range targets {
		if fastCells[a].Value != fullCells[a].Value || fastCells[a].ReadOnly != fullCells[a].ReadOnly || fastCells[a].protected != fullCells[a].protected {
			t.Fatalf("early-stop mismatch at %+v: fast=%+v full=%+v", a, fastCells[a], fullCells[a])
		}
	}
	if fastCells[targets[2]].Value.Raw != "a]]>b" || fastCells[targets[2]].ReadOnly != "工作表受保护" {
		t.Fatalf("unexpected protected/escaped cell: %+v", fastCells[targets[2]])
	}
	// Editing a protected sheet cell via WriteXLSX must still be rejected even with cached tail early-stop!
	if _, err := WriteXLSX(t.Context(), io.Discard, f, layout, proof, map[editdoc.Address]editdoc.Value{
		targets[0]: {Kind: "number", Raw: "99"},
	}, nil); err == nil {
		t.Fatal("expected WriteXLSX to refuse edit on protected sheet with cached tail")
	}

	// 2. [LOW L1] Unsealed direct-caller plain workbook must NOT skip untouched worksheet XML verification.
	plainPath := writeEditBook(t, func(parts map[string]string) {
		parts["xl/worksheets/sheet1.xml"] = `<worksheet xmlns="` + mainNS + `"><sheetData><row r="1"><c r="A1"><v>1</v></c></row></sheetData></worksheet>`
		parts["xl/worksheets/sheet2.xml"] = `<worksheet xmlns="` + mainNS + `"><sheetData><row r="1"><c r="A1"><v>2</v></c></row></sheetData></worksheet>`
	})
	pf, err := workbook.OpenEditSource(plainPath)
	if err != nil {
		t.Fatal(err)
	}
	defer pf.Close()
	pproof, err := pf.SHA256(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// Caller manually builds a plain XLSXLayout without InspectXLSX (ArraysReady=false)
	// with a WRONG Rows count for untouched 摘要.
	unsealed := XLSXLayout{
		Size: pf.Size(),
		Sheets: []XLSXSheet{
			{Name: "数据", Part: "xl/worksheets/sheet1.xml", FirstRow: 1, FirstCol: 1, Rows: 1, Cols: 1},
			{Name: "摘要", Part: "xl/worksheets/sheet2.xml", FirstRow: 1, FirstCol: 1, Rows: 99, Cols: 1},
		},
	}
	outFile, err := os.Create(filepath.Join(t.TempDir(), "unsealed_plain.xlsx"))
	if err != nil {
		t.Fatal(err)
	}
	defer outFile.Close()
	res, err := WriteXLSX(t.Context(), outFile, pf, unsealed, pproof, map[editdoc.Address]editdoc.Value{
		{Sheet: "数据", Row: 1, Col: 1}: {Kind: "number", Raw: "9"},
	}, nil)
	if err != nil {
		t.Fatalf("WriteXLSX unsealed plain: %v", err)
	}
	if err := VerifyXLSX(t.Context(), outFile, res); !errors.Is(err, ErrBinding) {
		t.Fatalf("expected ErrBinding verifying untouched Sheet2 on unsealed plain layout, got %v", err)
	}
}
