package server

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"excellens/internal/workbook"
)

type chunkedBodyReader struct {
	data      []byte
	pos       int
	chunkSize int
	failAfter int
	failErr   error
}

func (r *chunkedBodyReader) Read(p []byte) (int, error) {
	if r.failAfter >= 0 && r.pos >= r.failAfter {
		return 0, r.failErr
	}
	if r.pos >= len(r.data) {
		return 0, io.EOF
	}
	limit := min(len(p), r.chunkSize, len(r.data)-r.pos)
	if r.failAfter >= 0 && r.pos+limit > r.failAfter {
		limit = r.failAfter - r.pos
	}
	n := copy(p[:limit], r.data[r.pos:r.pos+limit])
	r.pos += n
	return n, nil
}

func buildMultipartUploadBody(t *testing.T, filename string, payload []byte, extraFields map[string]string) ([]byte, string) {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("file", filename)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write(payload); err != nil {
		t.Fatal(err)
	}
	for k, v := range extraFields {
		if err := mw.WriteField(k, v); err != nil {
			t.Fatal(err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	return body.Bytes(), mw.FormDataContentType()
}

func TestReceiveWorkbookUploadPipelinedTextHasherMultiChunkAndParity(t *testing.T) {
	isolateTestStorage(t)

	// Build a >2.5 MiB payload spanning 5+ 512 KiB chunks so uploadPipeDepth=4
	// exercises full buffer recycling across the writer and background hasher.
	var csvBuf bytes.Buffer
	csvBuf.WriteString("id,group,amount\n")
	for i := range 115000 {
		fmt.Fprintf(&csvBuf, "%08d,Group%d,%d.25\n", i, i%7, i)
	}
	payload := csvBuf.Bytes()
	if len(payload) < (2<<20)+(512<<10) {
		t.Fatalf("expected >2.5 MiB test payload, got %d bytes", len(payload))
	}

	for _, tc := range []struct {
		filename string
		ext      string
	}{
		{"ledger.csv", ".csv"},
		{"LEDGER.CSV", ".csv"},
		{"ledger.tsv", ".tsv"},
		{"ledger.txt", ".txt"},
	} {
		t.Run(tc.filename, func(t *testing.T) {
			rawBody, contentType := buildMultipartUploadBody(t, tc.filename, payload, map[string]string{
				"reconcileSource": "1",
				"workbookKey":     "wk-123",
				"primaryBook":     "book-1",
			})
			// Feed the multipart body in small 7 KiB reads to exercise chunk assembly.
			req := httptest.NewRequest(http.MethodPost, "/api/upload", &chunkedBodyReader{
				data:      rawBody,
				chunkSize: 7 * 1024,
				failAfter: -1,
			})
			req.Header.Set("Content-Type", contentType)

			u, err := receiveWorkbookUpload(req, newUploadFile)
			if err != nil {
				t.Fatalf("receiveWorkbookUpload(%s) failed: %v", tc.filename, err)
			}
			defer os.Remove(u.path)

			if u.size != int64(len(payload)) || !u.reconcile || u.workbookKey != "wk-123" || u.primaryBook != "book-1" {
				t.Fatalf("unexpected upload metadata: %+v", u)
			}
			diskBytes, err := os.ReadFile(u.path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(diskBytes, payload) {
				t.Fatalf("spooled file bytes differ from input (got %d, want %d)", len(diskBytes), len(payload))
			}

			// Verify pipelined hash matches both NewTextUploadHasher directly and a
			// fresh uncached OpenWorkbook on an independent copy.
			h, _ := workbook.NewTextUploadHasher(tc.ext)
			if h == nil {
				t.Fatalf("expected non-nil hasher for %s", tc.ext)
			}
			_, _ = h.Write(payload)
			wantDigest := hex.EncodeToString(h.Sum(nil))

			wbUploaded, err := workbook.OpenWorkbook(u.path)
			if err != nil {
				t.Fatalf("OpenWorkbook(uploaded) failed: %v", err)
			}
			if wbUploaded.Fingerprint != wantDigest {
				t.Fatalf("uploaded fingerprint = %q, want %q", wbUploaded.Fingerprint, wantDigest)
			}

			freshPath := filepath.Join(t.TempDir(), "fresh"+tc.ext)
			if err := os.WriteFile(freshPath, payload, 0600); err != nil {
				t.Fatal(err)
			}
			wbFresh, err := workbook.OpenWorkbook(freshPath)
			if err != nil {
				t.Fatalf("OpenWorkbook(fresh) failed: %v", err)
			}
			if wbUploaded.Fingerprint != wbFresh.Fingerprint {
				t.Fatalf("uploaded vs fresh fingerprint mismatch: %q != %q", wbUploaded.Fingerprint, wbFresh.Fingerprint)
			}
		})
	}
}

func TestReceiveWorkbookUploadPipelinedTextErrorsAndCleanup(t *testing.T) {
	isolateTestStorage(t)

	largeCSV := bytes.Repeat([]byte("a,b,123.45\n"), 120000) // ~1.3 MiB

	t.Run("mid-upload client read error cleans temp file", func(t *testing.T) {
		rawBody, contentType := buildMultipartUploadBody(t, "broken.csv", largeCSV, nil)
		req := httptest.NewRequest(http.MethodPost, "/api/upload", &chunkedBodyReader{
			data:      rawBody,
			chunkSize: 16 * 1024,
			failAfter: 800 * 1024,
			failErr:   errors.New("simulated client disconnect"),
		})
		req.Header.Set("Content-Type", contentType)

		var createdPath string
		u, err := receiveWorkbookUpload(req, func(ext string) (*os.File, error) {
			f, err := newUploadFile(ext)
			if err == nil {
				createdPath = f.Name()
			}
			return f, err
		})
		if err == nil {
			t.Fatal("expected error for mid-upload disconnect")
		}
		if u.status != 400 {
			t.Fatalf("expected status 400, got %d", u.status)
		}
		if createdPath == "" {
			t.Fatal("expected temp file to have been created")
		}
		if _, statErr := os.Stat(createdPath); !os.IsNotExist(statErr) {
			t.Fatalf("temp file leaked after mid-upload read error: %v", statErr)
		}
	})

	t.Run("truncated multipart trailer after text file cleans temp file", func(t *testing.T) {
		rawBody, contentType := buildMultipartUploadBody(t, "trunc.csv", []byte("a,b\n1,2\n"), map[string]string{
			"workbookKey": "wk-1",
		})
		// Chop off the final multipart boundary so NextPart fails after spooling the file.
		truncated := rawBody[:len(rawBody)-12]
		req := httptest.NewRequest(http.MethodPost, "/api/upload", bytes.NewReader(truncated))
		req.Header.Set("Content-Type", contentType)

		var createdPath string
		_, err := receiveWorkbookUpload(req, func(ext string) (*os.File, error) {
			f, err := newUploadFile(ext)
			if err == nil {
				createdPath = f.Name()
			}
			return f, err
		})
		if err == nil {
			t.Fatal("expected error for truncated multipart trailer")
		}
		if _, statErr := os.Stat(createdPath); !os.IsNotExist(statErr) {
			t.Fatalf("temp file leaked after truncated multipart trailer: %v", statErr)
		}
	})

	t.Run("empty text upload returns 400 and cleans temp file", func(t *testing.T) {
		rawBody, contentType := buildMultipartUploadBody(t, "empty.csv", nil, nil)
		req := httptest.NewRequest(http.MethodPost, "/api/upload", bytes.NewReader(rawBody))
		req.Header.Set("Content-Type", contentType)

		var createdPath string
		u, err := receiveWorkbookUpload(req, func(ext string) (*os.File, error) {
			f, err := newUploadFile(ext)
			if err == nil {
				createdPath = f.Name()
			}
			return f, err
		})
		if err == nil || u.status != 400 || u.message != "service.handlers.fileEmpty" {
			t.Fatalf("expected empty upload 400, got u=%+v err=%v", u, err)
		}
		if _, statErr := os.Stat(createdPath); !os.IsNotExist(statErr) {
			t.Fatalf("temp file leaked after empty upload: %v", statErr)
		}
	})

	t.Run("disk write failure returns 500 and stops hasher cleanly", func(t *testing.T) {
		rawBody, contentType := buildMultipartUploadBody(t, "diskerr.csv", largeCSV, nil)
		req := httptest.NewRequest(http.MethodPost, "/api/upload", bytes.NewReader(rawBody))
		req.Header.Set("Content-Type", contentType)

		var createdPath string
		u, err := receiveWorkbookUpload(req, func(ext string) (*os.File, error) {
			f, err := newUploadFile(ext)
			if err != nil {
				return nil, err
			}
			createdPath = f.Name()
			// Close handle immediately so the first disk Write fails with os.ErrClosed.
			_ = f.Close()
			return f, nil
		})
		if err == nil || u.status != 500 || u.message != "service.handlers.failedSaveLocalTemporaryFiles" {
			t.Fatalf("expected 500 disk write error, got u=%+v err=%v", u, err)
		}
		if _, statErr := os.Stat(createdPath); !os.IsNotExist(statErr) {
			t.Fatalf("temp file leaked after disk write error: %v", statErr)
		}
	})
}

func TestReceiveWorkbookUploadPipelinedConcurrentStress(t *testing.T) {
	isolateTestStorage(t)

	const workers = 4
	var wg sync.WaitGroup
	errs := make(chan error, workers)

	for id := range workers {
		wg.Go(func() {
			line := fmt.Sprintf("worker-%d,%s,9007199254740993.125\n", id, strings.Repeat(string(byte('A'+id)), 32))
			payload := bytes.Repeat([]byte(line), 40000) // ~2.2 MiB each
			rawBody, contentType := buildMultipartUploadBody(t, fmt.Sprintf("stress-%d.csv", id), payload, nil)
			req := httptest.NewRequest(http.MethodPost, "/api/upload", &chunkedBodyReader{
				data:      rawBody,
				chunkSize: 13 * 1024,
				failAfter: -1,
			})
			req.Header.Set("Content-Type", contentType)

			u, err := receiveWorkbookUpload(req, newUploadFile)
			if err != nil {
				errs <- fmt.Errorf("worker %d upload: %w", id, err)
				return
			}
			defer os.Remove(u.path)

			h, _ := workbook.NewTextUploadHasher(".csv")
			_, _ = h.Write(payload)
			want := hex.EncodeToString(h.Sum(nil))

			wb, err := workbook.OpenWorkbook(u.path)
			if err != nil {
				errs <- fmt.Errorf("worker %d open: %w", id, err)
				return
			}
			if wb.Fingerprint != want {
				errs <- fmt.Errorf("worker %d fingerprint mismatch: got %q want %q", id, wb.Fingerprint, want)
				return
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}
