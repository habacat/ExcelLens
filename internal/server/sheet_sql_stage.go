package server

import (
	"errors"
	"fmt"
	"hash"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"excellens/internal/checkpoint"
	"excellens/internal/formats"
	"excellens/internal/i18n"
	"excellens/internal/localstore"
	"excellens/internal/taskmanager"
	"excellens/internal/workbook"
)

const (
	sqlStageSpaceCheckBytes    int64 = 8 << 20
	sqlStageSpaceCheckInterval       = time.Second
)

// The writer lease protects live data from startup recovery in another process.
type sqlStageFile struct {
	*os.File
	mu       sync.Mutex
	path     string
	dir      string
	release  func() error
	closed   bool
	released bool
}

func newSQLStageFile(name string) (*sqlStageFile, error) {
	root := workbook.DatabaseSnapshotRoot()
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, err
	}
	dir, release, err := localstore.NewSnapshotStage(root)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(dir, name)
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, errors.Join(err, release())
	}
	return &sqlStageFile{File: f, path: path, dir: dir, release: release}, nil
}

// closeWriter closes the writable file descriptor while keeping the stage
// directory and its snapshot-stage lock alive for subsequent read-only opens.
func (f *sqlStageFile) closeWriter() error {
	if f == nil {
		return nil
	}
	f.mu.Lock()
	if f.closed || f.File == nil {
		f.mu.Unlock()
		return nil
	}
	f.closed = true
	fp := f.File
	f.mu.Unlock()
	return fp.Close()
}

// discard closes the writable FD if still open and releases the stage
// directory exactly once. Safe to call multiple times or concurrently.
func (f *sqlStageFile) discard() {
	if f == nil {
		return
	}
	f.mu.Lock()
	var fp *os.File
	if !f.closed && f.File != nil {
		f.closed = true
		fp = f.File
	}
	var rel func() error
	if !f.released {
		f.released = true
		rel = f.release
	}
	f.mu.Unlock()
	var closeErr, relErr error
	if fp != nil {
		closeErr = fp.Close()
	}
	if rel != nil {
		relErr = rel()
	}
	if err := errors.Join(closeErr, relErr); err != nil {
		log.Printf("SQL temporary file cleanup: %v", err)
	}
}

type sqlStageWriter struct {
	file           io.Writer
	dir            string
	size           int64
	fileLimit      int64
	fileLimitErr   error
	reservation    *taskmanager.ByteReservation
	budgetFullErr  error
	onBudgetFull   func() bool
	hash           hash.Hash
	minFree        uint64
	checkSpace     func(string, uint64) error
	lastSpaceCheck time.Time
	nextSpaceBytes int64
}

func (w *sqlStageWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	need := int64(len(p))
	if w.fileLimit > 0 && need > w.fileLimit-w.size {
		return 0, w.fileLimitErr
	}
	if w.reservation != nil {
		for {
			err := w.reservation.Reserve(need, w.budgetFullErr)
			if err == nil {
				break
			}
			if w.onBudgetFull == nil || !w.onBudgetFull() {
				return 0, err
			}
		}
	}
	if w.minFree > 0 && w.checkSpace != nil && (w.size+need >= w.nextSpaceBytes || time.Since(w.lastSpaceCheck) >= sqlStageSpaceCheckInterval) {
		if err := w.checkSpace(w.dir, w.minFree); err != nil {
			if w.reservation != nil {
				w.reservation.Refund(need)
			}
			return 0, err
		}
		w.lastSpaceCheck = time.Now()
		w.nextSpaceBytes = w.size + need + sqlStageSpaceCheckBytes
	}
	n, err := w.file.Write(p)
	if n > 0 {
		w.size += int64(n)
		if w.hash != nil {
			_, _ = w.hash.Write(p[:n])
		}
	}
	if w.reservation != nil && int64(n) < need {
		w.reservation.Refund(need - int64(n))
	}
	return n, err
}

func (a *App) preflightSQLStageSpace() error {
	root := workbook.DatabaseSnapshotRoot()
	if err := os.MkdirAll(root, 0700); err != nil {
		return err
	}
	return a.sqlStageSpaceCheck()(root, uint64(formats.SQLStageMinFreeBytes))
}

func formatByteLimit(bytes int64) string {
	switch {
	case bytes >= 1<<30 && bytes%(1<<30) == 0:
		return fmt.Sprintf("%d GB", bytes>>30)
	case bytes >= 1<<20 && bytes%(1<<20) == 0:
		return fmt.Sprintf("%d MB", bytes>>20)
	case bytes >= 1<<10 && bytes%(1<<10) == 0:
		return fmt.Sprintf("%d KB", bytes>>10)
	case bytes >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(bytes)/(1<<30))
	case bytes >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(bytes)/(1<<20))
	default:
		return fmt.Sprintf("%.1f KB", float64(bytes)/1024)
	}
}

func sqlStageErrorStatus(err error) int {
	if errors.Is(err, checkpoint.ErrConflict) {
		return http.StatusConflict
	}
	switch i18n.ErrorKey(err) {
	case "diagnostic.localstore.space.insufficientDiskSpaceRequiredAvailable":
		return http.StatusInsufficientStorage
	case "service.sqlDownload.stageBudgetExceeded",
		"service.sqlDownload.tooManyPending",
		"service.sqlDownload.sessionClosed",
		"service.databaseQuery.captureStageBudgetExceeded":
		return http.StatusServiceUnavailable
	case "service.sqlDownload.tooManyConcurrent",
		"service.database.databaseConnectionBusyWaitCurrent":
		return http.StatusTooManyRequests
	default:
		return http.StatusBadRequest
	}
}
