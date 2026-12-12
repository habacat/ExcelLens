package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"excellens/internal/formats"
	"excellens/internal/querycache"
	"excellens/internal/workbook"
)

func TestDistinctQueryBeyondLimitAndCompleteCache(t *testing.T) {
	var csv strings.Builder
	csv.WriteString("code,group\n")
	for i := range formats.FilterSetValues + 1 {
		fmt.Fprintf(&csv, "code%04d,普通\n", i)
	}
	csv.WriteString("ABC,北京\nabc,北京作废\nABC,上海\n")
	file := filepath.Join(t.TempDir(), "distinct.csv")
	if err := os.WriteFile(file, []byte(csv.String()), 0600); err != nil {
		t.Fatal(err)
	}
	app := openTreeTestApp(t, file)
	wb := app.currentWorkbook()
	base := "/api/filter/distinct?headerRow=1&sheet=" + url.QueryEscape(wb.Sheets[0].Name)
	type response struct {
		Values            []workbook.DistinctValue
		Cached, Truncated bool
	}
	get := func(col int, query string, advanced bool) response {
		path := fmt.Sprintf("%s&column=%d&q=%s", base, col, url.QueryEscape(query))
		if advanced {
			path += "&advanced=1"
		}
		return decodeResponse[response](t, analysisRequest(t, app, "GET", path, ""))
	}
	if all := get(1, "", false); !all.Truncated || len(all.Values) != formats.FilterSetValues {
		t.Fatalf("expected a bounded initial list, got %d items", len(all.Values))
	}
	if hits := get(1, "abC", false); hits.Truncated || len(hits.Values) != 2 {
		t.Fatalf("missing late plain matches: %+v", hits)
	}
	if hits := get(1, `~"^ABC$"`, true); hits.Truncated || len(hits.Values) != 1 || hits.Values[0] != (workbook.DistinctValue{Value: "ABC", Count: 2}) {
		t.Fatalf("wrong late matches or counts: %+v", hits)
	}
	if all := get(1, "", false); !all.Cached || !all.Truncated || len(all.Values) != formats.FilterSetValues {
		t.Fatal("search replaced the bounded unfiltered list")
	}
	get(2, "", false)
	if hits := get(2, "(北京 OR 上海) NOT 作废", true); !hits.Cached || hits.Truncated || len(hits.Values) != 2 {
		t.Fatalf("complete cache: %+v", hits)
	}
	if all := get(2, "", false); !all.Cached || len(all.Values) != 4 {
		t.Fatal("query mutated shared options")
	}
	for suffix, status := range map[string]int{"&advanced=1&q=%28": 400, "&workbookKey=other": 409} {
		if out := analysisRequest(t, app, "GET", base+"&column=2"+suffix, ""); out.Code != status {
			t.Errorf("query %s: %d, want %d", suffix, out.Code, status)
		}
	}
}

func TestLongDistinctSelectionFitsFilterAndCheckpoint(t *testing.T) {
	isolateTestStorage(t)
	file := filepath.Join(t.TempDir(), "long.csv")
	var csv strings.Builder
	csv.WriteString("code,n\n")
	for i := range 2000 {
		fmt.Fprintf(&csv, "X%04d%s,%d\n", i, strings.Repeat("x", 4995), i)
	}
	csv.WriteString("skip,0\n")
	if err := os.WriteFile(file, []byte(csv.String()), 0600); err != nil {
		t.Fatal(err)
	}
	a := openTreeTestApp(t, file)
	wb := a.currentWorkbook()
	path := "/api/filter/distinct?headerRow=1&column=1&q=X0&sheet=" + url.QueryEscape(wb.Sheets[0].Name)
	type option struct{ Value, ValueID string }
	hits := decodeResponse[struct {
		Values    []option
		Truncated bool
	}](t, analysisRequest(t, a, "GET", path, ""))
	if len(hits.Values) != 1000 || hits.Truncated {
		t.Fatal(len(hits.Values), hits.Truncated)
	}
	path = strings.Replace(path, "q=X0", "q=X", 1)
	all := decodeResponse[struct {
		Values    []option
		Truncated bool
	}](t, analysisRequest(t, a, "GET", path, ""))
	if len(all.Values) != 2000 || all.Truncated {
		t.Fatal(len(all.Values), all.Truncated)
	}
	values, ids := make([]string, 0, 2000), make([]string, 0, 2000)
	for _, item := range all.Values {
		values = append(values, item.Value)
		if item.ValueID != "" {
			ids = append(ids, item.ValueID)
		}
	}
	rule := map[string]any{"column": 1, "operator": "in", "values": values}
	req := map[string]any{"sheet": wb.Sheets[0].Name, "headerRow": 1, "rules": []any{rule}}
	raw, err := json.Marshal(req)
	if err != nil || len(raw) <= formats.FilterRequestBytes {
		t.Fatal("fixture does not exceed request limit", len(raw), err)
	}
	t.Logf("inline bytes=%d, IDs=%d", len(raw), len(ids))
	if len(ids) != len(values) {
		t.Fatal("long options cannot be submitted without repeating their text")
	}
	delete(rule, "values")
	rule["valueIds"] = ids
	compact, err := json.Marshal(req)
	if err != nil || len(compact) > formats.CheckpointDefinitionBytes {
		t.Fatal("compact selection too large", len(compact), err)
	}
	t.Logf("compact bytes=%d", len(compact))
	var request filterRequest
	if err := decodeSavedConfig(compact, &request); err != nil {
		t.Fatal(err)
	}
	check := func(app *App, job *FilterJob) {
		t.Helper()
		positions := filterCheckpointPositions(t, app, job)
		if len(positions) != 2001 {
			t.Fatal("wrong count", len(positions))
		}
		for i, pos := range positions {
			if i != pos {
				t.Fatalf("position %d = %d", i, pos)
			}
		}
	}
	check(a, startViewFilter(t, a, newFilterSpec(request.Rules, request.options())))
	durable := filterCheckpointStart(t, a, request)
	check(a, durable)
	// Two checklists still fit the ordinary request but exceed the durable
	// definition limit. A rejected start must leave the prior result usable.
	oversize := request
	oversize.Book, oversize.WorkbookKey, oversize.Recoverable = sourceBookID(wb), wb.Fingerprint, true
	second := request.Rules[0]
	second.Column = 2
	oversize.Rules = []workbook.FilterRule{request.Rules[0], second}
	checkpointCall(t, a, "/api/filter/start", oversize, http.StatusRequestEntityTooLarge)
	check(a, durable)
	manifest := checkpointManifest(t, durable.TaskID)
	a.Close()
	reopened := checkpointOpen(t, file)
	check(reopened, filterCheckpointResume(t, reopened, manifest))
}

func TestDistinctUnicodeSearchIndicesAndEviction(t *testing.T) {
	isolateTestStorage(t)
	var csv strings.Builder
	csv.WriteString("complete,partial\n")
	for i := range formats.FilterSetValues + 1 {
		fmt.Fprintf(&csv, "other,n%04d\n", i)
	}
	for _, value := range []string{"I", "ΟΣ", "K", "ς"} {
		fmt.Fprintf(&csv, "%s,%s\n", value, value)
	}
	file := filepath.Join(t.TempDir(), "unicode.csv")
	if err := os.WriteFile(file, []byte(csv.String()), 0600); err != nil {
		t.Fatal(err)
	}
	a := openTreeTestApp(t, file)
	base := "/api/filter/distinct?sheet=" + url.QueryEscape(a.currentWorkbook().Sheets[0].Name) + "&headerRow=1"
	type response struct {
		Values            []workbook.DistinctValue
		SetID             string
		Indices           []int
		Truncated, Cached bool
	}
	get := func(col int, q, set string) response {
		t.Helper()
		path := fmt.Sprintf("%s&column=%d&q=%s&setId=%s", base, col, url.QueryEscape(q), url.QueryEscape(set))
		return decodeResponse[response](t, analysisRequest(t, a, "GET", path, ""))
	}
	complete, partial := get(1, "", ""), get(2, "", "")
	if complete.SetID == "" || !partial.Truncated || partial.SetID != "" {
		t.Fatal("wrong set identity")
	}
	for q, want := range map[string]string{"İ": "I", "σ": "ΟΣ", "k": "K", "ς": "ς"} {
		indexed := get(1, q, complete.SetID)
		if !indexed.Cached || len(indexed.Values) != 0 || indexed.SetID != complete.SetID || len(indexed.Indices) != 1 || complete.Values[indexed.Indices[0]].Value != want {
			t.Fatalf("cached %q: %+v", q, indexed)
		}
		for _, col := range []int{1, 2} {
			full := get(col, q, "expired")
			if full.Truncated || len(full.Values) != 1 || full.Values[0].Value != want {
				t.Fatalf("column %d %q: %+v", col, q, full)
			}
		}
	}
	a.distinctCache.Clear()
	hit := get(1, "σ", complete.SetID)
	if hit.Cached || len(hit.Indices) != 0 || len(hit.Values) != 1 || hit.Values[0].Value != "ΟΣ" {
		t.Fatalf("stale positions: %+v", hit)
	}
}

func TestSlowDistinctResponseKeepsBudgetWithoutHoldingScanLocks(t *testing.T) {
	a := queryHistoryFixture(t)
	wb := a.currentWorkbook()
	key := distinctKey{wb.Fingerprint, wb.Sheets[0].Path, 1, 1}
	b := querycache.NewBudget(100)
	a.distinctCache = querycache.New[distinctKey, DistinctCache](b, 100, 2)
	value := strings.Repeat("a", filterStringChunk-1) + "🙂\t\n<&\"" + strings.Repeat("中", 70000)
	list := DistinctCache{ID: "verified", Items: []workbook.DistinctValue{{Value: value, Count: 7, ValueID: "id"}}}
	a.distinctCache.Put(key, list, 60)
	w := &filterStatusBlockedWriter{header: make(http.Header), entered: make(chan struct{}), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(w.release) })
	defer release()
	done := make(chan struct{})
	urlPath := "/api/filter/distinct?sheet=" + url.QueryEscape(wb.Sheets[0].Name) + "&column=1&headerRow=1"
	go func() { defer close(done); a.handleFilterDistinct(w, httptest.NewRequest("GET", urlPath, nil)) }()
	select {
	case <-w.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("write not reached")
	}
	a.distinctCache.Clear()
	if b.Reserve(41) != nil || filterResponseBudget.Used() < list.bytes() {
		t.Fatal("slow client not charged")
	}
	if !a.cacheMu.TryLock() {
		t.Fatal("slow client retains workbook lock")
	}
	a.cacheMu.Unlock()
	if len(a.querySem) != 0 {
		t.Fatal("slow client retains scan slot")
	}
	release()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("response stuck")
	}
	space := b.Reserve(100)
	if space == nil || filterResponseBudget.Used() != 0 {
		t.Fatal("released response remains charged")
	}
	space.Close()
	wr := httptest.NewRecorder()
	writeFilterOptions(wr, httptest.NewRequest("GET", urlPath, nil), list, true)
	var got struct {
		Values []workbook.DistinctValue
		Cached bool
		SetID  string
	}
	if err := json.Unmarshal(wr.Body.Bytes(), &got); err != nil || len(got.Values) != 1 || got.Values[0] != list.Items[0] || !got.Cached || got.SetID != list.ID {
		t.Fatal("corrupt chunked JSON", err)
	}
}

func TestFilterResponseBudgetRejectsColdScanBeforeRetainingOptions(t *testing.T) {
	a := queryHistoryFixture(t)
	wb := a.currentWorkbook()
	key := distinctKey{wb.Fingerprint, wb.Sheets[0].Path, 1, 1}
	path := "/api/filter/distinct?sheet=" + url.QueryEscape(wb.Sheets[0].Name) + "&column=1&headerRow=1"
	release, err := filterResponseBudget.Reserve(formats.FilterResponseBytes-formats.FilterOptionBytes, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	get := func() int {
		w := httptest.NewRecorder()
		a.handleFilterDistinct(w, httptest.NewRequest("GET", path, nil))
		return w.Code
	}
	if get() != http.StatusTooManyRequests || a.distinctCache.Touch(key) || len(a.querySem) != 0 {
		t.Fatal("over-budget scan built a result or leaked admission")
	}
	release()
	if get() != http.StatusOK || !a.distinctCache.Touch(key) || filterResponseBudget.Used() != 0 {
		t.Fatal("retry after release failed")
	}
	releaseHit, err := filterResponseBudget.Reserve(formats.FilterResponseBytes-2*filterResponseScratch, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseHit()
	if get() != http.StatusOK {
		t.Fatal("small cached response charged the cold scan maximum")
	}
}
