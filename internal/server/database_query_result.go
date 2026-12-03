package server

import (
	"errors"
	"net/http"

	"excellens/internal/checkpoint"
	"excellens/internal/onlinedb"
	"excellens/internal/workbook"
)

// Only the explicit analysis/chart action on the home screen installs a new
// workbook. Ordinary live SELECTs never create a local file.
func (a *App) openLiveSQLResult(w http.ResponseWriter, r *http.Request, conn *onlinedb.Connection, table onlinedb.TableRef, name string, read onlinedb.ReadDefinition, out sheetSQLResult) {
	if a.currentWorkbook() != nil {
		writeFailure(w, 409, checkpoint.ErrConflict)
		return
	}
	ctx := r.Context()
	source := conn.Source()
	a.archiveMu.Lock()
	archive := a.archiveView
	a.archiveMu.Unlock()
	if archive != nil {
		writeFailure(w, 409, errors.New("open a workbook or a new empty tab before saving this query result"))
		return
	}
	snapshot, err := workbook.StartDatabaseSnapshot(name, workbook.DatabaseSnapshotSource{Engine: source.Engine, Protocol: source.Protocol, Host: source.Host, Port: source.Port, Database: source.Database, TLS: source.TLS}, []workbook.DatabaseSnapshotTable{{Name: name, Schema: table.Schema, Kind: "view"}})
	if err != nil {
		writeFailure(w, 400, err)
		return
	}
	defer snapshot.Discard()
	err = snapshot.WriteTable(ctx, func(begin func(workbook.DatabaseTableDefinition) error, emit func([]workbook.DatabaseCell) error) error {
		def := workbook.DatabaseTableDefinition{Query: read.Query, Ordering: "unspecified"}
		for _, c := range read.Columns {
			def.Columns = append(def.Columns, workbook.DatabaseColumn{Name: c.Name, Type: c.Type, Nullable: c.Nullable, Precision: c.Precision, Scale: c.Scale})
		}
		if err := begin(def); err != nil {
			return err
		}
		values := make([]workbook.DatabaseCell, len(def.Columns))
		for _, row := range out.Rows {
			for j, v := range row.Values {
				values[j] = workbook.DatabaseCell{Kind: row.kinds[j]}
				if v != nil {
					values[j].Raw = *v
				}
			}
			if err := emit(values); err != nil {
				return err
			}
		}
		return nil
	}, nil)
	if err != nil {
		writeFailure(w, 400, err)
		return
	}
	wb, err := a.publishDatabaseSnapshot(ctx, snapshot, nil, nil)
	if err != nil {
		writeFailure(w, 409, err)
		return
	}
	writeJSON(w, sheetSQLResult{Command: "SELECT", sqlPage: sqlPage{Columns: out.Columns, Rows: []sqlResultRow{}}, ResultBook: sourceBookID(wb), ResultSheet: wb.Sheets[0].Name, Plan: out.Plan})
}
