package server

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"excellens/internal/analysis"
	"excellens/internal/workbook"
)

// Measures the workbook adapter and the production cross-tab executor together.
func BenchmarkLedgerSixMetrics(b *testing.B) {
	root := b.TempDir()
	for _, k := range []string{"APPDATA", "LOCALAPPDATA", "XDG_CONFIG_HOME", "XDG_CACHE_HOME"} {
		b.Setenv(k, root)
	}
	path := filepath.Join(root, "ledger.csv")
	f, err := os.Create(path)
	if err != nil {
		b.Fatal(err)
	}
	out := bufio.NewWriter(f)
	if _, err := fmt.Fprintln(out, "id,group,batch,amount,memo"); err != nil {
		b.Fatal(err)
	}
	for i := range 100000 {
		if _, err := fmt.Fprintf(out, "%08d,Group%d,Batch%d,9007199254740993.125,entry\n", i, i%4, i/4%2); err != nil {
			b.Fatal(err)
		}
	}
	if err := out.Flush(); err != nil {
		b.Fatal(err)
	}
	if err := f.Close(); err != nil {
		b.Fatal(err)
	}
	wb, err := workbook.OpenWorkbook(path)
	if err != nil {
		b.Fatal(err)
	}
	meta := wb.Sheets[0]
	idx, err := wb.BuildIndex(meta, nil, nil)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(idx.ReleaseMapping)
	q := analysis.Query{Source: "wb:" + meta.Name, HeaderRow: 1, Rows: []string{"C2"}, Columns: []string{"C3"}, Precision: 3}
	for _, fn := range []string{"sum", "average", "min", "max", "count", "distinct"} {
		q.Metrics = append(q.Metrics, analysis.Metric{Field: "C4", Aggregate: fn})
	}
	a := &App{}
	src, err := a.source(wb, q.Source, 1)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		result, err := src.runSharded(b.Context(), q, nil, false, nil)
		if err != nil || result.Included != 100000 || result.MetricGrand[0].Exact != "900719925474099312500" {
			b.Fatal("incorrect grouped ledger", err, result.Included)
		}
	}
}
