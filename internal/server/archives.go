package server

import (
	"context"
	"encoding/json"
	"errors"

	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"excellens/internal/archives"
	"excellens/internal/i18n"
	"excellens/internal/workbook"
)

type archiveView struct {
	id                 string
	file               *archives.Archive
	depth              int
	rootPath, rootName string
	chain              []archiveHop
	parentNotice       string
}

type archiveHop = workbook.ArchiveStep
type archiveTask struct {
	mu                         sync.RWMutex
	id, status, stage, failure string
	doneBytes, totalBytes      int64
	result                     any
	cancel                     context.CancelFunc
	done                       chan struct{}
}

func (a *App) archiveSummary() *ArchiveSummary {
	a.archiveMu.Lock()
	defer a.archiveMu.Unlock()
	return summarizeArchive(a.archiveView)
}

func summarizeArchive(view *archiveView) *ArchiveSummary {
	if view == nil {
		return nil
	}
	f := view.file
	return &ArchiveSummary{ID: view.id, Name: f.Name, Format: f.Format, Count: len(f.Members), Total: f.Total, Depth: view.depth, Notice: archiveNotice(view)}
}

func archiveNotice(view *archiveView) string {
	return strings.TrimSpace(view.parentNotice + " " + view.file.Notice)
}

func decorateArchiveWorkbook(wb *workbook.Workbook, view *archiveView, member archives.Member) {
	wb.SourceInfo.ArchiveName, wb.SourceInfo.ArchiveMember = view.file.Name, member.Name
	wb.SourceInfo.ArchiveNotice = archiveNotice(view)
	if member.Incomplete {
		wb.SourceInfo.ArchiveNotice += " " + wb.SourceInfo.Notice
		name := filepath.Base(member.Name)
		ext := filepath.Ext(name)
		wb.DisplayName = strings.TrimSuffix(name, ext) + " [不完整片段]" + ext
	}
}

func (a *App) closeArchive() {
	a.archiveMu.Lock()
	view, job := a.detachArchiveLocked()
	a.archiveMu.Unlock()
	finishClosedArchive(view, job)
}

func (a *App) detachArchiveLocked() (*archiveView, *archiveTask) {
	view, job := a.archiveView, a.archiveTask
	a.archiveView, a.archiveTask = nil, nil
	if job != nil {
		job.cancel()
	}
	return view, job
}

func finishClosedArchive(view *archiveView, job *archiveTask) {
	if job != nil {
		<-job.done
	}
	if view != nil {
		_ = view.file.Close()
	}
}

func (a *App) openArchive(ctx context.Context, path, name string, depth int) error {
	file, err := archives.Open(ctx, path, name)
	if err != nil {
		return err
	}
	a.closeArchive()
	a.archiveMu.Lock()
	a.archiveView = &archiveView{id: randomID(), file: file, depth: depth, rootPath: path, rootName: name}
	a.archiveMu.Unlock()
	return nil
}

func (a *App) handleArchiveList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	a.archiveMu.Lock()
	view := a.archiveView
	if view == nil || view.id != r.URL.Query().Get("id") {
		a.archiveMu.Unlock()
		writeMessage(w, 404, "service.archives.compressedPackageClosedOrSwitched")
		return
	}
	query := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	if offset < 0 {
		offset = 0
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit < 1 || limit > 200 {
		limit = 100
	}
	items := make([]archives.Member, 0, limit)
	total := 0
	for _, m := range view.file.Members {
		if query != "" && !strings.Contains(strings.ToLower(m.Name), query) {
			continue
		}
		if total >= offset && len(items) < limit {
			items = append(items, m)
		}
		total++
	}
	response := map[string]any{"archive": summarizeArchive(view), "items": items, "total": total, "offset": offset, "limit": limit}
	a.archiveMu.Unlock()
	writeJSON(w, response)
}

func (a *App) handleArchiveOpen(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	var input struct {
		Archive      string `json:"archive"`
		Member       int    `json:"member"`
		AllowPartial bool   `json:"allowPartial"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&input) != nil {
		writeMessage(w, 400, "service.archives.invalidParametersOpeningCompressedPackage")
		return
	}
	a.archiveMu.Lock()
	view := a.archiveView
	if view == nil || view.id != input.Archive || input.Member < 0 || input.Member >= len(view.file.Members) {
		a.archiveMu.Unlock()
		writeMessage(w, 404, "service.archives.compressedPackageMembersDoNot")
		return
	}
	if view.file.Members[input.Member].Incomplete && !input.AllowPartial {
		a.archiveMu.Unlock()
		writeMessage(w, 409, "service.archives.thisTxtIncompleteCheckView")
		return
	}
	if old := a.archiveTask; old != nil {
		old.mu.RLock()
		running := old.status == "running"
		old.mu.RUnlock()
		if running {
			a.archiveMu.Unlock()
			writeMessage(w, 409, "service.archives.readingAnotherMemberCancelOr")
			return
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	job := &archiveTask{id: randomID(), status: "running", stage: "stage.task.preparingTheReading", cancel: cancel, done: make(chan struct{})}
	a.archiveTask = job
	a.archiveMu.Unlock()
	go a.runArchiveOpen(ctx, view, input.Member, job)
	writeJSON(w, map[string]any{"jobId": job.id})
}

func (a *App) runArchiveOpen(ctx context.Context, view *archiveView, id int, job *archiveTask) {
	defer close(job.done)
	progress := func(done, total int64, stage string) {
		job.mu.Lock()
		job.doneBytes, job.totalBytes, job.stage = done, total, stage
		job.mu.Unlock()
	}
	var path string
	var member archives.Member
	var err error
	if view.file.Members[id].Incomplete {
		path, member, err = view.file.ExtractFragment(ctx, id, progress)
	} else {
		path, member, err = view.file.Extract(ctx, id, progress)
	}
	var wb *workbook.Workbook
	var nested *archives.Archive
	var result any
	var fileSize int64
	if err == nil {
		if member.Archive {
			if view.depth >= 4 {
				err = i18n.Error("service.archives.nestedCompressedPackagesExceedLevels")
			} else {
				nested, err = archives.Open(ctx, path, member.Name)
			}
		} else {
			progress(0, 0, "stage.task.identifyingMemberFilesReadingWorkbook")
			var releasePin func()
			if member.Incomplete {
				a.cacheMu.RLock()
				wb, err = workbook.OpenTextFragment(path)
				if err == nil {
					releasePin = a.pinWorkbooks(wb)
				}
				a.cacheMu.RUnlock()
			} else {
				wb, releasePin, err = a.openPinnedWorkbook(path)
			}
			if releasePin != nil {
				defer releasePin()
			}
			if err == nil {
				st, e := os.Stat(path)
				err = e
				if e == nil {
					fileSize = st.Size()
				}
			}
		}
	}
	if err == nil {
		err = ctx.Err()
	}
	var waitOld func()
	if err == nil {
		a.archiveMu.Lock()
		if a.archiveView != view || a.archiveTask != job {
			err = context.Canceled
		} else if nested != nil {
			chain := append(append([]archiveHop(nil), view.chain...), archiveHop{Member: id, Name: member.Name})
			a.archiveView = &archiveView{id: randomID(), file: nested, depth: view.depth + 1, rootPath: view.rootPath, rootName: view.rootName, chain: chain, parentNotice: archiveNotice(view)}
			result = ClosedWorkbookResponse{ArchiveOnly: true, Archive: summarizeArchive(a.archiveView)}
		} else {
			wb.SetDisplayName(filepath.Base(member.Name))
			decorateArchiveWorkbook(wb, view, member)
			wb.ArchiveOrigin = &workbook.ArchiveOrigin{Path: view.rootPath, Name: view.rootName, Member: member.Name, MemberID: id, Chain: append([]archiveHop(nil), view.chain...), Partial: member.Incomplete}
			_, waitOld = a.detachAndInstallWorkbook(wb, nil, false)
			status := openedWorkbook(wb, wb.DisplayName, fileSize)
			status.Archive = summarizeArchive(view)
			result = status
		}
		a.archiveMu.Unlock()
		if waitOld != nil {
			waitOld()
		}
		if err == nil && nested != nil {
			_ = view.file.Close()
		}
		if err == nil && wb != nil {
			a.recordRecent(wb)
		}
	}
	if err != nil && nested != nil {
		_ = nested.Close()
	}
	job.mu.Lock()
	defer job.mu.Unlock()
	job.result = result
	if err != nil {
		job.status = "error"
		job.failure = err.Error()
		if errors.Is(err, context.Canceled) {
			job.status = "cancelled"
			job.failure = "读取已取消"
		}
	} else {
		job.status = "done"
		job.stage = "stage.task.memberFilesAreOpen"
	}
}

func (a *App) handleArchiveJob(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	a.archiveMu.Lock()
	job := a.archiveTask
	a.archiveMu.Unlock()
	if job == nil || job.id != r.URL.Query().Get("id") {
		writeMessage(w, 404, "service.archives.noTaskExistsReadingCompressed")
		return
	}
	if r.Method == http.MethodPost {
		job.cancel()
	}
	job.mu.RLock()
	payload := map[string]any{"id": job.id, "status": job.status, "stage": responseLocale(w).Stage(job.stage), "doneBytes": job.doneBytes, "totalBytes": job.totalBytes, "error": job.failure, "result": job.result}
	job.mu.RUnlock()
	writeJSON(w, payload)
}

func (a *App) archiveRecent(wb *workbook.Workbook, item *recentEntry) {
	if origin := wb.ArchiveOrigin; origin != nil {
		item.ArchivePath, item.ArchiveName, item.ArchiveMember, item.ArchiveEntry = origin.Path, origin.Name, origin.Member, origin.MemberID
		item.ArchiveChain = append([]archiveHop(nil), origin.Chain...)
		item.ArchivePartial = origin.Partial
		return
	}
	if wb.SourceInfo.ArchiveName == "" {
		return
	}
	a.archiveMu.Lock()
	defer a.archiveMu.Unlock()
	if view := a.archiveView; view != nil {
		item.ArchivePath, item.ArchiveName = view.rootPath, view.rootName
		item.ArchiveChain = append([]archiveHop(nil), view.chain...)
		item.ArchiveMember = wb.SourceInfo.ArchiveMember
		for _, m := range view.file.Members {
			if m.Name == wb.SourceInfo.ArchiveMember {
				item.ArchiveEntry = m.ID
				break
			}
		}
	}
}

func (a *App) reopenArchiveRecent(ctx context.Context, item recentEntry) (*workbook.Workbook, error) {
	root, err := archives.Open(ctx, item.ArchivePath, item.ArchiveName)
	if err != nil {
		return nil, err
	}
	view := &archiveView{id: randomID(), file: root, rootPath: item.ArchivePath, rootName: item.ArchiveName}
	// Keep the candidate chain private until its member has opened successfully.
	defer func() {
		if view != nil {
			_ = view.file.Close()
		}
	}()
	for _, hop := range item.ArchiveChain {
		id, err := findArchiveMember(view.file, hop.Member, hop.Name)
		if err != nil {
			return nil, err
		}
		path, member, err := view.file.Extract(ctx, id, nil)
		if err != nil {
			return nil, err
		}
		nested, err := archives.Open(ctx, path, member.Name)
		if err != nil {
			return nil, err
		}
		next := &archiveView{id: randomID(), file: nested, depth: view.depth + 1, rootPath: view.rootPath, rootName: view.rootName, chain: append(append([]archiveHop(nil), view.chain...), hop), parentNotice: archiveNotice(view)}
		_ = view.file.Close()
		view = next
	}
	id, err := findArchiveMember(view.file, item.ArchiveEntry, item.ArchiveMember)
	if err != nil {
		return nil, err
	}
	var path string
	var m archives.Member
	if view.file.Members[id].Incomplete && item.ArchivePartial {
		path, m, err = view.file.ExtractFragment(ctx, id, nil)
	} else {
		path, m, err = view.file.Extract(ctx, id, nil)
	}
	if err != nil {
		return nil, err
	}
	var wb *workbook.Workbook
	var releasePin func()
	if m.Incomplete {
		a.cacheMu.RLock()
		wb, err = workbook.OpenTextFragment(path)
		if err == nil {
			releasePin = a.pinWorkbooks(wb)
		}
		a.cacheMu.RUnlock()
	} else {
		wb, releasePin, err = a.openPinnedWorkbook(path)
	}
	if releasePin != nil {
		defer releasePin()
	}
	if err != nil {
		return nil, i18n.Wrap("service.archives.failedReadCompressedPackageMember", err)
	}
	wb.SetDisplayName(item.Name)
	decorateArchiveWorkbook(wb, view, m)
	wb.ArchiveOrigin = &workbook.ArchiveOrigin{Path: item.ArchivePath, Name: item.ArchiveName, Member: m.Name, MemberID: id, Chain: append([]archiveHop(nil), view.chain...), Partial: m.Incomplete}
	a.archiveMu.Lock()
	old, job := a.detachArchiveLocked()
	a.archiveView = view
	_, waitOld := a.detachAndInstallWorkbook(wb, nil, false)
	a.archiveMu.Unlock()
	view = nil
	if waitOld != nil {
		waitOld()
	}
	finishClosedArchive(old, job)
	return wb, nil
}

func findArchiveMember(a *archives.Archive, id int, name string) (int, error) {
	if id >= 0 && id < len(a.Members) && (name == "" || a.Members[id].Name == name) {
		return id, nil
	}
	for _, m := range a.Members {
		if m.Name == name {
			return m.ID, nil
		}
	}
	return 0, i18n.Error("service.archives.membersCompressedPackageHaveMoved")
}
