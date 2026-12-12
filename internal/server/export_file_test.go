package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExportPublicationNeverReplacesExistingFile(t *testing.T) {
	isolateTestStorage(t)
	job := &ExportJob{ctx: t.Context()}
	name := "ledger.csv"
	path := filepath.Join(ExportDir(), name)
	err := publishExportFile(job, name, func(tmp *os.File) error {
		if _, err := io.WriteString(tmp, "new"); err != nil {
			return err
		}
		// A second export arrives after the first has begun writing.
		return os.WriteFile(path, []byte("first output"), 0600)
	})
	got, readErr := os.ReadFile(path)
	if err == nil || readErr != nil || string(got) != "first output" || job.FilePath != "" {
		t.Fatalf("collision: published=%q, data=%q, errors=%v/%v", job.FilePath, got, err, readErr)
	}
	if files, err := os.ReadDir(ExportDir()); err != nil || len(files) != 1 {
		t.Fatal("unexpected staging files", files, err)
	}
}

func TestExportDownloadFollowsOriginalFileAndStillSupportsRange(t *testing.T) {
	isolateTestStorage(t)
	app, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	job := &ExportJob{ID: "download", Ticket: strings.Repeat("x", 48), ctx: t.Context()}
	if err := publishExportFile(job, "result.csv", func(tmp *os.File) error {
		_, err := io.WriteString(tmp, "one,two")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	job.complete(1)
	app.exports[job.ID] = job
	defer delete(app.exports, job.ID)
	download := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/export/download?id="+job.ID+"&ticket="+job.Ticket, nil)
		req.Header.Set("Range", "bytes=4-6")
		w := httptest.NewRecorder()
		app.handleExportDownload(w, req)
		return w
	}
	if w := download(); w.Code != http.StatusPartialContent || w.Body.String() != "two" {
		t.Fatal(w.Code, w.Body.String())
	}
	original, err := os.Stat(job.FilePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(job.FilePath, job.FilePath+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(job.FilePath, []byte("new,row"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(job.FilePath, original.ModTime(), original.ModTime()); err != nil {
		t.Fatal(err)
	}
	if w := download(); w.Code != http.StatusConflict || w.Body.String() == "row" {
		t.Fatal("served replacement", w.Code, w.Body.String())
	}
}

func TestExportWriterFaultClosesAndDiscardsPartialFile(t *testing.T) {
	isolateTestStorage(t)
	job := &ExportJob{ctx: t.Context()}
	err := publishExportFile(job, "interrupted.csv", func(tmp *os.File) error {
		if _, err := io.WriteString(tmp, "partial"); err != nil {
			return err
		}
		panic("private row data")
	})
	if err == nil || strings.Contains(err.Error(), "private row data") || job.FilePath != "" {
		t.Fatal("unexpected result", job.FilePath, err)
	}
	if files, err := os.ReadDir(ExportDir()); err != nil || len(files) != 0 {
		t.Fatal("partial file retained", files, err)
	}
}
