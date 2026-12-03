package server

import (
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"excellens/internal/checkpoint"
	"excellens/internal/editdoc"
	"excellens/internal/onlinedb"
	"excellens/internal/workbook"
)

const (
	sqlSchemaMaxColumns = 512
	sqlSchemaSampleRows = 16
	sqlSchemaScanLimit  = 64
)

type sheetSQLSchemaRequest struct {
	Book     string       `json:"book"`
	Sheet    string       `json:"sheet"`
	Header   int          `json:"header"`
	Document *editdoc.Key `json:"document,omitempty"`
	Revision uint64       `json:"revision,string,omitempty"`
}

type sqlSchemaColumn struct {
	Position  int    `json:"position"`
	Code      string `json:"code"`
	Name      string `json:"name"`
	Duplicate bool   `json:"duplicate,omitempty"`
	Type      string `json:"type,omitempty"`
}

type sqlSchemaSheet struct {
	Name    string `json:"name"`
	Rows    int    `json:"rows,omitempty"`
	Columns int    `json:"columns,omitempty"`
	Indexed bool   `json:"indexed,omitempty"`
}

type sqlSchemaResponse struct {
	Sheet        string            `json:"sheet"`
	Header       int               `json:"header"`
	TotalRows    int               `json:"totalRows"`
	TotalColumns int               `json:"totalColumns"`
	Truncated    bool              `json:"truncated,omitempty"`
	Sheets       []sqlSchemaSheet  `json:"sheets"`
	Columns      []sqlSchemaColumn `json:"columns"`
}

const (
	sqlTypeBitNumber uint8 = 1 << iota
	sqlTypeBitText
	sqlTypeBitBool
	sqlTypeBitDate
)

func sqlSchemaInferredType(mask uint8) string {
	switch mask {
	case 0:
		return ""
	case sqlTypeBitNumber:
		return "number"
	case sqlTypeBitText:
		return "text"
	case sqlTypeBitBool:
		return "boolean"
	case sqlTypeBitDate:
		return "date"
	default:
		return "mixed"
	}
}

func (a *App) handleSheetSQLSchema(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	var req sheetSQLSchemaRequest
	if !decodeDatabaseRequest(w, r, &req) {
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
	if req.Revision != 0 && req.Document == nil {
		writeFailure(w, 409, checkpoint.ErrConflict)
		return
	}
	var meta workbook.SheetMeta
	if req.Sheet == "" {
		if len(wb.Sheets) == 0 {
			writeFailure(w, 400, errors.New("unknown worksheet"))
			return
		}
		meta = wb.Sheets[0]
	} else {
		var ok bool
		meta, ok = wb.FindSheet(req.Sheet)
		if !ok {
			writeFailure(w, 400, errors.New("unknown worksheet"))
			return
		}
	}
	idx, err := wb.BuildIndex(meta, nil, ctx.Done())
	if err != nil {
		writeFailure(w, 400, err)
		return
	}
	header := req.Header
	if header == 0 {
		header = 1
	}
	if header < 1 {
		writeFailure(w, 400, errors.New("invalid header row"))
		return
	}
	s := &sqlSheet{
		wb:          wb,
		idx:         idx,
		sheet:       meta.Name,
		header:      header,
		lastRow:     idx.MaxRow,
		lastCol:     idx.MaxCol,
		textAmounts: workbookTextAmounts(wb),
	}
	if req.Document != nil {
		proj, err := a.loadSQLRevisionProjection(ctx, req.Book, *req.Document, req.Revision)
		if err != nil {
			if errors.Is(err, checkpoint.ErrConflict) {
				writeFailure(w, 409, err)
			} else {
				writeFailure(w, 400, err)
			}
			return
		}
		if err := applySQLProjection(s, proj); err != nil {
			writeFailure(w, 400, err)
			return
		}
	}
	if header > max(1, s.lastRow) {
		writeFailure(w, 400, errors.New("invalid header row"))
		return
	}
	if err := s.bindHeaders(ctx); err != nil {
		writeFailure(w, 400, err)
		return
	}

	colCount := min(s.lastCol, sqlSchemaMaxColumns)
	truncated := s.lastCol > sqlSchemaMaxColumns
	typeMask := make([]uint8, colCount+1)

	if colCount > 0 && s.lastRow > header {
		hasProject := s.affected || len(s.generated) > 0
		rowBuf := newSQLRowBuf(colCount)
		classify := func(c *sqlCell) uint8 {
			present := !c.cacheMissing && c.sourceType != "null" && (c.raw != "" || (c.typ != "" && c.typ != "n"))
			if !present {
				return 0
			}
			switch c.typ {
			case "b":
				return sqlTypeBitBool
			case "d":
				return sqlTypeBitDate
			}
			if _, ok := sqlCellExactPtr(s.textAmounts, c); ok {
				return sqlTypeBitNumber
			}
			return sqlTypeBitText
		}
		sampled := 0
		var cellScratch sqlCell
		sampleRow := func(r workbook.RowData) {
			rowBuf.reset()
			for _, c := range r.Cells {
				if c.Col < 1 || c.Col > colCount {
					continue
				}
				sc := sqlCellFromWorkbook(c)
				if hasProject {
					sc = s.projectSQLCell(r.Number, c.Col, sc, c.HasFormula)
				}
				rowBuf.set(c.Col, sc)
			}
			if s.overlay != nil {
				for col, c := range s.overlay[r.Number] {
					if col >= 1 && col <= colCount {
						rowBuf.set(col, c)
					}
				}
			}
			nonEmpty := false
			for col := 1; col <= colCount; col++ {
				if c, ok := rowBuf.getPtr(col, &cellScratch); ok {
					if bit := classify(c); bit != 0 {
						typeMask[col] |= bit
						nonEmpty = true
					}
				}
			}
			if nonEmpty {
				sampled++
			}
		}

		first := header + 1
		start := idx.FindRowOffset(first)
		extra := sort.SearchInts(s.overlayRows, first)
		scanned := 0
		for pos := start; pos < idx.RowCount() && sampled < sqlSchemaSampleRows && scanned < sqlSchemaScanLimit; {
			chunk := min(sqlSchemaSampleRows, idx.RowCount()-pos, sqlSchemaScanLimit-scanned)
			rows, readErr := wb.ReadRowsContext(ctx, idx, pos, chunk, 1, colCount)
			if readErr != nil {
				writeFailure(w, 400, readErr)
				return
			}
			for _, r := range rows {
				for extra < len(s.overlayRows) && s.overlayRows[extra] < r.Number && sampled < sqlSchemaSampleRows && scanned < sqlSchemaScanLimit {
					n := s.overlayRows[extra]
					extra++
					scanned++
					sampleRow(workbook.RowData{Number: n})
				}
				if extra < len(s.overlayRows) && s.overlayRows[extra] == r.Number {
					extra++
				}
				if sampled >= sqlSchemaSampleRows || scanned >= sqlSchemaScanLimit {
					break
				}
				scanned++
				sampleRow(r)
			}
			pos += len(rows)
			if len(rows) == 0 {
				break
			}
		}
		for ; extra < len(s.overlayRows) && sampled < sqlSchemaSampleRows && scanned < sqlSchemaScanLimit; extra++ {
			scanned++
			sampleRow(workbook.RowData{Number: s.overlayRows[extra]})
		}
	}

	if a.currentWorkbook() != wb {
		writeFailure(w, 409, checkpoint.ErrConflict)
		return
	}

	sheets := make([]sqlSchemaSheet, 0, len(wb.Sheets))
	for _, m := range wb.Sheets {
		item := sqlSchemaSheet{Name: m.Name}
		if cached := wb.GetCachedIndex(m.Path); cached != nil {
			item.Indexed = true
			item.Rows = cached.MaxRow
			item.Columns = cached.MaxCol
		}
		if m.Path == meta.Path {
			item.Indexed = true
			item.Rows = s.lastRow
			item.Columns = s.lastCol
		}
		sheets = append(sheets, item)
	}
	columns := make([]sqlSchemaColumn, 0, colCount)
	for col := 1; col <= colCount; col++ {
		name := s.headers[col]
		dup := name != "" && s.names[strings.ToLower(name)] == -1
		columns = append(columns, sqlSchemaColumn{
			Position:  col,
			Code:      "C" + strconv.Itoa(col),
			Name:      name,
			Duplicate: dup,
			Type:      sqlSchemaInferredType(typeMask[col]),
		})
	}
	writeJSON(w, sqlSchemaResponse{
		Sheet:        meta.Name,
		Header:       header,
		TotalRows:    max(0, s.lastRow-header),
		TotalColumns: s.lastCol,
		Truncated:    truncated,
		Sheets:       sheets,
		Columns:      columns,
	})
}

func formatOnlineSQLTableName(ref onlinedb.TableRef) string {
	if ref.Schema != "" {
		return ref.Schema + "." + ref.Name
	}
	return ref.Name
}

func buildOnlineSQLSchemaResponse(table onlinedb.TableRef, selected []onlinedb.TableRef, def onlinedb.ReadDefinition) sqlSchemaResponse {
	sheets := make([]sqlSchemaSheet, 0, len(selected))
	for _, ref := range selected {
		sheets = append(sheets, sqlSchemaSheet{Name: formatOnlineSQLTableName(ref)})
	}
	nameCounts := make(map[string]int, len(def.Columns))
	for _, c := range def.Columns {
		if c.Name != "" {
			nameCounts[strings.ToLower(c.Name)]++
		}
	}
	colCount := min(len(def.Columns), sqlSchemaMaxColumns)
	columns := make([]sqlSchemaColumn, 0, colCount)
	for i := 0; i < colCount; i++ {
		c := def.Columns[i]
		dup := c.Name != "" && nameCounts[strings.ToLower(c.Name)] > 1
		columns = append(columns, sqlSchemaColumn{
			Position:  i + 1,
			Code:      "C" + strconv.Itoa(i+1),
			Name:      c.Name,
			Duplicate: dup,
			Type:      c.Type,
		})
	}
	return sqlSchemaResponse{
		Sheet:        formatOnlineSQLTableName(table),
		Header:       1,
		TotalRows:    0,
		TotalColumns: len(def.Columns),
		Truncated:    len(def.Columns) > sqlSchemaMaxColumns,
		Sheets:       sheets,
		Columns:      columns,
	}
}
