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
	"excellens/internal/buildinfo"
	"excellens/internal/checkpoint"
	"excellens/internal/formats"
	"excellens/internal/onlinedb"
	"excellens/internal/sheetsql"
)

const sqlResultBytes = 4 << 20

type sqlResultRow struct {
	Kinds    string    `json:"kinds,omitempty"`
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

type databaseSQLRequest struct {
	Snapshot    string              `json:"snapshot,omitempty"`
	KeepPreview bool                `json:"keepPreview,omitempty"`
	Connection  onlinedb.Config     `json:"connection"`
	Output      string              `json:"output,omitempty"`
	Name        string              `json:"name,omitempty"`
	Book        string              `json:"book,omitempty"`
	Tables      []onlinedb.TableRef `json:"tables,omitempty"`
	Table       onlinedb.TableRef   `json:"table"`
	SQL         string              `json:"sql"`
	Page        int                 `json:"page"`
}

func (a *App) handleDatabaseQuery(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	var in databaseSQLRequest
	if !decodeDatabaseRequest(w, r, &in) {
		return
	}
	if in.Snapshot != "" {
		a.serveCapturedSQL(w, r, in)
		return
	}
	if !takeDatabaseSlot(w) {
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
	reuse := in.Output == "analysis" || isSQLXLSX(in.Output)
	capture := in.Output == "capture"
	if in.Output != "" && (query.Command() != "SELECT" || !explain && ((!reuse && !capture) || in.Page != 0)) {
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
	started := time.Now()
	live := &sqlCapture{table: in.Table, source: conn.Source(), canExplain: plan.CanExplain}
	live.lineage = analysis.SQLLineage{SQL: in.SQL, Version: buildinfo.Version, Engine: live.source.Engine, Host: live.source.Host, Port: live.source.Port, Database: live.source.Database, Protocol: live.source.Protocol, ExecutedAt: started.UTC().Format(time.RFC3339Nano)}
	for _, ref := range query.Sources() {
		live.lineage.Sources = append(live.lineage.Sources, analysis.SQLSource{Name: ref.Name, Schema: ref.Schema})
	}
	stream := func(begin func([]string) error, emit func(sqlResultRow) error) error {
		readDef := func(def onlinedb.ReadDefinition) error {
			if len(def.Columns) > sheetsql.MaxFields {
				return errors.New("use DESCRIBE sheet to list fields, then SELECT up to 128 columns")
			}
			live.read = def
			live.lineage.NativeSQL = def.Query
			live.lineage.Parameters = def.Parameters
			for _, c := range def.Columns {
				live.columns = append(live.columns, c.Name)
			}
			return begin(live.columns)
		}
		row := func(values []onlinedb.Value) error {
			cells := make([]*string, len(values))
			var kinds strings.Builder
			kinds.Grow(len(values))
			for i, v := range values {
				kind := sanitizeLiveSQLValueKind(v, reuse || capture || in.KeepPreview)
				kinds.WriteByte(kind)
				if kind != onlinedb.Null {
					raw := v.Raw
					cells[i] = &raw
				}
			}
			return emit(sqlResultRow{Values: cells, Kinds: kinds.String()})
		}
		switch {
		case capture || isSQLXLSX(in.Output):
			return conn.QueryResult(ctx, query, formats.ExcelRows-1, readDef, row)
		case reuse:
			return conn.QueryResult(ctx, query, analysis.MaxSheetRows, readDef, row)
		default:
			return conn.QueryTable(ctx, query, in.Page, readDef, row)
		}
	}
	if isSQLXLSX(in.Output) {
		a.serveSQLXLSX(w, r, in.Output, stream)
		return
	}
	if capture {
		if err := live.freeze(ctx, stream); err != nil {
			writeFailure(w, 400, err)
			return
		}
		live.elapsedMs = float64(time.Since(started).Microseconds()) / 1000
		first, err := live.page(ctx, 0)
		if err != nil {
			live.dispose()
			writeFailure(w, 400, err)
			return
		}
		first.Snapshot = a.liveResults.add(live)
		if first.Snapshot == "" {
			writeFailure(w, 409, checkpoint.ErrConflict)
			return
		}
		writeJSON(w, first)
		return
	}
	limit, budget := sheetsql.PageSize, sqlResultBytes
	if reuse {
		limit, budget = analysis.MaxSheetRows, analysis.MaxWorkspaceBytes
	}
	err = stream(func(cols []string) error {
		out.Columns = cols
		if reuse && len(cols) > analysis.MaxSheetCols {
			return fmt.Errorf("query result exceeds %d columns", analysis.MaxSheetCols)
		}
		return nil
	}, func(row sqlResultRow) error {
		if len(out.Rows) == limit {
			out.More = true
			return nil
		}
		budget -= sqlRowBytes(row)
		if budget < 0 {
			return errors.New("SQL result exceeds memory budget; narrow the projection or filter")
		}
		out.Rows = append(out.Rows, row)
		return nil
	})
	if err != nil {
		writeFailure(w, 400, err)
		return
	}
	live.elapsedMs = math.Round(float64(time.Since(started).Microseconds())/10) / 100
	plan.Returned = len(out.Rows)
	plan.ElapsedMs = live.elapsedMs
	out.OrderRequired = out.More && query.RequiresOrderForPaging()
	result := sheetSQLResult{sqlPage: out, Command: query.Command(), Plan: plan, ExecutedAt: live.lineage.ExecutedAt, lineage: &live.lineage}
	if !reuse {
		if in.KeepPreview && in.Page == 0 && !out.More && query.Command() == "SELECT" {
			live.memory = out.Rows
			live.count = len(out.Rows)
			result.Snapshot = a.liveResults.add(live)
		}
		writeJSON(w, result)
		return
	}
	if out.More {
		writeFailure(w, 400, errors.New("query result exceeds 10,000 rows; narrow the query or add LIMIT"))
		return
	}
	if expected == nil {
		for _, row := range out.Rows {
			for _, v := range row.Values {
				if v != nil && !analysis.ValidCellText(*v) {
					writeFailure(w, 400, errors.New("SQL result cell exceeds worksheet limits"))
					return
				}
			}
		}
		a.openLiveSQLResult(w, r, live.source, in.Table, in.Name, live.read, result)
		return
	}
	a.useSQLResult(w, r, expected, sheetSQLRequest{Output: in.Output, Name: in.Name}, result)
}

func sqlRowBytes(row sqlResultRow) int {
	n := 32 * len(row.Values)
	for _, v := range row.Values {
		if v != nil {
			n += len(*v)
		}
	}
	return n
}
