package server

import (
	"errors"
	"log"
	"os"
	"path/filepath"

	"excellens/internal/localstore"
	"excellens/internal/workbook"
)

// The writer lease protects live data from startup recovery in another process.
type sqlStageFile struct {
	*os.File
	release func() error
}

func newSQLStageFile(name string) (*sqlStageFile, error) {
	root := workbook.DatabaseSnapshotRoot()
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, err
	}
	dir, release, err := localstore.NewSnapshotStage(root)
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, errors.Join(err, release())
	}
	return &sqlStageFile{File: f, release: release}, nil
}

func (f *sqlStageFile) discard() {
	if err := errors.Join(f.Close(), f.release()); err != nil {
		log.Printf("SQL temporary file cleanup: %v", err)
	}
}
