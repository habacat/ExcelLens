package server

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net/http"
	"unicode/utf8"

	"excellens/internal/formats"
	"excellens/internal/taskmanager"
	"excellens/internal/workbook"
)

// All browser sessions share the same response pool. Admission precedes the
// cache lookup and scan. Slow writers hold no query slot or workbook lock.
var (
	filterResponseSlots  = make(chan struct{}, formats.FilterResponseSlots)
	filterResponseBudget = taskmanager.NewByteBudget(formats.FilterResponseBytes)
)

const (
	jsonStringChunk       = 16 << 10
	filterResponseScratch = 1 << 20 // writer, escaped chunk, metadata and subset descriptors
)

// Avoid an encoder and a second bytes.Buffer both growing to the complete
// payload size. Even a single long cell is escaped in bounded UTF-8 chunks.
func writeFilterOptions(w http.ResponseWriter, r *http.Request, options DistinctCache, hit bool) {
	if r.Context().Err() != nil {
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	out := bufio.NewWriterSize(w, 64<<10)
	id, _ := json.Marshal(options.ID)
	if _, err := fmt.Fprintf(out, `{"setId":%s,"cached":%t,"truncated":%t,"values":[`, id, hit, options.Truncated); err != nil {
		return
	}
	enc := json.NewEncoder(out)
	enc.SetEscapeHTML(false)
	for i := range options.Items {
		if r.Context().Err() != nil {
			return
		}
		if i > 0 && out.WriteByte(',') != nil {
			return
		}
		item := &options.Items[i]
		if len(item.Value) <= jsonStringChunk {
			if err := enc.Encode(item); err != nil {
				return
			}
		} else if err := writeLongOption(out, r, item); err != nil {
			return
		}
	}
	if _, err := out.WriteString("]}\n"); err == nil {
		_ = out.Flush()
	}
}

func writeLongOption(out *bufio.Writer, r *http.Request, item *workbook.DistinctValue) error {
	id, _ := json.Marshal(item.ValueID)
	if _, err := fmt.Fprintf(out, `{"valueId":%s,"count":%d,"value":"`, id, item.Count); err != nil {
		return err
	}
	if err := writeJSONText(out, r, item.Value); err != nil {
		return err
	}
	_, err := out.WriteString(`"}`)
	return err
}

// Encode text inside an already opened JSON string without a cell-sized buffer.
func writeJSONText(out *bufio.Writer, r *http.Request, value string) error {
	for rest := value; len(rest) > 0; {
		if err := r.Context().Err(); err != nil {
			return err
		}
		n := min(jsonStringChunk, len(rest))
		for n < len(rest) && n > 0 && !utf8.RuneStart(rest[n]) {
			n--
		}
		if n == 0 {
			n = jsonStringChunk
		} // malformed UTF-8 uses encoding/json replacement
		part, err := json.Marshal(rest[:n])
		if err != nil {
			return err
		}
		if _, err := out.Write(part[1 : len(part)-1]); err != nil {
			return err
		}
		rest = rest[n:]
	}
	return nil
}
