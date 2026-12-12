package querycache

import (
	"sync"
	"testing"
)

func TestGlobalLRUAndProtectedResults(t *testing.T) {
	b := &Budget{limit: 100}
	columns := New[int, string](b, 90, 0)
	options := New[string, int](b, 60, 2)
	columns.Put(1, "first", 30)
	options.Put("a", 1, 20)
	columns.Put(2, "second", 30)
	options.Touch("a")
	options.Put("b", 2, 25)
	if columns.Touch(1) {
		t.Fatal("global coldest survived")
	}
	if !columns.Touch(2) {
		t.Fatal("wrong workbook entry evicted")
	}
	options.Touch("a")
	options.Put("c", 3, 25)
	if options.Touch("b") {
		t.Fatal("count limit did not evict local LRU")
	}
	options.Put("c", 4, 45)
	if options.Touch("a") || options.used != 45 {
		t.Fatal("byte limit or replacement miscounted")
	}
	if options.Put("c", 5, 61) {
		t.Fatal("admitted oversized entry")
	}
	n, borrowed := options.Borrow("c")
	if borrowed == nil || n != 4 {
		t.Fatal("failed admission mutated cache")
	}
	borrowed.Close()
	lease := b.Reserve(80)
	if lease == nil || b.used != 80 {
		t.Fatal("published result did not reclaim disposable data")
	}
	other := lease.Retain()
	lease.Close()
	lease.Close()
	if b.Reserve(21) != nil || columns.Put(3, "third", 21) {
		t.Fatal("borrowed result lost its reservation")
	}
	if !options.Put("a", 1, 20) {
		t.Fatal("exact budget should fit")
	}
	other.Close()
	options.Clear()
	columns.Clear()
	if b.used != 0 || b.pinned != 0 || b.lru.Len() != 0 {
		t.Fatal("leaked charge", b.used)
	}
}

func TestConcurrentCrossTabAdmissionAndClear(t *testing.T) {
	b := &Budget{limit: 1000}
	caches := []*Cache[int, int]{New[int, int](b, 900, 64), New[int, int](b, 850, 64)}
	var wg sync.WaitGroup
	for n := range 6 {
		wg.Go(func() {
			for i := range 1000 {
				c := caches[n%2]
				c.Put(i%71, i, int64(i%20+1))
				_, lease := c.Borrow((i + 5) % 71)
				lease.Close()
				if i%23 == 0 {
					c.Clear()
				}
				if i%5 == 0 {
					b.Reserve(60).Close()
				}
			}
		})
	}
	wg.Wait()
	for _, c := range caches {
		c.Clear()
	}
	if b.used != 0 || b.lru.Len() != 0 {
		t.Fatal("concurrent reservation leak", b.used)
	}
}

func TestDetachedReadersKeepBothBudgetsUntilLastClose(t *testing.T) {
	b := NewBudget(100)
	a := New[string, []byte](b, 100, 1)
	other := New[string, int](b, 100, 2)
	one := a.PutAndBorrow("a", []byte("original"), 60)
	data, two := a.Borrow("a")
	if one == nil || two == nil || b.pinned != 60 || b.used != 60 || a.pinned != 60 {
		t.Fatal("duplicate charge")
	}
	if a.Put("b", nil, 60) || other.Put("other", 1, 60) || b.Reserve(41) != nil {
		t.Fatal("overcommitted a borrowed entry")
	}
	if !a.Put("b", nil, 40) || a.Touch("a") || b.used != 100 {
		t.Fatal("local eviction dropped the borrowed charge")
	}
	a.Clear()
	one.Close()
	one.Close()
	if b.used != 60 || a.used != 60 || string(data) != "original" || other.Put("other", 1, 60) {
		t.Fatal("lost detached data or budget")
	}
	two.Close()
	if b.used != 0 || a.used != 0 || b.pinned != 0 || a.pinned != 0 || !other.Put("other", 1, 60) {
		t.Fatal("final close did not release")
	}
}

func TestSameKeyReplacementWithBorrowers(t *testing.T) {
	b := NewBudget(100)
	c := New[string, string](b, 100, 3)
	old := c.PutAndBorrow("key", "old", 40)
	current := c.PutAndBorrow("key", "new", 60)
	old.Close()
	if b.used != 60 || b.pinned != 60 || c.used != 60 {
		t.Fatal("old close touched replacement")
	}
	current.Close()
	if b.used != 60 || b.pinned != 0 || !c.Touch("key") {
		t.Fatal("resident entry lost its owner")
	}
	c.Clear()
	if b.used != 0 {
		t.Fatal("resident owner leaked")
	}
}
