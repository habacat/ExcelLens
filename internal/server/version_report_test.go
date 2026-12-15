package server

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"

	"excellens/internal/reconcile"
	"excellens/internal/workbook"
)

func TestKeyedVersionReportSeparatesMovesFromInsertedRows(t *testing.T) {
	isolateTestStorage(t)
	sheet := func(keys []string, formula bool) string {
		var xml strings.Builder
		xml.WriteString("<sheetData>")
		for i, key := range keys {
			n := i + 1
			fmt.Fprintf(&xml, `<row r="%d"><c r="A%d" t="inlineStr"><is><t>%s</t></is></c><c r="B%d">`, n, n, key, n)
			if key == "001" && formula {
				xml.WriteString("<f>1+1</f>")
			}
			xml.WriteString("<v>2</v></c></row>")
		}
		xml.WriteString("</sheetData>")
		return xml.String()
	}
	left := editWorkbookFixture(t, map[string]string{"账": sheet([]string{"ID", "001", "B", "C", "D", "W", "dup", "dup", ""}, true)}, "", "")
	right := editWorkbookFixture(t, map[string]string{"账": sheet([]string{"ID", "X", "001", "C", "D", "B", "dup", "dup", ""}, false)}, "", "")
	a, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if err = a.OpenPath(left); err != nil {
		t.Fatal(err)
	}
	id, err := a.OpenPathForLaunch(right)
	if err != nil {
		t.Fatal(err)
	}
	tab, err := a.sessionFor(id)
	if err != nil {
		t.Fatal(err)
	}
	l, r := a.currentWorkbook(), tab.app.currentWorkbook()
	ref := func(book string) reconcileSourceRef { return reconcileRef(t, a, book, "wb:账", 1) }
	req := versionRequest{PrimaryBook: sourceBookID(l), WorkbookKey: l.Fingerprint, LeftBook: sourceBookID(l), RightBook: sourceBookID(r), LeftSheet: "账", RightSheet: "账",
		Alignment: &versionAlignment{Left: ref(sourceBookID(l)), Right: ref(sourceBookID(r)), Keys: []reconcile.Pair{{Left: 1, Right: 1}}}}
	start := decodeResponse[struct{ JobID string }](t, reconcilePost(t, a, "/api/reconcile/versions", req))
	job := awaitReconcileExport(t, a, start.JobID)
	f, err := os.Open(job.FilePath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	rows, err := csv.NewReader(f).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]int{}
	for _, r := range rows[1:] {
		found[r[0]]++
		switch r[0] {
		case "业务行移位":
			if r[14] != "3" || r[15] != "6" || r[16] != `["B"]` {
				t.Fatal(r)
			}
		case "公式":
			if r[14] != "B2" || r[15] != "B3" || r[16] != `["001"]` || r[5] != r[9] {
				t.Fatal(r)
			}
		}
	}
	for k, n := range map[string]int{"业务行移位": 1, "新增业务行": 1, "删除业务行": 1, "新增单元格": 2, "删除单元格": 2, "公式": 1, "重复主键待核": 4, "无效主键待核": 2} {
		if found[k] != n {
			t.Fatal(k, found, rows)
		}
	}
}

func TestVersionReportKeepsFormulaTypeCacheAndSparseCoordinates(t *testing.T) {
	isolateTestStorage(t)
	const prefix = `<sheetData>`
	const suffix = "</sheetData>"
	left := editWorkbookFixture(t, map[string]string{"台账": prefix + `<row r="1"><c r="A1"><f>1+1</f><v>2</v></c><c r="B1" t="inlineStr"><is><t>001</t></is></c><c r="C1"><f>A1*2</f></c></row>` + suffix, "旧表": prefix + suffix}, "", "")
	right := editWorkbookFixture(t, map[string]string{"台账": prefix + `<row r="1"><c r="A1"><v>2</v></c><c r="B1"><v>1</v></c><c r="C1"><f>A1*2</f><v>4</v></c></row><row r="1000000"><c r="D1000000"><v>9</v></c></row>` + suffix}, "", "")
	a, _ := New()
	defer a.Close()
	if err := a.OpenPath(left); err != nil {
		t.Fatal(err)
	}
	id, err := a.OpenPathForLaunch(right)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := a.sessionFor(id)
	l, r := a.currentWorkbook(), b.app.currentWorkbook()
	req := versionRequest{PrimaryBook: sourceBookID(l), WorkbookKey: l.Fingerprint, LeftBook: sourceBookID(l), RightBook: sourceBookID(r)}
	start := decodeResponse[struct{ JobID string }](t, reconcilePost(t, a, "/api/reconcile/versions", req))
	j := awaitReconcileExport(t, a, start.JobID)
	data, err := os.ReadFile(j.FilePath)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := csv.NewReader(strings.NewReader(strings.TrimPrefix(string(data), "\ufeff"))).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	m := map[string][]string{}
	removed := false
	for _, row := range rows {
		m[row[3]] = row
		if row[0] == "删除工作表" && row[1] == "旧表" {
			removed = true
		}
	}
	if !removed || len(rows) > 12 || m["A1"][0] != "公式" || m["A1"][6] != "'=1+1" || m["A1"][5] != m["A1"][9] || !strings.Contains(m["B1"][0], "源类型") || m["B1"][5] != "001" || !strings.Contains(m["C1"][0], "缓存状态") || m["D1000000"][0] != "新增单元格" {
		t.Fatal(rows)
	}
	view := decodeResponse[struct{ URL string }](t, reconcilePost(t, a, "/api/reconcile/report/open", map[string]string{"id": j.ID}))
	child, err := a.sessionFor(strings.TrimPrefix(view.URL, "/?session="))
	if err != nil || child.app.currentWorkbook().Format != "csv" {
		t.Fatal(view, err)
	}
}

func TestReportReaderBindsLaunchAndReindexToPublishedBytes(t *testing.T) {
	isolateTestStorage(t)
	for _, mode := range []string{"rename", "rewrite"} {
		t.Run(mode, func(t *testing.T) {
			job := &ExportJob{ctx: t.Context()}
			const original = "a,b\n1,2\n"
			if err := publishExportFile(job, mode+".csv", func(w io.Writer) error { _, err := io.WriteString(w, original); return err }); err != nil {
				t.Fatal(err)
			}
			path, proof := job.FilePath, job.proof
			want, err := workbook.OpenWorkbook(path)
			if err != nil {
				t.Fatal(err)
			}
			open := func() (io.ReadSeekCloser, error) { return openReportReader(context.Background(), path, proof) }
			reader, err := open()
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			swap := func() {
				if mode == "rename" {
					if err := os.Rename(path, path+".original"); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(path, []byte("a,b\n9,9\n"), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(path, proof.info.ModTime(), proof.info.ModTime()); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "rename" {
				swap()
			}
			wb, err := workbook.OpenVerifiedCSV(path, proof.info, reader, open)
			if err != nil || wb.Fingerprint != want.Fingerprint {
				t.Fatalf("launch changed source: %v", err)
			}
			if err := reader.Close(); err != nil {
				t.Fatal(err)
			}
			if mode == "rewrite" {
				swap()
			}
			if _, err := wb.BuildIndex(wb.Sheets[0], nil, nil); err == nil {
				t.Fatal("reindex consumed replacement")
			}
			a, err := New()
			if err != nil {
				t.Fatal(err)
			}
			defer a.Close()
			job.ID, job.auditReport = "id", true
			job.complete(1)
			a.exports[job.ID] = job
			defer delete(a.exports, job.ID)
			res := analysisRequest(t, a, "POST", "/api/reconcile/report/open", "{\"id\":\"id\"}")
			if res.Code != 409 {
				t.Fatal("changed report opened", res.Code)
			}
		})
	}
}

func TestAuditReportRecentReopenBindsOriginalAndSubsequentReads(t *testing.T) {
	for _, mode := range []string{"rewrite", "replace", "after-open", "legacy", "no-proof", "ordinary-reopen"} {
		t.Run(mode, func(t *testing.T) {
			isolateTestStorage(t)
			job := &ExportJob{ID: "abcdeff1", ctx: t.Context(), auditReport: true}
			if err := publishExportFile(job, sourceExportName("book.xlsx", "selection", "版本比较", job.ID, "csv"), func(w io.Writer) error {
				_, err := io.WriteString(w, "a,b\n1,2\n")
				return err
			}); err != nil {
				t.Fatal(err)
			}
			job.complete(1)
			a, err := New()
			if err != nil {
				t.Fatal(err)
			}
			a.exports[job.ID] = job
			res := analysisRequest(t, a, "POST", "/api/reconcile/report/open", `{"id":"abcdeff1"}`)
			delete(a.exports, job.ID)
			a.Close()
			if res.Code != 200 {
				t.Fatal(res.Code, res.Body)
			}
			history := readRecents()
			if len(history.Items) != 1 {
				t.Fatal(history)
			}
			item := history.Items[0]
			b, err := New()
			if err != nil {
				t.Fatal(err)
			}
			defer b.Close()
			reopen := func() int {
				return analysisRequest(t, b, "POST", "/api/recent", `{"action":"open","id":"`+item.ID+`"}`).Code
			}
			swap := func() {
				if mode == "replace" {
					if err := os.Rename(job.FilePath, job.FilePath+".old"); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(job.FilePath, []byte("a,b\n9,9\n"), 0600); err != nil {
					t.Fatal(err)
				}
				when := job.proof.info.ModTime()
				if err := os.Chtimes(job.FilePath, when, when); err != nil {
					t.Fatal(err)
				}
			}
			switch mode {
			case "after-open":
				if code := reopen(); code != 200 {
					t.Fatal(code)
				}
				wb := b.currentWorkbook()
				if wb.Fingerprint != item.Fingerprint {
					t.Fatal("changed identity")
				}
				swap()
				if _, err := wb.BuildIndex(wb.Sheets[0], nil, nil); err == nil {
					t.Fatal("read unverified bytes after reopen")
				}
				if code := reopen(); code != 409 || b.currentWorkbook() != wb {
					t.Fatal("lost proof on second reopen", code)
				}
				return
			case "ordinary-reopen":
				// An explicit external open of the same path must not replace
				// the proof retained for the verified history entry.
				swap()
				other, err := New()
				if err != nil {
					t.Fatal(err)
				}
				defer other.Close()
				if err := other.OpenPath(job.FilePath); err != nil {
					t.Fatal(err)
				}
				if again := readRecents().Items[0]; again.AuditProof == "" || again.AuditProof != item.AuditProof || again.Fingerprint != item.Fingerprint {
					t.Fatal("manual open replaced the verified recent entry")
				}
				if list := featureCall(t, other, "GET", "/api/recent", ""); list.Code != 200 || strings.Contains(list.Body.String(), item.AuditProof) {
					t.Fatal("unexpected proof in recent-file response", list.Code)
				}
			case "legacy", "no-proof":
				data, err := os.ReadFile(recentPath())
				if err != nil {
					t.Fatal(err)
				}
				var stored struct {
					Version int              `json:"version"`
					Items   []map[string]any `json:"items"`
				}
				if err := json.Unmarshal(data, &stored); err != nil {
					t.Fatal(err)
				}
				delete(stored.Items[0], "auditProof")
				if mode == "legacy" {
					delete(stored.Items[0], "sourceKind")
				}
				data, err = json.Marshal(stored)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(recentPath(), data, 0600); err != nil {
					t.Fatal(err)
				}
			default:
				swap()
			}
			if code := reopen(); code != 409 || b.currentWorkbook() != nil {
				t.Fatalf("%s report accepted, HTTP %d", mode, code)
			}
		})
	}
}
