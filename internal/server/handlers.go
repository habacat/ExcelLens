package server

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"excellens/internal/archives"
	"excellens/internal/buildinfo"
	"excellens/internal/formats"
	"excellens/internal/i18n"
	"excellens/internal/ui"
	"excellens/internal/workbook"
)

func (a *App) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet || r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	root := a.rootApp()
	locale := root.pageLocale(r)
	w.Header().Set("Content-Language", string(locale))
	w.Header().Add("Vary", "Accept-Language")
	if root.restoreState.pending() {
		page, err := ui.RecoveryIndex(root.token, locale)
		if err != nil {
			http.Error(w, locale.Text("service.language.recoveryUnavailable"), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(page)
		return
	}
	ribbon, _ := root.RibbonLayout() // keep the page usable if a preference is unreadable
	b, err := ui.IndexLocalized(a.token, ribbon, root.cacheEpoch.Load(), locale)
	if err != nil {
		http.Error(w, locale.Text("service.language.interfaceUnavailable"), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(b)
}

func (a *App) handleAssets(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/assets/")
	b, contentType, etag, err := ui.ReadAssetWithETag(name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	// Embedded assets are immutable for the lifetime of this ephemeral-port process.
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("ETag", etag)
	if r.URL.Query().Get("v") == strings.Trim(etag, `"`) {
		w.Header().Set("Cache-Control", "private, max-age=86400, immutable")
	} else {
		w.Header().Set("Cache-Control", "private, no-cache")
	}
	if etagMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	_, _ = w.Write(b)
}

func etagMatches(header, etag string) bool {
	if header == "" || etag == "" {
		return false
	}
	for _, candidate := range strings.Split(header, ",") {
		tag := strings.TrimSpace(candidate)
		if tag == "*" || tag == etag || strings.TrimPrefix(tag, "W/") == etag {
			return true
		}
	}
	return false
}

func (a *App) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	wb := a.currentWorkbook()
	if wb == nil {
		a.mu.RLock()
		startupError := a.startupError
		a.mu.RUnlock()
		writeJSON(w, ClosedWorkbookResponse{Version: buildinfo.Version, Error: responseLocale(w).ErrorText(startupError), Archive: a.archiveSummary()})
		return
	}
	a.writeWorkbookStatus(w, wb)
}

func (a *App) writeWorkbookStatus(w http.ResponseWriter, wb *workbook.Workbook) {
	st, _ := os.Stat(wb.Path)
	var size int64
	if st != nil {
		size = st.Size()
	}
	if wb.Format == "db-online" {
		size = wb.DatabaseSnapshotSize()
	}
	status := openedWorkbook(wb, workbookDisplayName(wb), size)
	status.Version = buildinfo.Version
	status.Archive = a.archiveSummary()
	writeJSON(w, status)
}

// handleStyles sends the resolved, compact visual-style palette once per workbook.
// /api/sheet continues transmitting only the original style ID per cell.
func (a *App) handleStyles(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	wb := a.currentWorkbook()
	if wb == nil {
		writeMessage(w, http.StatusConflict, "service.handlers.noWorkbookOpen")
		return
	}
	writeJSON(w, StylesResponse{Styles: wb.VisualStyles, RichTextNotice: wb.RichTextNotice()})
}

func workbookDisplayName(wb *workbook.Workbook) string {
	if wb.DisplayName != "" {
		return wb.DisplayName
	}
	return filepath.Base(wb.Path)
}

type bufferedUploadBody struct {
	io.Reader
	io.Closer
}

func (a *App) handleOpen(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	const maxFileSize = formats.MaxUploadBytes
	r.Body = http.MaxBytesReader(w, r.Body, maxFileSize+(64<<20))
	// multipart uses a 4 KiB lookahead. Coalesce socket reads independently of
	// its record boundaries, especially on Windows loopback.
	if r.ContentLength < 0 || r.ContentLength > 32<<10 {
		r.Body = bufferedUploadBody{Reader: bufio.NewReaderSize(r.Body, 256<<10), Closer: r.Body}
	}
	var releaseUpload func()
	upload, err := receiveWorkbookUpload(r, func(ext string) (*os.File, error) {
		a.cacheMu.RLock()
		defer a.cacheMu.RUnlock()
		file, err := newUploadFile(ext)
		if err == nil {
			releaseUpload = a.pinUploadPath(file.Name())
		}
		return file, err
	})
	if releaseUpload != nil {
		defer releaseUpload()
	}
	if err != nil {
		writeMessage(w, upload.status, upload.message, i18n.Args{"detail": err})
		return
	}
	tmpPath := upload.path
	if upload.reconcile {
		a.handleReconcileUploaded(w, upload)
		return
	}
	if archives.IsPath(upload.name) {
		if err := a.openArchive(r.Context(), tmpPath, upload.name, 0); err != nil {
			_ = os.Remove(tmpPath)
			writeMessage(w, 400, "service.handlers.unableReadCompressedFiles", i18n.Args{"detail": err})
			return
		}
		writeJSON(w, ClosedWorkbookResponse{ArchiveOnly: true, Archive: a.archiveSummary()})
		return
	}
	a.closeArchive()
	wb, releaseBook, err := a.openPinnedWorkbook(tmpPath)
	if err != nil {
		_ = os.Remove(tmpPath)
		writeMessage(w, http.StatusBadRequest, "service.handlers.unableOpenWorkbook", i18n.Args{"detail": err})
		return
	}
	defer releaseBook()
	wb.SetDisplayName(upload.name)
	a.replaceWorkbook(wb)
	if r.Header.Get("X-ExcelLens-Prewarm") == "1" {
		a.prewarmActiveSheetIndex(r.Context())
	}
	a.recordRecent(wb)
	writeJSON(w, openedWorkbook(wb, upload.name, upload.size))
}

func (a *App) handleCache(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	wb := a.currentWorkbook()
	if wb == nil {
		writeJSON(w, map[string]any{"opened": false, "size": 0})
		return
	}
	a.cacheMu.RLock()
	size, files := directorySize(wb.CacheDir)
	a.cacheMu.RUnlock()
	writeJSON(w, map[string]any{"opened": true, "size": size, "files": files})
}

func (a *App) handleCacheClear(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	wb := a.currentWorkbook()
	if wb == nil {
		writeMessage(w, http.StatusConflict, "service.handlers.noWorkbookOpen")
		return
	}
	if wb.HasMappedIndexes() || workbook.QueryFilesInUse(wb.CacheDir) {
		writeMessage(w, http.StatusConflict, "service.handlers.currentWorkbookStillUseOr")
		return
	}
	if a.otherTabUsesCache(wb.CacheDir) {
		writeMessage(w, http.StatusConflict, "service.handlers.otherPagesVisibleRowViews")
		return
	}
	a.mu.Lock()
	if a.maintenance {
		a.mu.Unlock()
		writeMessage(w, http.StatusConflict, "service.handlers.cacheMaintenanceProgress")
		return
	}
	a.maintenance = true
	done := a.cancelIndexSearchLocked()
	a.mu.Unlock()
	for _, task := range done {
		<-task
	}
	a.cacheMu.Lock()
	var clearErr error
	conflict := false
	if a.currentWorkbook() != wb {
		clearErr, conflict = i18n.Error("service.handlers.workbookSwitchedCacheCleanupCanceled"), true
	} else if wb.HasMappedIndexes() || workbook.QueryFilesInUse(wb.CacheDir) || a.otherTabUsesCache(wb.CacheDir) {
		clearErr, conflict = i18n.Error("service.handlers.cacheStillContainsUsedIndexes"), true
	} else {
		roots, err := dataRoots()
		clearErr = err
		if clearErr == nil {
			_, clearErr = roots.Adopt(r.Context(), "frozen-panes", wb.Fingerprint+".json")
		}
		if clearErr == nil {
			clearErr = os.RemoveAll(wb.CacheDir)
		}
		if clearErr == nil {
			clearErr = os.MkdirAll(wb.CacheDir, 0700)
		}
		if clearErr == nil {
			clearErr = workbook.ClearWorkbookConditionalStats(wb.Fingerprint)
		}
	}
	if clearErr == nil {
		wb.ClearIndexes()
	}
	a.cacheMu.Unlock()
	a.mu.Lock()
	if clearErr == nil && a.wb == wb {
		a.distinctCache.Clear()
		a.navigationCache.Clear()
		for _, job := range a.searchJobs {
			job.closeResults()
		}
		a.indexJobs = make(map[string]*IndexJob)
		a.indexBySheet = make(map[string]string)
		a.conditionalStatsJobs = make(map[string]*ConditionalStatsJob)
		a.conditionalStatsBySheet = make(map[string]string)
		a.searchJobs = make(map[string]*SearchJob)
	}
	a.maintenance = false
	a.mu.Unlock()
	if clearErr != nil {
		if conflict {
			writeFailure(w, http.StatusConflict, clearErr)
			return
		}
		writeMessage(w, http.StatusInternalServerError, "service.handlers.cacheCleanupFailed", i18n.Args{"detail": clearErr})
		return
	}
	writeJSON(w, map[string]any{"cleared": true})
}

func (a *App) handleExit(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	writeJSON(w, map[string]any{"exiting": true})
	go func() {
		time.Sleep(120 * time.Millisecond)
		a.rootApp().Shutdown()
	}()
}

func directorySize(root string) (int64, int) {
	var size int64
	files := 0
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err == nil {
			size += info.Size()
			files++
		}
		return nil
	})
	return size, files
}

func methodNotAllowed(w http.ResponseWriter) {
	writeMessage(w, http.StatusMethodNotAllowed, "service.handlers.requestMethodNotAllowed")
}

// Control requests are small. Validate the entire body before changing task state.
func decodeControlRequest(w http.ResponseWriter, r *http.Request, limit int64, dst any) error {
	body := http.MaxBytesReader(w, r.Body, limit)
	defer body.Close()
	data, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, dst)
}

func readFileBounded(path string, limit int64) ([]byte, bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, false, err
	}
	if int64(len(data)) > limit {
		return nil, true, nil
	}
	return data, false, nil
}

func writeJSON(w http.ResponseWriter, v any) {
	writeJSONStatus(w, http.StatusOK, v)
}

const maxPooledJSONBuffer = 2 << 20

var jsonBufferPool = sync.Pool{
	New: func() any {
		return bytes.NewBuffer(make([]byte, 0, 4096))
	},
}

func writeJSONStatus(w http.ResponseWriter, status int, v any) {
	buf := jsonBufferPool.Get().(*bytes.Buffer)
	buf.Reset()
	defer func() {
		if buf.Cap() <= maxPooledJSONBuffer {
			buf.Reset()
			jsonBufferPool.Put(buf)
		}
	}()
	enc := json.NewEncoder(buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		buf.Reset()
		buf.WriteString("{\"error\":\"internal encode error\"}\n")
		status = http.StatusInternalServerError
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(buf.Len()))
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

func parseIntDefault(s string, fallback int) int {
	if s == "" {
		return fallback
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return fallback
	}
	return n
}

func clamp(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
