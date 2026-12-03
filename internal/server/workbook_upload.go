package server

import (
	"bufio"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"excellens/internal/formats"
	"excellens/internal/i18n"
	"excellens/internal/workbook"
)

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
	if err = file.Sync(); err == nil {
		err = file.Close()
		file = nil
	}
	if err != nil {
		u.status, u.message = 500, "service.handlers.failedSaveLocalTemporaryFiles"
	}
	return u, err
}

func newUploadFile(ext string) (*os.File, error) {
	root := workbook.UploadRoot()
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, err
	}
	return os.CreateTemp(root, "ExcelLens-upload-*"+ext)
}
