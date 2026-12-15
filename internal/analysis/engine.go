package analysis

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"sort"
	"strings"
	"time"
)

const (
	MaxGroupKeys = 5000
	MaxColumns   = 32
	MaxCells     = 20000
	MaxDistinct  = 300000
)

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
	hasSteps := len(compiledSteps) > 0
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
		hasIssue := false
		if included {
			hasIssue = plan.prepare(values, inputs)
		}
		if hasSteps || hasIssue {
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
			bucket = g.lookupColBucket(column)
			if bucket == nil {
				if err := memory.reserve(int64(stateCount)*192 + 64); err != nil {
					return err
				}
				if groups.len()*colCount*count > MaxCells {
					return errors.New("透视表维度组合过大，请先筛选数据")
				}
				bucket = make([]accumulator, stateCount)
				g.addColBucket(column, bucket)
			}
		}

		for i := range plan.fields {
			field := &plan.fields[i]
			input := &inputs[i]
			if err := bucket[i].addPtr(input, field.needs, &distinctUsed, memory); err != nil {
				return err
			}
			// Enforce the global set and byte limits on the source row that
			// incurs them, including memberships in all three totals.
			if field.needs.distinct {
				v := input.valuePtr()
				if v.Text != "" && !v.MissingCache {
					if err := g.total[i].addDistinct(v.Text, &distinctUsed, memory); err != nil {
						return err
					}
					if err := grand[i].addDistinct(v.Text, &distinctUsed, memory); err != nil {
						return err
					}
					if err := colTotal[i].addDistinct(v.Text, &distinctUsed, memory); err != nil {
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
	if !hasCol && singleColTotal != nil {
		colTotals[""] = singleColTotal
	}
	return finalizePivot(ctx, q, rowFields, metrics, plan, having, result, groups, colTotals, grand, distinctUsed, true, memory, progress)
}

func rollupTotalsAndHaving(
	ctx context.Context,
	q Query,
	metrics []Metric,
	plan metricPlan,
	having []preparedHaving,
	groups *groupTable,
	colTotals map[string][]accumulator,
	grand []accumulator,
	needs, fullNeeds []metricNeeds,
	distinctUsed int,
	memory *queryMemory,
) (map[string][]accumulator, []accumulator, int, error) {
	count := len(metrics)
	stateCount := len(plan.fields)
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
				return nil, nil, distinctUsed, err
			}
		}
		totalNeeds, used := needs, &distinctUsed
		if len(having) > 0 {
			totals := make([]Cell, count)
			for i, m := range metrics {
				totals[i], err = plan.evalMetric(ctx, i, m, g.total, q.Precision)
				if err != nil {
					return nil, nil, distinctUsed, err
				}
			}
			if !matchHaving(totals, having) {
				groups.drop(g)
				continue
			}
			for _, a := range g.total {
				recountDistinct += len(a.distinct)
			}
			for _, column := range g.columns {
				if bkt, ok := g.bucketFor(column); ok {
					for _, a := range bkt {
						recountDistinct += len(a.distinct)
					}
				}
			}
			if recountDistinct > MaxDistinct {
				return nil, nil, recountDistinct, errDistinctLimit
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
				return nil, nil, *used, err
			}
		}
		if err := mergeMetrics(ctx, grand, g.total, totalNeeds, used, memory); err != nil {
			return nil, nil, *used, err
		}
	}
	if len(having) > 0 {
		distinctUsed = recountDistinct
	}
	return colTotals, grand, distinctUsed, nil
}

func sortColumnKeys(
	ctx context.Context,
	q Query,
	metrics []Metric,
	plan metricPlan,
	colTotals map[string][]accumulator,
	sortMetricIdx int,
) ([]string, error) {
	keys := make([]string, 0, len(colTotals))
	for key := range colTotals {
		keys = append(keys, key)
	}
	switch q.ColumnSort {
	case "label_desc":
		sort.SliceStable(keys, func(i, j int) bool { return keys[i] > keys[j] })
	case "value_desc", "value_asc":
		colOrder := make(map[string]*big.Rat, len(keys))
		for _, col := range keys {
			cell, err := plan.evalMetric(ctx, sortMetricIdx, metrics[sortMetricIdx], colTotals[col], q.Precision)
			if err != nil {
				return nil, err
			}
			v, _ := new(big.Rat).SetString(cell.Exact)
			colOrder[col] = v
		}
		sort.SliceStable(keys, func(i, j int) bool {
			a, b := keys[i], keys[j]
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
		sort.Strings(keys)
	}
	return keys, nil
}

func buildResultRows(
	ctx context.Context,
	q Query,
	metrics []Metric,
	plan metricPlan,
	groups *groupTable,
	colKeys []string,
	memory *queryMemory,
) ([]ResultRow, error) {
	count := len(metrics)
	rows := make([]ResultRow, 0, groups.len())
	var err error
	for _, g := range groups.order {
		if g.dropped {
			continue
		}
		rr := ResultRow{
			Keys:         g.keys,
			Count:        g.count,
			Values:       make([]Cell, len(colKeys)),
			MetricValues: make([][]Cell, len(colKeys)),
			MetricTotals: make([]Cell, count),
		}
		for i, m := range metrics {
			rr.MetricTotals[i], err = plan.evalMetric(ctx, i, m, g.total, q.Precision)
			if err != nil {
				return nil, err
			}
		}
		if err := memory.reserve(cellTextBytes(rr.MetricTotals)); err != nil {
			return nil, err
		}
		rr.Total = rr.MetricTotals[0]
		// Limit each slice's capacity so appending a comparison cannot
		// overwrite a neighboring bucket in the shared row allocation.
		cells := make([]Cell, len(colKeys)*count)
		for j, col := range colKeys {
			end := (j + 1) * count
			rr.MetricValues[j] = cells[j*count : end : end]
			// A sole populated column has the same exact aggregate as its
			// row total. Give comparisons their own independently writable cells.
			if len(g.columns) == 1 && g.columns[0] == col {
				copy(rr.MetricValues[j], rr.MetricTotals)
			} else if a, ok := g.bucketFor(col); ok {
				for i, m := range metrics {
					rr.MetricValues[j][i], err = plan.evalMetric(ctx, i, m, a, q.Precision)
					if err != nil {
						return nil, err
					}
				}
			}
			if err := memory.reserve(cellTextBytes(rr.MetricValues[j])); err != nil {
				return nil, err
			}
			rr.Values[j] = rr.MetricValues[j][0]
		}
		rows = append(rows, rr)
	}
	return rows, nil
}

func buildTopOtherRow(
	ctx context.Context,
	q Query,
	rowFields []string,
	metrics []Metric,
	plan metricPlan,
	groups *groupTable,
	result *Result,
	tail []ResultRow,
	fullNeeds []metricNeeds,
	distinctUsed *int,
	memory *queryMemory,
) (ResultRow, error) {
	count := len(metrics)
	stateCount := len(plan.fields)
	otherGroup := &metricGroup{
		total: make([]accumulator, stateCount),
	}
	otherDistinct := 0
	for _, tailRow := range tail {
		if err := ctx.Err(); err != nil {
			return ResultRow{}, err
		}
		g := groups.lookup(tailRow.Keys)
		if g == nil {
			continue
		}
		otherGroup.count += g.count
		if err := mergeMetrics(ctx, otherGroup.total, g.total, fullNeeds, &otherDistinct, memory); err != nil {
			return ResultRow{}, err
		}
		for _, col := range g.columns {
			bucket := otherGroup.lookupColBucket(col)
			if bucket == nil {
				if err := memory.reserve(int64(stateCount)*192 + 64); err != nil {
					return ResultRow{}, err
				}
				bucket = make([]accumulator, stateCount)
				otherGroup.addColBucket(col, bucket)
			}
			bkt, _ := g.bucketFor(col)
			if err := mergeMetrics(ctx, bucket, bkt, fullNeeds, &otherDistinct, memory); err != nil {
				return ResultRow{}, err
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
	var err error
	for i, m := range metrics {
		otherRow.MetricTotals[i], err = plan.evalMetric(ctx, i, m, otherGroup.total, q.Precision)
		if err != nil {
			return ResultRow{}, err
		}
	}
	if err := memory.reserve(cellTextBytes(otherRow.MetricTotals)); err != nil {
		return ResultRow{}, err
	}
	otherRow.Total = otherRow.MetricTotals[0]
	for j, col := range result.ColumnKeys {
		otherRow.MetricValues[j] = make([]Cell, count)
		if a, ok := otherGroup.bucketFor(col); ok {
			for i, m := range metrics {
				otherRow.MetricValues[j][i], err = plan.evalMetric(ctx, i, m, a, q.Precision)
				if err != nil {
					return ResultRow{}, err
				}
			}
		}
		if err := memory.reserve(cellTextBytes(otherRow.MetricValues[j])); err != nil {
			return ResultRow{}, err
		}
		otherRow.Values[j] = otherRow.MetricValues[j][0]
	}
	if err := applyOtherRowComparisons(ctx, q, result, &otherRow, otherGroup, plan, distinctUsed, memory); err != nil {
		return ResultRow{}, err
	}
	return otherRow, nil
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
	var err error
	colTotals, grand, distinctUsed, err = rollupTotalsAndHaving(ctx, q, metrics, plan, having, groups, colTotals, grand, needs, fullNeeds, distinctUsed, memory)
	if err != nil {
		return Result{}, err
	}
	sortMetricIdx := q.SortMetric
	if sortMetricIdx < 0 || sortMetricIdx >= count {
		sortMetricIdx = 0
	}
	result.ColumnKeys, err = sortColumnKeys(ctx, q, metrics, plan, colTotals, sortMetricIdx)
	if err != nil {
		return Result{}, err
	}
	result.Rows, err = buildResultRows(ctx, q, metrics, plan, groups, result.ColumnKeys, memory)
	if err != nil {
		return Result{}, err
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
			otherRow, err := buildTopOtherRow(ctx, q, rowFields, metrics, plan, groups, &result, result.Rows[q.Top:], fullNeeds, &distinctUsed, memory)
			if err != nil {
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
