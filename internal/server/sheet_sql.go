package server

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"excellens/internal/analysis"
	"excellens/internal/buildinfo"
	"excellens/internal/checkpoint"
	"excellens/internal/editdoc"
	"excellens/internal/editfile"
	"excellens/internal/formats"
	"excellens/internal/sheetsql"
	"excellens/internal/taskmanager"
	"excellens/internal/workbook"
)

type sheetSQLRequest struct {
	Output   string       `json:"output,omitempty"`
	Name     string       `json:"name,omitempty"`
	SQL      string       `json:"sql"`
	Book     string       `json:"book"`
	Sheet    string       `json:"sheet"`
	Header   int          `json:"header"`
	Page     int          `json:"page"`
	Document *editdoc.Key `json:"document,omitempty"`
	Revision uint64       `json:"revision,string,omitempty"`
}
type sheetSQLResult struct {
	lineage     *analysis.SQLLineage
	Snapshot    string            `json:"snapshot,omitempty"`
	ExecutedAt  string            `json:"executedAt,omitempty"`
	ResultBook  string            `json:"resultBook,omitempty"`
	ResultSheet string            `json:"resultSheet,omitempty"`
	Plan        *sqlExecutionPlan `json:"plan,omitempty"`
	SourceID    string            `json:"sourceId,omitempty"`
	sqlPage
	Changes   []editdoc.Change   `json:"changes,omitempty"`
	Structure *editdoc.Structure `json:"structure,omitempty"`
	Notice    string             `json:"notice,omitempty"`
	Matched   int                `json:"matched,omitempty"`
	Command   string             `json:"command"`
}
type sqlSheet struct {
	affected                 bool
	generated                []editfile.GeneratedArea
	alias                    string
	aliasQuoted              bool
	plan                     *sqlExecutionPlan
	joinMeta                 *sqlJoinMeta
	bindColumn               func(sheetsql.Identifier) (int, error)
	stream                   sqlStream
	joinStream               func(context.Context, *sqlSheet, []int, []sqlTest, func(sqlInput) error) error
	unionPassThrough         func(context.Context, int, int, func(sqlResultRow) error) error
	orderInsensitive         bool
	begin                    func([]string) error
	strictOutput             bool
	sink                     func(sqlResultRow) error
	hideCoordinates          bool
	limitRows, limitBytes    int
	wb                       *workbook.Workbook
	idx                      *workbook.SheetIndex
	sheet                    string
	header, lastRow, lastCol int
	overlay                  map[int]map[int]sqlCell
	overlayRows              []int
	columns                  []int
	names                    map[string]int
	headers                  map[int]string
	textAmounts              bool
}

func (a *App) handleSheetSQL(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	var req sheetSQLRequest
	if !decodeDatabaseRequest(w, r, &req) {
		return
	}
	stmt, err := sheetsql.Parse(req.SQL)
	if err != nil {
		writeFailure(w, 400, err)
		return
	}
	ctx := r.Context()
	var unlock func()
	if isSQLXLSX(req.Output) {
		releaseExport, err := taskmanager.AcquireSlot(ctx, a.exportSem)
		if err != nil {
			writeFailure(w, 409, err)
			return
		}
		releaseCache := a.lockCacheRead()
		unlock = func() {
			releaseCache()
			releaseExport()
		}
		if err = ctx.Err(); err != nil {
			unlock()
			writeFailure(w, 409, err)
			return
		}
	} else {
		var err error
		unlock, err = a.lockQueryRead(ctx)
		if err != nil {
			writeFailure(w, 409, err)
			return
		}
	}
	defer unlock()
	wb := a.currentWorkbook()
	if wb == nil || req.Book != sourceBookID(wb) {
		writeFailure(w, 409, checkpoint.ErrConflict)
		return
	}
	release := a.pinWorkbooks(wb)
	defer release()
	if req.Revision != 0 && req.Document == nil {
		writeFailure(w, 409, checkpoint.ErrConflict)
		return
	}
	if !stmt.ReadOnly() && (req.Output != "" || req.Document == nil || wb.SourceInfo.Incomplete) {
		writeFailure(w, 409, errors.New("a complete editing copy is required"))
		return
	}
	if req.Output != "" && (stmt.Command != "SELECT" || req.Page != 0 || (req.Output != "analysis" && !isSQLXLSX(req.Output))) {
		writeFailure(w, 400, errors.New("invalid SQL result action"))
		return
	}
	started := time.Now()
	plan := &sqlExecutionPlan{Reads: []*sqlReadStep{}, Operators: []string{}}
	binder := sqlBinder{app: a, wb: wb, req: req, plan: plan}
	src, stmt, err := binder.bind(ctx, stmt)
	if err != nil {
		if errors.Is(err, checkpoint.ErrConflict) {
			writeFailure(w, 409, err)
		} else {
			writeFailure(w, 400, err)
		}
		return
	}
	if isSQLXLSX(req.Output) {
		if wb.SourceInfo.Incomplete {
			writeFailure(w, 409, errors.New("the workbook source is incomplete"))
			return
		}
		a.serveSQLXLSX(w, r, req.Output, func(begin func([]string) error, emit func(sqlResultRow) error) error {
			src.begin, src.sink, src.strictOutput = begin, emit, true
			src.limitBytes = int(formats.QuerySortMemoryBytes)
			if _, err := src.execute(ctx, stmt, 0); err != nil {
				return err
			}
			if a.currentWorkbook() != wb {
				return checkpoint.ErrConflict
			}
			return nil
		})
		return
	}
	if req.Output != "" {
		src.limitRows = analysis.MaxSheetRows
		src.limitBytes = analysis.MaxWorkspaceBytes
	}
	out, err := src.execute(ctx, stmt, req.Page)
	if err != nil {
		writeFailure(w, 400, err)
		return
	}
	if a.currentWorkbook() != wb {
		writeFailure(w, 409, checkpoint.ErrConflict)
		return
	}
	plan.Returned = len(out.Rows)
	plan.ElapsedMs = math.Round(float64(time.Since(started).Microseconds())/10.0) / 100.0
	out.Plan = plan
	if req.Output != "" {
		out.lineage = &analysis.SQLLineage{Engine: "worksheet", Version: buildinfo.Version, SQL: req.SQL, Book: req.Book, Fingerprint: wb.Fingerprint, Sources: binder.sources, Revision: req.Revision, ExecutedAt: started.UTC().Format(time.RFC3339Nano)}
		if req.Document != nil {
			out.lineage.Document = req.Document.ID
			out.lineage.Binding = req.Document.Binding
		}
		a.useSQLResult(w, r, wb, req, out)
		return
	}
	if wb.SourceInfo.Incomplete || wb.Format == "sqlite" {
		out.Notice = wb.SourceInfo.Notice
		if wb.SourceInfo.Incomplete && out.Notice == "" {
			out.Notice = responseLocale(w).Text("ui.sql.incomplete")
		}
		if wb.Format == "sqlite" {
			out.Notice = strings.TrimSpace(out.Notice + " " + responseLocale(w).Text("ui.sql.sqlite"))
		}
	}
	writeJSON(w, out)
}

func (a *App) loadSQLRevisionProjection(ctx context.Context, book string, document editdoc.Key, revision uint64) (*editGridProjection, error) {
	store, err := openEditDocuments()
	if err != nil {
		return nil, err
	}
	defer func() { _ = store.Close() }()
	doc, err := retryCheckpointBusy(ctx, func() (*editdoc.Document, error) { return editdoc.Load(ctx, store, document) })
	if err != nil {
		return nil, err
	}
	defer func() { _ = doc.Close() }()
	layout, err := editfile.ParseLayout(doc.Base.Layout, doc.Base.Source.Format)
	if err != nil {
		return nil, err
	}
	layout, err = a.edits.documentEditLayout(ctx, doc, layout, nil)
	if err != nil {
		return nil, err
	}
	return a.readEditGrid(ctx, doc, a.edits.withSourceCells(layout, doc), editRequest{Revision: revision, Book: book, Mode: "projection"}, nil)
}

func applySQLProjection(s *sqlSheet, proj *editGridProjection) error {
	s.overlay = map[int]map[int]sqlCell{}
	s.affected = proj.Affected[s.sheet]
	for _, area := range proj.Generated {
		if area.Start.Sheet == s.sheet {
			s.generated = append(s.generated, area)
		}
	}
	isSeparatedText := !formats.EditOOXML(s.wb.Format)
	add := func(ref string, c *workbook.CellData, calculated bool) error {
		if c == nil {
			return nil
		}
		col, row, err := workbook.ParseCellRef(ref)
		if err != nil {
			return err
		}
		if s.overlay[row] == nil {
			s.overlay[row] = map[int]sqlCell{}
			s.overlayRows = append(s.overlayRows, row)
		}
		value := sqlCellFromWorkbook(*c)
		if !calculated {
			value = s.projectSQLCell(row, col, value, c.HasFormula)
		}
		// Separated text files (CSV/TSV/TXT) cannot distinguish an empty field
		// from NULL once written back to disk; normalize empty inlineStr edits
		// so edit-session queries match unmodified and saved/reopened behavior.
		if isSeparatedText && !value.cacheMissing && value.raw == "" && value.typ == "inlineStr" {
			value.typ = ""
		}
		s.overlay[row][col] = value
		s.lastCol = max(s.lastCol, col)
		s.lastRow = max(s.lastRow, row)
		return nil
	}
	for ref, c := range proj.Cells[s.sheet] {
		if err := add(ref, c, false); err != nil {
			return err
		}
	}
	for ref, c := range proj.Calculated[s.sheet] {
		if err := add(ref, c, true); err != nil {
			return err
		}
	}
	sort.Ints(s.overlayRows)
	return nil
}

func (s *sqlSheet) projectSQLCell(row, col int, c sqlCell, hasFormula bool) sqlCell {
	pending := s.affected && hasFormula
	if !pending && len(s.generated) > 0 {
		for _, g := range s.generated {
			if row >= g.Start.Row && row <= g.EndRow && col >= g.Start.Col && col <= g.EndCol && (g.Pivot || row != g.Start.Row || col != g.Start.Col) {
				pending = true
				break
			}
		}
	}
	if pending {
		c.raw = ""
		c.cacheMissing = true
	}
	return c
}
func (s *sqlSheet) bindHeaders(ctx context.Context) error {
	s.headers = map[int]string{}
	s.names = map[string]int{}
	pos := s.idx.FindRowOffset(s.header)
	if pos < s.idx.RowCount() && s.idx.RowAt(pos).Number == s.header {
		rows, err := s.wb.ReadRowsContext(ctx, s.idx, pos, 1, 1, max(1, s.lastCol))
		if err != nil {
			return err
		}
		for _, r := range rows {
			for _, c := range r.Cells {
				s.headers[c.Col] = s.projectSQLCell(s.header, c.Col, sqlCellFromWorkbook(c), c.HasFormula).raw
			}
		}
	}
	for n, c := range s.overlay[s.header] {
		s.headers[n] = c.raw
	}
	for c := 1; c <= s.lastCol; c++ {
		name := s.headers[c]
		if name == "" {
			continue
		}
		key := strings.ToLower(name)
		if _, ok := s.names[key]; ok {
			s.names[key] = -1
		} else {
			s.names[key] = c
		}
	}
	return nil
}
func isPositionalColName(name string) bool {
	if len(name) <= 1 || (name[0] != 'C' && name[0] != 'c') {
		return false
	}
	n, err := strconv.Atoi(name[1:])
	return err == nil && n > 0 && strconv.Itoa(n) == name[1:]
}
func (s *sqlSheet) resolve(id sheetsql.Identifier) (int, error) {
	if id.Position > 0 && id.Position <= s.lastCol {
		return id.Position, nil
	}
	if s.bindColumn != nil {
		return s.bindColumn(id)
	}
	if id.Qualifier != "" && !(sheetsql.Identifier{Text: id.Qualifier, Quoted: id.QualifierQuoted}).Matches(s.alias) {
		return 0, fmt.Errorf("unknown table qualifier %q", id.Qualifier)
	}
	name := id.Text
	if id.Quoted {
		found := 0
		for col, header := range s.headers {
			if header == name {
				if found != 0 {
					return 0, fmt.Errorf("ambiguous field %q; use a column position such as C1", name)
				}
				found = col
			}
		}
		if found > 0 {
			return found, nil
		}
		return 0, fmt.Errorf("unknown field %q", name)
	}
	if strings.EqualFold(name, "_row") {
		return 0, nil
	}
	// C1, C2, ... are unambiguous source-column positions, including duplicate headers.
	if len(name) > 1 && (name[0] == 'C' || name[0] == 'c') {
		if n, err := strconv.Atoi(name[1:]); err == nil && n > 0 && n <= s.lastCol && strconv.Itoa(n) == name[1:] {
			return n, nil
		}
	}
	n, ok := s.names[strings.ToLower(name)]
	if !ok || n < 1 {
		return 0, fmt.Errorf("unknown or ambiguous field %q; use a column position such as C1", name)
	}
	return n, nil
}

func normalizePhysicalScanColumns(base []int, tests []sqlTest) []int {
	cols := make([]int, 0, len(base)+len(tests))
	cols = append(cols, base...)
	for _, t := range tests {
		if t.col > 0 {
			cols = append(cols, t.col)
		}
	}
	sort.Ints(cols)
	cols = slices.Compact(cols)
	if len(cols) > 0 && cols[0] == 0 {
		cols = cols[1:]
	}
	if len(cols) == 0 {
		cols = []int{1}
	}
	return cols
}

func (s *sqlSheet) scan(ctx context.Context, tests []sqlTest, skip int, visit func(sqlInput) error) error {
	if s.joinStream != nil {
		return s.joinStream(ctx, s, s.columns, tests, visit)
	}
	if s.stream != nil {
		if len(tests) == 0 {
			return s.stream(ctx, s.columns, nil, visit)
		}
		return s.stream(ctx, s.columns, tests, func(row sqlInput) error { return s.checkInput(row, tests, visit) })
	}
	scanCols := normalizePhysicalScanColumns(s.columns, tests)
	method := "scan"
	if skip > 0 {
		method = "index-page"
	}
	step := s.readStep(method, scanCols)
	rowBuf := newSQLRowBuf(s.lastCol)
	first, last, scoped := sqlRowBounds(s.header, s.lastRow, tests)
	if scoped {
		step.Access = "index-range"
		if first == last {
			step.Access = "index-row"
		}
	}
	if first > last {
		return nil
	}
	// Exact integer row bounds are already enforced by [first, last] via the row index.
	var evalTests []sqlTest
	for _, t := range tests {
		if t.col == 0 && isRowBoundOp(t) {
			continue
		}
		evalTests = append(evalTests, t)
	}
	extra := sort.SearchInts(s.overlayRows, first)
	overlayRows := s.overlayRows[:sort.SearchInts(s.overlayRows, last+1)]
	hasProject := s.affected || len(s.generated) > 0
	emit := func(r workbook.RowData) error {
		if step.Scanned&63 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		rowBuf.reset()
		denseLen := len(rowBuf.dense)
		curGen := rowBuf.curGen
		if !hasProject {
			for i := range r.Cells {
				c := &r.Cells[i]
				col := c.Col
				if col > 0 && col < denseLen {
					dst := &rowBuf.dense[col]
					dst.raw = c.Raw
					dst.typ = c.Type
					dst.sourceType = c.SourceType
					dst.cacheMissing = c.CacheMissing
					g := curGen
					if !c.CacheMissing && c.SourceType != "null" && (c.Raw != "" || (c.Type != "" && c.Type != "n")) {
						g |= 1
					}
					rowBuf.gen[col] = g
				} else {
					rowBuf.set(col, sqlCell{raw: c.Raw, typ: c.Type, sourceType: c.SourceType, cacheMissing: c.CacheMissing})
				}
			}
		} else {
			for i := range r.Cells {
				c := &r.Cells[i]
				sc := s.projectSQLCell(r.Number, c.Col, sqlCell{raw: c.Raw, typ: c.Type, sourceType: c.SourceType, cacheMissing: c.CacheMissing}, c.HasFormula)
				rowBuf.set(c.Col, sc)
			}
		}
		if s.overlay != nil {
			for col, c := range s.overlay[r.Number] {
				rowBuf.set(col, c)
			}
		}
		step.Scanned++
		if len(evalTests) == 0 {
			return visit(sqlInput{buf: rowBuf, row: r.Number})
		}
		return s.checkInput(sqlInput{buf: rowBuf, row: r.Number}, evalTests, visit)
	}
	// The caller can seek by index position before decoding an unfiltered source page.
	start := min(s.idx.FindRowOffset(first)+skip, s.idx.RowCount())
	end := s.idx.RowCount()
	if last < s.lastRow {
		end = s.idx.FindRowOffset(last + 1)
	}
	opts := workbook.RowReadOptions{OmitRef: true, Columns: scanCols}
	err := s.wb.VisitRowRangeWithOptionsContext(ctx, s.idx, start, end, opts, func(r workbook.RowData) error {
		for extra < len(overlayRows) && overlayRows[extra] < r.Number {
			n := overlayRows[extra]
			extra++
			if err := emit(workbook.RowData{Number: n}); err != nil {
				return err
			}
		}
		if extra < len(overlayRows) && overlayRows[extra] == r.Number {
			extra++
		}
		return emit(r)
	})
	if err != nil {
		return err
	}
	for _, n := range overlayRows[extra:] {
		if err := emit(workbook.RowData{Number: n}); err != nil {
			return err
		}
	}
	return nil
}
func (s *sqlSheet) execute(ctx context.Context, st sheetsql.Statement, page int) (sheetSQLResult, error) {
	out := sheetSQLResult{sqlPage: sqlPage{Columns: []string{}, Rows: []sqlResultRow{}}, Command: st.Command}
	off, n, err := st.Window(page)
	if s.limitRows > 0 || s.sink != nil {
		if page != 0 {
			return out, errors.New("result materialization starts from page zero")
		}
		off = st.Offset
		n = s.rowLimit() + 1
		if s.sink != nil {
			n = int(^uint(0)>>1) - off
		}
		if st.Limit >= 0 {
			n = min(n, st.Limit)
		}
	}
	if err != nil {
		return out, err
	}
	if st.Command == "DESCRIBE" {
		out.Columns = []string{"Column", "Name"}
		for col := off + 1; col <= min(s.lastCol, off+sheetsql.PageSize); col++ {
			id := "C" + strconv.Itoa(col)
			name := s.headers[col]
			out.Rows = append(out.Rows, sqlResultRow{Values: []*string{&id, &name}, Kinds: "tt"})
		}
		out.More = off+sheetsql.PageSize < s.lastCol
		return out, nil
	}
	var tests []sqlTest
	for _, w := range st.Where {
		c, e := s.resolve(w.Field)
		if e != nil {
			return out, e
		}
		t, e := compileSQLTest(c, w)
		if e != nil {
			return out, e
		}
		tests = append(tests, t)
	}
	if st.Command != "SELECT" {
		err = s.planEdit(ctx, st, tests, &out)
		return out, err
	}
	if len(st.Fields) == 1 && st.Fields[0].Wildcard() && st.Fields[0].Function == "" {
		if s.lastCol > sheetsql.MaxFields {
			return out, errors.New("use DESCRIBE sheet to list fields, then SELECT up to 128 columns")
		}
		st.Fields = nil
		for col := 1; col <= s.lastCol; col++ {
			id := "C" + strconv.Itoa(col)
			label := s.headers[col]
			if label == "" {
				label = id
			}
			st.Fields = append(st.Fields, sheetsql.Field{Identifier: sheetsql.Identifier{Text: id, Position: col}, Alias: label, ImplicitAlias: true})
		}
	}
	cols := make([]int, len(st.Fields))
	hasAgg := false
	for i, f := range st.Fields {
		cols[i] = -1
		if !f.Wildcard() {
			col, e := s.resolve(f.Identifier)
			if e != nil {
				return out, e
			}
			cols[i] = col
			s.columns = append(s.columns, col)
		}
		hasAgg = hasAgg || f.Function != ""
		out.Columns = append(out.Columns, f.Label())
	}
	if s.begin != nil {
		if err := s.begin(out.Columns); err != nil {
			return out, err
		}
	}
	agg := len(st.Groups) > 0 || hasAgg
	if len(st.Having) > 0 && !agg {
		return out, errors.New("HAVING requires GROUP BY or an aggregate")
	}
	if agg {
		err = s.aggregateSQL(ctx, st, cols, tests, off, n, &out)
	} else {
		err = s.selectSQL(ctx, st, cols, tests, off, n, &out)
	}
	return out, err
}
func (s *sqlSheet) scanColumns() {
	sort.Ints(s.columns)
	s.columns = slices.Compact(s.columns)
	if len(s.columns) > 0 && s.columns[0] == 0 {
		s.columns = s.columns[1:]
	}
}
