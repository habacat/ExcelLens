package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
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
	progress := &SearchJob{ID: "progress", Status: "running", Full: true, Scanned: 93, HitCount: 8}
	a.searchJobs[progress.ID] = progress
	defer delete(a.searchJobs, progress.ID)
	partial := &SearchJob{ID: "partial", Status: "running", Scanned: 42, Matches: []searchresults.Hit{{Ref: "C4", Value: "待核对"}}}
	a.searchJobs[partial.ID] = partial
	defer delete(a.searchJobs, partial.ID)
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
	job.Scanned++
	job.mu.Unlock()
	// The blocked writers cannot finish until stop. A light poll must return
	// its actual payload without waiting for any one of them to be released.
	for _, other := range []*SearchJob{progress, partial} {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		w := httptest.NewRecorder()
		a.handleSearchStatus(w, httptest.NewRequestWithContext(ctx, "GET", "/api/search/status?id="+other.ID, nil))
		cancel()
		var got struct {
			Status   string
			Scanned  int
			HitCount int64
			Matches  []searchresults.Hit
		}
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != 200 || got.Status != other.Status ||
			got.Scanned != other.Scanned || got.HitCount != other.HitCount || got.Matches == nil ||
			len(got.Matches) != len(other.Matches) || (len(got.Matches) > 0 && got.Matches[0] != other.Matches[0]) {
			t.Fatalf("light poll %s blocked or incomplete with all large responses busy: %v, %s", other.ID, err, w.Body.String())
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	w := httptest.NewRecorder()
	a.handleSearchStatus(w, httptest.NewRequestWithContext(ctx, "GET", "/api/search/status?id=status", nil))
	if ctx.Err() == nil || w.Body.Len() != 0 || len(searchResponseSlots) != formats.SearchResponseSlots {
		t.Fatal("a fifth large response bypassed admission or leaked a slot on cancellation")
	}
	stop()
	if len(searchResponseSlots) != 0 || len(searchProgressSlots) != 0 {
		t.Fatal("slots not returned")
	}
}

func TestSearchStatusRechecksGrowingResultsAfterWaitingForProgressSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		large, small := searchResponseSlots, searchProgressSlots
		defer func() { searchResponseSlots, searchProgressSlots = large, small }()
		searchResponseSlots, searchProgressSlots = make(chan struct{}, 1), make(chan struct{}, 1)
		searchProgressSlots <- struct{}{}
		searchResponseSlots <- struct{}{}
		job := &SearchJob{ID: "growing", Status: "running"}
		a := &App{searchJobs: map[string]*SearchJob{job.ID: job}}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		w := httptest.NewRecorder()
		done := make(chan struct{})
		go func() {
			defer close(done)
			a.handleSearchStatus(w, httptest.NewRequestWithContext(ctx, "GET", "/api/search/status?id=growing", nil))
		}()
		synctest.Wait()
		if !job.mu.TryLock() {
			t.Fatal("a queued progress poll held the task lock")
		}
		job.Matches = []searchresults.Hit{{Ref: "A1", Formula: strings.Repeat("x", formats.SearchProgressTextBytes)}}
		job.mu.Unlock()
		<-searchProgressSlots
		synctest.Wait()
		if len(searchProgressSlots) != 0 || w.Body.Len() != 0 {
			t.Fatal("a growing result occupied the progress slot or bypassed the large response limit")
		}
		select {
		case <-done:
			t.Fatal("large result dropped while waiting")
		default:
		}
		<-searchResponseSlots
		<-done
		var got struct{ Matches []searchresults.Hit }
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || len(got.Matches) != 1 ||
			got.Matches[0] != job.Matches[0] || len(searchResponseSlots) != 0 || len(searchProgressSlots) != 0 {
			t.Fatal("promoted poll lost the latest result or a permit", err)
		}
	})
}
