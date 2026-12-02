package analysis

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"excellens/internal/formats"
)

const (
	MaxGroupKeys = 5000
	MaxColumns   = 32
	MaxCells     = 20000
	MaxDistinct  = 300000
)

const queryMemoryLimit = 256 << 20

var errQueryMemory = errors.New("分析结果和聚合状态超过 256 MB 内存预算，请缩小分析范围")

type sharedBudget struct {
	used    atomic.Int64
	samples atomic.Int64
	shards  int64
}

type queryMemory struct {
	used         int64
	samples      int
	shared       *sharedBudget
	byteCredit   int64
	sampleCredit int64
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
func required(q Query) []string {
	m := map[string]struct{}{}
	add := func(id string) {
		if id != "" && !strings.HasPrefix(id, "D_") {
			m[id] = struct{}{}
		}
	}
	for _, id := range q.Rows {
		add(id)
	}
	for _, id := range q.Columns {
		add(id)
	}
	add(q.Value)
	for _, metric := range q.Metrics {
		add(metric.Field)
		if metric.Aggregate == "formula" && metric.Formula != "" {
			for _, ref := range ExtractExprFieldRefs(metric.Formula) {
				add(ref)
			}
		}
	}
	for _, f := range slices.Concat(q.Filters, q.DashboardFilters) {
		add(f.Field)
	}
	for _, t := range q.Transforms {
		add(t.Source)
		if t.Op == "expr" && t.Arg != "" {
			for _, ref := range ExtractExprFieldRefs(t.Arg) {
				add(ref)
			}
		}
	}
	out := make([]string, 0, len(m))
	for id := range m {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// RequiredFields returns the original inputs needed by the existing transform,
// filter and aggregation pipeline. Derived IDs are deliberately not source IDs.
func RequiredFields(q Query) []string { return required(q) }

func withCompiledTransforms(ctx context.Context, rec Record, steps []compiledTransform) (map[string]Value, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	v := rec.Values
	if len(steps) > 0 {
		copied := make(map[string]Value, len(v)+len(steps))
		for k, val := range v {
			copied[k] = val
		}
		v = copied
		if err := applyCompiledTransforms(ctx, v, steps); err != nil {
			return nil, err
		}
	}
	return v, nil
}

// metricGroup holds one accumulator per measure and per cross-tab column.
// Querying many measures never rescans the original (possibly multi-GB) sheet.
type metricGroup struct {
	keys         []string
	count        int64
	singleBucket []accumulator            // fast path when len(q.Columns) == 0 (column == "")
	buckets      map[string][]accumulator // used when len(q.Columns) > 0
	columns      []string                 // first-seen order for reproducible bounded subtotal arithmetic
	total        []accumulator
	dropped      bool // true if excluded by HAVING
}

func newMetricGroup(keys []string, stateCount int, hasCol, allocTotal bool) *metricGroup {
	g := &metricGroup{keys: keys}
	if hasCol {
		g.buckets = make(map[string][]accumulator)
	}
	if allocTotal {
		g.total = make([]accumulator, stateCount)
	}
	return g
}

func (g *metricGroup) bucketFor(col string) ([]accumulator, bool) {
	if g.buckets != nil {
		a, ok := g.buckets[col]
		return a, ok
	}
	if col == "" && g.singleBucket != nil {
		return g.singleBucket, true
	}
	return nil, false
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

func Run(ctx context.Context, q Query, fields []Field, scan Scan, progress func(int64)) (Result, error) {
	if q.Layout == "tree" {
		return RunTreeLevel(ctx, q, fields, nil, scan, progress)
	}
	return runLevel(ctx, q, fields, q.Rows, nil, scan, progress)
}

func runLevel(ctx context.Context, q Query, fields []Field, rowFields, path []string, scan Scan, progress func(int64)) (Result, error) {
	var result Result
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if err := Validate(q, fields); err != nil {
		return result, err
	}
	metrics := queryMetrics(q)
	count := len(metrics)
	plan := compileMetrics(metrics)
	issues := compileIssues(q, fields, plan)
	stateCount := len(plan.fields)
	inputs := make([]metricInput, stateCount)
	result.Aggregation = metrics[0].Aggregate
	result.RowFields = append([]string(nil), rowFields...)
	hasCol := len(q.Columns) > 0
	colField := ""
	if hasCol {
		colField = q.Columns[0]
		result.ColumnField = colField
	}
	if len(q.Metrics) > 0 {
		result.Metrics = append([]Metric(nil), metrics...)
	}
	prepared, err := compileQueryFilters(q)
	if err != nil {
		return result, err
	}
	having, err := compileHaving(q.Having, count)
	if err != nil {
		return result, err
	}
	compiledSteps := compileTransforms(q.Transforms)
	groups := newGroupTable(len(rowFields))
	grand := make([]accumulator, stateCount)
	colTotals := make(map[string][]accumulator)
	var singleColTotal []accumulator
	var distinctUsed int
	memory := &queryMemory{}
	lastReport := time.Now()
	var scanned int64
	readQuery := q
	readQuery.Rows = rowFields
	need := required(readQuery)
	rowFieldCount := len(rowFields)
	var rf0, rf1, rf2 string
	if rowFieldCount >= 1 {
		rf0 = rowFields[0]
	}
	if rowFieldCount >= 2 {
		rf1 = rowFields[1]
	}
	if rowFieldCount >= 3 {
		rf2 = rowFields[2]
	}
	err = scan(ctx, need, func(rec Record) error {
		scanned++
		if progress != nil && scanned%256 == 0 && time.Since(lastReport) >= 250*time.Millisecond {
			progress(scanned)
			lastReport = time.Now()
		}
		values, err := withCompiledTransforms(ctx, rec, compiledSteps)
		if err != nil {
			return err
		}
		if !matchTreePath(values, q.Rows, path) {
			return nil
		}
		included := prepared.matches(values)
		if included {
			plan.prepare(values, inputs)
		}
		if err := issues.visit(values, inputs, included, func(kind string, field issueField, reason string) error {
			result.countIssue(kind)
			if len(result.Issues) < MaxIssueSamples {
				result.Issues = append(result.Issues, makeIssue(rec, values, kind, field, reason, IssueSampleChars))
			} else {
				result.IssuesTruncated = true
			}
			return nil
		}); err != nil {
			return err
		}
		if !included {
			return nil
		}
		result.Included++

		var colTotal []accumulator
		var column string
		colCount := 1
		if !hasCol {
			if singleColTotal == nil {
				if err := memory.reserve(128); err != nil {
					return err
				}
				singleColTotal = make([]accumulator, stateCount)
			}
			colTotal = singleColTotal
		} else {
			column = values[colField].Text
			colTotal = colTotals[column]
			if colTotal == nil {
				if err := memory.reserve(int64(len(column)) + 128); err != nil {
					return err
				}
				if len(colTotals) >= MaxColumns {
					return fmt.Errorf("列维度的分类超过 %d 个，请增加筛选条件", MaxColumns)
				}
				colTotal = make([]accumulator, stateCount)
				colTotals[column] = colTotal
			}
			colCount = len(colTotals)
		}

		var g *metricGroup
		switch rowFieldCount {
		case 0:
			g, err = groups.getOrCreate0(stateCount, hasCol, true, memory)
		case 1:
			g, err = groups.getOrCreate1(values[rf0].Text, stateCount, hasCol, true, memory)
		case 2:
			g, err = groups.getOrCreate2(values[rf0].Text, values[rf1].Text, stateCount, hasCol, true, memory)
		case 3:
			g, err = groups.getOrCreate3(values[rf0].Text, values[rf1].Text, values[rf2].Text, stateCount, hasCol, true, memory)
		default:
			rowKeys := make([]string, rowFieldCount)
			for i, id := range rowFields {
				rowKeys[i] = values[id].Text
			}
			g, err = groups.getOrCreateKeys(rowKeys, stateCount, hasCol, true, memory)
		}
		if err != nil {
			return err
		}

		var bucket []accumulator
		if !hasCol {
			bucket = g.singleBucket
			if bucket == nil {
				if err := memory.reserve(int64(stateCount)*192 + 64); err != nil {
					return err
				}
				if groups.len()*colCount*count > MaxCells {
					return errors.New("透视表维度组合过大，请先筛选数据")
				}
				bucket = make([]accumulator, stateCount)
				g.singleBucket = bucket
				g.columns = []string{""}
			}
		} else {
			var exists bool
			bucket, exists = g.buckets[column]
			if !exists {
				if err := memory.reserve(int64(stateCount)*192 + 64); err != nil {
					return err
				}
				if groups.len()*colCount*count > MaxCells {
					return errors.New("透视表维度组合过大，请先筛选数据")
				}
				bucket = make([]accumulator, stateCount)
				g.buckets[column] = bucket
				g.columns = append(g.columns, column)
			}
		}

		for i, field := range plan.fields {
			input := inputs[i]
			if err := bucket[i].add(input, field.needs, &distinctUsed, memory); err != nil {
				return err
			}
			// Enforce the global set and byte limits on the source row that
			// incurs them, including memberships in all three totals.
			if field.needs.distinct && input.value.Text != "" && !input.value.MissingCache {
				if err := g.total[i].addDistinct(input.value.Text, &distinctUsed, memory); err != nil {
					return err
				}
				if err := grand[i].addDistinct(input.value.Text, &distinctUsed, memory); err != nil {
					return err
				}
				if err := colTotal[i].addDistinct(input.value.Text, &distinctUsed, memory); err != nil {
					return err
				}
			}
		}
		g.count++
		return nil
	})
	if err != nil {
		return result, err
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	result.Scanned = scanned
	if !hasCol && singleColTotal != nil {
		colTotals[""] = singleColTotal
	}
	return finalizePivot(ctx, q, rowFields, metrics, plan, having, result, groups, colTotals, grand, distinctUsed, true, memory, progress)
}

func finalizePivot(
	ctx context.Context,
	q Query,
	rowFields []string,
	metrics []Metric,
	plan metricPlan,
	having []preparedHaving,
	result Result,
	groups *groupTable,
	colTotals map[string][]accumulator,
	grand []accumulator,
	distinctUsed int,
	distinctAlreadyInTotals bool,
	memory *queryMemory,
	progress func(int64),
) (Result, error) {
	count := len(metrics)
	stateCount := len(plan.fields)
	// Combine counts and exact numeric states before rendering or applying Top.
	// When distinctAlreadyInTotals is true (serial scan), distinct sets were
	// already admitted during the scan; in sharded mode, totals accumulate them
	// here during deterministic encounter-order rollup.
	needs := make([]metricNeeds, stateCount)
	fullNeeds := make([]metricNeeds, stateCount)
	for i, field := range plan.fields {
		needs[i] = field.needs
		if distinctAlreadyInTotals {
			needs[i].distinct = false
		}
		fullNeeds[i] = field.needs
	}
	// Merge in encounter order. Intermediate reduced fractions near the bit
	// ceiling must not depend on the iteration order of Go maps.
	recountDistinct := 0
	if len(having) > 0 {
		colTotals = make(map[string][]accumulator)
		grand = make([]accumulator, stateCount)
	}
	var err error
	for _, g := range groups.order {
		if g.total == nil {
			g.total = make([]accumulator, stateCount)
		}
		for _, column := range g.columns {
			bkt, _ := g.bucketFor(column)
			if err := mergeMetrics(ctx, g.total, bkt, needs, &distinctUsed, memory); err != nil {
				return Result{}, err
			}
		}
		totalNeeds, used := needs, &distinctUsed
		if len(having) > 0 {
			totals := make([]Cell, count)
			for i, m := range metrics {
				totals[i], err = plan.evalMetric(ctx, i, m, g.total, q.Precision)
				if err != nil {
					return Result{}, err
				}
			}
			if !matchHaving(totals, having) {
				groups.drop(g)
				continue
			}
			totalNeeds, used = fullNeeds, &recountDistinct
		}
		for _, column := range g.columns {
			ct := colTotals[column]
			if ct == nil {
				ct = make([]accumulator, stateCount)
				colTotals[column] = ct
			}
			bkt, _ := g.bucketFor(column)
			if err := mergeMetrics(ctx, ct, bkt, totalNeeds, used, memory); err != nil {
				return Result{}, err
			}
		}
		if err := mergeMetrics(ctx, grand, g.total, totalNeeds, used, memory); err != nil {
			return Result{}, err
		}
	}
	result.ColumnKeys = make([]string, 0, len(colTotals))
	for key := range colTotals {
		result.ColumnKeys = append(result.ColumnKeys, key)
	}
	sortMetricIdx := q.SortMetric
	if sortMetricIdx < 0 || sortMetricIdx >= count {
		sortMetricIdx = 0
	}
	switch q.ColumnSort {
	case "label_desc":
		sort.SliceStable(result.ColumnKeys, func(i, j int) bool { return result.ColumnKeys[i] > result.ColumnKeys[j] })
	case "value_desc", "value_asc":
		colOrder := make(map[string]*big.Rat, len(result.ColumnKeys))
		for _, col := range result.ColumnKeys {
			cell, err := plan.evalMetric(ctx, sortMetricIdx, metrics[sortMetricIdx], colTotals[col], q.Precision)
			if err != nil {
				return Result{}, err
			}
			v, _ := new(big.Rat).SetString(cell.Exact)
			colOrder[col] = v
		}
		sort.SliceStable(result.ColumnKeys, func(i, j int) bool {
			a, b := result.ColumnKeys[i], result.ColumnKeys[j]
			x, y := colOrder[a], colOrder[b]
			if (x == nil) != (y == nil) {
				return x != nil
			}
			if x != nil && y != nil {
				if cmp := x.Cmp(y); cmp != 0 {
					if q.ColumnSort == "value_asc" {
						return cmp < 0
					}
					return cmp > 0
				}
			}
			return a < b
		})
	default:
		sort.Strings(result.ColumnKeys)
	}
	result.Rows = make([]ResultRow, 0, groups.len())
	for _, g := range groups.order {
		if g.dropped {
			continue
		}
		rr := ResultRow{Keys: g.keys, Count: g.count, Values: make([]Cell, len(result.ColumnKeys)),
			MetricValues: make([][]Cell, len(result.ColumnKeys)), MetricTotals: make([]Cell, count)}
		for i, m := range metrics {
			rr.MetricTotals[i], err = plan.evalMetric(ctx, i, m, g.total, q.Precision)
			if err != nil {
				return Result{}, err
			}
		}
		if err := memory.reserve(cellTextBytes(rr.MetricTotals)); err != nil {
			return Result{}, err
		}
		rr.Total = rr.MetricTotals[0]
		for j, col := range result.ColumnKeys {
			rr.MetricValues[j] = make([]Cell, count)
			// A sole populated column has the same exact aggregate as its
			// row total. Give comparisons their own independently writable cells.
			if len(g.columns) == 1 && g.columns[0] == col {
				copy(rr.MetricValues[j], rr.MetricTotals)
			} else if a, ok := g.bucketFor(col); ok {
				for i, m := range metrics {
					rr.MetricValues[j][i], err = plan.evalMetric(ctx, i, m, a, q.Precision)
					if err != nil {
						return Result{}, err
					}
				}
			}
			if err := memory.reserve(cellTextBytes(rr.MetricValues[j])); err != nil {
				return Result{}, err
			}
			rr.Values[j] = rr.MetricValues[j][0]
		}
		result.Rows = append(result.Rows, rr)
	}
	result.MetricGrand = make([]Cell, count)
	for i, m := range metrics {
		result.MetricGrand[i], err = plan.evalMetric(ctx, i, m, grand, q.Precision)
		if err != nil {
			return Result{}, err
		}
	}
	if err := memory.reserve(cellTextBytes(result.MetricGrand)); err != nil {
		return Result{}, err
	}
	result.Grand = result.MetricGrand[0]
	result.Totals = make([]Cell, len(result.ColumnKeys))
	result.MetricColumnTotals = make([][]Cell, len(result.ColumnKeys))
	for j, col := range result.ColumnKeys {
		result.MetricColumnTotals[j] = make([]Cell, count)
		if a, ok := colTotals[col]; ok {
			for i, m := range metrics {
				result.MetricColumnTotals[j][i], err = plan.evalMetric(ctx, i, m, a, q.Precision)
				if err != nil {
					return Result{}, err
				}
			}
		}
		if err := memory.reserve(cellTextBytes(result.MetricColumnTotals[j])); err != nil {
			return Result{}, err
		}
		result.Totals[j] = result.MetricColumnTotals[j][0]
	}
	// Compare precomputed exact numeric totals. Never sort by the rounded
	// display string or float64 (audit amounts can exceed 2^53).
	labelSort := q.Sort == "label_asc" || q.Sort == "label_desc"
	// Equal canonical totals share one parsed number, even across many groups.
	var order map[string]*big.Rat
	if !labelSort {
		order = make(map[string]*big.Rat)
		for _, row := range result.Rows {
			if err := ctx.Err(); err != nil {
				return Result{}, err
			}
			exact := row.MetricTotals[sortMetricIdx].Exact
			if _, seen := order[exact]; !seen {
				order[exact], _ = new(big.Rat).SetString(exact)
			}
		}
	}
	sort.SliceStable(result.Rows, func(i, j int) bool {
		if ctx.Err() != nil {
			return false
		}
		a, b := result.Rows[i], result.Rows[j]
		if labelSort {
			cmp := slices.Compare(a.Keys, b.Keys)
			if q.Sort == "label_desc" {
				return cmp > 0
			}
			return cmp < 0
		}
		x, y := order[a.MetricTotals[sortMetricIdx].Exact], order[b.MetricTotals[sortMetricIdx].Exact]
		if (x == nil) != (y == nil) {
			return x != nil // Missing aggregates sort last in either direction.
		}
		if x != y && x != nil && y != nil {
			if cmp := x.Cmp(y); cmp != 0 {
				if q.Sort == "value_asc" {
					return cmp < 0
				}
				return cmp > 0
			}
		}
		return slices.Compare(a.Keys, b.Keys) < 0
	})
	// Apply all comparisons on the complete, untruncated original groups before
	// Top-N truncation or TopOther rollup so parent subtotals, rankings, and
	// year-over-year lookups for kept categories never depend on Top/TopOther.
	if err := applyComparisons(ctx, q, &result, groups, colTotals, grand, plan, &distinctUsed, memory); err != nil {
		return Result{}, err
	}
	if q.Top > 0 && len(result.Rows) > q.Top {
		if q.TopOther {
			tail := result.Rows[q.Top:]
			otherGroup := &metricGroup{
				buckets: make(map[string][]accumulator),
				total:   make([]accumulator, stateCount),
			}
			otherDistinct := 0
			for _, tailRow := range tail {
				if err := ctx.Err(); err != nil {
					return Result{}, err
				}
				g := groups.lookup(tailRow.Keys)
				if g == nil {
					continue
				}
				otherGroup.count += g.count
				if err := mergeMetrics(ctx, otherGroup.total, g.total, fullNeeds, &otherDistinct, memory); err != nil {
					return Result{}, err
				}
				for _, col := range g.columns {
					bucket := otherGroup.buckets[col]
					if bucket == nil {
						if err := memory.reserve(int64(stateCount)*192 + 64); err != nil {
							return Result{}, err
						}
						bucket = make([]accumulator, stateCount)
						otherGroup.buckets[col] = bucket
						otherGroup.columns = append(otherGroup.columns, col)
					}
					bkt, _ := g.bucketFor(col)
					if err := mergeMetrics(ctx, bucket, bkt, fullNeeds, &otherDistinct, memory); err != nil {
						return Result{}, err
					}
				}
			}
			otherKeys := make([]string, len(rowFields))
			if len(otherKeys) > 0 {
				otherKeys[0] = "其他"
			}
			otherRow := ResultRow{
				Keys:         otherKeys,
				Count:        otherGroup.count,
				IsOther:      true,
				OtherCount:   len(tail),
				Values:       make([]Cell, len(result.ColumnKeys)),
				MetricValues: make([][]Cell, len(result.ColumnKeys)),
				MetricTotals: make([]Cell, count),
			}
			for i, m := range metrics {
				otherRow.MetricTotals[i], err = plan.evalMetric(ctx, i, m, otherGroup.total, q.Precision)
				if err != nil {
					return Result{}, err
				}
			}
			if err := memory.reserve(cellTextBytes(otherRow.MetricTotals)); err != nil {
				return Result{}, err
			}
			otherRow.Total = otherRow.MetricTotals[0]
			for j, col := range result.ColumnKeys {
				otherRow.MetricValues[j] = make([]Cell, count)
				if a, ok := otherGroup.bucketFor(col); ok {
					for i, m := range metrics {
						otherRow.MetricValues[j][i], err = plan.evalMetric(ctx, i, m, a, q.Precision)
						if err != nil {
							return Result{}, err
						}
					}
				}
				if err := memory.reserve(cellTextBytes(otherRow.MetricValues[j])); err != nil {
					return Result{}, err
				}
				otherRow.Values[j] = otherRow.MetricValues[j][0]
			}
			if err := applyOtherRowComparisons(ctx, q, &result, &otherRow, otherGroup, plan, &distinctUsed, memory); err != nil {
				return Result{}, err
			}
			rolled := make([]ResultRow, q.Top+1)
			copy(rolled, result.Rows[:q.Top])
			rolled[q.Top] = otherRow
			clear(result.Rows[q.Top:])
			result.Rows = rolled
		} else {
			clear(result.Rows[q.Top:])
			result.Rows = result.Rows[:q.Top:q.Top]
			result.Truncated = true
		}
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if progress != nil {
		progress(result.Scanned)
	}
	return result, nil
}

type DrillRow struct {
	Row      int           `json:"row"`
	Cells    []string      `json:"cells"`
	Sequence int64         `json:"sequence,omitempty"`
	Origin   *SourceOrigin `json:"origin,omitempty"`
}
type DrillResult struct {
	Fields  []Field    `json:"fields"`
	Rows    []DrillRow `json:"rows"`
	HasMore bool       `json:"hasMore"`
	Scanned int64      `json:"scanned"`
}

// Drill repeats the *same filters and transforms* as the pivot, returning
// physical Excel row identifiers. It never reconstructs detail from rounded
// aggregates (which would be lossy).
func Drill(ctx context.Context, q Query, fields []Field, keys []string, colKey string, offset, limit int, scan Scan) (DrillResult, error) {
	var column *string
	if len(q.Columns) > 0 {
		column = &colKey
	}
	return DrillScope(ctx, q, fields, keys, column, offset, limit, scan)
}

// A nil column means the row subtotal across every column; a pointer to ""
// selects the actual blank column category. Legacy Drill keeps its old rule.
func DrillScope(ctx context.Context, q Query, fields []Field, keys []string, column *string, offset, limit int, scan Scan) (DrillResult, error) {
	var res DrillResult
	if err := Validate(q, fields); err != nil {
		return res, err
	}
	if validateDetailKeys(q, keys) != nil || column != nil && len(q.Columns) == 0 || offset < 0 || offset > formats.ExcelRows || limit < 1 || limit > 200 {
		return res, errors.New("下钻范围无效")
	}
	// The UI displays a bounded number of columns, but filters and pivot
	// dimensions may reference any of the 256 available source columns.
	// Validating only the displayed prefix rejects valid drill-through on
	// wide investment ledgers. Load every required predicate column while
	// transferring at most 40 detail columns to the browser.
	prepared, err := compileQueryFilters(q)
	if err != nil {
		return res, err
	}
	compiledSteps := compileTransforms(q.Transforms)
	res.Fields = fields[:min(40, len(fields))]
	need := required(q)
	for _, f := range res.Fields {
		need = append(need, f.ID)
	}
	sort.Strings(need)
	need = unique(need)
	matched := 0
	err = scan(ctx, need, func(rec Record) error {
		res.Scanned++
		vals, err := withCompiledTransforms(ctx, rec, compiledSteps)
		if err != nil {
			return err
		}
		if !prepared.matches(vals) {
			return nil
		}
		for i, id := range q.Rows[:len(keys)] {
			if vals[id].Text != keys[i] {
				return nil
			}
		}
		if column != nil && vals[q.Columns[0]].Text != *column {
			return nil
		}
		matched++
		if matched <= offset {
			return nil
		}
		if len(res.Rows) >= limit {
			res.HasMore = true
			return errDrillStop
		}
		cells := make([]string, len(res.Fields))
		for i, f := range res.Fields {
			cells[i] = vals[f.ID].Text
		}
		res.Rows = append(res.Rows, DrillRow{Row: rec.Number, Cells: cells, Sequence: rec.Sequence, Origin: rec.Origin})
		return nil
	})
	if err != nil && !errors.Is(err, errDrillStop) {
		return res, err
	}
	return res, nil
}

var errDrillStop = errors.New("drill page complete")

func unique(in []string) []string {
	if len(in) == 0 {
		return in
	}
	out := in[:1]
	for _, s := range in[1:] {
		if s != out[len(out)-1] {
			out = append(out, s)
		}
	}
	return out
}

// CollectDetails materializes a *bounded*, explicitly requested set of source
// rows into an editable snapshot. It does not mutate source data. Unlike paged
// Drill, it makes just one pass, preserving physical source-row provenance and
// the output of non-destructive calculated columns. A nil keys slice means
// "all records passing the filters"; non-nil keys select a particular group.
//
// Returned columns are: source row number, the selected original fields, then
// computed columns. It stops after the first additional matching row so the
// caller can explain truncation without ever claiming a complete extract.
func CollectDetails(ctx context.Context, q Query, fields []Field, keys []string, colKey string, limit int, scan Scan) ([]string, [][]string, bool, error) {
	var column *string
	if keys != nil && len(q.Columns) > 0 {
		column = &colKey
	}
	return CollectDetailsScope(ctx, q, fields, keys, column, limit, scan)
}

func CollectDetailsScope(ctx context.Context, q Query, fields []Field, keys []string, column *string, limit int, scan Scan) ([]string, [][]string, bool, error) {
	if err := Validate(q, fields); err != nil {
		return nil, nil, false, err
	}
	if keys != nil && validateDetailKeys(q, keys) != nil || column != nil && len(q.Columns) == 0 {
		return nil, nil, false, errors.New("明细分组条件与透视维度不匹配")
	}
	if limit < 1 || limit > 10000 {
		return nil, nil, false, errors.New("明细提取行数超出限制")
	}
	prepared, err := compileQueryFilters(q)
	if err != nil {
		return nil, nil, false, err
	}
	compiledSteps := compileTransforms(q.Transforms)
	// Reserve one column for the immutable original row number and up to
	// twelve additional transform fields. This respects the edit-sheet width.
	provenance := detailOriginColumns(q)
	maxOriginal := min(len(fields), MaxSheetCols-len(provenance)-len(q.Transforms))
	maxOriginal = min(maxOriginal, 80-len(required(q)))
	if maxOriginal < 0 {
		maxOriginal = 0
	}
	if maxOriginal > 60 {
		maxOriginal = 60
	}
	outputFields := fields[:maxOriginal]
	columns := make([]string, 0, 1+len(outputFields)+len(q.Transforms))
	columns = append(columns, provenance...)
	need := required(q)
	for _, f := range outputFields {
		columns = append(columns, f.Name)
		need = append(need, f.ID)
	}
	for _, step := range q.Transforms {
		columns = append(columns, step.Name)
	}
	sort.Strings(need)
	need = unique(need)
	rows := make([][]string, 0, min(limit, 256))
	truncated := false
	err = scan(ctx, need, func(rec Record) error {
		vals, err := withCompiledTransforms(ctx, rec, compiledSteps)
		if err != nil {
			return err
		}
		if !prepared.matches(vals) {
			return nil
		}
		if keys != nil {
			for i, field := range q.Rows[:len(keys)] {
				if vals[field].Text != keys[i] {
					return nil
				}
			}
		}
		if column != nil && vals[q.Columns[0]].Text != *column {
			return nil
		}
		if len(rows) >= limit {
			truncated = true
			return errDrillStop
		}
		row := make([]string, 0, len(columns))
		row = append(row, detailOriginCells(rec, outputFields)...)
		for _, f := range outputFields {
			row = append(row, vals[f.ID].Text)
		}
		for _, step := range q.Transforms {
			row = append(row, vals[step.ID].Text)
		}
		rows = append(rows, row)
		return nil
	})
	if err != nil && !errors.Is(err, errDrillStop) {
		return nil, nil, false, err
	}
	return columns, rows, truncated, nil
}
