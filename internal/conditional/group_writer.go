package conditional

import (
	"bytes"
	"math"
	"math/big"
	"slices"
	"strconv"

	bolt "go.etcd.io/bbolt"
)

// Only group sums are binary64; sliding-prefix records retain their exact
// rational representation. Groups are updated in physical source order.
type groupedValue struct {
	count, first int
	sum          float64
	fault        string
	unknown      bool
}

func (g *groupedValue) addFloat(row, weight int, term float64, hasNum bool, fault string, unknown bool) {
	if g.first == 0 {
		g.first = row
	}
	g.count += weight
	if fault != "" && (g.fault == "" || unknown && !g.unknown) {
		g.fault, g.unknown = fault, unknown
	}
	if hasNum && g.fault == "" {
		g.sum += term
		if math.IsInf(g.sum, 0) || math.IsNaN(g.sum) {
			g.fault = "#NUM!"
		}
	}
}

func (g *groupedValue) appendBytes(dst []byte) []byte {
	// Preserve the existing v1/v2 disk encoding and old-reader compatibility.
	dst = appendRecordHeader(dst, g.count, g.first, g.fault, g.unknown)
	if g.fault != "" || g.sum == 0 {
		return dst
	}
	if math.Abs(g.sum) <= 1<<53 && math.Trunc(g.sum) == g.sum {
		return strconv.AppendInt(dst, int64(g.sum), 10)
	}
	return append(dst, new(big.Rat).SetFloat64(g.sum).RatString()...)
}

// groupEntry is completely pointer-free so GC never scans buffered group tables.
type groupEntry struct {
	hash     uint64
	keyOff   uint32
	keyLen   uint32
	count    int32
	first    int32
	sum      float64
	faultIdx uint32 // 0 = no fault; >= 1 indexes groupTable.faults[faultIdx-1]
	unknown  bool
}

func (e *groupEntry) appendBytes(dst []byte, faults []string) []byte {
	fault := ""
	if e.faultIdx != 0 {
		fault = faults[e.faultIdx-1]
	}
	dst = appendRecordHeader(dst, int(e.count), int(e.first), fault, e.unknown)
	if fault != "" || e.sum == 0 {
		return dst
	}
	if math.Abs(e.sum) <= 1<<53 && math.Trunc(e.sum) == e.sum {
		return strconv.AppendInt(dst, int64(e.sum), 10)
	}
	return append(dst, new(big.Rat).SetFloat64(e.sum).RatString()...)
}

// groupTable is a pointer-free open-addressed hash table backed by contiguous
// key storage and flat entries. Fault strings are stored in a sparse side slice.
type groupTable struct {
	slots    []uint32 // 0 = empty; otherwise 1 + index into entries
	entries  []groupEntry
	keyArena []byte
	faults   []string
}

func hashGroupKey(key []byte) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	h := uint64(offset64)
	for _, b := range key {
		h ^= uint64(b)
		h *= prime64
	}
	h ^= h >> 33
	h *= 0xff51afd7ed558ccd
	h ^= h >> 33
	return h
}

func (t *groupTable) lookup(key []byte, h uint64) (*groupEntry, int) {
	if len(t.slots) == 0 {
		return nil, -1
	}
	mask := uint64(len(t.slots) - 1)
	idx := int(h & mask)
	for {
		s := t.slots[idx]
		if s == 0 {
			return nil, idx
		}
		e := &t.entries[s-1]
		if e.hash == h && int(e.keyLen) == len(key) && bytes.Equal(t.keyArena[e.keyOff:e.keyOff+e.keyLen], key) {
			return e, idx
		}
		idx = (idx + 1) & int(mask)
	}
}

func (t *groupTable) grow() {
	newCap := len(t.slots) * 2
	if newCap < 128 {
		newCap = 128
	}
	slots := make([]uint32, newCap)
	mask := uint64(newCap - 1)
	for i := range t.entries {
		idx := int(t.entries[i].hash & mask)
		for slots[idx] != 0 {
			idx = (idx + 1) & int(mask)
		}
		slots[idx] = uint32(i + 1)
	}
	t.slots = slots
}

func (t *groupTable) insert(key []byte, h uint64, slotIdx int) *groupEntry {
	if len(t.slots) == 0 || (len(t.entries)+1)*8 > len(t.slots)*5 {
		t.grow()
		mask := uint64(len(t.slots) - 1)
		slotIdx = int(h & mask)
		for t.slots[slotIdx] != 0 {
			slotIdx = (slotIdx + 1) & int(mask)
		}
	}
	if cap(t.entries) == 0 {
		t.entries = make([]groupEntry, 0, 64)
	}
	if cap(t.keyArena) == 0 {
		t.keyArena = make([]byte, 0, max(1024, len(key)))
	}
	keyOff := uint32(len(t.keyArena))
	t.keyArena = append(t.keyArena, key...)
	entryIdx := uint32(len(t.entries))
	t.entries = append(t.entries, groupEntry{
		hash:   h,
		keyOff: keyOff,
		keyLen: uint32(len(key)),
	})
	t.slots[slotIdx] = entryIdx + 1
	return &t.entries[entryIdx]
}

func (t *groupTable) addEntryFloat(e *groupEntry, row, weight int, term float64, hasNum bool, fault string, unknown bool) int {
	if e.first == 0 {
		e.first = int32(row)
	}
	e.count += int32(weight)
	delta := 0
	if fault != "" && (e.faultIdx == 0 || (unknown && !e.unknown)) {
		if e.faultIdx == 0 {
			t.faults = append(t.faults, fault)
			e.faultIdx = uint32(len(t.faults))
			e.unknown = unknown
			delta += len(fault)
		} else {
			prev := len(t.faults[e.faultIdx-1])
			t.faults[e.faultIdx-1] = fault
			e.unknown = true
			delta += len(fault) - prev
		}
	}
	if hasNum && e.faultIdx == 0 {
		e.sum += term
		if math.IsInf(e.sum, 0) || math.IsNaN(e.sum) {
			t.faults = append(t.faults, "#NUM!")
			e.faultIdx = uint32(len(t.faults))
			delta += len("#NUM!")
		}
	}
	return delta
}

func (w *Writer) packGroupValue(g *groupedValue) []byte {
	w.spillValTmp = g.appendBytes(w.spillValTmp[:0])
	if len(w.spillValChunk)+len(w.spillValTmp) > cap(w.spillValChunk) {
		w.spillValChunk = make([]byte, 0, max(64<<10, len(w.spillValTmp)))
	}
	start := len(w.spillValChunk)
	w.spillValChunk = append(w.spillValChunk, w.spillValTmp...)
	return w.spillValChunk[start:len(w.spillValChunk):len(w.spillValChunk)]
}

// Small key sets are aggregated once and emitted in key order. After the memory
// allowance fills, the same writer switches to the normal bounded disk path.
func (w *Writer) addGroup(id int, key []byte, row, weight int, v Value) error {
	var term float64
	hasNum := v.Number != nil
	if hasNum && v.Fault == "" {
		term, _ = v.Number.Float64()
	}
	return w.addGroupFloat(id, key, row, weight, term, hasNum, v.Fault, v.Unknown)
}

func (w *Writer) addGroupFloat(id int, key []byte, row, weight int, term float64, hasNum bool, fault string, unknown bool) error {
	if len(key) > bolt.MaxKeySize {
		return w.recordIssue(id, row, Value{Unknown: true, Fault: "条件统计组合键超过容量"})
	}
	if w.groups != nil {
		t := &w.groups[id]
		h := hashGroupKey(key)
		if e, slotIdx := t.lookup(key, h); e != nil {
			if fault == "" && e.faultIdx == 0 {
				if e.first == 0 {
					e.first = int32(row)
				}
				e.count += int32(weight)
				if hasNum {
					e.sum += term
					if math.IsInf(e.sum, 0) || math.IsNaN(e.sum) {
						t.faults = append(t.faults, "#NUM!")
						e.faultIdx = uint32(len(t.faults))
						w.groupBytes += len("#NUM!")
						if w.groupBytes > w.groupLimit {
							return w.flushGroups(true)
						}
					}
				}
				return nil
			}
			w.groupBytes += t.addEntryFloat(e, row, weight, term, hasNum, fault, unknown)
			if w.groupBytes <= w.groupLimit {
				return nil
			}
			return w.flushGroups(true)
		} else if w.groupBytes+len(key)+192 <= w.groupLimit {
			e := t.insert(key, h, slotIdx)
			w.groupBytes += len(key) + 192 // Includes entry, key, table slots and sorted flush index.
			w.groupBytes += t.addEntryFloat(e, row, weight, term, hasNum, fault, unknown)
			if w.groupBytes <= w.groupLimit {
				return nil
			}
			return w.flushGroups(true)
		}
		if err := w.flushGroups(true); err != nil {
			return err
		}
	}
	if w.db == nil {
		if err := w.ensureDB(0); err != nil {
			return err
		}
	}
	// Preserve strict row-order binary64 addition for spilled keys (never coalesce).
	b := w.values[id]
	old, err := decodeFloat(b.Get(key), false)
	if err != nil {
		return err
	}
	g := groupedValue{count: old.Count, first: old.First, sum: old.Sum, fault: old.Fault, unknown: old.Unknown}
	g.addFloat(row, weight, term, hasNum, fault, unknown)
	w.dirty = true
	return b.Put(key, w.packGroupValue(&g))
}

func (w *Writer) estimateInitialMmap() int {
	totalKeys := 0
	totalBytes := 0
	for id := range w.groups {
		t := &w.groups[id]
		if len(t.entries) == 0 {
			continue
		}
		totalKeys += len(t.entries)
		for i := range t.entries {
			e := &t.entries[i]
			valLen := 4
			if e.faultIdx != 0 {
				valLen += len(t.faults[e.faultIdx-1])
			} else if e.sum != 0 {
				valLen += 8
			}
			totalBytes += 16 + int(e.keyLen) + valLen
		}
	}
	if totalKeys < 256 || totalBytes <= 16384 {
		return 0
	}
	leafPages := (totalBytes + 3999) / 4000
	branchPages := leafPages/80 + len(w.values) + 4
	est := int64(leafPages+branchPages) * 4096
	if est <= 32768 {
		return 0
	}
	pow2 := int64(32768)
	for pow2 < est && pow2 < (1<<30) {
		pow2 <<= 1
	}
	if pow2 > w.maxBytes {
		return 0
	}
	return int(est)
}

func (w *Writer) flushGroups(spilling bool) error {
	if w.groups == nil {
		return nil
	}
	hasData := false
	for id := range w.groups {
		if len(w.groups[id].entries) > 0 {
			hasData = true
			break
		}
	}
	if !hasData {
		w.groups = nil
		w.groupBytes = 0
		return nil
	}
	if w.db == nil {
		if err := w.ensureDB(w.estimateInitialMmap()); err != nil {
			return err
		}
	}
	var (
		order    []uint32
		tmpVal   []byte
		valChunk []byte
		written  int
	)
	for id := range w.groups {
		t := &w.groups[id]
		n := len(t.entries)
		if n == 0 {
			w.groups[id] = groupTable{}
			continue
		}
		if cap(order) < n {
			order = make([]uint32, n)
		} else {
			order = order[:n]
		}
		for i := range n {
			order[i] = uint32(i)
		}
		arena := t.keyArena
		entries := t.entries
		slices.SortFunc(order, func(a, b uint32) int {
			ea, eb := &entries[a], &entries[b]
			return bytes.Compare(
				arena[ea.keyOff:ea.keyOff+ea.keyLen],
				arena[eb.keyOff:eb.keyOff+eb.keyLen],
			)
		})
		b := w.values[id]
		b.FillPercent = 1.0
		for _, idx := range order {
			if written&4095 == 0 {
				if err := w.ctx.Err(); err != nil {
					return err
				}
			}
			e := &entries[idx]
			// bbolt.Bucket.Put clones key immediately, so slice directly from arena;
			// value slices must stay immutable until Commit, so pack them into chunks.
			keySlice := arena[e.keyOff : e.keyOff+e.keyLen]
			tmpVal = e.appendBytes(tmpVal[:0], t.faults)
			if len(valChunk)+len(tmpVal) > cap(valChunk) {
				chunkCap := max(64<<10, len(tmpVal))
				valChunk = make([]byte, 0, chunkCap)
			}
			start := len(valChunk)
			valChunk = append(valChunk, tmpVal...)
			val := valChunk[start:len(valChunk):len(valChunk)]
			if err := b.Put(keySlice, val); err != nil {
				return err
			}
			w.dirty = true
			written++
		}
		w.groups[id] = groupTable{}
	}
	w.groups = nil
	w.groupBytes = 0
	if spilling && w.dirty {
		return w.rotate()
	}
	return nil
}

// MATCH needs the earliest source position only. Both read paths interpret the
// existing v1 group record's First field identically.
func (w *Writer) putFirstMatch(id int, key []byte, row int) error {
	if len(key) > bolt.MaxKeySize {
		return w.recordIssue(id, row, Value{Unknown: true, Fault: "条件统计组合键超过容量"})
	}
	if w.groups != nil {
		h := hashGroupKey(key)
		if e, _ := w.groups[id].lookup(key, h); e != nil {
			return nil
		}
		return w.addGroupFloat(id, key, row, 1, 0, false, "", false)
	}
	if w.db == nil {
		if err := w.ensureDB(0); err != nil {
			return err
		}
	}
	b := w.values[id]
	if b.Get(key) != nil {
		return nil
	}
	w.dirty = true
	g := groupedValue{count: 1, first: row}
	return b.Put(key, w.packGroupValue(&g))
}
