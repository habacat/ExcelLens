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

type queryMemory struct {
	used    int64
	samples int
}

func (m *queryMemory) reserve(size int64) error {
	if size < 0 || size > queryMemoryLimit-m.used {
		return errQueryMemory
	}
	m.used += size
	return nil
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
	keys    []string
	count   int64
	buckets map[string][]accumulator
	columns []string // first-seen order for reproducible bounded subtotal arithmetic
	total   []accumulator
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
	if len(q.Columns) > 0 {
		result.ColumnField = q.Columns[0]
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
	groups := make(map[string]*metricGroup)
	var groupOrder []string
	grand := make([]accumulator, stateCount)
	colTotals := make(map[string][]accumulator)
	var distinctUsed int
	memory := &queryMemory{}
	lastReport := time.Now()
	var scanned int64
	readQuery := q
	readQuery.Rows = rowFields
	need := required(readQuery)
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
		rowKeys := make([]string, len(rowFields))
		for i, id := range rowFields {
			rowKeys[i] = values[id].Text
		}
		column := ""
		if len(q.Columns) > 0 {
			column = values[q.Columns[0]].Text
		}
		colTotal := colTotals[column]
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
		key := groupKey(rowKeys)
		g := groups[key]
		if g == nil {
			if err := memory.reserve(int64(len(key))*2 + 256 + int64(stateCount)*128); err != nil {
				return err
			}
			if len(groups) >= MaxGroupKeys {
				return fmt.Errorf("行维度分类超过 %d 个，请先筛选或选用低基数字段", MaxGroupKeys)
			}
			g = &metricGroup{keys: rowKeys, buckets: make(map[string][]accumulator), total: make([]accumulator, stateCount)}
			groups[key] = g
			groupOrder = append(groupOrder, key)
		}
		bucket, exists := g.buckets[column]
		if !exists {
			if err := memory.reserve(int64(stateCount)*128 + 64); err != nil {
				return err
			}
			if len(groups)*len(colTotals)*count > MaxCells {
				return errors.New("透视表维度组合过大，请先筛选数据")
			}
			bucket = make([]accumulator, stateCount)
			g.buckets[column] = bucket
			g.columns = append(g.columns, column)
		}
		for i, field := range plan.fields {
			input := inputs[i]
			if err := bucket[i].add(input, field.needs, &distinctUsed, memory); err != nil {
				return err
			}
			// Enforce the global set and byte limits on the source row that
			// incurs them, including memberships in all three totals.
			if field.needs.distinct && input.value.Text != "" && !input.value.MissingCache {
				for _, total := range []*accumulator{&g.total[i], &grand[i], &colTotal[i]} {
					if err := total.addDistinct(input.value.Text, &distinctUsed, memory); err != nil {
						return err
					}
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
	// Combine counts and exact numeric states before rendering or applying Top.
	// Distinct sets have already been admitted during the source scan.
	needs := make([]metricNeeds, stateCount)
	fullNeeds := make([]metricNeeds, stateCount)
	for i, field := range plan.fields {
		needs[i] = field.needs
		needs[i].distinct = false
		fullNeeds[i] = field.needs
	}
	// Merge in encounter order. Intermediate reduced fractions near the bit
	// ceiling must not depend on the iteration order of Go maps.
	recountDistinct := 0
	if len(having) > 0 {
		colTotals = make(map[string][]accumulator)
		grand = make([]accumulator, stateCount)
	}
	for _, key := range groupOrder {
		g := groups[key]
		for _, column := range g.columns {
			if err := mergeMetrics(ctx, g.total, g.buckets[column], needs, &distinctUsed, memory); err != nil {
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
				delete(groups, key)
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
			if err := mergeMetrics(ctx, ct, g.buckets[column], totalNeeds, used, memory); err != nil {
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
	result.Rows = make([]ResultRow, 0, len(groups))
	for _, g := range groups {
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
			if a, ok := g.buckets[col]; ok {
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
	// A total cell stays at the same address while its row moves. This avoids
	// re-encoding dimension keys for every comparison of potentially long rows.
	var order map[*Cell]*big.Rat
	if !labelSort {
		order = make(map[*Cell]*big.Rat, len(result.Rows))
		for _, row := range result.Rows {
			if err := ctx.Err(); err != nil {
				return Result{}, err
			}
			cell := &row.MetricTotals[sortMetricIdx]
			value, _ := new(big.Rat).SetString(cell.Exact)
			order[cell] = value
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
		x, y := order[&a.MetricTotals[sortMetricIdx]], order[&b.MetricTotals[sortMetricIdx]]
		if (x == nil) != (y == nil) {
			return x != nil // Missing aggregates sort last in either direction.
		}
		if x != nil && y != nil {
			if cmp := x.Cmp(y); cmp != 0 {
				if q.Sort == "value_asc" {
					return cmp < 0
				}
				return cmp > 0
			}
		}
		return slices.Compare(a.Keys, b.Keys) < 0
	})
	var otherGroup *metricGroup
	if q.Top > 0 && q.TopOther && len(result.Rows) > q.Top {
		tail := result.Rows[q.Top:]
		otherGroup = &metricGroup{
			buckets: make(map[string][]accumulator),
			total:   make([]accumulator, stateCount),
		}
		otherDistinct := 0
		for _, tailRow := range tail {
			if err := ctx.Err(); err != nil {
				return Result{}, err
			}
			g := groups[groupKey(tailRow.Keys)]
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
					if err := memory.reserve(int64(stateCount)*128 + 64); err != nil {
						return Result{}, err
					}
					bucket = make([]accumulator, stateCount)
					otherGroup.buckets[col] = bucket
					otherGroup.columns = append(otherGroup.columns, col)
				}
				if err := mergeMetrics(ctx, bucket, g.buckets[col], fullNeeds, &otherDistinct, memory); err != nil {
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
			if a, ok := otherGroup.buckets[col]; ok {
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
		rolled := make([]ResultRow, q.Top+1)
		copy(rolled, result.Rows[:q.Top])
		rolled[q.Top] = otherRow
		clear(result.Rows[q.Top:])
		result.Rows = rolled
	}
	if err := applyComparisons(ctx, q, &result, groups, otherGroup, colTotals, grand, plan, &distinctUsed, memory); err != nil {
		return Result{}, err
	}
	if q.Top > 0 && !q.TopOther && len(result.Rows) > q.Top {
		clear(result.Rows[q.Top:])
		result.Rows = result.Rows[:q.Top:q.Top]
		result.Truncated = true
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if progress != nil {
		progress(scanned)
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
