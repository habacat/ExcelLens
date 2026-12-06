package rowindex

import (
	"context"
	"errors"
	"math"
	"math/big"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"excellens/internal/sourceview"
)

type SortKey = sourceview.SortKey

type SortValue struct {
	Text      string
	Folded    string
	Number    float64
	IsNumber  bool
	IsPercent bool
}

// A narrow row record indexes a tightly-packed, contiguous comparison-key
// buffer. One-key sorts no longer reserve four unused keys per row.
type sortItem struct {
	index  int
	offset int
}

// numSortItem is a compact 16-byte record used for single-key plain numeric
// chunks so sorting stays in L1/L2 cache and only touches SortValue on ties.
type numSortItem struct {
	num    float64
	index  int32
	offset int32
}

const sortMergeFanIn = 16

const sortItemMemory = int64(unsafe.Sizeof(sortItem{}))
const sortValueMemory = int64(unsafe.Sizeof(SortValue{}))
const sortReaderMemory int64 = 8 << 10 // scratch, reader and heap metadata

type sortRecord struct {
	index  int
	values []SortValue
}

func ExactNumericRat(value string) (*big.Rat, bool) {
	s := strings.TrimSpace(value)
	negative := false
	if len(s) >= 2 && s[0] == '(' && s[len(s)-1] == ')' {
		negative = true
		s = strings.TrimSpace(s[1 : len(s)-1])
	}
	s = strings.ReplaceAll(s, ",", "")
	s = strings.ReplaceAll(s, "￥", "")
	s = strings.ReplaceAll(s, "¥", "")
	s = strings.ReplaceAll(s, "$", "")
	s = strings.ReplaceAll(s, "元", "")
	s = strings.ReplaceAll(s, "人民币", "")
	s = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(s), "%"))
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		return nil, false
	}
	if negative {
		r.Neg(r)
	}
	return r, true
}

var sortRatHundred = big.NewRat(100, 1)

func hasPercentSuffix(s string) bool {
	n := len(s)
	if n == 0 {
		return false
	}
	last := s[n-1]
	if last == '%' {
		return true
	}
	if last > ' ' && last < 0x80 && last != ')' {
		return false
	}
	t := strings.TrimSpace(s)
	if len(t) >= 2 && t[0] == '(' && t[len(t)-1] == ')' {
		t = strings.TrimSpace(t[1 : len(t)-1])
	}
	return strings.HasSuffix(t, "%")
}

func compareSortNumericTie(a, b string, pa, pb bool) int {
	if a == b {
		return 0
	}
	ar, aok := ExactNumericRat(a)
	br, bok := ExactNumericRat(b)
	if aok && bok {
		if pa {
			ar.Quo(ar, sortRatHundred)
		}
		if pb {
			br.Quo(br, sortRatHundred)
		}
		return ar.Cmp(br)
	}
	return 0
}

func CompareSortNumeric(a, b string, af, bf float64) int {
	pa, pb := hasPercentSuffix(a), hasPercentSuffix(b)
	if !pa && !pb {
		if af < bf {
			return -1
		}
		if af > bf {
			return 1
		}
		return compareSortNumericTie(a, b, false, false)
	}
	// Percent scaling can introduce a second floating-point rounding. Resolve
	// close scaled values exactly as well as ordinary float ties.
	magnitude := math.Max(math.Abs(af), math.Abs(bf))
	closeScaled := math.Abs(af-bf) <= 8*(math.Nextafter(magnitude, math.Inf(1))-magnitude)
	if af < bf && !closeScaled {
		return -1
	}
	if af > bf && !closeScaled {
		return 1
	}
	return compareSortNumericTie(a, b, pa, pb)
}

// CompareSortNumericValues compares two numeric SortValues without reading
// their backing strings on the hot path when neither value carries a percent
// suffix and float64 values differ.
func CompareSortNumericValues(a, b SortValue) int {
	return compareSortNumericValuesPtr(&a, &b)
}

func compareSortNumericValuesPtr(a, b *SortValue) int {
	if !a.IsPercent && !b.IsPercent {
		if a.Number < b.Number {
			return -1
		}
		if a.Number > b.Number {
			return 1
		}
		return compareSortNumericTie(a.Text, b.Text, hasPercentSuffix(a.Text), hasPercentSuffix(b.Text))
	}
	magnitude := math.Max(math.Abs(a.Number), math.Abs(b.Number))
	closeScaled := math.Abs(a.Number-b.Number) <= 8*(math.Nextafter(magnitude, math.Inf(1))-magnitude)
	if a.Number < b.Number && !closeScaled {
		return -1
	}
	if a.Number > b.Number && !closeScaled {
		return 1
	}
	return compareSortNumericTie(a.Text, b.Text, a.IsPercent || hasPercentSuffix(a.Text), b.IsPercent || hasPercentSuffix(b.Text))
}

// CompareSortValues compares two multi-key SortValue slices according to keys.
// Categories stay in place when descending: blanks last, numbers before text,
// then the chosen direction within a category. Full ties return 0.
func CompareSortValues(a, b []SortValue, keys []SortKey) int {
	for k, key := range keys {
		x, y := &a[k], &b[k]
		if x.Text == "" || y.Text == "" {
			if x.Text != y.Text {
				if x.Text == "" {
					return 1
				}
				return -1
			}
			continue
		}
		if x.IsNumber != y.IsNumber {
			if x.IsNumber {
				return -1
			}
			return 1
		}
		var cmp int
		if x.IsNumber {
			cmp = compareSortNumericValuesPtr(x, y)
		} else if key.Mode == "natural" {
			cmp = CompareNaturalText(x.Folded, y.Folded)
		} else {
			cmp = strings.Compare(x.Folded, y.Folded)
		}
		if key.Descending {
			cmp = -cmp
		}
		if cmp != 0 {
			return cmp
		}
	}
	return 0
}

// The same comparator is used for resident chunks, run validation and merge
// heads. Categories stay in place when descending: blanks last, numbers before
// text, then the chosen direction within a category. Source order breaks ties.
func compareSortRecords(a, b sortRecord, keys []SortKey) int {
	if cmp := CompareSortValues(a.values, b.values, keys); cmp != 0 {
		return cmp
	}
	if a.index < b.index {
		return -1
	}
	if a.index > b.index {
		return 1
	}
	return 0
}

// ASCII digit runs compare without integer/float conversion or loss of leading
// zeros. Equal runs (2 and 0002) continue at the suffix; full ties keep source
// order. Other text uses the existing case-folded lexical ordering.
func CompareNaturalText(a, b string) int {
	for i, j := 0, 0; ; {
		if i == len(a) || j == len(b) {
			return strings.Compare(a[i:], b[j:])
		}
		if a[i] >= '0' && a[i] <= '9' && b[j] >= '0' && b[j] <= '9' {
			ai, bj := i, j
			for i < len(a) && a[i] >= '0' && a[i] <= '9' {
				i++
			}
			for j < len(b) && b[j] >= '0' && b[j] <= '9' {
				j++
			}
			for ai < i && a[ai] == '0' {
				ai++
			}
			for bj < j && b[bj] == '0' {
				bj++
			}
			if i-ai != j-bj {
				if i-ai < j-bj {
					return -1
				}
				return 1
			}
			if cmp := strings.Compare(a[ai:i], b[bj:j]); cmp != 0 {
				return cmp
			}
			continue
		}
		if a[i] != b[j] {
			if a[i] < b[j] {
				return -1
			}
			return 1
		}
		i++
		j++
	}
}

func SortValueBytes(key SortValue) int64 {
	n := int64(len(key.Text))
	if key.Folded != key.Text {
		n += int64(len(key.Folded))
	}
	return n
}

func sortRecordBytes(values []SortValue) int64 {
	n := int64(8 + len(values)*17) // record length, source index, key metadata
	for _, key := range values {
		n += SortValueBytes(key)
	}
	return n
}

func sortValueStorageBytes(key SortValue) int64 {
	// Cover allocation size classes as well as the literal UTF-8 bytes.
	charge := func(n int) int64 {
		if n == 0 {
			return 0
		}
		return int64(n) + int64(n)/4 + 16
	}
	n := charge(len(key.Text))
	if key.Folded != key.Text {
		n += charge(len(key.Folded))
	}
	return n
}

type RowSorter struct {
	dir          string
	sourceRows   int
	keys         []SortKey
	budget       int64
	maxRecord    int64
	bufferBytes  int
	quota        *QueryQuota
	items        []sortItem
	values       []SortValue
	scratch      []sortItem
	numItems     []numSortItem
	numScratch   []numSortItem
	stringBytes  int64
	count        int
	addedToChunk int
	plainNumeric bool
	last         int
	runs         []*sortRun
	files        map[*QueryFile]struct{}
	prepared     bool
	finished     bool
}

func NewRowSorter(dir string, sourceRows int, keys []SortKey, budget int64, quota *QueryQuota) (*RowSorter, error) {
	if quota == nil {
		quota = &processQueryQuota
	}
	if sourceRows < 0 || len(keys) == 0 || len(keys) > 5 || budget < 32<<10 {
		return nil, errors.New("排序容量无效")
	}
	buffer := int(min(int64(64<<10), budget/64))
	perRow := sortItemMemory + int64(len(keys))*sortValueMemory
	// Two runs must always fit, including both reader key buffers and I/O.
	maxRecord := budget/5 - int64(buffer)*2 - perRow*2 - sortReaderMemory/2 - int64(len(keys))*64
	return &RowSorter{dir: dir, sourceRows: sourceRows, keys: append([]SortKey(nil), keys...), budget: budget, maxRecord: maxRecord,
		bufferBytes: buffer, quota: quota, last: -1, files: make(map[*QueryFile]struct{})}, nil
}

func (s *RowSorter) MaxRecord() int64 { return s.maxRecord }

func (s *RowSorter) Abort() {
	for file := range s.files {
		_ = file.Discard()
		delete(s.files, file)
	}
	s.scratch, s.numItems, s.numScratch = nil, nil, nil
}

func (s *RowSorter) forget(file *QueryFile) error {
	err := file.Discard()
	delete(s.files, file) // failed deletions remain charged in the quota registry
	return err
}

func (s *RowSorter) chunkRecord(item sortItem) sortRecord {
	return sortRecord{index: item.index, values: s.values[item.offset : item.offset+len(s.keys)]}
}

// Explicit capacity growth accounts for old and new backing arrays together.
// A chunk spills before either string storage or metadata reaches the budget.
func (s *RowSorter) grow(incoming int64) bool {
	perRow := sortItemMemory + int64(len(s.keys))*sortValueMemory
	capacity := min(s.sourceRows, int(s.budget/3/perRow), max(64, cap(s.items)*2))
	if capacity <= cap(s.items) || int64(capacity+cap(s.items))*perRow+s.stringBytes+incoming > s.budget {
		return false
	}
	items := make([]sortItem, len(s.items), capacity)
	values := make([]SortValue, len(s.values), capacity*len(s.keys))
	copy(items, s.items)
	copy(values, s.values)
	s.items, s.values = items, values
	return true
}

func (s *RowSorter) Add(ctx context.Context, position int, values []SortValue) error {
	if s.count&4095 == 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if s.finished || position <= s.last || position >= s.sourceRows || len(values) != len(s.keys) {
		return errors.New("排序源位置或比较键无效")
	}
	rowBytes := sortRecordBytes(values)
	if rowBytes > s.maxRecord {
		return errors.New("单行排序比较键过长，请减少排序列；此次排序未发布结果")
	}
	var stringsSize int64
	for _, key := range values {
		stringsSize += sortValueStorageBytes(key)
	}
	metadata := int64(cap(s.items)) * (sortItemMemory + int64(len(s.keys))*sortValueMemory)
	if len(s.items) > 0 && metadata+s.stringBytes+stringsSize > s.budget {
		if err := s.spill(ctx); err != nil {
			return err
		}
	}
	if len(s.items) == cap(s.items) && !s.grow(stringsSize) {
		if err := s.spill(ctx); err != nil {
			return err
		}
		if cap(s.items) == 0 && !s.grow(stringsSize) {
			return errors.New("排序比较键超过内存预算")
		}
	}
	base := len(s.values)
	s.items = append(s.items, sortItem{index: position, offset: base})
	s.values = append(s.values, values...)
	for k := range values {
		v := &s.values[base+k]
		if v.IsNumber && !v.IsPercent && hasPercentSuffix(v.Text) {
			v.IsPercent = true
		}
	}
	if s.addedToChunk == 0 {
		s.plainNumeric = len(s.keys) == 1
	}
	if s.plainNumeric {
		v := &s.values[base]
		if !v.IsNumber || v.IsPercent || v.Text == "" || math.IsNaN(v.Number) {
			s.plainNumeric = false
		}
	}
	s.addedToChunk++
	s.stringBytes += stringsSize
	s.last = position
	s.count++
	return nil
}

type sortCancelled struct{ err error }

const (
	parallelSortMinItems  = 8192
	parallelSortChunkMin  = 4096
	parallelSortMaxWorker = 16
	parallelMergeMinItems = 16384
)

func compareNumItemTie(vals []SortValue, desc bool, a, b numSortItem) int {
	x, y := &vals[a.offset], &vals[b.offset]
	if cmp := compareSortNumericTie(x.Text, y.Text, false, false); cmp != 0 {
		if desc {
			return -cmp
		}
		return cmp
	}
	if a.index < b.index {
		return -1
	}
	if a.index > b.index {
		return 1
	}
	return 0
}

func compareNumItemAsc(vals []SortValue, a, b numSortItem) int {
	if a.num < b.num {
		return -1
	}
	if a.num > b.num {
		return 1
	}
	return compareNumItemTie(vals, false, a, b)
}

func compareNumItemDesc(vals []SortValue, a, b numSortItem) int {
	if a.num > b.num {
		return -1
	}
	if a.num < b.num {
		return 1
	}
	return compareNumItemTie(vals, true, a, b)
}

// compareSingleItem compares by pointer to eliminate 48-byte SortValue copies
// on every comparison inside slices.SortFunc and merge loops.
func compareSingleItem(vals []SortValue, desc, natural bool, a, b sortItem) int {
	x, y := &vals[a.offset], &vals[b.offset]
	if x.IsNumber && y.IsNumber && !x.IsPercent && !y.IsPercent && x.Text != "" && y.Text != "" {
		if x.Number < y.Number {
			if desc {
				return 1
			}
			return -1
		}
		if x.Number > y.Number {
			if desc {
				return -1
			}
			return 1
		}
	}
	return compareSingleItemSlow(x, y, desc, natural, a.index, b.index)
}

func compareSingleItemSlow(x, y *SortValue, desc, natural bool, aIdx, bIdx int) int {
	if x.Text == "" || y.Text == "" {
		if x.Text != y.Text {
			if x.Text == "" {
				return 1
			}
			return -1
		}
	} else if x.IsNumber != y.IsNumber {
		if x.IsNumber {
			return -1
		}
		return 1
	} else {
		var cmp int
		if x.IsNumber {
			cmp = compareSortNumericValuesPtr(x, y)
		} else if natural {
			cmp = CompareNaturalText(x.Folded, y.Folded)
		} else {
			cmp = strings.Compare(x.Folded, y.Folded)
		}
		if desc {
			cmp = -cmp
		}
		if cmp != 0 {
			return cmp
		}
	}
	if aIdx < bIdx {
		return -1
	}
	if aIdx > bIdx {
		return 1
	}
	return 0
}

func compareMultiItem(vals []SortValue, keys []SortKey, a, b sortItem) int {
	for k, key := range keys {
		x, y := &vals[a.offset+k], &vals[b.offset+k]
		if x.Text == "" || y.Text == "" {
			if x.Text != y.Text {
				if x.Text == "" {
					return 1
				}
				return -1
			}
			continue
		}
		if x.IsNumber != y.IsNumber {
			if x.IsNumber {
				return -1
			}
			return 1
		}
		var cmp int
		if x.IsNumber {
			cmp = compareSortNumericValuesPtr(x, y)
		} else if key.Mode == "natural" {
			cmp = CompareNaturalText(x.Folded, y.Folded)
		} else {
			cmp = strings.Compare(x.Folded, y.Folded)
		}
		if key.Descending {
			cmp = -cmp
		}
		if cmp != 0 {
			return cmp
		}
	}
	if a.index < b.index {
		return -1
	}
	if a.index > b.index {
		return 1
	}
	return 0
}

func mergeSeqNum(vals []SortValue, desc bool, a, b, dst []numSortItem, checkCancel func()) {
	i, j, k := 0, 0, 0
	comparisons := 0
	if !desc {
		for i < len(a) && j < len(b) {
			comparisons++
			if comparisons&4095 == 0 {
				checkCancel()
			}
			ai, bj := a[i], b[j]
			if ai.num < bj.num || (ai.num == bj.num && compareNumItemTie(vals, false, ai, bj) <= 0) {
				dst[k] = ai
				i++
			} else {
				dst[k] = bj
				j++
			}
			k++
		}
	} else {
		for i < len(a) && j < len(b) {
			comparisons++
			if comparisons&4095 == 0 {
				checkCancel()
			}
			ai, bj := a[i], b[j]
			if ai.num > bj.num || (ai.num == bj.num && compareNumItemTie(vals, true, ai, bj) <= 0) {
				dst[k] = ai
				i++
			} else {
				dst[k] = bj
				j++
			}
			k++
		}
	}
	k += copy(dst[k:], a[i:])
	copy(dst[k:], b[j:])
}

func mergeSeqSingle(vals []SortValue, desc, natural bool, a, b, dst []sortItem, checkCancel func()) {
	i, j, k := 0, 0, 0
	comparisons := 0
	for i < len(a) && j < len(b) {
		comparisons++
		if comparisons&4095 == 0 {
			checkCancel()
		}
		if compareSingleItem(vals, desc, natural, a[i], b[j]) <= 0 {
			dst[k] = a[i]
			i++
		} else {
			dst[k] = b[j]
			j++
		}
		k++
	}
	k += copy(dst[k:], a[i:])
	copy(dst[k:], b[j:])
}

func mergeSeqMulti(vals []SortValue, keys []SortKey, a, b, dst []sortItem, checkCancel func()) {
	i, j, k := 0, 0, 0
	comparisons := 0
	for i < len(a) && j < len(b) {
		comparisons++
		if comparisons&4095 == 0 {
			checkCancel()
		}
		if compareMultiItem(vals, keys, a[i], b[j]) <= 0 {
			dst[k] = a[i]
			i++
		} else {
			dst[k] = b[j]
			j++
		}
		k++
	}
	k += copy(dst[k:], a[i:])
	copy(dst[k:], b[j:])
}

func (s *RowSorter) sortChunkPlainNumeric(ctx context.Context, workers int, desc bool) (err error) {
	s.scratch = nil
	n := len(s.items)
	vals := s.values
	if cap(s.numItems) < n {
		s.numItems = make([]numSortItem, n)
	}
	numItems := s.numItems[:n]
	for i, it := range s.items {
		numItems[i] = numSortItem{
			num:    vals[it.offset].Number,
			index:  int32(it.index),
			offset: int32(it.offset),
		}
	}

	if workers <= 1 {
		defer func() {
			if failure := recover(); failure != nil {
				if cancelled, ok := failure.(sortCancelled); ok {
					err = cancelled.err
				} else {
					panic(failure)
				}
			}
		}()
		comparisons := 0
		if !desc {
			slices.SortFunc(numItems, func(a, b numSortItem) int {
				comparisons++
				if comparisons&4095 == 0 && ctx.Err() != nil {
					panic(sortCancelled{ctx.Err()})
				}
				return compareNumItemAsc(vals, a, b)
			})
		} else {
			slices.SortFunc(numItems, func(a, b numSortItem) int {
				comparisons++
				if comparisons&4095 == 0 && ctx.Err() != nil {
					panic(sortCancelled{ctx.Err()})
				}
				return compareNumItemDesc(vals, a, b)
			})
		}
		for i, it := range numItems {
			s.items[i] = sortItem{index: int(it.index), offset: int(it.offset)}
		}
		return ctx.Err()
	}

	var (
		cancelled atomic.Bool
		errMu     sync.Mutex
		cancelErr error
		panicVal  any
	)
	checkCancel := func() {
		if cancelled.Load() {
			panic(sortCancelled{})
		}
		errMu.Lock()
		if cancelErr != nil {
			errMu.Unlock()
			panic(sortCancelled{})
		}
		if cerr := ctx.Err(); cerr != nil {
			cancelErr = cerr
			cancelled.Store(true)
			errMu.Unlock()
			panic(sortCancelled{})
		}
		errMu.Unlock()
	}
	runGuarded := func(fn func()) {
		defer func() {
			if failure := recover(); failure != nil {
				if _, ok := failure.(sortCancelled); ok {
					return
				}
				errMu.Lock()
				if panicVal == nil {
					panicVal = failure
				}
				cancelled.Store(true)
				errMu.Unlock()
			}
		}()
		fn()
	}

	runs := make([][2]int, workers)
	for w := 0; w < workers; w++ {
		runs[w] = [2]int{(w * n) / workers, ((w + 1) * n) / workers}
	}

	sortSlice := func(slice []numSortItem) {
		comparisons := 0
		if !desc {
			slices.SortFunc(slice, func(a, b numSortItem) int {
				comparisons++
				if comparisons&4095 == 0 {
					checkCancel()
				}
				return compareNumItemAsc(vals, a, b)
			})
		} else {
			slices.SortFunc(slice, func(a, b numSortItem) int {
				comparisons++
				if comparisons&4095 == 0 {
					checkCancel()
				}
				return compareNumItemDesc(vals, a, b)
			})
		}
	}

	var wg sync.WaitGroup
	for w := 1; w < workers; w++ {
		seg := numItems[runs[w][0]:runs[w][1]]
		wg.Add(1)
		go func(slice []numSortItem) {
			defer wg.Done()
			runGuarded(func() { sortSlice(slice) })
		}(seg)
	}
	runGuarded(func() { sortSlice(numItems[runs[0][0]:runs[0][1]]) })
	wg.Wait()
	if panicVal != nil {
		panic(panicVal)
	}
	if cancelled.Load() {
		return cancelErr
	}

	var mergePar func(a, b, dst []numSortItem, budget int)
	mergePar = func(a, b, dst []numSortItem, budget int) {
		if len(a) == 0 {
			copy(dst, b)
			return
		}
		if len(b) == 0 {
			copy(dst, a)
			return
		}
		if budget <= 1 || len(a)+len(b) < parallelMergeMinItems {
			mergeSeqNum(vals, desc, a, b, dst, checkCancel)
			return
		}
		if len(a) < len(b) {
			a, b = b, a
		}
		mid := len(a) / 2
		pivot := a[mid]
		lo, hi := 0, len(b)
		if !desc {
			for lo < hi {
				m := int(uint(lo+hi) >> 1)
				if compareNumItemAsc(vals, b[m], pivot) < 0 {
					lo = m + 1
				} else {
					hi = m
				}
			}
		} else {
			for lo < hi {
				m := int(uint(lo+hi) >> 1)
				if compareNumItemDesc(vals, b[m], pivot) < 0 {
					lo = m + 1
				} else {
					hi = m
				}
			}
		}
		split := lo
		dst[mid+split] = pivot
		rightBudget := budget / 2
		leftBudget := budget - rightBudget
		var mwg sync.WaitGroup
		mwg.Add(1)
		go func() {
			defer mwg.Done()
			runGuarded(func() {
				mergePar(a[mid+1:], b[split:], dst[mid+split+1:], rightBudget)
			})
		}()
		runGuarded(func() {
			mergePar(a[:mid], b[:split], dst[:mid+split], leftBudget)
		})
		mwg.Wait()
	}

	if cap(s.numScratch) < n {
		s.numScratch = make([]numSortItem, n)
	}
	src, dst := numItems, s.numScratch[:n]
	for len(runs) > 1 {
		pairs := len(runs) / 2
		nextRuns := make([][2]int, 0, (len(runs)+1)/2)
		if pairs == 1 || pairs < workers/2 {
			baseBudget := workers / pairs
			extra := workers % pairs
			var mwg sync.WaitGroup
			for p := 0; p < pairs; p++ {
				r0, r1 := runs[p*2], runs[p*2+1]
				nextRuns = append(nextRuns, [2]int{r0[0], r1[1]})
				if p == 0 {
					continue
				}
				budget := baseBudget
				if p < extra {
					budget++
				}
				a, b, out := src[r0[0]:r0[1]], src[r1[0]:r1[1]], dst[r0[0]:r1[1]]
				mwg.Add(1)
				go func(a, b, out []numSortItem, budget int) {
					defer mwg.Done()
					runGuarded(func() { mergePar(a, b, out, budget) })
				}(a, b, out, budget)
			}
			if len(runs)%2 == 1 {
				last := runs[len(runs)-1]
				copy(dst[last[0]:last[1]], src[last[0]:last[1]])
				nextRuns = append(nextRuns, last)
			}
			r0, r1 := runs[0], runs[1]
			budget0 := baseBudget
			if extra > 0 {
				budget0++
			}
			runGuarded(func() { mergePar(src[r0[0]:r0[1]], src[r1[0]:r1[1]], dst[r0[0]:r1[1]], budget0) })
			mwg.Wait()
		} else {
			var mwg sync.WaitGroup
			for p := 0; p < pairs; p++ {
				r0, r1 := runs[p*2], runs[p*2+1]
				nextRuns = append(nextRuns, [2]int{r0[0], r1[1]})
				if p == 0 {
					continue
				}
				a, b, out := src[r0[0]:r0[1]], src[r1[0]:r1[1]], dst[r0[0]:r1[1]]
				mwg.Add(1)
				go func(a, b, out []numSortItem) {
					defer mwg.Done()
					runGuarded(func() { mergeSeqNum(vals, desc, a, b, out, checkCancel) })
				}(a, b, out)
			}
			if len(runs)%2 == 1 {
				last := runs[len(runs)-1]
				copy(dst[last[0]:last[1]], src[last[0]:last[1]])
				nextRuns = append(nextRuns, last)
			}
			r0, r1 := runs[0], runs[1]
			runGuarded(func() { mergeSeqNum(vals, desc, src[r0[0]:r0[1]], src[r1[0]:r1[1]], dst[r0[0]:r1[1]], checkCancel) })
			mwg.Wait()
		}
		if panicVal != nil {
			panic(panicVal)
		}
		if cancelled.Load() {
			return cancelErr
		}
		src, dst = dst, src
		runs = nextRuns
	}
	for i, it := range src {
		s.items[i] = sortItem{index: int(it.index), offset: int(it.offset)}
	}
	return ctx.Err()
}

func (s *RowSorter) sortChunk(ctx context.Context) (err error) {
	n := len(s.items)
	if n <= 1 {
		return ctx.Err()
	}
	vals := s.values
	keys := s.keys
	singleKey := len(keys) == 1
	var desc0, natural0 bool
	if singleKey {
		desc0 = keys[0].Descending
		natural0 = keys[0].Mode == "natural"
	}

	workers := 1
	if n >= parallelSortMinItems {
		if procs := runtime.GOMAXPROCS(0); procs > 1 {
			workers = min(procs, n/parallelSortChunkMin, parallelSortMaxWorker)
		}
	}

	usePlainNumeric := false
	if singleKey && len(vals) <= math.MaxInt32 && s.sourceRows <= math.MaxInt32 {
		if s.addedToChunk == n {
			usePlainNumeric = s.plainNumeric
		} else {
			usePlainNumeric = true
			for i := range s.items {
				v := &vals[s.items[i].offset]
				if !v.IsNumber || v.IsPercent || v.Text == "" || math.IsNaN(v.Number) || hasPercentSuffix(v.Text) {
					usePlainNumeric = false
					break
				}
			}
		}
	}
	if usePlainNumeric {
		return s.sortChunkPlainNumeric(ctx, workers, desc0)
	}
	s.numItems, s.numScratch = nil, nil

	if workers <= 1 {
		// slices.SortFunc has no cancellation hook. Only this private sentinel
		// is recovered; programming panics still propagate normally.
		defer func() {
			if failure := recover(); failure != nil {
				if cancelled, ok := failure.(sortCancelled); ok {
					err = cancelled.err
				} else {
					panic(failure)
				}
			}
		}()
		comparisons := 0
		if singleKey {
			slices.SortFunc(s.items, func(a, b sortItem) int {
				comparisons++
				if comparisons&4095 == 0 && ctx.Err() != nil {
					panic(sortCancelled{ctx.Err()})
				}
				return compareSingleItem(vals, desc0, natural0, a, b)
			})
		} else {
			slices.SortFunc(s.items, func(a, b sortItem) int {
				comparisons++
				if comparisons&4095 == 0 && ctx.Err() != nil {
					panic(sortCancelled{ctx.Err()})
				}
				return compareMultiItem(vals, keys, a, b)
			})
		}
		return ctx.Err()
	}

	// Deterministic parallel merge sort: sort W disjoint slices concurrently
	// with slices.SortFunc, then merge bottom-up into a reusable scratch buffer.
	// Calls to ctx.Err() are serialized under errMu so even non-concurrent
	// test Context doubles remain race-free while hot loops only poll an
	// atomic flag every 4096 comparisons.
	var (
		cancelled atomic.Bool
		errMu     sync.Mutex
		cancelErr error
		panicVal  any
	)
	checkCancel := func() {
		if cancelled.Load() {
			panic(sortCancelled{})
		}
		errMu.Lock()
		if cancelErr != nil {
			errMu.Unlock()
			panic(sortCancelled{})
		}
		if cerr := ctx.Err(); cerr != nil {
			cancelErr = cerr
			cancelled.Store(true)
			errMu.Unlock()
			panic(sortCancelled{})
		}
		errMu.Unlock()
	}
	runGuarded := func(fn func()) {
		defer func() {
			if failure := recover(); failure != nil {
				if _, ok := failure.(sortCancelled); ok {
					return
				}
				errMu.Lock()
				if panicVal == nil {
					panicVal = failure
				}
				cancelled.Store(true)
				errMu.Unlock()
			}
		}()
		fn()
	}

	runs := make([][2]int, workers)
	for w := 0; w < workers; w++ {
		runs[w] = [2]int{(w * n) / workers, ((w + 1) * n) / workers}
	}

	sortSlice := func(slice []sortItem) {
		comparisons := 0
		if singleKey {
			slices.SortFunc(slice, func(a, b sortItem) int {
				comparisons++
				if comparisons&4095 == 0 {
					checkCancel()
				}
				return compareSingleItem(vals, desc0, natural0, a, b)
			})
		} else {
			slices.SortFunc(slice, func(a, b sortItem) int {
				comparisons++
				if comparisons&4095 == 0 {
					checkCancel()
				}
				return compareMultiItem(vals, keys, a, b)
			})
		}
	}

	var wg sync.WaitGroup
	for w := 1; w < workers; w++ {
		seg := s.items[runs[w][0]:runs[w][1]]
		wg.Add(1)
		go func(slice []sortItem) {
			defer wg.Done()
			runGuarded(func() { sortSlice(slice) })
		}(seg)
	}
	runGuarded(func() { sortSlice(s.items[runs[0][0]:runs[0][1]]) })
	wg.Wait()
	if panicVal != nil {
		panic(panicVal)
	}
	if cancelled.Load() {
		return cancelErr
	}

	var mergePar func(a, b, dst []sortItem, budget int)
	mergePar = func(a, b, dst []sortItem, budget int) {
		if len(a) == 0 {
			copy(dst, b)
			return
		}
		if len(b) == 0 {
			copy(dst, a)
			return
		}
		if budget <= 1 || len(a)+len(b) < parallelMergeMinItems {
			if singleKey {
				mergeSeqSingle(vals, desc0, natural0, a, b, dst, checkCancel)
			} else {
				mergeSeqMulti(vals, keys, a, b, dst, checkCancel)
			}
			return
		}
		if len(a) < len(b) {
			a, b = b, a
		}
		mid := len(a) / 2
		pivot := a[mid]
		lo, hi := 0, len(b)
		if singleKey {
			for lo < hi {
				m := int(uint(lo+hi) >> 1)
				if compareSingleItem(vals, desc0, natural0, b[m], pivot) < 0 {
					lo = m + 1
				} else {
					hi = m
				}
			}
		} else {
			for lo < hi {
				m := int(uint(lo+hi) >> 1)
				if compareMultiItem(vals, keys, b[m], pivot) < 0 {
					lo = m + 1
				} else {
					hi = m
				}
			}
		}
		split := lo
		dst[mid+split] = pivot
		rightBudget := budget / 2
		leftBudget := budget - rightBudget
		var mwg sync.WaitGroup
		mwg.Add(1)
		go func() {
			defer mwg.Done()
			runGuarded(func() {
				mergePar(a[mid+1:], b[split:], dst[mid+split+1:], rightBudget)
			})
		}()
		runGuarded(func() {
			mergePar(a[:mid], b[:split], dst[:mid+split], leftBudget)
		})
		mwg.Wait()
	}

	if cap(s.scratch) < n {
		s.scratch = make([]sortItem, n)
	}
	src, dst := s.items, s.scratch[:n]
	for len(runs) > 1 {
		pairs := len(runs) / 2
		nextRuns := make([][2]int, 0, (len(runs)+1)/2)
		if pairs == 1 || pairs < workers/2 {
			baseBudget := workers / pairs
			extra := workers % pairs
			var mwg sync.WaitGroup
			for p := 0; p < pairs; p++ {
				r0, r1 := runs[p*2], runs[p*2+1]
				nextRuns = append(nextRuns, [2]int{r0[0], r1[1]})
				if p == 0 {
					continue
				}
				budget := baseBudget
				if p < extra {
					budget++
				}
				a, b, out := src[r0[0]:r0[1]], src[r1[0]:r1[1]], dst[r0[0]:r1[1]]
				mwg.Add(1)
				go func(a, b, out []sortItem, budget int) {
					defer mwg.Done()
					runGuarded(func() { mergePar(a, b, out, budget) })
				}(a, b, out, budget)
			}
			if len(runs)%2 == 1 {
				last := runs[len(runs)-1]
				copy(dst[last[0]:last[1]], src[last[0]:last[1]])
				nextRuns = append(nextRuns, last)
			}
			r0, r1 := runs[0], runs[1]
			budget0 := baseBudget
			if extra > 0 {
				budget0++
			}
			runGuarded(func() { mergePar(src[r0[0]:r0[1]], src[r1[0]:r1[1]], dst[r0[0]:r1[1]], budget0) })
			mwg.Wait()
		} else {
			var mwg sync.WaitGroup
			for p := 0; p < pairs; p++ {
				r0, r1 := runs[p*2], runs[p*2+1]
				nextRuns = append(nextRuns, [2]int{r0[0], r1[1]})
				if p == 0 {
					continue
				}
				a, b, out := src[r0[0]:r0[1]], src[r1[0]:r1[1]], dst[r0[0]:r1[1]]
				mwg.Add(1)
				go func(a, b, out []sortItem) {
					defer mwg.Done()
					runGuarded(func() {
						if singleKey {
							mergeSeqSingle(vals, desc0, natural0, a, b, out, checkCancel)
						} else {
							mergeSeqMulti(vals, keys, a, b, out, checkCancel)
						}
					})
				}(a, b, out)
			}
			if len(runs)%2 == 1 {
				last := runs[len(runs)-1]
				copy(dst[last[0]:last[1]], src[last[0]:last[1]])
				nextRuns = append(nextRuns, last)
			}
			r0, r1 := runs[0], runs[1]
			runGuarded(func() {
				if singleKey {
					mergeSeqSingle(vals, desc0, natural0, src[r0[0]:r0[1]], src[r1[0]:r1[1]], dst[r0[0]:r1[1]], checkCancel)
				} else {
					mergeSeqMulti(vals, keys, src[r0[0]:r0[1]], src[r1[0]:r1[1]], dst[r0[0]:r1[1]], checkCancel)
				}
			})
			mwg.Wait()
		}
		if panicVal != nil {
			panic(panicVal)
		}
		if cancelled.Load() {
			return cancelErr
		}
		src, dst = dst, src
		runs = nextRuns
	}
	if &src[0] != &s.items[0] {
		copy(s.items, src)
	}
	return ctx.Err()
}

func (s *RowSorter) spill(ctx context.Context) error {
	if len(s.items) == 0 {
		return ctx.Err()
	}
	if err := s.sortChunk(ctx); err != nil {
		return err
	}
	if !s.prepared {
		if err := s.quota.CleanStale(ctx, s.dir); err != nil {
			return err
		}
		s.prepared = true
	}
	run, err := s.writeRun(ctx, len(s.items), func(emit func(sortRecord) error) error {
		for _, item := range s.items {
			if err := emit(s.chunkRecord(item)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.runs = append(s.runs, run)
	clear(s.values) // do not retain previous chunk strings through spare capacity
	s.items, s.values, s.stringBytes = s.items[:0], s.values[:0], 0
	s.addedToChunk, s.plainNumeric = 0, false
	return nil
}

func (s *RowSorter) groupSize(runs []*sortRun) int {
	var memory int64
	for i, run := range runs {
		if i == sortMergeFanIn {
			return i
		}
		// Each reader alternates two reusable key buffers to validate order.
		memory += 2*(run.maxRecord+run.maxRecord/4+int64(len(s.keys))*(sortValueMemory+32)+sortItemMemory) + int64(s.bufferBytes) + sortReaderMemory
		if memory+int64(s.bufferBytes) > s.budget {
			return i
		}
	}
	return len(runs)
}

func (s *RowSorter) Finish(ctx context.Context, emit func(int) error, phase func(string, int, int)) error {
	return s.finishRecords(ctx, func(record sortRecord) error { return emit(record.index) }, phase)
}

func (s *RowSorter) finishRecords(ctx context.Context, emit func(sortRecord) error, phase func(string, int, int)) error {
	if s.finished {
		return errors.New("排序已经结束")
	}
	s.finished = true
	if phase != nil {
		phase("正在整理排序结果", 0, s.count)
	}
	if len(s.runs) == 0 {
		if err := s.sortChunk(ctx); err != nil {
			return err
		}
		for i, item := range s.items {
			if i&4095 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			if err := emit(s.chunkRecord(item)); err != nil {
				return err
			}
		}
		return ctx.Err()
	}
	if err := s.spill(ctx); err != nil {
		return err
	}
	s.items, s.values, s.scratch, s.numItems, s.numScratch = nil, nil, nil, nil, nil
	for s.groupSize(s.runs) < len(s.runs) {
		var next []*sortRun
		for start := 0; start < len(s.runs); {
			groupCount := s.groupSize(s.runs[start:])
			if groupCount < 2 && len(s.runs)-start > 1 {
				return errors.New("排序归并比较键超过内存预算")
			}
			if groupCount == 1 {
				next = append(next, s.runs[start])
				break
			}
			group := s.runs[start : start+groupCount]
			count := 0
			for _, run := range group {
				count += run.count
			}
			if phase != nil {
				phase("正在归并排序段", start, len(s.runs))
			}
			run, err := s.writeRun(ctx, count, func(emit func(sortRecord) error) error { return s.mergeRuns(ctx, group, emit) })
			if err != nil {
				return err
			}
			next = append(next, run)
			for _, old := range group {
				if err := s.forget(old.file); err != nil {
					return err
				}
			}
			start += groupCount
		}
		s.runs = next
	}
	count := 0
	lastReport := time.Now()
	err := s.mergeRuns(ctx, s.runs, func(record sortRecord) error {
		if err := emit(record); err != nil {
			return err
		}
		count++
		if phase != nil && (count == s.count || count&4095 == 0 && time.Since(lastReport) >= 250*time.Millisecond) {
			phase("正在归并排序结果", count, s.count)
			lastReport = time.Now()
		}
		return nil
	})
	if err == nil && count != s.count {
		err = errors.New("排序结果行数不符")
	}
	return err
}
