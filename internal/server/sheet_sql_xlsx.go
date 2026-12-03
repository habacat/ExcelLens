package server

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"time"

	"excellens/internal/analysis"
	"excellens/internal/checkpoint"
)

type sqlRowStream func(begin func([]string) error, emit func(sqlResultRow) error) error

func serveSQLXLSX(w http.ResponseWriter, r *http.Request, stream sqlRowStream) {
	file, err := os.CreateTemp("", "ExcelLens-query-*.xlsx")
	if err != nil {
		writeFailure(w, 500, err)
		return
	}
	defer os.Remove(file.Name())
	defer file.Close()
	var x *analysis.SQLXLSXWriter
	var values []string
	err = stream(func(cols []string) error {
		var err error
		x, err = analysis.NewSQLXLSXWriter(file, cols)
		values = make([]string, len(cols))
		return err
	}, func(row sqlResultRow) error {
		if err := r.Context().Err(); err != nil {
			return err
		}
		if x == nil || len(row.Values) != len(values) {
			return errors.New("inconsistent SQL result schema")
		}
		if len(row.Uncached) != 0 {
			return fmt.Errorf("query result contains formulas without saved values")
		}
		for i, v := range row.Values {
			if v == nil {
				values[i] = ""
			} else {
				values[i] = *v
			}
		}
		return x.WriteRow(values, row.Kinds)
	})
	if err == nil {
		if x == nil {
			err = errors.New("query did not return column definitions")
		} else {
			err = x.Close()
		}
	}
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, checkpoint.ErrConflict) {
			status = http.StatusConflict
		}
		writeFailure(w, status, err)
		return
	}
	if r.Context().Err() != nil {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet")
	w.Header().Set("Content-Disposition", `attachment; filename="ExcelLens-SQL.xlsx"`)
	http.ServeContent(w, r, "ExcelLens-SQL.xlsx", time.Time{}, file)
}
