package workbook

import (
	"sync/atomic"
	"weak"

	"excellens/internal/querycache"
)

// Query-only column store: immutable, short-lived, bounded RAM cache keyed by
// the *validated* sheet index. It never writes transformed values back to XLSX.
// It stores the visible filter value, numeric raw differences and cell kind, so
// rebuilding a filter with another predicate cannot change the data semantics.
const (
	columnCacheBudget         = 96 << 20
	columnCachePerColumnLimit = 64 << 20
)

type columnCacheKey struct {
	idx    weak.Pointer[SheetIndex]
	column int
}
type cachedColumn struct {
	values         []string
	codes          []uint32
	dictionary     []string
	frequencies    []codeFrequency // first-seen order, for one complete data suffix
	frequencyStart int
	optionIDs      []string // optional stable keys, indexed by dictionary code and immutable after publication
	lookup         map[string]uint32
	lookupBytes    int64
	raw            map[int]string // sparse: numeric raw values differing from display
	rawBytes       int64
	// 0: no source cell; 1: other value cell; 2: text; 3: numeric cell. This preserves
	// blank-vs-missing and numeric-identifier semantics on repeated queries.
	kind  []byte
	bytes int64
}

func (v *cachedColumn) length() int {
	if v.codes != nil {
		return len(v.codes)
	}
	return len(v.values)
}
func (v *cachedColumn) valueAt(row int) string {
	if v.codes != nil {
		return v.dictionary[v.codes[row]]
	}
	return v.values[row]
}
func estimatedColumnBytes(rows int) int64 {
	if rows >= 1024 {
		return int64(rows) * 5
	}
	return int64(rows) * 17
}

type columns = querycache.Cache[columnCacheKey, *cachedColumn]
type columnCacheState struct {
	store atomic.Pointer[columns]
}

type columnLoans []*querycache.Lease

func (loans columnLoans) close() {
	for _, loan := range loans {
		loan.Close()
	}
}

func (w *Workbook) borrowColumns(idx *SheetIndex, columns []int) ([]*cachedColumn, bool, columnLoans) {
	var loans columnLoans
	views := make([]*cachedColumn, len(columns))
	cache := w.columnCache.store.Load()
	if cache == nil {
		return views, len(columns) == 0, nil
	}
	key := columnCacheKey{idx: weak.Make(idx)}
	all := true
	for slot, col := range columns {
		key.column = col
		v, loan := cache.Borrow(key)
		if loan == nil || v.length() != idx.RowCount() {
			loan.Close()
			all = false
			continue
		}
		loans = append(loans, loan)
		views[slot] = v
	}
	return views, all, loans
}

func (w *Workbook) cacheColumn(idx *SheetIndex, col int, v *cachedColumn) {
	if v == nil || v.length() != idx.RowCount() || len(v.kind) != idx.RowCount() {
		return
	}
	if v.lookup != nil {
		v.lookup = nil
		v.bytes -= v.lookupBytes
		v.lookupBytes = 0
	}
	if v.bytes <= 0 || v.bytes > columnCachePerColumnLimit {
		return
	}
	cache := w.columnCache.store.Load()
	if cache == nil {
		fresh := querycache.New[columnCacheKey, *cachedColumn](querycache.Shared, columnCacheBudget, 0)
		if !w.columnCache.store.CompareAndSwap(nil, fresh) {
			cache = w.columnCache.store.Load()
		} else {
			cache = fresh
		}
	}
	key := columnCacheKey{idx: weak.Make(idx), column: col}
	if !cache.Touch(key) {
		cache.Put(key, v, v.bytes+int64(cap(v.dictionary)-len(v.dictionary))*16+512)
	}
}

func (w *Workbook) clearColumnCache() { w.columnCache.store.Load().Clear() }

// ReleaseQueryCache drops derived columns without invalidating any live index
// or scan. A background reader can finish using the immutable data it borrowed.
func (w *Workbook) ReleaseQueryCache() { w.clearColumnCache() }

func beginColumnCache(rows int) *cachedColumn {
	// Slice headers themselves cost 16 bytes per value on Windows x64.
	estimated := estimatedColumnBytes(rows)
	if rows <= 0 || estimated > columnCachePerColumnLimit {
		return nil
	}
	if rows >= 1024 {
		if estimated+80 > columnCachePerColumnLimit {
			return nil
		}
		return &cachedColumn{codes: make([]uint32, rows), kind: make([]byte, rows), dictionary: []string{""}, lookup: map[string]uint32{"": 0}, lookupBytes: 64, bytes: estimated + 80}
	}
	return &cachedColumn{values: make([]string, rows), kind: make([]byte, rows), bytes: estimated}
}

func writeColumnCache(cache *cachedColumn, row int, cell CellData, exists bool) *cachedColumn {
	if cache == nil {
		return nil
	}
	if !exists {
		return cache
	}
	value := filterValue(cell)
	if cache.codes != nil {
		code, ok := cache.lookup[value]
		if !ok {
			if cache.bytes+int64(len(value))+80 > columnCachePerColumnLimit {
				return nil
			}
			code = uint32(len(cache.dictionary))
			cache.lookup[value] = code
			cache.dictionary = append(cache.dictionary, value)
			cache.bytes += int64(len(value)) + 80
			cache.lookupBytes += 64
		}
		cache.codes[row] = code
		if len(cache.dictionary) > 4096 {
			flatBytes := int64(len(cache.kind))*17 + cache.rawBytes
			for _, text := range cache.dictionary {
				flatBytes += int64(len(text))
			}
			// Check before expanding the full column, not after a large
			// allocation that would immediately be discarded.
			if flatBytes > columnCachePerColumnLimit {
				return nil
			}
			cache.values = make([]string, len(cache.kind))
			cache.bytes = flatBytes
			for i := 0; i <= row; i++ {
				cache.values[i] = cache.dictionary[cache.codes[i]]
			}
			cache.codes = nil
			cache.dictionary = nil
			cache.lookup = nil
			cache.lookupBytes = 0
		}
	} else {
		if cache.bytes+int64(len(value)) > columnCachePerColumnLimit {
			return nil
		}
		cache.bytes += int64(len(value))
		cache.values[row] = value
	}
	if isTextCell(cell) {
		cache.kind[row] = 2
	} else if cell.Type == "" || cell.Type == "n" {
		cache.kind[row] = 3
		if cell.Raw != "" && cell.Raw != value {
			additional := int64(len(cell.Raw)) + 64
			if cache.raw == nil {
				additional += 64
			}
			if cache.bytes+additional > columnCachePerColumnLimit {
				return nil
			}
			if cache.raw == nil {
				cache.raw = make(map[int]string)
				cache.bytes += 64
				cache.rawBytes += 64
			}
			cache.raw[row] = cell.Raw
			cache.bytes += int64(len(cell.Raw)) + 64
			cache.rawBytes += int64(len(cell.Raw)) + 64
		}
	} else {
		cache.kind[row] = 1
	}
	if cache.bytes > columnCachePerColumnLimit {
		return nil
	}
	return cache
}

// In a cache hit we materialize only the fields used by compiledFilterRule.matches
// and sortValue, never a formula or style. Numeric raw differences are retained
// so a warm query sorts dates/rounded amounts identically to a cold scan.
func cacheCell(v *cachedColumn, row int) (CellData, bool) {
	if v.kind[row] == 0 {
		return CellData{}, false
	}
	cell := CellData{Display: v.valueAt(row)}
	switch v.kind[row] {
	case 2:
		cell.Type = "s"
	case 3:
		cell.Type = "n"
		cell.Raw = cell.Display
		if raw, ok := v.raw[row]; ok {
			cell.Raw = raw
		}
	default:
		cell.Type = "cachedValue"
	}
	return cell, true
}

// writeColumnCacheBytes records a cell directly from borrowed record bytes
// (such as ELNROW03 dense text rows or general-format XLSX cells) without
// allocating a string when the value is already present in the column dictionary.
func writeColumnCacheBytes(cache *cachedColumn, row int, raw []byte, kind byte) *cachedColumn {
	if cache == nil {
		return nil
	}
	if len(raw) == 0 {
		if cache.codes != nil {
			cache.codes[row] = 0
		} else {
			cache.values[row] = ""
		}
		cache.kind[row] = kind
		return cache
	}
	if cache.codes != nil {
		code, ok := cache.lookup[string(raw)]
		if !ok {
			if cache.bytes+int64(len(raw))+80 > columnCachePerColumnLimit {
				return nil
			}
			value := string(raw)
			code = uint32(len(cache.dictionary))
			cache.lookup[value] = code
			cache.dictionary = append(cache.dictionary, value)
			cache.bytes += int64(len(value)) + 80
			cache.lookupBytes += 64
		}
		cache.codes[row] = code
		if len(cache.dictionary) > 4096 {
			flatBytes := int64(len(cache.kind))*17 + cache.rawBytes
			for _, text := range cache.dictionary {
				flatBytes += int64(len(text))
			}
			if flatBytes > columnCachePerColumnLimit {
				return nil
			}
			cache.values = make([]string, len(cache.kind))
			cache.bytes = flatBytes
			for i := 0; i <= row; i++ {
				cache.values[i] = cache.dictionary[cache.codes[i]]
			}
			cache.codes = nil
			cache.dictionary = nil
			cache.lookup = nil
			cache.lookupBytes = 0
		}
	} else {
		if cache.bytes+int64(len(raw)) > columnCachePerColumnLimit {
			return nil
		}
		cache.bytes += int64(len(raw))
		cache.values[row] = string(raw)
	}
	cache.kind[row] = kind
	if cache.bytes > columnCachePerColumnLimit {
		return nil
	}
	return cache
}

// chunkColumnDict accumulates a bounded low-cardinality dictionary for one
// contiguous row range during a parallel filter scan. High-cardinality columns
// (> 4096 distinct keys) abort locally without allocating flat string slices.
type chunkColumnDict struct {
	start       int
	codes       []uint32
	kind        []byte
	dictionary  []string
	lookup      map[string]uint32
	raw         map[int]string
	rawBytes    int64
	dictBytes   int64
	aborted     bool
	local       bool
	sharedAbort *atomic.Bool
	// Optional worker-local fast tables (cleared before publishing).
	sstCache  []uint32             // sstID -> localCode+1 for O(1) SST caching
	textRules []compiledFilterRule // rules targeting this column (text-mode eval)
	codePass  []uint8              // per-local-code combined pass (1) / fail (0) for text cells
	fastCache [256]uint32          // direct-mapped hash(raw) -> localCode (0 = empty slot)
}

func newChunkColumnDict(start, end int, textRules []compiledFilterRule, target *cachedColumn) *chunkColumnDict {
	return newChunkColumnDictWithAbort(start, end, textRules, target, nil)
}

func newChunkColumnDictWithAbort(start, end int, textRules []compiledFilterRule, target *cachedColumn, sharedAbort *atomic.Bool) *chunkColumnDict {
	if sharedAbort != nil && sharedAbort.Load() {
		return nil
	}
	var codes []uint32
	var kind []byte
	local := false
	if target != nil {
		codes = target.codes[start:end:end]
		kind = target.kind[start:end:end]
	} else {
		n := end - start
		codes = make([]uint32, n)
		kind = make([]byte, n)
		local = true
	}
	d := &chunkColumnDict{
		start:       start,
		codes:       codes,
		kind:        kind,
		dictionary:  []string{""},
		lookup:      map[string]uint32{"": 0},
		local:       local,
		sharedAbort: sharedAbort,
	}
	if len(textRules) > 0 {
		d.textRules = textRules
		pass0 := uint8(1)
		for ri := range textRules {
			rule := &textRules[ri]
			if !rule.matchesBytes(nil, true, false) {
				pass0 = 0
				break
			}
		}
		d.codePass = []uint8{pass0}
	}
	return d
}

func (d *chunkColumnDict) finishWorkerScratch() {
	if d == nil {
		return
	}
	d.lookup = nil
	d.sstCache = nil
	d.textRules = nil
	d.codePass = nil
}

func (d *chunkColumnDict) abort() {
	d.aborted = true
	if d.sharedAbort != nil {
		d.sharedAbort.Store(true)
	}
	d.codes = nil
	d.kind = nil
	d.dictionary = nil
	d.lookup = nil
	d.raw = nil
	d.sstCache = nil
	d.textRules = nil
	d.codePass = nil
	d.fastCache = [256]uint32{}
}

func (d *chunkColumnDict) evalTextRulesBytes(raw []byte) uint8 {
	for ri := range d.textRules {
		rule := &d.textRules[ri]
		if !rule.matchesBytes(raw, true, true) {
			return 0
		}
	}
	return 1
}

func (d *chunkColumnDict) evalTextRulesStr(val string) uint8 {
	cell := CellData{Display: val, Raw: val, Type: "s"}
	for ri := range d.textRules {
		rule := &d.textRules[ri]
		if !rule.matches(cell, true) {
			return 0
		}
	}
	return 1
}

func (d *chunkColumnDict) writeRawBytes(pos int, raw []byte, kind byte) {
	if d == nil || d.aborted {
		return
	}
	rel := pos - d.start
	if len(raw) == 0 {
		d.codes[rel] = 0
		d.kind[rel] = kind
		return
	}
	h := (uint32(raw[0])*31 + uint32(raw[len(raw)>>1])*17 + uint32(raw[len(raw)-1])*13 + uint32(len(raw))*7) & 255
	code := d.fastCache[h]
	if code == 0 || int(code) >= len(d.dictionary) || len(d.dictionary[code]) != len(raw) || d.dictionary[code] != string(raw) {
		var ok bool
		code, ok = d.lookup[string(raw)]
		if !ok {
			if len(d.dictionary) >= 4096 || d.dictBytes+int64(len(raw))+80 > columnCachePerColumnLimit/4 {
				d.abort()
				return
			}
			val := string(raw)
			code = uint32(len(d.dictionary))
			d.lookup[val] = code
			d.dictionary = append(d.dictionary, val)
			d.dictBytes += int64(len(val)) + 80
			if len(d.textRules) > 0 {
				d.codePass = append(d.codePass, d.evalTextRulesBytes(raw))
			}
		}
		d.fastCache[h] = code
	}
	d.codes[rel] = code
	d.kind[rel] = kind
}

// writeTextBytesAndMatch records a text cell into the chunk dictionary and
// returns the cached combined pass/fail for all text rules on this column.
// Each unique string is evaluated at most once per chunk.
// Kept small so the direct-mapped cache-hit fast path inlines into hot scans.
func (d *chunkColumnDict) writeTextBytesAndMatch(pos int, raw []byte, exists bool) (matched, decided bool) {
	if d == nil || d.aborted {
		return false, false
	}
	if !exists || len(raw) == 0 {
		if exists {
			rel := pos - d.start
			d.codes[rel] = 0
			d.kind[rel] = 2
		}
		if len(d.codePass) > 0 {
			return d.codePass[0] != 0, true
		}
		return false, false
	}
	h := (uint32(raw[0])*31 + uint32(raw[len(raw)>>1])*17 + uint32(raw[len(raw)-1])*13 + uint32(len(raw))*7) & 255
	code := d.fastCache[h]
	if code != 0 && int(code) < len(d.dictionary) && d.dictionary[code] == string(raw) {
		rel := pos - d.start
		d.codes[rel] = code
		d.kind[rel] = 2
		if len(d.codePass) > 0 {
			return d.codePass[code] != 0, true
		}
		return false, false
	}
	return d.writeTextBytesAndMatchSlow(pos, raw, h)
}

func (d *chunkColumnDict) writeTextBytesAndMatchSlow(pos int, raw []byte, h uint32) (matched, decided bool) {
	code, ok := d.lookup[string(raw)]
	if !ok {
		if len(d.dictionary) >= 4096 || d.dictBytes+int64(len(raw))+80 > columnCachePerColumnLimit/4 {
			d.abort()
			return false, false
		}
		val := string(raw)
		code = uint32(len(d.dictionary))
		d.lookup[val] = code
		d.dictionary = append(d.dictionary, val)
		d.dictBytes += int64(len(val)) + 80
		if len(d.textRules) > 0 {
			d.codePass = append(d.codePass, d.evalTextRulesBytes(raw))
		}
	}
	d.fastCache[h] = code
	rel := pos - d.start
	d.codes[rel] = code
	d.kind[rel] = 2
	if len(d.codePass) > 0 {
		return d.codePass[code] != 0, true
	}
	return false, false
}

// writeSSTCell records an XLSX shared-string cell using an O(1) local SST-ID
// table when sstID < 4096, avoiding per-row string map hashing.
func (d *chunkColumnDict) writeSSTCell(pos, sstID int, value string) {
	if d == nil || d.aborted {
		return
	}
	rel := pos - d.start
	if sstID >= 0 && sstID < 4096 {
		if sstID < len(d.sstCache) {
			if c := d.sstCache[sstID]; c != 0 {
				d.codes[rel] = c - 1
				d.kind[rel] = 2
				return
			}
		} else {
			newLen := max(64, sstID+1)
			if newLen < len(d.sstCache)*2 {
				newLen = min(4096, len(d.sstCache)*2)
			}
			grown := make([]uint32, newLen)
			copy(grown, d.sstCache)
			d.sstCache = grown
		}
	}
	code, ok := d.lookup[value]
	if !ok {
		if len(d.dictionary) >= 4096 || d.dictBytes+int64(len(value))+80 > columnCachePerColumnLimit/4 {
			d.abort()
			return
		}
		code = uint32(len(d.dictionary))
		d.lookup[value] = code
		d.dictionary = append(d.dictionary, value)
		d.dictBytes += int64(len(value)) + 80
		if len(d.textRules) > 0 {
			d.codePass = append(d.codePass, d.evalTextRulesStr(value))
		}
	}
	if sstID >= 0 && sstID < len(d.sstCache) {
		d.sstCache[sstID] = code + 1
	}
	d.codes[rel] = code
	d.kind[rel] = 2
}

func (d *chunkColumnDict) writeCell(pos int, cell CellData, exists bool) {
	if d == nil || d.aborted || !exists {
		return
	}
	value := filterValue(cell)
	code, ok := d.lookup[value]
	if !ok {
		if len(d.dictionary) >= 4096 || d.dictBytes+int64(len(value))+80 > columnCachePerColumnLimit/4 {
			d.abort()
			return
		}
		code = uint32(len(d.dictionary))
		d.lookup[value] = code
		d.dictionary = append(d.dictionary, value)
		d.dictBytes += int64(len(value)) + 80
		if len(d.textRules) > 0 {
			d.codePass = append(d.codePass, d.evalTextRulesStr(value))
		}
	}
	rel := pos - d.start
	d.codes[rel] = code
	if isTextCell(cell) {
		d.kind[rel] = 2
	} else if cell.Type == "" || cell.Type == "n" {
		d.kind[rel] = 3
		if cell.Raw != "" && cell.Raw != value {
			if len(d.raw) >= 4096 || d.rawBytes+int64(len(cell.Raw))+64 > columnCachePerColumnLimit/4 {
				d.abort()
				return
			}
			if d.raw == nil {
				d.raw = make(map[int]string)
			}
			d.raw[pos] = cell.Raw
			d.rawBytes += int64(len(cell.Raw)) + 64
		}
	} else {
		d.kind[rel] = 1
	}
}

func mergeChunkColumnDicts(out *cachedColumn, chunks []*chunkColumnDict) *cachedColumn {
	if out == nil {
		return nil
	}
	for _, ch := range chunks {
		if ch == nil || ch.aborted {
			return nil
		}
	}
	lookup := map[string]uint32{"": 0}
	var remap []uint32
	for _, ch := range chunks {
		if cap(remap) < len(ch.dictionary) {
			remap = make([]uint32, len(ch.dictionary))
		} else {
			remap = remap[:len(ch.dictionary)]
		}
		remap[0] = 0
		identity := true
		for localCode := 1; localCode < len(ch.dictionary); localCode++ {
			val := ch.dictionary[localCode]
			globalCode, ok := lookup[val]
			if !ok {
				if len(out.dictionary) >= 4096 || out.bytes+int64(len(val))+16 > columnCachePerColumnLimit {
					return nil
				}
				globalCode = uint32(len(out.dictionary))
				lookup[val] = globalCode
				out.dictionary = append(out.dictionary, val)
				out.bytes += int64(len(val)) + 16
			}
			remap[localCode] = globalCode
			if uint32(localCode) != globalCode {
				identity = false
			}
		}
		if ch.local {
			copy(out.kind[ch.start:ch.start+len(ch.kind)], ch.kind)
			if identity {
				copy(out.codes[ch.start:ch.start+len(ch.codes)], ch.codes)
			} else {
				dst := out.codes[ch.start : ch.start+len(ch.codes)]
				for i, code := range ch.codes {
					dst[i] = remap[code]
				}
			}
		} else if !identity {
			for i, code := range ch.codes {
				ch.codes[i] = remap[code]
			}
		}
		for pos, raw := range ch.raw {
			additional := int64(len(raw)) + 64
			if out.raw == nil {
				additional += 64
			}
			if out.bytes+additional > columnCachePerColumnLimit {
				return nil
			}
			if out.raw == nil {
				out.raw = make(map[int]string, len(ch.raw))
				out.bytes += 64
				out.rawBytes += 64
			}
			out.raw[pos] = raw
			out.bytes += int64(len(raw)) + 64
			out.rawBytes += int64(len(raw)) + 64
		}
	}
	if out.bytes > columnCachePerColumnLimit {
		return nil
	}
	return out
}
