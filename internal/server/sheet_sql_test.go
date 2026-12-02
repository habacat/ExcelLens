package server

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"excellens/internal/editdoc"
)

func TestSheetSQLReadsExactValuesAndCommitsTextRevision(t *testing.T) {
	isolateTestStorage(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "ledger.csv")
	const original = "org,id,amount\r\nA,001,9007199254740993.125\r\nB,002,2\r\nA,003,3.875"
	if err := os.WriteFile(path, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	a, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if err = a.OpenPath(path); err != nil {
		t.Fatal(err)
	}
	wb := a.currentWorkbook()
	sheet := wb.Sheets[0]
	if _, err = wb.BuildIndex(sheet, nil, nil); err != nil {
		t.Fatal(err)
	}
	req := sheetSQLRequest{Book: sourceBookID(wb), Sheet: sheet.Name, Header: 1}
	query := func(sql string) sheetSQLResult {
		t.Helper()
		req.SQL = sql
		body, e := json.Marshal(req)
		if e != nil {
			t.Fatal(e)
		}
		return decodeResponse[sheetSQLResult](t, featureCall(t, a, "POST", "/api/sheet/sql", string(body)))
	}
	q := query("SELECT id,amount FROM sheet WHERE amount > 2 ORDER BY amount DESC")
	if len(q.Rows) != 2 || *q.Rows[0].Values[0] != "001" || q.Rows[0].Number != 2 {
		t.Fatal(q)
	}
	q = query("SELECT org,SUM(amount) AS total,COUNT(*) AS n FROM sheet GROUP BY org ORDER BY total DESC")
	if len(q.Rows) != 2 || *q.Rows[0].Values[1] != "9007199254740997" || *q.Rows[0].Values[2] != "2" {
		t.Fatal(q)
	}
	q = query("SELECT COUNT(*) AS n FROM sheet WHERE amount > 9999999999999999999999")
	if len(q.Rows) != 1 || q.Rows[0].Values[0] == nil || *q.Rows[0].Values[0] != "0" {
		t.Fatal(q)
	}
	state := decodeResponse[editState](t, editHTTP(t, a, "start", editRequest{Book: req.Book}, 200))
	req.Document = &state.Document.Key
	req.Revision = state.Document.Revision
	commit := func(sql string) {
		t.Helper()
		q := query(sql)
		op := editdoc.Operation{Request: fmt.Sprintf("%032x", req.Revision+1), Revision: req.Revision, Action: "change", Changes: q.Changes}
		if q.Structure != nil {
			op.Action = "structure"
			op.Structure = q.Structure
		}
		applied := decodeResponse[editCommitResult](t, editHTTP(t, a, "commit", editRequest{Document: *req.Document, Operation: op}, 200))
		req.Revision = applied.Document.Revision
		if q.Structure != nil {
			editHTTP(t, a, "base", editRequest{Document: *req.Document, Revision: req.Revision, Book: req.Book}, 200)
			wb = a.currentWorkbook()
			sheet = wb.Sheets[0]
			req.Book = sourceBookID(wb)
			req.Sheet = sheet.Name
			if _, err = wb.BuildIndex(sheet, nil, nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	commit("UPDATE sheet SET amount=4 WHERE id='002'")
	q = query("SELECT amount FROM sheet WHERE _row=3")
	if len(q.Rows) != 1 || *q.Rows[0].Values[0] != "4" {
		t.Fatal(q)
	}
	commit("INSERT INTO sheet (org,id,amount) VALUES ('C','004',7.25)")
	commit("DELETE FROM sheet WHERE org='A'")
	q = query("SELECT id, amount FROM sheet")
	if len(q.Rows) != 2 || *q.Rows[0].Values[0] != "002" || *q.Rows[0].Values[1] != "4" || *q.Rows[1].Values[0] != "004" {
		t.Fatal(q)
	}
	raw, e := os.ReadFile(path)
	if e != nil || string(raw) != original {
		t.Fatal("source modified", e)
	}

}
