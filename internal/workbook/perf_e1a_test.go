package workbook

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/csv"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"excellens/internal/formats"
	"excellens/internal/searchtext"
)

func TestSourceLayoutV8CapturesFrozenPaneAndIgnoresNestedPanes(t *testing.T) {
	isolateTestStorage(t)
	cases := []struct {
		name    string
		xml     string
		hasPane bool
		rows    int
		cols    int
	}{
		{
			name:    "frozen_rows_and_cols",
			xml:     `<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetViews><sheetView workbookViewId="0"><pane xSplit="2" ySplit="3" topLeftCell="C4" state="frozen"/></sheetView></sheetViews><sheetData><row r="1"><c r="A1"><v>1</v></c></row></sheetData></worksheet>`,
			hasPane: true, rows: 3, cols: 2,
		},
		{
			name:    "frozenSplit_float",
			xml:     `<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetViews><sheetView workbookViewId="0"><pane xSplit="1.0" ySplit="2.0" state="frozenSplit"/></sheetView></sheetViews><sheetData><row r="1"><c r="A1"><v>1</v></c></row></sheetData></worksheet>`,
			hasPane: true, rows: 2, cols: 1,
		},
		{
			name:    "non_frozen_split",
			xml:     `<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetViews><sheetView workbookViewId="0"><pane xSplit="2400" ySplit="1200" state="split"/></sheetView></sheetViews><sheetData><row r="1"><c r="A1"><v>1</v></c></row></sheetData></worksheet>`,
			hasPane: true, rows: 0, cols: 0,
		},
		{
			name:    "no_pane_and_nested_fake_pane",
			xml:     `<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetViews><sheetView workbookViewId="0"/></sheetViews><sheetData><row r="1"><c r="A1" t="inlineStr"><is><extra><pane xSplit="4" ySplit="5" state="frozen"/></extra><t>ok</t></is></c></row></sheetData></worksheet>`,
			hasPane: false, rows: 0, cols: 0,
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
			if layout.HasPane != tc.hasPane || layout.FrozenRows != tc.rows || layout.FrozenCols != tc.cols {
				t.Fatalf("build layout pane = (%v,%d,%d), want (%v,%d,%d)",
					layout.HasPane, layout.FrozenRows, layout.FrozenCols, tc.hasPane, tc.rows, tc.cols)
			}
			// Reload from v8 sidecar cache.
			reopened, err := OpenWorkbook(file)
			if err != nil {
				t.Fatal(err)
			}
			cached, err := reopened.SourceLayout(reopened.Sheets[0], idx)
			if err != nil || !reflect.DeepEqual(layout, cached) {
				t.Fatalf("sidecar layout mismatch: got=%+v want=%+v err=%v", cached, layout, err)
			}
			// Remove v8 sidecar to verify migration scanner captures identical pane info.
			if err := os.Remove(w.sourceLayoutPath(w.Sheets[0])); err != nil {
				t.Fatal(err)
			}
			third, err := OpenWorkbook(file)
			if err != nil {
				t.Fatal(err)
			}
			migrated, err := third.SourceLayout(third.Sheets[0], idx)
			if err != nil || !reflect.DeepEqual(layout, migrated) {
				t.Fatalf("migrated layout mismatch: got=%+v want=%+v err=%v", migrated, layout, err)
			}
		})
	}
}

func TestELNROW03DenseCompactnessBackwardCompatAndOmitRef(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "dense.rows")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	writer, err := newExternalRowWriter(f)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.offsets.Close()

	// Row 1: dense unstyled text (ELNROW03 compact path)
	row1 := []string{"0001", "Alice", "", "12345.67", "北京", strings.Repeat("Z", 150), ""}
	if err := writer.row(row1); err != nil {
		t.Fatal(err)
	}
	// Row 2: zero-alloc rowBytes path
	row2 := [][]byte{[]byte("0002"), []byte("Bob"), []byte("999.00"), []byte("上海")}
	if err := writer.rowBytes(row2); err != nil {
		t.Fatal(err)
	}
	// Row 3: very sparse row (falls back to ELNROW02 indexed layout)
	sparse := make([]string, 50)
	sparse[0] = "first"
	sparse[49] = "last"
	if err := writer.row(sparse); err != nil {
		t.Fatal(err)
	}
	// Row 4: scratch-buffered styled cellsWithStyle
	styled := []externalCell{
		{Col: 1, Type: 'n', Raw: "123.45", Style: 1},
		{Col: 3, Type: 's', Raw: "formula-val", HasFormula: true, Formula: "=A4*2", SharedFormula: true},
	}
	if err := writer.cellsWithStyle(styled, 3, 0); err != nil {
		t.Fatal(err)
	}
	if err := writer.finish(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	rawFile, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(rawFile, []byte("ELNROW03")) {
		t.Fatalf("unexpected magic %q", rawFile[:8])
	}
	// Verify ELNROW03 row1 is strictly smaller than ELNROW02 encoding.
	off0 := writer.offsets.Rows()[0]
	el2Size := 1 + 5*(1+3+1) + len("0001") + len("Alice") + len("12345.67") + len("北京") + 150 + 1 // extra byte for >127 varint
	if int(off0.End-off0.Start) >= el2Size {
		t.Fatalf("ELNROW03 row not smaller than ELNROW02: got %d >= %d", off0.End-off0.Start, el2Size)
	}

	wb := &Workbook{Format: "csv"}
	idx := &SheetIndex{XMLPath: path, XMLSize: writer.count, RowIndex: NewRowIndex(writer.offsets.Rows()), MaxRow: writer.rows, MaxCol: writer.cols}
	rows, err := wb.ReadRowsWithOptionsContext(context.Background(), idx, 0, 4, 1, 50, RowReadOptions{FormatValue: true, IncludeFormula: true})
	if err != nil || len(rows) != 4 {
		t.Fatalf("read rows=%d err=%v", len(rows), err)
	}
	if len(rows[0].Cells) != 5 || rows[0].Cells[0].Ref != "A1" || rows[0].Cells[0].Raw != "0001" ||
		rows[0].Cells[2].Col != 4 || rows[0].Cells[2].Ref != "D1" || rows[0].Cells[4].Col != 6 || len(rows[0].Cells[4].Raw) != 150 {
		t.Fatalf("row1 mismatch: %+v", rows[0].Cells)
	}
	if len(rows[1].Cells) != 4 || rows[1].Cells[3].Ref != "D2" || rows[1].Cells[3].Raw != "上海" {
		t.Fatalf("row2 mismatch: %+v", rows[1].Cells)
	}
	if len(rows[2].Cells) != 2 || rows[2].Cells[0].Col != 1 || rows[2].Cells[1].Col != 50 || rows[2].Cells[1].Raw != "last" {
		t.Fatalf("row3 mismatch: %+v", rows[2].Cells)
	}
	if len(rows[3].Cells) != 2 || rows[3].Cells[1].Formula != "=A4*2" || !rows[3].Cells[1].SharedFormula {
		t.Fatalf("row4 mismatch: %+v", rows[3].Cells)
	}

	// Verify OmitRef omits Ref on both ELNROW03 dense and ELNROW02 rows.
	omitRows, err := wb.ReadRowsWithOptionsContext(context.Background(), idx, 0, 4, 1, 50, RowReadOptions{OmitRef: true, IncludeFormula: true})
	if err != nil || len(omitRows) != 4 {
		t.Fatalf("omitRef read failed: %v", err)
	}
	for ri, r := range omitRows {
		if len(r.Cells) != len(rows[ri].Cells) {
			t.Fatalf("row %d cell count mismatch", ri)
		}
		for ci, c := range r.Cells {
			if c.Ref != "" {
				t.Fatalf("row %d cell %d retained ref %q under OmitRef", ri, ci, c.Ref)
			}
			if c.Raw != rows[ri].Cells[ci].Raw || c.Col != rows[ri].Cells[ci].Col || c.Formula != rows[ri].Cells[ci].Formula {
				t.Fatalf("row %d cell %d changed under OmitRef: %+v vs %+v", ri, ci, c, rows[ri].Cells[ci])
			}
		}
	}

	// Verify legacy hand-crafted ELNROW02 record still decodes identically.
	legacyRec := []byte{1, 2, 's', 0, 0, 3, 'a', 'b', 'c'}
	legacyRow, err := wb.decodeExternalRow(legacyRec, 7, 1, 10, nil, RowReadOptions{})
	if err != nil || len(legacyRow.Cells) != 1 || legacyRow.Cells[0].Ref != "B7" || legacyRow.Cells[0].Raw != "abc" {
		t.Fatalf("legacy ELNROW02 decode failed: %+v err=%v", legacyRow, err)
	}

	// Verify corrupt ELNROW03 records are rejected even with nativeValueQuery.
	q := searchtext.CompileLower("absent")
	badDense := binary.AppendUvarint(nil, denseTextRowFlag|2)
	badDense = append(badDense, 1, 'x')
	badDense = binary.AppendUvarint(badDense, maxExternalCell+1)
	for _, opts := range []RowReadOptions{{}, {OmitRef: true}, {nativeValueQuery: &q}} {
		if _, err := wb.decodeExternalRow(badDense, 1, 1, 10, nil, opts); err == nil {
			t.Fatalf("accepted corrupt ELNROW03 with opts=%+v", opts)
		}
	}
	trailingDense := binary.AppendUvarint(nil, denseTextRowFlag|1)
	trailingDense = append(trailingDense, 1, 'a', 0)
	if _, err := wb.decodeExternalRow(trailingDense, 1, 1, 10, nil, RowReadOptions{}); err == nil {
		t.Fatal("accepted ELNROW03 with trailing bytes")
	}
}

func TestCSVUnquotedFastPathMixedParityAndInvalidUTF8Column(t *testing.T) {
	isolateTestStorage(t)
	var src bytes.Buffer
	src.Write([]byte{0xEF, 0xBB, 0xBF}) // UTF-8 BOM
	src.WriteString("id,name,amount,note\r\n")
	src.WriteString("\r\n\n") // blank lines
	for i := 1; i <= 500; i++ {
		switch i {
		case 100:
			// Quoted multiline record in the middle of unquoted lines
			src.WriteString("100,\"Quoted,Name\",\"1,234.56\",\"line1\nline2\"\r\n")
		case 250:
			// Trailing empty columns and embedded empty column
			src.WriteString("250,,0.00,\n")
		default:
			fmt.Fprintf(&src, "%06d,User%d,%d.25,plain-ascii-中文\n", i, i, i*10)
		}
	}
	// Final line without trailing newline
	src.WriteString("501,FinalUser,99.99,eof-no-nl")

	path := filepath.Join(t.TempDir(), "mixed.csv")
	if err := os.WriteFile(path, src.Bytes(), 0600); err != nil {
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

	// Reference parse using stdlib encoding/csv directly (stripping BOM).
	cr := csv.NewReader(bytes.NewReader(src.Bytes()[3:]))
	cr.FieldsPerRecord = -1
	var want [][]string
	for {
		rec, err := cr.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		want = append(want, rec)
	}
	if idx.RowCount() != len(want) {
		t.Fatalf("row count mismatch: got %d want %d", idx.RowCount(), len(want))
	}
	rows, err := wb.ReadRowsContext(context.Background(), idx, 0, idx.RowCount(), 1, 10)
	if err != nil {
		t.Fatal(err)
	}
	for i, wRec := range want {
		gotMap := make(map[int]string, len(rows[i].Cells))
		for _, c := range rows[i].Cells {
			gotMap[c.Col] = c.Raw
		}
		for col, val := range wRec {
			if gotMap[col+1] != val {
				t.Fatalf("row %d col %d mismatch: got %q want %q", i+1, col+1, gotMap[col+1], val)
			}
		}
	}

	// Verify invalid UTF-8 byte inside a large unquoted CSV reports the exact column.
	var bad bytes.Buffer
	for i := 0; i < 400; i++ {
		fmt.Fprintf(&bad, "ok%d,col2,col3\n", i)
	}
	bad.WriteString("bad,ok,")
	bad.Write([]byte{0xff, 0xfe})
	bad.WriteString("\n")
	badPath := filepath.Join(t.TempDir(), "badutf8.csv")
	if err := os.WriteFile(badPath, bad.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	badWB, err := OpenWorkbook(badPath)
	if err != nil {
		t.Fatal(err)
	}
	badWB.source.encoding = "UTF-8"
	if _, err := badWB.BuildIndex(badWB.Sheets[0], nil, nil); err == nil || !strings.Contains(err.Error(), "第 3 列含非法 UTF-8 字节") {
		t.Fatalf("expected exact column 3 invalid UTF-8 error, got: %v", err)
	}
}

func TestVisitRowRangeConcurrentShardsXLSXCSVAndODS(t *testing.T) {
	isolateTestStorage(t)

	// 1. XLSX concurrent sharded visit with formulas, SST, inlineStr, OmitRef, and Columns filter
	var sheetXML strings.Builder
	sheetXML.WriteString(`<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData>`)
	const totalRows = 800
	for r := 1; r <= totalRows; r++ {
		fmt.Fprintf(&sheetXML, `<row r="%d"><c r="A%d"><v>%d</v></c><c r="B%d" t="inlineStr"><is><t>item-%d</t></is></c><c r="C%d"><f>A%d*2</f><v>%d</v></c></row>`,
			r, r, r, r, r, r, r, r*2)
	}
	sheetXML.WriteString(`</sheetData></worksheet>`)
	xlsxFile := sourceMetadataWorkbook(t, sheetXML.String(), "")
	xlsxWB, err := OpenWorkbook(xlsxFile)
	if err != nil {
		t.Fatal(err)
	}
	xlsxIdx, err := xlsxWB.BuildIndex(xlsxWB.Sheets[0], nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	verifyShardedSum := func(t *testing.T, wb *Workbook, idx *SheetIndex, opts RowReadOptions, wantRows int, wantSumA int64) {
		t.Helper()
		const shards = 8
		var gotRows atomic.Int64
		var gotSumA atomic.Int64
		var wg sync.WaitGroup
		errCh := make(chan error, shards)
		chunk := (idx.RowCount() + shards - 1) / shards
		for s := 0; s < shards; s++ {
			start := s * chunk
			end := min(idx.RowCount(), start+chunk)
			wg.Add(1)
			go func(st, en int) {
				defer wg.Done()
				err := wb.VisitRowRangeWithOptionsContext(context.Background(), idx, st, en, opts, func(row RowData) error {
					gotRows.Add(1)
					for _, c := range row.Cells {
						if opts.OmitRef && c.Ref != "" {
							return fmt.Errorf("unexpected ref %q under OmitRef", c.Ref)
						}
						if c.Col == 1 {
							v, err := strconv.ParseInt(c.Raw, 10, 64)
							if err != nil {
								return err
							}
							gotSumA.Add(v)
						}
					}
					return nil
				})
				if err != nil {
					errCh <- err
				}
			}(start, end)
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatal(err)
		}
		if int(gotRows.Load()) != wantRows || gotSumA.Load() != wantSumA {
			t.Fatalf("sharded visit got rows=%d sum=%d, want rows=%d sum=%d", gotRows.Load(), gotSumA.Load(), wantRows, wantSumA)
		}
	}

	expectedSum := int64(totalRows) * int64(totalRows+1) / 2
	verifyShardedSum(t, xlsxWB, xlsxIdx, RowReadOptions{OmitRef: true, Columns: []int{1, 3}}, totalRows, expectedSum)
	verifyShardedSum(t, xlsxWB, xlsxIdx, RowReadOptions{FormatValue: true, IncludeFormula: true}, totalRows, expectedSum)

	// 2. CSV (ELNROW03) concurrent sharded visit
	var csvBuf bytes.Buffer
	for r := 1; r <= totalRows; r++ {
		fmt.Fprintf(&csvBuf, "%d,row-%d,%d\n", r, r, r*2)
	}
	csvWB, csvIdx := openIndexText(t, "sharded.csv", csvBuf.Bytes())
	verifyShardedSum(t, csvWB, csvIdx, RowReadOptions{OmitRef: true, Columns: []int{1}}, totalRows, expectedSum)

	// 3. ODS concurrent sharded visit across repeated runs
	odsPath := filepath.Join(t.TempDir(), "sharded.ods")
	f, err := os.Create(odsPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	e1, _ := zw.Create("mimetype")
	_, _ = e1.Write([]byte(odsMIME))
	e2, _ := zw.Create("content.xml")
	_, _ = e2.Write([]byte(`<office:document-content xmlns:office="` + odsOffice + `" xmlns:table="` + odsTable + `" xmlns:text="` + odsText + `"><office:body><office:spreadsheet><table:table table:name="S1"><table:table-row table:number-rows-repeated="400"><table:table-cell office:value-type="float" office:value="5"><text:p>5</text:p></table:table-cell></table:table-row><table:table-row table:number-rows-repeated="400"><table:table-cell office:value-type="float" office:value="7"><text:p>7</text:p></table:table-cell></table:table-row></table:table></office:spreadsheet></office:body></office:document-content>`))
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	odsWB, err := OpenWorkbook(odsPath)
	if err != nil {
		t.Fatal(err)
	}
	odsIdx, err := odsWB.BuildIndex(odsWB.Sheets[0], nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	verifyShardedSum(t, odsWB, odsIdx, RowReadOptions{Columns: []int{1}}, 800, 400*5+400*7)

	// 4. Verify clamping and cancellation
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := xlsxWB.VisitRowRangeWithOptionsContext(ctx, xlsxIdx, 0, 10, RowReadOptions{}, func(RowData) error { return nil }); err == nil {
		t.Fatal("cancelled VisitRowRange succeeded")
	}
	visited := 0
	if err := xlsxWB.VisitRowRangeWithOptionsContext(context.Background(), xlsxIdx, 500, 500, RowReadOptions{}, func(RowData) error {
		visited++
		return nil
	}); err != nil || visited != 0 {
		t.Fatalf("empty range visited=%d err=%v", visited, err)
	}
}

func TestFastXMLRowDecoderOmitRefAndHighColumnsParity(t *testing.T) {
	rowXML := `<row r="5" s="1"><c r="A5" t="s"><v>0</v></c><c r="B5" t="s"/><c r="C5"><v>42.5</v></c><c r="D5"><f t="shared" si="1"/><v>85</v></c><c r="JA5" t="inlineStr"><is><t>col261</t></is></c></row>`
	path := filepath.Join(t.TempDir(), "highcol.xml")
	if err := os.WriteFile(path, []byte(rowXML), 0600); err != nil {
		t.Fatal(err)
	}
	idx := &SheetIndex{
		XMLPath:       path,
		XMLSize:       int64(len(rowXML)),
		MaxRow:        5,
		MaxCol:        261,
		RowIndex:      NewRowIndex([]RowOffset{{Number: 5, Start: 0, End: int64(len(rowXML))}}),
		SharedAnchors: map[string]SharedFormulaAnchor{"1": {Ref: "D2", Formula: "C2*2"}},
	}
	wb := &Workbook{Styles: make([]StyleInfo, 2), Shared: []string{"SST0"}, NumFmts: map[int]string{}}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	for _, omitRef := range []bool{false, true} {
		for _, includeFormula := range []bool{false, true} {
			for _, formatValue := range []bool{false, true} {
				opts := RowReadOptions{
					FormatValue:    formatValue,
					IncludeFormula: includeFormula,
					OmitRef:        omitRef,
					Columns:        []int{1, 2, 3, 4, 261},
				}
				var cf columnFilter
				cf.initFromSlice(opts.Columns)
				opts.colFilter = &cf
				selected := map[int]struct{}{1: {}, 2: {}, 3: {}, 4: {}, 261: {}}
				want, err := wb.readRowFromFileWithOptions(f, idx, 0, 1, formats.ExcelColumns, selected, opts)
				if err != nil {
					t.Fatal(err)
				}
				got, err := wb.fastDecodeXMLRowWithOptions(f, idx, 0, 1, formats.ExcelColumns, selected, opts, []byte(rowXML))
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("parity mismatch (omitRef=%v formula=%v fmt=%v):\n got=%+v\nwant=%+v", omitRef, includeFormula, formatValue, got, want)
				}
			}
		}
	}
}

func BenchmarkUnquotedCSVBuildIndex(b *testing.B) {
	var buf bytes.Buffer
	buf.WriteString("id,dept,region,amount,currency,status,date,account,cost_center,note\n")
	for i := 1; i <= 32768; i++ {
		fmt.Fprintf(&buf, "%08d,DEPT%02d,REGION%d,%d.50,CNY,POSTED,2026-01-15,ACC%06d,CC%04d,ledger-entry-%d\n",
			i, i%20, i%5, i*17, i%9999, i%500, i)
	}
	path := filepath.Join(b.TempDir(), "unquoted.csv")
	if err := os.WriteFile(path, buf.Bytes(), 0600); err != nil {
		b.Fatal(err)
	}
	b.SetBytes(int64(buf.Len()))
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		w, err := OpenWorkbook(path)
		if err != nil {
			b.Fatal(err)
		}
		w.CacheDir = b.TempDir()
		idx, err := w.BuildIndex(w.Sheets[0], nil, nil)
		if err != nil || idx.RowCount() != 32769 {
			b.Fatalf("rows=%d err=%v", idx.RowCount(), err)
		}
		idx.ReleaseMapping()
	}
}

func BenchmarkWorksheetIndexScannerWithLayout(b *testing.B) {
	var data bytes.Buffer
	data.WriteString(`<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetViews><sheetView workbookViewId="0"><pane ySplit="1" state="frozen"/></sheetView></sheetViews><sheetData>`)
	for r := 1; r <= 1800; r++ {
		fmt.Fprintf(&data, `<row r="%d">`, r)
		for c := 1; c <= 80; c++ {
			fmt.Fprintf(&data, `<c r="%s%d"><v>%d</v></c>`, columnName(c), r, (r*c)%123456)
		}
		data.WriteString(`</row>`)
	}
	data.WriteString(`</sheetData></worksheet>`)
	source := data.Bytes()
	b.SetBytes(int64(len(source)))
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		linkStart := int64(-1)
		layout := SourceLayout{DefaultRow: 20, DefaultCol: 64, catalogue: new(worksheetCatalogueSeed)}
		rows, _, _, lastR, lastC, err := scanWorksheetWithSharedHint(bytes.NewReader(source), int64(len(source)), nil, nil, nil, &linkStart, &layout)
		if err != nil || lastR != 1800 || lastC != 80 || len(rows) != 1800 || !layout.HasPane || layout.FrozenRows != 1 {
			b.Fatalf("invalid index: %d %d %d %+v %v", lastR, lastC, len(rows), layout, err)
		}
	}
}

func BenchmarkIndexWriteLoadSIMD(b *testing.B) {
	const count = 200000
	dir := b.TempDir()
	xmlPath := filepath.Join(dir, "sheet.xml")
	idxPath := filepath.Join(dir, "sheet.idx")
	rows := make([]RowOffset, count)
	pos := int64(0)
	for i := range rows {
		rows[i] = RowOffset{Number: i + 1, Start: pos, End: pos + 64}
		pos += 64
	}
	if err := os.WriteFile(xmlPath, make([]byte, pos), 0600); err != nil {
		b.Fatal(err)
	}
	idx := &SheetIndex{
		SheetPath:      "xl/worksheets/sheet1.xml",
		XMLPath:        xmlPath,
		IndexPath:      idxPath,
		Dimension:      "A1:H200000",
		MaxRow:         count,
		MaxCol:         8,
		XMLSize:        pos,
		RowIndex:       NewRowIndex(rows),
		HyperlinkStart: -1,
	}
	b.Run("write", func(b *testing.B) {
		b.SetBytes(count * diskRowOffsetBytes)
		b.ReportAllocs()
		for b.Loop() {
			if err := saveIndex(idx); err != nil {
				b.Fatal(err)
			}
		}
	})
	if err := saveIndex(idx); err != nil {
		b.Fatal(err)
	}
	b.Run("load", func(b *testing.B) {
		b.SetBytes(count * diskRowOffsetBytes)
		b.ReportAllocs()
		for b.Loop() {
			loaded, err := loadIndex(idxPath, xmlPath, idx.SheetPath)
			if err != nil || loaded.RowCount() != count {
				b.Fatalf("load err=%v", err)
			}
		}
	})
}

func BenchmarkShardedVisitRowRange(b *testing.B) {
	wb, idx := makeViewportBenchmark(b)
	for _, shards := range []int{1, 4} {
		b.Run(fmt.Sprintf("xlsx-shards-%d", shards), func(b *testing.B) {
			b.ReportAllocs()
			opts := RowReadOptions{OmitRef: true, Columns: []int{2, 9, 25}}
			for b.Loop() {
				var wg sync.WaitGroup
				chunk := (idx.RowCount() + shards - 1) / shards
				var total atomic.Int64
				for s := 0; s < shards; s++ {
					start := s * chunk
					end := min(idx.RowCount(), start+chunk)
					wg.Add(1)
					go func(st, en int) {
						defer wg.Done()
						var local int64
						if err := wb.VisitRowRangeWithOptionsContext(context.Background(), idx, st, en, opts, func(row RowData) error {
							local += int64(len(row.Cells))
							return nil
						}); err != nil {
							b.Error(err)
						}
						total.Add(local)
					}(start, end)
				}
				wg.Wait()
				if total.Load() != int64(idx.RowCount()*3) {
					b.Fatalf("total=%d", total.Load())
				}
			}
		})
	}
}
