package workbook

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"excellens/internal/formats"
	"excellens/internal/searchtext"
)

// The long common tail exposes repeated case conversion during sorting.
// Repeated negatives exercise a search beyond the bounded initial list.
func BenchmarkDistinctOptions(b *testing.B) {
	for _, test := range []struct {
		name                   string
		rows, different, width int
		query                  string
		want                   int
	}{
		{"Long", 2000, 2000, 5000, "", 2000},
		{"RepeatedMiss", 100000, 100, 256, "σ", 0},
		{"Ordinary", 100000, 100, 16, "", 100},
	} {
		b.Run(test.name, func(b *testing.B) {
			f, err := os.CreateTemp(b.TempDir(), "options-*.rows")
			if err != nil {
				b.Fatal(err)
			}
			writer, err := newExternalRowWriter(f)
			if err != nil {
				b.Fatal(err)
			}
			defer writer.offsets.Close()
			for i := range test.rows {
				value := fmt.Sprintf("X%04d%s", (i*997)%test.different, strings.Repeat("a", test.width-5))
				if err := writer.row([]string{value}); err != nil {
					b.Fatal(err)
				}
			}
			if err := writer.finish(); err != nil {
				b.Fatal(err)
			}
			if err := f.Close(); err != nil {
				b.Fatal(err)
			}
			idx := &SheetIndex{XMLPath: f.Name(), XMLSize: writer.count, RowIndex: NewRowIndex(writer.offsets.Rows()), MaxRow: writer.rows, MaxCol: writer.cols}
			w := &Workbook{}
			defer w.clearColumnCache()
			var match func(string) bool
			if test.query != "" {
				q := searchtext.CompileLower(test.query)
				match = q.Contains
			}
			for _, cold := range []bool{true, false} {
				b.Run(map[bool]string{true: "Cold", false: "Warm"}[cold], func(b *testing.B) {
					if !cold {
						if _, _, err := w.SearchColumnValues(idx, 1, 0, formats.FilterSetValues, nil, match); err != nil {
							b.Fatal(err)
						}
					}
					b.ReportAllocs()
					for b.Loop() {
						if cold {
							w.clearColumnCache()
						}
						items, truncated, err := w.SearchColumnValues(idx, 1, 0, formats.FilterSetValues, nil, match)
						if err != nil || truncated || len(items) != test.want || len(items) > 0 && items[0].Count != test.rows/test.different {
							b.Fatal(len(items), truncated, err)
						}
					}
				})
			}
		})
	}
}
