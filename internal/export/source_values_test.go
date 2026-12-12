package export

import (
	"bytes"
	"io"
	"strings"
	"testing"

	"excellens/internal/formats"
	"excellens/internal/workbook"
)

func exportCellsAtRow7(t *testing.T, cells string) (*workbook.Workbook, Selection) {
	t.Helper()
	file := conditionalSnapshotSource(t, exportTestStorage(t), "<styleSheet/>", []string{
		`<worksheet><sheetData><row r="7">` + cells + `</row></sheetData></worksheet>`,
	}, nil)
	wb, err := workbook.OpenWorkbook(file)
	if err != nil {
		t.Fatal(err)
	}
	sheet := wb.Sheets[0]
	idx, err := wb.BuildIndex(sheet, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(idx.ReleaseMapping)
	return wb, Selection{Sheet: sheet, Index: idx, FirstRow: 1, LastRow: 7, FirstCol: 2, LastCol: 2, Compact: true, Filtered: true, RowNumbers: []int{5, 7}}
}

func TestMissingFormulaResultInSparseExport(t *testing.T) {
	wb, s := exportCellsAtRow7(t, `<c r="B7" t="b"><f>2=2</f></c><c r="C7" t="b"><f>2=1</f><v>0</v></c>`)
	for _, mode := range []string{"values", "display"} {
		for _, format := range []string{"xlsx", "csv", "tsv", "zipcsv", "html"} {
			o := Options{Format: format, Mode: mode}
			err := Write(t.Context(), io.Discard, wb, []Selection{s}, o, nil)
			if err == nil || !strings.Contains(err.Error(), "Data1!B7") || !strings.Contains(err.Error(), "JSONL") {
				t.Errorf("%s/%s lost missing result: %v", format, mode, err)
			}
			if format == "csv" || format == "tsv" || format == "html" {
				_, err = writeResumeWindow(t.Context(), io.Discard, wb, s, 1, 1, o)
				if err == nil || !strings.Contains(err.Error(), "Data1!B7") {
					t.Errorf("resumed %s/%s lost missing result: %v", format, mode, err)
				}
			}
		}
	}
	var out bytes.Buffer
	if err := Write(t.Context(), &out, wb, []Selection{s}, Options{Format: "jsonl", Mode: "values"}, nil); err != nil || !strings.Contains(out.String(), `"cacheMissing":true`) || !strings.Contains(out.String(), `"ref":"B7"`) || !strings.Contains(out.String(), `"formula":"=2=2"`) {
		t.Fatal(out.String(), err)
	}
	out.Reset()
	s.FirstCol, s.LastCol = 3, 3
	if err := Write(t.Context(), &out, wb, []Selection{s}, Options{Format: "csv", Mode: "values"}, nil); err != nil || out.String() != "\r\nFALSE\r\n" {
		t.Fatal("valid FALSE and blank row", out.String(), err)
	}
}

func TestXLSXCellTextLimitUsesUTF16AndSourceAddress(t *testing.T) {
	exact := strings.Repeat("字", formats.ExcelCellTextUnits-2) + "😀"
	wb, s := exportCellsAtRow7(t, `<c r="B7" t="inlineStr"><is><t>`+exact+`</t></is></c><c r="C7" t="inlineStr"><is><t>`+exact+`x</t></is></c>`)
	opts := Options{Format: "xlsx", Mode: "values"}
	if err := Write(t.Context(), io.Discard, wb, []Selection{s}, opts, nil); err != nil {
		t.Fatal(err)
	}
	s.FirstCol, s.LastCol = 3, 3
	for _, mode := range []string{"values", "display"} {
		opts.Mode = mode
		if err := Write(t.Context(), io.Discard, wb, []Selection{s}, opts, nil); err == nil || !strings.Contains(err.Error(), "Data1!C7") {
			t.Errorf("oversized %s accepted or wrong coordinate: %v", mode, err)
		}
	}
	var out bytes.Buffer
	if err := Write(t.Context(), &out, wb, []Selection{s}, Options{Format: "csv", Mode: "values"}, nil); err != nil || out.String() != "\r\n"+exact+"x\r\n" {
		t.Fatal("text fallback changed", out.Len(), err)
	}
}
