package server

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"net/http"
	"os"
	"slices"
	"sync"
	"time"

	"excellens/internal/analysis"
	"excellens/internal/checkpoint"
	"excellens/internal/formats"
	"excellens/internal/i18n"
	"excellens/internal/localstore"
	"excellens/internal/onlinedb"
	"excellens/internal/sheetsql"
	"excellens/internal/taskmanager"
	"excellens/internal/workbook"
)

const (
	sqlCaptureMagic = "ELCAP001"
	captureSlabRows = 64
	// Stop between rows at this target. One legal row may cross it.
	captureSlabMaxBytes = sqlResultBytes / 2
)

// A complete first page stays in memory. An explicit full capture uses private,
// recoverable staging and one offset per page. Replays never open a connection.
type sqlCapture struct {
	mu          sync.RWMutex
	key         string
	table       onlinedb.TableRef
	source      onlinedb.Source
	read        onlinedb.ReadDefinition
	lineage     analysis.SQLLineage
	columns     []string
	memory      []sqlResultRow
	file        *sqlStageFile
	budget      *taskmanager.ByteBudget
	fileLimit   int64
	checkSpace  func(string, uint64) error
	reservation *taskmanager.ByteReservation
	pages       []capturePage
	count       int
	bytes       int64
	canExplain  bool
	elapsedMs   float64
}

// Both coordinates refer to the first record of a frozen page; crc holds the
// in-memory Castagnoli CRC32C of that page's exact on-disk byte span so silent
// value corruption or tampering is caught without re-hashing the whole file.
type capturePage struct {
	row    int
	offset int64
	crc    uint32
}

func (c *sqlCapture) firstPage() capturePage {
	if len(c.pages) > 0 {
		return c.pages[0]
	}
	return capturePage{}
}

func appendCaptureRow(buf []byte, row sqlResultRow) []byte {
	buf = buf[:0]
	buf = binary.AppendUvarint(buf, uint64(max(0, row.Number)))
	buf = binary.AppendUvarint(buf, uint64(len(row.Kinds)))
	buf = append(buf, row.Kinds...)
	buf = binary.AppendUvarint(buf, uint64(len(row.Uncached)))
	for _, idx := range row.Uncached {
		buf = binary.AppendUvarint(buf, uint64(max(0, idx)))
	}
	buf = binary.AppendUvarint(buf, uint64(len(row.Values)))
	for _, v := range row.Values {
		if v == nil {
			buf = append(buf, 0)
		} else {
			buf = binary.AppendUvarint(buf, uint64(len(*v))+1)
			buf = append(buf, *v...)
		}
	}
	return buf
}

func (c *sqlCapture) freeze(ctx context.Context, stream sqlRowStream) (err error) {
	checkSpace := c.checkSpace
	if checkSpace == nil {
		checkSpace = localstore.CheckAvailableSpace
	}
	root := workbook.DatabaseSnapshotRoot()
	if err = os.MkdirAll(root, 0700); err != nil {
		return err
	}
	if err = checkSpace(root, uint64(formats.SQLStageMinFreeBytes)); err != nil {
		return err
	}
	c.file, err = newSQLStageFile("query.rows")
	if err != nil {
		return err
	}
	c.reservation = c.budget.NewReservation()
	committed := false
	defer func() {
		if !committed {
			c.dispose()
		}
	}()

	fileLimit := c.fileLimit
	if fileLimit <= 0 {
		fileLimit = formats.DatabaseQueryCaptureBytes
	}
	budgetLimit := formats.SQLCaptureStageBytes
	if c.budget != nil {
		budgetLimit = c.budget.Limit()
	}
	fileLimitErr := i18n.Error("service.databaseQuery.frozenExceedsSizeLimit", i18n.Args{"limit": formatByteLimit(fileLimit)})
	budgetFullErr := i18n.Error("service.databaseQuery.captureStageBudgetExceeded", i18n.Args{"limit": formatByteLimit(budgetLimit)})
	rowLimitErr := i18n.Error("service.databaseQuery.rowExceedsPageBudget", i18n.Args{"limit": formatByteLimit(sqlResultBytes)})

	stageWriter := &sqlStageWriter{
		file:           c.file,
		dir:            c.file.dir,
		fileLimit:      fileLimit,
		fileLimitErr:   fileLimitErr,
		reservation:    c.reservation,
		budgetFullErr:  budgetFullErr,
		minFree:        uint64(formats.SQLStageMinFreeBytes),
		checkSpace:     checkSpace,
		lastSpaceCheck: time.Now(),
		nextSpaceBytes: sqlStageSpaceCheckBytes,
	}
	bufWriter := bufio.NewWriterSize(stageWriter, 64<<10)

	if int64(len(sqlCaptureMagic)) > fileLimit {
		return fileLimitErr
	}
	if _, err = bufWriter.WriteString(sqlCaptureMagic); err != nil {
		return err
	}
	logicalOffset := int64(len(sqlCaptureMagic))
	recBuf := make([]byte, 0, 4096)
	pageRows, pageBytes := 0, 0
	began := false

	err = stream(func(cols []string) error {
		if len(cols) > formats.ExcelColumns {
			return errors.New("inconsistent SQL result schema")
		}
		c.columns = cols
		began = true
		return nil
	}, func(row sqlResultRow) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !began {
			return errors.New("query did not return column definitions")
		}
		if err := validateCaptureRow(row, len(c.columns)); err != nil {
			return err
		}
		if c.count >= formats.ExcelRows-1 {
			return fmt.Errorf("frozen query exceeds %d rows; narrow the query", formats.ExcelRows-1)
		}
		size := sqlRowBytes(row)
		if size > sqlResultBytes {
			return rowLimitErr
		}
		if pageRows == 0 || pageRows == sheetsql.PageSize || size > sqlResultBytes-pageBytes {
			c.pages = append(c.pages, capturePage{row: c.count, offset: logicalOffset})
			pageRows, pageBytes = 0, 0
		}
		pageRows++
		pageBytes += size
		recBuf = appendCaptureRow(recBuf, row)
		if int64(len(recBuf)) > fileLimit-logicalOffset {
			return fileLimitErr
		}
		if _, err := bufWriter.Write(recBuf); err != nil {
			return err
		}
		page := &c.pages[len(c.pages)-1]
		page.crc = crc32.Update(page.crc, captureCRC32CTable, recBuf)
		logicalOffset += int64(len(recBuf))
		c.count++
		return nil
	})
	if err != nil {
		return err
	}
	if err = bufWriter.Flush(); err != nil {
		return err
	}
	c.bytes = logicalOffset
	committed = true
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
	if n := end - start.row; n > 0 && n <= sheetsql.PageSize {
		out.Rows = make([]sqlResultRow, 0, n)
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
	if c.reservation != nil {
		c.reservation.Release()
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
	// Acquire export concurrency before taking c.mu.RLock() so capture disposal
	// never waits on a goroutine blocked in exportSem.
	if isSQLXLSX(in.Output) && in.Page == 0 {
		releaseExport, err := taskmanager.AcquireSlot(r.Context(), a.exportSem)
		if err != nil {
			writeFailure(w, 409, err)
			return
		}
		defer releaseExport()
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
		a.serveSQLXLSXRaw(w, r, in.Output, func(begin func([]string) error, emit func(values []string, kinds string, uncached []int) error) error {
			if err := begin(c.columns); err != nil {
				return err
			}
			return c.visitRaw(r.Context(), c.firstPage(), c.count, emit)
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
	err := c.visit(r.Context(), c.firstPage(), c.count, func(row sqlResultRow) error {
		budget -= sqlRowBytes(row)
		if budget < 0 {
			return i18n.Error("service.databaseQuery.workspaceMemoryBudgetExceeded", i18n.Args{"limit": formatByteLimit(analysis.MaxWorkspaceBytes)})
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
