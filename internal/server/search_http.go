package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"excellens/internal/formats"
	"excellens/internal/searchresults"
	"excellens/internal/searchservice"
	"excellens/internal/taskmanager"
	"excellens/internal/workbook"
)

func (a *App) handleSearchStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	var req searchRequest
	defer r.Body.Close()
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, formats.CheckpointRequestBytes))
	if err != nil || decodeSavedConfig(data, &req) != nil {
		writeMessage(w, http.StatusBadRequest, "service.searchHttp.requestedContentInvalid")
		return
	}
	if err := req.normalize(); err != nil {
		writeFailure(w, http.StatusBadRequest, err)
		return
	}
	wb := a.currentWorkbook()
	if wb == nil {
		writeMessage(w, http.StatusConflict, "service.searchHttp.noWorkbookOpen")
		return
	}
	if req.WorkbookKey != "" && req.WorkbookKey != wb.Fingerprint || req.Book != "" && req.Book != sourceBookID(wb) {
		writeMessage(w, http.StatusConflict, "service.searchHttp.searchSourceSwitchedRunProcess")
		return
	}
	meta, ok := wb.FindSheet(req.Sheet)
	if !ok {
		writeMessage(w, http.StatusNotFound, "service.searchHttp.unableFindSpecifiedWorksheet")
		return
	}
	if req.Recoverable {
		a.startCheckpointSearch(w, r, wb, req)
		return
	}
	var idx *workbook.SheetIndex
	var diskCached *persistedSearch
	// Acquire cacheMu before App.mu (global lock order) and keep disk I/O
	// outside App.mu so cache maintenance cannot ABBA deadlock with search start.
	a.cacheMu.RLock()
	if req.Scope == "current" {
		idx = wb.GetCachedIndex(meta.Path)
	}
	if !req.Full {
		if cached, err := loadSearchCache(wb, meta.Name, req.Query, req.Mode, req.Scope); err == nil {
			diskCached = cached
		}
	}
	a.cacheMu.RUnlock()
	ctx, cancel := context.WithCancel(context.Background())
	job := &SearchJob{
		Full: req.Full, Ticket: randomTicket(), ID: randomID(), Sheet: meta.Name, Query: req.Query, Mode: req.Mode, Scope: req.Scope,
		Status: "running", Stage: "stage.task.readyToSearch", Started: time.Now(), cancel: cancel, ctx: ctx, done: make(chan struct{}),
	}
	a.mu.Lock()
	if a.maintenance {
		a.mu.Unlock()
		cancel()
		writeMessage(w, http.StatusConflict, "service.searchHttp.localCacheBeingMaintainedTry")
		return
	}
	if a.wb != wb {
		a.mu.Unlock()
		cancel()
		writeMessage(w, http.StatusConflict, "service.searchHttp.workbookSwitchedTryAgain")
		return
	}
	// Reuse an in-flight or completed identical search instead of scanning again.
	for _, existing := range a.searchJobs {
		existing.mu.RLock()
		same := existing.Full == req.Full && searchCacheKey(existing.Sheet, existing.Query, existing.Mode, existing.Scope) == searchCacheKey(meta.Name, req.Query, req.Mode, req.Scope)
		status := existing.Status
		id := existing.ID
		running := status == "running" && existing.ctx != nil && existing.ctx.Err() == nil
		existing.mu.RUnlock()
		if same && (status == "done" || running) {
			a.mu.Unlock()
			cancel()
			writeJSON(w, map[string]any{"jobId": id, "cached": status == "done", "reused": true})
			return
		}
	}
	// A completed search is also cached on disk across application restarts.
	if diskCached != nil {
		if !pruneSearchJobsLocked(a.searchJobs, formats.QueryTaskHistory) {
			a.mu.Unlock()
			cancel()
			writeMessage(w, http.StatusTooManyRequests, "service.searchHttp.recoveringSearchTaskTryAgain")
			return
		}
		close(job.done)
		a.retainSubmitted(job.ID, job.done)
		job.Status = "done"
		job.Stage = "stage.task.loadFromLocalCache"
		job.Progress = 100
		job.Matches = diskCached.Matches
		job.Truncated = diskCached.Truncated
		job.retainMatchesLocked()
		a.searchJobs[job.ID] = job
		a.mu.Unlock()
		cancel()
		writeJSON(w, map[string]any{"jobId": job.ID, "cached": true, "reused": false})
		return
	}
	// Check persistent query results before requiring a worksheet index: a user
	// can reopen prior search results without loading that Sheet's XML again.
	if req.Scope == "current" && idx == nil {
		a.mu.Unlock()
		cancel()
		writeMessage(w, http.StatusConflict, "service.searchHttp.openSheetFirstBeforePerforming")
		return
	}
	if !pruneSearchJobsLocked(a.searchJobs, formats.QueryTaskHistory) {
		a.mu.Unlock()
		cancel()
		writeMessage(w, http.StatusTooManyRequests, "service.searchHttp.recoveringSearchTaskTryAgain")
		return
	}
	for _, old := range a.searchJobs {
		old.mu.RLock()
		running := old.Status == "running"
		sameScope := req.Scope == "all" || old.Scope == "all" || old.Sheet == meta.Name
		old.mu.RUnlock()
		if sameScope && running {
			old.cancel()
		}
	}
	a.searchJobs[job.ID] = job
	a.mu.Unlock()
	a.retainSubmitted(job.ID, job.done)
	go a.runSearch(wb, meta, idx, job)
	writeJSON(w, map[string]any{"jobId": job.ID})
}

func (a *App) runSearch(wb *workbook.Workbook, current workbook.SheetMeta, currentIndex *workbook.SheetIndex, job *SearchJob) {
	defer func() {
		if recovered := recover(); recovered != nil {
			job.mu.Lock()
			job.Status = "error"
			job.Error = fmt.Sprintf("搜索过程发生异常：%v", recovered)
			job.mu.Unlock()
		}
		if job.checkpoint != nil {
			if err := job.checkpoint.close(); err != nil {
				job.mu.Lock()
				job.Status, job.Error = "error", err.Error()
				job.mu.Unlock()
			}
		}
		close(job.done)
	}()
	releaseScan, admissionErr := a.backgroundQuery(job.ctx)
	if admissionErr != nil {
		job.mu.Lock()
		job.Status = "cancelled"
		job.Stage = "stage.task.cancelled"
		job.mu.Unlock()
		return
	}
	defer releaseScan()
	a.cacheMu.RLock()
	defer a.cacheMu.RUnlock()
	// Save the quick search cache while cacheMu.RLock() is still held so
	// concurrent cache clear cannot race with writing into wb.CacheDir/search.
	defer func() {
		if !job.Full {
			_ = saveSearchCache(wb, job)
		}
	}()
	if job.Full {
		a.runFullSearch(wb, job)
		return
	}
	if job.checkpoint != nil {
		a.runCheckpointSearch(wb, job)
		return
	}
	if job.Scope == "all" {
		a.runWorkbookSearch(wb, job)
		return
	}
	matches, truncated, err := searchservice.QuickSheet(wb, currentIndex, current.Name, job.Query, job.Mode, job.ctx, func(scanned, total int, currentMatches []workbook.SearchResult) {
		job.mu.Lock()
		job.Scanned = scanned
		job.Total = total
		if total > 0 {
			job.Progress = float64(scanned) / float64(total) * 100
		}
		job.Stage = fmt.Sprintf("搜索当前 Sheet · %d/%d 行", scanned, total)
		job.Matches = append(job.Matches[:0], currentMatches...)
		job.mu.Unlock()
	})
	job.mu.Lock()
	defer job.mu.Unlock()
	if errors.Is(err, searchresults.ErrQuickLimit) {
		job.rejectQuickLimitLocked()
		return
	}
	job.Matches = matches
	job.Truncated = truncated
	if !job.retainMatchesLocked() {
		return
	}
	if err != nil {
		if job.ctx.Err() != nil || err.Error() == "search cancelled" {
			job.Status = "cancelled"
			job.Stage = "stage.task.cancelled"
		} else {
			job.Status = "error"
			job.Error = err.Error()
		}
		return
	}
	job.Status = "done"
	job.Progress = 100
	job.Scanned = job.Total
	job.Stage = "stage.task.searchCompleted"
}

func (a *App) runWorkbookSearch(wb *workbook.Workbook, job *SearchJob) {
	job.mu.Lock()
	job.SheetsTotal = len(wb.Sheets)
	job.Stage = fmt.Sprintf("准备搜索全部 %d 个 Sheet", len(wb.Sheets))
	job.mu.Unlock()
	result, err := searchservice.QuickWorkbook(job.ctx, wb, job.Query, job.Mode, a.backgroundIndex, func(p searchservice.QuickProgress) {
		job.mu.Lock()
		defer job.mu.Unlock()
		job.Progress = max(job.Progress, p.Percent)
		if p.Stage != "" {
			job.Stage = p.Stage
		}
		if p.SheetsDone > 0 {
			job.Matches = append(job.Matches[:0], p.Matches...)
			job.SheetsDone = p.SheetsDone
			job.Scanned, job.Total = p.Rows, p.Rows
		}
	})
	job.mu.Lock()
	defer job.mu.Unlock()
	if errors.Is(err, searchresults.ErrQuickLimit) {
		job.rejectQuickLimitLocked()
		return
	}
	job.Matches, job.Truncated = result.Matches, result.Truncated
	if !job.retainMatchesLocked() {
		return
	}
	switch {
	case job.ctx.Err() != nil || errors.Is(err, context.Canceled):
		job.Status, job.Stage = "cancelled", "stage.task.cancelled"
	case err != nil:
		job.Status, job.Error = "error", err.Error()
	default:
		job.Status, job.Progress = "done", 100
		job.Stage = fmt.Sprintf("搜索完成 · 已检查 %d 个 Sheet", result.SheetsDone)
	}
}

func (a *App) handleSearchStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	a.mu.RLock()
	job := a.searchJobs[r.URL.Query().Get("id")]
	a.mu.RUnlock()
	if job == nil {
		writeMessage(w, http.StatusNotFound, "service.searchHttp.taskDoesNotExistOr")
		return
	}
	if !waitJobStatus(r, job.done) {
		return
	}
	// Take a response slot after long polling, before borrowing any hit text.
	release, err := taskmanager.AcquireSlot(r.Context(), searchResponseSlots)
	if err != nil {
		return
	}
	defer release()
	job.mu.RLock()
	loan := job.charge.Retain()
	if job.charge != nil && loan == nil {
		job.mu.RUnlock()
		writeMessage(w, http.StatusNotFound, "service.searchHttp.taskDoesNotExistOr")
		return
	}
	defer loan.Close()
	// A completed quick result is immutable and pinned for this response.
	// A running job can still reuse its slice during the next progress update.
	matches := job.Matches
	weight := job.matchBytes
	if loan == nil {
		weight = 0
		matches = append([]workbook.SearchResult{}, matches...)
	}
	data := map[string]any{
		"id": job.ID, "sheet": job.Sheet, "query": job.Query, "mode": job.Mode, "scope": job.Scope,
		"status": job.Status, "stage": responseLocale(w).Stage(job.Stage), "progress": job.Progress, "scanned": job.Scanned, "durationMs": time.Since(job.Started).Milliseconds(),
		"total": job.Total, "sheetsDone": job.SheetsDone, "sheetsTotal": job.SheetsTotal,
		"truncated": job.Truncated, "error": job.Error,
		"taskId": job.TaskID,
	}
	if job.quickLimit {
		data["error"] = responseLocale(w).Text("service.searchHttp.quickLimit")
	}
	if job.Full {
		data["full"], data["hitCount"] = true, job.HitCount
		if job.Status == "done" {
			data["downloadUrl"] = "/api/search/export?" + (url.Values{"id": {job.ID}, "ticket": {job.Ticket}, "session": {r.Header.Get("X-ExcelLens-Session")}}).Encode()
		}
	}
	job.mu.RUnlock()
	writeSearchStatus(w, r, data, matches, weight)
}

func (a *App) handleSearchCancel(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	if err := decodeControlRequest(w, r, 4096, &req); err != nil {
		writeMessage(w, http.StatusBadRequest, "service.searchHttp.requestedContentInvalid")
		return
	}
	a.mu.RLock()
	job := a.searchJobs[req.ID]
	a.mu.RUnlock()
	if job == nil {
		writeJSON(w, map[string]any{"cancelled": false})
		return
	}
	job.cancel()
	writeJSON(w, map[string]any{"cancelled": true})
}

func (a *App) registerQueryRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/api/index/start", a.handleIndexStart)
	mux.HandleFunc("/api/index/status", a.handleIndexStatus)
	mux.HandleFunc("/api/index/cancel", a.handleIndexCancel)
	mux.HandleFunc("/api/conditional-stats/start", a.handleConditionalStatsStart)
	mux.HandleFunc("/api/conditional-stats/status", a.handleConditionalStatsStatus)
	mux.HandleFunc("/api/conditional-stats/cancel", a.handleConditionalStatsCancel)
	mux.HandleFunc("/api/filter/start", a.handleFilterStart)
	mux.HandleFunc("/api/filter/distinct", a.handleFilterDistinct)
	mux.HandleFunc("/api/filter/status", a.handleFilterStatus)
	mux.HandleFunc("/api/filter/cancel", a.handleFilterCancel)
	mux.HandleFunc("/api/filter/clear", a.handleFilterClear)
	mux.HandleFunc("/api/filter/locate", a.handleFilterLocate)
	mux.HandleFunc("/api/row-view/start", a.handleRowViewStart)
	mux.HandleFunc("/api/row-view/status", a.handleRowViewStatus)
	mux.HandleFunc("/api/row-view/cancel", a.handleRowViewCancel)
	mux.HandleFunc("/api/row-view/clear", a.handleRowViewClear)
	mux.HandleFunc("/api/row-view/groups", a.handleRowViewGroups)
	mux.HandleFunc("/api/row-view/locate", a.handleFilterLocate)
	mux.HandleFunc("/api/row-view", a.handleRowView)
	mux.HandleFunc("/api/search/start", a.handleSearchStart)
	mux.HandleFunc("/api/search/validate", a.handleSearchValidate)
	mux.HandleFunc("/api/search/history", a.handleSearchHistory)
	mux.HandleFunc("/api/search/status", a.handleSearchStatus)
	mux.HandleFunc("/api/search/page", a.handleSearchResults)
	mux.HandleFunc("/api/search/export", a.handleSearchResults)
	mux.HandleFunc("/api/search/cancel", a.handleSearchCancel)
}
