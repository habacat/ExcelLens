package server

import (
	"context"
	"errors"
	"sort"
	"time"

	"excellens/internal/querycache"
	"excellens/internal/taskmanager"
	"excellens/internal/workbook"
)

func failFilterJob(job *FilterJob, err error) {
	job.mu.Lock()
	defer job.mu.Unlock()
	if job.ctx.Err() != nil || errors.Is(err, context.Canceled) || err.Error() == "filter cancelled" {
		job.Status, job.Stage = "cancelled", "stage.task.cancelled"
	} else {
		job.Status, job.Stage, job.Error = "error", "stage.task.filterFailure", err.Error()
	}
}

// Only complete candidates enter the public grid. The shared RowOrder keeps
// independent consumers alive after clearing, reopening or pruning this owner.
func (a *App) publishFilterResult(wb *workbook.Workbook, meta workbook.SheetMeta, idx *workbook.SheetIndex, rules []workbook.FilterRule, opts workbook.FilterOptions, matches *workbook.RowOrder, job *FilterJob) {
	result := &FilterResult{ID: job.ID, Sheet: meta.Name, SheetPath: meta.Path, Rows: matches, Sorted: opts.SortColumn > 0 || len(opts.SortKeys) > 0, Created: time.Now(), Spec: newFilterSpec(rules, opts)}
	size, err := matches.RetainedHeapBytes()
	if err != nil {
		result.close()
		failFilterJob(job, err)
		return
	}
	size += 4096
	for _, rule := range rules {
		size += int64(len(rule.Operator) + len(rule.Value) + 128)
		for _, values := range [][]string{rule.Values, rule.ValueIDs} {
			size += int64(cap(values)) * 16
			for _, value := range values {
				size += int64(len(value) + 16)
			}
		}
	}
	result.charge = querycache.Shared.Reserve(size)
	if result.charge == nil {
		result.close()
		failFilterJob(job, taskmanager.ErrBudgetExceeded)
		return
	}
	result.PinnedPositions = make([]int, 0)
	for row := 1; row <= 30; row++ {
		if at, found := result.position(idx, row); found {
			result.PinnedPositions = append(result.PinnedPositions, at)
		}
	}
	sort.Ints(result.PinnedPositions)
	a.mu.Lock()
	published := a.wb == wb && job.ctx.Err() == nil && !a.maintenance
	if published {
		a.filterResults[result.ID] = result
		pruneFilterResultsLocked(a.filterResults, 4)
	}
	a.mu.Unlock()
	if !published {
		result.close()
		failFilterJob(job, context.Canceled)
		return
	}
	job.mu.Lock()
	job.Status, job.Stage, job.Progress = "done", "stage.task.filterCompleted", 100
	job.Scanned, job.ResultID = job.Total, result.ID
	job.mu.Unlock()
}
