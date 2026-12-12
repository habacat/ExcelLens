package server

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"excellens/internal/analysis"
	"excellens/internal/formats"
	"excellens/internal/i18n"
	"excellens/internal/onlinedb"
	"excellens/internal/taskmanager"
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

func TestR14DatabaseQueryMemoryBudgetErrorCodesAndDirectFreeze(t *testing.T) {
	isolateTestStorage(t)

	// 1. Multi-row wide page exceeds 4 MB preview budget -> previewMemoryBudgetExceeded,
	//    while direct freeze succeeds and splits across pages automatically.
	wideText := strings.Repeat("w", 100<<10)
	wideStream := func(begin func([]string) error, emit func(sqlResultRow) error) error {
		if err := begin([]string{"id", "wide"}); err != nil {
			return err
		}
		for i := range 60 {
			id := strconv.Itoa(i)
			v := wideText
			if err := emit(sqlResultRow{Values: []*string{&id, &v}, Kinds: "nt"}); err != nil {
				return err
			}
		}
		return nil
	}
	_, err := collectLiveSQLPage(wideStream, false)
	if i18n.ErrorKey(err) != "service.databaseQuery.previewMemoryBudgetExceeded" {
		t.Fatalf("expected previewMemoryBudgetExceeded, got %v (key=%q)", err, i18n.ErrorKey(err))
	}
	if !strings.Contains(i18n.Locale("en").ErrorText(err), "4 MB") {
		t.Fatalf("expected 4 MB in English message: %q", i18n.Locale("en").ErrorText(err))
	}
	rec := httptest.NewRecorder()
	writeFailure(localizedResponse{rec, i18n.Locale("en")}, http.StatusBadRequest, err)
	var apiErr struct {
		Error string   `json:"error"`
		Code  i18n.Key `json:"code"`
	}
	if decErr := json.Unmarshal(rec.Body.Bytes(), &apiErr); decErr != nil || apiErr.Code != "service.databaseQuery.previewMemoryBudgetExceeded" || !strings.Contains(apiErr.Error, "4 MB") {
		t.Fatalf("unexpected localized failure JSON: %s", rec.Body.String())
	}

	// Direct freeze of the exact same wide stream succeeds and auto-splits pages.
	c := &sqlCapture{}
	defer c.dispose()
	if err := c.freeze(t.Context(), wideStream); err != nil {
		t.Fatalf("direct freeze of wide stream should succeed, got %v", err)
	}
	if len(c.pages) < 2 || c.count != 60 {
		t.Fatalf("expected multi-page split for 60x100KB rows, got pages=%d count=%d", len(c.pages), c.count)
	}
	p0, err := c.page(t.Context(), 0)
	if err != nil || len(p0.Rows) == 0 || !p0.More {
		t.Fatalf("first frozen page failed: rows=%d more=%v err=%v", len(p0.Rows), p0.More, err)
	}

	// 2. Single row exceeding 4 MB -> rowExceedsPageBudget in both preview and freeze.
	giant := strings.Repeat("g", sqlResultBytes+1024)
	giantStream := func(begin func([]string) error, emit func(sqlResultRow) error) error {
		if err := begin([]string{"giant"}); err != nil {
			return err
		}
		v := giant
		return emit(sqlResultRow{Values: []*string{&v}, Kinds: "t"})
	}
	_, err = collectLiveSQLPage(giantStream, false)
	if i18n.ErrorKey(err) != "service.databaseQuery.rowExceedsPageBudget" {
		t.Fatalf("expected rowExceedsPageBudget on preview, got %v", err)
	}
	var badCapture sqlCapture
	err = badCapture.freeze(t.Context(), giantStream)
	if i18n.ErrorKey(err) != "service.databaseQuery.rowExceedsPageBudget" {
		t.Fatalf("expected rowExceedsPageBudget on freeze, got %v", err)
	}

	// 3. Workspace reuse exceeding 40 MB -> workspaceMemoryBudgetExceeded.
	chunk := strings.Repeat("m", 1<<20)
	wsStream := func(begin func([]string) error, emit func(sqlResultRow) error) error {
		if err := begin([]string{"blob"}); err != nil {
			return err
		}
		for range 42 {
			v := chunk
			if err := emit(sqlResultRow{Values: []*string{&v}, Kinds: "t"}); err != nil {
				return err
			}
		}
		return nil
	}
	_, err = collectLiveSQLPage(wsStream, true)
	if i18n.ErrorKey(err) != "service.databaseQuery.workspaceMemoryBudgetExceeded" {
		t.Fatalf("expected workspaceMemoryBudgetExceeded, got %v", err)
	}
	if !strings.Contains(i18n.Locale("en").ErrorText(err), "40 MB") {
		t.Fatalf("expected 40 MB in English message: %q", i18n.Locale("en").ErrorText(err))
	}
}

func TestSQLCaptureBinaryELCAP001RoundtripAndVisitRaw(t *testing.T) {
	isolateTestStorage(t)
	a, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	// Build 150 rows spanning multiple 64-row slabs and multiple pages, exercising:
	// nil vs empty string, multi-byte UTF-8, quotes/backslashes/newlines, Number, Kinds, Uncached.
	const totalRows = 150
	expected := make([]sqlResultRow, totalRows)
	for i := range totalRows {
		empty := ""
		utf8Val := fmt.Sprintf("中文🎉行%d\"quote\\slash\nnewline", i)
		numVal := fmt.Sprintf("%d.25", i)
		var uncached []int
		if i%17 == 0 {
			uncached = []int{1, 3}
		}
		var vals []*string
		var kinds string
		if i%2 == 0 {
			vals = []*string{&numVal, nil, &empty, &utf8Val}
			kinds = "n0tt"
		} else {
			vals = []*string{&numVal, &empty, nil, &utf8Val}
			kinds = "nt0t"
		}
		expected[i] = sqlResultRow{
			Number:   i + 1,
			Kinds:    kinds,
			Uncached: uncached,
			Values:   vals,
		}
	}

	c := &sqlCapture{budget: a.sqlCaptureStageBudget()}
	err = c.freeze(t.Context(), func(begin func([]string) error, emit func(sqlResultRow) error) error {
		if err := begin([]string{"num", "a", "b", "text"}); err != nil {
			return err
		}
		for _, row := range expected {
			if err := emit(row); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.dispose()

	// Verify file starts with exact 8-byte "ELCAP001" magic header and page 0 offset is 8.
	var hdr [8]byte
	if _, err := c.file.ReadAt(hdr[:], 0); err != nil {
		t.Fatal(err)
	}
	if string(hdr[:]) != sqlCaptureMagic {
		t.Fatalf("file header = %q, want %q", string(hdr[:]), sqlCaptureMagic)
	}
	if len(c.pages) != 2 || c.pages[0].offset != 8 || c.pages[1].row != 100 {
		t.Fatalf("unexpected pages: %+v", c.pages)
	}

	// Retain ALL rows across multiple 64-row slabs via visit(capturePage{}, ...) to verify slab independence.
	var got []sqlResultRow
	if err := c.visit(t.Context(), capturePage{}, c.count, func(row sqlResultRow) error {
		got = append(got, row)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(got) != totalRows {
		t.Fatalf("visit returned %d rows, want %d", len(got), totalRows)
	}
	for i := range totalRows {
		w, g := expected[i], got[i]
		if g.Number != w.Number || g.Kinds != w.Kinds || !slices.Equal(g.Uncached, w.Uncached) || len(g.Values) != len(w.Values) {
			t.Fatalf("row %d metadata mismatch: got %+v want %+v", i, g, w)
		}
		for j := range w.Values {
			if (w.Values[j] == nil) != (g.Values[j] == nil) {
				t.Fatalf("row %d col %d nil mismatch: got %v want %v", i, j, g.Values[j], w.Values[j])
			}
			if w.Values[j] != nil && *w.Values[j] != *g.Values[j] {
				t.Fatalf("row %d col %d value mismatch: got %q want %q", i, j, *g.Values[j], *w.Values[j])
			}
		}
	}

	// Verify visitRaw matches every cell, kind, and uncached index without []*string.
	rawIdx := 0
	if err := c.visitRaw(t.Context(), capturePage{}, c.count, func(values []string, kinds string, uncached []int) error {
		w := expected[rawIdx]
		if kinds != w.Kinds || !slices.Equal(uncached, w.Uncached) || len(values) != len(w.Values) {
			t.Fatalf("visitRaw row %d meta mismatch: kinds=%q uncached=%v", rawIdx, kinds, uncached)
		}
		for j, ptr := range w.Values {
			wantVal := ""
			if ptr != nil {
				wantVal = *ptr
			}
			if values[j] != wantVal {
				t.Fatalf("visitRaw row %d col %d = %q, want %q", rawIdx, j, values[j], wantVal)
			}
		}
		rawIdx++
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if rawIdx != totalRows {
		t.Fatalf("visitRaw emitted %d rows, want %d", rawIdx, totalRows)
	}

	// Cancellation mid-batch must stop both projections at the same row,
	// without waiting for the next disk read or emitting the rest of the slab.
	for _, raw := range []bool{false, true} {
		ctx, cancel := context.WithCancel(t.Context())
		seen := 0
		next := func() error {
			seen++
			if seen == captureSlabRows+1 {
				cancel()
			}
			return nil
		}
		var err error
		if raw {
			err = c.visitRaw(ctx, c.firstPage(), c.count, func([]string, string, []int) error { return next() })
		} else {
			err = c.visit(ctx, c.firstPage(), c.count, func(sqlResultRow) error { return next() })
		}
		cancel()
		if !errors.Is(err, context.Canceled) || seen != captureSlabRows+1 {
			t.Fatalf("raw=%v: cancellation after %d rows, err=%v", raw, seen, err)
		}
	}

	// Verify frozen -> XLSX via visitRaw (using a capture without uncached formulas).
	clean := &sqlCapture{budget: a.sqlCaptureStageBudget()}
	if err := clean.freeze(t.Context(), func(begin func([]string) error, emit func(sqlResultRow) error) error {
		if err := begin([]string{"num", "empty", "nul", "utf8"}); err != nil {
			return err
		}
		for i := range 5 {
			n := fmt.Sprintf("9007199254740993.%d", i)
			e := ""
			u := fmt.Sprintf("中文%d", i)
			if err := emit(sqlResultRow{Values: []*string{&n, &e, nil, &u}, Kinds: "nt0t"}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	token := a.liveResults.add(clean)
	w := reconcilePost(t, a, "/api/database/query", map[string]any{"snapshot": token, "output": "xlsx"})
	if w.Code != http.StatusOK {
		t.Fatalf("frozen XLSX export via visitRaw failed: %d %s", w.Code, w.Body.String())
	}
	xml := exportCheckpointParts(t, w.Body.Bytes())["xl/worksheets/sheet1.xml"]
	if !strings.Contains(xml, "9007199254740993.4") || !strings.Contains(xml, "中文4") {
		t.Fatal("frozen visitRaw XLSX export missing expected content")
	}

	// Verify corrupt header is cleanly rejected.
	if _, err := c.file.WriteAt([]byte("BADMAGIC"), 0); err != nil {
		t.Fatal(err)
	}
	if err := c.visit(t.Context(), capturePage{}, c.count, func(sqlResultRow) error { return nil }); err == nil {
		t.Fatal("expected error for corrupt capture header in visit")
	}
	if err := c.visitRaw(t.Context(), capturePage{}, c.count, func([]string, string, []int) error { return nil }); err == nil {
		t.Fatal("expected error for corrupt capture header in visitRaw")
	}
}

func TestSQLCaptureStageBudgetFileLimitAndLockOrdering(t *testing.T) {
	t.Run("cumulative budget enforcement and full release", func(t *testing.T) {
		isolateTestStorage(t)
		a := &App{}
		defer a.Close()

		payload := strings.Repeat("a", 2048)
		stream := func(begin func([]string) error, emit func(sqlResultRow) error) error {
			if err := begin([]string{"p"}); err != nil {
				return err
			}
			for range 5 {
				v := payload
				if err := emit(sqlResultRow{Values: []*string{&v}, Kinds: "t"}); err != nil {
					return err
				}
			}
			return nil
		}

		// Probe size of one capture.
		probe := &sqlCapture{budget: a.sqlCaptureStageBudget()}
		if err := probe.freeze(t.Context(), stream); err != nil {
			t.Fatal(err)
		}
		oneSize := probe.bytes
		if a.sqlCaptureStageBudget().Used() != oneSize {
			t.Fatalf("budget mismatch: used=%d bytes=%d", a.sqlCaptureStageBudget().Used(), oneSize)
		}
		probe.dispose()
		if a.sqlCaptureStageBudget().Used() != 0 {
			t.Fatalf("dispose leaked budget: %d", a.sqlCaptureStageBudget().Used())
		}

		// Configure tight budget holding 1 capture but not 2.
		a.sqlCaptureBudget = taskmanager.NewByteBudget(oneSize + oneSize/2)
		c1 := &sqlCapture{budget: a.sqlCaptureStageBudget()}
		if err := c1.freeze(t.Context(), stream); err != nil {
			t.Fatal(err)
		}
		tok1 := a.liveResults.add(c1)

		c2 := &sqlCapture{budget: a.sqlCaptureStageBudget()}
		err := c2.freeze(t.Context(), stream)
		if i18n.ErrorKey(err) != "service.databaseQuery.captureStageBudgetExceeded" {
			t.Fatalf("expected captureStageBudgetExceeded, got %v", err)
		}
		if a.sqlCaptureStageBudget().Used() != oneSize {
			t.Fatalf("failed c2 leaked budget: used=%d want=%d", a.sqlCaptureStageBudget().Used(), oneSize)
		}

		// Removing c1 releases budget so c2 succeeds.
		a.liveResults.remove(tok1)
		if a.sqlCaptureStageBudget().Used() != 0 {
			t.Fatalf("remove leaked budget: %d", a.sqlCaptureStageBudget().Used())
		}
		c3 := &sqlCapture{budget: a.sqlCaptureStageBudget()}
		if err := c3.freeze(t.Context(), stream); err != nil {
			t.Fatalf("c3 should succeed after freeing budget: %v", err)
		}
		a.liveResults.add(c3)
		a.Close()
		if a.sqlCaptureStageBudget().Used() != 0 {
			t.Fatalf("App.Close leaked capture budget: %d", a.sqlCaptureStageBudget().Used())
		}
	})

	t.Run("per-file limit returns localized frozenExceedsSizeLimit", func(t *testing.T) {
		isolateTestStorage(t)
		a := &App{}
		defer a.Close()
		c := &sqlCapture{budget: a.sqlCaptureStageBudget(), fileLimit: 1024}
		err := c.freeze(t.Context(), func(begin func([]string) error, emit func(sqlResultRow) error) error {
			if err := begin([]string{"x"}); err != nil {
				return err
			}
			v := strings.Repeat("z", 2048)
			return emit(sqlResultRow{Values: []*string{&v}, Kinds: "t"})
		})
		if i18n.ErrorKey(err) != "service.databaseQuery.frozenExceedsSizeLimit" {
			t.Fatalf("expected frozenExceedsSizeLimit, got %v", err)
		}
		if a.sqlCaptureStageBudget().Used() != 0 {
			t.Fatalf("file limit failure leaked budget: %d", a.sqlCaptureStageBudget().Used())
		}
	})

	t.Run("serveCapturedSQL acquires exportSem before capture RLock", func(t *testing.T) {
		isolateTestStorage(t)
		a, err := New()
		if err != nil {
			t.Fatal(err)
		}
		defer a.Close()

		c := &sqlCapture{budget: a.sqlCaptureStageBudget()}
		if err := c.freeze(t.Context(), func(begin func([]string) error, emit func(sqlResultRow) error) error {
			if err := begin([]string{"a"}); err != nil {
				return err
			}
			v := "1"
			return emit(sqlResultRow{Values: []*string{&v}, Kinds: "n"})
		}); err != nil {
			t.Fatal(err)
		}
		token := a.liveResults.add(c)

		// Saturate exportSem.
		for range cap(a.exportSem) {
			a.exportSem <- struct{}{}
		}
		defer func() {
			for range cap(a.exportSem) {
				<-a.exportSem
			}
		}()

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		body, _ := json.Marshal(map[string]any{"snapshot": token, "output": "xlsx"})
		req := httptest.NewRequest(http.MethodPost, "/api/database/query", strings.NewReader(string(body))).WithContext(ctx)
		rec := httptest.NewRecorder()
		done := make(chan struct{})
		go func() {
			defer close(done)
			a.handleDatabaseQuery(rec, req)
		}()

		// Give goroutine time to block on exportSem, then remove/dispose capture.
		// If exportSem were acquired AFTER c.mu.RLock(), liveResults.remove would deadlock!
		time.Sleep(15 * time.Millisecond)
		removed := make(chan struct{})
		go func() {
			defer close(removed)
			a.liveResults.remove(token)
		}()
		select {
		case <-removed:
		case <-time.After(2 * time.Second):
			cancel()
			t.Fatal("liveResults.remove deadlocked against serveCapturedSQL waiting on exportSem")
		}
		cancel()
		<-done
		if rec.Code != http.StatusConflict {
			t.Fatalf("cancelled blocked export got %d, want 409", rec.Code)
		}
	})
}

func TestLiveSQLRowCallbackReuseZeroAllocsAndSanitizeFastPath(t *testing.T) {
	// Verify sanitizeLiveSQLValueKind fast path and fallback parity.
	cases := []struct {
		raw  string
		kind byte
		want byte
	}{
		{"42", onlinedb.Number, onlinedb.Number},
		{"-12345.6789", onlinedb.Number, onlinedb.Number},
		{"9007199254740993.125", onlinedb.Number, onlinedb.Number}, // >18 digits -> fallback
		{"1.5e10", onlinedb.Number, onlinedb.Number},               // scientific -> fallback
		{"NaN", onlinedb.Number, onlinedb.Text},
		{"Infinity", onlinedb.Number, onlinedb.Text},
		{"not-a-num", onlinedb.Number, onlinedb.Text},
		{"00123", onlinedb.Text, onlinedb.Text},
		{"", onlinedb.Null, onlinedb.Null},
	}
	for _, tc := range cases {
		got := sanitizeLiveSQLValueKind(onlinedb.Value{Raw: tc.raw, Kind: tc.kind}, true)
		if got != tc.want {
			t.Fatalf("sanitizeLiveSQLValueKind(%q, %c) = %c, want %c", tc.raw, tc.kind, got, tc.want)
		}
	}

	// Verify reuseBuffers=true performs 0 heap allocations per row in steady state.
	input := []onlinedb.Value{
		{Raw: "12345.67", Kind: onlinedb.Number},
		{Raw: "hello", Kind: onlinedb.Text},
		{Raw: "", Kind: onlinedb.Null},
		{Raw: "", Kind: onlinedb.Text},
	}
	var lastKinds string
	cb := makeLiveSQLRowCallback(true, true, func(row sqlResultRow) error {
		lastKinds = row.Kinds
		if row.Values[0] == nil || *row.Values[0] != "12345.67" || row.Values[2] != nil || row.Values[3] == nil || *row.Values[3] != "" {
			t.Fatalf("unexpected row values: %+v", row)
		}
		return nil
	})
	// Warm up one row to allocate reusable buffers.
	if err := cb(input); err != nil {
		t.Fatal(err)
	}
	if lastKinds != "nt0t" {
		t.Fatalf("unexpected kinds: %q", lastKinds)
	}
	allocs := testing.AllocsPerRun(200, func() {
		if err := cb(input); err != nil {
			t.Fatal(err)
		}
	})
	if allocs != 0 {
		t.Fatalf("makeLiveSQLRowCallback(reuseBuffers=true) allocated %.1f times/row, want 0", allocs)
	}
}

func TestSQLCaptureFreezePanicReleasesBudgetAndStage(t *testing.T) {
	isolateTestStorage(t)
	a := &App{}
	defer a.Close()

	c := &sqlCapture{budget: a.sqlCaptureStageBudget()}
	var panicked any
	var stagePath string
	var usedBeforePanic int64

	func() {
		defer func() {
			panicked = recover()
		}()
		_ = c.freeze(t.Context(), func(begin func([]string) error, emit func(sqlResultRow) error) error {
			if err := begin([]string{"payload"}); err != nil {
				return err
			}
			// Emit >64 KiB so bufio.Writer flushes to sqlStageWriter and reserves budget bytes.
			chunk := strings.Repeat("p", 32<<10)
			for range 4 {
				v := chunk
				if err := emit(sqlResultRow{Values: []*string{&v}, Kinds: "t"}); err != nil {
					return err
				}
			}
			stagePath = c.file.Name()
			usedBeforePanic = a.sqlCaptureStageBudget().Used()
			panic("simulated stream panic")
		})
	}()

	if panicked != "simulated stream panic" {
		t.Fatalf("expected simulated panic, got %v", panicked)
	}
	if usedBeforePanic <= 0 {
		t.Fatalf("expected positive budget usage before panic, got %d", usedBeforePanic)
	}
	if used := a.sqlCaptureStageBudget().Used(); used != 0 {
		t.Fatalf("sqlCaptureBudget leaked %d bytes after panic in freeze", used)
	}
	if stagePath != "" {
		if _, err := os.Stat(stagePath); !os.IsNotExist(err) {
			t.Fatalf("stage file leaked after panic in freeze: %v", err)
		}
	}
}

func TestCaptureBatchReaderRejectsCorruptLengthExceedingRemaining(t *testing.T) {
	t.Run("bogus 200 MiB cell near EOF after earlier row does not allocate 200 MiB", func(t *testing.T) {
		var buf []byte
		firstVal := strings.Repeat("x", 256)
		buf = append(buf, appendCaptureRow(nil, sqlResultRow{
			Number: 1,
			Kinds:  "t",
			Values: []*string{&firstVal},
		})...)
		// Append a corrupted second row claiming a 200 MiB cell length right before EOF.
		buf = binary.AppendUvarint(buf, 2)           // row number
		buf = binary.AppendUvarint(buf, 1)           // kinds len
		buf = append(buf, 't')                       // kinds
		buf = binary.AppendUvarint(buf, 0)           // uncached len
		buf = binary.AppendUvarint(buf, 1)           // ncols
		buf = binary.AppendUvarint(buf, (200<<20)+1) // bogus 200 MiB cell tag
		buf = append(buf, 'a', 'b', 'c')             // truncated payload at EOF

		// Initialize remaining to (200 MiB + 100): a fixed maxBytes check would accept
		// 200 MiB and call slices.Grow(arena, 200 MiB), whereas decrementing remaining
		// drops below 200 MiB after Row 1 (>256 bytes) and rejects before growing.
		reader := newCaptureBatchReader(bytes.NewReader(buf), (200<<20)+100, 1)
		err := reader.readBatch(2)
		if err == nil || !strings.Contains(err.Error(), "corrupt frozen SQL capture cell length") {
			t.Fatalf("expected corrupt cell length error, got %v", err)
		}
		if reader.payload >= 1<<20 {
			t.Fatalf("captureBatchReader accepted %d payload bytes", reader.payload)
		}
	})

	t.Run("corrupted on-disk capture file near EOF fails cleanly", func(t *testing.T) {
		isolateTestStorage(t)
		c := &sqlCapture{}
		if err := c.freeze(t.Context(), func(begin func([]string) error, emit func(sqlResultRow) error) error {
			if err := begin([]string{"a"}); err != nil {
				return err
			}
			v1, v2 := "hello", "world-payload-for-overwrite"
			if err := emit(sqlResultRow{Number: 1, Kinds: "t", Values: []*string{&v1}}); err != nil {
				return err
			}
			return emit(sqlResultRow{Number: 2, Kinds: "t", Values: []*string{&v2}})
		}); err != nil {
			t.Fatal(err)
		}
		defer c.dispose()

		// Overwrite the second row right after the header + first row with a bogus 200 MiB cell length.
		firstRow := appendCaptureRow(nil, sqlResultRow{
			Number: 1,
			Kinds:  "t",
			Values: []*string{new("hello")},
		})
		var badRow []byte
		badRow = binary.AppendUvarint(badRow, 2)
		badRow = binary.AppendUvarint(badRow, 1)
		badRow = append(badRow, 't')
		badRow = binary.AppendUvarint(badRow, 0)
		badRow = binary.AppendUvarint(badRow, 1)
		badRow = binary.AppendUvarint(badRow, (200<<20)+1)
		off := int64(len(sqlCaptureMagic) + len(firstRow))
		if _, err := c.file.WriteAt(badRow, off); err != nil {
			t.Fatal(err)
		}

		err := c.visit(t.Context(), capturePage{}, c.count, func(sqlResultRow) error { return nil })
		if err == nil || !strings.Contains(err.Error(), "corrupt frozen SQL capture checksum") {
			t.Fatalf("visit expected corrupt checksum error, got %v", err)
		}
		err = c.visitRaw(t.Context(), capturePage{}, c.count, func([]string, string, []int) error { return nil })
		if err == nil || !strings.Contains(err.Error(), "corrupt frozen SQL capture checksum") {
			t.Fatalf("visitRaw expected corrupt checksum error, got %v", err)
		}
	})

	t.Run("corrupted multi-block page fails cell length guard before reading full page", func(t *testing.T) {
		isolateTestStorage(t)
		c := &sqlCapture{}
		big := strings.Repeat("Z", captureBlockBytes+1024)
		if err := c.freeze(t.Context(), func(begin func([]string) error, emit func(sqlResultRow) error) error {
			if err := begin([]string{"a"}); err != nil {
				return err
			}
			v1 := "hello"
			if err := emit(sqlResultRow{Number: 1, Kinds: "t", Values: []*string{&v1}}); err != nil {
				return err
			}
			return emit(sqlResultRow{Number: 2, Kinds: "t", Values: []*string{&big}})
		}); err != nil {
			t.Fatal(err)
		}
		defer c.dispose()

		firstRow := appendCaptureRow(nil, sqlResultRow{
			Number: 1,
			Kinds:  "t",
			Values: []*string{new("hello")},
		})
		var badRow []byte
		badRow = binary.AppendUvarint(badRow, 2)
		badRow = binary.AppendUvarint(badRow, 1)
		badRow = append(badRow, 't')
		badRow = binary.AppendUvarint(badRow, 0)
		badRow = binary.AppendUvarint(badRow, 1)
		badRow = binary.AppendUvarint(badRow, (200<<20)+1)
		off := int64(len(sqlCaptureMagic) + len(firstRow))
		if _, err := c.file.WriteAt(badRow, off); err != nil {
			t.Fatal(err)
		}

		err := c.visit(t.Context(), capturePage{}, c.count, func(sqlResultRow) error { return nil })
		if err == nil || !strings.Contains(err.Error(), "corrupt frozen SQL capture cell length") {
			t.Fatalf("visit expected corrupt cell length error, got %v", err)
		}
		err = c.visitRaw(t.Context(), capturePage{}, c.count, func([]string, string, []int) error { return nil })
		if err == nil || !strings.Contains(err.Error(), "corrupt frozen SQL capture cell length") {
			t.Fatalf("visitRaw expected corrupt cell length error, got %v", err)
		}
	})
}

func TestCaptureDecoderTruncatedVarint(t *testing.T) {
	src := io.MultiReader(bytes.NewReader([]byte{0x80}), iotest.ErrReader(fmt.Errorf("storage: %w", io.EOF)))
	reader := newCaptureBatchReader(src, 2, -1)
	if _, err := reader.readUvarint(); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("partial row number: got %v, want unexpected EOF", err)
	}
}

func TestCaptureRequiresIndexedBoundaries(t *testing.T) {
	isolateTestStorage(t)
	c := &sqlCapture{}
	if err := c.freeze(t.Context(), func(begin func([]string) error, emit func(sqlResultRow) error) error {
		if err := begin([]string{"v"}); err != nil {
			return err
		}
		for i := range 3 {
			if err := emit(sqlResultRow{Number: i + 1, Kinds: "t", Values: []*string{new("ok")}}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	defer c.dispose()
	first := c.firstPage()
	middle := capturePage{row: 1, offset: first.offset + int64(len(appendCaptureRow(nil, sqlResultRow{
		Number: 1, Kinds: "t", Values: []*string{new("ok")},
	})))}
	for _, tc := range []struct {
		start capturePage
		end   int
	}{{middle, c.count}, {first, 2}, {first, c.count + 1}} {
		emitted := 0
		err := c.visit(t.Context(), tc.start, tc.end, func(sqlResultRow) error { emitted++; return nil })
		rawErr := c.visitRaw(t.Context(), tc.start, tc.end, func([]string, string, []int) error { emitted++; return nil })
		if err == nil || rawErr == nil || emitted != 0 {
			t.Errorf("unindexed span %+v: %d rows, errors %v/%v", tc, emitted, err, rawErr)
		}
	}
}

func TestCaptureDecoderEnforcesWriterRowBudget(t *testing.T) {
	for _, sizes := range [][]int{{sqlResultBytes}, {sqlResultBytes / 2, sqlResultBytes / 2}} {
		payload := make([]byte, 0, sqlResultBytes+64)
		payload = binary.AppendUvarint(payload, 1)
		payload = binary.AppendUvarint(payload, uint64(len(sizes)))
		payload = append(payload, strings.Repeat("t", len(sizes))...)
		payload = binary.AppendUvarint(payload, 0)
		payload = binary.AppendUvarint(payload, uint64(len(sizes)))
		for _, size := range sizes {
			payload = binary.AppendUvarint(payload, uint64(size)+1)
			payload = append(payload, make([]byte, size)...)
		}
		reader := newCaptureBatchReader(bytes.NewReader(payload), int64(len(payload)), len(sizes))
		err := reader.readBatch(1)
		if err == nil || !strings.Contains(err.Error(), "corrupt frozen SQL capture cell length") {
			t.Fatalf("accepted cells %v beyond the writer's row budget (err=%v)", sizes, err)
		}
	}
}

func TestCaptureDecoderRejectsStructuralTypeAndChecksumCorruption(t *testing.T) {
	buildRawFrame := func(num uint64, kinds string, uncached []uint64, ncols uint64, cells []*string) []byte {
		var buf []byte
		buf = binary.AppendUvarint(buf, num)
		buf = binary.AppendUvarint(buf, uint64(len(kinds)))
		buf = append(buf, kinds...)
		buf = binary.AppendUvarint(buf, uint64(len(uncached)))
		for _, idx := range uncached {
			buf = binary.AppendUvarint(buf, idx)
		}
		buf = binary.AppendUvarint(buf, ncols)
		for _, cell := range cells {
			if cell == nil {
				buf = append(buf, 0)
			} else {
				buf = binary.AppendUvarint(buf, uint64(len(*cell))+1)
				buf = append(buf, *cell...)
			}
		}
		return buf
	}

	t.Run("rejects all four R25 malformed frames and header/kind mismatches", func(t *testing.T) {
		amount := "100.00"
		empty := ""
		cases := []struct {
			name         string
			frame        []byte
			expectedCols int
			wantErr      string
		}{
			{
				name:         "null kind with non-null numeric payload",
				frame:        buildRawFrame(1, "0", nil, 1, []*string{&amount}),
				expectedCols: 1,
				wantErr:      "null cell",
			},
			{
				name:         "null kind with non-null empty string payload",
				frame:        buildRawFrame(1, "0", nil, 1, []*string{&empty}),
				expectedCols: 1,
				wantErr:      "null cell",
			},
			{
				name:         "text kind with null payload",
				frame:        buildRawFrame(1, "t", nil, 1, []*string{nil}),
				expectedCols: 1,
				wantErr:      "null cell",
			},
			{
				name:         "one kind tag with two cells",
				frame:        buildRawFrame(1, "t", nil, 2, []*string{&amount, &amount}),
				expectedCols: -1,
				wantErr:      "column count",
			},
			{
				name:         "one column with out-of-range uncached index 999",
				frame:        buildRawFrame(1, "t", []uint64{999}, 1, []*string{&amount}),
				expectedCols: 1,
				wantErr:      "uncached index",
			},
			{
				name:         "one column with boundary uncached index 1",
				frame:        buildRawFrame(1, "t", []uint64{1}, 1, []*string{&amount}),
				expectedCols: 1,
				wantErr:      "uncached index",
			},
			{
				name:         "uncached list longer than column count",
				frame:        buildRawFrame(1, "t", []uint64{0, 0}, 1, []*string{&amount}),
				expectedCols: 1,
				wantErr:      "uncached list",
			},
			{
				name:         "column count mismatch with query header",
				frame:        buildRawFrame(1, "t", nil, 1, []*string{&amount}),
				expectedCols: 2,
				wantErr:      "column count",
			},
			{
				name:         "invalid cell kind byte",
				frame:        buildRawFrame(1, "Z", nil, 1, []*string{&amount}),
				expectedCols: 1,
				wantErr:      "cell kind",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				reader := newCaptureBatchReader(bytes.NewReader(tc.frame), int64(len(tc.frame)), tc.expectedCols)
				err := reader.readBatch(1)
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("got err=%v, want substring %q", err, tc.wantErr)
				}
			})
		}
	})

	t.Run("detects silent value tampering across single and multi-page reads via page CRC32C", func(t *testing.T) {
		isolateTestStorage(t)
		c := &sqlCapture{}
		if err := c.freeze(t.Context(), func(begin func([]string) error, emit func(sqlResultRow) error) error {
			if err := begin([]string{"id", "amount"}); err != nil {
				return err
			}
			for i := range 120 {
				id := strconv.Itoa(i + 1)
				amt := "100.00"
				if i == 105 {
					amt = "777.50"
				}
				if err := emit(sqlResultRow{Number: i + 1, Kinds: "tn", Values: []*string{&id, &amt}}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		defer c.dispose()

		orig := make([]byte, c.bytes)
		if _, err := c.file.ReadAt(orig, 0); err != nil {
			t.Fatal(err)
		}
		idx := bytes.Index(orig, []byte("777.50"))
		if idx < int(c.pages[1].offset) {
			t.Fatalf("could not locate page-2 amount in capture file")
		}

		// Mutate "777.50" -> "977.50" in place on page 2 (structure & types remain 100% legal).
		if _, err := c.file.WriteAt([]byte("9"), int64(idx)); err != nil {
			t.Fatal(err)
		}
		// Page 0 (untouched) still reads cleanly without hashing the whole file.
		if p0, err := c.page(t.Context(), 0); err != nil || len(p0.Rows) != 100 {
			t.Fatalf("untouched page 0 failed: len=%d err=%v", len(p0.Rows), err)
		}
		// Page 1 (tampered) and full XLSX visitRaw must reject the modified byte.
		if _, err := c.page(t.Context(), 1); err == nil || !strings.Contains(err.Error(), "corrupt frozen SQL capture checksum") {
			t.Fatalf("page(1) expected checksum error, got %v", err)
		}
		if err := c.visitRaw(t.Context(), c.firstPage(), c.count, func([]string, string, []int) error { return nil }); err == nil || !strings.Contains(err.Error(), "corrupt frozen SQL capture checksum") {
			t.Fatalf("visitRaw() expected checksum error, got %v", err)
		}
	})

	t.Run("detects silent value tampering in multi-block (>64 KiB) pages", func(t *testing.T) {
		isolateTestStorage(t)
		val1 := strings.Repeat("A", captureBlockBytes+123)
		val2 := "100.00"
		c := &sqlCapture{}
		if err := c.freeze(t.Context(), func(begin func([]string) error, emit func(sqlResultRow) error) error {
			if err := begin([]string{"payload", "amount"}); err != nil {
				return err
			}
			return emit(sqlResultRow{Number: 1, Kinds: "tn", Values: []*string{&val1, &val2}})
		}); err != nil {
			t.Fatal(err)
		}
		defer c.dispose()

		// Clean multi-block read succeeds.
		if p0, err := c.page(t.Context(), 0); err != nil || len(p0.Rows) != 1 || *p0.Rows[0].Values[0] != val1 || *p0.Rows[0].Values[1] != val2 {
			t.Fatalf("clean multi-block read failed: err=%v", err)
		}
		// Flip "100.00" -> "900.00" in the second 64 KiB block of page 0.
		if _, err := c.file.WriteAt([]byte("9"), c.bytes-int64(len(val2))); err != nil {
			t.Fatal(err)
		}
		if _, err := c.page(t.Context(), 0); err == nil || !strings.Contains(err.Error(), "corrupt frozen SQL capture checksum") {
			t.Fatalf("tampered multi-block page expected checksum error, got %v", err)
		}
	})

	t.Run("freeze rejects malformed rows without leaking stage or budget", func(t *testing.T) {
		isolateTestStorage(t)
		a := &App{}
		defer a.Close()
		amount := "100.00"
		badRows := []sqlResultRow{
			{Number: 1, Kinds: "0", Values: []*string{&amount}},
			{Number: 1, Kinds: "t", Values: []*string{nil}},
			{Number: 1, Kinds: "tt", Values: []*string{&amount}},
			{Number: 1, Kinds: "t", Uncached: []int{999}, Values: []*string{&amount}},
			{Number: 1, Kinds: "Z", Values: []*string{&amount}},
		}
		for i, bad := range badRows {
			c := &sqlCapture{budget: a.sqlCaptureStageBudget()}
			err := c.freeze(t.Context(), func(begin func([]string) error, emit func(sqlResultRow) error) error {
				if err := begin([]string{"a"}); err != nil {
					return err
				}
				return emit(bad)
			})
			if err == nil {
				t.Fatalf("case %d: freeze accepted malformed row %+v", i, bad)
			}
			if used := a.sqlCaptureStageBudget().Used(); used != 0 {
				t.Fatalf("case %d: freeze leaked budget %d", i, used)
			}
		}
	})
}

func TestCaptureBatchReaderWideRowsRespectByteBudget(t *testing.T) {
	isolateTestStorage(t)
	// Reviewer's exact R20 case: 64 legal wide rows, each with 64 x 16 KiB text cells (~1 MiB/row).
	const (
		totalRows = 64
		cols      = 64
		cellBytes = 16 << 10
	)
	colNames := make([]string, cols)
	for j := range cols {
		colNames[j] = fmt.Sprintf("c%02d", j)
	}
	kinds := strings.Repeat("t", cols)
	basePayload := strings.Repeat("A", cellBytes-8)

	c := &sqlCapture{}
	defer c.dispose()
	if err := c.freeze(t.Context(), func(begin func([]string) error, emit func(sqlResultRow) error) error {
		if err := begin(colNames); err != nil {
			return err
		}
		for i := range totalRows {
			vals := make([]string, cols)
			ptrs := make([]*string, cols)
			for j := range cols {
				vals[j] = fmt.Sprintf("%02d:%02d:%s", i, j, basePayload)
				ptrs[j] = &vals[j]
			}
			if err := emit(sqlResultRow{Number: i + 1, Kinds: kinds, Values: ptrs}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("freeze 64x1MiB rows failed: %v", err)
	}
	if c.file == nil || c.count != totalRows {
		t.Fatalf("expected on-disk capture with %d rows, got file=%v count=%d", totalRows, c.file != nil, c.count)
	}

	// Verify captureBatchReader splits 64x1MiB into bounded ~2 MiB batches instead of one 64 MiB slab.
	offset, err := c.captureStartOffset(c.firstPage())
	if err != nil {
		t.Fatal(err)
	}
	reader := newCaptureBatchReader(io.NewSectionReader(c.file, offset, c.bytes-offset), c.bytes-offset, cols)
	batches := 0
	decodedRows := 0
	maxPayloadBytes := 0
	for decodedRows < totalRows {
		err := reader.readBatch(min(captureSlabRows, totalRows-decodedRows))
		if err != nil {
			t.Fatalf("batch %d failed: %v", batches, err)
		}
		if len(reader.meta) == 0 {
			t.Fatal("readBatch returned zero rows")
		}
		if reader.payload > maxPayloadBytes {
			maxPayloadBytes = reader.payload
		}
		// Each row is ~1 MiB; stopping at captureSlabMaxBytes (2 MiB) means at most 2 rows / ~2 MiB per slab.
		if len(reader.meta) > 2 || reader.payload > captureSlabMaxBytes+(64<<10) {
			t.Fatalf("batch %d exceeded byte budget: rows=%d payload=%d budget=%d", batches, len(reader.meta), reader.payload, captureSlabMaxBytes)
		}
		decodedRows += len(reader.meta)
		batches++
	}
	if batches < 32 {
		t.Fatalf("expected >=32 bounded batches for 64 MiB capture, got %d (maxArena=%d)", batches, maxPayloadBytes)
	}

	// Verify visitRaw and visit stream all 64 wide rows completely and accurately across byte-bounded batches.
	rawSeen := 0
	if err := c.visitRaw(t.Context(), c.firstPage(), c.count, func(values []string, gotKinds string, _ []int) error {
		if len(values) != cols || gotKinds != kinds {
			t.Fatalf("row %d shape mismatch: cols=%d kindsLen=%d", rawSeen, len(values), len(gotKinds))
		}
		wantPrefix := fmt.Sprintf("%02d:%02d:", rawSeen, cols-1)
		if !strings.HasPrefix(values[cols-1], wantPrefix) || len(values[cols-1]) != cellBytes-2 {
			t.Fatalf("visitRaw row %d last cell mismatch: prefix=%q len=%d", rawSeen, values[cols-1][:min(10, len(values[cols-1]))], len(values[cols-1]))
		}
		rawSeen++
		return nil
	}); err != nil {
		t.Fatalf("visitRaw failed: %v", err)
	}
	if rawSeen != totalRows {
		t.Fatalf("visitRaw saw %d rows, want %d", rawSeen, totalRows)
	}

	visitSeen := 0
	if err := c.visit(t.Context(), c.firstPage(), c.count, func(row sqlResultRow) error {
		if row.Number != visitSeen+1 || len(row.Values) != cols || row.Values[0] == nil {
			t.Fatalf("visit row %d metadata mismatch: num=%d cols=%d", visitSeen, row.Number, len(row.Values))
		}
		wantPrefix := fmt.Sprintf("%02d:00:", visitSeen)
		if !strings.HasPrefix(*row.Values[0], wantPrefix) {
			t.Fatalf("visit row %d col0 prefix mismatch: got %q", visitSeen, (*row.Values[0])[:min(10, len(*row.Values[0]))])
		}
		visitSeen++
		return nil
	}); err != nil {
		t.Fatalf("visit failed: %v", err)
	}
	if visitSeen != totalRows {
		t.Fatalf("visit saw %d rows, want %d", visitSeen, totalRows)
	}
}

func BenchmarkSQLCaptureFreezeVisitAndRaw(b *testing.B) {
	configureTestStorage(b.TempDir(), func(k, v string) error { b.Setenv(k, v); return nil })
	const rows = 5000
	const cols = 8
	sampleVals := make([]string, cols)
	samplePtrs := make([]*string, cols)
	for j := range cols {
		if j%2 == 0 {
			sampleVals[j] = fmt.Sprintf("12345.%02d", j)
		} else {
			sampleVals[j] = fmt.Sprintf("customer-record-value-%04d", j)
		}
		samplePtrs[j] = &sampleVals[j]
	}
	colNames := make([]string, cols)
	for j := range cols {
		colNames[j] = fmt.Sprintf("col%d", j)
	}
	kinds := "ntntntnt"

	b.Run("Freeze5k", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			c := &sqlCapture{}
			err := c.freeze(b.Context(), func(begin func([]string) error, emit func(sqlResultRow) error) error {
				if err := begin(colNames); err != nil {
					return err
				}
				for i := range rows {
					if err := emit(sqlResultRow{Number: i + 1, Kinds: kinds, Values: samplePtrs}); err != nil {
						return err
					}
				}
				return nil
			})
			if err != nil {
				b.Fatal(err)
			}
			c.dispose()
		}
	})

	c := &sqlCapture{}
	if err := c.freeze(b.Context(), func(begin func([]string) error, emit func(sqlResultRow) error) error {
		if err := begin(colNames); err != nil {
			return err
		}
		for i := range rows {
			if err := emit(sqlResultRow{Number: i + 1, Kinds: kinds, Values: samplePtrs}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		b.Fatal(err)
	}
	defer c.dispose()

	b.Run("LastPage100", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			page, err := c.page(b.Context(), len(c.pages)-1)
			if err != nil || len(page.Rows) != 100 || page.Rows[99].Number != rows || page.More {
				b.Fatal("invalid final page", err)
			}
		}
	})

	b.Run("Visit5k", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			n := 0
			if err := c.visit(b.Context(), c.firstPage(), c.count, func(row sqlResultRow) error {
				n += len(row.Values)
				return nil
			}); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("VisitRaw5k", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			n := 0
			if err := c.visitRaw(b.Context(), c.firstPage(), c.count, func(values []string, kinds string, uncached []int) error {
				n += len(values)
				return nil
			}); err != nil {
				b.Fatal(err)
			}
		}
	})
}
