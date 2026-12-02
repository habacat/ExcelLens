package server

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"excellens/internal/checkpoint"
	"excellens/internal/savedconfig"
	"excellens/internal/sheetsql"
)

type sqlSavedView struct {
	Name   string `json:"name"`
	Sheet  string `json:"sheet"`
	SQL    string `json:"sql"`
	Header int    `json:"header"`
}

func (a *App) handleSQLViews(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	var in struct {
		Book   string       `json:"book"`
		Action string       `json:"action"`
		View   sqlSavedView `json:"view"`
	}
	if !decodeDatabaseRequest(w, r, &in) {
		return
	}
	unlock := a.lockCacheRead()
	defer unlock()
	wb := a.currentWorkbook()
	if wb == nil || sourceBookID(wb) != in.Book {
		writeFailure(w, 409, checkpoint.ErrConflict)
		return
	}
	meta, ok := wb.FindSheet(in.View.Sheet)
	if !ok {
		writeFailure(w, 400, errors.New("unknown worksheet"))
		return
	}
	path := a.analysisPath(wb) + ".sql-views"
	lock := persistentFileLock(path)
	lock.Lock()
	defer lock.Unlock()
	views := []sqlSavedView{}
	if _, err := savedconfig.Read(path, 2<<20, &views); err != nil {
		writeFailure(w, 409, err)
		return
	}
	if in.Action != "list" {
		name := strings.TrimSpace(in.View.Name)
		if name == "" || utf8.RuneCountInString(name) > 100 {
			writeFailure(w, 400, errors.New("view name must be 1–100 characters"))
			return
		}
		in.View.Name = name
		i := slices.IndexFunc(views, func(v sqlSavedView) bool { return v.Sheet == in.View.Sheet && v.Name == name })
		switch in.Action {
		case "save":
			q, err := sheetsql.Parse(in.View.SQL)
			idx := wb.GetCachedIndex(meta.Path)
			if err != nil || q.Command != "SELECT" || !q.RefersTo(meta.Name) || idx == nil || in.View.Header < 1 || in.View.Header > max(1, idx.MaxRow) {
				writeFailure(w, 400, errors.New("save a SELECT query with a valid header"))
				return
			}
			if i >= 0 {
				writeFailure(w, 409, errors.New("view name already exists"))
				return
			}
			if len(views) >= 80 {
				writeFailure(w, 400, errors.New("workbook already has 80 SQL views"))
				return
			}
			views = append(views, in.View)
		case "delete":
			if i >= 0 {
				views = slices.Delete(views, i, i+1)
			}
		default:
			writeFailure(w, 400, errors.New("unknown view action"))
			return
		}
		if err := savedconfig.Write(path, 2<<20, views, savedconfig.Durable); err != nil {
			writeFailure(w, 409, err)
			return
		}
	}
	items := []sqlSavedView{}
	for _, v := range views {
		if v.Sheet == in.View.Sheet {
			items = append(items, v)
		}
	}
	writeJSON(w, map[string]any{"views": items})
}
