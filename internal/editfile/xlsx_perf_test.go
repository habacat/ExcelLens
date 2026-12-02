package editfile

import (
	"archive/zip"
	"bufio"
	"compress/flate"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"excellens/internal/editdoc"
	"excellens/internal/workbook"
)

func buildLarge100KXLSX(tb testing.TB, rows, cols int, structured bool, formulas int) string {
	return buildLarge100KXLSXWithOptions(tb, rows, cols, structured, formulas, false)
}

func buildLarge100KXLSXWithOptions(tb testing.TB, rows, cols int, structured bool, formulas int, inlineStrings bool) string {
	tb.Helper()
	path := filepath.Join(tb.TempDir(), "h1_100k.xlsx")
	f, err := os.Create(path)
	if err != nil {
		tb.Fatal(err)
	}
	bw := bufio.NewWriterSize(f, 256<<10)
	z := zip.NewWriter(bw)
	z.RegisterCompressor(zip.Deflate, func(out io.Writer) (io.WriteCloser, error) {
		return flate.NewWriter(out, flate.BestSpeed)
	})

	writePart := func(name, body string) {
		w, err := z.Create(name)
		if err != nil {
			tb.Fatal(err)
		}
		if _, err := io.WriteString(w, body); err != nil {
			tb.Fatal(err)
		}
	}

	writePart("[Content_Types].xml", `<Types xmlns="`+contentNS+`">`+
		`<Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>`+
		`<Override PartName="/xl/workbook.xml" ContentType="`+spreadMIME+`sheet.main+xml"/>`+
		`<Override PartName="/xl/styles.xml" ContentType="`+spreadMIME+`styles+xml"/>`+
		`<Override PartName="/xl/sharedStrings.xml" ContentType="`+spreadMIME+`sharedStrings+xml"/>`+
		`<Override PartName="/xl/worksheets/sheet1.xml" ContentType="`+spreadMIME+`worksheet+xml"/>`+
		`<Override PartName="/xl/worksheets/sheet2.xml" ContentType="`+spreadMIME+`worksheet+xml"/>`+
		`</Types>`)
	writePart("_rels/.rels", `<Relationships xmlns="`+packageNS+`"><Relationship Id="rId1" Type="`+relationNS+`/officeDocument" Target="xl/workbook.xml"/></Relationships>`)
	writePart("xl/_rels/workbook.xml.rels", `<Relationships xmlns="`+packageNS+`">`+
		`<Relationship Id="rId1" Type="`+relationNS+`/worksheet" Target="worksheets/sheet1.xml"/>`+
		`<Relationship Id="rId2" Type="`+relationNS+`/worksheet" Target="worksheets/sheet2.xml"/>`+
		`<Relationship Id="rId3" Type="`+relationNS+`/styles" Target="styles.xml"/>`+
		`<Relationship Id="rId4" Type="`+relationNS+`/sharedStrings" Target="sharedStrings.xml"/>`+
		`</Relationships>`)
	writePart("xl/workbook.xml", `<workbook xmlns="`+mainNS+`" xmlns:r="`+relationNS+`"><sheets>`+
		`<sheet name="Sheet1" sheetId="1" r:id="rId1"/>`+
		`<sheet name="Sheet2" sheetId="2" r:id="rId2"/>`+
		`</sheets></workbook>`)
	writePart("xl/styles.xml", `<styleSheet xmlns="`+mainNS+`"><fonts count="1"><font/></fonts><fills count="1"><fill><patternFill patternType="none"/></fill></fills><borders count="1"><border/></borders><cellStyleXfs count="1"><xf fontId="0" fillId="0" borderId="0" numFmtId="0"/></cellStyleXfs><cellXfs count="2"><xf fontId="0" fillId="0" borderId="0" numFmtId="0" xfId="0"/><xf fontId="0" fillId="0" borderId="0" numFmtId="2" xfId="0"/></cellXfs></styleSheet>`)

	var sst strings.Builder
	sst.WriteString(`<sst xmlns="` + mainNS + `" count="200000" uniqueCount="100">`)
	for i := range 100 {
		fmt.Fprintf(&sst, `<si><t>Category-%03d</t></si>`, i)
	}
	sst.WriteString(`</sst>`)
	writePart("xl/sharedStrings.xml", sst.String())

	lastCol := workbook.ColumnName(cols)
	writeSheet := func(name string, withMerge bool, nFormulas int) {
		w, err := z.Create(name)
		if err != nil {
			tb.Fatal(err)
		}
		sb := bufio.NewWriterSize(w, 256<<10)
		fmt.Fprintf(sb, `<?xml version="1.0" encoding="UTF-8" standalone="yes"?><worksheet xmlns="%s"><dimension ref="A1:%s%d"/><sheetData>`, mainNS, lastCol, rows)
		var line strings.Builder
		line.Grow(512)
		for r := 1; r <= rows; r++ {
			line.Reset()
			rs := strconv.Itoa(r)
			line.WriteString(`<row r="`)
			line.WriteString(rs)
			line.WriteString(`" spans="1:`)
			line.WriteString(strconv.Itoa(cols))
			line.WriteString(`">`)
			for c := 1; c <= cols; c++ {
				colName := workbook.ColumnName(c)
				if c == cols && r <= nFormulas {
					line.WriteString(`<c r="` + colName + rs + `" s="1"><f>A` + rs + `+C` + rs + `</f><v>` + strconv.Itoa(r*14) + `.25</v></c>`)
					continue
				}
				switch c % 5 {
				case 1:
					line.WriteString(`<c r="` + colName + rs + `" s="1"><v>` + rs + `</v></c>`)
				case 2:
					if inlineStrings {
						line.WriteString(`<c r="` + colName + rs + `" t="inlineStr"><is><t>Category-` + strconv.Itoa(r%100) + `-中文</t></is></c>`)
					} else {
						line.WriteString(`<c r="` + colName + rs + `" t="s"><v>` + strconv.Itoa(r%100) + `</v></c>`)
					}
				case 3:
					line.WriteString(`<c r="` + colName + rs + `" s="1"><v>` + strconv.Itoa(r*13) + `.25</v></c>`)
				case 4:
					if inlineStrings {
						line.WriteString(`<c r="` + colName + rs + `" t="inlineStr"><is><t>Region-` + strconv.Itoa(r%16) + `</t></is></c>`)
					} else {
						line.WriteString(`<c r="` + colName + rs + `" t="b"><v>` + strconv.Itoa(r&1) + `</v></c>`)
					}
				case 0:
					line.WriteString(`<c r="` + colName + rs + `"><v>` + strconv.Itoa((r*17)%50000) + `.12</v></c>`)
				}
			}
			line.WriteString(`</row>`)
			if _, err := sb.WriteString(line.String()); err != nil {
				tb.Fatal(err)
			}
		}
		sb.WriteString(`</sheetData>`)
		if withMerge {
			sb.WriteString(`<mergeCells count="1"><mergeCell ref="Z1:AA1"/></mergeCells>`)
		}
		sb.WriteString(`<pageMargins left="0.7" right="0.7" top="0.75" bottom="0.75" header="0.3" footer="0.3"/></worksheet>`)
		if err := sb.Flush(); err != nil {
			tb.Fatal(err)
		}
	}

	writeSheet("xl/worksheets/sheet1.xml", structured, formulas)
	writeSheet("xl/worksheets/sheet2.xml", false, 0)

	if err := z.Close(); err != nil {
		tb.Fatal(err)
	}
	if err := bw.Flush(); err != nil {
		tb.Fatal(err)
	}
	if err := f.Close(); err != nil {
		tb.Fatal(err)
	}
	return path
}

func runH1PipelineBenchmark(b *testing.B, inlineStrings bool) {
	path := buildLarge100KXLSXWithOptions(b, 100_000, 5, true, 0, inlineStrings)
	wb, err := workbook.OpenWorkbook(path)
	if err != nil {
		b.Fatal(err)
	}
	defer wb.ClearIndexes()
	f, err := workbook.OpenEditSource(path)
	if err != nil {
		b.Fatal(err)
	}
	defer f.Close()

	p0, err := openXLSXPackage(f, f.Size())
	if err != nil {
		b.Fatal(err)
	}
	b.Logf("Sheet1 XML=%.2f MB, Sheet2 XML=%.2f MB, XLSX=%.2f MB",
		float64(p0.files["xl/worksheets/sheet1.xml"].UncompressedSize64)/(1<<20),
		float64(p0.files["xl/worksheets/sheet2.xml"].UncompressedSize64)/(1<<20),
		float64(f.Size())/(1<<20))

	addr := editdoc.Address{Sheet: "Sheet1", Row: 5, Col: 3}
	edits := map[editdoc.Address]editdoc.Value{
		addr: {Kind: "number", Raw: "99999.5"},
	}

	b.ResetTimer()
	for range b.N {
		runtime.GC()
		var m0, m1 runtime.MemStats
		runtime.ReadMemStats(&m0)

		t0 := time.Now()
		layout, proof, err := InspectXLSX(b.Context(), f, wb)
		if err != nil {
			b.Fatal(err)
		}
		tInspect := time.Since(t0)

		t1 := time.Now()
		cells, err := ReadXLSXCells(b.Context(), f, layout, []editdoc.Address{addr})
		if err != nil || cells[addr].Value.Raw != "65.25" {
			b.Fatal(cells, err)
		}
		tRead := time.Since(t1)

		outDir := b.TempDir()
		outputs, err := OpenOutputs(outDir)
		if err != nil {
			b.Fatal(err)
		}
		docID := "0123456789abcdef0123456789abcdef"
		var tWrite, tVerify time.Duration
		tp := time.Now()
		art, err := outputs.Publish(b.Context(), docID, Artifact{
			Key: "2-xlsx", Revision: 2, Format: "xlsx", Name: "copy.xlsx",
		}, func(dst io.Writer, a *Artifact) (func(*os.File) error, error) {
			tw := time.Now()
			res, err := WriteXLSX(b.Context(), dst, f, layout, proof, edits, nil)
			tWrite = time.Since(tw)
			if err != nil {
				return nil, err
			}
			return func(out *os.File) error {
				tv := time.Now()
				err := VerifyXLSX(b.Context(), out, res)
				tVerify = time.Since(tv)
				return err
			}, nil
		}, func() error { return VerifySource(b.Context(), f, proof) })
		tPublish := time.Since(tp)
		_ = outputs.Close()
		if err != nil {
			b.Fatal(err)
		}

		runtime.ReadMemStats(&m1)
		allocMB := float64(m1.TotalAlloc-m0.TotalAlloc) / (1 << 20)
		b.Logf("Inspect=%v Read=%v Write=%v Verify=%v Publish=%v EditSaveVerify(R+P)=%v All(I+R+P)=%v TotalAlloc=%.1fMB OutSize=%.2fMB",
			tInspect.Round(time.Millisecond),
			tRead.Round(time.Millisecond),
			tWrite.Round(time.Millisecond),
			tVerify.Round(time.Millisecond),
			tPublish.Round(time.Millisecond),
			(tRead + tPublish).Round(time.Millisecond),
			(tInspect + tRead + tPublish).Round(time.Millisecond),
			allocMB,
			float64(art.Bytes)/(1<<20))
	}
}

func BenchmarkH1Pipeline100K(b *testing.B) {
	// 100K rows x 5 cols x 2 sheets ~= 19.65 MB XML per sheet (sharedStrings)
	runH1PipelineBenchmark(b, false)
}

func BenchmarkH1InlineStrPipeline100K(b *testing.B) {
	// 100K rows x 5 cols x 2 sheets with t="inlineStr" matching real H1 fixture
	runH1PipelineBenchmark(b, true)
}

func BenchmarkCalcBookMemory(b *testing.B) {
	// 40K rows x 5 cols x 2 sheets = 400K cells (fits within EditCalcSourceCells=500K)
	path := buildLarge100KXLSX(b, 40_000, 5, true, 100)
	wb, err := workbook.OpenWorkbook(path)
	if err != nil {
		b.Fatal(err)
	}
	defer wb.ClearIndexes()
	f, err := workbook.OpenEditSource(path)
	if err != nil {
		b.Fatal(err)
	}
	defer f.Close()
	layout, _, err := InspectXLSX(b.Context(), f, wb)
	if err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	for range b.N {
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		t0 := time.Now()
		book, err := NewCalculationBook(b.Context(), f, layout)
		if err != nil {
			b.Fatal(err)
		}
		elapsed := time.Since(t0)
		runtime.GC()
		runtime.ReadMemStats(&after)
		liveMB := float64(int64(after.HeapAlloc)-int64(before.HeapAlloc)) / (1 << 20)
		totalMB := float64(after.TotalAlloc-before.TotalAlloc) / (1 << 20)
		b.Logf("CalcBook(400K cells): elapsed=%v LiveHeap=%.1fMB TotalAlloc=%.1fMB cells=%d",
			elapsed.Round(time.Millisecond), liveMB, totalMB, len(book.cells))
		runtime.KeepAlive(book)
	}
}
