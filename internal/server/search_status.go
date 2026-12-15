package server

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net/http"

	"excellens/internal/formats"
	"excellens/internal/searchresults"
	"excellens/internal/taskmanager"
)

var searchResponseSlots = make(chan struct{}, formats.SearchResponseSlots)
var searchProgressSlots = make(chan struct{}, formats.SearchProgressSlots)

// Classify without scanning or retaining cell contents. The transfer limits
// still apply to both classes, including all JSON escape expansion.
func (job *SearchJob) statusSlotsLocked() chan struct{} {
	if len(job.Matches) > formats.SearchProgressHits {
		return searchResponseSlots
	}
	n := len(job.ID) + len(job.TaskID) + len(job.Sheet) + len(job.Query) + len(job.Mode) +
		len(job.Scope) + len(job.Status) + len(job.Stage) + len(job.Error) + len(job.Ticket)
	for i := range job.Matches {
		h := &job.Matches[i]
		n += len(h.Sheet) + len(h.Ref) + len(h.Value) + len(h.Formula)
	}
	if n > formats.SearchProgressTextBytes {
		return searchResponseSlots
	}
	return searchProgressSlots
}

// On success the caller holds job.mu.RLock through the snapshot only, and
// the returned permit through the last write. Never queue with the lock held.
func (job *SearchJob) lockStatus(r *http.Request) (release func(), err error) {
	job.mu.RLock()
	slots := job.statusSlotsLocked()
	job.mu.RUnlock()
	for {
		release, err = taskmanager.AcquireSlot(r.Context(), slots)
		if err != nil {
			return nil, err
		}
		job.mu.RLock()
		// A running job can grow while queued. Promote once before borrowing
		// its hits, releasing the progress permit before the second wait.
		if slots == searchResponseSlots || job.statusSlotsLocked() == slots {
			return release, nil
		}
		job.mu.RUnlock()
		release()
		slots = searchResponseSlots
	}
}

// Validate the complete size before sending headers. Stream individual hits
// so slow clients never pin two extra copies of a 16 MiB encoded result.
func writeSearchStatus(w http.ResponseWriter, r *http.Request, data map[string]any, matches []searchresults.Hit, weight int64) {
	if weight == 0 {
		weight, _ = searchresults.ChargeQuick(0, matches)
	}
	if data == nil {
		data = map[string]any{}
	}
	meta, err := json.Marshal(data)
	if err != nil || len(matches) > formats.QuickSearchHits || weight > formats.QuickSearchBytes || int64(len(meta))+weight+32 > formats.SearchResponseBytes {
		writeMessage(w, http.StatusRequestEntityTooLarge, "service.searchHttp.quickLimit")
		return
	}
	if r.Context().Err() != nil {
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	out := bufio.NewWriterSize(w, min(64<<10, len(meta)+int(weight)+32))
	if _, err = out.Write(meta[:len(meta)-1]); err != nil {
		return
	}
	if len(data) != 0 && out.WriteByte(',') != nil {
		return
	}
	if _, err = out.WriteString(`"matches":[`); err != nil {
		return
	}
	enc := json.NewEncoder(out)
	enc.SetEscapeHTML(false)
	for i, h := range matches {
		if r.Context().Err() != nil || (i > 0 && out.WriteByte(',') != nil) {
			return
		}
		if len(h.Value)+len(h.Formula)+len(h.Sheet)+len(h.Ref) <= jsonStringChunk {
			if err := enc.Encode(h); err != nil {
				return
			}
		} else if err := writeLongSearchHit(out, r, h); err != nil {
			return
		}
	}
	if _, err = out.WriteString("]}\n"); err == nil {
		_ = out.Flush()
	}
}

func writeLongSearchHit(out *bufio.Writer, r *http.Request, h searchresults.Hit) error {
	if _, err := fmt.Fprintf(out, `{"row":%d,"col":%d`, h.Row, h.Col); err != nil {
		return err
	}
	for _, field := range [...]struct{ name, value string }{{"ref", h.Ref}, {"sheet", h.Sheet}, {"value", h.Value}, {"formula", h.Formula}} {
		if field.value == "" && field.name != "ref" {
			continue
		}
		if _, err := out.WriteString(`,"` + field.name + `":"`); err != nil {
			return err
		}
		if err := writeJSONText(out, r, field.value); err != nil {
			return err
		}
		if err := out.WriteByte('"'); err != nil {
			return err
		}
	}
	return out.WriteByte('}')
}
