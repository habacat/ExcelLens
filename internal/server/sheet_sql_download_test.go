package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"excellens/internal/formats"
	"excellens/internal/i18n"
	"excellens/internal/taskmanager"
	"excellens/internal/workbook"
)

type failingAfterBytesWriter struct {
	*httptest.ResponseRecorder
	limit   int
	written int
	err     error
}

func (w *failingAfterBytesWriter) Write(p []byte) (int, error) {
	if w.written >= w.limit {
		return 0, w.err
	}
	remain := w.limit - w.written
	if len(p) <= remain {
		n, err := w.ResponseRecorder.Write(p)
		w.written += n
		return n, err
	}
	n, _ := w.ResponseRecorder.Write(p[:remain])
	w.written += n
	return n, w.err
}

type blockingDownloadWriter struct {
	*httptest.ResponseRecorder
	enteredOnce sync.Once
	entered     chan struct{}
	release     <-chan struct{}
}

func (w *blockingDownloadWriter) Write(p []byte) (int, error) {
	w.enteredOnce.Do(func() {
		close(w.entered)
		<-w.release
	})
	return w.ResponseRecorder.Write(p)
}

func stageSimpleDownload(t *testing.T, a *App, amount string) string {
	t.Helper()
	w := httptest.NewRecorder()
	a.serveSQLXLSX(w, httptest.NewRequest(http.MethodPost, "/api/sheet/sql", nil), sqlXLSXDownload, func(begin func([]string) error, emit func(sqlResultRow) error) error {
		if err := begin([]string{"amount"}); err != nil {
			return err
		}
		v := amount
		return emit(sqlResultRow{Values: []*string{&v}, Kinds: "n"})
	})
	if w.Code != http.StatusOK {
		t.Fatalf("stage download failed: status=%d body=%s", w.Code, w.Body.String())
	}
	got := decodeResponse[struct {
		DownloadURL string `json:"downloadUrl"`
	}](t, w)
	if !strings.HasPrefix(got.DownloadURL, sqlDownloadPath+"?ticket=") {
		t.Fatalf("unexpected downloadUrl: %q", got.DownloadURL)
	}
	return got.DownloadURL
}

func ticketFromURL(u string) string {
	_, after, ok := strings.Cut(u, "ticket=")
	if !ok {
		return ""
	}
	ticket, _, _ := strings.Cut(after, "&")
	return ticket
}

func TestSQLDownloadResumableRangeHeadETagAndMethods(t *testing.T) {
	a, book := sqlTwoSheets(t)
	a.sqlDownloads.grace = 50 * time.Millisecond
	req := sheetSQLRequest{Book: book, Sheet: "First", SQL: "SELECT amount FROM sheet", Output: sqlXLSXDownload}
	got := decodeResponse[struct {
		DownloadURL string `json:"downloadUrl"`
	}](t, sqlHTTP(t, a, req))
	if !strings.HasPrefix(got.DownloadURL, sqlDownloadPath+"?ticket=") {
		t.Fatal("missing download URL")
	}

	call := func(app *App, method string, headers map[string]string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(method, got.DownloadURL, nil)
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		app.handleSQLDownload(w, r)
		return w
	}

	// Cross-session isolation.
	if w := call(&App{}, http.MethodGet, nil); w.Code != http.StatusNotFound {
		t.Fatalf("other session got %d, want 404", w.Code)
	}
	// Unsupported method returns 405 with Allow: GET, HEAD.
	if w := call(a, http.MethodPost, nil); w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != "GET, HEAD" {
		t.Fatalf("POST got code=%d allow=%q", w.Code, w.Header().Get("Allow"))
	}

	// HEAD probes metadata without body and exposes Accept-Ranges & strong ETag.
	head := call(a, http.MethodHead, nil)
	if head.Code != http.StatusOK || head.Body.Len() != 0 {
		t.Fatalf("HEAD code=%d len=%d", head.Code, head.Body.Len())
	}
	etag := head.Header().Get("ETag")
	if !strings.HasPrefix(etag, `"`) || !strings.HasSuffix(etag, `"`) || strings.HasPrefix(etag, `W/`) {
		t.Fatalf("expected strong ETag, got %q", etag)
	}
	if head.Header().Get("Accept-Ranges") != "bytes" {
		t.Fatalf("missing Accept-Ranges: %q", head.Header().Get("Accept-Ranges"))
	}
	totalLen, err := strconv.Atoi(head.Header().Get("Content-Length"))
	if err != nil || totalLen <= 200 {
		t.Fatalf("unexpected Content-Length: %q (%v)", head.Header().Get("Content-Length"), err)
	}

	// Mismatched If-Range falls back to 200 full body (before grace expires).
	full := call(a, http.MethodGet, map[string]string{"Range": "bytes=0-99", "If-Range": `"0000"`})
	if full.Code != http.StatusOK || full.Body.Len() != totalLen {
		t.Fatalf("mismatched If-Range got code=%d len=%d want 200/%d", full.Code, full.Body.Len(), totalLen)
	}

	// Re-stage a fresh ticket to test two-part Range + matching If-Range reassembly cleanly.
	a.sqlDownloads.grace = 200 * time.Millisecond
	url2 := stageSimpleDownload(t, a, "9007199254740993.125")
	call2 := func(method string, headers map[string]string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(method, url2, nil)
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		a.handleSQLDownload(w, r)
		return w
	}
	h2 := call2(http.MethodHead, nil)
	etag2 := h2.Header().Get("ETag")
	size2, _ := strconv.Atoi(h2.Header().Get("Content-Length"))

	p1 := call2(http.MethodGet, map[string]string{"Range": "bytes=0-99", "If-Range": etag2})
	if p1.Code != http.StatusPartialContent || p1.Body.Len() != 100 || p1.Header().Get("Content-Range") != fmt.Sprintf("bytes 0-99/%d", size2) {
		t.Fatalf("part1 code=%d len=%d range=%q", p1.Code, p1.Body.Len(), p1.Header().Get("Content-Range"))
	}
	p2 := call2(http.MethodGet, map[string]string{"Range": "bytes=100-", "If-Range": etag2})
	if p2.Code != http.StatusPartialContent || p2.Body.Len() != size2-100 || p2.Header().Get("Content-Range") != fmt.Sprintf("bytes 100-%d/%d", size2-1, size2) {
		t.Fatalf("part2 code=%d len=%d range=%q", p2.Code, p2.Body.Len(), p2.Header().Get("Content-Range"))
	}
	reassembled := append(append([]byte(nil), p1.Body.Bytes()...), p2.Body.Bytes()...)
	if !bytes.Equal(reassembled, full.Body.Bytes()) {
		// Verify exact XLSX validity and match against a full GET of url2.
		full2 := call2(http.MethodGet, nil)
		if full2.Code != http.StatusOK || !bytes.Equal(reassembled, full2.Body.Bytes()) {
			t.Fatalf("reassembled range bytes differ from full GET (code=%d)", full2.Code)
		}
	}
	parts := exportCheckpointParts(t, reassembled)
	if !strings.Contains(parts["xl/worksheets/sheet1.xml"], "9007199254740993.125") {
		t.Fatal("reassembled XLSX missing expected cell")
	}

	// Both tickets were completed; wait for grace period expiry and verify cleanup + budget release.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if a.sqlDownloadStageBudget().Used() == 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if a.sqlDownloadStageBudget().Used() != 0 {
		t.Fatalf("download budget leaked after completed grace expiry: %d", a.sqlDownloadStageBudget().Used())
	}
	if w := call2(http.MethodGet, nil); w.Code != http.StatusNotFound {
		t.Fatalf("expired ticket returned %d, want 404", w.Code)
	}
}

func TestSQLDownloadInterruptedGetRemainsResumable(t *testing.T) {
	isolateTestStorage(t)
	a := &App{}
	defer a.Close()
	u := stageSimpleDownload(t, a, "9007199254740993.125")
	ticket := ticketFromURL(u)

	// Interrupt first GET after 100 bytes.
	broken := &failingAfterBytesWriter{
		ResponseRecorder: httptest.NewRecorder(),
		limit:            100,
		err:              errors.New("client disconnected"),
	}
	a.handleSQLDownload(broken, httptest.NewRequest(http.MethodGet, u, nil))
	if broken.written != 100 {
		t.Fatalf("expected 100 written before failure, got %d", broken.written)
	}
	etag := broken.Header().Get("ETag")

	// Entry must NOT be marked completed after an interrupted GET.
	a.sqlDownloads.mu.Lock()
	entry := a.sqlDownloads.pending[ticket]
	completed := entry != nil && entry.completed
	active := 0
	if entry != nil {
		active = entry.activeReaders
	}
	a.sqlDownloads.mu.Unlock()
	if entry == nil || completed || active != 0 {
		t.Fatalf("interrupted GET corrupted entry state: entry=%v completed=%v active=%d", entry != nil, completed, active)
	}

	// Resume tail via Range + matching If-Range.
	tail := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, u, nil)
	req.Header.Set("Range", "bytes=100-")
	req.Header.Set("If-Range", etag)
	a.handleSQLDownload(tail, req)
	if tail.Code != http.StatusPartialContent {
		t.Fatalf("resumed range failed: %d", tail.Code)
	}
	reassembled := append(append([]byte(nil), broken.Body.Bytes()...), tail.Body.Bytes()...)

	// Full GET retry also still works during the grace window and matches byte-for-byte.
	full := httptest.NewRecorder()
	a.handleSQLDownload(full, httptest.NewRequest(http.MethodGet, u, nil))
	if full.Code != http.StatusOK || !bytes.Equal(reassembled, full.Body.Bytes()) {
		t.Fatalf("full retry mismatch: code=%d len=%d vs %d", full.Code, full.Body.Len(), len(reassembled))
	}
	parts := exportCheckpointParts(t, reassembled)
	if !strings.Contains(parts["xl/worksheets/sheet1.xml"], "9007199254740993.125") {
		t.Fatal("resumed XLSX content invalid")
	}
}

func TestSQLDownloadConcurrencyLimitsMaxClaimsAndRace(t *testing.T) {
	isolateTestStorage(t)
	a := &App{}
	defer a.Close()
	u := stageSimpleDownload(t, a, "42.5")
	ticket := ticketFromURL(u)

	a.sqlDownloads.mu.Lock()
	stagedPath := a.sqlDownloads.pending[ticket].lease.Value().path
	a.sqlDownloads.mu.Unlock()

	// Saturate SQLDownloadMaxConcurrent (4) active readers simultaneously.
	release := make(chan struct{})
	writers := make([]*blockingDownloadWriter, formats.SQLDownloadMaxConcurrent)
	var wg sync.WaitGroup
	for i := range formats.SQLDownloadMaxConcurrent {
		bw := &blockingDownloadWriter{
			ResponseRecorder: httptest.NewRecorder(),
			entered:          make(chan struct{}),
			release:          release,
		}
		writers[i] = bw
		wg.Go(func() {
			a.handleSQLDownload(bw, httptest.NewRequest(http.MethodGet, u, nil))
		})
		<-bw.entered
	}

	// Excess concurrent reader must get 429 and MUST NOT burn a claim.
	excess := httptest.NewRecorder()
	a.handleSQLDownload(excess, httptest.NewRequest(http.MethodGet, u, nil))
	if excess.Code != http.StatusTooManyRequests {
		t.Fatalf("excess concurrent download got %d, want 429 (%s)", excess.Code, excess.Body.String())
	}
	var errResp struct {
		Code i18n.Key `json:"code"`
	}
	if err := json.Unmarshal(excess.Body.Bytes(), &errResp); err != nil || errResp.Code != "service.sqlDownload.tooManyConcurrent" {
		t.Fatalf("unexpected 429 payload: %s", excess.Body.String())
	}
	a.sqlDownloads.mu.Lock()
	claimsAfterExcess := a.sqlDownloads.pending[ticket].claims
	a.sqlDownloads.mu.Unlock()
	if claimsAfterExcess != formats.SQLDownloadMaxConcurrent {
		t.Fatalf("429 burned a claim: got %d, want %d", claimsAfterExcess, formats.SQLDownloadMaxConcurrent)
	}

	close(release)
	wg.Wait()
	ref := writers[0].Body.Bytes()
	for i, bw := range writers {
		if bw.Code != http.StatusOK || !bytes.Equal(bw.Body.Bytes(), ref) {
			t.Fatalf("concurrent reader %d failed: code=%d len=%d", i, bw.Code, bw.Body.Len())
		}
	}

	// Exhaust remaining claims up to SQLDownloadMaxClaims (64).
	remaining := formats.SQLDownloadMaxClaims - formats.SQLDownloadMaxConcurrent
	for i := range remaining {
		w := httptest.NewRecorder()
		a.handleSQLDownload(w, httptest.NewRequest(http.MethodGet, u, nil))
		if w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), ref) {
			t.Fatalf("claim %d/%d failed: code=%d", i+1+formats.SQLDownloadMaxConcurrent, formats.SQLDownloadMaxClaims, w.Code)
		}
	}

	// 65th claim must return 404, file must be deleted, budget must be 0.
	afterMax := httptest.NewRecorder()
	a.handleSQLDownload(afterMax, httptest.NewRequest(http.MethodGet, u, nil))
	if afterMax.Code != http.StatusNotFound {
		t.Fatalf("post-max claim got %d, want 404", afterMax.Code)
	}
	if _, err := os.Stat(stagedPath); !os.IsNotExist(err) {
		t.Fatalf("staged file still exists after max claims: %v", err)
	}
	if used := a.sqlDownloadStageBudget().Used(); used != 0 {
		t.Fatalf("budget leaked after max claims: %d", used)
	}
}

func TestSQLDownloadActiveReaderSurvivesSimultaneousExpiryAndAppClose(t *testing.T) {
	t.Run("TTL expiry during active read", func(t *testing.T) {
		isolateTestStorage(t)
		a := &App{}
		defer a.Close()

		// Stage a file with a short 20ms TTL directly via reserve/commit.
		file, err := newSQLStageFile("ttl.xlsx")
		if err != nil {
			t.Fatal(err)
		}
		payload := bytes.Repeat([]byte("PK-TEST-XLSX-DATA-"), 200)
		res := a.sqlDownloadStageBudget().NewReservation()
		if err := res.Reserve(int64(len(payload)), nil); err != nil {
			t.Fatal(err)
		}
		if _, err := file.Write(payload); err != nil {
			t.Fatal(err)
		}
		if err := file.closeWriter(); err != nil {
			t.Fatal(err)
		}
		staged := &sqlStagedDownload{
			path:    file.path,
			size:    int64(len(payload)),
			etag:    `"test-ttl"`,
			modTime: time.Now().UTC().Truncate(time.Second),
		}
		lease := taskmanager.NewLease(staged, func() {
			file.discard()
			res.Release()
		})
		commit, releaseSlot, err := a.sqlDownloads.reserve()
		if err != nil {
			t.Fatal(err)
		}
		token, err := commit(lease, 30*time.Millisecond)
		if err != nil {
			releaseSlot()
			t.Fatal(err)
		}
		u := sqlDownloadPath + "?ticket=" + token

		release := make(chan struct{})
		bw := &blockingDownloadWriter{
			ResponseRecorder: httptest.NewRecorder(),
			entered:          make(chan struct{}),
			release:          release,
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			a.handleSQLDownload(bw, httptest.NewRequest(http.MethodGet, u, nil))
		}()
		<-bw.entered

		// Wait until TTL fires and removes the entry from store while reader is paused.
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			a.sqlDownloads.mu.Lock()
			_, stillPending := a.sqlDownloads.pending[token]
			a.sqlDownloads.mu.Unlock()
			if !stillPending {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if _, err := os.Stat(staged.path); err != nil {
			t.Fatalf("file deleted while active reader still holds lease: %v", err)
		}
		if a.sqlDownloadStageBudget().Used() != int64(len(payload)) {
			t.Fatalf("budget released early while active reader running: %d", a.sqlDownloadStageBudget().Used())
		}

		// Unblock reader: transfer completes intact, then stage & budget are cleaned up.
		close(release)
		<-done
		if bw.Code != http.StatusOK || !bytes.Equal(bw.Body.Bytes(), payload) {
			t.Fatalf("reader failed after TTL expiry: code=%d len=%d", bw.Code, bw.Body.Len())
		}
		if _, err := os.Stat(staged.path); !os.IsNotExist(err) {
			t.Fatalf("file still present after final reader exited: %v", err)
		}
		if used := a.sqlDownloadStageBudget().Used(); used != 0 {
			t.Fatalf("budget leaked after final reader exited: %d", used)
		}
	})

	t.Run("App.Close during active read", func(t *testing.T) {
		isolateTestStorage(t)
		a := &App{}
		u := stageSimpleDownload(t, a, "1234.56")
		ticket := ticketFromURL(u)

		a.sqlDownloads.mu.Lock()
		stagedPath := a.sqlDownloads.pending[ticket].lease.Value().path
		a.sqlDownloads.mu.Unlock()

		release := make(chan struct{})
		bw := &blockingDownloadWriter{
			ResponseRecorder: httptest.NewRecorder(),
			entered:          make(chan struct{}),
			release:          release,
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			a.handleSQLDownload(bw, httptest.NewRequest(http.MethodGet, u, nil))
		}()
		<-bw.entered

		// Close app concurrently while reader is streaming.
		a.Close()
		if _, err := os.Stat(stagedPath); err != nil {
			t.Fatalf("App.Close removed file while reader still active: %v", err)
		}

		close(release)
		<-done
		if bw.Code != http.StatusOK {
			t.Fatalf("reader failed during App.Close: %d", bw.Code)
		}
		parts := exportCheckpointParts(t, bw.Body.Bytes())
		if !strings.Contains(parts["xl/worksheets/sheet1.xml"], "1234.56") {
			t.Fatal("reader received corrupt XLSX during App.Close")
		}
		if _, err := os.Stat(stagedPath); !os.IsNotExist(err) {
			t.Fatalf("file leaked after App.Close + reader exit: %v", err)
		}
		if used := a.sqlDownloadStageBudget().Used(); used != 0 {
			t.Fatalf("budget leaked after App.Close + reader exit: %d", used)
		}
	})
}

func TestSQLDownloadUpfrontSlotRejectionAndEvictionUnderPressure(t *testing.T) {
	isolateTestStorage(t)
	a, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	urls := make([]string, formats.SQLPendingDownloads)
	for i := range formats.SQLPendingDownloads {
		urls[i] = stageSimpleDownload(t, a, strconv.Itoa(i+1))
	}

	// 9th export must fail upfront with 503 WITHOUT calling stream.
	var streamCalled atomic.Bool
	w := httptest.NewRecorder()
	a.serveSQLXLSX(w, httptest.NewRequest(http.MethodPost, "/api/sheet/sql", nil), sqlXLSXDownload, func(begin func([]string) error, emit func(sqlResultRow) error) error {
		streamCalled.Store(true)
		return begin([]string{"a"})
	})
	if w.Code != http.StatusServiceUnavailable || streamCalled.Load() {
		t.Fatalf("9th export should reject upfront with 503 without calling stream: code=%d streamCalled=%v body=%s", w.Code, streamCalled.Load(), w.Body.String())
	}
	var errResp struct {
		Code i18n.Key `json:"code"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &errResp); err != nil || errResp.Code != "service.sqlDownload.tooManyPending" {
		t.Fatalf("expected tooManyPending code, got %s", w.Body.String())
	}

	// Live database handler must ALSO reject upfront before opening DB.
	dbResp := reconcilePost(t, a, "/api/database/query", map[string]any{
		"connection": map[string]any{"engine": "postgres", "host": "127.0.0.1", "port": 1, "database": "x", "user": "x"},
		"table":      map[string]any{"name": "ledger"},
		"sql":        "SELECT * FROM sheet",
		"output":     sqlXLSXDownload,
	})
	if dbResp.Code != http.StatusServiceUnavailable {
		t.Fatalf("database xlsx-download should fail upfront with 503 before DB open, got %d: %s", dbResp.Code, dbResp.Body.String())
	}

	// Complete the first pending download so it becomes eligible for eviction.
	firstTicket := ticketFromURL(urls[0])
	a.sqlDownloads.mu.Lock()
	firstPath := a.sqlDownloads.pending[firstTicket].lease.Value().path
	a.sqlDownloads.mu.Unlock()

	getFirst := httptest.NewRecorder()
	a.handleSQLDownload(getFirst, httptest.NewRequest(http.MethodGet, urls[0], nil))
	if getFirst.Code != http.StatusOK {
		t.Fatalf("first download failed: %d", getFirst.Code)
	}

	// 9th export now evicts the completed idle entry and succeeds!
	ninthURL := stageSimpleDownload(t, a, "999")
	getNinth := httptest.NewRecorder()
	a.handleSQLDownload(getNinth, httptest.NewRequest(http.MethodGet, ninthURL, nil))
	if getNinth.Code != http.StatusOK {
		t.Fatalf("9th download failed: %d", getNinth.Code)
	}
	if _, err := os.Stat(firstPath); !os.IsNotExist(err) {
		t.Fatalf("evicted completed file still exists: %v", err)
	}
	evictedResp := httptest.NewRecorder()
	a.handleSQLDownload(evictedResp, httptest.NewRequest(http.MethodGet, urls[0], nil))
	if evictedResp.Code != http.StatusNotFound {
		t.Fatalf("evicted ticket returned %d, want 404", evictedResp.Code)
	}
}

func TestSQLDownloadFileSizeLimitStageBudgetAndDiskPreflight(t *testing.T) {
	t.Run("per-file size limit", func(t *testing.T) {
		isolateTestStorage(t)
		a := &App{}
		defer a.Close()
		a.sqlXLSXFileLimit = 512

		w := httptest.NewRecorder()
		a.serveSQLXLSX(w, httptest.NewRequest(http.MethodPost, "/api/sheet/sql", nil), sqlXLSXDownload, func(begin func([]string) error, emit func(sqlResultRow) error) error {
			if err := begin([]string{"payload"}); err != nil {
				return err
			}
			v := strings.Repeat("x", 2048)
			return emit(sqlResultRow{Values: []*string{&v}, Kinds: "t"})
		})
		if w.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for file size limit, got %d: %s", w.Code, w.Body.String())
		}
		var resp struct {
			Code i18n.Key `json:"code"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || resp.Code != "service.sqlDownload.fileSizeLimitExceeded" {
			t.Fatalf("unexpected error payload: %s", w.Body.String())
		}
		if used := a.sqlDownloadStageBudget().Used(); used != 0 {
			t.Fatalf("budget leaked after file limit failure: %d", used)
		}
	})

	t.Run("cumulative budget enforcement and completed eviction", func(t *testing.T) {
		isolateTestStorage(t)
		a := &App{}
		defer a.Close()

		// Measure one simple XLSX file's exact staged size.
		probeURL := stageSimpleDownload(t, a, "100")
		oneFileBytes := a.sqlDownloadStageBudget().Used()
		if oneFileBytes <= 0 {
			t.Fatalf("expected positive budget usage, got %d", oneFileBytes)
		}
		a.Close()

		// Fresh app with budget large enough for 1 file, too small for 2.
		a2 := &App{}
		defer a2.Close()
		a2.sqlDownloadBudget = taskmanager.NewByteBudget(oneFileBytes + oneFileBytes/2)

		u1 := stageSimpleDownload(t, a2, "100")
		if a2.sqlDownloadStageBudget().Used() != oneFileBytes {
			t.Fatalf("unexpected budget after 1st file: got %d want %d", a2.sqlDownloadStageBudget().Used(), oneFileBytes)
		}

		// Second export fails with 503 stageBudgetExceeded because 1st is not completed yet.
		w2 := httptest.NewRecorder()
		a2.serveSQLXLSX(w2, httptest.NewRequest(http.MethodPost, "/api/sheet/sql", nil), sqlXLSXDownload, func(begin func([]string) error, emit func(sqlResultRow) error) error {
			if err := begin([]string{"amount"}); err != nil {
				return err
			}
			v := "200"
			return emit(sqlResultRow{Values: []*string{&v}, Kinds: "n"})
		})
		if w2.Code != http.StatusServiceUnavailable {
			t.Fatalf("expected 503 for budget full, got %d: %s", w2.Code, w2.Body.String())
		}
		var resp struct {
			Code i18n.Key `json:"code"`
		}
		if err := json.Unmarshal(w2.Body.Bytes(), &resp); err != nil || resp.Code != "service.sqlDownload.stageBudgetExceeded" {
			t.Fatalf("unexpected budget error payload: %s", w2.Body.String())
		}
		if a2.sqlDownloadStageBudget().Used() != oneFileBytes {
			t.Fatalf("failed 2nd export leaked budget: got %d want %d", a2.sqlDownloadStageBudget().Used(), oneFileBytes)
		}

		// Complete 1st download so onBudgetFull can evict it when 2nd retries.
		get1 := httptest.NewRecorder()
		a2.handleSQLDownload(get1, httptest.NewRequest(http.MethodGet, u1, nil))
		if get1.Code != http.StatusOK {
			t.Fatalf("complete 1st download failed: %d", get1.Code)
		}
		u2 := stageSimpleDownload(t, a2, "200")
		get2 := httptest.NewRecorder()
		a2.handleSQLDownload(get2, httptest.NewRequest(http.MethodGet, u2, nil))
		if get2.Code != http.StatusOK {
			t.Fatalf("2nd download after eviction failed: %d", get2.Code)
		}
		_ = probeURL
		a2.Close()
		if a2.sqlDownloadStageBudget().Used() != 0 {
			t.Fatalf("budget leaked after Close: %d", a2.sqlDownloadStageBudget().Used())
		}
	})

	t.Run("disk preflight rejects before stream", func(t *testing.T) {
		isolateTestStorage(t)
		a := &App{}
		defer a.Close()
		a.sqlSpaceCheck = func(dir string, required uint64) error {
			return i18n.Error("diagnostic.localstore.space.insufficientDiskSpaceRequiredAvailable", i18n.Args{
				"path":       dir,
				"diskBytes":  "64.0 MB",
				"diskBytes2": "10.0 MB",
			})
		}
		var called atomic.Bool
		w := httptest.NewRecorder()
		a.serveSQLXLSX(w, httptest.NewRequest(http.MethodPost, "/api/sheet/sql", nil), sqlXLSXDownload, func(begin func([]string) error, emit func(sqlResultRow) error) error {
			called.Store(true)
			return begin([]string{"a"})
		})
		if w.Code != http.StatusInsufficientStorage || called.Load() {
			t.Fatalf("expected 507 before stream, got code=%d called=%v body=%s", w.Code, called.Load(), w.Body.String())
		}
		a.sqlDownloads.mu.Lock()
		reserved := a.sqlDownloads.reserved
		a.sqlDownloads.mu.Unlock()
		if reserved != 0 || a.sqlDownloadStageBudget().Used() != 0 {
			t.Fatalf("disk preflight leaked slot=%d or budget=%d", reserved, a.sqlDownloadStageBudget().Used())
		}
	})

	t.Run("cancelled stream releases slot and budget", func(t *testing.T) {
		isolateTestStorage(t)
		a := &App{}
		defer a.Close()
		ctx, cancel := context.WithCancel(t.Context())
		w := httptest.NewRecorder()
		a.serveSQLXLSX(w, httptest.NewRequest(http.MethodPost, "/api/sheet/sql", nil).WithContext(ctx), sqlXLSXDownload, func(begin func([]string) error, emit func(sqlResultRow) error) error {
			if err := begin([]string{"a"}); err != nil {
				return err
			}
			cancel()
			v := "hello"
			return emit(sqlResultRow{Values: []*string{&v}, Kinds: "t"})
		})
		a.sqlDownloads.mu.Lock()
		reserved := a.sqlDownloads.reserved
		pending := len(a.sqlDownloads.pending)
		a.sqlDownloads.mu.Unlock()
		if reserved != 0 || pending != 0 || a.sqlDownloadStageBudget().Used() != 0 {
			t.Fatalf("cancel leaked reserved=%d pending=%d budget=%d", reserved, pending, a.sqlDownloadStageBudget().Used())
		}
	})
}

func TestSheetSQLXLSXUsesExportSemInsteadOfQuerySem(t *testing.T) {
	a, book := sqlTwoSheets(t)

	// Fill querySem completely: XLSX export must still proceed via exportSem.
	for range cap(a.querySem) {
		a.querySem <- struct{}{}
	}
	defer func() {
		for range cap(a.querySem) {
			<-a.querySem
		}
	}()
	w := sqlHTTP(t, a, sheetSQLRequest{Book: book, Sheet: "First", SQL: "SELECT amount FROM sheet", Output: "xlsx"})
	if w.Code != http.StatusOK {
		t.Fatalf("XLSX export blocked on querySem: code=%d body=%s", w.Code, w.Body.String())
	}

	// Fill exportSem completely and pass a cancelled context: must fail with 409.
	for range cap(a.exportSem) {
		a.exportSem <- struct{}{}
	}
	defer func() {
		for range cap(a.exportSem) {
			<-a.exportSem
		}
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
	defer cancel()
	body, _ := json.Marshal(sheetSQLRequest{Book: book, Sheet: "First", SQL: "SELECT amount FROM sheet", Output: "xlsx"})
	rec := httptest.NewRecorder()
	a.handleSheetSQL(rec, httptest.NewRequest(http.MethodPost, "/api/sheet/sql", bytes.NewReader(body)).WithContext(ctx))
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 when exportSem saturated and ctx expires, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestSQLXLSXStageRecoversAfterProcessExit(t *testing.T) {
	const env = "EXCELLENS_TEST_XLSX_CRASH_ROOT"
	if root := os.Getenv(env); root != "" {
		configureTestStorage(root, os.Setenv)
		a := &App{}
		a.serveSQLXLSX(httptest.NewRecorder(), httptest.NewRequest("POST", "/api/sheet/sql", nil), sqlXLSXDownload, func(begin func([]string) error, emit func(sqlResultRow) error) error {
			if err := begin([]string{"amount"}); err != nil {
				return err
			}
			v := "123.45"
			return emit(sqlResultRow{Values: []*string{&v}, Kinds: "n"})
		})
		for _, entry := range a.sqlDownloads.pending {
			fmt.Println("SQLSTAGE " + entry.lease.Value().path)
			time.Sleep(time.Minute)
			return
		}
		t.Fatal("no staged XLSX")
	}
	root := isolateTestStorage(t)
	cmd := exec.Command(os.Args[0], "-test.run=^TestSQLXLSXStageRecoversAfterProcessExit$")
	cmd.Env = append(os.Environ(), env+"="+root)
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	scanner := bufio.NewScanner(pipe)
	var file string
	for scanner.Scan() {
		if strings.HasPrefix(scanner.Text(), "SQLSTAGE ") {
			file = strings.TrimPrefix(scanner.Text(), "SQLSTAGE ")
			break
		}
	}
	rel, err := filepath.Rel(workbook.DatabaseSnapshotRoot(), file)
	if err != nil || file == "" || !filepath.IsLocal(rel) {
		t.Fatal("unexpected stage", rel, err)
	}
	startup := func() {
		t.Helper()
		a, err := New()
		if err != nil {
			t.Fatal(err)
		}
		a.Close()
	}
	startup()
	if st, err := os.Stat(file); err != nil || st.Size() == 0 {
		t.Fatal("active stage was removed", err)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	startup()
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatal("orphan still present", err)
	}
}

func TestSQLDownloadImmediateBudgetReleaseOnCompletionAndEviction(t *testing.T) {
	t.Run("evictCompleted immediately frees ByteBudget after handleSQLDownload", func(t *testing.T) {
		isolateTestStorage(t)
		probe := &App{}
		_ = stageSimpleDownload(t, probe, "100")
		oneFileBytes := probe.sqlDownloadStageBudget().Used()
		probe.Close()
		if oneFileBytes <= 0 {
			t.Fatalf("expected positive file size, got %d", oneFileBytes)
		}

		a := &App{}
		defer a.Close()
		a.sqlDownloadBudget = taskmanager.NewByteBudget(oneFileBytes + oneFileBytes/2)

		for iter := range 32 {
			u := stageSimpleDownload(t, a, strconv.Itoa(iter))
			ticket := ticketFromURL(u)
			a.sqlDownloads.mu.Lock()
			stagedPath := a.sqlDownloads.pending[ticket].lease.Value().path
			a.sqlDownloads.mu.Unlock()

			done := make(chan struct{})
			rec := httptest.NewRecorder()
			go func() {
				defer close(done)
				a.handleSQLDownload(rec, httptest.NewRequest(http.MethodGet, u, nil))
			}()

			// Spin attempting eviction concurrently with handleSQLDownload teardown.
			// Because defer order is rd.Close() -> reqLease.Close() -> finish(complete),
			// the moment evictCompleted() returns true, reqLease is already closed and
			// ByteBudget + staged file must be released synchronously.
			evicted := false
			for !evicted {
				if a.sqlDownloads.evictCompleted() {
					evicted = true
					if used := a.sqlDownloadStageBudget().Used(); used != 0 {
						<-done
						t.Fatalf("iter %d: evictCompleted returned true while ByteBudget still held %d bytes", iter, used)
					}
					if _, err := os.Stat(stagedPath); !os.IsNotExist(err) {
						<-done
						t.Fatalf("iter %d: staged file still exists immediately after evictCompleted: %v", iter, err)
					}
					break
				}
				select {
				case <-done:
					if a.sqlDownloads.evictCompleted() {
						evicted = true
						if used := a.sqlDownloadStageBudget().Used(); used != 0 {
							t.Fatalf("iter %d: evictCompleted after completion left %d bytes in budget", iter, used)
						}
						if _, err := os.Stat(stagedPath); !os.IsNotExist(err) {
							t.Fatalf("iter %d: staged file still exists after evictCompleted: %v", iter, err)
						}
					} else {
						t.Fatalf("iter %d: completed download was not evictable", iter)
					}
				default:
				}
			}
			<-done
			if rec.Code != http.StatusOK {
				t.Fatalf("iter %d: download failed with status %d", iter, rec.Code)
			}
		}
	})

	t.Run("expired entry at completion frees file and budget synchronously", func(t *testing.T) {
		isolateTestStorage(t)
		a := &App{}
		defer a.Close()

		var clockMu sync.Mutex
		now := time.Now()
		a.sqlDownloads.nowFn = func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		}

		u := stageSimpleDownload(t, a, "42.5")
		ticket := ticketFromURL(u)
		a.sqlDownloads.mu.Lock()
		stagedPath := a.sqlDownloads.pending[ticket].lease.Value().path
		a.sqlDownloads.mu.Unlock()

		// Advance clock past TTL while transfer is in progress so finish(true)
		// immediately drops entry.lease. With rd.Close() -> reqLease.Close() ->
		// finish(true), the staged file and budget are freed before return.
		release := make(chan struct{})
		bw := &blockingDownloadWriter{
			ResponseRecorder: httptest.NewRecorder(),
			entered:          make(chan struct{}),
			release:          release,
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			a.handleSQLDownload(bw, httptest.NewRequest(http.MethodGet, u, nil))
		}()
		<-bw.entered
		clockMu.Lock()
		now = now.Add(sqlDownloadLifetime + time.Second)
		clockMu.Unlock()
		close(release)
		<-done

		if bw.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", bw.Code)
		}
		if used := a.sqlDownloadStageBudget().Used(); used != 0 {
			t.Fatalf("budget not freed synchronously on expired completion: %d", used)
		}
		if _, err := os.Stat(stagedPath); !os.IsNotExist(err) {
			t.Fatalf("staged file still present after expired completion: %v", err)
		}
	})
}

func TestSQLDownloadCrossSessionEvictionUnderBudgetPressure(t *testing.T) {
	isolateTestStorage(t)

	// Measure one staged XLSX file's exact budget footprint.
	probe, err := New()
	if err != nil {
		t.Fatal(err)
	}
	_ = stageSimpleDownload(t, probe, "100")
	oneFileBytes := probe.sqlDownloadStageBudget().Used()
	probe.Close()
	if oneFileBytes <= 0 {
		t.Fatalf("expected positive file size, got %d", oneFileBytes)
	}

	root, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	root.sqlDownloadBudget = taskmanager.NewByteBudget(oneFileBytes + oneFileBytes/2)

	tabA, err := root.acquireSession(randomID(), "", sessionAccess{})
	if err != nil {
		t.Fatal(err)
	}
	defer root.releaseSession(tabA)
	tabB, err := root.acquireSession(randomID(), "", sessionAccess{})
	if err != nil {
		t.Fatal(err)
	}
	defer root.releaseSession(tabB)

	// Tab A stages a download (default 30s grace period).
	uA := stageSimpleDownload(t, tabA.app, "100")
	ticketA := ticketFromURL(uA)
	tabA.app.sqlDownloads.mu.Lock()
	pathA := tabA.app.sqlDownloads.pending[ticketA].lease.Value().path
	tabA.app.sqlDownloads.mu.Unlock()
	if used := root.sqlDownloadStageBudget().Used(); used != oneFileBytes {
		t.Fatalf("expected shared budget used=%d, got %d", oneFileBytes, used)
	}

	// While Tab A's download is still uncompleted, Tab B MUST get 503.
	wBlocked := httptest.NewRecorder()
	tabB.app.serveSQLXLSX(wBlocked, httptest.NewRequest(http.MethodPost, "/api/sheet/sql", nil), sqlXLSXDownload, func(begin func([]string) error, emit func(sqlResultRow) error) error {
		if err := begin([]string{"amount"}); err != nil {
			return err
		}
		v := "200"
		return emit(sqlResultRow{Values: []*string{&v}, Kinds: "n"})
	})
	if wBlocked.Code != http.StatusServiceUnavailable {
		t.Fatalf("Tab B should get 503 while Tab A download is uncompleted, got %d: %s", wBlocked.Code, wBlocked.Body.String())
	}
	var errResp struct {
		Code i18n.Key `json:"code"`
	}
	if err := json.Unmarshal(wBlocked.Body.Bytes(), &errResp); err != nil || errResp.Code != "service.sqlDownload.stageBudgetExceeded" {
		t.Fatalf("unexpected 503 payload: %s", wBlocked.Body.String())
	}

	// Complete Tab A's download; it now sits idle in the 30s grace window.
	getA := httptest.NewRecorder()
	tabA.app.handleSQLDownload(getA, httptest.NewRequest(http.MethodGet, uA, nil))
	if getA.Code != http.StatusOK {
		t.Fatalf("Tab A download failed: %d", getA.Code)
	}
	if used := root.sqlDownloadStageBudget().Used(); used != oneFileBytes {
		t.Fatalf("expected Tab A download to remain staged during grace window: used=%d", used)
	}

	// Tab B's export MUST reclaim Tab A's idle completed download instead of returning 503.
	uB := stageSimpleDownload(t, tabB.app, "200")
	if _, err := os.Stat(pathA); !os.IsNotExist(err) {
		t.Fatalf("Tab A evicted file still exists: %v", err)
	}
	evictedA := httptest.NewRecorder()
	tabA.app.handleSQLDownload(evictedA, httptest.NewRequest(http.MethodGet, uA, nil))
	if evictedA.Code != http.StatusNotFound {
		t.Fatalf("evicted Tab A ticket returned %d, want 404", evictedA.Code)
	}
	getB := httptest.NewRecorder()
	tabB.app.handleSQLDownload(getB, httptest.NewRequest(http.MethodGet, uB, nil))
	if getB.Code != http.StatusOK {
		t.Fatalf("Tab B download failed: %d", getB.Code)
	}
	if !strings.Contains(exportCheckpointParts(t, getB.Body.Bytes())["xl/worksheets/sheet1.xml"], "200") {
		t.Fatal("Tab B download missing expected cell")
	}

	// Root app can also reclaim Tab B's completed idle download, and Tab A can reclaim Root's.
	uRoot := stageSimpleDownload(t, root, "300")
	getRoot := httptest.NewRecorder()
	root.handleSQLDownload(getRoot, httptest.NewRequest(http.MethodGet, uRoot, nil))
	if getRoot.Code != http.StatusOK {
		t.Fatalf("root download failed: %d", getRoot.Code)
	}
	uA2 := stageSimpleDownload(t, tabA.app, "400")
	getA2 := httptest.NewRecorder()
	tabA.app.handleSQLDownload(getA2, httptest.NewRequest(http.MethodGet, uA2, nil))
	if getA2.Code != http.StatusOK {
		t.Fatalf("Tab A download after reclaiming root failed: %d", getA2.Code)
	}

	root.Close()
	if used := root.sqlDownloadStageBudget().Used(); used != 0 {
		t.Fatalf("budget leaked after root.Close: %d", used)
	}
}

func TestSQLDownloadMultipartCoverage(t *testing.T) {
	a, _ := sqlTwoSheets(t)
	u := stageSimpleDownload(t, a, "9007199254740993.125")
	get := func(ranges string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, u, nil)
		r.Header.Set("Range", ranges)
		w := httptest.NewRecorder()
		a.handleSQLDownload(w, r)
		return w
	}
	// The two endpoints alone leave a hole. The second response fills it.
	first := get("bytes=0-0,-1")
	if first.Code != http.StatusPartialContent || !strings.HasPrefix(first.Header().Get("Content-Type"), "multipart/byteranges") || a.sqlDownloads.evictCompleted() {
		t.Fatalf("partial multipart response: %d, %s", first.Code, first.Header().Get("Content-Type"))
	}
	head := httptest.NewRecorder()
	a.handleSQLDownload(head, httptest.NewRequest(http.MethodHead, u, nil))
	size, err := strconv.Atoi(head.Header().Get("Content-Length"))
	if err != nil || size < 4 {
		t.Fatalf("invalid file length %d: %v", size, err)
	}
	second := get(fmt.Sprintf("bytes=%d-%d,1-%d", size/2, size-2, size/2-1))
	if second.Code != http.StatusPartialContent || !a.sqlDownloads.evictCompleted() {
		t.Fatal("fully transferred multipart ranges did not release the download slot")
	}
}

func TestSQLDownloadRangeUnionCoverageNeverCompletesOnTailOnly(t *testing.T) {
	t.Run("unit interval union and edge cases", func(t *testing.T) {
		var covered []byteRange
		// Reviewer's exact 1,000-byte reproduction: tail 1 byte and tail half must NOT complete.
		covered = addCoveredRange(covered, 999, 999, formats.SQLDownloadMaxClaims)
		if isFullyCovered(covered, 1000) {
			t.Fatal("tail byte 999-999/1000 prematurely marked complete")
		}
		covered = addCoveredRange(covered, 500, 999, formats.SQLDownloadMaxClaims)
		if isFullyCovered(covered, 1000) {
			t.Fatal("tail half 500-999/1000 prematurely marked complete")
		}
		covered = addCoveredRange(covered, 0, 499, formats.SQLDownloadMaxClaims)
		if !isFullyCovered(covered, 1000) {
			t.Fatalf("full union [0,499]+[500,999] should be complete: %+v", covered)
		}

		// 4-way out-of-order parallel range download: completes only on final missing piece.
		var parallel []byteRange
		for _, step := range []struct {
			start, end int64
			wantDone   bool
		}{
			{750, 999, false},
			{250, 499, false},
			{0, 249, false},
			{500, 749, true},
		} {
			parallel = addCoveredRange(parallel, step.start, step.end, formats.SQLDownloadMaxClaims)
			if got := isFullyCovered(parallel, 1000); got != step.wantDone {
				t.Fatalf("after [%d,%d]: isFullyCovered=%v want %v (covered=%+v)", step.start, step.end, got, step.wantDone, parallel)
			}
		}

		// Overlapping ranges coalesce cleanly.
		var overlap []byteRange
		overlap = addCoveredRange(overlap, 0, 600, formats.SQLDownloadMaxClaims)
		overlap = addCoveredRange(overlap, 500, 999, formats.SQLDownloadMaxClaims)
		if !isFullyCovered(overlap, 1000) {
			t.Fatalf("overlapping ranges [0,600]+[500,999] failed to complete: %+v", overlap)
		}

		// Pathological non-adjacent probes are bounded by maxIntervals and never complete.
		var sparse []byteRange
		for i := range 200 {
			pos := int64(i * 3)
			sparse = addCoveredRange(sparse, pos, pos, formats.SQLDownloadMaxClaims)
		}
		if len(sparse) > formats.SQLDownloadMaxClaims || isFullyCovered(sparse, 1000) {
			t.Fatalf("sparse probes violated bound or completed: len=%d", len(sparse))
		}

		// R26 conservative interval budget: 65 disjoint even bytes exceed the 64-interval
		// cap, so byte 128 is conservatively omitted; subsequent odd bytes merge 0..127
		// without premature deletion, keeping the staged file until TTL.
		var evenOdd []byteRange
		for pos := int64(0); pos <= 128; pos += 2 {
			evenOdd = addCoveredRange(evenOdd, pos, pos, formats.SQLDownloadMaxClaims)
		}
		if len(evenOdd) != formats.SQLDownloadMaxClaims {
			t.Fatalf("evenOdd len=%d want %d", len(evenOdd), formats.SQLDownloadMaxClaims)
		}
		for pos := int64(1); pos <= 127; pos += 2 {
			evenOdd = addCoveredRange(evenOdd, pos, pos, formats.SQLDownloadMaxClaims)
		}
		if len(evenOdd) != 1 || evenOdd[0] != (byteRange{start: 0, end: 127}) || isFullyCovered(evenOdd, 129) {
			t.Fatalf("unexpected conservative evenOdd coverage: %+v", evenOdd)
		}

		// Within a single multipart batch delivered at capacity, coalescing spans run
		// before disjoint spans so freed slots accommodate the remaining span.
		var full []byteRange
		for pos := int64(0); pos < int64(formats.SQLDownloadMaxClaims*2); pos += 2 {
			full = addCoveredRange(full, pos, pos, formats.SQLDownloadMaxClaims)
		}
		full = addCoveredRanges(full, []byteRange{
			{start: 128, end: 128}, // disjoint when batch begins
			{start: 1, end: 1},     // bridges [0,0] and [2,2], freeing a slot
		}, formats.SQLDownloadMaxClaims)
		if len(full) != formats.SQLDownloadMaxClaims || full[len(full)-1] != (byteRange{start: 128, end: 128}) {
			t.Fatalf("batch coalescing failed to retain freed slot: len=%d last=%+v", len(full), full[len(full)-1])
		}

		// parseServedContentRange rejects short writes, mismatched total, and out-of-bounds end.
		if s, e, ok := parseServedContentRange("bytes 999-999/1000", 1000, 1); !ok || s != 999 || e != 999 {
			t.Fatalf("valid single-byte tail range rejected: (%d,%d,%v)", s, e, ok)
		}
		if _, _, ok := parseServedContentRange("bytes 0-99/1000", 1000, 50); ok {
			t.Fatal("short write was accepted")
		}
		if _, _, ok := parseServedContentRange("bytes 0-1000/1000", 1000, 1001); ok {
			t.Fatal("end == totalSize was accepted")
		}
	})

	t.Run("http tail-only and out-of-order parallel range download", func(t *testing.T) {
		isolateTestStorage(t)
		a := &App{}
		defer a.Close()
		// Advance the store clock past the grace period before requesting more ranges.
		now := time.Now()
		a.sqlDownloads.nowFn = func() time.Time { return now }

		u := stageSimpleDownload(t, a, "9007199254740993.125")
		ticket := ticketFromURL(u)

		call := func(method string, headers map[string]string) *httptest.ResponseRecorder {
			w := httptest.NewRecorder()
			r := httptest.NewRequest(method, u, nil)
			for k, v := range headers {
				r.Header.Set(k, v)
			}
			a.handleSQLDownload(w, r)
			return w
		}
		isCompleted := func() bool {
			a.sqlDownloads.mu.Lock()
			defer a.sqlDownloads.mu.Unlock()
			e := a.sqlDownloads.pending[ticket]
			return e != nil && e.completed
		}

		head := call(http.MethodHead, nil)
		if head.Code != http.StatusOK {
			t.Fatalf("HEAD failed: %d", head.Code)
		}
		etag := head.Header().Get("ETag")
		total, _ := strconv.Atoi(head.Header().Get("Content-Length"))
		if total < 400 {
			t.Fatalf("unexpected XLSX size %d", total)
		}

		// 1. Fetch only the last byte: must NOT complete, must NOT expire after grace, must NOT evict.
		lastByte := call(http.MethodGet, map[string]string{
			"Range":    fmt.Sprintf("bytes=%d-%d", total-1, total-1),
			"If-Range": etag,
		})
		if lastByte.Code != http.StatusPartialContent || lastByte.Body.Len() != 1 {
			t.Fatalf("last-byte range got code=%d len=%d", lastByte.Code, lastByte.Body.Len())
		}
		if isCompleted() {
			t.Fatal("downloading only the last byte prematurely marked download complete")
		}
		if a.sqlDownloads.evictCompleted() {
			t.Fatal("tail-only partial download was prematurely evicted as completed")
		}
		now = now.Add(sqlDownloadCompletedGrace + time.Second)

		// 2. Fetch 4 out-of-order quarters (Q4, Q2, Q1, then Q3): must remain active and uncompleted
		// until the final missing middle quarter arrives.
		q1End := total/4 - 1
		q2End := total/2 - 1
		q3End := (total*3)/4 - 1
		quarters := [][2]int{
			{q3End + 1, total - 1}, // Q4 (includes tail!)
			{q1End + 1, q2End},     // Q2
			{0, q1End},             // Q1
			{q2End + 1, q3End},     // Q3 (completes full [0, total-1] union!)
		}
		parts := make([][]byte, 4)
		orderMap := []int{3, 1, 0, 2}
		for step, q := range quarters {
			w := call(http.MethodGet, map[string]string{
				"Range":    fmt.Sprintf("bytes=%d-%d", q[0], q[1]),
				"If-Range": etag,
			})
			if w.Code != http.StatusPartialContent || w.Body.Len() != q[1]-q[0]+1 {
				t.Fatalf("quarter step %d [%d-%d] got code=%d len=%d", step, q[0], q[1], w.Code, w.Body.Len())
			}
			parts[orderMap[step]] = append([]byte(nil), w.Body.Bytes()...)
			wantComplete := step == len(quarters)-1
			if got := isCompleted(); got != wantComplete {
				t.Fatalf("quarter step %d: completed=%v want %v", step, got, wantComplete)
			}
			if !wantComplete && a.sqlDownloads.evictCompleted() {
				t.Fatalf("quarter step %d was evicted before full byte coverage", step)
			}
		}

		// Reassembled XLSX must be intact and match the original cell.
		var full []byte
		for _, p := range parts {
			full = append(full, p...)
		}
		if len(full) != total {
			t.Fatalf("reassembled len=%d want %d", len(full), total)
		}
		if !strings.Contains(exportCheckpointParts(t, full)["xl/worksheets/sheet1.xml"], "9007199254740993.125") {
			t.Fatal("reassembled out-of-order XLSX missing expected cell")
		}

		// Now that all bytes are covered, completed eviction reclaims it cleanly.
		if !a.sqlDownloads.evictCompleted() {
			t.Fatal("fully covered download should be evictable as completed")
		}
		if used := a.sqlDownloadStageBudget().Used(); used != 0 {
			t.Fatalf("budget leaked after completed eviction: %d", used)
		}
	})
}
