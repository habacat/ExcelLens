package fileidentity

import (
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
)

func TestNewExternalHasherAndRememberExternalFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sample.csv")
	payload := []byte("id,name,amount\n1,Alice,100.50\n2,审计,250.00\n")

	const ext = "csv:text-layout-v3"
	h := NewExternalHasher(ext)
	if _, err := h.Write(payload); err != nil {
		t.Fatal(err)
	}
	wantDigest := hex.EncodeToString(h.Sum(nil))

	if err := os.WriteFile(path, payload, 0600); err != nil {
		t.Fatal(err)
	}
	RememberExternalFile(path, ext, wantDigest)

	f, stable, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	info, statErr := f.Stat()
	if statErr != nil {
		f.Close()
		t.Fatal(statErr)
	}
	stamp, revOK := Revision(f, info)
	f.Close()
	if stable && revOK {
		gotMemo, hit := Recall(stamp, ext)
		if !hit || gotMemo != wantDigest {
			t.Fatalf("Recall after RememberExternalFile = (%q, %v), want (%q, true)", gotMemo, hit, wantDigest)
		}
	}

	gotDigest, _, err := Fingerprint(path, ext)
	if err != nil {
		t.Fatal(err)
	}
	if gotDigest != wantDigest {
		t.Fatalf("Fingerprint = %q, want %q", gotDigest, wantDigest)
	}

	// SQLite and empty digests must never be memoized.
	RememberExternalFile(path, "sqlite", "deadbeef")
	RememberExternalFile(path, "txt:test-empty", "")
	RememberExternalFile(filepath.Join(dir, "missing.csv"), ext, wantDigest)
	if stable && revOK {
		if _, hit := Recall(stamp, "sqlite"); hit {
			t.Fatal("RememberExternalFile unexpectedly memoized sqlite")
		}
		if _, hit := Recall(stamp, "txt:test-empty"); hit {
			t.Fatal("RememberExternalFile unexpectedly memoized empty digest")
		}
	}
}
