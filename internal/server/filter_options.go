package server

import (
	"context"
	"net/http"
	"unsafe"

	"excellens/internal/formats"
	"excellens/internal/i18n"
	"excellens/internal/workbook"
)

// Indices refer to the immutable response order before locale sorting. A
// different or evicted set falls back to values, never stale positions.
func (cached DistinctCache) respond(w http.ResponseWriter, r *http.Request, match func(string) bool) {
	if match == nil {
		writeJSON(w, map[string]any{"setId": cached.ID, "values": cached.Items, "truncated": cached.Truncated, "cached": true})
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
		writeJSON(w, map[string]any{"values": values, "truncated": false, "cached": true})
	}
}

var (
	errOptionsSwitched = i18n.Error("service.filterHttp.workbookSwitchedReadFilterOptions")
	errOptionsIndex    = i18n.Error("service.filterHttp.openWorksheetFirst")
)

func (a *App) filterOptions(ctx context.Context, wb *workbook.Workbook, key distinctKey, match func(string) bool) (DistinctCache, bool, error) {
	lookup := func() (DistinctCache, bool) {
		a.mu.RLock()
		defer a.mu.RUnlock()
		if a.wb != wb || a.maintenance {
			return DistinctCache{}, false
		}
		c, ok := a.distinctCache.Get(key)
		return c, ok && (match == nil || !c.Truncated)
	}
	if cached, ok := lookup(); ok {
		return cached, true, nil
	}
	release, err := a.backgroundQuery(ctx)
	if err != nil {
		return DistinctCache{}, false, err
	}
	defer release()
	// A preceding scan may have filled this menu while we were waiting.
	// Encoding and slow clients must never hold either admission lock.
	if cached, ok := lookup(); ok {
		return cached, true, nil
	}
	a.cacheMu.RLock()
	defer a.cacheMu.RUnlock()
	if a.currentWorkbook() != wb {
		return DistinctCache{}, false, errOptionsSwitched
	}
	idx := wb.GetCachedIndex(key.path)
	if idx == nil {
		return DistinctCache{}, false, errOptionsIndex
	}
	items, truncated, err := wb.SearchColumnValues(idx, key.column, key.header, formats.FilterSetValues, ctx.Done(), match)
	if err != nil {
		return DistinctCache{}, false, err
	}
	result := DistinctCache{Items: items, Truncated: truncated}
	if match == nil && !truncated {
		result.ID = randomID()
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.wb != wb || a.maintenance {
		return DistinctCache{}, false, errOptionsSwitched
	}
	if match == nil {
		size := int64(512+len(key.path)+len(key.fingerprint)+len(result.ID)) + int64(cap(items))*int64(unsafe.Sizeof(workbook.DistinctValue{}))
		for _, item := range items {
			size += int64(len(item.Value) + len(item.ValueID) + 32)
		}
		a.distinctCache.Put(key, result, size)
	}
	return result, false, nil
}
