package checkpoint

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestAuditR3CancelledCompactionReclaimsInactiveBlocksSlot(t *testing.T) {
	s, def, _ := fixture(t)
	def.Kind = "edit"
	def.Driver = "edit-session"
	l := create(t, s, def)
	defer l.Close()

	m := l.Snapshot()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := l.ReplaceEditJournal(ctx, m.Revision, []byte("compacted-payload")); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	// Simulate failure after reservation by cancelling inside syncDirectory / checking blocks.alt size = 0.
	origSync := s.syncDirectory
	calls := 0
	ctx2, cancel2 := context.WithCancel(context.Background())
	s.syncDirectory = func(name string) error {
		calls++
		err := origSync(name)
		// First syncDirectory call in ReplaceEditJournal is atomicFile(manifest.bak); cancel before commit!
		if calls == 1 {
			cancel2()
		}
		return err
	}
	defer func() { s.syncDirectory = origSync }()

	_, _ = l.ReplaceEditJournal(ctx2, m.Revision, []byte("large-uncommitted-payload"))

	altPath := filepath.Join(m.ID, "blocks.alt")
	if info, err := s.root.Stat(altPath); err == nil && info.Size() != 0 {
		t.Fatalf("cancelled ReplaceEditJournal left %d stranded bytes in blocks.alt", info.Size())
	}
	// Lease remains usable on original manifest.
	if _, err := l.Advance(context.Background(), Advance{Revision: m.Revision, Stage: "scan", Cursor: json.RawMessage(`{"n":1}`), Records: 1, Bytes: 4}, strings.NewReader("row\n")); err != nil {
		t.Fatalf("lease unusable after cancelled compaction: %v", err)
	}
}
