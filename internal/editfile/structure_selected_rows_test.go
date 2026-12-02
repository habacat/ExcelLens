package editfile

import (
	"archive/zip"
	"bytes"
	"excellens/internal/workbook"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"excellens/internal/editdoc"
	"excellens/internal/formats"
)

func TestSelectedRowDeletionMatchesSurvivingCoordinates(t *testing.T) {
	deleted := []int{2, 3, 5, 9, 10, 12}
	a := axisEdit{Structure: editdoc.Structure{Kind: "deleteRecords", TargetRows: deleted}, rows: true, action: "delete", limit: formats.ExcelRows}
	position := make(map[int]int)
	for n := 1; n <= 16; n++ {
		if !slices.Contains(deleted, n) {
			position[n] = len(position) + 1
		}
		if a.point(n) != position[n] {
			t.Fatalf("row %d: got %d, want %d", n, a.point(n), position[n])
		}
	}
	for lo := 1; lo <= 16; lo++ {
		for hi := lo; hi <= 16; hi++ {
			var survivors []int
			for n := lo; n <= hi; n++ {
				if pos := position[n]; pos != 0 {
					survivors = append(survivors, pos)
				}
			}
			first, last, err := a.interval(lo, hi)
			if err != nil {
				t.Fatal(err)
			}
			left, right := 0, 0
			if len(survivors) > 0 {
				left, right = survivors[0], survivors[len(survivors)-1]
			}
			if first != left || last != right || a.changesMembers(lo, hi) != (len(survivors) < hi-lo+1) {
				t.Fatalf("range %d:%d -> %d:%d, survivors %v", lo, hi, first, last, survivors)
			}
		}
	}
}

func TestNoncontiguousDeleteRewritesDataAndFormulaOnce(t *testing.T) {
	isolateEditFileStorage(t)
	file := writeEditBook(t, func(parts map[string]string) {
		parts["xl/worksheets/sheet1.xml"] = `<worksheet xmlns="` + mainNS + `"><sheetData><row r="1"><c r="A1" t="inlineStr"><is><t>n</t></is></c></row><row r="2"><c r="A2"><v>7</v></c></row><row r="3"><c r="A3"><v>11</v></c></row><row r="4"><c r="A4"><v>19</v></c></row><row r="5"><c r="A5"><v>23</v></c></row><row r="6"><c r="B6"><f>SUM(A2:A5)</f><v>60</v></c></row></sheetData></worksheet>`
	})
	original, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	src, err := workbook.OpenEditSource(file)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	var output bytes.Buffer
	receipt, err := RewriteStructure(t.Context(), &output, src, editdoc.Structure{Sheet: "数据", Kind: "deleteRecords", TargetRows: []int{2, 4}})
	if err != nil {
		t.Fatal(err)
	}
	archive, err := zip.NewReader(bytes.NewReader(output.Bytes()), int64(output.Len()))
	if err != nil {
		t.Fatal(err)
	}
	if err = receipt.Verify(t.Context(), archive); err != nil {
		t.Fatal(err)
	}
	saved := filepath.Join(t.TempDir(), "saved.xlsx")
	if err = os.WriteFile(saved, output.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	wb, err := workbook.OpenWorkbook(saved)
	if err != nil {
		t.Fatal(err)
	}
	idx, err := wb.BuildIndex(wb.Sheets[0], nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := wb.ReadRows(idx, 0, 4, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 4 || rows[1].Cells[0].Raw != "11" || rows[2].Cells[0].Raw != "23" || strings.TrimPrefix(rows[3].Cells[0].Formula, "=") != "SUM(A2:A3)" || !rows[3].Cells[0].CacheMissing {
		t.Fatalf("unexpected new sheet: %+v", rows)
	}
	after, err := os.ReadFile(file)
	if err != nil || !bytes.Equal(after, original) {
		t.Fatal("input changed", err)
	}
}
