package server

import (
	"errors"
	"io"
	"os"
	"path/filepath"

	"excellens/internal/fileidentity"
	"excellens/internal/i18n"
	"excellens/internal/localstore"
)

// Every export producer writes through this boundary. A failed write, sync or
// close must leave the existing output and its download metadata untouched.
func publishExportFile(job *ExportJob, name string, write func(io.Writer) error) (err error) {
	dir := ExportDir()
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	tmp, err := fileidentity.CreateExclusiveTemp(dir, ".export-", ".tmp")
	if err != nil {
		return err
	}
	staged := true
	defer func() {
		if !staged {
			return
		}
		if cleanup := os.Remove(tmp.Name()); cleanup != nil && !errors.Is(cleanup, os.ErrNotExist) && err != nil {
			err = errors.Join(err, cleanup)
		}
	}()
	digest := newExportDigest()
	written, err := writeExportTemp(tmp, func(dst io.Writer) error { return write(io.MultiWriter(dst, digest)) })
	if err != nil {
		return err
	}
	if written.Size() != digest.size {
		return io.ErrShortWrite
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
	// On Unix publication creates a hard link. Remove the staging link
	// before sampling ctime, since unlinking changes it too.
	if cleanup := os.Remove(tmp.Name()); cleanup == nil || errors.Is(cleanup, os.ErrNotExist) {
		staged = false
	}
	proof := digest.finish(info)
	proof.observe(path)
	job.mu.Lock()
	job.FileName, job.FilePath, job.Size, job.proof = name, path, info.Size(), proof
	job.mu.Unlock()
	return nil
}

func writeExportTemp(tmp *os.File, write func(io.Writer) error) (info os.FileInfo, err error) {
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
