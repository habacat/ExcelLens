package workbook

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"

	"excellens/internal/styles"

	"golang.org/x/text/encoding/simplifiedchinese"
)

func buildBenchXLSBFile(tb testing.TB, rows, uniqueStrings int) string {
	tb.Helper()
	file := filepath.Join(tb.TempDir(), fmt.Sprintf("bench_%d.xlsb", rows))
	f, err := os.Create(file)
	if err != nil {
		tb.Fatal(err)
	}
	z := zip.NewWriter(f)

	const relType = `http://schemas.openxmlformats.org/officeDocument/2006/relationships/`
	writeSmall := func(name string, raw []byte) {
		w, err := z.Create(name)
		if err != nil {
			tb.Fatal(err)
		}
		if _, err := w.Write(raw); err != nil {
			tb.Fatal(err)
		}
	}

	books := xlsbTestRecord(nil, brtBeginBook, nil)
	bound := binary.LittleEndian.AppendUint32(make([]byte, 4), 1)
	bound = xlsbTestWide(xlsbTestWide(bound, "rId1"), "Ledger")
	books = xlsbTestRecord(books, brtBundleSh, bound)
	books = xlsbTestRecord(books, brtEndBook, nil)

	writeSmall("_rels/.rels", []byte(`<Relationships><Relationship Id="rId1" Type="`+relType+`officeDocument" Target="xl/workbook.bin"/></Relationships>`))
	writeSmall("xl/_rels/workbook.bin.rels", []byte(`<Relationships><Relationship Id="rId1" Type="`+relType+`worksheet" Target="worksheets/sheet1.bin"/><Relationship Id="rId2" Type="`+relType+`sharedStrings" Target="sharedStrings.bin"/></Relationships>`))
	writeSmall("xl/workbook.bin", books)

	// Shared string table with uniqueStrings entries.
	sstPart, err := z.Create("xl/sharedStrings.bin")
	if err != nil {
		tb.Fatal(err)
	}
	sstOut := bufio.NewWriterSize(sstPart, 1<<20)
	var rec []byte
	hdr := make([]byte, 8)
	binary.LittleEndian.PutUint32(hdr[0:], uint32(rows*4))
	binary.LittleEndian.PutUint32(hdr[4:], uint32(uniqueStrings))
	rec = xlsbTestRecord(rec[:0], brtBeginSst, hdr)
	if _, err := sstOut.Write(rec); err != nil {
		tb.Fatal(err)
	}
	var itemBody []byte
	for i := 0; i < uniqueStrings; i++ {
		s := fmt.Sprintf("VCH-%06d-ACCNT-%04d", i, i%997)
		itemBody = append(itemBody[:0], 0) // flags = plain
		itemBody = xlsbTestWide(itemBody, s)
		rec = xlsbTestRecord(rec[:0], brtSSTItem, itemBody)
		if _, err := sstOut.Write(rec); err != nil {
			tb.Fatal(err)
		}
	}
	rec = xlsbTestRecord(rec[:0], brtEndSst, nil)
	if _, err := sstOut.Write(rec); err != nil {
		tb.Fatal(err)
	}
	if err := sstOut.Flush(); err != nil {
		tb.Fatal(err)
	}

	// Sheet1: 10 columns per row (4 non-sequential SST strings, 4 integer/float RK, 2 float64 reals).
	sheetPart, err := z.Create("xl/worksheets/sheet1.bin")
	if err != nil {
		tb.Fatal(err)
	}
	sheetOut := bufio.NewWriterSize(sheetPart, 1<<20)
	writeRec := func(typ uint16, body []byte) {
		rec = xlsbTestRecord(rec[:0], typ, body)
		if _, err := sheetOut.Write(rec); err != nil {
			tb.Fatal(err)
		}
	}
	writeRec(brtBeginSheet, nil)
	dim := make([]byte, 16)
	binary.LittleEndian.PutUint32(dim[4:], uint32(rows-1))
	binary.LittleEndian.PutUint32(dim[12:], 9)
	writeRec(brtWsDim, dim)
	writeRec(brtBeginSheetData, nil)

	rowBody := make([]byte, 17)
	cell12 := make([]byte, 12)
	cell16 := make([]byte, 16)
	for r := 0; r < rows; r++ {
		binary.LittleEndian.PutUint32(rowBody[0:], uint32(r))
		writeRec(brtRowHdr, rowBody)

		// 4 non-sequential SST cells (triggers worst-case random SST lookup).
		for c := 0; c < 4; c++ {
			id := uint32((r*7919 + c*104729) % uniqueStrings)
			binary.LittleEndian.PutUint32(cell12[0:], uint32(c))
			binary.LittleEndian.PutUint32(cell12[4:], 0)
			binary.LittleEndian.PutUint32(cell12[8:], id)
			writeRec(brtCellIsst, cell12)
		}
		// 4 RK cells (2 integer RK, 2 integer/100 RK).
		for c := 4; c < 8; c++ {
			binary.LittleEndian.PutUint32(cell12[0:], uint32(c))
			binary.LittleEndian.PutUint32(cell12[4:], 0)
			rk := uint32((r*13+c)<<2) | 2
			if c >= 6 {
				rk |= 1 // divide by 100
			}
			binary.LittleEndian.PutUint32(cell12[8:], rk)
			writeRec(brtCellRk, cell12)
		}
		// 2 float64 real cells.
		for c := 8; c < 10; c++ {
			binary.LittleEndian.PutUint32(cell16[0:], uint32(c))
			binary.LittleEndian.PutUint32(cell16[4:], 0)
			val := float64(r)*12.345 + float64(c)*0.25
			binary.LittleEndian.PutUint64(cell16[8:], math.Float64bits(val))
			writeRec(brtCellReal, cell16)
		}
	}
	writeRec(brtEndSheetData, nil)
	writeRec(brtEndSheet, nil)
	if err := sheetOut.Flush(); err != nil {
		tb.Fatal(err)
	}
	if err := errors.Join(z.Close(), f.Close()); err != nil {
		tb.Fatal(err)
	}
	return file
}

func buildBenchHTMLXLSFile(tb testing.TB, rows int, gb18030 bool) string {
	tb.Helper()
	suffix := "utf8"
	if gb18030 {
		suffix = "gb18030"
	}
	file := filepath.Join(tb.TempDir(), fmt.Sprintf("erp_%d_%s.xls", rows, suffix))
	f, err := os.Create(file)
	if err != nil {
		tb.Fatal(err)
	}
	var rawOut io.Writer = f
	bufOut := bufio.NewWriterSize(rawOut, 1<<20)
	var out io.Writer = bufOut
	if gb18030 {
		out = simplifiedchinese.GB18030.NewEncoder().Writer(bufOut)
	}
	_, err = io.WriteString(out, `<!DOCTYPE HTML><HTML xmlns:x="urn:schemas-microsoft-com:office:excel"><head><style>
td { font-family:宋体; font-size:9pt; color:#000000; vertical-align:middle; }
.hd { font-weight:700; background:#E1F5FF; text-align:center; border:.5pt solid #000000; }
.txt { text-align:left; border:.5pt solid #000000; white-space:normal; }
.num { text-align:right; border:.5pt solid #000000; }
.dt { text-align:center; border:.5pt solid #000000; }
</style></head><body><table width="1200pt">
<tr style="height:22pt"><td class="hd" width="90pt">凭证日期</td><td class="hd" width="110pt">凭证编号</td><td class="hd" width="120pt">科目代码</td><td class="hd" width="160pt">科目名称</td><td class="hd" width="180pt">摘要说明</td><td class="hd" width="80pt">币种</td><td class="hd" width="110pt">借方金额</td><td class="hd" width="110pt">贷方金额</td><td class="hd" width="60pt">方向</td><td class="hd" width="110pt">期末余额</td></tr>
`)
	if err != nil {
		tb.Fatal(err)
	}
	var line strings.Builder
	for r := 1; r <= rows; r++ {
		line.Reset()
		line.WriteString(`<tr style="height:15pt">`)
		line.WriteString(`<td class="dt">2026-03-`)
		if d := (r % 28) + 1; d < 10 {
			line.WriteByte('0')
			line.WriteString(strconv.Itoa(d))
		} else {
			line.WriteString(strconv.Itoa(d))
		}
		line.WriteString(`</td><td class="txt" x:str>000000`)
		line.WriteString(strconv.Itoa(100000 + r))
		line.WriteString(`</td><td class="txt" x:str>1002010`)
		line.WriteString(strconv.Itoa(100 + r%50))
		line.WriteString(`</td><td class="txt">银行存款-基本户`)
		line.WriteString(strconv.Itoa(r % 20))
		line.WriteString(`</td><td class="txt">采购货款及结算款项批次`)
		line.WriteString(strconv.Itoa(r % 500))
		line.WriteString(`</td><td class="dt">CNY</td><td class="num" style="border-right:.5pt solid #000000;">`)
		line.WriteString(strconv.FormatFloat(float64(r)*12.34, 'f', 2, 64))
		line.WriteString(`</td><td class="num">0.00</td><td class="dt">借</td><td class="num">`)
		line.WriteString(strconv.FormatFloat(float64(r)*12.34+1000, 'f', 2, 64))
		line.WriteString("</td></tr>\n")
		if _, err := io.WriteString(out, line.String()); err != nil {
			tb.Fatal(err)
		}
	}
	if _, err := io.WriteString(out, `</table></body></HTML>`); err != nil {
		tb.Fatal(err)
	}
	if err := bufOut.Flush(); err != nil {
		tb.Fatal(err)
	}
	if err := f.Close(); err != nil {
		tb.Fatal(err)
	}
	return file
}

func buildBenchConditionalXLSX(tb testing.TB, n int) string {
	tb.Helper()
	distinct := n / 100
	perKey := n / distinct
	source := filepath.Join(tb.TempDir(), fmt.Sprintf("cf_%d.xlsx", n))
	f, err := os.Create(source)
	if err != nil {
		tb.Fatal(err)
	}
	z := zip.NewWriter(f)
	write := func(name, s string) {
		w, e := z.Create(name)
		if e != nil {
			tb.Fatal(e)
		}
		if _, e = io.WriteString(w, s); e != nil {
			tb.Fatal(e)
		}
	}
	write("[Content_Types].xml", `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="xml" ContentType="application/xml"/><Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/></Types>`)
	write("xl/workbook.xml", `<workbook xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><sheets><sheet name="Ledger" sheetId="1" r:id="rId1"/></sheets></workbook>`)
	write("xl/_rels/workbook.xml.rels", `<Relationships xmlns="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet1.xml"/></Relationships>`)
	write("xl/styles.xml", conditionalStylesFixture)
	p, err := z.Create("xl/worksheets/sheet1.xml")
	if err != nil {
		tb.Fatal(err)
	}
	out := bufio.NewWriterSize(p, 1<<20)
	fmt.Fprint(out, `<worksheet><sheetData>`)
	for i := 0; i < n; i++ {
		row := i + 2
		fmt.Fprintf(out, `<row r="%d"><c r="A%d" t="inlineStr"><is><t>K%d</t></is></c><c r="B%d"><v>%d</v></c><c r="C%d"><v>2.5</v></c></row>`, row, row, i%distinct, row, (i/distinct)%2, row)
	}
	fmt.Fprint(out, `</sheetData>`)
	formulas := []string{
		fmt.Sprintf("COUNTIF($A:$A,$A2)=%d", perKey),
		fmt.Sprintf("SUMIF($A:$A,$A2,$C:$C)=%g", 2.5*float64(perKey)),
		fmt.Sprintf("COUNTIFS($A:$A,$A2,$B:$B,$B2)=%d", perKey/2),
		fmt.Sprintf("SUMIFS($C:$C,$A:$A,$A2,$B:$B,$B2)=%g", 1.25*float64(perKey)),
		fmt.Sprintf("MATCH($A2,$A:$A,0)=MOD(ROW()-2,%d)+2", distinct),
		"SUM($C2:$C4)=7.5",
	}
	for i, formula := range formulas {
		col := string(rune('F' + i))
		fmt.Fprintf(out, `<conditionalFormatting sqref="%s2:%s%d"><cfRule type="expression" priority="%d" dxfId="0"><formula>%s</formula></cfRule></conditionalFormatting>`, col, col, n+1, i+1, formula)
	}
	fmt.Fprint(out, `</worksheet>`)
	if err = out.Flush(); err != nil {
		tb.Fatal(err)
	}
	if err = errors.Join(z.Close(), f.Close()); err != nil {
		tb.Fatal(err)
	}
	return source
}

func BenchmarkE1B_XLSB_100K_ColdOpenIndex(b *testing.B) {
	file := buildBenchXLSBFile(b, 100000, 25000)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		b.StopTimer()
		cache := b.TempDir()
		for _, k := range []string{"LOCALAPPDATA", "APPDATA", "XDG_CACHE_HOME", "XDG_CONFIG_HOME"} {
			b.Setenv(k, cache)
		}
		b.StartTimer()
		w, err := OpenWorkbook(file)
		if err != nil {
			b.Fatal(err)
		}
		idx, err := w.BuildIndex(w.Sheets[0], nil, nil)
		if err != nil {
			b.Fatal(err)
		}
		if idx.RowCount() != 100000 {
			b.Fatalf("rows=%d", idx.RowCount())
		}
	}
}

func BenchmarkE1B_HTMLXLS_UTF8_ColdOpenIndex(b *testing.B) {
	// ~43 MB ERP-like HTML-XLS (~85,000 rows x 10 cols).
	file := buildBenchHTMLXLSFile(b, 85000, false)
	st, err := os.Stat(file)
	if err != nil {
		b.Fatal(err)
	}
	b.SetBytes(st.Size())
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		b.StopTimer()
		cache := b.TempDir()
		for _, k := range []string{"LOCALAPPDATA", "APPDATA", "XDG_CACHE_HOME", "XDG_CONFIG_HOME"} {
			b.Setenv(k, cache)
		}
		b.StartTimer()
		w, err := OpenWorkbook(file)
		if err != nil {
			b.Fatal(err)
		}
		idx, err := w.BuildIndex(w.Sheets[0], nil, nil)
		if err != nil {
			b.Fatal(err)
		}
		if idx.RowCount() != 85001 {
			b.Fatalf("rows=%d", idx.RowCount())
		}
	}
}

func BenchmarkE1B_HTMLXLS_GB18030_ColdOpenIndex(b *testing.B) {
	file := buildBenchHTMLXLSFile(b, 85000, true)
	st, err := os.Stat(file)
	if err != nil {
		b.Fatal(err)
	}
	b.SetBytes(st.Size())
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		b.StopTimer()
		cache := b.TempDir()
		for _, k := range []string{"LOCALAPPDATA", "APPDATA", "XDG_CACHE_HOME", "XDG_CONFIG_HOME"} {
			b.Setenv(k, cache)
		}
		b.StartTimer()
		w, err := OpenWorkbook(file)
		if err != nil {
			b.Fatal(err)
		}
		idx, err := w.BuildIndex(w.Sheets[0], nil, nil)
		if err != nil {
			b.Fatal(err)
		}
		if idx.RowCount() != 85001 {
			b.Fatalf("rows=%d", idx.RowCount())
		}
	}
}

func BenchmarkE1B_ConditionalStats_200K_Build(b *testing.B) {
	cache := b.TempDir()
	for _, k := range []string{"LOCALAPPDATA", "APPDATA", "XDG_CACHE_HOME", "XDG_CONFIG_HOME"} {
		b.Setenv(k, cache)
	}
	source := buildBenchConditionalXLSX(b, 200000)
	w, err := OpenWorkbook(source)
	if err != nil {
		b.Fatal(err)
	}
	idx, err := w.BuildIndex(w.Sheets[0], nil, nil)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		b.StopTimer()
		_ = ClearWorkbookConditionalStats(w.Fingerprint)
		b.StartTimer()
		if err := w.PrepareConditionalStatistics(context.Background(), w.Sheets[0], idx, nil); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkE1B_ConditionalViewport_200K_Read(b *testing.B) {
	cache := b.TempDir()
	for _, k := range []string{"LOCALAPPDATA", "APPDATA", "XDG_CACHE_HOME", "XDG_CONFIG_HOME"} {
		b.Setenv(k, cache)
	}
	source := buildBenchConditionalXLSX(b, 200000)
	w, err := OpenWorkbook(source)
	if err != nil {
		b.Fatal(err)
	}
	idx, err := w.BuildIndex(w.Sheets[0], nil, nil)
	if err != nil {
		b.Fatal(err)
	}
	if err := w.PrepareConditionalStatistics(context.Background(), w.Sheets[0], idx, nil); err != nil {
		b.Fatal(err)
	}
	nums := make([]int, 80)
	for i := range nums {
		nums[i] = 50000 + i
	}
	opts := RowReadOptions{ConditionalFormats: true, ConditionalStatsReadOnly: true}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		rows, err := w.ReadRowsByNumbersWithOptionsContext(context.Background(), idx, nums, 6, 11, opts)
		if err != nil || len(rows) != len(nums) {
			b.Fatalf("viewport read err=%v len=%d", err, len(rows))
		}
		if rows[0].Cells[0].Conditional == nil || rows[0].Cells[0].Conditional.Matched != 1 {
			b.Fatalf("unexpected conditional: %+v", rows[0].Cells[0].Conditional)
		}
	}
}

func TestE1B_XLSBSSTInMemoryAndMmapRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "strings.xlsb-sst")
	const count = 4500
	data := make([]byte, xlsbSSTHeaderBytes)
	offsets := make([]byte, 0, count*8)
	textFor := func(id int) string {
		if id%7 == 0 {
			return "中文凭证-" + strconv.Itoa(id) + "-😀"
		}
		return "ASCII-KEY-" + strconv.Itoa(id)
	}
	for id := range count {
		raw := textFor(id)
		var rich []byte
		if id%5 == 0 {
			rich = []byte{0, byte(id), 0, 1, 0}
		}
		offsets = binary.LittleEndian.AppendUint64(offsets, uint64(len(data)))
		data = binary.LittleEndian.AppendUint32(data, uint32(len(raw)))
		data = binary.LittleEndian.AppendUint32(data, uint32(len(rich)))
		data = append(data, raw...)
		data = append(data, rich...)
	}
	copy(data, xlsbSSTMagic)
	binary.LittleEndian.PutUint64(data[8:], count)
	binary.LittleEndian.PutUint64(data[16:], uint64(len(data)))
	if err := os.WriteFile(path, append(data, offsets...), 0600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name  string
		limit int64
	}{
		{"in_memory_arena", xlsbSSTInMemoryLimit},
		{"mmap_file", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sst, err := openXLSBSSTFileWithLimit(path, tc.limit)
			if err != nil {
				t.Fatal(err)
			}
			if tc.limit == 0 && sst.mmap == nil {
				sst.close()
				t.Fatal("expected mmap mode when inMemoryLimit=0")
			}
			if tc.limit > 0 && (sst.offs == nil || sst.file != nil) {
				sst.close()
				t.Fatal("expected in-memory arena with closed file handle")
			}
			// Random access order
			for i := range count {
				id := (i * 1993) % count
				got, err := sst.get(uint32(id))
				if err != nil {
					sst.close()
					t.Fatalf("get(%d) failed: %v", id, err)
				}
				if got.text != textFor(id) {
					sst.close()
					t.Fatalf("get(%d).text = %q, want %q", id, got.text, textFor(id))
				}
				if id%5 == 0 {
					if len(got.rich) != 5 || got.rich[1] != byte(id) {
						sst.close()
						t.Fatalf("get(%d).rich = %v", id, got.rich)
					}
				} else if len(got.rich) != 0 {
					sst.close()
					t.Fatalf("unexpected rich on %d", id)
				}
			}
			if _, err := sst.get(count); err == nil {
				sst.close()
				t.Fatal("out-of-bounds id accepted")
			}
			sst.close()
		})
	}
	// Verify Windows handle & mmap view are completely released.
	if err := os.Remove(path); err != nil {
		t.Fatalf("failed to remove SST file after close (leaked handle/mmap): %v", err)
	}
}

func TestE1B_XLSBNumberEdgeCases(t *testing.T) {
	negZero := math.Copysign(0, -1)
	cases := []float64{0, negZero, 1, -1, 42, -9007199254740992, 9007199254740992, 12.345, -0.000125, 1e20, -1e-10}
	for _, v := range cases {
		got := xlsbNumber(v)
		want := strconv.FormatFloat(v, 'f', -1, 64)
		if got != want {
			t.Fatalf("xlsbNumber(%v) = %q, want %q", v, got, want)
		}
	}
}

func TestE1B_UTF8ValidatingReaderSplitRunesAndErrors(t *testing.T) {
	src := "\xef\xbb\xbf中文表头😀\n第二行测试\n"
	want := "中文表头😀\n第二行测试\n"
	for _, step := range []int{1, 2, 3, 5, 7, 13, 64} {
		r := newDecodedTextReader(bytes.NewReader([]byte(src)), "UTF-8 BOM")
		var out []byte
		buf := make([]byte, step)
		for {
			n, err := r.Read(buf)
			if n > 0 {
				out = append(out, buf[:n]...)
			}
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatalf("step=%d unexpected err: %v", step, err)
			}
		}
		if string(out) != want {
			t.Fatalf("step=%d got %q, want %q", step, string(out), want)
		}
	}

	// Truncated UTF-8 sequence at EOF must fail.
	bad := []byte("hello\xe4\xb8")
	if _, err := io.ReadAll(newDecodedTextReader(bytes.NewReader(bad), "UTF-8")); err == nil {
		t.Fatal("truncated UTF-8 at EOF was accepted")
	}
	// Invalid byte inside stream must fail.
	badMid := []byte("hello\xffworld")
	if _, err := io.ReadAll(newDecodedTextReader(bytes.NewReader(badMid), "UTF-8")); err == nil {
		t.Fatal("invalid UTF-8 byte was accepted")
	}
}

func TestE1B_HTMLXLSFusedSinglePassMultiSheetAndLateStyleFallback(t *testing.T) {
	t.Run("utf8_single_table_fused", func(t *testing.T) {
		isolateTestStorage(t)
		file := buildBenchHTMLXLSFile(t, 600, false) // > 64 KiB
		wb, err := OpenWorkbook(file)
		if err != nil {
			t.Fatal(err)
		}
		// Fused cold open should have published sheet 0's index in one pass.
		if wb.GetCachedIndex(wb.Sheets[0].Path) == nil {
			t.Fatal("expected sheet 0 index to be warm immediately after fused cold open")
		}
		idx, err := wb.BuildIndex(wb.Sheets[0], nil, nil)
		if err != nil || idx.RowCount() != 601 || idx.MaxCol != 10 {
			t.Fatalf("idx=%+v err=%v", idx, err)
		}
		rows, err := wb.ReadRows(idx, 0, 3, 1, 10)
		if err != nil || len(rows) != 3 {
			t.Fatalf("rows=%d err=%v", len(rows), err)
		}
		if rows[0].Cells[0].Raw != "凭证日期" || rows[1].Cells[1].Raw != "000000100001" || rows[1].Cells[6].Raw != "12.34" {
			t.Fatalf("unexpected cells: %+v / %+v", rows[0].Cells, rows[1].Cells)
		}
		hdrStyle := wb.VisualStyles[rows[0].Cells[0].Style]
		if !hdrStyle.Bold || hdrStyle.Background != "#e1f5ff" || hdrStyle.Horizontal != "center" {
			t.Fatalf("unexpected header style: %+v", hdrStyle)
		}
		numStyle := wb.VisualStyles[rows[1].Cells[6].Style]
		if numStyle.Horizontal != "right" || numStyle.BorderRight == "" {
			t.Fatalf("unexpected numeric style: %+v", numStyle)
		}
	})

	t.Run("gb18030_fused", func(t *testing.T) {
		isolateTestStorage(t)
		file := buildBenchHTMLXLSFile(t, 600, true) // > 64 KiB GB18030
		wb, err := OpenWorkbook(file)
		if err != nil {
			t.Fatal(err)
		}
		idx, err := wb.BuildIndex(wb.Sheets[0], nil, nil)
		if err != nil || idx.RowCount() != 601 {
			t.Fatalf("idx=%+v err=%v", idx, err)
		}
		if got := cellValue(t, wb, idx, 1, 1); got != "凭证日期" {
			t.Fatalf("got %q want 凭证日期", got)
		}
		if got := cellValue(t, wb, idx, 2, 4); got != "银行存款-基本户1" {
			t.Fatalf("got %q want 银行存款-基本户1", got)
		}
	})

	t.Run("multi_sheet_fused", func(t *testing.T) {
		isolateTestStorage(t)
		var b strings.Builder
		b.WriteString(`<html><head><style>.a{color:#112233;font-weight:bold;}.b{color:#445566;}</style><!--<x:ExcelWorksheet><x:Name>表一</x:Name></x:ExcelWorksheet><x:ExcelWorksheet><x:Name>表二</x:Name></x:ExcelWorksheet>--></head><body><table>`)
		for i := 1; i <= 1500; i++ {
			fmt.Fprintf(&b, `<tr><td class="a">S1-%04d</td><td>%d</td></tr>`, i, i)
		}
		b.WriteString(`</table><table>`)
		for i := 1; i <= 50; i++ {
			fmt.Fprintf(&b, `<tr><td class="b">S2-%04d</td><td>%d</td></tr>`, i, i*10)
		}
		b.WriteString(`</table></body></html>`)
		path := filepath.Join(t.TempDir(), "multi.xls")
		if err := os.WriteFile(path, []byte(b.String()), 0600); err != nil {
			t.Fatal(err)
		}
		wb, err := OpenWorkbook(path)
		if err != nil {
			t.Fatal(err)
		}
		if len(wb.Sheets) != 2 || wb.Sheets[0].Name != "表一" || wb.Sheets[1].Name != "表二" {
			t.Fatalf("sheets=%+v", wb.Sheets)
		}
		idx0, err := wb.BuildIndex(wb.Sheets[0], nil, nil)
		if err != nil || idx0.RowCount() != 1500 {
			t.Fatalf("sheet0 idx=%+v err=%v", idx0, err)
		}
		idx1, err := wb.BuildIndex(wb.Sheets[1], nil, nil)
		if err != nil || idx1.RowCount() != 50 {
			t.Fatalf("sheet1 idx=%+v err=%v", idx1, err)
		}
		r0, _ := wb.ReadRow(idx0, 0, 1, 2)
		r1, _ := wb.ReadRow(idx1, 0, 1, 2)
		if r0.Cells[0].Raw != "S1-0001" || wb.VisualStyles[r0.Cells[0].Style].Color != "#112233" {
			t.Fatalf("sheet0 mismatch: %+v %+v", r0.Cells[0], wb.VisualStyles[r0.Cells[0].Style])
		}
		if r1.Cells[0].Raw != "S2-0001" || wb.VisualStyles[r1.Cells[0].Style].Color != "#445566" {
			t.Fatalf("sheet1 mismatch: %+v %+v", r1.Cells[0], wb.VisualStyles[r1.Cells[0].Style])
		}
	})

	t.Run("late_style_fallback", func(t *testing.T) {
		isolateTestStorage(t)
		var b strings.Builder
		b.WriteString(`<html><body><table>`)
		for i := 1; i <= 1800; i++ {
			fmt.Fprintf(&b, `<tr><td class="late">R-%04d</td></tr>`, i)
		}
		b.WriteString(`</table><style>.late { color: #ff0000; font-weight: bold; }</style></body></html>`)
		path := filepath.Join(t.TempDir(), "late_style.xls")
		if err := os.WriteFile(path, []byte(b.String()), 0600); err != nil {
			t.Fatal(err)
		}
		wb, err := OpenWorkbook(path)
		if err != nil {
			t.Fatal(err)
		}
		idx, err := wb.BuildIndex(wb.Sheets[0], nil, nil)
		if err != nil || idx.RowCount() != 1800 {
			t.Fatalf("idx=%+v err=%v", idx, err)
		}
		r, err := wb.ReadRow(idx, 0, 1, 1)
		if err != nil || len(r.Cells) != 1 {
			t.Fatalf("row=%+v err=%v", r, err)
		}
		st := wb.VisualStyles[r.Cells[0].Style]
		if st.Color != "#ff0000" || !st.Bold {
			t.Fatalf("late style was lost: %+v", st)
		}
	})
}

func TestE1B_ConditionalEstimateJSONBytesConservative(t *testing.T) {
	yes := true
	no := false
	bg := "#FFEECC"
	horiz := "center"
	vert := "top"
	rot := 45
	bs := "thin"
	bc := "#112233"
	disp := "1,234.56 <tag> & \"quoted\"\n\t\u2028"
	vc := "#FF0000"

	cases := []*ConditionalPresentation{
		{},
		{
			ConditionalFormatResult: ConditionalFormatResult{
				Matched:    1,
				Priorities: []int{1},
				Pending:    true,
				Notice:     "条件规则1：计算中 & <待定>",
			},
		},
		{
			ConditionalFormatResult: ConditionalFormatResult{
				Style: DifferentialStyle{
					Font: RichFont{
						Name:      "微软雅黑",
						Size:      11.5,
						Color:     "#FF0033",
						AutoColor: true,
						Bold:      &yes,
						Italic:    &no,
						Strike:    &yes,
						Underline: "double",
						Vertical:  "superscript",
					},
					Background: &bg,
					Border: &styles.DifferentialBorders{
						Top:    &styles.DifferentialBorderSide{Style: &bs, Color: &bc, AutoColor: true},
						Bottom: &styles.DifferentialBorderSide{Style: &bs, Color: &bc},
						Left:   &styles.DifferentialBorderSide{Style: &bs},
						Right:  &styles.DifferentialBorderSide{Color: &bc},
					},
					NumberFormat: &styles.DifferentialNumberFormat{ID: 164, Code: `#,##0.00;[Red]-#,##0.00;"-"`},
					Horizontal:   &horiz,
					Vertical:     &vert,
					Wrap:         &yes,
					Rotation:     &rot,
					Notice:       "部分样式",
				},
				Matched:    3,
				Priorities: []int{1, 10, 12345},
				Notice:     "测试提示\x01<>&\"\\\u2029",
			},
			Visual: &VisualStyle{
				ShortDate:      "2026-03-01",
				NumFmtID:       164,
				Color:          "#FF0033",
				Background:     "#FFEECC",
				FontName:       "微软雅黑",
				FontSize:       11.5,
				Bold:           true,
				Italic:         true,
				Underline:      true,
				UnderlineStyle: "double",
				FontVertical:   "superscript",
				Strike:         true,
				Horizontal:     "center",
				Vertical:       "top",
				Wrap:           true,
				Rotation:       45,
				BorderTop:      "1px solid #112233",
				BorderBottom:   "1px solid #112233",
				BorderLeft:     "1px solid #112233",
				BorderRight:    "1px solid #112233",
			},
			Display:    &disp,
			ValueColor: &vc,
		},
	}

	for i, tc := range cases {
		raw, err := json.Marshal(tc)
		if err != nil {
			t.Fatal(err)
		}
		est := estimateCellPresentationJSONBytes(tc)
		if est < len(raw) {
			t.Fatalf("case %d: estimate %d < actual %d (%s)", i, est, len(raw), string(raw))
		}
		if est > len(raw)+64 {
			t.Fatalf("case %d: estimate %d too loose vs actual %d", i, est, len(raw))
		}
	}
}

func TestE1B_ConditionalStatsParallelMatchesExpectedAndCancelsCleanly(t *testing.T) {
	isolateTestStorage(t)
	// 40,000 rows triggers parallel pipelined XML decode (>= 32,768 rows).
	source := buildBenchConditionalXLSX(t, 40000)
	w, err := OpenWorkbook(source)
	if err != nil {
		t.Fatal(err)
	}
	idx, err := w.BuildIndex(w.Sheets[0], nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Test cancellation mid-build.
	cancelCtx, cancel := context.WithCancel(context.Background())
	err = w.PrepareConditionalStatistics(cancelCtx, w.Sheets[0], idx, func(done, total int) {
		if done >= 4096 {
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	// Build cleanly in parallel and verify all 6 rules across multiple viewport windows.
	var progressSteps int
	if err := w.PrepareConditionalStatistics(context.Background(), w.Sheets[0], idx, func(done, total int) {
		progressSteps++
	}); err != nil {
		t.Fatalf("parallel stats build failed: %v", err)
	}
	if progressSteps == 0 {
		t.Fatal("expected progress callbacks during parallel build")
	}
	info, err := w.ConditionalStatisticsState(context.Background(), w.Sheets[0], idx)
	if err != nil || info.State != ConditionalStatsReady {
		t.Fatalf("expected ready state, got %+v err=%v", info, err)
	}

	opts := RowReadOptions{ConditionalFormats: true, ConditionalStatsReadOnly: true}
	for _, startRow := range []int{2, 4095, 16384, 39980} {
		nums := make([]int, 16)
		for i := range nums {
			nums[i] = startRow + i
		}
		rows, err := w.ReadRowsByNumbersWithOptionsContext(context.Background(), idx, nums, 6, 11, opts)
		if err != nil || len(rows) != len(nums) {
			t.Fatalf("startRow=%d err=%v len=%d", startRow, err, len(rows))
		}
		for _, row := range rows {
			if len(row.Cells) != 6 {
				t.Fatalf("row %d: got %d cells, want 6", row.Number, len(row.Cells))
			}
			for j, c := range row.Cells {
				if c.Col != j+6 || c.Conditional == nil || c.Conditional.Matched != 1 || c.Conditional.Notice != "" {
					t.Fatalf("row %d col %d unexpected conditional: %+v", row.Number, c.Col, c.Conditional)
				}
			}
		}
	}
}

func TestE1B_HyperlinksConcurrentReadRWMutex(t *testing.T) {
	isolateTestStorage(t)
	path := filepath.Join(t.TempDir(), "links.xlsx")
	writeTinyWorkbook(t, path)
	w, err := OpenWorkbook(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.BuildIndex(w.Sheets[0], nil, nil); err != nil {
		t.Fatal(err)
	}
	first, err := w.SheetHyperlinks(w.Sheets[0])
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 200 {
				got, err := w.SheetHyperlinks(w.Sheets[0])
				if err != nil || !reflect.DeepEqual(got, first) {
					t.Errorf("concurrent SheetHyperlinks mismatch: %v %v", got, err)
					return
				}
			}
		}()
	}
	wg.Wait()
}
