package transferjobs

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"excellens/internal/localstore"
)

func TestManagerStartRecoversPanicAndUnlocksBeforeDone(t *testing.T) {
	file := filepath.Join(t.TempDir(), "transfer-history.json")
	var manager Manager
	var externalMu sync.Mutex

	// 1. Panic inside run must recover, release externalMu before terminal state is visible, and unblock Stop.
	externalMu.Lock()
	_, err := manager.Start(file, "panic-job", "backup", func(context.Context, localstore.TransferOptions) (Result, error) {
		panic("simulated transfer crash")
	}, externalMu.Unlock)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		jobs, _ := manager.List(file)
		if len(jobs) > 0 && jobs[0].State != "running" {
			if !externalMu.TryLock() {
				t.Fatal("external lock still held after List observed terminal state")
			}
			externalMu.Unlock()
			if jobs[0].State != "failed" || !strings.Contains(jobs[0].Error, "simulated transfer crash") {
				t.Fatalf("unexpected panic job state: %+v", jobs[0])
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for panic job completion")
		}
		time.Sleep(time.Millisecond)
	}

	// 2. Subsequent transfer can start cleanly and Stop waits without hanging.
	externalMu.Lock()
	_, err = manager.Start(file, "ok-job", "backup", func(context.Context, localstore.TransferOptions) (Result, error) {
		return Result{Message: "ok"}, nil
	}, externalMu.Unlock)
	if err != nil {
		t.Fatal(err)
	}
	manager.Stop()
	if !externalMu.TryLock() {
		t.Fatal("external lock still held after Stop")
	}
	externalMu.Unlock()
}
