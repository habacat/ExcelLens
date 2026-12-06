package analysis

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
)

const queryMemoryLimit = 256 << 20

var errQueryMemory = errors.New("分析结果和聚合状态超过 256 MB 内存预算，请缩小分析范围")

type sharedBudget struct {
	used     atomic.Int64
	samples  atomic.Int64
	distinct atomic.Int64
	shards   int64
}

type queryMemory struct {
	used           int64
	samples        int
	shared         *sharedBudget
	byteCredit     int64
	sampleCredit   int64
	distinctCredit int64
}

func (m *queryMemory) reserve(size int64) error {
	if size < 0 {
		return errQueryMemory
	}
	if size == 0 {
		return nil
	}
	if m.shared != nil {
		if size <= m.byteCredit {
			m.byteCredit -= size
			m.used += size
			return nil
		}
		need := size - m.byteCredit
		for {
			cur := m.shared.used.Load()
			avail := queryMemoryLimit - cur
			if need > avail {
				return errQueryMemory
			}
			want := need
			if batch := min(int64(64<<10), avail/max(int64(1), m.shared.shards*4)); batch > want {
				want = batch
			}
			if want > avail {
				want = avail
			}
			if m.shared.used.CompareAndSwap(cur, cur+want) {
				m.byteCredit += want - size
				m.used += size
				return nil
			}
		}
	}
	if size > queryMemoryLimit-m.used {
		return errQueryMemory
	}
	m.used += size
	return nil
}

func (m *queryMemory) admitSample(size int64) error {
	if m.shared != nil {
		if m.sampleCredit == 0 {
			for {
				cur := m.shared.samples.Load()
				avail := int64(MaxQuantileSamples) - cur
				if avail <= 0 {
					return errQuantileLimit
				}
				take := min(int64(256), max(int64(1), avail/max(int64(1), m.shared.shards*4)))
				if m.shared.samples.CompareAndSwap(cur, cur+take) {
					m.sampleCredit = take
					break
				}
			}
		}
		if err := m.reserve(size); err != nil {
			return err
		}
		m.sampleCredit--
		m.samples++
		return nil
	}
	if m.samples >= MaxQuantileSamples {
		return errQuantileLimit
	}
	if err := m.reserve(size); err != nil {
		return err
	}
	m.samples++
	return nil
}

func (m *queryMemory) admitDistinct() error {
	if m == nil || m.shared == nil {
		return nil
	}
	if m.distinctCredit == 0 {
		for {
			cur := m.shared.distinct.Load()
			avail := int64(MaxDistinct) - cur
			if avail <= 0 {
				return errDistinctLimit
			}
			take := min(int64(256), max(int64(1), avail/max(int64(1), m.shared.shards*4)))
			if m.shared.distinct.CompareAndSwap(cur, cur+take) {
				m.distinctCredit = take
				break
			}
		}
	}
	m.distinctCredit--
	return nil
}

func (m *queryMemory) releaseCredits() {
	if m.shared == nil {
		return
	}
	if m.byteCredit > 0 {
		m.shared.used.Add(-m.byteCredit)
		m.byteCredit = 0
	}
	if m.sampleCredit > 0 {
		m.shared.samples.Add(-m.sampleCredit)
		m.sampleCredit = 0
	}
	if m.distinctCredit > 0 {
		m.shared.distinct.Add(-m.distinctCredit)
		m.distinctCredit = 0
	}
}

func groupKey(fields []string) string {
	var b strings.Builder
	for _, v := range fields {
		b.WriteString(strconv.Itoa(len(v)))
		b.WriteByte(':')
		b.WriteString(v)
	}
	return b.String()
}

type colBucket struct {
	col  string
	accs []accumulator
}

// metricGroup holds one accumulator per measure and per cross-tab column.
// Querying many measures never rescans the original (possibly multi-GB) sheet.
type metricGroup struct {
	keys         []string
	count        int64
	singleBucket []accumulator // fast path when len(q.Columns) == 0 (column == "")
	lastCol      string        // 1-entry inline cache for cross-tab column lookup
	lastBucket   []accumulator
	smallBuckets []colBucket              // flat scan table for 2..8 cross-tab columns (no map alloc)
	buckets      map[string][]accumulator // used when > 8 cross-tab columns
	columns      []string                 // first-seen order for reproducible bounded subtotal arithmetic
	total        []accumulator
	dropped      bool // true if excluded by HAVING
}

func newMetricGroup(keys []string, stateCount int, _ bool, allocTotal bool) *metricGroup {
	g := &metricGroup{keys: keys}
	if allocTotal {
		g.total = make([]accumulator, stateCount)
	}
	return g
}

func (g *metricGroup) bucketFor(col string) ([]accumulator, bool) {
	if g.lastBucket != nil && g.lastCol == col {
		return g.lastBucket, true
	}
	if g.buckets != nil {
		a, ok := g.buckets[col]
		return a, ok
	}
	for i := range g.smallBuckets {
		if g.smallBuckets[i].col == col {
			return g.smallBuckets[i].accs, true
		}
	}
	if col == "" && g.singleBucket != nil {
		return g.singleBucket, true
	}
	return nil, false
}

func (g *metricGroup) lookupColBucket(col string) []accumulator {
	if g.lastBucket != nil && g.lastCol == col {
		return g.lastBucket
	}
	if g.buckets != nil {
		if b := g.buckets[col]; b != nil {
			g.lastCol = col
			g.lastBucket = b
			return b
		}
		return nil
	}
	for i := range g.smallBuckets {
		if g.smallBuckets[i].col == col {
			b := g.smallBuckets[i].accs
			g.lastCol = col
			g.lastBucket = b
			return b
		}
	}
	return nil
}

func (g *metricGroup) addColBucket(col string, bucket []accumulator) {
	if len(g.columns) == 0 {
		g.lastCol = col
		g.lastBucket = bucket
		g.columns = append(g.columns, col)
		return
	}
	if g.buckets == nil {
		if len(g.smallBuckets) == 0 {
			g.smallBuckets = make([]colBucket, 0, 4)
			g.smallBuckets = append(g.smallBuckets, colBucket{col: g.lastCol, accs: g.lastBucket})
		}
		if len(g.smallBuckets) < 8 {
			g.smallBuckets = append(g.smallBuckets, colBucket{col: col, accs: bucket})
			g.lastCol = col
			g.lastBucket = bucket
			g.columns = append(g.columns, col)
			return
		}
		g.buckets = make(map[string][]accumulator, len(g.smallBuckets)+4)
		for _, entry := range g.smallBuckets {
			g.buckets[entry.col] = entry.accs
		}
		g.smallBuckets = nil
	}
	g.buckets[col] = bucket
	g.lastCol = col
	g.lastBucket = bucket
	g.columns = append(g.columns, col)
}

// groupTable indexes metricGroup instances without allocating []string slices
// or strings.Builder keys on the hot per-row lookup path (WithinLimits caps
// row dimensions to 3).
type groupTable struct {
	rowFieldCount int
	singleGroup   *metricGroup
	byKey1        map[string]*metricGroup
	byKey3        map[[3]string]*metricGroup
	byKeyN        map[string]*metricGroup
	order         []*metricGroup
	count         int
}

func newGroupTable(rowFieldCount int) *groupTable {
	gt := &groupTable{rowFieldCount: rowFieldCount}
	switch rowFieldCount {
	case 0:
	case 1:
		gt.byKey1 = make(map[string]*metricGroup)
	case 2, 3:
		gt.byKey3 = make(map[[3]string]*metricGroup)
	default:
		gt.byKeyN = make(map[string]*metricGroup)
	}
	return gt
}

func (gt *groupTable) len() int { return gt.count }

func (gt *groupTable) getOrCreate0(stateCount int, hasCol, allocTotal bool, memory *queryMemory) (*metricGroup, error) {
	if gt.singleGroup != nil {
		return gt.singleGroup, nil
	}
	if err := memory.reserve(256 + int64(stateCount)*192); err != nil {
		return nil, err
	}
	if gt.count >= MaxGroupKeys {
		return nil, fmt.Errorf("行维度分类超过 %d 个，请先筛选或选用低基数字段", MaxGroupKeys)
	}
	g := newMetricGroup([]string{}, stateCount, hasCol, allocTotal)
	gt.singleGroup = g
	gt.order = append(gt.order, g)
	gt.count = 1
	return g, nil
}

func (gt *groupTable) getOrCreate1(k0 string, stateCount int, hasCol, allocTotal bool, memory *queryMemory) (*metricGroup, error) {
	if g := gt.byKey1[k0]; g != nil {
		return g, nil
	}
	if err := memory.reserve(int64(len(k0))*2 + 256 + int64(stateCount)*192); err != nil {
		return nil, err
	}
	if gt.count >= MaxGroupKeys {
		return nil, fmt.Errorf("行维度分类超过 %d 个，请先筛选或选用低基数字段", MaxGroupKeys)
	}
	g := newMetricGroup([]string{k0}, stateCount, hasCol, allocTotal)
	gt.byKey1[k0] = g
	gt.order = append(gt.order, g)
	gt.count++
	return g, nil
}

func (gt *groupTable) getOrCreate2(k0, k1 string, stateCount int, hasCol, allocTotal bool, memory *queryMemory) (*metricGroup, error) {
	k := [3]string{k0, k1}
	if g := gt.byKey3[k]; g != nil {
		return g, nil
	}
	if err := memory.reserve(int64(len(k0)+len(k1))*2 + 256 + int64(stateCount)*192); err != nil {
		return nil, err
	}
	if gt.count >= MaxGroupKeys {
		return nil, fmt.Errorf("行维度分类超过 %d 个，请先筛选或选用低基数字段", MaxGroupKeys)
	}
	g := newMetricGroup([]string{k0, k1}, stateCount, hasCol, allocTotal)
	gt.byKey3[k] = g
	gt.order = append(gt.order, g)
	gt.count++
	return g, nil
}

func (gt *groupTable) getOrCreate3(k0, k1, k2 string, stateCount int, hasCol, allocTotal bool, memory *queryMemory) (*metricGroup, error) {
	k := [3]string{k0, k1, k2}
	if g := gt.byKey3[k]; g != nil {
		return g, nil
	}
	if err := memory.reserve(int64(len(k0)+len(k1)+len(k2))*2 + 256 + int64(stateCount)*192); err != nil {
		return nil, err
	}
	if gt.count >= MaxGroupKeys {
		return nil, fmt.Errorf("行维度分类超过 %d 个，请先筛选或选用低基数字段", MaxGroupKeys)
	}
	g := newMetricGroup([]string{k0, k1, k2}, stateCount, hasCol, allocTotal)
	gt.byKey3[k] = g
	gt.order = append(gt.order, g)
	gt.count++
	return g, nil
}

func (gt *groupTable) getOrCreateKeys(keys []string, stateCount int, hasCol, allocTotal bool, memory *queryMemory) (*metricGroup, error) {
	switch gt.rowFieldCount {
	case 0:
		return gt.getOrCreate0(stateCount, hasCol, allocTotal, memory)
	case 1:
		return gt.getOrCreate1(keys[0], stateCount, hasCol, allocTotal, memory)
	case 2:
		return gt.getOrCreate2(keys[0], keys[1], stateCount, hasCol, allocTotal, memory)
	case 3:
		return gt.getOrCreate3(keys[0], keys[1], keys[2], stateCount, hasCol, allocTotal, memory)
	default:
		key := groupKey(keys)
		if g := gt.byKeyN[key]; g != nil {
			return g, nil
		}
		if err := memory.reserve(int64(len(key))*2 + 256 + int64(stateCount)*192); err != nil {
			return nil, err
		}
		if gt.count >= MaxGroupKeys {
			return nil, fmt.Errorf("行维度分类超过 %d 个，请先筛选或选用低基数字段", MaxGroupKeys)
		}
		cp := append([]string(nil), keys...)
		g := newMetricGroup(cp, stateCount, hasCol, allocTotal)
		gt.byKeyN[key] = g
		gt.order = append(gt.order, g)
		gt.count++
		return g, nil
	}
}

func (gt *groupTable) insertExisting(g *metricGroup) error {
	if gt.count >= MaxGroupKeys {
		return fmt.Errorf("行维度分类超过 %d 个，请先筛选或选用低基数字段", MaxGroupKeys)
	}
	switch gt.rowFieldCount {
	case 0:
		gt.singleGroup = g
	case 1:
		gt.byKey1[g.keys[0]] = g
	case 2:
		gt.byKey3[[3]string{g.keys[0], g.keys[1]}] = g
	case 3:
		gt.byKey3[[3]string{g.keys[0], g.keys[1], g.keys[2]}] = g
	default:
		gt.byKeyN[groupKey(g.keys)] = g
	}
	gt.order = append(gt.order, g)
	gt.count++
	return nil
}

func (gt *groupTable) lookup(keys []string) *metricGroup {
	switch gt.rowFieldCount {
	case 0:
		return gt.singleGroup
	case 1:
		if len(keys) < 1 {
			return nil
		}
		return gt.byKey1[keys[0]]
	case 2:
		if len(keys) < 2 {
			return nil
		}
		return gt.byKey3[[3]string{keys[0], keys[1]}]
	case 3:
		if len(keys) < 3 {
			return nil
		}
		return gt.byKey3[[3]string{keys[0], keys[1], keys[2]}]
	default:
		return gt.byKeyN[groupKey(keys)]
	}
}

func (gt *groupTable) drop(g *metricGroup) {
	if g == nil || g.dropped {
		return
	}
	g.dropped = true
	gt.count--
	switch gt.rowFieldCount {
	case 0:
		gt.singleGroup = nil
	case 1:
		delete(gt.byKey1, g.keys[0])
	case 2:
		delete(gt.byKey3, [3]string{g.keys[0], g.keys[1]})
	case 3:
		delete(gt.byKey3, [3]string{g.keys[0], g.keys[1], g.keys[2]})
	default:
		delete(gt.byKeyN, groupKey(g.keys))
	}
}
