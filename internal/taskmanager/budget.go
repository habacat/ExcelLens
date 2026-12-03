package taskmanager

import (
	"errors"
	"sync"
)

// ErrBudgetExceeded is returned when Reserve exceeds the configured byte limit
// and no caller-specific error is provided.
var ErrBudgetExceeded = errors.New("内存占用已满，请关闭不用的结果或任务后重试")

// ByteBudget accounts for bounded retained byte reservations shared across
// sessions and tasks. Each successful Reserve returns an idempotent release
// callback that returns the exact reserved bytes.
type ByteBudget struct {
	mu    sync.Mutex
	limit int64
	used  int64
}

// NewByteBudget creates a byte budget capped at limit bytes.
func NewByteBudget(limit int64) *ByteBudget {
	return &ByteBudget{limit: limit}
}

// Reserve attempts to charge bytes against the budget. It returns an
// idempotent release closure on success, or fullErr if bytes is negative or
// would exceed the budget limit.
func (b *ByteBudget) Reserve(bytes int64, fullErr error) (func(), error) {
	if fullErr == nil {
		fullErr = ErrBudgetExceeded
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if bytes < 0 || bytes > b.limit-b.used {
		return nil, fullErr
	}
	b.used += bytes
	return sync.OnceFunc(func() {
		b.mu.Lock()
		b.used -= bytes
		b.mu.Unlock()
	}), nil
}

// Used returns the currently reserved byte count.
func (b *ByteBudget) Used() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.used
}

// Limit returns the maximum capacity of this budget.
func (b *ByteBudget) Limit() int64 {
	return b.limit
}

// ByteReservation tracks an incremental reservation against a ByteBudget
// without per-chunk closure allocations. Release is idempotent and safe to call
// concurrently or on a nil receiver.
type ByteReservation struct {
	budget   *ByteBudget
	reserved int64
	released bool
}

// NewReservation creates an incremental reservation backed by b.
// If b is nil, the returned reservation behaves as an unbounded no-op.
func (b *ByteBudget) NewReservation() *ByteReservation {
	return &ByteReservation{budget: b}
}

// Reserve attempts to charge delta additional bytes against the backing budget.
// It performs zero allocations and returns fullErr (or ErrBudgetExceeded if
// nil) when delta is negative, the reservation was already released, or the
// budget limit would be exceeded.
func (r *ByteReservation) Reserve(delta int64, fullErr error) error {
	if r == nil || r.budget == nil {
		if delta < 0 {
			if fullErr == nil {
				return ErrBudgetExceeded
			}
			return fullErr
		}
		return nil
	}
	if fullErr == nil {
		fullErr = ErrBudgetExceeded
	}
	b := r.budget
	b.mu.Lock()
	defer b.mu.Unlock()
	if r.released || delta < 0 || delta > b.limit-b.used {
		return fullErr
	}
	b.used += delta
	r.reserved += delta
	return nil
}

// Refund returns up to delta unused bytes to the backing budget (for example
// after a short or failed write). Non-positive deltas are ignored and refunds
// clamp cleanly to the reservation's currently held total.
func (r *ByteReservation) Refund(delta int64) {
	if r == nil || r.budget == nil || delta <= 0 {
		return
	}
	b := r.budget
	b.mu.Lock()
	defer b.mu.Unlock()
	if r.released || r.reserved <= 0 {
		return
	}
	if delta > r.reserved {
		delta = r.reserved
	}
	b.used -= delta
	r.reserved -= delta
}

// Bytes returns the total number of bytes currently held by this reservation.
func (r *ByteReservation) Bytes() int64 {
	if r == nil || r.budget == nil {
		return 0
	}
	b := r.budget
	b.mu.Lock()
	defer b.mu.Unlock()
	return r.reserved
}

// Release returns all bytes held by this reservation back to the backing
// budget. Release is idempotent and safe on a nil receiver.
func (r *ByteReservation) Release() {
	if r == nil || r.budget == nil {
		return
	}
	b := r.budget
	b.mu.Lock()
	defer b.mu.Unlock()
	if r.released {
		return
	}
	r.released = true
	if r.reserved > 0 {
		b.used -= r.reserved
		r.reserved = 0
	}
}
