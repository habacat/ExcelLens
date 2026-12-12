// Package querycache accounts for retained query data across workbooks and
// browser sessions. Only immutable, recomputable entries may be evicted.
package querycache

import (
	"container/list"
	"sync"

	"excellens/internal/formats"
)

var Shared = &Budget{limit: formats.QueryCacheBytes}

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
	links entry
	value V
}

type Cache[K comparable, V any] struct {
	budget      *Budget
	limit, used int64
	count       int
	items       map[K]*item[V]
	lru         list.List
}

func New[K comparable, V any](budget *Budget, bytes int64, count int) *Cache[K, V] {
	return &Cache[K, V]{budget: budget, limit: bytes, count: count, items: make(map[K]*item[V])}
}

func (c *Cache[K, V]) Get(key K) (V, bool) {
	b := c.budget
	b.mu.Lock()
	defer b.mu.Unlock()
	if v := c.items[key]; v != nil {
		b.lru.MoveToFront(v.links.global)
		c.lru.MoveToFront(v.links.local)
		return v.value, true
	}
	var zero V
	return zero, false
}

// Put accounts for the complete backing allocations, including unused slice
// capacity. An oversized admission cannot displace a useful existing entry.
func (c *Cache[K, V]) Put(key K, value V, size int64) bool {
	b := c.budget
	b.mu.Lock()
	defer b.mu.Unlock()
	if size <= 0 || size > c.limit || size > b.limit-b.pinned {
		return false
	}
	if old := c.items[key]; old != nil {
		old.links.remove()
	}
	for size > c.limit-c.used || (c.count > 0 && len(c.items) >= c.count) {
		c.lru.Back().Value.(*entry).remove()
	}
	b.makeRoom(size)
	v := &item[V]{value: value}
	e := &v.links
	e.remove = func() {
		b.lru.Remove(e.global)
		c.lru.Remove(e.local)
		delete(c.items, key)
		c.used -= size
		b.used -= size
	}
	e.local = c.lru.PushFront(e)
	e.global = b.lru.PushFront(e)
	c.items[key] = v
	c.used += size
	b.used += size
	return true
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
	data   *reservation
	closed bool
}
type reservation struct {
	budget *Budget
	size   int64
	refs   int
}

func (b *Budget) Reserve(size int64) *Lease {
	b.mu.Lock()
	defer b.mu.Unlock()
	if size <= 0 || size > b.limit-b.pinned {
		return nil
	}
	b.makeRoom(size)
	b.used += size
	b.pinned += size
	return &Lease{data: &reservation{budget: b, size: size, refs: 1}}
}

func (l *Lease) Retain() *Lease {
	if l == nil {
		return nil
	}
	b := l.data.budget
	b.mu.Lock()
	defer b.mu.Unlock()
	if l.closed {
		return nil
	}
	l.data.refs++
	return &Lease{data: l.data}
}

func (l *Lease) Close() {
	if l == nil {
		return
	}
	b := l.data.budget
	b.mu.Lock()
	defer b.mu.Unlock()
	if l.closed {
		return
	}
	l.closed = true
	l.data.refs--
	if l.data.refs == 0 {
		b.used -= l.data.size
		b.pinned -= l.data.size
	}
}
