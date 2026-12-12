// Package querycache accounts for retained query data across workbooks and
// browser sessions. Only immutable, recomputable entries may be evicted.
package querycache

import (
	"container/list"
	"slices"
	"sync"

	"excellens/internal/formats"
)

var Shared = NewBudget(formats.QueryCacheBytes)

func NewBudget(limit int64) *Budget { return &Budget{limit: limit} }

// A single lock protects local and process-wide LRU links. No source reads,
// job locks, resource closes or user callbacks run under it.
type Budget struct {
	mu                  sync.Mutex
	limit, used, pinned int64
	lru                 list.List
}

type entry struct {
	global, local *list.Element
	remove        func()
}

type item[V any] struct {
	links  entry
	charge reservation
	value  V
}

type Cache[K comparable, V any] struct {
	budget              *Budget
	limit, used, pinned int64
	count               int
	items               map[K]*item[V]
	lru                 list.List
}

func New[K comparable, V any](budget *Budget, bytes int64, count int) *Cache[K, V] {
	return &Cache[K, V]{budget: budget, limit: bytes, count: count, items: make(map[K]*item[V])}
}

func (c *Cache[K, V]) lookupLocked(key K) *item[V] {
	v := c.items[key]
	if v != nil {
		c.budget.lru.MoveToFront(v.links.global)
		c.lru.MoveToFront(v.links.local)
	}
	return v
}

// Touch updates recency without lending the value.
func (c *Cache[K, V]) Touch(key K) bool {
	c.budget.mu.Lock()
	defer c.budget.mu.Unlock()
	return c.lookupLocked(key) != nil
}

// Borrow retains one immutable value. A non-nil lease must outlive all use of
// the returned value, including writes to a slow client. Only the first reader
// changes the pinned totals. A detached entry can no longer be looked up.
func (c *Cache[K, V]) Borrow(key K) (V, *Lease) {
	c.budget.mu.Lock()
	defer c.budget.mu.Unlock()
	if v := c.lookupLocked(key); v != nil {
		return v.value, c.borrowLocked(v)
	}
	var zero V
	return zero, nil
}

func (c *Cache[K, V]) borrowLocked(v *item[V]) *Lease {
	r := &v.charge
	if r.refs == 0 {
		c.pinned += r.size
		c.budget.pinned += r.size
	}
	r.refs++
	return &Lease{budget: r.budget, data: r}
}

func (c *Cache[K, V]) Put(key K, value V, size int64) bool {
	c.budget.mu.Lock()
	defer c.budget.mu.Unlock()
	return c.putLocked(key, value, size) != nil
}

// PutAndBorrow publishes a freshly computed response and pins it in a single
// critical section. A failed admission never displaces the previous value.
func (c *Cache[K, V]) PutAndBorrow(key K, value V, size int64) *Lease {
	c.budget.mu.Lock()
	defer c.budget.mu.Unlock()
	if v := c.putLocked(key, value, size); v != nil {
		return c.borrowLocked(v)
	}
	return nil
}

func (c *Cache[K, V]) putLocked(key K, value V, size int64) *item[V] {
	b := c.budget
	if size <= 0 || size > c.limit-c.pinned || size > b.limit-b.pinned {
		return nil
	}
	if old := c.items[key]; old != nil {
		old.links.remove()
	}
	for size > c.limit-c.used || (c.count > 0 && len(c.items) >= c.count) {
		c.lru.Back().Value.(*entry).remove()
	}
	b.makeRoom(size)
	v := &item[V]{value: value, charge: reservation{budget: b, size: size, resident: true}}
	r := &v.charge
	r.localUsed, r.localPinned = &c.used, &c.pinned
	e := &v.links
	e.remove = func() {
		b.lru.Remove(e.global)
		c.lru.Remove(e.local)
		delete(c.items, key)
		r.resident = false
		if r.refs == 0 {
			r.releaseLocked()
		}
	}
	e.local = c.lru.PushFront(e)
	e.global = b.lru.PushFront(e)
	c.items[key] = v
	c.used += size
	b.used += size
	return v
}

func (c *Cache[K, V]) Clear() {
	if c == nil {
		return
	}
	c.budget.mu.Lock()
	defer c.budget.mu.Unlock()
	for _, v := range c.items {
		v.links.remove()
	}
}

func (b *Budget) makeRoom(size int64) {
	for size > b.limit-b.used {
		b.lru.Back().Value.(*entry).remove()
	}
}

// A published result remains available to other consumers after its original
// owner is cleared. Charge the shared data once, until the last lease closes.
type Lease struct {
	budget *Budget
	// Cleared on close so a retained, closed handle cannot keep a detached
	// cache item (including its value and removal closure) alive.
	data *reservation
}
type reservation struct {
	budget *Budget
	size   int64
	refs   int
	// A cached value may be resident without readers or detached with readers.
	// Published query results have no cache owner and are always pinned.
	resident               bool
	localUsed, localPinned *int64
}

func (r *reservation) releaseLocked() {
	r.budget.used -= r.size
	if r.localUsed != nil {
		*r.localUsed -= r.size
	}
}

func (b *Budget) Reserve(size int64) *Lease {
	b.mu.Lock()
	defer b.mu.Unlock()
	if size <= 0 || size > b.limit-b.pinned {
		return nil
	}
	return b.reserveLocked(size)
}

func (b *Budget) reserveLocked(size int64) *Lease {
	b.makeRoom(size)
	b.used += size
	b.pinned += size
	return &Lease{budget: b, data: &reservation{budget: b, size: size, refs: 1}}
}

// ReserveReplacing consumes the smallest sufficient prefix of eligible history
// owners. Readers and other budgets are never touched. The owner registry must
// stay locked until it has detached the returned indices. A failed exchange
// leaves every lease and every cache intact.
func (b *Budget) ReserveReplacing(size int64, history []*Lease) (*Lease, []int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if size <= 0 || size > b.limit {
		return nil, nil
	}
	available := b.limit - b.pinned
	var drop []int
	for i, l := range history {
		if size <= available {
			break
		}
		if l == nil || l.budget != b || l.data == nil || l.data.localUsed != nil || l.data.refs != 1 {
			continue
		}
		if slices.Contains(history[:i], l) {
			continue
		}
		available += l.data.size
		drop = append(drop, i)
	}
	if size > available {
		return nil, nil
	}
	for _, i := range drop {
		history[i].closeLocked()
	}
	return b.reserveLocked(size), drop
}

func (l *Lease) Borrowed() bool {
	if l == nil {
		return false
	}
	b := l.budget
	b.mu.Lock()
	defer b.mu.Unlock()
	return l.data != nil && l.data.refs > 1
}

func (l *Lease) Retain() *Lease {
	if l == nil {
		return nil
	}
	b := l.budget
	b.mu.Lock()
	defer b.mu.Unlock()
	if l.data == nil {
		return nil
	}
	l.data.refs++
	return &Lease{budget: b, data: l.data}
}

func (l *Lease) Close() {
	if l == nil {
		return
	}
	b := l.budget
	b.mu.Lock()
	defer b.mu.Unlock()
	l.closeLocked()
}

func (l *Lease) closeLocked() {
	b := l.budget
	r := l.data
	if r == nil {
		return
	}
	l.data = nil
	r.refs--
	if r.refs == 0 {
		b.pinned -= r.size
		if r.localPinned != nil {
			*r.localPinned -= r.size
		}
		if !r.resident {
			r.releaseLocked()
		}
	}
}
