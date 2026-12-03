// Package fileidentity binds read-only sources to verified bytes and file revisions.
package fileidentity

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"sync"
)

// NewExternalHasher returns a streaming SHA-256 hash.Hash pre-seeded with the
// external-source fingerprint domain prefix for ext.
func NewExternalHasher(ext string) hash.Hash {
	h := sha256.New()
	_, _ = io.WriteString(h, "ExcelLens-external-source-v2:\x00"+ext+"\x00")
	return h
}

// CloseAndRememberExternalFile binds the streaming digest to the revision of
// the protected upload handle that received the bytes. Fingerprint looks up
// that exact stamp. A change on close or a later replacement causes a miss.
func CloseAndRememberExternalFile(f *os.File, ext string, expectedSize int64, digest string) error {
	if f == nil {
		return errors.New("nil file")
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	var stamp Stamp
	var valid bool
	if ext != "sqlite" && digest != "" && expectedSize >= 0 {
		if info, err := f.Stat(); err == nil && info.Mode().IsRegular() && info.Size() == expectedSize {
			stamp, valid = uploadRevision(f, info)
		}
	}
	if err := f.Close(); err != nil {
		return err
	}
	if valid {
		Remember(stamp, ext, digest)
	}
	return nil
}

// os.File.WriteTo would bypass an explicit buffer. For large sources,
// read full blocks into a reusable buffer rather than issuing a syscall per 32 KiB.
var hashBuffers = sync.Pool{New: func() any { return new([512 << 10]byte) }}

func hashFile(w io.Writer, f *os.File, size int64) error {
	if size < 512<<10 {
		_, err := io.Copy(w, f)
		return err
	}
	b := hashBuffers.Get().(*[512 << 10]byte)
	defer hashBuffers.Put(b)
	_, err := io.CopyBuffer(w, struct{ io.Reader }{f}, b[:])
	return err
}

func Fingerprint(path string, ext string) (string, os.FileInfo, error) {
	f, stable, err := Open(path)
	if err != nil {
		return "", nil, fmt.Errorf("读取数据文件失败：%w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", nil, err
	}
	if !info.Mode().IsRegular() {
		return "", nil, errors.New("所选路径不是普通文件")
	}
	// SQLite and its WAL form a live multi-file source; they always use the
	// full existing content hash rather than a single-file memo receipt.
	var stamp Stamp
	stampOK := false
	if stable && ext != "sqlite" {
		stamp, stampOK = Revision(f, info)
	}
	checkSource := func() error {
		current, err := os.Stat(path)
		if err != nil {
			return err
		}
		if !os.SameFile(info, current) || current.Size() != info.Size() || !current.ModTime().Equal(info.ModTime()) {
			return errors.New("数据文件在打开时发生了变化，请重新打开")
		}
		if stampOK {
			after, ok := Revision(f, current)
			if !ok || after != stamp {
				return errors.New("数据文件在校验时发生了变化，请重新打开")
			}
		}
		return nil
	}
	if stampOK {
		if digest, ok := Recall(stamp, ext); ok {
			if err := checkSource(); err != nil {
				return "", nil, err
			}
			return digest, info, nil
		}
	}
	h := NewExternalHasher(ext)
	if err := hashFile(h, f, info.Size()); err != nil {
		return "", nil, err
	}
	// A SQLite WAL can contain committed rows not yet checkpointed into DB.
	// Including it in the fingerprint prevents stale cached views for local DBs.
	var walInfo os.FileInfo
	var walStamp Stamp
	walStampOK := false
	var walFile *os.File
	if ext == "sqlite" {
		wal := path + "-wal"
		if wf, walStable, err := Open(wal); err == nil {
			defer wf.Close()
			wi, statErr := wf.Stat()
			if statErr != nil {
				return "", nil, fmt.Errorf("无法访问 SQLite WAL 日志文件：%w", statErr)
			}
			if !wi.Mode().IsRegular() {
				return "", nil, errors.New("SQLite WAL 日志路径不是普通文件")
			}
			walInfo = wi
			walFile = wf
			if walStable {
				walStamp, walStampOK = Revision(wf, wi)
			}
			_, _ = io.WriteString(h, "\x00WAL\x00")
			if copyErr := hashFile(h, wf, wi.Size()); copyErr != nil {
				return "", nil, copyErr
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", nil, fmt.Errorf("无法访问 SQLite WAL 日志文件：%w", err)
		}
	}
	if err := checkSource(); err != nil {
		return "", nil, err
	}
	if ext == "sqlite" && walInfo == nil {
		if _, err := os.Stat(path + "-wal"); !errors.Is(err, os.ErrNotExist) {
			return "", nil, errors.New("SQLite WAL 日志在打开时发生了变化，请重新打开")
		}
	}
	if walInfo != nil {
		currentWAL, err := os.Stat(path + "-wal")
		if err != nil {
			return "", nil, errors.New("SQLite WAL 日志在打开时发生了变化，请重新打开")
		}
		if !os.SameFile(walInfo, currentWAL) || currentWAL.Size() != walInfo.Size() || !currentWAL.ModTime().Equal(walInfo.ModTime()) {
			return "", nil, errors.New("SQLite WAL 日志在打开时发生了变化，请重新打开")
		}
		if walStampOK {
			afterWAL, ok := Revision(walFile, currentWAL)
			if !ok || afterWAL != walStamp {
				return "", nil, errors.New("SQLite WAL 日志在校验时发生了变化，请重新打开")
			}
		}
	}
	digest := hex.EncodeToString(h.Sum(nil))
	if stampOK {
		Remember(stamp, ext, digest)
	}
	return digest, info, nil
}
