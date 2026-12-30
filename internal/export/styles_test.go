package export

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/xml"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"excellens/internal/workbook"
)

func exportTestStorage(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for _, key := range []string{"LOCALAPPDATA", "APPDATA", "XDG_CACHE_HOME", "XDG_CONFIG_HOME"} {
		t.Setenv(key, root)
	}
	return root
}

func exportReopen(t *testing.T, wb *workbook.Workbook, s Selection, styled bool, file string) (*workbook.Workbook, []workbook.RowData) {
	t.Helper()
	var out bytes.Buffer
	if err := Write(context.Background(), &out, wb, []Selection{s}, Options{Format: "xlsx", Mode: "values", Styles: styled}, nil); err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(out.Bytes()), int64(out.Len()))
	if err != nil {
		t.Fatal(err)
	}
	// Read every part to EOF (CRC) and parse every XML token independently of
	// workbook's optimized cell reader.
	for _, entry := range zr.File {
		r, err := entry.Open()
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(r)
		r.Close()
		if err != nil {
			t.Fatal(err)
		}
		d := xml.NewDecoder(bytes.NewReader(raw))
		for {
			_, err := d.Token()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatalf("%s: %v", entry.Name, err)
			}
		}
	}
	if err := os.WriteFile(file, out.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	reopened, err := workbook.OpenWorkbook(file)
	if err != nil {
		t.Fatal(err)
	}
	idx, err := reopened.BuildIndex(reopened.Sheets[0], nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := reopened.ReadRows(idx, 0, 10, 1, 10)
	if err != nil {
		t.Fatal(err)
	}
	return reopened, rows
}

func TestHTMLXLSExportReopensWithValidStylesAndExactText(t *testing.T) {
	root := exportTestStorage(t)
	path := filepath.Join(root, "source.xls")
	text := `<html><style>.head{font-family:宋体;font-size:9pt;color:#123456;background:#e1f5ff;font-weight:bold;text-align:center;border:1px solid blue}.money{text-align:right;font-style:italic;border-bottom:3px double #ff0000}</style><table><tr><td class="head">金额</td><td class="head">编号</td></tr><tr><td class="money">1,234.500001</td><td style="text-decoration:underline">00012345678901234567</td></tr></table></html>`
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	wb, err := workbook.OpenWorkbook(path)
	if err != nil {
		t.Fatal(err)
	}
	idx, err := wb.BuildIndex(wb.Sheets[0], nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	s := Selection{Sheet: wb.Sheets[0], Index: idx, FirstRow: 1, LastRow: 2, FirstCol: 1, LastCol: 2}
	for _, styled := range []bool{true, false} {
		got, rows := exportReopen(t, wb, s, styled, filepath.Join(root, "result-"+map[bool]string{true: "styled", false: "plain"}[styled]+".xlsx"))
		if len(rows) != 2 || rows[1].Cells[0].Raw != "1,234.500001" || rows[1].Cells[1].Raw != "00012345678901234567" {
			t.Fatal("export changed financial text", rows)
		}
		for _, row := range rows {
			for _, c := range row.Cells {
				if c.Style < 0 || c.Style >= len(got.Styles) {
					t.Fatalf("invalid style reference %d/%d", c.Style, len(got.Styles))
				}
			}
		}
		if !styled {
			if len(got.Styles) != 1 {
				t.Fatal("unrequested palette exported")
			}
			continue
		}
		header := got.VisualStyles[rows[0].Cells[0].Style]
		if !header.Bold || header.FontName != "宋体" || header.FontSize != 9 || header.Color != "#123456" || header.Background != "#E1F5FF" || header.Horizontal != "center" || !strings.Contains(header.BorderLeft, "#0000FF") {
			t.Fatalf("header style lost: %+v", header)
		}
		amount := got.VisualStyles[rows[1].Cells[0].Style]
		if !amount.Italic || amount.Horizontal != "right" || !strings.Contains(amount.BorderBottom, "double #FF0000") {
			t.Fatalf("amount style lost: %+v", amount)
		}
		if !got.VisualStyles[rows[1].Cells[1].Style].Underline {
			t.Fatal("text underline lost")
		}
	}
}

func TestNativeExportPreservesNumberFormatsAndDate1904(t *testing.T) {
	root := exportTestStorage(t)
	for _, conditional := range []bool{false, true} {
		path := filepath.Join(t.TempDir(), "source.xls")
		writeNativeExportSource(t, path, conditional)
		wb, err := workbook.OpenWorkbook(path)
		if err != nil {
			t.Fatal(err)
		}
		idx, err := wb.BuildIndex(wb.Sheets[0], nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		s := Selection{Sheet: wb.Sheets[0], Index: idx, FirstRow: 1, LastRow: 1, FirstCol: 1, LastCol: 3}
		got, rows := exportReopen(t, wb, s, true, filepath.Join(root, "numeric.xlsx"))
		wantStyles, fill := 4, ""
		if conditional {
			wantStyles, fill = 5, "#00FF00"
		}
		if !got.Date1904 || len(got.Styles) != wantStyles || got.NumFmts[164] != `0.0000 "CNY"` || rows[0].Cells[0].Raw != "1.25" || rows[0].Cells[0].Display != "1.2500 CNY" || rows[0].Cells[1].Display != "25.00%" || rows[0].Cells[2].Display != "1904-01-02" {
			t.Fatalf("numeric/date format changed: %+v %+v", rows, got.Styles)
		}
		if actual := got.VisualStyles[rows[0].Cells[0].Style].Background; actual != fill {
			t.Fatalf("reopened A1 fill %q, want %q", actual, fill)
		}
	}
}

// A real BIFF8 source exercises both the native style palette and the
// worksheet-bound CF reader. One regular 4 KiB stream, directory and FAT.
func writeNativeExportSource(t *testing.T, path string, conditional bool) {
	t.Helper()
	le := binary.LittleEndian
	var stream []byte
	record := func(id uint16, data []byte) {
		stream = le.AppendUint16(stream, id)
		stream = le.AppendUint16(stream, uint16(len(data)))
		stream = append(stream, data...)
	}
	record(0x0809, []byte{0, 6, 5, 0})
	record(0x0022, []byte{1, 0})
	const code = `0.0000 "CNY"`
	record(0x041e, append([]byte{164, 0, byte(len(code)), 0, 0}, code...))
	for _, id := range []byte{0, 164, 10, 14} {
		xf := make([]byte, 20)
		xf[2] = id
		record(0x00e0, xf)
	}
	offset := len(stream) + 4
	record(0x0085, append([]byte{0, 0, 0, 0, 0, 0, 4, 0}, "Data"...))
	record(0x000a, nil)
	le.PutUint32(stream[offset:], uint32(len(stream)))
	record(0x0809, []byte{0, 6, 0x10, 0})
	for i, v := range []float64{1.25, .25, 1} {
		record(0x0203, le.AppendUint64([]byte{0, 0, byte(i), 0, byte(i + 1), 0}, math.Float64bits(v)))
	}
	if conditional {
		header := make([]byte, 22)
		header[0], header[12] = 1, 1
		record(0x01b0, header)
		record(0x01b1, []byte{1, 5, 3, 0, 0, 0, 0xff, 0xff, 0x3b, 0xa0, 2, 0x80, 0, 0, 0xc0, 5, 0x1e, 1, 0})
	}
	record(0x000a, nil)
	const free, end, fat = uint32(0xffffffff), uint32(0xfffffffe), uint32(0xfffffffd)
	out := make([]byte, 11*512)
	copy(out, []byte{0xd0, 0xcf, 0x11, 0xe0, 0xa1, 0xb1, 0x1a, 0xe1})
	for at, v := range map[int]uint16{24: 0x3e, 26: 3, 28: 0xfffe, 30: 9, 32: 6} {
		le.PutUint16(out[at:], v)
	}
	for at, v := range map[int]uint32{44: 1, 48: 8, 56: 4096, 60: end, 68: end, 76: 9} {
		le.PutUint32(out[at:], v)
	}
	for at := 80; at < 512; at += 4 {
		le.PutUint32(out[at:], free)
	}
	copy(out[512:], stream)
	for i, name := range []string{"Root Entry", "Workbook"} {
		d := out[9*512+i*128:]
		for j, c := range name {
			le.PutUint16(d[2*j:], uint16(c))
		}
		le.PutUint16(d[64:], uint16(2*len(name)+2))
		d[66], d[67] = []byte{5, 2}[i], 1
		for _, at := range []int{68, 72, 76} {
			le.PutUint32(d[at:], free)
		}
		if i == 0 {
			le.PutUint32(d[76:], 1)
			le.PutUint32(d[116:], end)
		} else {
			le.PutUint64(d[120:], 4096)
		}
	}
	table := out[10*512:]
	for i := 0; i < 128; i++ {
		v := free
		switch {
		case i < 7:
			v = uint32(i + 1)
		case i < 9:
			v = end
		case i == 9:
			v = fat
		}
		le.PutUint32(table[i*4:], v)
	}
	if err := os.WriteFile(path, out, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestXLSXExportRejectsUnrepresentableSourceCoordinates(t *testing.T) {
	s := Selection{Index: &workbook.SheetIndex{XMLPath: "ledger.rows"}, FirstRow: 1048580, LastRow: 1048585, FirstCol: 1, LastCol: 1}
	if err := Validate(Options{Format: "xlsx", Mode: "values"}, []Selection{s}); err == nil {
		t.Fatal("invalid Excel row numbers accepted")
	}
	s.Compact = true
	if err := Validate(Options{Format: "xlsx", Mode: "values"}, []Selection{s}); err != nil {
		t.Fatal(err)
	}
}
