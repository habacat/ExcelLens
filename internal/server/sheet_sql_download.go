package server

import (
	"crypto/rand"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"excellens/internal/formats"
	"excellens/internal/i18n"
	"excellens/internal/taskmanager"
)

const (
	sqlXLSXDownload           = "xlsx-download"
	sqlDownloadPath           = "/api/sheet/sql/download"
	sqlDownloadLifetime       = 5 * time.Minute
	sqlDownloadCompletedGrace = 30 * time.Second
)

func isSQLXLSX(output string) bool { return output == "xlsx" || output == sqlXLSXDownload }

type sqlStagedDownload struct {
	path    string
	size    int64
	etag    string
	modTime time.Time
}

type pendingSQLDownload struct {
	key           string
	lease         *taskmanager.Lease[*sqlStagedDownload]
	timer         *time.Timer
	timerGen      uint64
	expiresAt     time.Time
	claims        int
	activeReaders int
	completed     bool
	completedAt   time.Time
}

type sqlDownloadStore struct {
	mu       sync.Mutex
	closed   bool
	reserved int
	pending  map[string]*pendingSQLDownload
	nowFn    func() time.Time
	grace    time.Duration
}

func (s *sqlDownloadStore) now() time.Time {
	if s.nowFn != nil {
		return s.nowFn()
	}
	return time.Now()
}

func (s *sqlDownloadStore) completedGrace() time.Duration {
	if s.grace > 0 {
		return s.grace
	}
	return sqlDownloadCompletedGrace
}

func (s *sqlDownloadStore) detachOldestCompletedLocked() *taskmanager.Lease[*sqlStagedDownload] {
	var oldest *pendingSQLDownload
	for _, entry := range s.pending {
		if !entry.completed || entry.activeReaders > 0 {
			continue
		}
		if oldest == nil || entry.completedAt.Before(oldest.completedAt) {
			oldest = entry
		}
	}
	if oldest == nil {
		return nil
	}
	delete(s.pending, oldest.key)
	oldest.timer.Stop()
	return oldest.lease
}

func (s *sqlDownloadStore) evictCompleted() bool {
	s.mu.Lock()
	lease := s.detachOldestCompletedLocked()
	s.mu.Unlock()
	if lease == nil {
		return false
	}
	lease.Close()
	return true
}

// reserve claims a pending slot upfront before running any SQL query or disk
// staging. Callers must either invoke commit with the finalized lease or call
// release on error/cancellation.
func (s *sqlDownloadStore) reserve() (commit func(*taskmanager.Lease[*sqlStagedDownload], time.Duration) (string, error), release func(), err error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, nil, i18n.Error("service.sqlDownload.sessionClosed")
	}
	for len(s.pending)+s.reserved >= formats.SQLPendingDownloads {
		evicted := s.detachOldestCompletedLocked()
		if evicted == nil {
			s.mu.Unlock()
			return nil, nil, i18n.Error("service.sqlDownload.tooManyPending")
		}
		s.mu.Unlock()
		evicted.Close()
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return nil, nil, i18n.Error("service.sqlDownload.sessionClosed")
		}
	}
	s.reserved++
	s.mu.Unlock()

	var stateMu sync.Mutex
	done := false
	release = func() {
		stateMu.Lock()
		if done {
			stateMu.Unlock()
			return
		}
		done = true
		stateMu.Unlock()

		s.mu.Lock()
		if s.reserved > 0 {
			s.reserved--
		}
		s.mu.Unlock()
	}
	commit = func(lease *taskmanager.Lease[*sqlStagedDownload], lifetime time.Duration) (string, error) {
		stateMu.Lock()
		if done {
			stateMu.Unlock()
			return "", i18n.Error("service.sqlDownload.sessionClosed")
		}
		done = true
		stateMu.Unlock()

		s.mu.Lock()
		if s.reserved > 0 {
			s.reserved--
		}
		if s.closed {
			s.mu.Unlock()
			return "", i18n.Error("service.sqlDownload.sessionClosed")
		}
		if s.pending == nil {
			s.pending = make(map[string]*pendingSQLDownload)
		}
		key := rand.Text()
		entry := &pendingSQLDownload{
			key:       key,
			lease:     lease,
			expiresAt: s.now().Add(lifetime),
		}
		gen := entry.timerGen
		entry.timer = time.AfterFunc(lifetime, func() {
			s.expire(key, entry, gen)
		})
		s.pending[key] = entry
		s.mu.Unlock()
		return key, nil
	}
	return commit, release, nil
}

func (s *sqlDownloadStore) expire(key string, target *pendingSQLDownload, gen uint64) {
	s.mu.Lock()
	entry := s.pending[key]
	if entry == nil || entry != target || entry.timerGen != gen {
		s.mu.Unlock()
		return
	}
	delete(s.pending, key)
	entry.timer.Stop()
	lease := entry.lease
	s.mu.Unlock()
	lease.Close()
}

// claim retains an independent lease for one HTTP GET/HEAD download request.
// Concurrent requests and bounded retries share the immutable staged file until
// TTL expiry, eviction after completion, or max claims.
func (s *sqlDownloadStore) claim(key string) (reqLease *taskmanager.Lease[*sqlStagedDownload], finish func(complete bool), status int, err error) {
	if key == "" {
		return nil, nil, http.StatusNotFound, nil
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, nil, http.StatusNotFound, nil
	}
	entry := s.pending[key]
	if entry == nil {
		s.mu.Unlock()
		return nil, nil, http.StatusNotFound, nil
	}
	now := s.now()
	if now.After(entry.expiresAt) {
		delete(s.pending, key)
		entry.timer.Stop()
		expiredLease := entry.lease
		s.mu.Unlock()
		expiredLease.Close()
		return nil, nil, http.StatusNotFound, nil
	}
	if entry.activeReaders >= formats.SQLDownloadMaxConcurrent {
		s.mu.Unlock()
		return nil, nil, http.StatusTooManyRequests, i18n.Error("service.sqlDownload.tooManyConcurrent")
	}
	var retainErr error
	reqLease, retainErr = entry.lease.Retain(nil)
	if retainErr != nil {
		s.mu.Unlock()
		return nil, nil, http.StatusNotFound, nil
	}
	entry.claims++
	entry.activeReaders++
	var retiredLease *taskmanager.Lease[*sqlStagedDownload]
	if entry.claims >= formats.SQLDownloadMaxClaims {
		delete(s.pending, key)
		entry.timer.Stop()
		retiredLease = entry.lease
	}
	s.mu.Unlock()
	if retiredLease != nil {
		retiredLease.Close()
	}

	var finishOnce sync.Once
	finish = func(complete bool) {
		finishOnce.Do(func() {
			s.mu.Lock()
			if entry.activeReaders > 0 {
				entry.activeReaders--
			}
			var expiredLease *taskmanager.Lease[*sqlStagedDownload]
			if complete && !entry.completed && !s.closed && s.pending[key] == entry {
				now := s.now()
				entry.completed = true
				entry.completedAt = now
				rem := entry.expiresAt.Sub(now)
				grace := s.completedGrace()
				if rem <= 0 {
					delete(s.pending, key)
					entry.timer.Stop()
					expiredLease = entry.lease
				} else if grace < rem {
					entry.timer.Stop()
					entry.timerGen++
					gen := entry.timerGen
					entry.expiresAt = now.Add(grace)
					entry.timer = time.AfterFunc(grace, func() {
						s.expire(key, entry, gen)
					})
				}
			}
			s.mu.Unlock()
			if expiredLease != nil {
				expiredLease.Close()
			}
		})
	}
	return reqLease, finish, http.StatusOK, nil
}

func (s *sqlDownloadStore) close() {
	s.mu.Lock()
	s.closed = true
	entries := s.pending
	s.pending = nil
	s.mu.Unlock()
	for _, item := range entries {
		item.timer.Stop()
		item.lease.Close()
	}
}

type sqlDownloadWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
	written     int64
	writeErr    error
}

func (w *sqlDownloadWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *sqlDownloadWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		w.status = code
		w.wroteHeader = true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *sqlDownloadWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.status = http.StatusOK
		w.wroteHeader = true
	}
	n, err := w.ResponseWriter.Write(p)
	w.written += int64(n)
	if err != nil && w.writeErr == nil {
		w.writeErr = err
	}
	return n, err
}

func (w *sqlDownloadWriter) ReadFrom(src io.Reader) (int64, error) {
	if !w.wroteHeader {
		w.status = http.StatusOK
		w.wroteHeader = true
	}
	n, err := io.Copy(w.ResponseWriter, src)
	w.written += n
	if err != nil && w.writeErr == nil {
		w.writeErr = err
	}
	return n, err
}

func (w *sqlDownloadWriter) statusOrDefault() int {
	if !w.wroteHeader {
		return http.StatusOK
	}
	return w.status
}

func isFinalRangeComplete(contentRange string, totalSize, written int64) bool {
	if totalSize <= 0 {
		return false
	}
	spec, ok := strings.CutPrefix(contentRange, "bytes ")
	if !ok {
		return false
	}
	bounds, totalStr, ok := strings.Cut(spec, "/")
	if !ok {
		return false
	}
	total, err := strconv.ParseInt(totalStr, 10, 64)
	if err != nil || total != totalSize {
		return false
	}
	startStr, endStr, ok := strings.Cut(bounds, "-")
	if !ok {
		return false
	}
	start, err := strconv.ParseInt(startStr, 10, 64)
	if err != nil || start < 0 {
		return false
	}
	end, err := strconv.ParseInt(endStr, 10, 64)
	if err != nil || end < start || end != totalSize-1 {
		return false
	}
	return written == end-start+1
}

func (a *App) handleSQLDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		methodNotAllowed(w)
		return
	}
	reqLease, finish, status, err := a.sqlDownloads.claim(r.URL.Query().Get("ticket"))
	if status != http.StatusOK {
		if err != nil {
			writeFailure(w, status, err)
		} else {
			http.NotFound(w, r)
		}
		return
	}
	complete := false
	defer func() { finish(complete) }()
	defer reqLease.Close()

	staged := reqLease.Value()
	if staged == nil {
		http.NotFound(w, r)
		return
	}
	rd, err := os.Open(staged.path)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer rd.Close()

	cw := &sqlDownloadWriter{ResponseWriter: w}
	serveSQLFile(cw, r, staged, rd)

	if r.Method == http.MethodGet && cw.writeErr == nil {
		switch cw.statusOrDefault() {
		case http.StatusOK:
			complete = cw.written == staged.size
		case http.StatusPartialContent:
			complete = isFinalRangeComplete(cw.Header().Get("Content-Range"), staged.size, cw.written)
		}
	}
}
