package taskmanager

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestLeaseConcurrentRetainCloseNeverResurrectsOrReleasesBorrowedResources(t *testing.T) {
	var released atomic.Int64
	owner := NewLease("immutable source", func() { released.Add(1) })
	borrowed, err := owner.Retain(nil)
	if err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	var workers sync.WaitGroup
	for range 32 {
		workers.Go(func() {
			<-start
			for range 1000 {
				next, err := owner.Retain(nil)
				if err == nil {
					if next.Value() != "immutable source" {
						t.Error("source payload changed across independent leases")
					}
					next.Close()
					next.Close()
				}
			}
		})
	}
	close(start)
	owner.Close()
	workers.Wait()
	if released.Load() != 0 || borrowed.Refs() != 1 {
		t.Fatal("owner close reclaimed a live borrow", released.Load(), borrowed.Refs())
	}
	if copyLease, err := owner.Retain(nil); err == nil || copyLease != nil {
		t.Fatal("closed lease admitted a new owner")
	}
	borrowed.Close()
	borrowed.Close()
	if released.Load() != 1 || borrowed.Refs() != 0 {
		t.Fatal("final release was duplicated or leaked", released.Load(), borrowed.Refs())
	}
	if borrowed.Value() != "" || owner.data.release != nil {
		t.Fatal("a retained closed handle kept its released source payload/callback alive")
	}
}

func TestAdmissionBackgroundRespectsBudgetAndCancellation(t *testing.T) {
	adm := NewAdmission()
	rel1, err := adm.BackgroundQuery(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer rel1()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := adm.BackgroundQuery(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second background query should block on scan budget, got %v", err)
	}

	// Interactive query still gets the second slot in Query pool.
	relInteractive, err := AcquireSlot(context.Background(), adm.Query)
	if err != nil {
		t.Fatalf("interactive query should still be admitted: %v", err)
	}
	relInteractive()
	relInteractive() // idempotent
}

func TestPruneFinishedNeverEvictsExitingTask(t *testing.T) {
	type job struct {
		started time.Time
		done    chan struct{}
		closed  bool
	}
	t0 := time.Now()
	live := &job{started: t0.Add(-2 * time.Minute), done: make(chan struct{})}
	done1 := &job{started: t0.Add(-time.Minute), done: make(chan struct{})}
	close(done1.done)
	done2 := &job{started: t0, done: make(chan struct{})}
	close(done2.done)
	jobs := map[string]*job{"live": live, "done1": done1, "done2": done2}

	ok := PruneFinished(jobs, 2, func(j *job) Lifetime {
		return Lifetime{Started: j.started, Done: j.done, Cancel: func() { j.closed = true }}
	})
	if !ok || len(jobs) != 1 || jobs["live"] == nil || !done1.closed || !done2.closed {
		t.Fatalf("unexpected prune result: ok=%v len=%d jobs=%v", ok, len(jobs), jobs)
	}
	if PruneFinished(jobs, 1, func(j *job) Lifetime { return Lifetime{Started: j.started, Done: j.done} }) {
		t.Fatal("pruned a live task whose done channel is still open")
	}
}

func TestPinSetAndByteBudgetAreIdempotentAndConcurrentSafe(t *testing.T) {
	pins := NewPinSet[string]()
	u1 := pins.Pin("a", "b", "")
	u2 := pins.Pin("a")
	if pins.Count("a") != 2 || pins.Count("b") != 1 || pins.Len() != 2 || pins.Total() != 3 {
		t.Fatalf("pin counts mismatch: a=%d b=%d len=%d total=%d", pins.Count("a"), pins.Count("b"), pins.Len(), pins.Total())
	}
	u1()
	u1() // idempotent
	if pins.Count("a") != 1 || pins.Count("b") != 0 || pins.Len() != 1 {
		t.Fatalf("after u1: a=%d b=%d len=%d", pins.Count("a"), pins.Count("b"), pins.Len())
	}
	u2()
	if pins.Len() != 0 || pins.Total() != 0 {
		t.Fatalf("after u2: len=%d total=%d", pins.Len(), pins.Total())
	}

	budget := NewByteBudget(100)
	full := errors.New("full")
	r1, err := budget.Reserve(60, full)
	if err != nil || budget.Used() != 60 {
		t.Fatalf("reserve 60: err=%v used=%d", err, budget.Used())
	}
	if _, err := budget.Reserve(50, full); !errors.Is(err, full) {
		t.Fatalf("expected full error, got %v", err)
	}
	r1()
	r1() // idempotent
	if budget.Used() != 0 {
		t.Fatalf("budget leaked: %d", budget.Used())
	}
}

func TestLeaseValueDuringFinalClose(t *testing.T) {
	for range 100 {
		lease := NewLease("payload", nil)
		begin := make(chan struct{})
		done := make(chan struct{})
		go func() { <-begin; _ = lease.Value(); close(done) }()
		close(begin)
		lease.Close()
		<-done
		if lease.Value() != "" {
			t.Fatal("closed handle retained the payload")
		}
	}
}

func TestByteReservationIncrementalRefundReleaseAndNilSafety(t *testing.T) {
	// Nil budget and nil receiver safety.
	var nilBudget *ByteBudget
	nilRes := nilBudget.NewReservation()
	if err := nilRes.Reserve(100, nil); err != nil || nilRes.Bytes() != 0 {
		t.Fatalf("nil budget reservation failed: err=%v bytes=%d", err, nilRes.Bytes())
	}
	nilRes.Refund(50)
	nilRes.Release()
	var nilPtr *ByteReservation
	if err := nilPtr.Reserve(100, nil); err != nil || nilPtr.Bytes() != 0 {
		t.Fatalf("nil reservation failed: err=%v bytes=%d", err, nilPtr.Bytes())
	}
	nilPtr.Refund(10)
	nilPtr.Release()

	full := errors.New("stage budget full")
	if err := nilPtr.Reserve(-1, full); !errors.Is(err, full) {
		t.Fatalf("negative delta on nil reservation: got %v, want %v", err, full)
	}

	budget := NewByteBudget(100)
	r1 := budget.NewReservation()
	r2 := budget.NewReservation()

	if err := r1.Reserve(40, full); err != nil {
		t.Fatal(err)
	}
	if err := r1.Reserve(30, full); err != nil {
		t.Fatal(err)
	}
	if r1.Bytes() != 70 || budget.Used() != 70 {
		t.Fatalf("unexpected accounting: r1=%d used=%d", r1.Bytes(), budget.Used())
	}
	if err := r2.Reserve(31, full); !errors.Is(err, full) {
		t.Fatalf("expected full error, got %v", err)
	}
	if err := r2.Reserve(30, full); err != nil {
		t.Fatal(err)
	}
	if budget.Used() != 100 || r2.Bytes() != 30 {
		t.Fatalf("expected full utilization: used=%d r2=%d", budget.Used(), r2.Bytes())
	}

	// Refund short write and clamp over-refund safely.
	r1.Refund(20)
	if r1.Bytes() != 50 || budget.Used() != 80 {
		t.Fatalf("after refund 20: r1=%d used=%d", r1.Bytes(), budget.Used())
	}
	r1.Refund(-5)
	r1.Refund(0)
	if r1.Bytes() != 50 || budget.Used() != 80 {
		t.Fatalf("non-positive refund mutated state: r1=%d used=%d", r1.Bytes(), budget.Used())
	}
	r1.Refund(999)
	if r1.Bytes() != 0 || budget.Used() != 30 {
		t.Fatalf("over-refund leaked into r2: r1=%d used=%d", r1.Bytes(), budget.Used())
	}

	// Releasing is idempotent and prevents further reservations on that handle.
	r2.Release()
	r2.Release()
	if r2.Bytes() != 0 || budget.Used() != 0 {
		t.Fatalf("after r2 release: r2=%d used=%d", r2.Bytes(), budget.Used())
	}
	if err := r2.Reserve(1, full); !errors.Is(err, full) {
		t.Fatalf("released reservation admitted new bytes: %v", err)
	}
	r1.Release()
	if budget.Used() != 0 {
		t.Fatalf("budget leaked: %d", budget.Used())
	}
}

func TestByteReservationZeroAllocsAndConcurrentRace(t *testing.T) {
	budget := NewByteBudget(1 << 20)
	res := budget.NewReservation()
	defer res.Release()
	full := errors.New("full")
	allocs := testing.AllocsPerRun(100, func() {
		if err := res.Reserve(64, full); err != nil {
			t.Fatal(err)
		}
		res.Refund(64)
	})
	if allocs != 0 {
		t.Fatalf("Reserve/Refund allocated %.1f times per run, want 0", allocs)
	}

	// Concurrent workers reserving, refunding, reading Bytes(), and releasing concurrently.
	shared := NewByteBudget(4096)
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			for range 200 {
				r := shared.NewReservation()
				for range 8 {
					if err := r.Reserve(64, full); err == nil {
						r.Refund(16)
					}
					_ = r.Bytes()
				}
				var relWG sync.WaitGroup
				for range 3 {
					relWG.Go(func() {
						r.Release()
					})
				}
				relWG.Wait()
			}
		})
	}
	wg.Wait()
	if shared.Used() != 0 {
		t.Fatalf("concurrent reservation leaked %d bytes", shared.Used())
	}
}
