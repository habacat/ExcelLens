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
	"os"
	"path/filepath"
	"slices"
	"sync"

	"excellens/internal/analysis"
	"excellens/internal/checkpoint"
	"excellens/internal/formats"
	"excellens/internal/localstore"
	"excellens/internal/onlinedb"
	"excellens/internal/sheetsql"
	"excellens/internal/workbook"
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
	file       *os.File
	cleanup    func() error
	offsets    []int64
	count      int
	bytes      int64
	canExplain bool
	elapsedMs  float64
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
	root := workbook.DatabaseSnapshotRoot()
	if err = os.MkdirAll(root, 0700); err != nil {
		return err
	}
	dir, cleanup, err := localstore.NewSnapshotStage(root)
	if err != nil {
		return err
	}
	c.cleanup = cleanup
	defer func() {
		if err != nil {
			c.dispose()
		}
	}()
	c.file, err = os.OpenFile(filepath.Join(dir, "query.rows"), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	w := &captureWriter{Writer: bufio.NewWriterSize(c.file, 64<<10)}
	enc := json.NewEncoder(w)
	err = stream(func(cols []string) error { c.columns = cols; return nil }, func(row sqlResultRow) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if c.count >= formats.ExcelRows-1 {
			return fmt.Errorf("frozen query exceeds %d rows; narrow the query", formats.ExcelRows-1)
		}
		if sqlRowBytes(row) > sqlResultBytes {
			return errors.New("query row exceeds page memory budget")
		}
		if c.count%sheetsql.PageSize == 0 {
			c.offsets = append(c.offsets, w.size)
		}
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

func (c *sqlCapture) visit(ctx context.Context, page, limit int, emit func(sqlResultRow) error) error {
	if page < 0 || page > sheetsql.MaxOffset/sheetsql.PageSize {
		return errors.New("invalid snapshot page")
	}
	start := page * sheetsql.PageSize
	if start >= c.count {
		return nil
	}
	end := min(start+limit, c.count)
	var dec *json.Decoder
	if c.file != nil {
		off := c.offsets[page]
		dec = json.NewDecoder(io.NewSectionReader(c.file, off, c.bytes-off))
	}
	for i := start; i < end; i++ {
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
	budget := sqlResultBytes
	err := c.visit(ctx, page, sheetsql.PageSize, func(row sqlResultRow) error {
		budget -= sqlRowBytes(row)
		if budget < 0 {
			return errors.New("query page exceeds memory budget; narrow the projection")
		}
		out.Rows = append(out.Rows, row)
		return nil
	})
	if err != nil {
		return out, err
	}
	out.More = (page+1)*sheetsql.PageSize < c.count
	out.Plan.Returned = len(out.Rows)
	return out, nil
}
func (c *sqlCapture) dispose() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.file != nil {
		_ = c.file.Close()
	}
	if c.cleanup != nil {
		_ = c.cleanup()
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
	if in.Page != 0 || in.Output != "analysis" && in.Output != "xlsx" {
		writeFailure(w, 400, errors.New("invalid frozen result action"))
		return
	}
	if in.Output == "xlsx" {
		serveSQLXLSX(w, r, func(begin func([]string) error, emit func(sqlResultRow) error) error {
			if err := begin(c.columns); err != nil {
				return err
			}
			return c.visit(r.Context(), 0, c.count, emit)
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
	err := c.visit(r.Context(), 0, c.count, func(row sqlResultRow) error {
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
