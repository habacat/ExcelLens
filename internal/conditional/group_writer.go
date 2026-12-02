package conditional

import (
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

func (g *groupedValue) bytes() []byte {
	return g.appendBytes(make([]byte, 0, 24))
}

func (w *Writer) allocGroupedValue() *groupedValue {
	if len(w.groupSlab) == 0 {
		w.groupSlab = make([]groupedValue, 256)
	}
	g := &w.groupSlab[0]
	w.groupSlab = w.groupSlab[1:]
	return g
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
		m := w.groups[id]
		if g := m[string(key)]; g != nil {
			if fault == "" && g.fault == "" {
				if g.first == 0 {
					g.first = row
				}
				g.count += weight
				if hasNum {
					g.sum += term
					if math.IsInf(g.sum, 0) || math.IsNaN(g.sum) {
						g.fault = "#NUM!"
						w.groupBytes += len("#NUM!")
						if w.groupBytes > w.groupLimit {
							return w.flushGroups(true)
						}
					}
				}
				return nil
			}
			prev := len(g.fault)
			g.addFloat(row, weight, term, hasNum, fault, unknown)
			w.groupBytes += len(g.fault) - prev
			if w.groupBytes <= w.groupLimit {
				return nil
			}
			return w.flushGroups(true)
		}
		if w.groupBytes+len(key)+192 <= w.groupLimit {
			if m == nil {
				m = make(map[string]*groupedValue, 64)
				w.groups[id] = m
			}
			g := w.allocGroupedValue()
			m[string(key)] = g
			w.groupBytes += len(key) + 192 // Includes entry, key, map slots and sorted flush key.
			g.addFloat(row, weight, term, hasNum, fault, unknown)
			w.groupBytes += len(g.fault)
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
	b := w.values[id]
	old, err := decode(b.Get(key))
	if err != nil {
		return err
	}
	g := groupedValue{count: old.Count, first: old.First, fault: old.Fault, unknown: old.Unknown}
	if old.Number != nil {
		g.sum, _ = old.Number.Float64()
	}
	g.addFloat(row, weight, term, hasNum, fault, unknown)
	w.dirty = true
	return b.Put(key, g.bytes())
}

func (w *Writer) estimateInitialMmap() int {
	totalKeys := 0
	totalBytes := 0
	for _, group := range w.groups {
		if len(group) == 0 {
			continue
		}
		totalKeys += len(group)
		for key, g := range group {
			valLen := 4
			if g.fault != "" {
				valLen += len(g.fault)
			} else if g.sum != 0 {
				valLen += 8
			}
			totalBytes += 16 + len(key) + valLen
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
	for _, group := range w.groups {
		if len(group) > 0 {
			hasData = true
			break
		}
	}
	if !hasData {
		w.groups = nil
		w.groupSlab = nil
		w.groupBytes = 0
		return nil
	}
	if w.db == nil {
		if err := w.ensureDB(w.estimateInitialMmap()); err != nil {
			return err
		}
	}
	var (
		keys     []string
		keyBuf   []byte
		tmpVal   []byte
		valChunk []byte
		written  int
	)
	for id, group := range w.groups {
		if len(group) == 0 {
			w.groups[id] = nil
			continue
		}
		if cap(keys) < len(group) {
			keys = make([]string, 0, len(group))
		} else {
			keys = keys[:0]
		}
		for key := range group {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		b := w.values[id]
		b.FillPercent = 1.0
		for _, key := range keys {
			if written&4095 == 0 {
				if err := w.ctx.Err(); err != nil {
					return err
				}
			}
			// bbolt.Bucket.Put clones key immediately, so keyBuf can be reused;
			// value slices must stay immutable until Commit, so pack them into chunks.
			keyBuf = append(keyBuf[:0], key...)
			tmpVal = group[key].appendBytes(tmpVal[:0])
			if len(valChunk)+len(tmpVal) > cap(valChunk) {
				chunkCap := max(64<<10, len(tmpVal))
				valChunk = make([]byte, 0, chunkCap)
			}
			start := len(valChunk)
			valChunk = append(valChunk, tmpVal...)
			val := valChunk[start:len(valChunk):len(valChunk)]
			if err := b.Put(keyBuf, val); err != nil {
				return err
			}
			w.dirty = true
			written++
		}
		w.groups[id] = nil
	}
	w.groups = nil
	w.groupSlab = nil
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
		if w.groups[id][string(key)] != nil {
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
	return b.Put(key, g.bytes())
}
