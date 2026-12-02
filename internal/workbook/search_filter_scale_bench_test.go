package workbook

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func makeScaleXLSX(b *testing.B, rows int, inlineStr bool) (*Workbook, *SheetIndex) {
	b.Helper()
	file := filepath.Join(b.TempDir(), fmt.Sprintf("scale_%d_%v.xlsx", rows, inlineStr))

	var sst bytes.Buffer
	sst.WriteString(`<?xml version="1.0" encoding="UTF-8"?><sst xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">`)
	regions := []string{"North", "South", "East", "West", "Central", "APAC", "EMEA", "LATAM", "ANZ", "MENA"}
	statuses := []string{"Open", "Closed", "Pending", "Review", "Approved", "Hold", "Settled", "Draft", "Archived", "Disputed"}
	depts := []string{"Finance", "Audit", "Tax", "Treasury", "Legal", "Ops", "Risk", "Sales", "Supply", "HR"}
	// 0..9: headers, 10..19: regions, 20..29: statuses, 30..39: depts, 40: standard note, 41: tail needle
	headers := []string{"ID", "Region", "Status", "Dept", "Amount", "Tax", "Date", "Code", "Ref", "Note"}
	for _, s := range headers {
		fmt.Fprintf(&sst, `<si><t>%s</t></si>`, s)
	}
	for _, s := range regions {
		fmt.Fprintf(&sst, `<si><t>%s</t></si>`, s)
	}
	for _, s := range statuses {
		fmt.Fprintf(&sst, `<si><t>%s</t></si>`, s)
	}
	for _, s := range depts {
		fmt.Fprintf(&sst, `<si><t>%s</t></si>`, s)
	}
	sst.WriteString(`<si><t>费用报销 Standard ledger posting entry for audit review</t></si>`)
	sst.WriteString(`<si><t>Audit-Tail-End-Marker</t></si>`)
	sst.WriteString(`</sst>`)

	stylesXML := `<?xml version="1.0" encoding="UTF-8"?>
<styleSheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">
  <numFmts count="2">
    <numFmt numFmtId="164" formatCode="yyyy-mm-dd"/>
    <numFmt numFmtId="165" formatCode="#,##0.00"/>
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

	f, err := os.Create(file)
	if err != nil {
		b.Fatal(err)
	}
	zw := zip.NewWriter(f)
	writePart := func(name string, data []byte) {
		e, err := zw.Create(name)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := e.Write(data); err != nil {
			b.Fatal(err)
		}
	}
	writePart("xl/workbook.xml", []byte(`<workbook xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><sheets><sheet name="Ledger" sheetId="1" r:id="s1"/></sheets></workbook>`))
	writePart("xl/_rels/workbook.xml.rels", []byte(`<Relationships><Relationship Id="s1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet1.xml"/></Relationships>`))
	writePart("xl/sharedStrings.xml", sst.Bytes())
	writePart("xl/styles.xml", []byte(stylesXML))

	shEntry, err := zw.Create("xl/worksheets/sheet1.xml")
	if err != nil {
		b.Fatal(err)
	}
	var chunk bytes.Buffer
	chunk.Grow(1 << 20)
	flushChunk := func() {
		if chunk.Len() > 0 {
			if _, err := shEntry.Write(chunk.Bytes()); err != nil {
				b.Fatal(err)
			}
			chunk.Reset()
		}
	}
	chunk.WriteString(`<?xml version="1.0" encoding="UTF-8"?><worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData>`)
	chunk.WriteString(`<row r="1"><c r="A1" t="s"><v>0</v></c><c r="B1" t="s"><v>1</v></c><c r="C1" t="s"><v>2</v></c><c r="D1" t="s"><v>3</v></c><c r="E1" t="s"><v>4</v></c><c r="F1" t="s"><v>5</v></c><c r="G1" t="s"><v>6</v></c><c r="H1" t="s"><v>7</v></c><c r="I1" t="s"><v>8</v></c><c r="J1" t="s"><v>9</v></c></row>`)
	for r := 2; r <= rows; r++ {
		reg := r % 10
		st := (r / 10) % 10
		dept := (r / 100) % 10
		amt := float64((r*137)%100000) + float64(r%100)/100.0
		tax := amt * 0.06
		dateSer := 44562 + (r % 1000)
		if inlineStr {
			note := "费用报销 Standard ledger posting entry for audit review"
			if r == rows {
				note = "Audit-Tail-End-Marker"
			}
			fmt.Fprintf(&chunk, `<row r="%d"><c r="A%d"><v>%d</v></c><c r="B%d" t="inlineStr"><is><t>%s</t></is></c><c r="C%d" t="inlineStr"><is><t>%s</t></is></c><c r="D%d" t="inlineStr"><is><t>%s</t></is></c><c r="E%d" s="2"><v>%.2f</v></c><c r="F%d" s="2"><v>%.2f</v></c><c r="G%d" s="1"><v>%d</v></c><c r="H%d"><v>%d</v></c><c r="I%d"><v>%d</v></c><c r="J%d" t="inlineStr"><is><t>%s</t></is></c></row>`,
				r, r, r, r, regions[reg], r, statuses[st], r, depts[dept], r, amt, r, tax, r, dateSer, r, r*3, r, r*7, r, note)
		} else {
			noteID := 40
			if r == rows {
				noteID = 41
			}
			fmt.Fprintf(&chunk, `<row r="%d"><c r="A%d"><v>%d</v></c><c r="B%d" t="s"><v>%d</v></c><c r="C%d" t="s"><v>%d</v></c><c r="D%d" t="s"><v>%d</v></c><c r="E%d" s="2"><v>%.2f</v></c><c r="F%d" s="2"><v>%.2f</v></c><c r="G%d" s="1"><v>%d</v></c><c r="H%d"><v>%d</v></c><c r="I%d"><v>%d</v></c><c r="J%d" t="s"><v>%d</v></c></row>`,
				r, r, r, r, 10+reg, r, 20+st, r, 30+dept, r, amt, r, tax, r, dateSer, r, r*3, r, r*7, r, noteID)
		}
		if chunk.Len() >= 512<<10 {
			flushChunk()
		}
	}
	chunk.WriteString(`</sheetData></worksheet>`)
	flushChunk()
	if err := zw.Close(); err != nil {
		b.Fatal(err)
	}
	if err := f.Close(); err != nil {
		b.Fatal(err)
	}

	w, err := OpenWorkbook(file)
	if err != nil {
		b.Fatal(err)
	}
	w.CacheDir = b.TempDir()
	idx, err := w.BuildIndex(w.Sheets[0], nil, nil)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(idx.ReleaseMapping)
	return w, idx
}

func makeScaleCSV(b *testing.B, rows int) (*Workbook, *SheetIndex) {
	b.Helper()
	dir := b.TempDir()
	path := filepath.Join(dir, fmt.Sprintf("scale_%d.rows", rows))
	f, err := os.Create(path)
	if err != nil {
		b.Fatal(err)
	}
	ew, err := newExternalRowWriter(f)
	if err != nil {
		b.Fatal(err)
	}
	defer ew.offsets.Close()
	regions := []string{"North", "South", "East", "West", "Central", "APAC", "EMEA", "LATAM", "ANZ", "MENA"}
	statuses := []string{"Open", "Closed", "Pending", "Review", "Approved", "Hold", "Settled", "Draft", "Archived", "Disputed"}
	fields := make([]string, 8)
	if err := ew.row([]string{"ID", "Region", "Status", "Dept", "Amount", "Date", "Code", "Note"}); err != nil {
		b.Fatal(err)
	}
	for r := 2; r <= rows; r++ {
		fields[0] = fmt.Sprintf("%08d", r)
		fields[1] = regions[r%10]
		fields[2] = statuses[(r/10)%10]
		fields[3] = "Finance"
		fields[4] = fmt.Sprintf("%d.%02d", (r*137)%100000, r%100)
		fields[5] = fmt.Sprintf("2024-%02d-%02d", 1+(r%12), 1+(r%28))
		fields[6] = fmt.Sprintf("C%06d", r)
		if r == rows {
			fields[7] = "Audit-Tail-End-Marker"
		} else {
			fields[7] = "费用报销 Standard ledger posting entry for audit review"
		}
		if err := ew.row(fields); err != nil {
			b.Fatal(err)
		}
	}
	if err := ew.finish(); err != nil {
		b.Fatal(err)
	}
	if err := f.Close(); err != nil {
		b.Fatal(err)
	}
	idxPath := filepath.Join(dir, "scale.idx")
	idx := &SheetIndex{XMLPath: path, IndexPath: idxPath, Dimension: ew.dimension(), MaxRow: ew.rows, MaxCol: ew.cols, XMLSize: ew.count, HyperlinkStart: -1}
	if err := writeIndex(idx, ew.offsets.Count(), ew.offsets.SpillFile()); err != nil {
		b.Fatal(err)
	}
	idx.ReleaseMapping()
	loaded, err := loadIndex(idxPath, path, "CSV")
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(loaded.ReleaseMapping)
	w := &Workbook{CacheDir: b.TempDir(), Sheets: []SheetMeta{{Name: "CSV"}}}
	return w, loaded
}

func BenchmarkScaleXLSX100k(b *testing.B) {
	wSST, idxSST := makeScaleXLSX(b, 100_000, false)
	wInl, idxInl := makeScaleXLSX(b, 100_000, true)

	b.Run("search-sst-tail", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			hits, trunc, err := wSST.SearchSheet(idxSST, "Ledger", "audit-tail-end-marker", "value", 10, nil, nil)
			if err != nil || trunc || len(hits) != 1 || hits[0].Row != 100_000 {
				b.Fatalf("hits=%+v trunc=%v err=%v", hits, trunc, err)
			}
		}
	})
	b.Run("search-inlinestr-tail", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			hits, trunc, err := wInl.SearchSheet(idxInl, "Ledger", "audit-tail-end-marker", "value", 10, nil, nil)
			if err != nil || trunc || len(hits) != 1 || hits[0].Row != 100_000 {
				b.Fatalf("hits=%+v trunc=%v err=%v", hits, trunc, err)
			}
		}
	})
	rules := []FilterRule{
		{Column: 2, Operator: "equals", Value: "north"},
		{Column: 3, Operator: "equals", Value: "open"},
	}
	opts := FilterOptions{
		HeaderRow: 1,
		SortKeys:  []SortKey{{Column: 5, Descending: true}, {Column: 7, Descending: false}},
	}
	b.Run("filter-sort2-cold", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			wSST.clearColumnCache()
			ord, err := wSST.FilterRowOrder(context.Background(), idxSST, rules, opts, nil)
			if err != nil || ord.Len() < 900 || ord.Len() > 1100 {
				b.Fatalf("len=%v err=%v", ord, err)
			}
			_ = ord.Close()
		}
	})
	b.Run("filter-sort2-warm-dict", func(b *testing.B) {
		wSST.clearColumnCache()
		ord, err := wSST.FilterRowOrder(context.Background(), idxSST, rules, opts, nil)
		if err != nil {
			b.Fatal(err)
		}
		_ = ord.Close()
		b.ReportAllocs()
		for b.Loop() {
			ord, err := wSST.FilterRowOrder(context.Background(), idxSST, rules, opts, nil)
			if err != nil || ord.Len() < 900 || ord.Len() > 1100 {
				b.Fatalf("len=%v err=%v", ord, err)
			}
			_ = ord.Close()
		}
	})
	b.Run("advanced-search", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			hits, trunc, err := wSST.SearchSheetAdvanced(idxSST, "Ledger", `B="North" AND C="Open" AND E>99000`, 50, nil, nil)
			if err != nil || trunc || len(hits) == 0 {
				b.Fatalf("hits=%d trunc=%v err=%v", len(hits), trunc, err)
			}
		}
	})
}

func BenchmarkScaleXLSX500k(b *testing.B) {
	w, idx := makeScaleXLSX(b, 500_000, false)
	b.Run("search-sst-tail", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			hits, trunc, err := w.SearchSheet(idx, "Ledger", "audit-tail-end-marker", "value", 10, nil, nil)
			if err != nil || trunc || len(hits) != 1 || hits[0].Row != 500_000 {
				b.Fatalf("hits=%+v trunc=%v err=%v", hits, trunc, err)
			}
		}
	})
	rules := []FilterRule{
		{Column: 2, Operator: "equals", Value: "north"},
		{Column: 3, Operator: "equals", Value: "open"},
	}
	opts := FilterOptions{
		HeaderRow: 1,
		SortKeys:  []SortKey{{Column: 5, Descending: true}, {Column: 7, Descending: false}},
	}
	b.Run("filter-sort2-cold", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			w.clearColumnCache()
			ord, err := w.FilterRowOrder(context.Background(), idx, rules, opts, nil)
			if err != nil || ord.Len() < 4900 || ord.Len() > 5100 {
				b.Fatalf("ord=%v err=%v", ord, err)
			}
			_ = ord.Close()
		}
	})
	b.Run("filter-sort2-warm-dict", func(b *testing.B) {
		w.clearColumnCache()
		ord, err := w.FilterRowOrder(context.Background(), idx, rules, opts, nil)
		if err != nil {
			b.Fatal(err)
		}
		_ = ord.Close()
		b.ReportAllocs()
		for b.Loop() {
			ord, err := w.FilterRowOrder(context.Background(), idx, rules, opts, nil)
			if err != nil || ord.Len() < 4900 || ord.Len() > 5100 {
				b.Fatalf("ord=%v err=%v", ord, err)
			}
			_ = ord.Close()
		}
	})
}

func BenchmarkScaleCSV1M(b *testing.B) {
	w, idx := makeScaleCSV(b, 1_000_000)
	b.Run("search-tail", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			hits, trunc, err := w.SearchSheet(idx, "CSV", "audit-tail-end-marker", "value", 10, nil, nil)
			if err != nil || trunc || len(hits) != 1 || hits[0].Row != 1_000_000 {
				b.Fatalf("hits=%+v trunc=%v err=%v", hits, trunc, err)
			}
		}
	})
	rules := []FilterRule{
		{Column: 2, Operator: "equals", Value: "north"},
		{Column: 3, Operator: "equals", Value: "open"},
	}
	opts := FilterOptions{
		HeaderRow: 1,
		SortKeys:  []SortKey{{Column: 5, Mode: "number", Descending: true}, {Column: 6, Mode: "text"}},
	}
	b.Run("filter-sort2-cold", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			w.clearColumnCache()
			ord, err := w.FilterRowOrder(context.Background(), idx, rules, opts, nil)
			if err != nil || ord.Len() < 9900 || ord.Len() > 10100 {
				b.Fatalf("ord=%v err=%v", ord, err)
			}
			_ = ord.Close()
		}
	})
	b.Run("filter-sort2-warm-dict", func(b *testing.B) {
		w.clearColumnCache()
		ord, err := w.FilterRowOrder(context.Background(), idx, rules, opts, nil)
		if err != nil {
			b.Fatal(err)
		}
		_ = ord.Close()
		b.ReportAllocs()
		for b.Loop() {
			ord, err := w.FilterRowOrder(context.Background(), idx, rules, opts, nil)
			if err != nil || ord.Len() < 9900 || ord.Len() > 10100 {
				b.Fatalf("ord=%v err=%v", ord, err)
			}
			_ = ord.Close()
		}
	})
}
