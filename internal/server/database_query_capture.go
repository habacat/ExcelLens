package server

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sync"

	"excellens/internal/analysis"
	"excellens/internal/checkpoint"
	"excellens/internal/formats"
	"excellens/internal/onlinedb"
	"excellens/internal/sheetsql"
)

// A complete first page stays in memory. An explicit full capture uses private,
// recoverable staging and one offset per page. Replays never open a connection.
type sqlCapture struct {
	mu         sync.RWMutex
	key        string
	table      onlinedb.TableRef
	source     onlinedb.Source
	read       onlinedb.ReadDefinition
	lineage    analysis.SQLLineage
	columns    []string
	memory     []sqlResultRow
	file       *sqlStageFile
	pages      []capturePage
	count      int
	bytes      int64
	canExplain bool
	elapsedMs  float64
}

// Both coordinates refer to the first record of a frozen page.
type capturePage struct {
	row    int
	offset int64
}

type captureWriter struct {
	*bufio.Writer
	size int64
}

func (w *captureWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > formats.DatabaseQueryCaptureBytes-w.size {
		return 0, fmt.Errorf("frozen query exceeds %d MiB; narrow the query", formats.DatabaseQueryCaptureBytes>>20)
	}
	n, err := w.Writer.Write(p)
	w.size += int64(n)
	return n, err
}

func (c *sqlCapture) freeze(ctx context.Context, stream sqlRowStream) (err error) {
	c.file, err = newSQLStageFile("query.rows")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			c.dispose()
		}
	}()
	w := &captureWriter{Writer: bufio.NewWriterSize(c.file, 64<<10)}
	enc := json.NewEncoder(w)
	pageRows, pageBytes := 0, 0
	err = stream(func(cols []string) error { c.columns = cols; return nil }, func(row sqlResultRow) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if c.count >= formats.ExcelRows-1 {
			return fmt.Errorf("frozen query exceeds %d rows; narrow the query", formats.ExcelRows-1)
		}
		size := sqlRowBytes(row)
		if size > sqlResultBytes {
			return errors.New("query row exceeds page memory budget")
		}
		if pageRows == 0 || pageRows == sheetsql.PageSize || size > sqlResultBytes-pageBytes {
			c.pages = append(c.pages, capturePage{row: c.count, offset: w.size})
			pageRows, pageBytes = 0, 0
		}
		pageRows++
		pageBytes += size
		if err := enc.Encode(row); err != nil {
			return err
		}
		c.count++
		return nil
	})
	if err != nil {
		return err
	}
	c.bytes = w.size
	return w.Flush()
}

func (c *sqlCapture) visit(ctx context.Context, start capturePage, end int, emit func(sqlResultRow) error) error {
	var dec *json.Decoder
	if c.file != nil {
		dec = json.NewDecoder(io.NewSectionReader(c.file, start.offset, c.bytes-start.offset))
	}
	for i := start.row; i < end; i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		var row sqlResultRow
		if dec != nil {
			if err := dec.Decode(&row); err != nil {
				return err
			}
		} else {
			row = c.memory[i]
		}
		if err := emit(row); err != nil {
			return err
		}
	}
	return nil
}
func (c *sqlCapture) page(ctx context.Context, page int) (sheetSQLResult, error) {
	out := sheetSQLResult{sqlPage: sqlPage{Columns: c.columns, Rows: []sqlResultRow{}}, Snapshot: c.key, ExecutedAt: c.lineage.ExecutedAt, Command: "SELECT", Plan: &sqlExecutionPlan{Reads: []*sqlReadStep{}, Operators: []string{"database"}, CanExplain: c.canExplain, ElapsedMs: c.elapsedMs}}
	if page < 0 || page > sheetsql.MaxOffset/sheetsql.PageSize {
		return out, errors.New("invalid snapshot page")
	}
	start, end := capturePage{}, c.count
	if c.file == nil {
		// Only complete first pages are stored in memory.
		if page != 0 {
			start.row = end
		}
	} else if page >= len(c.pages) {
		start.row = end
	} else {
		start = c.pages[page]
		if page+1 < len(c.pages) {
			end = c.pages[page+1].row
		}
	}
	err := c.visit(ctx, start, end, func(row sqlResultRow) error {
		out.Rows = append(out.Rows, row)
		return nil
	})
	if err != nil {
		return out, err
	}
	out.More = end < c.count
	out.Plan.Returned = len(out.Rows)
	return out, nil
}
func (c *sqlCapture) dispose() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.file != nil {
		c.file.discard()
	}
}

type sqlCaptureStore struct {
	mu      sync.Mutex
	entries []*sqlCapture
	closed  bool
}

func (s *sqlCaptureStore) add(c *sqlCapture) string {
	c.key = rand.Text()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		c.dispose()
		return ""
	}
	var old *sqlCapture
	if len(s.entries) == formats.DatabaseQueryCaptures {
		old = s.entries[0]
		s.entries = s.entries[1:]
	}
	s.entries = append(s.entries, c)
	s.mu.Unlock()
	if old != nil {
		old.dispose()
	}
	return c.key
}
func (s *sqlCaptureStore) get(key string) *sqlCapture {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.entries {
		if c.key == key {
			c.mu.RLock()
			return c
		}
	}
	return nil
}
func (s *sqlCaptureStore) remove(key string) {
	s.mu.Lock()
	var removed *sqlCapture
	for i, entry := range s.entries {
		if entry.key == key {
			removed = entry
			s.entries = slices.Delete(s.entries, i, i+1)
			break
		}
	}
	s.mu.Unlock()
	if removed != nil {
		removed.dispose()
	}
}

func (s *sqlCaptureStore) close() {
	s.mu.Lock()
	s.closed = true
	entries := s.entries
	s.entries = nil
	s.mu.Unlock()
	for _, c := range entries {
		c.dispose()
	}
}

func (a *App) serveCapturedSQL(w http.ResponseWriter, r *http.Request, in databaseSQLRequest) {
	w.Header().Set("Cache-Control", "no-store")
	if in.Output == "release" {
		a.liveResults.remove(in.Snapshot)
		writeJSON(w, sheetSQLResult{Command: "SELECT", sqlPage: sqlPage{Columns: []string{}, Rows: []sqlResultRow{}}})
		return
	}
	c := a.liveResults.get(in.Snapshot)
	if c == nil {
		writeFailure(w, 409, errors.New("frozen query is no longer available; run the query again"))
		return
	}
	defer c.mu.RUnlock()
	if in.Output == "" {
		out, err := c.page(r.Context(), in.Page)
		if err != nil {
			writeFailure(w, 400, err)
			return
		}
		writeJSON(w, out)
		return
	}
	if in.Page != 0 || in.Output != "analysis" && !isSQLXLSX(in.Output) {
		writeFailure(w, 400, errors.New("invalid frozen result action"))
		return
	}
	if isSQLXLSX(in.Output) {
		a.serveSQLXLSX(w, r, in.Output, func(begin func([]string) error, emit func(sqlResultRow) error) error {
			if err := begin(c.columns); err != nil {
				return err
			}
			return c.visit(r.Context(), capturePage{}, c.count, emit)
		})
		return
	}
	expected := a.currentWorkbook()
	if sourceBookID(expected) != in.Book {
		writeFailure(w, 409, checkpoint.ErrConflict)
		return
	}
	if !analysis.NameValid(in.Name) {
		writeFailure(w, 400, errors.New("enter a name for the query result"))
		return
	}
	if c.count > analysis.MaxSheetRows || len(c.columns) > analysis.MaxSheetCols {
		writeFailure(w, 400, errors.New("result exceeds analysis worksheet dimensions"))
		return
	}
	out := sheetSQLResult{Command: "SELECT", lineage: &c.lineage, sqlPage: sqlPage{Columns: c.columns, Rows: make([]sqlResultRow, 0, c.count)}}
	budget := analysis.MaxWorkspaceBytes
	err := c.visit(r.Context(), capturePage{}, c.count, func(row sqlResultRow) error {
		budget -= sqlRowBytes(row)
		if budget < 0 {
			return errors.New("query exceeds workspace memory limit")
		}
		for _, v := range row.Values {
			if v != nil && !analysis.ValidCellText(*v) {
				return errors.New("SQL result cell exceeds worksheet limits")
			}
		}
		out.Rows = append(out.Rows, row)
		return nil
	})
	if err != nil {
		writeFailure(w, 400, err)
		return
	}
	if expected == nil {
		a.openLiveSQLResult(w, r, c.source, c.table, in.Name, c.read, out)
		return
	}
	a.useSQLResult(w, r, expected, sheetSQLRequest{Output: "analysis", Name: in.Name}, out)
}
