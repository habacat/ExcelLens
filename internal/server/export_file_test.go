package server

import (
	"bytes"
	"fmt"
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
	err := publishExportFile(job, name, func(tmp io.Writer) error {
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
	if err := publishExportFile(job, "result.csv", func(tmp io.Writer) error {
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
	for _, data := range []string{"one,bad", "one,two"} {
		if err := os.WriteFile(job.FilePath, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(job.FilePath, original.ModTime(), original.ModTime()); err != nil {
			t.Fatal(err)
		}
		if data == "one,bad" {
			if w := download(); w.Code != http.StatusConflict || w.Body.String() == "bad" {
				t.Error("served in-place rewrite", w.Code, w.Body.String())
			}
		}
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
	err := publishExportFile(job, "interrupted.csv", func(tmp io.Writer) error {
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

func TestExportRangeManifestAndChangedBlock(t *testing.T) {
	isolateTestStorage(t)
	job := &ExportJob{ctx: t.Context(), ID: "range", Ticket: strings.Repeat("r", 48)}
	data := bytes.Repeat([]byte("0123456789"), exportBlockBytes/2+1)
	if err := publishExportFile(job, "parts.csv", func(w io.Writer) error {
		if _, err := w.Write(data[:17]); err != nil {
			return err
		}
		_, err := w.Write(data[17:])
		return err
	}); err != nil {
		t.Fatal(err)
	}
	job.complete(1)
	app, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	app.exports[job.ID] = job
	defer delete(app.exports, job.ID)
	download := func(span string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "/api/export/download?id=range&ticket="+job.Ticket, nil)
		req.Header.Set("Range", span)
		w := httptest.NewRecorder()
		app.handleExportDownload(w, req)
		return w
	}
	rangeReq := httptest.NewRequest("GET", "/download", nil)
	rangeReq.Header.Set("Range", "bytes=5-11")
	rangeReq.Header.Set("If-Range", job.proof.info.ModTime().UTC().Format(http.TimeFormat))
	if start, end := exportCheckSpan(rangeReq, job.proof.info); start != 5 || end != 12 {
		t.Fatalf("valid resume rereads full export: %d..%d", start, end)
	}
	rangeReq.Header.Set("If-Range", "stale")
	if start, end := exportCheckSpan(rangeReq, job.proof.info); start != 0 || end != job.Size {
		t.Fatal("stale validator failed to preflight full response")
	}
	n := exportBlockBytes
	for _, test := range []struct {
		span       string
		start, end int
	}{
		{fmt.Sprintf("bytes=%d-%d", n-3, n+3), n - 3, n + 4},
		{"bytes=-7", len(data) - 7, len(data)},
		{fmt.Sprintf("bytes=%d-", len(data)-10), len(data) - 10, len(data)},
	} {
		w := download(test.span)
		if w.Code != 206 || !bytes.Equal(w.Body.Bytes(), data[test.start:test.end]) {
			t.Fatal(test.span, w.Code, w.Body.Len())
		}
	}
	if w := download("bytes=0-1,8-9"); w.Code != 206 || !strings.Contains(w.Header().Get("Content-Type"), "multipart/byteranges") {
		t.Fatal("multipart", w.Code)
	}
	if w := download(""); w.Code != 200 || !bytes.Equal(w.Body.Bytes(), data) {
		t.Fatal("full", w.Code)
	}
	// A reader without a reliable revision must reject a mutation between
	// preflight and streaming, even if all metadata are unchanged.
	mutable := &checkedExport{ctx: t.Context(), src: bytes.NewReader(data), proof: job.proof, start: -1}
	if err := mutable.load(0); err != nil {
		t.Fatal(err)
	}
	data[n+1] ^= 1
	if count, err := mutable.ReadAt(make([]byte, 5), int64(n)); err == nil || count != 0 {
		t.Fatal("corrupt block copied")
	}
	if err := os.WriteFile(job.FilePath, data, 0600); err != nil {
		t.Fatal(err)
	}
	when := job.proof.info.ModTime()
	if err := os.Chtimes(job.FilePath, when, when); err != nil {
		t.Fatal(err)
	}
	for _, span := range []string{"", fmt.Sprintf("bytes=%d-%d", n, n+2)} {
		if w := download(span); w.Code != 409 {
			t.Fatal("in-place edit", span, w.Code)
		}
	}
}
