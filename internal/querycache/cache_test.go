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
	options.Get("a")
	options.Put("b", 2, 25)
	if _, ok := columns.Get(1); ok {
		t.Fatal("global coldest survived")
	}
	if _, ok := columns.Get(2); !ok {
		t.Fatal("wrong workbook entry evicted")
	}
	options.Get("a")
	options.Put("c", 3, 25)
	if _, ok := options.Get("b"); ok {
		t.Fatal("count limit did not evict local LRU")
	}
	options.Put("c", 4, 45)
	if _, ok := options.Get("a"); ok || options.used != 45 {
		t.Fatal("byte limit or replacement miscounted")
	}
	if options.Put("c", 5, 61) {
		t.Fatal("admitted oversized entry")
	}
	if n, ok := options.Get("c"); !ok || n != 4 {
		t.Fatal("failed admission mutated cache")
	}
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
				c.Get((i + 5) % 71)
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
