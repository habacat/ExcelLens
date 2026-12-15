package server

import (
	"context"
	"sync"
	"time"
	"unsafe"

	"excellens/internal/formats"
	"excellens/internal/querycache"
	"excellens/internal/searchresults"
	"excellens/internal/taskmanager"
	"excellens/internal/workbook"
)

// Each workbook binding owns its queries, filtered orders and row-view leases.
// Registration and detachment use the same session mutex as the workbook switch.
type queryController struct {
	navigationCache         *querycache.Cache[string, []occupiedRun]
	distinctCache           *querycache.Cache[distinctKey, DistinctCache]
	indexJobs               map[string]*IndexJob
	indexBySheet            map[string]string
	conditionalStatsJobs    map[string]*ConditionalStatsJob
	conditionalStatsBySheet map[string]string
	searchJobs              map[string]*SearchJob
	filterJobs              map[string]*FilterJob
	filterResults           map[string]*FilterResult
	rowViews                map[string]*sheetRowView
	rowViewJobs             map[string]*rowViewTask
	rowViewLatest           map[string]string
}

func newQueryController() queryController {
	return queryController{
		navigationCache:         querycache.New[string, []occupiedRun](querycache.Shared, navigationCacheBudget, 16),
		distinctCache:           querycache.New[distinctKey, DistinctCache](querycache.Shared, formats.FilterOptionCacheBytes, formats.FilterOptionCacheEntries),
		indexJobs:               make(map[string]*IndexJob),
		indexBySheet:            make(map[string]string),
		conditionalStatsJobs:    make(map[string]*ConditionalStatsJob),
		conditionalStatsBySheet: make(map[string]string),
		searchJobs:              make(map[string]*SearchJob),
		filterJobs:              make(map[string]*FilterJob),
		filterResults:           make(map[string]*FilterResult),
		rowViews:                make(map[string]*sheetRowView),
		rowViewJobs:             make(map[string]*rowViewTask),
		rowViewLatest:           make(map[string]string),
	}
}

func (q *queryController) cancelIndexSearchLocked() []<-chan struct{} {
	done := make([]<-chan struct{}, 0, len(q.indexJobs)+len(q.conditionalStatsJobs)+len(q.searchJobs))
	for _, job := range q.indexJobs {
		job.cancel()
		done = append(done, job.done)
	}
	for _, job := range q.conditionalStatsJobs {
		job.cancel()
		done = append(done, job.done)
	}
	for _, job := range q.searchJobs {
		job.cancel()
		done = append(done, job.done)
	}
	return done
}

func (q *queryController) cancelLocked() {
	for _, job := range q.indexJobs {
		job.cancel()
	}
	for _, job := range q.conditionalStatsJobs {
		job.cancel()
	}
	for _, job := range q.searchJobs {
		job.cancel()
	}
	for _, job := range q.filterJobs {
		job.cancel()
	}
	for _, job := range q.rowViewJobs {
		job.cancel()
	}
}

// Workers publish through App under the session lock. Once detached, these
// registries belong to the caller and can be drained without holding that lock.
func (q *queryController) detachLocked() queryController {
	q.cancelLocked()
	q.navigationCache.Clear()
	q.distinctCache.Clear()
	old := *q
	*q = newQueryController()
	return old
}

func (q *queryController) waitAndRelease() {
	for _, job := range q.indexJobs {
		<-job.done
	}
	for _, job := range q.conditionalStatsJobs {
		<-job.done
	}
	for _, job := range q.searchJobs {
		<-job.done
		job.closeResults()
	}
	for _, job := range q.filterJobs {
		<-job.done
	}
	for _, job := range q.rowViewJobs {
		<-job.done
	}
	for _, view := range q.rowViews {
		view.close()
	}
	for _, result := range q.filterResults {
		result.close()
	}
}

type ConditionalStatsJob struct {
	mu        sync.RWMutex
	ID        string
	Sheet     string
	Path      string
	Status    string
	Stage     string
	Progress  float64
	DoneRows  int
	TotalRows int
	Damaged   bool
	Error     string
	Started   time.Time
	cancel    context.CancelFunc
	ctx       context.Context
	done      chan struct{}
}

type IndexJob struct {
	mu                  sync.RWMutex
	ID                  string
	Sheet               string
	Path                string
	Status              string
	Stage               string
	Progress            float64
	DoneBytes           int64
	TotalBytes          int64
	DoneRows, TotalRows int
	Error               string
	Index               *workbook.SheetIndex
	Started             time.Time
	prewarm             bool // guarded by App.mu
	cancel              context.CancelFunc
	ctx                 context.Context
	done                chan struct{}
}

type FilterJob struct {
	mu         sync.RWMutex
	ID         string
	TaskID     string
	Sheet      string
	Status     string
	Stage      string
	Progress   float64
	Scanned    int
	Total      int
	Error      string
	ResultID   string
	Started    time.Time
	cancel     context.CancelFunc
	ctx        context.Context
	done       chan struct{}
	checkpoint *taskCheckpointRun
}

type FilterResult struct {
	charge          *querycache.Lease
	ID              string
	Sheet           string
	SheetPath       string
	Rows            *workbook.RowOrder
	Sorted          bool
	PinnedPositions []int // positions of source rows 1..30; immutable and bounded
	Created         time.Time
	Spec            filterSpec // only rules which produced this immutable order
}

type distinctKey struct {
	fingerprint, path string
	column, header    int
}

type DistinctCache struct {
	ID        string
	Items     []workbook.DistinctValue
	Truncated bool
}

type SearchJob struct {
	quickLimit  bool
	matchBytes  int64
	charge      *querycache.Lease
	Full        bool
	Ticket      string
	Results     *searchresults.Store
	HitCount    int64
	mu          sync.RWMutex
	ID          string
	TaskID      string
	Sheet       string
	Query       string
	Mode        string
	Scope       string
	Status      string
	Stage       string
	Progress    float64
	Scanned     int
	Total       int
	SheetsDone  int
	SheetsTotal int
	Matches     []workbook.SearchResult
	Truncated   bool
	Error       string
	Started     time.Time
	cancel      context.CancelFunc
	ctx         context.Context
	done        chan struct{}
	checkpoint  *taskCheckpointRun
}

func (job *SearchJob) rejectQuickLimitLocked() {
	job.Status, job.Error, job.quickLimit = "error", searchresults.ErrQuickLimit.Error(), true
	job.Matches, job.Truncated = nil, false
}

// A quick result is held for polling, reuse and background handoff. Disk
// searches have their own file quota. Caller owns the job or holds job.mu.
func (job *SearchJob) retainMatchesLocked() bool {
	if job.Full || job.charge != nil || len(job.Matches) == 0 {
		return true
	}
	weight, err := searchresults.ChargeQuick(0, job.Matches)
	if err != nil || len(job.Matches) > formats.QuickSearchHits {
		job.rejectQuickLimitLocked()
		return false
	}
	job.matchBytes = weight
	size := int64(1024+len(job.Query)) + int64(cap(job.Matches))*int64(unsafe.Sizeof(workbook.SearchResult{}))
	for _, hit := range job.Matches {
		size += int64(len(hit.Ref) + len(hit.Value) + len(hit.Formula) + len(hit.Sheet) + 64)
	}
	job.charge = querycache.Shared.Reserve(size)
	if job.charge == nil {
		job.Status, job.Error, job.Matches = "error", taskmanager.ErrBudgetExceeded.Error(), nil
		return false
	}
	return true
}

// The completion channel has closed before the registry drops ownership.
func (job *SearchJob) closeResults() {
	job.charge.Close()
	job.Results.Close()
}
