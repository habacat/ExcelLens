package checkpoint

import (
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"

	"excellens/internal/formats"
)

func (m Manifest) dataName() string {
	if m.AlternateBlocks {
		return "blocks.alt"
	}
	return "blocks"
}

// ReplaceEditJournal checkpoints the current logical revision in a separate
// data file. An interrupted publication leaves the old manifest and its data
// readable. The manifest switch, never a truncate of the active file, commits.
func (l *Lease) ReplaceEditJournal(ctx context.Context, revision uint64, payload []byte) (Manifest, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.usable(); err != nil {
		return Manifest{}, err
	}
	old := l.manifest
	if old.Definition.Kind != "edit" || old.Complete || revision != old.Revision || l.backup {
		return Manifest{}, ErrConflict
	}
	if len(payload) == 0 || int64(len(payload)) > formats.CheckpointBlockBytes {
		return Manifest{}, ErrCapacity
	}
	if err := l.currentFiles(); err != nil {
		return Manifest{}, err
	}
	next := cloneManifest(old)
	next.AlternateBlocks = !old.AlternateBlocks
	next.CompactedAt = revision
	next.Records, next.Blocks = 1, 1
	next.DataBytes = int64(len(payload)) + blockHeaderBytes
	sum := sha256.Sum256(payload)
	header := encodeBlock(Block{Sequence: 1, Records: 1, Bytes: int64(len(payload))}, sum[:])
	next.ChainHash = nextChain(initialChain(old.ID, old.DefinitionHash), header)
	// The old slot is the independently valid fallback throughout publication.
	// Install manifest.bak pointing to old before reserving/writing the inactive slot.
	prior, err := encodeManifest(old)
	if err != nil {
		return Manifest{}, err
	}
	if err = l.store.atomicFile(old.ID, "manifest.bak", prior); err != nil {
		return Manifest{}, err
	}
	other, err := l.store.regular(filepath.Join(old.ID, next.dataName()), os.O_CREATE|os.O_RDWR)
	if err != nil {
		return Manifest{}, err
	}
	defer func() {
		if other != nil {
			other.Close()
		}
	}()
	gate, err := l.store.lockGate(ctx)
	if err != nil {
		return Manifest{}, err
	}
	_, used, err := l.store.usage()
	if err == nil {
		var stat os.FileInfo
		stat, err = other.Stat()
		if err == nil && used-stat.Size()+next.DataBytes > formats.CheckpointBytes {
			err = ErrCapacity
		}
	}
	if err == nil {
		err = ctx.Err()
	}
	if err == nil {
		err = other.Truncate(next.DataBytes)
	}
	if releaseErr := releaseLock(gate); err == nil {
		err = releaseErr
	}
	if err != nil {
		return Manifest{}, err
	}
	_, err = other.WriteAt(header, 0)
	if err == nil {
		_, err = other.WriteAt(payload, blockHeaderBytes)
	}
	if err == nil {
		err = other.Sync()
	}
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		_ = other.Truncate(0)
		_ = other.Sync()
		return Manifest{}, err
	}
	if err = l.store.writeManifest(next, nil); err != nil {
		l.poisoned = true
		return Manifest{}, errors.Join(ErrUncertain, err)
	}
	previous := l.data
	l.data = other
	l.syncData = other.Sync
	other = nil
	l.manifest = next
	// Keep both slots if the backup could not be advanced to the same snapshot.
	stamped, err := encodeManifest(next)
	if err == nil && l.store.atomicFile(old.ID, "manifest.bak", stamped) == nil {
		_ = previous.Truncate(0)
		_ = previous.Sync()
	}
	_ = previous.Close()
	return cloneManifest(next), nil
}
