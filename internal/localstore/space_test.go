package localstore

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"excellens/internal/i18n"
)

func TestRestoreSpaceBudgetsMissingUnitsPerPhysicalVolume(t *testing.T) {
	r := Roots{Config: t.TempDir(), Local: t.TempDir()}
	const gb = 1 << 30
	files := map[string]fileRecord{"config/settings/a": {45 * gb, strings.Repeat("a", 64)}, "local/exports/b": {35 * gb, strings.Repeat("b", 64)}}
	m, _ := json.Marshal(manifest{1, files})
	backup := t.TempDir()
	put(t, backup, "manifest.json", string(m))
	probe := func(string) (volumeSpace, error) { return volumeSpace{"same", 60 * gb, 4096}, nil }
	err := r.RestoreWith(t.Context(), backup, TransferOptions{spaceProbe: probe})
	if err == nil || !strings.Contains(err.Error(), "空间不足") || r.Pending() {
		t.Fatal("expected preflight before opening payload", err)
	}
	units, err := r.units(files)
	if err != nil {
		t.Fatal(err)
	}
	split := func(path string) (volumeSpace, error) { return volumeSpace{path, 60 * gb, 4096}, nil }
	if _, err := r.restoreSpace(t.Context(), units, files, TransferOptions{spaceProbe: split}); err != nil {
		t.Fatal(err)
	}
	put(t, r.Config, "settings/a", "existing bytes will be checked during transfer")
	p, err := r.restoreSpace(t.Context(), units, files, TransferOptions{spaceProbe: probe})
	if err != nil || p.targets["config"].remaining >= 36*gb {
		t.Fatal("existing unit counted as a copy", err)
	}
}
func TestEncryptedBackupSpaceAndMidTransferCapacityLoss(t *testing.T) {
	r := Roots{Config: t.TempDir(), Local: t.TempDir()}
	parent := t.TempDir()
	put(t, r.Local, "exports/a.csv", strings.Repeat("a", 10<<20))
	free := uint64(1 << 30)
	o := TransferOptions{spaceProbe: func(string) (volumeSpace, error) { return volumeSpace{"target", free, 1}, nil }}
	plain, _, _, err := r.backupSpace(t.Context(), parent, o)
	if err != nil {
		t.Fatal(err)
	}
	o.Password = "test"
	sealed, total, items, err := r.backupSpace(t.Context(), parent, o)
	if err != nil {
		t.Fatal(err)
	}
	if total != 10<<20 || items != 1 || sealed.targets["backup"].remaining <= plain.targets["backup"].remaining {
		t.Fatal("missing payload or encryption overhead")
	}
	// Force the loss at the start of copying as fast memory copies can finish
	// before the next time-based progress notification.
	o.Report = func(p Progress) {
		if p.Phase == "复制" {
			free = 1
		}
	}
	_, err = r.BackupWith(t.Context(), parent, o)
	if err == nil || !strings.Contains(err.Error(), "空间不足") {
		t.Fatal("capacity loss missed", err)
	}
	entries, err := os.ReadDir(parent)
	if err != nil || len(entries) != 0 {
		t.Fatal(entries, err)
	}
}

func TestAbandonedBackupStageOwnership(t *testing.T) {
	if path := os.Getenv("EXCELLENS_TEST_STAGE_PARENT"); path != "" {
		stage, _, err := newBackupStage(path)
		if err != nil {
			t.Fatal(err)
		}
		put(t, stage, "payload/partial", "data")
		put(t, path, "ready", filepath.Base(stage))
		time.Sleep(time.Minute)
		return
	}
	r := Roots{Config: t.TempDir(), Local: t.TempDir()}
	parent := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestAbandonedBackupStageOwnership$")
	cmd.Env = append(os.Environ(), "EXCELLENS_TEST_STAGE_PARENT="+parent)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			cmd.Process.Kill()
			cmd.Wait()
		}
	}()
	var name string
	for name == "" {
		if ctx.Err() != nil {
			t.Fatal(ctx.Err())
		}
		b, _ := os.ReadFile(filepath.Join(parent, "ready"))
		name = string(b)
		time.Sleep(5 * time.Millisecond)
	}
	list, err := r.BackupStages(parent)
	if err != nil || len(list) != 1 || list[0].State != "active" || r.CleanBackupStage(parent, name) == nil {
		t.Fatal(list, err)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	cmd.Wait()
	unknown := ".ExcelLens-20260101-123456-123"
	put(t, parent, unknown+"/keep", "user")
	list, err = r.BackupStages(parent)
	if err != nil || len(list) != 2 {
		t.Fatal(list, err)
	}
	if r.CleanBackupStage(parent, unknown) == nil || r.CleanBackupStage(parent, "..") == nil {
		t.Fatal("unowned stage accepted")
	}
	if err := r.CleanBackupStage(parent, name); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(parent, unknown, "keep")); string(b) != "user" {
		t.Fatal("unowned data removed")
	}
}

func TestBackupBudgetRejectsSourceGrowthBeforeCopy(t *testing.T) {
	r := Roots{Config: t.TempDir(), Local: t.TempDir()}
	parent := t.TempDir()
	put(t, r.Local, "exports/test", "x")
	_, err := r.BackupWith(t.Context(), parent, TransferOptions{Report: func(p Progress) {
		if p.Phase == "复制" && p.Bytes == 0 {
			put(t, r.Local, "exports/test", "changed")
		}
	}})
	if err == nil || !strings.Contains(err.Error(), "预算后文件发生变化") {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(parent)
	if err != nil || len(entries) != 0 {
		t.Fatal(entries, err)
	}
}

func TestCheckAvailableSpaceResolvesParentAndLocalizesShortfall(t *testing.T) {
	root := t.TempDir()
	nested := filepath.Join(root, "does-not-exist", "stage")

	// Mocked probe verifies deepest existing parent is passed and localized error matches.
	var seen string
	lowProbe := func(path string) (volumeSpace, error) {
		seen = path
		return volumeSpace{id: "vol", free: 32 << 20, block: 4096}, nil
	}
	err := checkAvailableSpace(nested, 64<<20, lowProbe)
	if seen != root {
		t.Fatalf("expected resolved parent %q, got %q", root, seen)
	}
	if err == nil || i18n.ErrorKey(err) != "diagnostic.localstore.space.insufficientDiskSpaceRequiredAvailable" {
		t.Fatalf("expected insufficientDiskSpaceRequiredAvailable error, got %v", err)
	}
	enText := i18n.Locale("en").ErrorText(err)
	if !strings.Contains(enText, "64.0 MB") || !strings.Contains(enText, "32.0 MB") || !strings.Contains(enText, root) {
		t.Fatalf("unexpected formatted shortfall: %q", enText)
	}

	// Sufficient free space passes.
	okProbe := func(string) (volumeSpace, error) {
		return volumeSpace{id: "vol", free: 64 << 20, block: 4096}, nil
	}
	if err := checkAvailableSpace(nested, 64<<20, okProbe); err != nil {
		t.Fatalf("exact threshold should succeed, got %v", err)
	}

	// Probe errors are wrapped cleanly.
	boom := errors.New("probe failed")
	err = checkAvailableSpace(nested, 64<<20, func(string) (volumeSpace, error) { return volumeSpace{}, boom })
	if !errors.Is(err, boom) || i18n.ErrorKey(err) != "diagnostic.localstore.space.unableVerifyAvailableSpace" {
		t.Fatalf("expected wrapped unableVerifyAvailableSpace, got %v", err)
	}

	// Non-directory path returns notCatalog.
	filePath := filepath.Join(root, "file.txt")
	put(t, root, "file.txt", "x")
	err = checkAvailableSpace(filePath, 1, okProbe)
	if i18n.ErrorKey(err) != "diagnostic.localstore.space.notCatalog" {
		t.Fatalf("expected notCatalog for file path, got %v", err)
	}

	// Real OS check via exported CheckAvailableSpace.
	if err := CheckAvailableSpace(nested, 1); err != nil {
		t.Fatalf("real CheckAvailableSpace(1 byte) failed: %v", err)
	}
	if err := CheckAvailableSpace(nested, math.MaxUint64); i18n.ErrorKey(err) != "diagnostic.localstore.space.insufficientDiskSpaceRequiredAvailable" {
		t.Fatalf("real CheckAvailableSpace(MaxUint64) got %v", err)
	}
}
