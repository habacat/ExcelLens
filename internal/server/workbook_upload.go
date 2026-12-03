package server

import (
	"bufio"
	"errors"
	"hash"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"excellens/internal/formats"
	"excellens/internal/i18n"
	"excellens/internal/workbook"
)

const (
	uploadPipeChunkSize = 512 << 10
	uploadPipeDepth     = 4
)

var uploadPipeBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, uploadPipeChunkSize)
		return &b
	},
}

type uploadPipeChunk struct {
	bp *[]byte
	n  int
}

func writeAllFile(f *os.File, p []byte) (int, error) {
	total := 0
	for total < len(p) {
		n, err := f.Write(p[total:])
		total += n
		if err != nil {
			return total, err
		}
		if n == 0 {
			return total, io.ErrShortWrite
		}
	}
	return total, nil
}

// spoolUploadWithHasher pipelines 512 KiB chunks concurrently to the upload
// file and a background SHA-256 hasher. Each pooled buffer is only recycled
// after both disk write and hasher.Write finish reading it, and all buffers
// are returned only after the hasher goroutine exits.
func spoolUploadWithHasher(src io.Reader, dst *os.File, hasher hash.Hash) (size int64, readErr, writeErr, hashErr error) {
	hashCh := make(chan uploadPipeChunk, uploadPipeDepth)
	recycleCh := make(chan *[]byte, uploadPipeDepth)
	hashDone := make(chan struct{})
	var bgHashErr error

	go func() {
		defer close(hashDone)
		for chunk := range hashCh {
			if bgHashErr == nil {
				if _, err := hasher.Write((*chunk.bp)[:chunk.n]); err != nil {
					bgHashErr = err
				}
			}
			recycleCh <- chunk.bp
		}
	}()

	allocated := make([]*[]byte, 0, uploadPipeDepth)
	closedHashCh := false
	finishHasher := func() {
		if !closedHashCh {
			close(hashCh)
			closedHashCh = true
		}
		<-hashDone
		for _, bp := range allocated {
			if cap(*bp) == uploadPipeChunkSize {
				*bp = (*bp)[:uploadPipeChunkSize]
				uploadPipeBufPool.Put(bp)
			}
		}
		allocated = nil
	}
	defer finishHasher()

	limited := io.LimitReader(src, formats.MaxUploadBytes+1)
	for {
		var bp *[]byte
		select {
		case bp = <-recycleCh:
		default:
			if len(allocated) < uploadPipeDepth {
				bp = uploadPipeBufPool.Get().(*[]byte)
				allocated = append(allocated, bp)
			} else {
				bp = <-recycleCh
			}
		}

		buf := (*bp)[:uploadPipeChunkSize]
		filled := 0
		var rErr error
		for filled < len(buf) {
			nr, err := limited.Read(buf[filled:])
			filled += nr
			if err != nil {
				rErr = err
				break
			}
		}

		if filled > 0 {
			hashCh <- uploadPipeChunk{bp: bp, n: filled}
			nw, wErr := writeAllFile(dst, buf[:filled])
			size += int64(nw)
			if wErr != nil {
				writeErr = wErr
				break
			}
		} else {
			recycleCh <- bp
		}

		if rErr != nil {
			if !errors.Is(rErr, io.EOF) {
				readErr = rErr
			}
			break
		}
		if size > formats.MaxUploadBytes {
			break
		}
	}

	finishHasher()
	hashErr = bgHashErr
	return size, readErr, writeErr, hashErr
}

type workbookUpload struct {
	path, name               string
	workbookKey, primaryBook string
	size                     int64
	reconcile                bool
	status                   int
	message                  i18n.Key
}

// Spool the first uploaded file once. Finish parsing the request, including
// fields after the file, before installing a new workbook.
func receiveWorkbookUpload(r *http.Request, create func(string) (*os.File, error)) (u workbookUpload, err error) {
	u.status, u.message = 400, "service.handlers.fileReadingFailed"
	reader, err := r.MultipartReader()
	if err != nil {
		return u, err
	}
	var file *os.File
	var commitHash func(*os.File, int64) error
	defer func() {
		if file != nil {
			_ = file.Close()
		}
		if err != nil && u.path != "" {
			_ = os.Remove(u.path)
		}
	}()
	// As with Request.FormValue, query parameters precede multipart fields.
	fields := r.URL.Query()
	for parts := 0; ; parts++ {
		part, e := reader.NextPart()
		if errors.Is(e, io.EOF) {
			break
		}
		if e != nil {
			return u, e
		}
		if parts >= 1000 {
			return u, errors.New("too many multipart fields")
		}
		if part.FileName() == "" {
			key := part.FormName()
			if (key == "reconcileSource" || key == "workbookKey" || key == "primaryBook") && !fields.Has(key) {
				// These are short application identifiers. A longer value cannot
				// identify a workbook and must never match a truncated prefix.
				const maxFieldBytes = 512
				raw, err := io.ReadAll(io.LimitReader(part, maxFieldBytes+1))
				if err != nil {
					return u, err
				}
				if len(raw) > maxFieldBytes {
					return u, errors.New("upload identifier too long")
				}
				fields.Set(key, string(raw))
			}
			continue
		}
		if part.FormName() != "file" || file != nil {
			continue
		}
		u.name = filepath.Base(part.FileName())
		ext := strings.ToLower(filepath.Ext(u.name))
		if !workbook.SupportedExtensions(ext) {
			u.message = "service.handlers.selectSupportedDataFileOr"
			return u, errors.New("unsupported file type")
		}
		file, e = create(ext)
		if e != nil {
			u.status, u.message = 500, "service.handlers.failedSaveLocalTemporaryFiles"
			return u, e
		}
		u.path = file.Name()
		if hasher, commit := workbook.NewTextUploadHasher(ext); hasher != nil {
			var readErr, writeErr, hashErr error
			u.size, readErr, writeErr, hashErr = spoolUploadWithHasher(part, file, hasher)
			if writeErr != nil {
				u.status, u.message = 500, "service.handlers.failedSaveLocalTemporaryFiles"
				return u, writeErr
			}
			if readErr != nil {
				return u, readErr
			}
			if u.size == 0 {
				u.message = "service.handlers.fileEmpty"
				return u, errors.New("empty upload")
			}
			if u.size > formats.MaxUploadBytes {
				u.status, u.message = 413, "service.handlers.fileExceedsTibUploadLimit"
				return u, errors.New("upload exceeds limit")
			}
			if hashErr == nil {
				commitHash = commit
			}
			continue
		}
		// Multipart may return a few KiB at a time. Buffer disk writes and
		// suppress os.File.ReadFrom's direct-copy path for these small chunks.
		spool := bufio.NewWriterSize(struct{ io.Writer }{file}, 256<<10)
		u.size, e = io.Copy(spool, io.LimitReader(part, formats.MaxUploadBytes+1))
		if e == nil {
			if e = spool.Flush(); e != nil {
				u.status, u.message = 500, "service.handlers.failedSaveLocalTemporaryFiles"
			}
		}
		if e != nil {
			var pathErr *os.PathError
			if errors.As(e, &pathErr) && pathErr.Path == u.path {
				u.status, u.message = 500, "service.handlers.failedSaveLocalTemporaryFiles"
			}
			return u, e
		}
		if u.size == 0 {
			u.message = "service.handlers.fileEmpty"
			return u, errors.New("empty upload")
		}
		if u.size > formats.MaxUploadBytes {
			u.status, u.message = 413, "service.handlers.fileExceedsTibUploadLimit"
			return u, errors.New("upload exceeds limit")
		}
	}
	if file == nil {
		u.message = "service.handlers.selectExcelCsvTxtOr"
		return u, errors.New("missing upload")
	}
	u.reconcile = fields.Get("reconcileSource") == "1"
	u.workbookKey = fields.Get("workbookKey")
	u.primaryBook = fields.Get("primaryBook")
	if commitHash != nil {
		err = commitHash(file, u.size)
		file = nil
	} else if err = file.Sync(); err == nil {
		err = file.Close()
		file = nil
	}
	if err != nil {
		u.status, u.message = 500, "service.handlers.failedSaveLocalTemporaryFiles"
		return u, err
	}
	return u, nil
}

func newUploadFile(ext string) (*os.File, error) {
	root := workbook.UploadRoot()
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, err
	}
	return workbook.CreateUploadFile(root, ext)
}
