package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"excellens/internal/formats"
	"excellens/internal/searchresults"
)

func TestQuickStatusStreamsExactTextAndRejectsEscapedOverflowBeforeHeaders(t *testing.T) {
	h := searchresults.Hit{Sheet: `a"b`, Row: 2, Col: 3, Ref: "C2", Value: strings.Repeat("x", jsonStringChunk-1) + "😀\x01\n<>&\u2028", Formula: strings.Repeat("中文", 10000)}
	w := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/search/status", nil)
	writeSearchStatus(w, req, map[string]any{"status": "done"}, []searchresults.Hit{h}, 0)
	var got struct{ Matches []searchresults.Hit }
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || len(got.Matches) != 1 || got.Matches[0] != h || w.Code != 200 {
		t.Fatal("incorrect JSON", err, w.Code)
	}
	if int64(w.Body.Len()) > h.QuickBytes()+32 {
		t.Fatal("underestimated response")
	}
	h.Value = strings.Repeat("\x01", 3<<20)
	w = httptest.NewRecorder()
	writeSearchStatus(w, req, map[string]any{"status": "running"}, []searchresults.Hit{h}, 0)
	if w.Code != 413 || w.Body.Len() > 1024 || !strings.Contains(w.Body.String(), "全量搜索") {
		t.Fatal("oversize status emitted a successful or partial payload", w.Code, w.Body.Len())
	}
}

func TestQuickStatusSlowClientsReleaseSlotsAndNeverHoldJobLocks(t *testing.T) {
	isolateTestStorage(t)
	a, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	job := &SearchJob{ID: "status", Status: "running", Matches: []searchresults.Hit{{Ref: "A1", Value: strings.Repeat("汉", 50000)}}}
	a.searchJobs[job.ID] = job
	defer delete(a.searchJobs, job.ID)
	unblock := make(chan struct{})
	var wg sync.WaitGroup
	stop := sync.OnceFunc(func() { close(unblock); wg.Wait() })
	defer stop()
	for range formats.SearchResponseSlots {
		w := &filterStatusBlockedWriter{header: make(http.Header), entered: make(chan struct{}), release: unblock}
		wg.Go(func() { a.handleSearchStatus(w, httptest.NewRequest("GET", "/api/search/status?id=status", nil)) })
		select {
		case <-w.entered:
		case <-time.After(3 * time.Second):
			t.Fatal("response did not stream")
		}
	}
	if !job.mu.TryLock() {
		t.Fatal("slow client held the search lock")
	}
	job.Matches = nil
	job.mu.Unlock()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	w := httptest.NewRecorder()
	a.handleSearchStatus(w, httptest.NewRequestWithContext(ctx, "GET", "/api/search/status?id=status", nil))
	if w.Body.Len() != 0 || len(searchResponseSlots) != formats.SearchResponseSlots {
		t.Fatal("cancellation leaked a response")
	}
	stop()
	if len(searchResponseSlots) != 0 {
		t.Fatal("slots not returned")
	}
}
