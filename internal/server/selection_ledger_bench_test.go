package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// One indexed source, no browser or network. The status case includes request
// decoding and JSON delivery. Other cases measure their production readers.
func BenchmarkSelectionLedger(b *testing.B) {
	root := b.TempDir()
	for _, k := range []string{"APPDATA", "LOCALAPPDATA", "XDG_CONFIG_HOME", "XDG_CACHE_HOME"} {
		b.Setenv(k, root)
	}
	const rows = 50000
	var data strings.Builder
	for i := range rows {
		fmt.Fprintf(&data, "9007199254740993.125,9007199254740993.115,%08d\r\n", i)
	}
	path := filepath.Join(root, "selection.csv")
	if err := os.WriteFile(path, []byte(data.String()), 0600); err != nil {
		b.Fatal(err)
	}
	a, err := New()
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(a.Close)
	if err = a.OpenPath(path); err != nil {
		b.Fatal(err)
	}
	w := a.currentWorkbook()
	meta := w.Sheets[0]
	idx, err := w.BuildIndex(meta, nil, nil)
	if err != nil {
		b.Fatal(err)
	}
	view, err := newSelectionRowView(idx, nil, 0)
	if err != nil {
		b.Fatal(err)
	}
	plan, err := view.plan(1, rows, 0, 0)
	if err != nil {
		b.Fatal(err)
	}
	req := selectionStatRequest{Sheet: meta.Name, Ranges: []selectionStatRect{{Start: "A1", End: "C50000"}}}
	body, err := json.Marshal(req)
	if err != nil {
		b.Fatal(err)
	}
	const sum = "900719925474099312000"
	b.Run("status", func(b *testing.B) {
		for b.Loop() {
			r := httptest.NewRequest("POST", "/api/selection/stats", bytes.NewReader(body))
			out := httptest.NewRecorder()
			a.handleSelectionStats(out, r)
			var got selectionStatResult
			if out.Code != 200 || json.Unmarshal(out.Body.Bytes(), &got) != nil || got.Total != rows*3 || got.Number != rows*2 || got.Sum != sum {
				b.Fatal(out.Code, out.Body.String())
			}
		}
	})
	b.Run("quick-paired", func(b *testing.B) {
		for b.Loop() {
			got, err := readSelectionQuick(b.Context(), w, plan, 1, 3, selectionQuickRequest{Minuend: 1, Subtrahend: 2})
			if err != nil || got.Difference.Paired != rows || got.Difference.Summary.Sum != "500" || got.Columns[2].Counts.Number != 0 || got.Columns[0].Summary.MinimumRow != 1 {
				b.Fatal("paired summary mismatch", err)
			}
		}
	})
	b.Run("profile", func(b *testing.B) {
		for b.Loop() {
			got, err := readProfile(b.Context(), w, idx, profileRequest{Start: "A1", End: "C50000"}, plan.Rows(), rows, 1, 3)
			if err != nil || got.Number != rows*2 || got.SumExact != sum || got.Text != rows {
				b.Fatal("profile mismatch", err)
			}
		}
	})
}
