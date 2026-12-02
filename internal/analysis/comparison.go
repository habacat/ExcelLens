package analysis

import (
	"context"
	"errors"
	"fmt"
	"math/big"
)

// ComparisonLabel is shared by exact exports and describes units without
// implying that a rational ratio is already multiplied by one hundred.
func ComparisonLabel(metric Metric) string {
	axisPrefix := ""
	if metric.ComparisonAxis == "columns" {
		axisPrefix = "沿列"
	}
	switch metric.Comparison {
	case "percent_grand":
		return "占范围总计（比值，1=100%）"
	case "percent_row":
		return "占行合计（比值，1=100%）"
	case "percent_column":
		return "占列合计（比值，1=100%）"
	case "percent_parent":
		return "占父级小计（比值，1=100%）"
	case "running_total", "running_percent":
		axis := "沿行累计"
		if metric.ComparisonAxis == "columns" {
			axis = "沿列累计"
		}
		if metric.Comparison == "running_percent" {
			axis += "占比（比值，1=100%）"
		}
		return axis
	case "rank":
		return axisPrefix + "降序排名"
	case "rank_asc":
		return axisPrefix + "升序排名"
	case "dense_rank":
		return axisPrefix + "密集排名"
	case "rank_parent":
		return "组内降序排名"
	case "rank_parent_asc":
		return "组内升序排名"
	case "diff_prev":
		return axisPrefix + "环比差值"
	case "pct_change_prev":
		return axisPrefix + "环比增长率（比值，1=100%）"
	case "yoy_diff":
		return axisPrefix + "同比差值"
	case "yoy_pct":
		return axisPrefix + "同比增长率（比值，1=100%）"
	case "moving_avg":
		w := metric.ComparisonWindow
		if w == 0 {
			w = 3
		}
		return fmt.Sprintf("%s%d期移动平均", axisPrefix, w)
	}
	return ""
}

func outputCell(cell Cell) (text string, numeric, percent bool) {
	if value := cell.Comparison; value != nil {
		if value.Status != "" {
			return value.Display, false, false
		}
		return value.Exact, value.Exact != "", value.Percent
	}
	return cell.Exact, cell.Exact != "", false
}

// ComparedValue is a presentation result, never a replacement for the original
// aggregate in Cell. Percent values are exact ratios (one means 100 percent).
type ComparedValue struct {
	Mode        string `json:"mode"`
	Axis        string `json:"axis,omitempty"`
	Display     string `json:"display"`
	Exact       string `json:"exact"`
	Status      string `json:"status,omitempty"`
	Percent     bool   `json:"percent,omitempty"`
	Numerator   string `json:"numerator,omitempty"`
	Denominator string `json:"denominator,omitempty"`
}

func HasComparisons(q Query) bool {
	for _, metric := range q.Metrics {
		if metric.Comparison != "" || metric.ComparisonAxis != "" || metric.ComparisonWindow != 0 {
			return true
		}
	}
	return false
}

func isSeriesComparison(mode string) bool {
	switch mode {
	case "rank", "rank_asc", "dense_rank", "rank_parent", "rank_parent_asc", "diff_prev", "pct_change_prev", "yoy_diff", "yoy_pct", "moving_avg":
		return true
	}
	return false
}

func ValidateComparisons(q Query) error {
	for _, metric := range q.Metrics {
		switch metric.Comparison {
		case "", "percent_grand", "percent_row", "percent_column", "percent_parent", "rank_parent", "rank_parent_asc":
			if metric.ComparisonAxis != "" {
				return errors.New("只有累计、排名、同环比或移动平均指标可以指定行列方向")
			}
			if metric.ComparisonWindow != 0 {
				return errors.New("只有移动平均指标可以设置窗口期数")
			}
		case "running_total", "running_percent", "rank", "rank_asc", "dense_rank", "diff_prev", "pct_change_prev", "yoy_diff", "yoy_pct":
			if metric.ComparisonAxis != "" && metric.ComparisonAxis != "rows" && metric.ComparisonAxis != "columns" {
				return errors.New("比较方向无效，请选择沿行或沿列")
			}
			if metric.ComparisonWindow != 0 {
				return errors.New("只有移动平均指标可以设置窗口期数")
			}
		case "moving_avg":
			if metric.ComparisonAxis != "" && metric.ComparisonAxis != "rows" && metric.ComparisonAxis != "columns" {
				return errors.New("比较方向无效，请选择沿行或沿列")
			}
			if metric.ComparisonWindow != 0 && (metric.ComparisonWindow < 2 || metric.ComparisonWindow > 24) {
				return errors.New("移动平均窗口期数须在 2 至 24 之间")
			}
		default:
			return errors.New("指标比较方式不支持")
		}
	}
	return nil
}

func running(metric Metric) bool {
	return metric.Comparison == "running_total" || metric.Comparison == "running_percent"
}

func applyMetricNeedsForPlan(needs []metricNeeds, plan metricPlan, i int, metric Metric) {
	if metric.Aggregate == "formula" {
		if i < len(plan.formulas) && plan.formulas[i] != nil {
			for _, ref := range plan.formulas[i].aggRefs {
				applyAggNeed(&needs[ref.slot], ref.agg.agg)
			}
		}
		return
	}
	if plan.slots[i] >= 0 && plan.slots[i] < len(needs) {
		applyAggNeed(&needs[plan.slots[i]], metric.Aggregate)
	}
}

func comparisonNeeds(metrics []Metric, plan metricPlan, columns bool) []metricNeeds {
	needs := make([]metricNeeds, len(plan.fields))
	for i, metric := range metrics {
		if !running(metric) || (metric.ComparisonAxis == "columns") != columns {
			continue
		}
		applyMetricNeedsForPlan(needs, plan, i, metric)
	}
	return needs
}

func parentComparisonNeeds(metrics []Metric, plan metricPlan) ([]metricNeeds, bool) {
	needs := make([]metricNeeds, len(plan.fields))
	has := false
	for i, metric := range metrics {
		if metric.Comparison != "percent_parent" {
			continue
		}
		has = true
		applyMetricNeedsForPlan(needs, plan, i, metric)
	}
	return needs, has
}

// Merge original accumulator states, not displayed subtotals. Average keeps
// its original weighting and distinct unions the original text sets.
func mergeMetrics(ctx context.Context, target, source []accumulator, needs []metricNeeds, used *int, memory *queryMemory) error {
	if len(source) == 0 {
		return nil
	}
	for i, need := range needs {
		if need == (metricNeeds{}) {
			continue
		}
		a, b := &target[i], &source[i]
		if need.count {
			a.count += b.count
		}
		if need.number {
			a.numericCount += b.numericCount
		}
		wantNum := need.sum || need.sumSq || need.min || need.max || need.samples
		if wantNum && b.hasAnyNumericState() {
			mergedFixed := false
			if !a.isRatMode() && !b.isRatMode() {
				newSumLo, newSumHi, newSumScale := a.sumLo, a.sumHi, a.sumScale
				newHasSum := a.flags&accFlagHasFixedSum != 0
				newSqLo, newSqHi, newSqScale := a.sumSqLo, a.sumSqHi, a.sumSqScale
				newHasSq := a.flags&accFlagHasFixedSq != 0
				overflow := false

				if need.sum && b.flags&accFlagHasFixedSum != 0 {
					if !newHasSum {
						newSumLo, newSumHi, newSumScale = b.sumLo, b.sumHi, b.sumScale
						newHasSum = true
					} else {
						var ok bool
						newSumLo, newSumHi, newSumScale, ok = addFixed128(newSumLo, newSumHi, newSumScale, b.sumLo, b.sumHi, b.sumScale)
						if !ok {
							overflow = true
						}
					}
				}
				if !overflow && need.sumSq && b.flags&accFlagHasFixedSq != 0 {
					if !newHasSq {
						newSqLo, newSqHi, newSqScale = b.sumSqLo, b.sumSqHi, b.sumSqScale
						newHasSq = true
					} else {
						var ok bool
						newSqLo, newSqHi, newSqScale, ok = addUFixed128(newSqLo, newSqHi, newSqScale, b.sumSqLo, b.sumSqHi, b.sumSqScale)
						if !ok {
							overflow = true
						}
					}
				}
				if !overflow {
					if need.samples && len(b.fixedSamples) > 0 {
						if memory != nil {
							if err := memory.reserve(int64(len(b.fixedSamples)) * 24); err != nil {
								return err
							}
						}
						a.fixedSamples = append(a.fixedSamples, b.fixedSamples...)
						a.setSorted(false)
					}
					if newHasSum {
						a.sumLo, a.sumHi, a.sumScale = newSumLo, newSumHi, newSumScale
						a.flags |= accFlagHasFixedSum
					}
					if newHasSq {
						a.sumSqLo, a.sumSqHi, a.sumSqScale = newSqLo, newSqHi, newSqScale
						a.flags |= accFlagHasFixedSq
					}
					if need.min && b.flags&accFlagHasFixedMin != 0 && (a.flags&accFlagHasFixedMin == 0 || cmpFixed128(b.minLo, b.minHi, b.minScale, a.minLo, a.minHi, a.minScale) < 0) {
						a.minLo, a.minHi, a.minScale = b.minLo, b.minHi, b.minScale
						a.flags |= accFlagHasFixedMin
					}
					if need.max && b.flags&accFlagHasFixedMax != 0 && (a.flags&accFlagHasFixedMax == 0 || cmpFixed128(b.maxLo, b.maxHi, b.maxScale, a.maxLo, a.maxHi, a.maxScale) > 0) {
						a.maxLo, a.maxHi, a.maxScale = b.maxLo, b.maxHi, b.maxScale
						a.flags |= accFlagHasFixedMax
					}
					mergedFixed = true
				}
			}
			if !mergedFixed {
				if err := a.promoteToRat(memory); err != nil {
					return err
				}
				if need.sum {
					if bSum := b.sumRat(); bSum != nil {
						if a.sum == nil {
							a.sum = bSum
						} else {
							a.sum.Add(a.sum, bSum)
						}
					}
				}
				if need.sumSq {
					if bSq := b.sumSqRat(); bSq != nil {
						if a.sumSq == nil {
							a.sumSq = bSq
						} else {
							a.sumSq.Add(a.sumSq, bSq)
						}
					}
				}
				if need.min {
					if bMin := b.minRat(); bMin != nil && (a.min == nil || bMin.Cmp(a.min) < 0) {
						a.min = bMin
					}
				}
				if need.max {
					if bMax := b.maxRat(); bMax != nil && (a.max == nil || bMax.Cmp(a.max) > 0) {
						a.max = bMax
					}
				}
				if err := a.checkStorage(memory); err != nil {
					return err
				}
				if need.samples {
					if len(b.samples) > 0 {
						if memory != nil {
							if err := memory.reserve(int64(len(b.samples)) * 8); err != nil {
								return err
							}
						}
						a.samples = append(a.samples, b.samples...)
						a.setSorted(false)
					} else if len(b.fixedSamples) > 0 {
						converted := make([]*big.Rat, len(b.fixedSamples))
						var extra int64
						for k, fs := range b.fixedSamples {
							r := fixed128ToRat(fs.lo, fs.hi, fs.scale)
							converted[k] = r
							extra += 48 + rationalBytes(r)
						}
						if memory != nil {
							if err := memory.reserve(extra); err != nil {
								return err
							}
						}
						a.samples = append(a.samples, converted...)
						a.setSorted(false)
					}
				}
			}
		}
		if need.distinct {
			at := 0
			for key := range b.distinct {
				if at%256 == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				at++
				if err := a.addDistinct(key, used, memory); err != nil {
					return err
				}
			}
		}
	}
	return ctx.Err()
}

func validComparisonCell(cell Cell, metric Metric) bool {
	return cell.Exact != "" && (cell.Count > 0 || metric.Aggregate == "count" || metric.Aggregate == "distinct" || metric.Aggregate == "formula")
}

func reserveComparedValue(value *ComparedValue, memory *queryMemory) error {
	// Account strings and their transient UTF-8/JSON representations as well as
	// the attached object; this is a work budget, not the whole process limit.
	return memory.reserve(256 + 4*int64(len(value.Exact)+len(value.Display)+len(value.Numerator)+len(value.Denominator)))
}

func comparedCell(base Cell, numerator Cell, denominator *Cell, metric Metric, precision int, memory *queryMemory) (Cell, error) {
	value := &ComparedValue{Mode: metric.Comparison, Numerator: numerator.Exact, Percent: metric.Comparison != "running_total"}
	if running(metric) {
		value.Axis = metric.ComparisonAxis
		if value.Axis == "" {
			value.Axis = "rows"
		}
	}
	if denominator != nil {
		value.Denominator = denominator.Exact
	}
	if !validComparisonCell(numerator, metric) {
		value.Status, value.Display = "empty", "无有效值"
	} else if denominator != nil && !validComparisonCell(*denominator, metric) {
		value.Status, value.Display = "empty_denominator", "分母无有效值"
	} else {
		n, ok := new(big.Rat).SetString(numerator.Exact)
		if !ok {
			return Cell{}, errors.New("指标比较的精确聚合值无效")
		}
		if denominator != nil {
			d, ok := new(big.Rat).SetString(denominator.Exact)
			if !ok {
				return Cell{}, errors.New("指标比较的精确分母无效")
			}
			if d.Sign() == 0 {
				value.Status, value.Display = "zero_denominator", "分母为0"
			} else {
				n.Quo(n, d)
			}
		}
		if value.Status == "" {
			if err := checkRational(n); err != nil {
				return Cell{}, err
			}
			value.Exact = decimalExact(n)
			if value.Percent {
				value.Display = decimalDisplay(new(big.Rat).Mul(n, big.NewRat(100, 1)), precision) + "%"
			} else {
				value.Display = decimalDisplay(n, precision)
			}
		}
	}
	if err := reserveComparedValue(value, memory); err != nil {
		return Cell{}, err
	}
	base.Comparison = value
	return base, nil
}

func isPercentComparison(mode string) bool {
	switch mode {
	case "percent_grand", "percent_row", "percent_column", "percent_parent", "running_percent", "pct_change_prev", "yoy_pct":
		return true
	}
	return false
}

func notApplicableCell(base Cell, metric Metric, memory *queryMemory) (Cell, error) {
	axis := ""
	if running(metric) || isSeriesComparison(metric.Comparison) {
		axis = metric.ComparisonAxis
		if axis == "" {
			axis = "rows"
		}
	}
	value := &ComparedValue{
		Mode:    metric.Comparison,
		Axis:    axis,
		Status:  "not_applicable",
		Display: "—",
		Percent: isPercentComparison(metric.Comparison),
	}
	if err := reserveComparedValue(value, memory); err != nil {
		return Cell{}, err
	}
	base.Comparison = value
	return base, nil
}

// Called once after deterministic raw-value sorting and before Top-N / TopOther.
// The complete per-level and per-parent totals come from all original groups.
func applyComparisons(ctx context.Context, q Query, result *Result, groups *groupTable, colTotals map[string][]accumulator, grand []accumulator, plan metricPlan, distinctUsed *int, memory *queryMemory) error {
	if !HasComparisons(q) {
		return nil
	}
	metrics := queryMetrics(q)
	rowNeeds, columnNeeds := comparisonNeeds(metrics, plan, false), comparisonNeeds(metrics, plan, true)
	parentNeeds, hasParent := parentComparisonNeeds(metrics, plan)
	states := len(plan.fields)
	if err := memory.reserve(int64(states*(len(result.ColumnKeys)+3))*256 + int64(len(result.Rows))*128); err != nil {
		return err
	}
	// Precompute parent-group accumulators across ALL original groups (before
	// any Top-N truncation or TopOther rollup) in deterministic row/column order.
	var parentTotalAcc map[string][]accumulator
	var parentColAcc map[string]map[string][]accumulator
	if hasParent && len(result.RowFields) >= 2 {
		parentTotalAcc = make(map[string][]accumulator)
		parentColAcc = make(map[string]map[string][]accumulator)
		for r := range result.Rows {
			if err := ctx.Err(); err != nil {
				return err
			}
			row := &result.Rows[r]
			pKey := groupKey(row.Keys[:len(row.Keys)-1])
			grp := groups.lookup(row.Keys)
			if grp == nil {
				continue
			}
			pt := parentTotalAcc[pKey]
			if pt == nil {
				if err := memory.reserve(int64(states)*192 + 64); err != nil {
					return err
				}
				pt = make([]accumulator, states)
				parentTotalAcc[pKey] = pt
				parentColAcc[pKey] = make(map[string][]accumulator)
			}
			if err := mergeMetrics(ctx, pt, grp.total, parentNeeds, distinctUsed, memory); err != nil {
				return err
			}
			for _, colKey := range grp.columns {
				pc := parentColAcc[pKey][colKey]
				if pc == nil {
					if err := memory.reserve(int64(states)*192 + 64); err != nil {
						return err
					}
					pc = make([]accumulator, states)
					parentColAcc[pKey][colKey] = pc
				}
				bkt, _ := grp.bucketFor(colKey)
				if err := mergeMetrics(ctx, pc, bkt, parentNeeds, distinctUsed, memory); err != nil {
					return err
				}
			}
		}
	}
	prefix := make([]accumulator, states)
	prefixColumns := make([][]accumulator, len(result.ColumnKeys))
	for j := range prefixColumns {
		prefixColumns[j] = make([]accumulator, states)
	}
	// Column-prefix states are reused across rows; releasing their temporary
	// distinct charge avoids charging a succession of dead maps as live memory.
	columnUsed, columnBytes := 0, int64(0)
	columnPrefix := func() []accumulator {
		*distinctUsed -= columnUsed
		memory.used -= columnBytes
		columnUsed, columnBytes = 0, 0
		return make([]accumulator, states)
	}
	mergeColumn := func(target, from []accumulator) error {
		used, bytes := *distinctUsed, memory.used
		err := mergeMetrics(ctx, target, from, columnNeeds, distinctUsed, memory)
		columnUsed += *distinctUsed - used
		columnBytes += memory.used - bytes
		return err
	}
	for r := range result.Rows {
		if err := ctx.Err(); err != nil {
			return err
		}
		row := &result.Rows[r]
		group := groups.lookup(row.Keys)
		if err := mergeMetrics(ctx, prefix, group.total, rowNeeds, distinctUsed, memory); err != nil {
			return err
		}
		across := columnPrefix()
		pKey := ""
		if len(row.Keys) >= 2 {
			pKey = groupKey(row.Keys[:len(row.Keys)-1])
		}
		for j, key := range result.ColumnKeys {
			bkt, _ := group.bucketFor(key)
			if err := mergeMetrics(ctx, prefixColumns[j], bkt, rowNeeds, distinctUsed, memory); err != nil {
				return err
			}
			if err := mergeColumn(across, bkt); err != nil {
				return err
			}
			for m, metric := range metrics {
				if metric.Comparison == "" || isSeriesComparison(metric.Comparison) {
					continue
				}
				numerator := row.MetricValues[j][m]
				var denominator *Cell
				switch metric.Comparison {
				case "percent_grand":
					denominator = &result.MetricGrand[m]
				case "percent_row":
					denominator = &row.MetricTotals[m]
				case "percent_column":
					denominator = &result.MetricColumnTotals[j][m]
				case "percent_parent":
					if len(result.RowFields) >= 2 && parentColAcc[pKey] != nil {
						pCell, err := plan.evalMetric(ctx, m, metric, parentColAcc[pKey][key], q.Precision)
						if err != nil {
							return err
						}
						denominator = &pCell
					} else {
						denominator = &result.MetricColumnTotals[j][m]
					}
				default:
					accs := prefixColumns[j]
					denominator = &result.MetricColumnTotals[j][m]
					if metric.ComparisonAxis == "columns" {
						accs, denominator = across, &row.MetricTotals[m]
					}
					var err error
					numerator, err = plan.evalMetric(ctx, m, metric, accs, q.Precision)
					if err != nil {
						return err
					}
					if metric.Comparison == "running_total" {
						denominator = nil
					}
				}
				cell, err := comparedCell(row.MetricValues[j][m], numerator, denominator, metric, q.Precision, memory)
				if err != nil {
					return err
				}
				row.MetricValues[j][m] = cell
			}
			row.Values[j] = row.MetricValues[j][0]
		}
		for m, metric := range metrics {
			if metric.Comparison == "" || isSeriesComparison(metric.Comparison) {
				continue
			}
			numerator := row.MetricTotals[m]
			denominator := &result.MetricGrand[m]
			if metric.Comparison == "percent_row" || running(metric) && metric.ComparisonAxis == "columns" {
				denominator = &row.MetricTotals[m]
			} else if metric.Comparison == "percent_parent" && len(result.RowFields) >= 2 && parentTotalAcc[pKey] != nil {
				pCell, err := plan.evalMetric(ctx, m, metric, parentTotalAcc[pKey], q.Precision)
				if err != nil {
					return err
				}
				denominator = &pCell
			}
			if running(metric) && metric.ComparisonAxis != "columns" {
				var err error
				numerator, err = plan.evalMetric(ctx, m, metric, prefix, q.Precision)
				if err != nil {
					return err
				}
			}
			if metric.Comparison == "running_total" {
				denominator = nil
			}
			cell, err := comparedCell(row.MetricTotals[m], numerator, denominator, metric, q.Precision, memory)
			if err != nil {
				return err
			}
			row.MetricTotals[m] = cell
		}
		row.Total = row.MetricTotals[0]
	}
	across := columnPrefix()
	for j, key := range result.ColumnKeys {
		if err := mergeColumn(across, colTotals[key]); err != nil {
			return err
		}
		for m, metric := range metrics {
			if metric.Comparison == "" || isSeriesComparison(metric.Comparison) {
				continue
			}
			numerator := result.MetricColumnTotals[j][m]
			denominator := &result.MetricGrand[m]
			if metric.Comparison == "percent_column" || metric.Comparison == "percent_parent" || running(metric) && metric.ComparisonAxis != "columns" {
				denominator = &result.MetricColumnTotals[j][m]
			}
			if running(metric) && metric.ComparisonAxis == "columns" {
				var err error
				numerator, err = plan.evalMetric(ctx, m, metric, across, q.Precision)
				if err != nil {
					return err
				}
			}
			if metric.Comparison == "running_total" {
				denominator = nil
			}
			cell, err := comparedCell(result.MetricColumnTotals[j][m], numerator, denominator, metric, q.Precision, memory)
			if err != nil {
				return err
			}
			result.MetricColumnTotals[j][m] = cell
		}
		result.Totals[j] = result.MetricColumnTotals[j][0]
	}
	for m, metric := range metrics {
		if metric.Comparison == "" || isSeriesComparison(metric.Comparison) {
			continue
		}
		numerator, err := plan.evalMetric(ctx, m, metric, grand, q.Precision)
		if err != nil {
			return err
		}
		denominator := &result.MetricGrand[m]
		if metric.Comparison == "running_total" {
			denominator = nil
		}
		cell, err := comparedCell(result.MetricGrand[m], numerator, denominator, metric, q.Precision, memory)
		if err != nil {
			return err
		}
		result.MetricGrand[m] = cell
	}
	// Second pass: series/window comparisons over all original rows so ranks,
	// within-parent ranks, and year-over-year matches are unaffected by Top/TopOther.
	rowKeySlices := make([][]string, len(result.Rows))
	for r := range result.Rows {
		rowKeySlices[r] = result.Rows[r].Keys
	}
	colKeySlices := make([][]string, len(result.ColumnKeys))
	for j, k := range result.ColumnKeys {
		colKeySlices[j] = []string{k}
	}
	for m, metric := range metrics {
		if !isSeriesComparison(metric.Comparison) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if metric.ComparisonAxis == "columns" {
			for r := range result.Rows {
				series := make([]*Cell, len(result.ColumnKeys))
				for j := range result.ColumnKeys {
					series[j] = &result.Rows[r].MetricValues[j][m]
				}
				if err := applySeriesComparison(ctx, series, colKeySlices, metric, q.Precision, memory); err != nil {
					return err
				}
				cell, err := notApplicableCell(result.Rows[r].MetricTotals[m], metric, memory)
				if err != nil {
					return err
				}
				result.Rows[r].MetricTotals[m] = cell
			}
			colSeries := make([]*Cell, len(result.ColumnKeys))
			for j := range result.ColumnKeys {
				colSeries[j] = &result.MetricColumnTotals[j][m]
			}
			if err := applySeriesComparison(ctx, colSeries, colKeySlices, metric, q.Precision, memory); err != nil {
				return err
			}
		} else {
			for j := range result.ColumnKeys {
				series := make([]*Cell, len(result.Rows))
				for r := range result.Rows {
					series[r] = &result.Rows[r].MetricValues[j][m]
				}
				if err := applySeriesComparison(ctx, series, rowKeySlices, metric, q.Precision, memory); err != nil {
					return err
				}
				cell, err := notApplicableCell(result.MetricColumnTotals[j][m], metric, memory)
				if err != nil {
					return err
				}
				result.MetricColumnTotals[j][m] = cell
			}
			totSeries := make([]*Cell, len(result.Rows))
			for r := range result.Rows {
				totSeries[r] = &result.Rows[r].MetricTotals[m]
			}
			if err := applySeriesComparison(ctx, totSeries, rowKeySlices, metric, q.Precision, memory); err != nil {
				return err
			}
		}
		grandCell, err := notApplicableCell(result.MetricGrand[m], metric, memory)
		if err != nil {
			return err
		}
		result.MetricGrand[m] = grandCell
	}
	// Sync primary metric aliases (Values, Total, Totals, Grand)
	for r := range result.Rows {
		for j := range result.ColumnKeys {
			result.Rows[r].Values[j] = result.Rows[r].MetricValues[j][0]
		}
		result.Rows[r].Total = result.Rows[r].MetricTotals[0]
	}
	for j := range result.ColumnKeys {
		result.Totals[j] = result.MetricColumnTotals[j][0]
	}
	result.Grand = result.MetricGrand[0]
	return ctx.Err()
}

// applyOtherRowComparisons populates comparison metadata on the synthetic
// TopOther rollup row without altering any kept row, column total, or grand total.
// Because kept rows + otherRow partition all surviving groups, row-axis running
// totals on otherRow reach the exact full-scope column and grand aggregates.
func applyOtherRowComparisons(ctx context.Context, q Query, result *Result, otherRow *ResultRow, otherGroup *metricGroup, plan metricPlan, distinctUsed *int, memory *queryMemory) error {
	if !HasComparisons(q) {
		return nil
	}
	metrics := queryMetrics(q)
	columnNeeds := comparisonNeeds(metrics, plan, true)
	states := len(plan.fields)
	across := make([]accumulator, states)
	columnUsed, columnBytes := 0, int64(0)
	defer func() {
		*distinctUsed -= columnUsed
		memory.used -= columnBytes
	}()
	for j, key := range result.ColumnKeys {
		if err := ctx.Err(); err != nil {
			return err
		}
		used, bytes := *distinctUsed, memory.used
		bkt, _ := otherGroup.bucketFor(key)
		if err := mergeMetrics(ctx, across, bkt, columnNeeds, distinctUsed, memory); err != nil {
			return err
		}
		columnUsed += *distinctUsed - used
		columnBytes += memory.used - bytes
		for m, metric := range metrics {
			if metric.Comparison == "" || isSeriesComparison(metric.Comparison) {
				continue
			}
			if metric.Comparison == "percent_parent" && len(result.RowFields) >= 2 {
				cell, err := notApplicableCell(otherRow.MetricValues[j][m], metric, memory)
				if err != nil {
					return err
				}
				otherRow.MetricValues[j][m] = cell
				continue
			}
			numerator := otherRow.MetricValues[j][m]
			var denominator *Cell
			switch metric.Comparison {
			case "percent_grand":
				denominator = &result.MetricGrand[m]
			case "percent_row":
				denominator = &otherRow.MetricTotals[m]
			case "percent_column", "percent_parent":
				denominator = &result.MetricColumnTotals[j][m]
			default:
				if metric.ComparisonAxis == "columns" {
					var err error
					numerator, err = plan.evalMetric(ctx, m, metric, across, q.Precision)
					if err != nil {
						return err
					}
					denominator = &otherRow.MetricTotals[m]
				} else {
					numerator = result.MetricColumnTotals[j][m]
					denominator = &result.MetricColumnTotals[j][m]
				}
				if metric.Comparison == "running_total" {
					denominator = nil
				}
			}
			cell, err := comparedCell(otherRow.MetricValues[j][m], numerator, denominator, metric, q.Precision, memory)
			if err != nil {
				return err
			}
			otherRow.MetricValues[j][m] = cell
		}
	}
	for m, metric := range metrics {
		if metric.Comparison == "" || isSeriesComparison(metric.Comparison) {
			continue
		}
		if metric.Comparison == "percent_parent" && len(result.RowFields) >= 2 {
			cell, err := notApplicableCell(otherRow.MetricTotals[m], metric, memory)
			if err != nil {
				return err
			}
			otherRow.MetricTotals[m] = cell
			continue
		}
		numerator := otherRow.MetricTotals[m]
		denominator := &result.MetricGrand[m]
		if metric.Comparison == "percent_row" || running(metric) && metric.ComparisonAxis == "columns" {
			denominator = &otherRow.MetricTotals[m]
		}
		if running(metric) && metric.ComparisonAxis != "columns" {
			numerator = result.MetricGrand[m]
		}
		if metric.Comparison == "running_total" {
			denominator = nil
		}
		cell, err := comparedCell(otherRow.MetricTotals[m], numerator, denominator, metric, q.Precision, memory)
		if err != nil {
			return err
		}
		otherRow.MetricTotals[m] = cell
	}
	colKeySlices := make([][]string, len(result.ColumnKeys))
	for j, k := range result.ColumnKeys {
		colKeySlices[j] = []string{k}
	}
	for m, metric := range metrics {
		if !isSeriesComparison(metric.Comparison) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if metric.ComparisonAxis == "columns" {
			series := make([]*Cell, len(result.ColumnKeys))
			for j := range result.ColumnKeys {
				series[j] = &otherRow.MetricValues[j][m]
			}
			if err := applySeriesComparison(ctx, series, colKeySlices, metric, q.Precision, memory); err != nil {
				return err
			}
		} else {
			for j := range result.ColumnKeys {
				cell, err := notApplicableCell(otherRow.MetricValues[j][m], metric, memory)
				if err != nil {
					return err
				}
				otherRow.MetricValues[j][m] = cell
			}
		}
		totCell, err := notApplicableCell(otherRow.MetricTotals[m], metric, memory)
		if err != nil {
			return err
		}
		otherRow.MetricTotals[m] = totCell
	}
	for j := range result.ColumnKeys {
		otherRow.Values[j] = otherRow.MetricValues[j][0]
	}
	otherRow.Total = otherRow.MetricTotals[0]
	return ctx.Err()
}
