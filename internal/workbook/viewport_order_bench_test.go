package workbook

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Each cell has its own payload. Only the formatting repeats, as it does in
// exported tables with emphasized identifiers and annotations.
func BenchmarkVariedRichViewport(b *testing.B) {
	var xml strings.Builder
	var offsets []RowOffset
	for row := 1; row <= 80; row++ {
		start := xml.Len()
		fmt.Fprintf(&xml, `<row r="%d">`, row)
		for col := 1; col <= 8; col++ {
			ref := fmt.Sprintf("%s%d", ColumnName(col), row)
			fmt.Fprintf(&xml, `<c r="%s" t="inlineStr"><is><r><rPr><b/><color rgb="FF1255AA"/></rPr><t>%s</t></r><r><rPr><b val="0"/></rPr><t>备注😀</t></r></is></c>`, ref, ref)
		}
		xml.WriteString(`</row>`)
		offsets = append(offsets, RowOffset{Number: row, Start: int64(start), End: int64(xml.Len())})
	}
	idx := &SheetIndex{XMLPath: filepath.Join(b.TempDir(), "varied.xml"), XMLSize: int64(xml.Len()), RowIndex: NewRowIndex(offsets)}
	if err := os.WriteFile(idx.XMLPath, []byte(xml.String()), 0600); err != nil {
		b.Fatal(err)
	}
	w := &Workbook{}
	for b.Loop() {
		got, err := w.ReadRowsWithOptionsContext(b.Context(), idx, 0, 80, 1, 8, RowReadOptions{RichText: true})
		if err != nil || len(got) != 80 || len(got[79].Cells) != 8 {
			b.Fatal("incomplete viewport", err)
		}
		cell := got[79].Cells[7]
		if cell.Raw != "H80备注😀" || cell.RichText == nil || len(cell.RichText.Runs) != 2 || cell.RichText.Runs[1].End != 7 {
			b.Fatal(cell)
		}
	}
}

func BenchmarkOrderedViewport(b *testing.B) {
	w, idx := makeViewportBenchmark(b)
	for _, step := range []int{1, -1, 3, -3} {
		b.Run(fmt.Sprintf("step_%d", step), func(b *testing.B) {
			rows := make([]int, 80)
			for i := range rows {
				rows[i] = 3000 + i*step
			}
			for b.Loop() {
				got, err := w.ReadRowsByIndicesWithOptionsContext(b.Context(), idx, rows, 1, 2, RowReadOptions{})
				if err != nil || len(got) != len(rows) {
					b.Fatal("incomplete viewport", err)
				}
				for i, r := range got {
					if r.Number != rows[i]+1 || len(r.Cells) != 2 || r.Cells[1].Col != 2 {
						b.Fatal("incorrect source row", i, r.Number)
					}
				}
			}
		})
	}
}
