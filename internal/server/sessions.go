package server

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"excellens/internal/browserlease"
	"excellens/internal/i18n"
	"excellens/internal/workbook"
)

// Each browser tab has an independent application state: workbook, indexes,
// filters, searches, exports and analysis jobs. Persistent caches and recent
// files are intentionally shared on disk; opening a second workbook must never
// replace the first tab's in-memory workbook or cancel its jobs.
const maxBrowserSessions = 64

type browserSession struct {
	mu     sync.Mutex // guards lease under sessionsMu.RLock()
	app    *App
	routes http.Handler
	lease  browserlease.Lease
	work   *browserlease.Work
	saved  *backgroundResults
}

func validSessionID(id string) bool {
	if len(id) < 20 || len(id) > 64 {
		return false
	}
	for _, c := range id {
		if (c < '0' || c > '9') && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

var (
	errSessionExpired = i18n.Error("service.sessions.pageSessionExpiredRefreshPage")
	errPageReplaced   = i18n.Error("service.sessions.sessionOnThisPageTaken")
)

type sessionAccess struct {
	page          string
	generation    uint64 // nonzero only on an explicit attach
	background    bool
	existingOnly  bool
	prewarmLaunch bool
}

// The caller owns one request until it releases the returned session. This
// includes native opens, uploads and streaming downloads.
func (a *App) acquireSession(id, launchPath string, access sessionAccess) (*browserSession, error) {
	if !validSessionID(id) {
		return nil, i18n.Error("service.sessions.invalidPageSessionIdentifier")
	}
	a.sessionGate.RLock()
	defer a.sessionGate.RUnlock()
	now := time.Now()
	// Hot path: active, non-parked session lookup under RLock + per-session mutex.
	// Writers holding sessionsMu.Lock() exclude all RLock holders so lease accesses
	// across acquireSession/releaseSession and maintenance paths are race-free.
	a.sessionsMu.RLock()
	if s := a.sessions[id]; s != nil && s.saved == nil {
		s.mu.Lock()
		if !s.lease.Expired(now) && (!s.lease.Idle(now) || !s.retained(now) || access.generation == 0) {
			if access.background && !s.lease.Unattended(now) {
				s.mu.Unlock()
				a.sessionsMu.RUnlock()
				return nil, errPageReplaced
			}
			if access.generation != 0 {
				if !s.lease.Attach(access.page, access.generation, now) {
					s.mu.Unlock()
					a.sessionsMu.RUnlock()
					return nil, errPageReplaced
				}
			} else if access.page != "" && !s.lease.Owns(access.page) {
				s.mu.Unlock()
				a.sessionsMu.RUnlock()
				return nil, errPageReplaced
			}
			s.lease.Begin(now)
			s.mu.Unlock()
			a.sessionsMu.RUnlock()
			return s, nil
		}
		s.mu.Unlock()
	}
	a.sessionsMu.RUnlock()

	a.sessionsMu.Lock()
	var expired []*browserSession
	defer func() { a.sessionsMu.Unlock(); a.finishRetirement(expired) }()
	now = time.Now()
	s := a.sessions[id]
	if s == nil || s.lease.Expired(now) && !s.retained(now) {
		expired = a.takeExpiredLocked(now)
		if access.existingOnly {
			return nil, errSessionExpired
		}
		if a.pageCountLocked(now) >= maxBrowserSessions {
			return nil, i18n.Error("service.sessions.numberPagesOpenedSimultaneouslyReached", i18n.Args{"maxBrowserSessions": maxBrowserSessions})
		}
		if len(a.sessions) >= 2*maxBrowserSessions {
			var oldest *browserSession
			var oldestID string
			for key, other := range a.sessions {
				running, _ := other.work.State(now)
				if !running && other.lease.Idle(now) && (oldest == nil || other.lease.Deadline().Before(oldest.lease.Deadline())) {
					oldest, oldestID = other, key
				}
			}
			if oldest != nil {
				delete(a.sessions, oldestID)
				if oldest.app != nil {
					a.retiring[oldest.app] = struct{}{}
				}
				expired = append(expired, oldest)
			}
		}
		var err error
		s, err = a.newBrowserSessionWithPrewarm(launchPath, access.prewarmLaunch)
		if err != nil {
			return nil, err
		}
		a.sessions[id] = s
	}
	if s.lease.Idle(now) && s.retained(now) && access.generation != 0 && a.pageCountLocked(now) >= maxBrowserSessions {
		return nil, i18n.Error("service.sessions.numberOpenPagesReached", i18n.Args{"maxBrowserSessions": maxBrowserSessions})
	}
	if s.saved != nil && a.restoreActive.Load() {
		return nil, i18n.Error("service.sessions.migrationBackupProgressWaitResults")
	}
	if access.background && !s.lease.Unattended(now) {
		return nil, errPageReplaced
	}
	if access.generation != 0 {
		if !s.lease.Attach(access.page, access.generation, now) {
			return nil, errPageReplaced
		}
	} else if access.page != "" && !s.lease.Owns(access.page) {
		return nil, errPageReplaced
	}
	if s.saved != nil {
		fresh, err := a.newBrowserSession("")
		if err != nil {
			return nil, err
		}
		s.saved.attach(fresh.app)
		fresh.app.submitted = s.work
		s.saved, s.app, s.routes = nil, fresh.app, fresh.routes
	}
	s.lease.Begin(now)
	return s, nil
}

func (a *App) releaseSession(s *browserSession) {
	a.sessionsMu.RLock()
	s.mu.Lock()
	s.lease.End(time.Now())
	s.mu.Unlock()
	a.sessionsMu.RUnlock()
}

func (a *App) newBrowserSession(launchPath string) (*browserSession, error) {
	return a.newBrowserSessionWithPrewarm(launchPath, false)
}

func (a *App) newBrowserSessionWithPrewarm(launchPath string, prewarmLaunch bool) (*browserSession, error) {
	child, err := newApp()
	if err != nil {
		return nil, err
	}
	child.owner = a
	child.cacheMu = a.cacheMu
	child.workAdmission = a.workAdmission
	child.edits.revision = a.edits.revision
	routes := child.routes()
	if launchPath != "" {
		child.launchPath = launchPath
		launchCtx, launchCancel := context.WithCancel(context.Background())
		child.launchCancel = launchCancel
		next := routes
		open := sync.OnceFunc(func() {
			defer func() {
				child.mu.Lock()
				child.launchPath = ""
				child.mu.Unlock()
			}()
			if launchCtx.Err() != nil {
				return
			}
			if err := child.OpenPath(launchPath); err != nil {
				child.mu.Lock()
				child.startupError = err
				child.mu.Unlock()
				return
			}
			if launchCtx.Err() != nil {
				return
			}
			child.prewarmActiveSheetIndex(launchCtx)
		})
		routes = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			open()
			next.ServeHTTP(w, r)
		})
		if prewarmLaunch {
			done := make(chan struct{})
			child.launchDone = done
			go func() {
				defer close(done)
				open()
			}()
		}
	}
	return &browserSession{app: child, routes: routes, work: child.submitted}, nil
}

func (s *browserSession) retained(now time.Time) bool {
	_, retained := s.work.State(now)
	return retained
}

func (a *App) pageCountLocked(now time.Time) int {
	count := 0
	for _, s := range a.sessions {
		if s.saved == nil && (!s.lease.Idle(now) || !s.retained(now)) {
			count++
		}
	}
	return count
}

func (a *App) takeExpiredLocked(now time.Time) []*browserSession {
	var expired []*browserSession
	for id, s := range a.sessions {
		if s.lease.Expired(now) && !s.retained(now) {
			expired = append(expired, s)
			if s.app != nil {
				a.retiring[s.app] = struct{}{}
			}
			delete(a.sessions, id)
		}
	}
	return expired
}

func (a *App) finishRetirement(expired []*browserSession) {
	for _, child := range expired {
		child.close()
		a.sessionsMu.Lock()
		delete(a.retiring, child.app)
		a.sessionsMu.Unlock()
	}
}

func (a *App) runSessionReaper(stop <-chan struct{}, ticks <-chan time.Time) {
	for {
		select {
		case <-stop:
			return
		case <-ticks:
			a.cacheResetMu.RLock()
			a.sessionGate.Lock()
			a.parkUnattended(false, "")
			a.sessionGate.Unlock()
			a.cacheResetMu.RUnlock()
		}
	}
}

// PreparePathForLaunch lets the browser paint before the first API request
// reads the native file. Only the new tab waits, outside the sessions lock.
func (a *App) PreparePathForLaunch(path string) (string, error) {
	if a.restoreState.pending() {
		return "", i18n.Error("service.sessions.completeRestorationProcessFirst")
	}
	prewarm := false
	if path != "" {
		_, statErr := os.Stat(path)
		prewarm = statErr == nil
	}
	a.cacheResetMu.RLock()
	defer a.cacheResetMu.RUnlock()
	if a.restoreState.pending() {
		return "", i18n.Error("service.sessions.completeRestorationProcessFirst")
	}
	id := randomID()
	s, err := a.acquireSession(id, path, sessionAccess{prewarmLaunch: prewarm})
	if err != nil {
		return "", err
	}
	a.releaseSession(s)
	return id, nil
}

// A native shell context-menu launch explicitly supplies a workbook. It opens
// in a NEW tab session rather than changing whichever browser tab was active.
// A normal app/tray launch supplies no workbook and always opens the home page.
func (a *App) OpenPathForLaunch(path string) (string, error) {
	return a.openForLaunch(func(child *App) error { return child.OpenPath(path) })
}

func (a *App) openForLaunch(open func(*App) error) (string, error) {
	if a.restoreState.pending() {
		return "", i18n.Error("service.sessions.completeRestorationProcessFirst")
	}
	a.cacheResetMu.RLock()
	defer a.cacheResetMu.RUnlock()
	if a.restoreState.pending() {
		return "", i18n.Error("service.sessions.completeRestorationProcessFirst")
	}
	id := randomID()
	session, err := a.acquireSession(id, "", sessionAccess{})
	if err != nil {
		return "", err
	}
	defer a.releaseSession(session)
	if err := open(session.app); err != nil {
		old := session.app
		a.sessionsMu.Lock()
		if old != nil {
			a.retiring[old] = struct{}{}
		}
		delete(a.sessions, id)
		a.sessionsMu.Unlock()
		session.close()
		if old != nil {
			a.sessionsMu.Lock()
			delete(a.retiring, old)
			a.sessionsMu.Unlock()
		}
		return "", err
	}
	return id, nil
}

// Called after the outer instance has validated the loopback address and API
// token. No session credentials are accepted from the workbook itself.
func (a *App) routeSessions(defaultRoutes http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/") {
			defaultRoutes.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == "/api/storage/recovery" {
			a.handleRecoveryMode(w, r)
			return
		}
		if a.restoreState.pending() {
			if r.URL.Path == "/api/storage" && r.Method == http.MethodGet {
				a.handleStorage(w, r)
				return
			}
			w.Header().Set("X-ExcelLens-Recovery", "required")
			if r.URL.Path == "/api/exit" {
				a.handleExit(w, r)
				return
			}
			writeMessage(w, 503, "service.sessions.restorationProcessNotCompleteOpen")
			return
		}
		if r.URL.Path == "/api/background" {
			a.handleBackground(w, r)
			return
		}
		if r.URL.Path == "/api/database/snapshots/removal" {
			a.handleSnapshotRemoval(w, r)
			return
		}
		if r.URL.Path == "/api/storage/jobs" {
			a.handleStorageJobs(w, r)
			return
		}
		if r.URL.Path == "/api/storage/sources" {
			a.handleSources(w, r)
			return
		}
		if r.URL.Path == "/api/storage" {
			a.handleStorage(w, r)
			return
		}
		// Interface watch and lease control must not hold cacheResetMu while waiting.
		if r.URL.Path == "/api/interface" {
			defaultRoutes.ServeHTTP(w, r)
			return
		}
		// Lease control stays responsive while restore has exclusive data access.
		if !strings.HasPrefix(r.URL.Path, "/api/session/") {
			a.cacheResetMu.RLock()
			defer a.cacheResetMu.RUnlock()
			if a.restoreState.pending() {
				w.Header().Set("X-ExcelLens-Recovery", "required")
				writeMessage(w, 503, "service.sessions.restorationProcessNotCompleteOpen")
				return
			}
		}
		if epoch := r.Header.Get("X-ExcelLens-Cache-Epoch"); epoch != "" && epoch != strconv.FormatUint(a.cacheEpoch.Load(), 10) {
			writeMessage(w, http.StatusConflict, "service.sessions.allCacheClearedReturnHomepage")
			return
		}
		if r.URL.Path == "/api/edits/download" {
			// Edit artifact downloads authenticate via HMAC ticket on the root app
			// and never route through or allocate per-tab browser sessions.
			defaultRoutes.ServeHTTP(w, r)
			return
		}
		ticketRoute := isTicketDownloadRoute(r.URL.Path)
		hasAppToken := tokensEqual(r.Header.Get("X-ExcelLens-Token"), a.token)
		id := ""
		if !ticketRoute || hasAppToken {
			id = r.Header.Get("X-ExcelLens-Session")
		}
		// <img> and download anchors cannot set custom headers. Those endpoints
		// require their existing unguessable media/download tickets and must
		// never allocate new browser sessions.
		if ticketRoute && id == "" {
			id = r.URL.Query().Get("session")
		}
		page := r.Header.Get("X-ExcelLens-Page")
		control := strings.HasPrefix(r.URL.Path, "/api/session/")
		access := sessionAccess{page: page, existingOnly: ticketRoute || page != ""}
		if control {
			if r.Method != http.MethodPost {
				methodNotAllowed(w)
				return
			}
			if !validSessionID(id) || !validSessionID(page) {
				writeMessage(w, 400, "service.sessions.pageLeaseIdentifierInvalid")
				return
			}
			switch r.URL.Path {
			case "/api/session/attach":
				gen, err := strconv.ParseUint(r.Header.Get("X-ExcelLens-Generation"), 10, 53)
				if err != nil || gen == 0 {
					writeMessage(w, 400, "service.sessions.pageLeaseSerialNumberInvalid")
					return
				}
				access.background = r.Header.Get("X-ExcelLens-Background") == "1"
				access.generation, access.existingOnly = gen, access.background || r.Header.Get("X-ExcelLens-Resume") == "1"
			case "/api/session/heartbeat":
			case "/api/session/detach":
				a.sessionsMu.Lock()
				if s := a.sessions[id]; s != nil {
					s.lease.Detach(page, time.Now())
				}
				a.sessionsMu.Unlock()
				w.WriteHeader(http.StatusNoContent)
				return
			default:
				http.NotFound(w, r)
				return
			}
		}
		if id == "" { // compatibility with local API clients and existing tests
			defaultRoutes.ServeHTTP(w, r)
			return
		}
		session, err := a.acquireSession(id, "", access)
		if err != nil {
			status := http.StatusTooManyRequests
			if errors.Is(err, errSessionExpired) {
				status = http.StatusGone
			} else if errors.Is(err, errPageReplaced) {
				status = http.StatusConflict
			}
			writeFailure(w, status, err)
			return
		}
		defer a.releaseSession(session)
		if control {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		session.routes.ServeHTTP(w, r)
	})
}

func (a *App) closeBrowserSessions() {
	a.sessionGate.Lock()
	defer a.sessionGate.Unlock()
	a.sessionsMu.Lock()
	children := make([]*browserSession, 0, len(a.sessions))
	for id, session := range a.sessions {
		children = append(children, session)
		delete(a.sessions, id)
	}
	a.sessionsMu.Unlock()
	for _, child := range children {
		child.close()
	}
}

// Used by manual cleanup so it never deletes the cache/upload of a workbook
// being viewed in a different browser tab.
func (a *App) activeBrowserWorkbooks() []*App {
	a.sessionsMu.RLock()
	defer a.sessionsMu.RUnlock()
	apps := []*App{a}
	for child := range a.retiring {
		apps = append(apps, child)
	}
	for _, s := range a.sessions {
		if s.app != nil {
			apps = append(apps, s.app)
		}
	}
	return apps
}

func (a *App) sessionApps() []*App {
	a.sessionsMu.RLock()
	defer a.sessionsMu.RUnlock()
	if len(a.sessions) == 0 && len(a.retiring) == 0 {
		return nil
	}
	apps := make([]*App, 0, len(a.sessions)+len(a.retiring))
	for _, s := range a.sessions {
		if s.app != nil {
			apps = append(apps, s.app)
		}
	}
	for child := range a.retiring {
		if child != nil {
			apps = append(apps, child)
		}
	}
	return apps
}

func (a *App) rootApp() *App {
	if a.owner != nil {
		return a.owner
	}
	return a
}

func (a *App) otherTabUsesCache(target string) bool {
	root := a.rootApp()
	if root.sourcePins.Any(func(wb *workbook.Workbook) bool { return wb.CacheDir == target }) {
		return true
	}
	for _, other := range root.activeBrowserWorkbooks() {
		if other == a {
			continue
		}
		if wb := other.currentWorkbook(); wb != nil && wb.CacheDir == target {
			return true
		}
	}
	return false
}
