package analysis

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestDailyWorkspaceLoadVerifiesTypedSQLContents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "workspace.json")
	sheet := Sheet{ID: "audit", Name: "Audit", SQLResult: true, Columns: []string{"amount"}, Rows: [][]string{{"913.25"}}, Kinds: []string{"n"}}
	sum, err := sheet.SQLResultDigest()
	if err != nil {
		t.Fatal(err)
	}
	sheet.Lineage = &SQLLineage{Version: "test", Engine: "worksheet", SQL: "SELECT amount FROM sheet", ExecutedAt: "2026-12-03T00:00:00Z", Sources: []SQLSource{{Name: "Ledger", Header: 1}}, ResultSHA256: sum}
	ws := EmptyWorkspace()
	ws.Sheets = []Sheet{sheet}
	if err := SaveWorkspace(path, ws); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadWorkspace(path)
	if err != nil {
		t.Fatal(err)
	}
	loaded.Sheets[0].Rows[0][0] = "mutable client value"
	again, err := LoadWorkspace(path)
	if err != nil || again.Sheets[0].Rows[0][0] != "913.25" {
		t.Fatal("shared mutable load", err)
	}
	orig, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	changed := bytes.Replace(orig, []byte("913.25"), []byte("913.26"), 1)
	if bytes.Equal(changed, orig) {
		t.Fatal("missing amount")
	}
	if err := os.WriteFile(path, changed, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, st.ModTime(), st.ModTime()); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		got, err := LoadWorkspace(path)
		if err == nil || len(got.Sheets) > 0 {
			t.Fatalf("read modified SQL result from normal load: %v", err)
		}
	}
	if err := os.Rename(path, path+".bak"); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadWorkspace(path); err == nil {
		t.Fatal("backup fallback accepted altered SQL result")
	}
}
