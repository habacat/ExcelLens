package workbook

import (
	"fmt"
	"strings"
	"testing"
)

func BenchmarkSearchLedgerQueries(b *testing.B) {
	const n = 300000
	w, idx := makeScaleCSV(b, n)
	var list []string
	for i := range 96 {
		list = append(list, fmt.Sprintf("Division%d", i))
	}
	list = append(list, "North")
	for _, tc := range []struct {
		name, query, mode       string
		count, start, step, col int
	}{
		{"advanced-columns", `[Region]="North" AND [Status]="Open"`, "advanced", n / 100, 100, 100, 2},
		{"advanced-membership", `B IN (` + strings.Join(list, ",") + `) AND C="Open"`, "advanced", n / 100, 100, 100, 2},
		{"advanced-tail", `[Note]:"Audit-Tail-End-Marker"`, "advanced", 1, n, 0, 8},
		{"value-tail", "audit-tail-end-marker", "value", 1, n, 0, 8},
		{"value-sparse", "North", "value", n / 10, 10, 10, 2},
		{"value-dense", "费用报销", "value", n - 2, 2, 1, 8},
	} {
		b.Run(tc.name, func(b *testing.B) {
			for b.Loop() {
				rows, hits := 0, 0
				err := w.StreamSearchCheckpoints(b.Context(), idx, "CSV", tc.query, tc.mode, 0, func(hit SearchResult) error {
					if hit.Row != tc.start+hits*tc.step || hit.Col != tc.col || hit.Ref == "" || hit.Value == "" {
						b.Fatal(hit)
					}
					hits++
					return nil
				}, func(next int, complete bool) error {
					if rows >= next || complete != (next == n) {
						b.Fatal(rows, next, complete)
					}
					rows = next
					return nil
				}, nil)
				if err != nil || hits != tc.count || rows != n {
					b.Fatal(hits, rows, err)
				}
			}
		})
	}
}
