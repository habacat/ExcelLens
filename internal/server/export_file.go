package server

import (
	"errors"
	"os"
	"path/filepath"

	"excellens/internal/i18n"
	"excellens/internal/localstore"
)

// Every export producer writes through this boundary. A failed write, sync or
// close must leave the existing output and its download metadata untouched.
func publishExportFile(job *ExportJob, name string, write func(*os.File) error) (err error) {
	dir := ExportDir()
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".export-*.tmp")
	if err != nil {
		return err
	}
	defer func() {
		if cleanup := os.Remove(tmp.Name()); cleanup != nil && !errors.Is(cleanup, os.ErrNotExist) && err != nil {
			err = errors.Join(err, cleanup)
		}
	}()
	written, err := writeExportTemp(tmp, write)
	if err != nil {
		return err
	}
	if err := job.ctx.Err(); err != nil {
		return err
	}
	path := filepath.Join(dir, name)
	info, err := localstore.PublishNewFile(tmp.Name(), path, written)
	if errors.Is(err, os.ErrExist) {
		return i18n.Error("service.export.fileExists")
	}
	if err != nil {
		return err
	}
	job.mu.Lock()
	job.FileName, job.FilePath, job.Size, job.fileInfo = name, path, info.Size(), info
	job.mu.Unlock()
	return nil
}

func writeExportTemp(tmp *os.File, write func(*os.File) error) (info os.FileInfo, err error) {
	defer func() {
		if fault := recover(); fault != nil {
			err = i18n.Error("service.export.writeInterrupted")
		}
		err = errors.Join(err, tmp.Close())
	}()
	if err := write(tmp); err != nil {
		return nil, err
	}
	if err := tmp.Sync(); err != nil {
		return nil, err
	}
	return tmp.Stat()
}

// Check the handle used for the response itself. A path can be reused after
// publication, even by a different file of exactly the same length and date.
func openPublishedExport(path string, published os.FileInfo) (*os.File, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err == nil && published != nil && os.SameFile(published, info) && info.Size() == published.Size() && info.ModTime().Equal(published.ModTime()) {
		return file, nil
	}
	if err == nil {
		err = os.ErrInvalid
	}
	return nil, errors.Join(err, file.Close())
}
