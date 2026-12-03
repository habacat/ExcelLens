package server

import (
	"crypto/rand"
	"errors"
	"net/http"
	"sync"
	"time"

	"excellens/internal/formats"
)

const sqlXLSXDownload = "xlsx-download"
const sqlDownloadPath = "/api/sheet/sql/download"
const sqlDownloadLifetime = 5 * time.Minute

func isSQLXLSX(output string) bool { return output == "xlsx" || output == sqlXLSXDownload }

type pendingSQLDownload struct {
	file  *sqlStageFile
	timer *time.Timer
}
type sqlDownloadStore struct {
	mu      sync.Mutex
	closed  bool
	pending map[string]pendingSQLDownload
}

func (s *sqlDownloadStore) publish(file *sqlStageFile, lifetime time.Duration) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return "", errors.New("download session closed")
	}
	if len(s.pending) >= formats.SQLPendingDownloads {
		return "", errors.New("too many pending downloads; finish a download and retry")
	}
	if s.pending == nil {
		s.pending = make(map[string]pendingSQLDownload)
	}
	key := rand.Text()
	timer := time.AfterFunc(lifetime, func() {
		if f := s.take(key); f != nil {
			f.discard()
		}
	})
	s.pending[key] = pendingSQLDownload{file: file, timer: timer}
	return key, nil
}

// A successful claim transfers sole ownership to the HTTP response.
func (s *sqlDownloadStore) take(key string) *sqlStageFile {
	s.mu.Lock()
	defer s.mu.Unlock()
	item, ok := s.pending[key]
	if !ok {
		return nil
	}
	delete(s.pending, key)
	item.timer.Stop()
	return item.file
}
func (s *sqlDownloadStore) close() {
	s.mu.Lock()
	s.closed = true
	entries := s.pending
	s.pending = nil
	s.mu.Unlock()
	for _, item := range entries {
		item.timer.Stop()
		item.file.discard()
	}
}

func (a *App) handleSQLDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	file := a.sqlDownloads.take(r.URL.Query().Get("ticket"))
	if file == nil {
		http.NotFound(w, r)
		return
	}
	defer file.discard()
	// One claim delivers the whole completed file, even if the client probes a range.
	request := r.Clone(r.Context())
	request.Header.Del("Range")
	serveSQLFile(w, request, file)
}
