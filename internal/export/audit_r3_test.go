package export

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"excellens/internal/workbook"
)

func xlsbRec(dst []byte, typ uint16, body []byte) []byte {
	dst = binary.AppendUvarint(dst, uint64(typ))
	dst = binary.AppendUvarint(dst, uint64(len(body)))
	return append(dst, body...)
}

func xlsbWide(dst []byte, text string) []byte {
	dst = binary.LittleEndian.AppendUint32(dst, uint32(len(text)))
	for _, ch := range text {
		dst = binary.LittleEndian.AppendUint16(dst, uint16(ch))
	}
	return dst
}

func TestAuditR3WithoutNumberFormatColorsAndClippedArrayMember(t *testing.T) {
	// 1. Backslash inside quotes must not invert quote state: "[Red]" inside quotes stays, [Blue] outside quotes is stripped.
	got, changed := withoutNumberFormatColors(`"a\";"[Red]";[Blue]0`)
	if !changed || got != `"a\";"[Red]";0` {
		t.Fatalf("withoutNumberFormatColors quote/backslash = (%q, %v), want (\"\\\"a\\\\\\\";\\\"[Red]\\\";0\", true)", got, changed)
	}

	// 2. Partial-range formula export that clips out an XLSB array formula's top-left anchor must reject orphaned members.
	root := exportTestStorage(t)
	xlsbPath := filepath.Join(root, "array.xlsb")

	// Build workbook.bin + sheet1.bin with 1x2 array formula A1:B1 = 2+3 (=5).
	books := xlsbRec(nil, 131, nil) // brtBeginBook
	bound := binary.LittleEndian.AppendUint32(make([]byte, 4), 1)
	bound = xlsbWide(xlsbWide(bound, "rId1"), "S1")
	books = xlsbRec(books, 156, bound) // brtBundleSh
	books = xlsbRec(books, 132, nil)   // brtEndBook

	fmlaCell := func(col uint32, val float64) []byte {
		var b []byte
		b = binary.LittleEndian.AppendUint32(b, col)
		b = binary.LittleEndian.AppendUint32(b, 0) // style=0
		b = binary.LittleEndian.AppendUint64(b, math.Float64bits(val))
		b = append(b, 0, 0) // grbitFmla
		// ptgExp (0x01) tokens = 5 bytes (0x01 + u32(row=0)), extra = 4 bytes (u32(col=0))
		ptgExp := []byte{0x01, 0, 0, 0, 0}
		b = binary.LittleEndian.AppendUint32(b, uint32(len(ptgExp)))
		b = append(b, ptgExp...)
		b = binary.LittleEndian.AppendUint32(b, 4)
		b = append(b, 0, 0, 0, 0)
		return b
	}

	var arrRec []byte
	// UncheckedRfX: r1=0, r2=0, c1=0, c2=1 (A1:B1)
	arrRec = binary.LittleEndian.AppendUint32(arrRec, 0)
	arrRec = binary.LittleEndian.AppendUint32(arrRec, 0)
	arrRec = binary.LittleEndian.AppendUint32(arrRec, 0)
	arrRec = binary.LittleEndian.AppendUint32(arrRec, 1)
	arrRec = append(arrRec, 0)                   // flags
	toks := []byte{0x1E, 2, 0, 0x1E, 3, 0, 0x03} // 2+3
	arrRec = binary.LittleEndian.AppendUint32(arrRec, uint32(len(toks)))
	arrRec = append(arrRec, toks...)
	arrRec = binary.LittleEndian.AppendUint32(arrRec, 0)

	sheet := xlsbRec(nil, 129, nil)             // brtBeginSheet
	sheet = xlsbRec(sheet, 145, nil)            // brtBeginSheetData
	sheet = xlsbRec(sheet, 0, make([]byte, 17)) // brtRowHdr row 0
	sheet = xlsbRec(sheet, 9, fmlaCell(0, 5))   // brtFmlaNum A1
	sheet = xlsbRec(sheet, 426, arrRec)         // brtArrFmla A1:B1
	sheet = xlsbRec(sheet, 9, fmlaCell(1, 5))   // brtFmlaNum B1 (member)
	sheet = xlsbRec(sheet, 146, nil)            // brtEndSheetData
	sheet = xlsbRec(sheet, 130, nil)            // brtEndSheet

	f, err := os.Create(xlsbPath)
	if err != nil {
		t.Fatal(err)
	}
	const relType = `http://schemas.openxmlformats.org/officeDocument/2006/relationships/`
	zw := zip.NewWriter(f)
	for name, raw := range map[string][]byte{
		"_rels/.rels":                []byte(`<Relationships><Relationship Id="rId1" Type="` + relType + `officeDocument" Target="xl/workbook.bin"/></Relationships>`),
		"xl/_rels/workbook.bin.rels": []byte(`<Relationships><Relationship Id="rId1" Type="` + relType + `worksheet" Target="worksheets/sheet1.bin"/></Relationships>`),
		"xl/workbook.bin":            books,
		"xl/worksheets/sheet1.bin":   sheet,
	} {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write(raw)
	}
	_ = zw.Close()
	_ = f.Close()

	wb, err := workbook.OpenWorkbook(xlsbPath)
	if err != nil {
		t.Fatal(err)
	}
	idx, err := wb.BuildIndex(wb.Sheets[0], nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(idx.ReleaseMapping)

	// Full range A1:B1 succeeds.
	var okBuf bytes.Buffer
	fullSel := Selection{Sheet: wb.Sheets[0], Index: idx, FirstRow: 1, LastRow: 1, FirstCol: 1, LastCol: 2}
	if err := Write(context.Background(), &okBuf, wb, []Selection{fullSel}, Options{Format: "xlsx", Mode: "formula"}, nil); err != nil {
		t.Fatalf("full array range A1:B1 should succeed: %v", err)
	}

	// Clipped range B1:B1 (missing anchor A1) must fail instead of silently downgrading B1 to a constant.
	var badBuf bytes.Buffer
	clippedSel := Selection{Sheet: wb.Sheets[0], Index: idx, FirstRow: 1, LastRow: 1, FirstCol: 2, LastCol: 2}
	err = Write(context.Background(), &badBuf, wb, []Selection{clippedSel}, Options{Format: "xlsx", Mode: "formula"}, nil)
	if err == nil || !strings.Contains(err.Error(), "数组范围超出导出区域") {
		t.Fatalf("expected clipped array member error, got %v", err)
	}
}
