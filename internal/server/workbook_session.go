package server

import (
	"context"

	"path/filepath"
	"sync"

	"excellens/internal/archives"
	"excellens/internal/i18n"
	"excellens/internal/workbook"
)

// The session lock publishes a new workbook and its task registries together.
// Source file removal remains an explicit cache/upload maintenance operation.
type workbookSession struct {
	mu           sync.RWMutex
	wb           *workbook.Workbook
	startupError error
	launchPath   string // native open reserved for this page's first request
	launchCancel context.CancelFunc
	launchDone   chan struct{}
	maintenance  bool
}

func (s *workbookSession) waitLaunchPrewarm() {
	s.mu.RLock()
	done := s.launchDone
	s.mu.RUnlock()
	if done != nil {
		<-done
	}
}

func (s *workbookSession) currentWorkbook() *workbook.Workbook {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.wb
}

func (a *App) OpenPath(filePath string) error {
	if a.rootApp().restoreState.pending() {
		return i18n.Error("service.workbookSession.completeRestorationProcessFirst")
	}
	_, err := a.openPathAs(filePath, "")
	return err
}

func (a *App) openPathAs(filePath, displayName string) (*workbook.Workbook, error) {
	if archives.IsPath(filePath) {
		return nil, a.openArchive(context.Background(), filePath, filepath.Base(filePath), 0)
	}
	a.closeArchive()
	wb, release, err := a.openPinnedWorkbook(filePath)
	if err != nil {
		a.mu.Lock()
		a.startupError = err
		a.mu.Unlock()
		return nil, err
	}
	defer release()
	if displayName != "" {
		wb.SetDisplayName(displayName)
	}
	a.replaceWorkbook(wb)
	a.recordRecent(wb)
	return wb, nil
}

func (a *App) replaceWorkbook(wb *workbook.Workbook) {
	a.installWorkbook(wb, nil, false)
}

// installWorkbook can atomically reject a stale source-opening intent before
// cancelling jobs or replacing any current view. Ordinary opens use no guard.
func (a *App) installWorkbook(wb, expected *workbook.Workbook, guarded bool) bool {
	ok, wait := a.detachAndInstallWorkbook(wb, expected, guarded)
	if ok && wait != nil {
		wait()
	}
	return ok
}

// detachAndInstallWorkbook atomically installs wb and returns a wait callback
// that callers MUST invoke after releasing archiveMu and any outer locks, so
// joining workers that need cacheMu.RLock cannot deadlock with cache maintenance.
func (a *App) detachAndInstallWorkbook(wb, expected *workbook.Workbook, guarded bool) (bool, func()) {
	// Analysis registration checks the current workbook under analysisMu.
	// Take the locks in that same order and release both before any wait.
	a.analysisMu.Lock()
	a.mu.Lock()
	if guarded && (a.wb != expected || a.maintenance) {
		a.mu.Unlock()
		a.analysisMu.Unlock()
		return false, nil
	}
	waitAnalysis := a.detachAnalysisTasksLocked()
	waitReconcile := a.detachReconciliations()
	waitRecipes := a.detachRecipeCaptures()
	oldCatalogues := a.clearCatalogueTasksLocked()
	oldDataRules := a.clearDataRuleTasksLocked()
	oldPrints := clearMetadataTasks(a.printJobs)
	oldClusters := clearMetadataTasks(a.clusterJobs)
	oldCompositions, oldCompositionResources := a.clearCompositionTasksLocked()
	oldRelations, oldRelationResources := a.clearRelationTasksLocked()
	previous := a.wb
	oldQueries := a.detachLocked()
	oldExports := a.exports.cancelAllLocked()
	a.edits.releaseBinding()
	if wb != nil {
		root := a.rootApp()
		wb.SetConditionalStatsPolicy(func() (int64, func(string) bool) {
			return loadConditionalStatsBudget(), root.conditionalStatsProtector()
		})
	}
	a.wb = wb
	a.startupError = nil
	a.exports = make(exportController)
	a.mu.Unlock()
	a.analysisMu.Unlock()
	wait := func() {
		waitCatalogueTasks(oldCatalogues)
		waitMetadataTasks(oldDataRules)
		waitMetadataTasks(oldPrints)
		waitMetadataTasks(oldClusters)
		waitCompositionTasks(oldCompositions, oldCompositionResources)
		waitRelationTasks(oldRelations, oldRelationResources)
		waitReconcile()
		waitRecipes()
		waitAnalysis()
		oldQueries.waitAndRelease()
		if previous != nil && previous != wb {
			previous.ReleaseQueryCache()
		}
		waitExportJobs(oldExports)
	}
	return true, wait
}
