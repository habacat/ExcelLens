package localstore

import (
	"os"
	"path/filepath"
)

// PublishNewFile installs a closed staging file in the same directory without
// replacing an existing file. The caller retains cleanup of the staging name.
// Snapshot metadata after Close because Windows can defer the final timestamp.
func PublishNewFile(staged, target string, written os.FileInfo) (os.FileInfo, error) {
	if written == nil || filepath.Dir(staged) != filepath.Dir(target) {
		return nil, os.ErrInvalid
	}
	info, err := os.Lstat(staged)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || written.Size() != info.Size() || !os.SameFile(written, info) {
		return nil, os.ErrInvalid
	}
	if err := publishNew(staged, target); err != nil {
		return nil, err
	}
	return info, nil
}
