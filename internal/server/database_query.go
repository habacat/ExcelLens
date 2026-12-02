package server

import (
	"context"
	"errors"
	"net/http"
	"time"

	"excellens/internal/onlinedb"
	"excellens/internal/sheetsql"
)

const sqlResultBytes = 4 << 20

type sqlResultRow struct {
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

func (a *App) handleDatabaseQuery(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	var in struct {
		Connection onlinedb.Config   `json:"connection"`
		Table      onlinedb.TableRef `json:"table"`
		SQL        string            `json:"sql"`
		Page       int               `json:"page"`
	}
	if !decodeDatabaseRequest(w, r, &in) || !takeDatabaseSlot(w) {
		return
	}
	defer func() { <-databaseSlots }()
	query, err := onlinedb.ParseTableQuery(in.Table, in.SQL)
	if err != nil {
		writeFailure(w, 400, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	conn, err := onlinedb.Open(ctx, in.Connection)
	if err != nil {
		writeFailure(w, 400, err)
		return
	}
	defer conn.Close()
	out := sqlPage{Rows: []sqlResultRow{}}
	budget := sqlResultBytes
	err = conn.QueryTable(ctx, query, in.Page, func(def onlinedb.ReadDefinition) error {
		if len(def.Columns) > sheetsql.MaxFields {
			return errors.New("use DESCRIBE sheet to list fields, then SELECT up to 128 columns")
		}
		for _, c := range def.Columns {
			out.Columns = append(out.Columns, c.Name)
		}
		return nil
	}, func(values []onlinedb.Value) error {
		if len(out.Rows) == sheetsql.PageSize {
			out.More = true
			return nil
		}
		cells := make([]*string, len(values))
		for i, v := range values {
			budget -= len(v.Raw) + 32
			if budget < 0 {
				return errors.New("result page exceeds 4 MiB; select fewer rows or columns")
			}
			if v.Kind != onlinedb.Null {
				raw := v.Raw
				cells[i] = &raw
			}
		}
		out.Rows = append(out.Rows, sqlResultRow{Values: cells})
		return nil
	})
	if err != nil {
		writeFailure(w, 400, err)
		return
	}
	out.OrderRequired = out.More && query.RequiresOrderForPaging()
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, out)
}
