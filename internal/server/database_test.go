package server

import (
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"excellens/internal/onlinedb"
	"excellens/internal/workbook"
)

func TestOnlineDatabasePostgreSQLTLS(t *testing.T) {
	port, err := strconv.Atoi(os.Getenv("EXCELLENS_QA_POSTGRES_PORT"))
	ca := os.Getenv("EXCELLENS_QA_POSTGRES_CA")
	if err != nil || ca == "" {
		t.Skip("requires the isolated PostgreSQL server and its CA certificate")
	}
	cert, err := os.ReadFile(ca)
	if err != nil {
		t.Fatal(err)
	}
	isolateTestStorage(t)
	app, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	cfg := onlinedb.Config{Engine: "postgres", Host: "127.0.0.1", Port: port, User: "lens_reader", Password: "fixture-reader-only", Database: "audit", Schema: "audit"}
	if out := reconcilePost(t, app, "/api/database/connect", cfg); out.Code != http.StatusBadRequest || !strings.Contains(out.Body.String(), "TLS 证书验证失败") {
		t.Fatal("unknown certificate was accepted or reason was hidden", out.Code, out.Body.String())
	}
	cfg.CA = string(cert)
	if list := decodeResponse[onlinedb.Catalogue](t, reconcilePost(t, app, "/api/database/connect", cfg)); len(list.Tables) != 3 {
		t.Fatal("validated TLS did not preserve the catalogue", list)
	}
}

func TestOnlineDatabaseRealReadOnlyWorkflow(t *testing.T) {
	for _, sample := range []struct{ engine, env, schema string }{
		{"postgres", "EXCELLENS_QA_POSTGRES_PORT", "audit"},
		{"mysql", "EXCELLENS_QA_MARIA_PORT", "audit"},
	} {
		t.Run(sample.engine, func(t *testing.T) {
			port, err := strconv.Atoi(os.Getenv(sample.env))
			if err != nil {
				t.Skip("set " + sample.env + " for the isolated fixture database")
			}
			isolateTestStorage(t)
			app, err := New()
			if err != nil {
				t.Fatal(err)
			}
			defer app.Close()
			cfg := onlinedb.Config{Engine: sample.engine, Host: "127.0.0.1", Port: port, TLS: "plain", User: "lens_reader",
				Password: "fixture-reader-only", Database: "audit", Schema: sample.schema}
			metadata := decodeResponse[struct{ Engines []onlinedb.Engine }](t, featureCall(t, app, "GET", "/api/database/options", ""))
			if len(metadata.Engines) != 5 {
				t.Fatal(metadata.Engines)
			}
			connected := reconcilePost(t, app, "/api/database/connect", cfg)
			contract := decodeResponse[struct {
				Truncated *bool `json:"truncated"`
			}](t, connected)
			if contract.Truncated == nil {
				t.Fatal("catalogue response omitted its truncation status")
			}
			catalogue := decodeResponse[onlinedb.Catalogue](t, connected)
			if len(catalogue.Tables) != 3 || catalogue.Truncated {
				t.Fatal(catalogue)
			}
			get := func(name string) onlinedb.TableRef {
				t.Helper()
				for _, table := range catalogue.Tables {
					if table.Name == name && table.Schema == sample.schema {
						return table.TableRef
					}
				}
				t.Fatal("missing table", name, catalogue)
				return onlinedb.TableRef{}
			}
			// Live SELECT must return typed NULL independently of empty text and
			// leave the session without a workbook or a new snapshot.
			liveRequest := map[string]any{"connection": cfg, "table": get("ledger"), "sql": "SELECT * FROM sheet LIMIT 1"}
			live := decodeResponse[sqlPage](t, reconcilePost(t, app, "/api/database/query", liveRequest))
			if len(live.Rows) != 1 || len(live.Columns) < 7 || len(live.Rows[0].Values) != len(live.Columns) || live.More || app.currentWorkbook() != nil {
				t.Fatal("live page or source binding", live)
			}
			// Bind a text identifier discovered in metadata and read only one
			// row. This distinguishes a database NULL from an empty string.
			key := `"` + strings.ReplaceAll(live.Columns[0], `"`, `""`) + `"`
			liveRequest["sql"] = "SELECT * FROM sheet WHERE " + key + " = '00001' ORDER BY " + key
			selected := decodeResponse[sqlPage](t, reconcilePost(t, app, "/api/database/query", liveRequest))
			if len(selected.Rows) != 1 {
				t.Fatal(selected)
			}
			cells := selected.Rows[0].Values
			if cells[0] == nil || *cells[0] != "00001" || cells[1] == nil || *cells[1] != "9007199254740993.3100" || cells[2] != nil || cells[3] == nil || *cells[3] != "" {
				t.Fatal("live precision or NULL changed", selected)
			}
			liveRequest["sql"] = "SELECT COUNT(*) AS n FROM sheet"
			counted := decodeResponse[sqlPage](t, reconcilePost(t, app, "/api/database/query", liveRequest))
			if len(counted.Rows) != 1 || counted.Rows[0].Values[0] == nil || *counted.Rows[0].Values[0] != "2" {
				t.Fatal("live count", counted)
			}
			liveRequest["sql"] = "DELETE FROM sheet WHERE id=1"
			if resp := reconcilePost(t, app, "/api/database/query", liveRequest); resp.Code == 200 {
				t.Fatal("live query accepted a write")
			}
			// The same selection drives JOIN and UNION in the live engine. Keep the
			// original session empty while exercising explicit result publication.
			t.Run("SQL results", func(t *testing.T) {
				isolateTestStorage(t)
				session, err := New()
				if err != nil {
					t.Fatal(err)
				}
				defer session.Close()
				request := map[string]any{"connection": cfg, "table": get("ledger"), "tables": []onlinedb.TableRef{get("ledger"), get("ledger_view")},
					"sql": "SELECT l." + key + " AS id FROM ledger l LEFT JOIN ledger_view v ON l." + key + "=v." + key + " WHERE l." + key + "='00001' UNION ALL SELECT " + key + " FROM ledger WHERE " + key + "='00001' ORDER BY id"}
				run := func() sheetSQLResult {
					t.Helper()
					return decodeResponse[sheetSQLResult](t, reconcilePost(t, session, "/api/database/query", request))
				}
				got := run()
				if len(got.Rows) != 2 || *got.Rows[0].Values[0] != "00001" || *got.Rows[1].Values[0] != "00001" || session.currentWorkbook() != nil {
					t.Fatal(got)
				}
				request["output"] = "capture"
				frozen := run()
				if frozen.Snapshot == "" || frozen.ExecutedAt == "" || len(frozen.Rows) != 2 {
					t.Fatal(frozen)
				}
				replay := map[string]any{"snapshot": frozen.Snapshot, "output": "xlsx"}
				download := reconcilePost(t, session, "/api/database/query", replay)
				if download.Code != 200 || strings.Count(exportCheckpointParts(t, download.Body.Bytes())["xl/worksheets/sheet1.xml"], "00001") != 2 {
					t.Fatal("frozen export", download.Code)
				}
				request["output"] = "plan"
				joinedSQL := request["sql"]
				// A SELECT-only MySQL account can inspect base-table plans; explaining
				// a view can separately require SHOW VIEW.
				if sample.engine == "mysql" {
					request["sql"] = "SELECT * FROM ledger WHERE " + key + "='00001' ORDER BY " + key
				}
				planned := run()
				request["sql"] = joinedSQL
				if planned.Plan == nil || !planned.Plan.CanExplain || !strings.Contains(strings.ToLower(planned.Plan.Native), "ledger") || len(planned.Rows) != 0 {
					t.Fatal("native execution plan", planned.Plan)
				}
				request["output"] = "xlsx"
				w := reconcilePost(t, session, "/api/database/query", request)
				if w.Code != 200 {
					t.Fatal(w.Body.String())
				}
				if xml := exportCheckpointParts(t, w.Body.Bytes())["xl/worksheets/sheet1.xml"]; strings.Count(xml, "00001") != 2 || session.currentWorkbook() != nil {
					t.Fatal(xml)
				}
				request["output"] = "analysis"
				request["name"] = "Joined rows"
				first := run()
				book := session.currentWorkbook()
				if book == nil || first.ResultBook != sourceBookID(book) || len(book.Sheets) != 1 {
					t.Fatal(first)
				}
				opened := decodeResponse[sheetSQLResult](t, sqlHTTP(t, session, sheetSQLRequest{Book: first.ResultBook, Sheet: first.ResultSheet, SQL: "SELECT * FROM sheet"}))
				if len(opened.Rows) != 2 || *opened.Rows[1].Values[0] != "00001" {
					t.Fatal(opened)
				}
				request["book"] = first.ResultBook
				request["sql"] = "SELECT * FROM ledger WHERE " + key + "='00001'"
				saved := run()
				ws, err := session.loadAnalysis(book)
				if err != nil {
					t.Fatal(err)
				}
				sheet := ws.Sheet(saved.SourceID)
				if sheet == nil || len(sheet.Rows) != 1 || sheet.Rows[0][1] != "9007199254740993.3100" || sheet.Kinds[0][2] != '0' || sheet.Kinds[0][3] != 't' || sheet.Kinds[0][5] != 'x' {
					t.Fatal("saved live values", sheet)
				}
			})
			job := submitDatabaseFixture(t, app, databaseImportRequest{cfg, []onlinedb.TableRef{get("ledger"), get("ledger_view")}})
			if result := job.status(); result.Status != "done" || result.Rows != 2 || result.WorkbookKey == "" {
				t.Fatal(result)
			}
			w := app.currentWorkbook()
			if w.Format != "db-online" || len(w.Sheets) != 2 || !w.SourceInfo.ReadOnly || w.Sheets[0].SourceName != "audit.ledger" {
				t.Fatal(w.SourceInfo, w.Sheets)
			}
			data := decodeResponse[struct{ Rows []workbook.RowData }](t, featureCall(t, app, "GET", "/api/sheet?sheet=ledger&row=2&rowWindow=1&limit=2&cols=7", ""))
			if len(data.Rows) != 2 || len(data.Rows[0].Cells) != 7 {
				t.Fatal(data.Rows)
			}
			row := data.Rows[0].Cells
			if row[0].Raw != "00001" || row[0].SourceType != "string" || row[1].Raw != "9007199254740993.3100" || row[1].Type != "n" ||
				row[2].SourceType != "null" || row[2].Display != "[NULL]" || row[3].Raw != "" || row[3].SourceType != "string" ||
				row[4].Raw != "2026-11-25" || row[4].Type != "d" || row[5].Raw != "0x0017ff" || row[5].SourceType != "binary" || row[6].Raw != "1" && row[6].Raw != "TRUE" {
				t.Fatal("source types or precision changed", row)
			}
			stats := decodeResponse[selectionStatResult](t, reconcilePost(t, app, "/api/selection/stats", map[string]any{
				"sheet": "ledger", "ranges": []map[string]string{{"start": "A2", "end": "B3"}},
			}))
			if stats.Number != 2 || stats.Sum != "9007199254740993.3" {
				t.Fatal(stats)
			}
			out := startRowExport(t, app, exportRequest{Scope: "sheet", Sheet: "ledger", Format: "jsonl", Mode: "values"})
			waitRowExport(t, out, "done")
			body, err := os.ReadFile(out.FilePath)
			if err != nil || !strings.Contains(string(body), `"sourceType":"null"`) || !strings.Contains(string(body), "9007199254740993.3100") {
				t.Fatal("exact source data unavailable in JSONL", err, string(body))
			}
			for _, path := range []string{w.Path, recentPath()} {
				body, err := os.ReadFile(path)
				if err != nil || strings.Contains(string(body), cfg.Password) || strings.Contains(string(body), cfg.User) {
					t.Fatal("credentials entered local metadata", path, err)
				}
			}
			rogue := submitDatabaseFixture(t, app, databaseImportRequest{cfg, []onlinedb.TableRef{{Schema: sample.schema, Name: "missing"}}})
			if rogue.status().Status != "error" || app.currentWorkbook() != w {
				t.Fatal("failed import replaced the previous workbook", rogue.status())
			}
			started := decodeResponse[databaseImportProgress](t, reconcilePost(t, app, "/api/database/import", databaseImportRequest{cfg, []onlinedb.TableRef{get("slow_view")}}))
			task := app.findDatabaseImport(started.ID)
			if task == nil {
				t.Fatal("missing cancellable task")
			}
			deadline := time.Now().Add(4 * time.Second)
			for task.status().Status == "connecting" && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
			if task.status().Status != "reading" {
				t.Fatal(task.status())
			}
			featureCall(t, app, "POST", "/api/database/cancel", `{"id":"`+started.ID+`"}`)
			select {
			case <-task.done:
			case <-time.After(6 * time.Second):
				t.Fatal("cancellation did not interrupt the SQL read")
			}
			if task.status().Status != "cancelled" || app.currentWorkbook() != w {
				t.Fatal("cancelled import replaced the previous workbook", task.status())
			}
			recent := decodeResponse[recentFile](t, featureCall(t, app, "GET", "/api/recent", ""))
			if len(recent.Items) != 1 || !recent.Items[0].Available || !recent.Items[0].Database {
				t.Fatal(recent)
			}
			featureCall(t, app, "POST", "/api/recent", `{"action":"open","id":"`+recent.Items[0].ID+`"}`)
			if opened := app.currentWorkbook(); opened == w || opened.Fingerprint != w.Fingerprint || cellValueServer(t, opened, opened.GetCachedIndex(opened.Sheets[0].Path), 2, 1) != "00001" {
				t.Fatal("recent snapshot did not reopen offline")
			}
		})
	}
}

func submitDatabaseFixture(t *testing.T, app *App, req databaseImportRequest) *databaseImportJob {
	t.Helper()
	start := decodeResponse[databaseImportProgress](t, reconcilePost(t, app, "/api/database/import", req))
	job := app.findDatabaseImport(start.ID)
	if job == nil {
		t.Fatal("missing database import")
	}
	select {
	case <-job.done:
	case <-time.After(30 * time.Second):
		t.Fatal("database import timed out")
	}
	got := decodeResponse[databaseImportProgress](t, featureCall(t, app, "GET", "/api/database/import?id="+url.QueryEscape(start.ID), ""))
	if got != job.status() {
		t.Fatal("status differs", got, job.status())
	}
	return job
}
