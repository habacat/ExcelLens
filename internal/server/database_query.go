package server

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"excellens/internal/analysis"
	"excellens/internal/checkpoint"
	"excellens/internal/onlinedb"
	"excellens/internal/sheetsql"
)

const sqlResultBytes = 4 << 20

type sqlResultRow struct {
	kinds    string
	Number   int       `json:"number,omitempty"`
	Uncached []int     `json:"uncached,omitempty"`
	Values   []*string `json:"values"`
}
type sqlPage struct {
	Columns       []string       `json:"columns"`
	Rows          []sqlResultRow `json:"rows"`
	OrderRequired bool           `json:"orderRequired,omitempty"`
	More          bool           `json:"more"`
	Missing       int            `json:"missing,omitempty"`
}

func sanitizeLiveSQLValueKind(v onlinedb.Value, reuse bool) byte {
	kind := v.Kind
	if reuse && kind == onlinedb.Number {
		if _, ok := analysis.ParseResultNumber(v.Raw); !ok {
			kind = onlinedb.Text
		}
	}
	return kind
}

func (a *App) handleDatabaseQuery(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	var in struct {
		Connection onlinedb.Config     `json:"connection"`
		Output     string              `json:"output,omitempty"`
		Name       string              `json:"name,omitempty"`
		Book       string              `json:"book,omitempty"`
		Tables     []onlinedb.TableRef `json:"tables,omitempty"`
		Table      onlinedb.TableRef   `json:"table"`
		SQL        string              `json:"sql"`
		Page       int                 `json:"page"`
	}
	if !decodeDatabaseRequest(w, r, &in) || !takeDatabaseSlot(w) {
		return
	}
	defer func() { <-databaseSlots }()
	if in.Output == "schema" {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
		defer cancel()
		conn, err := onlinedb.Open(ctx, in.Connection)
		if err != nil {
			writeFailure(w, 400, err)
			return
		}
		defer func() { _ = conn.Close() }()
		selected := in.Tables
		if len(selected) == 0 {
			selected = []onlinedb.TableRef{in.Table}
		}
		def, err := conn.TableSchema(ctx, in.Table, selected)
		if err != nil {
			writeFailure(w, 400, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, buildOnlineSQLSchemaResponse(in.Table, selected, def))
		return
	}
	query, err := onlinedb.ParseSelectedQuery(in.Table, in.Tables, in.SQL)
	if err != nil {
		writeFailure(w, 400, err)
		return
	}
	expected := a.currentWorkbook()
	explain := in.Output == "plan"
	reuse := in.Output == "analysis" || in.Output == "xlsx"
	if in.Output != "" && (query.Command() != "SELECT" || !explain && (!reuse || in.Page != 0)) {
		writeFailure(w, 400, errors.New("invalid result action"))
		return
	}
	if in.Output == "analysis" && sourceBookID(expected) != in.Book {
		writeFailure(w, 409, checkpoint.ErrConflict)
		return
	}
	if in.Output == "analysis" && !analysis.NameValid(in.Name) {
		writeFailure(w, 400, errors.New("enter a name for the query result"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	conn, err := onlinedb.Open(ctx, in.Connection)
	if err != nil {
		writeFailure(w, 400, err)
		return
	}
	defer func() { _ = conn.Close() }()
	out := sqlPage{Columns: []string{}, Rows: []sqlResultRow{}}
	plan := &sqlExecutionPlan{Reads: []*sqlReadStep{}, Operators: []string{"database"}, CanExplain: query.Command() == "SELECT" && conn.CanExplain()}
	w.Header().Set("Cache-Control", "no-store")
	if explain {
		plan.Native, err = conn.ExplainTable(ctx, query, in.Page)
		if err != nil {
			writeFailure(w, 400, err)
			return
		}
		writeJSON(w, sheetSQLResult{sqlPage: out, Command: query.Command(), Plan: plan})
		return
	}
	budget := sqlResultBytes
	limit := sheetsql.PageSize
	if reuse {
		limit = analysis.MaxSheetRows
		budget = analysis.MaxWorkspaceBytes
	}
	var definition onlinedb.ReadDefinition
	begin := func(def onlinedb.ReadDefinition) error {
		definition = def
		if reuse && len(def.Columns) > analysis.MaxSheetCols {
			return fmt.Errorf("query result exceeds %d columns; narrow the projection", analysis.MaxSheetCols)
		}
		if len(def.Columns) > sheetsql.MaxFields {
			return errors.New("use DESCRIBE sheet to list fields, then SELECT up to 128 columns")
		}
		for _, c := range def.Columns {
			out.Columns = append(out.Columns, c.Name)
		}
		return nil
	}
	emit := func(values []onlinedb.Value) error {
		if len(out.Rows) == limit {
			out.More = true
			return nil
		}
		cells := make([]*string, len(values))
		var kinds strings.Builder
		for i, v := range values {
			if reuse && !analysis.ValidCellText(v.Raw) {
				return errors.New("SQL result cell exceeds worksheet limits")
			}
			kind := sanitizeLiveSQLValueKind(v, reuse)
			kinds.WriteByte(kind)
			budget -= len(v.Raw) + 32
			if budget < 0 {
				return errors.New("result exceeds the response memory budget; narrow the projection or filter")
			}
			if kind != onlinedb.Null {
				raw := v.Raw
				cells[i] = &raw
			}
		}
		out.Rows = append(out.Rows, sqlResultRow{Values: cells, kinds: kinds.String()})
		return nil
	}
	started := time.Now()
	if reuse {
		err = conn.QueryResult(ctx, query, limit, begin, emit)
	} else {
		err = conn.QueryTable(ctx, query, in.Page, begin, emit)
	}
	if err != nil {
		writeFailure(w, 400, err)
		return
	}
	plan.Returned = len(out.Rows)
	plan.ElapsedMs = math.Round(float64(time.Since(started).Microseconds())/10.0) / 100.0
	out.OrderRequired = out.More && query.RequiresOrderForPaging()
	result := sheetSQLResult{sqlPage: out, Command: query.Command(), Plan: plan}
	if !reuse {
		writeJSON(w, result)
		return
	}
	if out.More {
		writeFailure(w, 400, errors.New("query result exceeds 10,000 rows; narrow the query or add LIMIT"))
		return
	}
	if in.Output == "analysis" && expected == nil {
		a.openLiveSQLResult(w, r, conn, in.Table, in.Name, definition, result)
		return
	}
	a.useSQLResult(w, r, expected, sheetSQLRequest{Output: in.Output, Name: in.Name}, result)
}
