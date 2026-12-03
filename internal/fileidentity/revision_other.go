//go:build !windows

package fileidentity

import "os"

func Open(path string) (*os.File, bool, error) {
	f, err := os.Open(path)
	return f, false, err
}
func Revision(_ *os.File, _ os.FileInfo) (Stamp, bool) {
	return Stamp{}, false
}

// CreateExclusiveTemp creates a brand-new 0600 temporary file in dir using O_EXCL.
func CreateExclusiveTemp(dir, prefix, suffix string) (*os.File, error) {
	return os.CreateTemp(dir, prefix+"*"+suffix)
}

func uploadRevision(_ *os.File, _ os.FileInfo) (Stamp, bool) {
	return Stamp{}, false
}
