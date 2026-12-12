package server

import (
	"context"
	"net/http"
	"unsafe"

	"excellens/internal/formats"
	"excellens/internal/i18n"
	"excellens/internal/querycache"
	"excellens/internal/taskmanager"
	"excellens/internal/workbook"
)

// Indices refer to the immutable response order before locale sorting. A
// different or evicted set falls back to values, never stale positions.
func (cached DistinctCache) respond(w http.ResponseWriter, r *http.Request, match func(string) bool, hit bool) {
	if match == nil {
		writeFilterOptions(w, r, cached, hit)
		return
	}
	compact := cached.ID != "" && r.URL.Query().Get("setId") == cached.ID
	var indices []int
	var values []workbook.DistinctValue
	if compact {
		indices = make([]int, 0, len(cached.Items))
	} else {
		values = make([]workbook.DistinctValue, 0, len(cached.Items))
	}
	for i, item := range cached.Items {
		if r.Context().Err() != nil {
			return
		}
		if !match(item.Value) {
			continue
		}
		if compact {
			indices = append(indices, i)
		} else {
			values = append(values, item)
		}
	}
	if compact {
		writeJSON(w, map[string]any{"setId": cached.ID, "indices": indices, "truncated": false, "cached": true})
	} else {
		writeFilterOptions(w, r, DistinctCache{Items: values}, true)
	}
}

var (
	errOptionsSwitched = i18n.Error("service.filterHttp.workbookSwitchedReadFilterOptions")
	errOptionsIndex    = i18n.Error("service.filterHttp.openWorksheetFirst")
)

func (a *App) filterOptions(ctx context.Context, wb *workbook.Workbook, key distinctKey, match func(string) bool, response *taskmanager.ByteReservation) (DistinctCache, bool, *querycache.Lease, error) {
	lookup := func() (DistinctCache, *querycache.Lease) {
		a.mu.RLock()
		defer a.mu.RUnlock()
		if a.wb != wb || a.maintenance {
			return DistinctCache{}, nil
		}
		c, loan := a.distinctCache.Borrow(key)
		if match != nil && c.Truncated {
			loan.Close()
			return DistinctCache{}, nil
		}
		return c, loan
	}
	if cached, loan := lookup(); loan != nil {
		return cached, true, loan, nil
	}
	release, err := a.backgroundQuery(ctx)
	if err != nil {
		return DistinctCache{}, false, nil, err
	}
	defer release()
	// A preceding scan may have filled this menu while we were waiting.
	// Encoding and slow clients must never hold either admission lock.
	if cached, loan := lookup(); loan != nil {
		return cached, true, loan, nil
	}
	a.cacheMu.RLock()
	defer a.cacheMu.RUnlock()
	if a.currentWorkbook() != wb {
		return DistinctCache{}, false, nil, errOptionsSwitched
	}
	idx := wb.GetCachedIndex(key.path)
	if idx == nil {
		return DistinctCache{}, false, nil, errOptionsIndex
	}
	// Only a cold scan can create a fresh set of large strings. Reserve its
	// maximum before scanning, then refund the unused part before writing.
	// Hits already have a cache lease and need only their actual response size.
	if err := response.Reserve(formats.FilterOptionBytes+filterResponseScratch, nil); err != nil {
		return DistinctCache{}, false, nil, err
	}
	items, truncated, err := wb.SearchColumnValues(idx, key.column, key.header, formats.FilterSetValues, ctx.Done(), match)
	if err != nil {
		return DistinctCache{}, false, nil, err
	}
	result := DistinctCache{Items: items, Truncated: truncated}
	if match == nil && !truncated {
		result.ID = randomID()
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.wb != wb || a.maintenance {
		return DistinctCache{}, false, nil, errOptionsSwitched
	}
	var loan *querycache.Lease
	if match == nil {
		loan = a.distinctCache.PutAndBorrow(key, result, result.bytes()+int64(len(key.path)+len(key.fingerprint)))
	}
	return result, false, loan, nil
}

func (c DistinctCache) bytes() int64 {
	size := int64(512+len(c.ID)) + int64(cap(c.Items))*int64(unsafe.Sizeof(workbook.DistinctValue{}))
	for _, item := range c.Items {
		size += int64(len(item.Value) + len(item.ValueID) + 32)
	}
	return size
}
