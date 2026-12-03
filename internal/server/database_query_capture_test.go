package server

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"

	"excellens/internal/analysis"
	"excellens/internal/formats"
)

func TestFrozenSQLReplaysPagesAndExportsWithoutRequery(t *testing.T) {
	a, book := sqlTwoSheets(t)
	names := []string{"id", "amount"}
	mutable := "original"
	c := &sqlCapture{lineage: analysis.SQLLineage{Engine: "postgres", Version: "test", SQL: "SELECT id,amount FROM records", ExecutedAt: "2026-01-01T00:00:00Z", Sources: []analysis.SQLSource{{Schema: "audit", Name: "records"}}}}
	err := c.freeze(t.Context(), func(begin func([]string) error, emit func(sqlResultRow) error) error {
		if e := begin(names); e != nil {
			return e
		}
		for i := 0; i < 205; i++ {
			v := mutable + strconv.Itoa(i)
			amount := "9007199254740993.125"
			if e := emit(sqlResultRow{Values: []*string{&v, &amount}, Kinds: "tn"}); e != nil {
				return e
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	file := c.file.Name()
	token := a.liveResults.add(c)
	mutable = "changed"
	page := decodeResponse[sheetSQLResult](t, reconcilePost(t, a, "/api/database/query", map[string]any{"snapshot": token, "page": 2}))
	if len(page.Rows) != 5 || *page.Rows[0].Values[0] != "original200" || page.ExecutedAt != c.lineage.ExecutedAt || page.More {
		t.Fatal(page)
	}
	w := reconcilePost(t, a, "/api/database/query", map[string]any{"snapshot": token, "output": "xlsx"})
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	xml := exportCheckpointParts(t, w.Body.Bytes())["xl/worksheets/sheet1.xml"]
	if strings.Count(xml, "9007199254740993.125") != 205 || !strings.Contains(xml, "original204") {
		t.Fatal("incomplete frozen export")
	}
	req := map[string]any{"snapshot": token, "output": "analysis", "name": "Frozen", "book": book}
	out := decodeResponse[sheetSQLResult](t, reconcilePost(t, a, "/api/database/query", req))
	ws, err := a.loadAnalysis(a.currentWorkbook())
	if err != nil {
		t.Fatal(err)
	}
	sheet := ws.Sheet(out.SourceID)
	if sheet.Lineage == nil || sheet.Lineage.Engine != "postgres" || sheet.Lineage.ExecutedAt != c.lineage.ExecutedAt || sheet.Rows[204][0] != "original204" {
		t.Fatal(sheet.ID)
	}
	if err := analysis.ValidateWorkspace(ws); err != nil {
		t.Fatal(err)
	}
	sheet.Rows[0][0] = "edited after export"
	if err := analysis.ValidateWorkspace(ws); err == nil {
		t.Fatal("changed frozen result accepted on restore")
	}
	var other sqlCaptureStore
	if other.get(token) != nil {
		t.Fatal("capture escaped its session")
	}
	for range formats.DatabaseQueryCaptures {
		a.liveResults.add(&sqlCapture{})
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("evicted stage: %v", err)
	}
	if resp := reconcilePost(t, a, "/api/database/query", req); resp.Code != 409 {
		t.Fatal(resp.Code)
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	var interrupted sqlCapture
	err = interrupted.freeze(cancelled, func(begin func([]string) error, emit func(sqlResultRow) error) error {
		if e := begin(names); e != nil {
			return e
		}
		return emit(sqlResultRow{})
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := os.Stat(interrupted.file.Name()); !os.IsNotExist(err) {
		t.Fatal("partial capture still exists", err)
	}
}

func TestSQLXLSXWideLongTextAndAtomicFailure(t *testing.T) {
	isolateTestStorage(t)
	a := &App{}
	names := make([]string, 128)
	raw := make([]string, 128)
	pointers := make([]*string, 128)
	for i := range names {
		names[i] = fmt.Sprintf("col%d", i)
		raw[i] = strings.Repeat("字", 33)
		pointers[i] = &raw[i]
	}
	raw[0] = strings.Repeat("a", 5000)
	run := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		a.serveSQLXLSX(w, httptest.NewRequest("POST", "/api/sheet/sql", nil), "xlsx", func(begin func([]string) error, emit func(sqlResultRow) error) error {
			if e := begin(names); e != nil {
				return e
			}
			return emit(sqlResultRow{Kinds: strings.Repeat("t", 128), Values: pointers})
		})
		return w
	}
	w := run()
	if w.Code != 200 || !strings.Contains(exportCheckpointParts(t, w.Body.Bytes())["xl/worksheets/sheet1.xml"], raw[0]) {
		t.Fatal("wide long text export", w.Code)
	}
	for _, bad := range []string{strings.Repeat("😀", 16384), "a\x01b", "literal _x0041_"} {
		raw[0] = bad
		w := run()
		if w.Code != 400 || w.Header().Get("Content-Disposition") != "" || strings.HasPrefix(w.Body.String(), "PK") {
			t.Fatal("partial download", w.Code)
		}
	}
}

func TestFrozenSQLVariablePageBudget(t *testing.T) {
	isolateTestStorage(t)
	c := &sqlCapture{}
	defer c.dispose()
	small, large := strings.Repeat("a", 10<<10), strings.Repeat("b", 60<<10)
	err := c.freeze(t.Context(), func(begin func([]string) error, emit func(sqlResultRow) error) error {
		if err := begin([]string{"id", "payload"}); err != nil {
			return err
		}
		for i := range 200 {
			id := strconv.Itoa(i)
			v := small
			if i >= 100 {
				v = large
			}
			if err := emit(sqlResultRow{Values: []*string{&id, &v}, Kinds: "nt"}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for page, want := range []int{100, 68, 32, 0} {
		result, err := c.page(t.Context(), page)
		if err != nil || len(result.Rows) != want || result.More != (page < 2) {
			t.Fatalf("page %d: rows=%d more=%t error=%v", page, len(result.Rows), result.More, err)
		}
		bytes := 0
		for _, r := range result.Rows {
			bytes += sqlRowBytes(r)
			if *r.Values[0] != strconv.Itoa(n) {
				t.Fatal("skipped or duplicated row", n)
			}
			n++
		}
		if bytes > sqlResultBytes {
			t.Fatalf("page %d bytes %d", page, bytes)
		}
	}
	if n != 200 {
		t.Fatalf("read %d rows", n)
	}
}
