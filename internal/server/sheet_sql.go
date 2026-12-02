package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"

	"excellens/internal/analysis"
	"excellens/internal/checkpoint"
	"excellens/internal/editdoc"
	"excellens/internal/editfile"
	"excellens/internal/sheetsql"
	"excellens/internal/workbook"
)

type sheetSQLRequest struct {
	SQL      string       `json:"sql"`
	Book     string       `json:"book"`
	Sheet    string       `json:"sheet"`
	Header   int          `json:"header"`
	Page     int          `json:"page"`
	Document *editdoc.Key `json:"document,omitempty"`
	Revision uint64       `json:"revision,string,omitempty"`
}
type sheetSQLResult struct {
	sqlPage
	Changes   []editdoc.Change   `json:"changes,omitempty"`
	Structure *editdoc.Structure `json:"structure,omitempty"`
	Notice    string             `json:"notice,omitempty"`
	Matched   int                `json:"matched,omitempty"`
	Command   string             `json:"command"`
}
type sqlSheet struct {
	wb                       *workbook.Workbook
	idx                      *workbook.SheetIndex
	sheet                    string
	header, lastRow, lastCol int
	overlay                  map[int]map[int]workbook.CellData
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
	unlock, err := a.lockQueryRead(ctx)
	if err != nil {
		writeFailure(w, 409, err)
		return
	}
	defer unlock()
	wb := a.currentWorkbook()
	if wb == nil || req.Book != sourceBookID(wb) {
		writeFailure(w, 409, checkpoint.ErrConflict)
		return
	}
	release := a.pinWorkbooks(wb)
	defer release()
	meta, ok := wb.FindSheet(req.Sheet)
	if !ok || !stmt.RefersTo(meta.Name) {
		writeFailure(w, 400, errors.New("FROM must name the current worksheet or sheet"))
		return
	}
	idx := wb.GetCachedIndex(meta.Path)
	if idx == nil {
		writeFailure(w, 409, errors.New("wait for the worksheet index"))
		return
	}
	src := sqlSheet{wb: wb, idx: idx, sheet: meta.Name, header: req.Header, lastRow: idx.MaxRow, lastCol: idx.MaxCol, textAmounts: workbookTextAmounts(wb)}
	if wb.SourceInfo.Incomplete && stmt.Command != "SELECT" && stmt.Command != "DESCRIBE" {
		writeFailure(w, 409, errors.New("the source is incomplete"))
		return
	}
	if src.header == 0 {
		src.header = 1
	}
	if src.header < 1 || src.header > max(1, idx.MaxRow) {
		writeFailure(w, 400, errors.New("invalid header row"))
		return
	}
	if req.Document != nil {
		if err := a.sqlRevision(ctx, &src, req); err != nil {
			editError(w, err)
			return
		}
	} else if stmt.Command != "SELECT" && stmt.Command != "DESCRIBE" {
		writeFailure(w, 409, errors.New("open an editing copy before changing rows"))
		return
	}
	if err = src.bindHeaders(ctx); err != nil {
		writeFailure(w, 400, err)
		return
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

func (a *App) sqlRevision(ctx context.Context, s *sqlSheet, req sheetSQLRequest) error {
	store, err := openEditDocuments()
	if err != nil {
		return err
	}
	defer store.Close()
	doc, err := retryCheckpointBusy(ctx, func() (*editdoc.Document, error) { return editdoc.Load(ctx, store, *req.Document) })
	if err != nil {
		return err
	}
	defer doc.Close()
	layout, err := editfile.ParseLayout(doc.Base.Layout, doc.Base.Source.Format)
	if err != nil {
		return err
	}
	layout, err = a.edits.documentEditLayout(ctx, doc, layout, nil)
	if err != nil {
		return err
	}
	proj, err := a.readEditGrid(ctx, doc, a.edits.withSourceCells(layout, doc), editRequest{Revision: req.Revision, Book: req.Book}, func(addr editdoc.Address) bool { return addr.Sheet == s.sheet })
	if err != nil {
		return err
	}
	s.overlay = map[int]map[int]workbook.CellData{}
	for ref, c := range proj.Cells[s.sheet] {
		if c == nil {
			continue
		}
		col, row, err := workbook.ParseCellRef(ref)
		if err != nil {
			return err
		}
		if s.overlay[row] == nil {
			s.overlay[row] = map[int]workbook.CellData{}
			s.overlayRows = append(s.overlayRows, row)
		}
		s.overlay[row][col] = *c
		s.lastCol = max(s.lastCol, col)
		s.lastRow = max(s.lastRow, row)
	}
	sort.Ints(s.overlayRows)
	return nil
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
				s.headers[c.Col] = c.Raw
			}
		}
	}
	for n, c := range s.overlay[s.header] {
		s.headers[n] = c.Raw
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
func (s *sqlSheet) resolve(id sheetsql.Identifier) (int, error) {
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

type sqlTest struct {
	col int
	op  string
	v   sheetsql.Literal
	n   analysis.ExactNum
}
type sqlInput struct {
	cells map[int]workbook.CellData
	row   int
}

func (v sqlInput) cell(col int) (workbook.CellData, bool) {
	if col == 0 {
		x := strconv.Itoa(v.row)
		return workbook.CellData{Type: "n", Raw: x, Display: x}, true
	}
	c, ok := v.cells[col]
	return c, ok && !c.CacheMissing && c.SourceType != "null" && (c.Raw != "" || c.Type != "")
}
func (s *sqlSheet) matches(row sqlInput, tests []sqlTest) bool {
	for _, t := range tests {
		c, ok := row.cell(t.col)
		if t.op == "IS NULL" || t.op == "IS NOT NULL" {
			if (t.op == "IS NULL") == ok {
				return false
			}
			continue
		}
		if !ok {
			return false
		}
		var cmp int
		switch t.v.Kind {
		case "number":
			n, yes := sourceCellExact(s.textAmounts, c)
			if !yes {
				return false
			}
			cmp = n.Cmp(t.n)
		case "boolean":
			if c.Type != "b" {
				return false
			}
			v := c.Raw == "1" || strings.EqualFold(c.Raw, "true")
			cmp = strings.Compare(strconv.FormatBool(v), t.v.Text)
		default:
			if c.Type == "n" || c.Type == "b" {
				return false
			}
			cmp = strings.Compare(c.Raw, t.v.Text)
		}
		switch t.op {
		case "=":
			if cmp != 0 {
				return false
			}
		case "!=", "<>":
			if cmp == 0 {
				return false
			}
		case "<":
			if cmp >= 0 {
				return false
			}
		case "<=":
			if cmp > 0 {
				return false
			}
		case ">":
			if cmp <= 0 {
				return false
			}
		case ">=":
			if cmp < 0 {
				return false
			}
		}
	}
	return true
}
func (s *sqlSheet) scan(ctx context.Context, tests []sqlTest, skip int, visit func(sqlInput) error) error {
	cells := make(map[int]workbook.CellData, len(s.columns))
	extra := sort.SearchInts(s.overlayRows, s.header+1)
	emit := func(r workbook.RowData) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		clear(cells)
		for _, c := range r.Cells {
			cells[c.Col] = c
		}
		for col, c := range s.overlay[r.Number] {
			cells[col] = c
		}
		for _, t := range tests {
			if s.wb.Format == "sqlite" && ambiguousSQLitePlaceholder(cells[t.col].Raw) {
				return errors.New("SQLite retained an ambiguous NULL/BLOB marker in the filter column")
			}
			if cells[t.col].CacheMissing {
				return fmt.Errorf("formula at %s%d has no saved value for WHERE", workbook.ColumnName(t.col), r.Number)
			}
		}
		input := sqlInput{cells, r.Number}
		if s.matches(input, tests) {
			return visit(input)
		}
		return nil
	}
	// The caller can seek by index position before decoding an unfiltered source page.
	start, end := min(s.idx.FindRowOffset(s.header+1)+skip, s.idx.RowCount()), s.idx.RowCount()
	opts := workbook.RowReadOptions{OmitRef: true, Columns: s.columns}
	// Source row numbers are indexed even for sparse sheets.
	for _, t := range tests {
		if t.col == 0 && t.op == "=" && t.v.Kind == "number" {
			n, e := strconv.Atoi(t.v.Text)
			if e == nil {
				if n <= s.header || n > s.lastRow {
					return nil
				}
				start = s.idx.FindRowOffset(n)
				end = start
				if start < s.idx.RowCount() && s.idx.RowAt(start).Number == n {
					end++
				}
				if end == start && s.overlay[n] != nil {
					return emit(workbook.RowData{Number: n})
				}
				return s.wb.VisitRowRangeWithOptionsContext(ctx, s.idx, start, end, opts, emit)
			}
		}
	}
	err := s.wb.VisitRowRangeWithOptionsContext(ctx, s.idx, start, end, opts, func(r workbook.RowData) error {
		for extra < len(s.overlayRows) && s.overlayRows[extra] < r.Number {
			n := s.overlayRows[extra]
			extra++
			if err := emit(workbook.RowData{Number: n}); err != nil {
				return err
			}
		}
		if extra < len(s.overlayRows) && s.overlayRows[extra] == r.Number {
			extra++
		}
		return emit(r)
	})
	if err != nil {
		return err
	}
	for _, n := range s.overlayRows[extra:] {
		if err := emit(workbook.RowData{Number: n}); err != nil {
			return err
		}
	}
	return nil
}
func (s *sqlSheet) execute(ctx context.Context, st sheetsql.Statement, page int) (sheetSQLResult, error) {
	out := sheetSQLResult{sqlPage: sqlPage{Columns: []string{}, Rows: []sqlResultRow{}}, Command: st.Command}
	off, n, err := st.Window(page)
	if err != nil {
		return out, err
	}
	if st.Command == "DESCRIBE" {
		out.Columns = []string{"Column", "Name"}
		for col := off + 1; col <= min(s.lastCol, off+sheetsql.PageSize); col++ {
			id := "C" + strconv.Itoa(col)
			name := s.headers[col]
			out.Rows = append(out.Rows, sqlResultRow{Values: []*string{&id, &name}})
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
		s.columns = append(s.columns, c)
		t := sqlTest{col: c, op: w.Op, v: w.Value}
		if w.Value.Kind == "number" {
			v, ok := analysis.ParseExactNum(w.Value.Text, false)
			if !ok {
				return out, errors.New("invalid numeric literal")
			}
			t.n = v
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
			st.Fields = append(st.Fields, sheetsql.Field{Identifier: sheetsql.Identifier{Text: id}, Alias: label})
		}
	}
	cols := make([]int, len(st.Fields))
	agg := len(st.Groups) > 0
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
		agg = agg || f.Function != ""
		out.Columns = append(out.Columns, f.Label())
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
	if len(s.columns) == 0 {
		s.columns = []int{1}
	}
}
