package fileidentity

import (
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestNewExternalHasherAndCloseAndRememberExternalFile(t *testing.T) {
	dir := t.TempDir()
	payload := []byte("id,name,amount\n1,Alice,100.50\n2,审计,250.00\n")

	const ext = "csv:text-layout-v3"
	h := NewExternalHasher(ext)
	if _, err := h.Write(payload); err != nil {
		t.Fatal(err)
	}
	wantDigest := hex.EncodeToString(h.Sum(nil))

	f, err := CreateExclusiveTemp(dir, "upload-", ".csv")
	if err != nil {
		t.Fatal(err)
	}
	path := f.Name()
	if _, err := f.Write(payload); err != nil {
		f.Close()
		t.Fatal(err)
	}

	// On Windows, CreateExclusiveTemp must block concurrent external writers while open.
	if runtime.GOOS == "windows" {
		if wf, werr := os.OpenFile(path, os.O_WRONLY, 0600); werr == nil {
			wf.Close()
			f.Close()
			t.Fatal("CreateExclusiveTemp allowed concurrent external writer on Windows")
		}
	}

	// Probe this directory separately: some volumes have no USN journal.
	canMemo := volumeSupportsUploadReceipt(t, dir)
	if err := CloseAndRememberExternalFile(f, ext, int64(len(payload)), wantDigest); err != nil {
		t.Fatal(err)
	}

	probe, stable, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	info, statErr := probe.Stat()
	if statErr != nil {
		probe.Close()
		t.Fatal(statErr)
	}
	stamp, revOK := Revision(probe, info)
	probe.Close()
	if stable && revOK {
		got, hit := Recall(stamp, ext)
		if canMemo && !hit || hit && got != wantDigest {
			t.Fatalf("reopened upload cache = (%q, %v), supported=%v", got, hit, canMemo)
		}
		t.Logf("upload receipt supported=%v reused=%v", canMemo, hit)
	}

	gotDigest, _, err := Fingerprint(path, ext)
	if err != nil {
		t.Fatal(err)
	}
	if gotDigest != wantDigest {
		t.Fatalf("Fingerprint = %q, want %q", gotDigest, wantDigest)
	}

	// SQLite, empty digests, and mismatched expectedSize must never be memoized.
	for _, tc := range []struct {
		name         string
		ext          string
		digest       string
		expectedSize int64
	}{
		{"sqlite", "sqlite", "deadbeef", int64(len(payload))},
		{"empty-digest", "txt:test-empty", "", int64(len(payload))},
		{"wrong-size", "txt:test-wrong-size", wantDigest, int64(len(payload)) + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tf, err := CreateExclusiveTemp(dir, tc.name+"-", ".csv")
			if err != nil {
				t.Fatal(err)
			}
			tpath := tf.Name()
			if _, err := tf.Write(payload); err != nil {
				tf.Close()
				t.Fatal(err)
			}
			if err := CloseAndRememberExternalFile(tf, tc.ext, tc.expectedSize, tc.digest); err != nil {
				t.Fatal(err)
			}
			pf, st, err := Open(tpath)
			if err != nil {
				t.Fatal(err)
			}
			pi, _ := pf.Stat()
			ps, ok := Revision(pf, pi)
			pf.Close()
			if st && ok {
				if _, hit := Recall(ps, tc.ext); hit {
					t.Fatalf("%s unexpectedly memoized digest", tc.name)
				}
			}
		})
	}
}

func volumeSupportsUploadReceipt(t *testing.T, dir string) bool {
	t.Helper()
	f, err := CreateExclusiveTemp(dir, "probe-", ".csv")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString("probe"); err != nil {
		t.Fatal(err)
	}
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	sealed, ok := uploadRevision(f, info)
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if !ok {
		return false
	}
	r, stable, err := Open(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	info, err = r.Stat()
	if err != nil {
		t.Fatal(err)
	}
	closed, ok := Revision(r, info)
	return stable && ok && sealed == closed
}

func TestCloseAndRememberExternalFileRejectsPostCloseTampering(t *testing.T) {
	dir := t.TempDir()
	orig := []byte("id,amount\n001,100.00\n")
	tampered := []byte("id,amount\n001,999.99\n")
	if len(orig) != len(tampered) {
		t.Fatal("test payloads must be identical length")
	}

	const ext = "csv:r21-tamper-test"
	hashBytes := func(data []byte) string {
		h := NewExternalHasher(ext)
		_, _ = h.Write(data)
		return hex.EncodeToString(h.Sum(nil))
	}
	origDigest := hashBytes(orig)
	tamperedDigest := hashBytes(tampered)

	t.Run("rejects file replacement after close", func(t *testing.T) {
		f, err := CreateExclusiveTemp(dir, "replace-", ".csv")
		if err != nil {
			t.Fatal(err)
		}
		path := f.Name()
		if _, err := f.Write(orig); err != nil {
			f.Close()
			t.Fatal(err)
		}
		if err := CloseAndRememberExternalFile(f, ext, int64(len(orig)), origDigest); err != nil {
			t.Fatal(err)
		}
		// Replace the closed upload with an equal-length file.
		alt := filepath.Join(dir, "replacement.csv")
		if err := os.WriteFile(alt, tampered, 0600); err != nil {
			t.Errorf("write alt: %v", err)
			return
		}
		_ = os.Remove(path)
		if err := os.Rename(alt, path); err != nil {
			t.Errorf("rename alt: %v", err)
		}
		got, _, err := Fingerprint(path, ext)
		if err != nil {
			t.Fatal(err)
		}
		if got != tamperedDigest {
			t.Fatalf("stale digest poisoned replaced file: got %q want %q", got, tamperedDigest)
		}
	})

	t.Run("rejects same-size in-place overwrite with restored mtime", func(t *testing.T) {
		f, err := CreateExclusiveTemp(dir, "overwrite-", ".csv")
		if err != nil {
			t.Fatal(err)
		}
		path := f.Name()
		if _, err := f.Write(orig); err != nil {
			f.Close()
			t.Fatal(err)
		}
		if err := f.Sync(); err != nil {
			f.Close()
			t.Fatal(err)
		}
		preInfo, err := f.Stat()
		if err != nil {
			f.Close()
			t.Fatal(err)
		}
		if err := CloseAndRememberExternalFile(f, ext, int64(len(orig)), origDigest); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, tampered, 0600); err != nil {
			t.Errorf("overwrite: %v", err)
			return
		}
		_ = os.Chtimes(path, preInfo.ModTime(), preInfo.ModTime())
		got, _, err := Fingerprint(path, ext)
		if err != nil {
			t.Fatal(err)
		}
		if got != tamperedDigest {
			t.Fatalf("stale digest poisoned overwritten file: got %q want %q", got, tamperedDigest)
		}
	})

	t.Run("rejects live external writer opened right after close", func(t *testing.T) {
		f, err := CreateExclusiveTemp(dir, "livewriter-", ".csv")
		if err != nil {
			t.Fatal(err)
		}
		path := f.Name()
		if _, err := f.Write(orig); err != nil {
			f.Close()
			t.Fatal(err)
		}
		var writer *os.File
		defer func() {
			if writer != nil {
				_ = writer.Close()
			}
		}()
		if err := CloseAndRememberExternalFile(f, ext, int64(len(orig)), origDigest); err != nil {
			t.Fatal(err)
		}
		w, werr := os.OpenFile(path, os.O_WRONLY, 0600)
		if werr != nil {
			t.Errorf("open writer: %v", werr)
			return
		}
		writer = w
		if writer != nil {
			if _, err := writer.WriteAt(tampered, 0); err != nil {
				t.Fatal(err)
			}
			_ = writer.Close()
			writer = nil
		}
		got, _, err := Fingerprint(path, ext)
		if err != nil {
			t.Fatal(err)
		}
		if got != tamperedDigest {
			t.Fatalf("memo trusted file with live external writer: got %q want %q", got, tamperedDigest)
		}
	})
}
