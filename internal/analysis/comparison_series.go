package analysis

import (
	"context"
	"fmt"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"time"
)

// previousYearPeriodKey maps standard period labels to the matching prior-year
// label (e.g., 2026-03 -> 2025-03, 2026-Q2 -> 2025-Q2, 2024-02-29 -> 2023-02-28).
func previousYearPeriodKey(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if len(s) == 4 {
		yr, err := strconv.Atoi(s)
		if err == nil && yr >= 1000 && yr <= 9999 {
			return fmt.Sprintf("%04d", yr-1), true
		}
		return "", false
	}
	if len(s) == 7 && (s[4] == '-' || s[4] == '/') {
		yr, e1 := strconv.Atoi(s[:4])
		rest := s[5:]
		if e1 != nil || yr < 1000 || yr > 9999 {
			return "", false
		}
		if len(rest) == 2 && (rest[0] == 'Q' || rest[0] == 'q') && rest[1] >= '1' && rest[1] <= '4' {
			return fmt.Sprintf("%04d%c%s", yr-1, s[4], rest), true
		}
		mo, e2 := strconv.Atoi(rest)
		if e2 == nil && mo >= 1 && mo <= 12 {
			return fmt.Sprintf("%04d%c%02d", yr-1, s[4], mo), true
		}
		return "", false
	}
	if len(s) == 8 && s[4] == '-' && (s[5] == 'W' || s[5] == 'w') {
		yr, e1 := strconv.Atoi(s[:4])
		wk, e2 := strconv.Atoi(s[6:])
		if e1 == nil && e2 == nil && yr >= 1000 && yr <= 9999 && wk >= 1 && wk <= 53 {
			return fmt.Sprintf("%04d-%c%02d", yr-1, s[5], wk), true
		}
		return "", false
	}
	if len(s) == 10 && (s[4] == '-' || s[4] == '/') && s[7] == s[4] {
		layout := "2006-01-02"
		if s[4] == '/' {
			layout = "2006/01/02"
		}
		date, err := time.Parse(layout, s)
		if err == nil && date.Year() >= 1000 {
			lastDay := time.Date(date.Year()-1, date.Month()+1, 0, 0, 0, 0, 0, time.UTC).Day()
			prior := time.Date(date.Year()-1, date.Month(), min(date.Day(), lastDay), 0, 0, 0, 0, time.UTC)
			return prior.Format(layout), true
		}
		return "", false
	}
	if strings.HasSuffix(s, "月") {
		if yPart, mPart, ok := strings.Cut(strings.TrimSuffix(s, "月"), "年"); ok && len(yPart) == 4 {
			yr, e1 := strconv.Atoi(yPart)
			mo, e2 := strconv.Atoi(mPart)
			if e1 == nil && e2 == nil && yr >= 1000 && yr <= 9999 && mo >= 1 && mo <= 12 {
				return fmt.Sprintf("%04d年%s月", yr-1, mPart), true
			}
		}
	}
	return "", false
}

func applySeriesComparison(ctx context.Context, cells []*Cell, fullKeys [][]string, metric Metric, precision int, memory *queryMemory) error {
	n := len(cells)
	if n == 0 {
		return nil
	}
	axis := metric.ComparisonAxis
	if axis == "" {
		axis = "rows"
	}
	rats := make([]*big.Rat, n)
	for i, c := range cells {
		if err := ctx.Err(); err != nil {
			return err
		}
		if validComparisonCell(*c, metric) {
			if r, ok := new(big.Rat).SetString(c.Exact); ok {
				rats[i] = r
			}
		}
	}
	switch metric.Comparison {
	case "rank", "rank_asc", "dense_rank":
		type item struct {
			idx int
			val *big.Rat
		}
		valid := make([]item, 0, n)
		for i, r := range rats {
			if r != nil {
				valid = append(valid, item{idx: i, val: r})
			}
		}
		asc := metric.Comparison == "rank_asc"
		slices.SortStableFunc(valid, func(a, b item) int {
			if ctx.Err() != nil {
				return 0
			}
			if asc {
				return a.val.Cmp(b.val)
			}
			return b.val.Cmp(a.val)
		})
		if err := ctx.Err(); err != nil {
			return err
		}
		ranks := make([]int, n)
		curRank := 0
		for pos, it := range valid {
			if pos == 0 || it.val.Cmp(valid[pos-1].val) != 0 {
				if metric.Comparison == "dense_rank" {
					curRank++
				} else {
					curRank = pos + 1
				}
			}
			ranks[it.idx] = curRank
		}
		for i, c := range cells {
			if err := ctx.Err(); err != nil {
				return err
			}
			v := &ComparedValue{Mode: metric.Comparison, Axis: axis}
			if ranks[i] == 0 {
				v.Status, v.Display = "empty", "无有效值"
			} else {
				s := strconv.Itoa(ranks[i])
				v.Exact, v.Display = s, s
			}
			if err := reserveComparedValue(v, memory); err != nil {
				return err
			}
			c.Comparison = v
		}
	case "rank_parent", "rank_parent_asc":
		type item struct {
			idx int
			val *big.Rat
		}
		partitions := make(map[string][]item)
		var partOrder []string
		for i, r := range rats {
			if r == nil {
				continue
			}
			pKey := ""
			if i < len(fullKeys) && len(fullKeys[i]) >= 2 {
				pKey = groupKey(fullKeys[i][:len(fullKeys[i])-1])
			}
			if _, ok := partitions[pKey]; !ok {
				partOrder = append(partOrder, pKey)
			}
			partitions[pKey] = append(partitions[pKey], item{idx: i, val: r})
		}
		asc := metric.Comparison == "rank_parent_asc"
		ranks := make([]int, n)
		for _, pKey := range partOrder {
			if err := ctx.Err(); err != nil {
				return err
			}
			valid := partitions[pKey]
			slices.SortStableFunc(valid, func(a, b item) int {
				if ctx.Err() != nil {
					return 0
				}
				if asc {
					return a.val.Cmp(b.val)
				}
				return b.val.Cmp(a.val)
			})
			if err := ctx.Err(); err != nil {
				return err
			}
			curRank := 0
			for pos, it := range valid {
				if pos == 0 || it.val.Cmp(valid[pos-1].val) != 0 {
					curRank = pos + 1
				}
				ranks[it.idx] = curRank
			}
		}
		for i, c := range cells {
			if err := ctx.Err(); err != nil {
				return err
			}
			v := &ComparedValue{Mode: metric.Comparison, Axis: axis}
			if ranks[i] == 0 {
				v.Status, v.Display = "empty", "无有效值"
			} else {
				s := strconv.Itoa(ranks[i])
				v.Exact, v.Display = s, s
			}
			if err := reserveComparedValue(v, memory); err != nil {
				return err
			}
			c.Comparison = v
		}
	case "diff_prev", "pct_change_prev", "yoy_diff", "yoy_pct":
		isYoY := metric.Comparison == "yoy_diff" || metric.Comparison == "yoy_pct"
		isPct := metric.Comparison == "pct_change_prev" || metric.Comparison == "yoy_pct"
		var byKey map[string]int
		if isYoY {
			byKey = make(map[string]int, n)
			for i, keys := range fullKeys {
				byKey[groupKey(keys)] = i
			}
		}
		for i, c := range cells {
			if err := ctx.Err(); err != nil {
				return err
			}
			v := &ComparedValue{Mode: metric.Comparison, Axis: axis, Percent: isPct}
			prevIdx := i - 1
			if isYoY {
				prevIdx = -1
				if i < len(fullKeys) && len(fullKeys[i]) > 0 {
					last := fullKeys[i][len(fullKeys[i])-1]
					if prevPeriod, ok := previousYearPeriodKey(last); ok {
						lookup := make([]string, len(fullKeys[i]))
						copy(lookup, fullKeys[i])
						lookup[len(lookup)-1] = prevPeriod
						if idx, exists := byKey[groupKey(lookup)]; exists {
							prevIdx = idx
						}
					}
				}
			}
			if rats[i] == nil {
				v.Status, v.Display = "empty", "无有效值"
			} else if prevIdx < 0 {
				v.Status = "no_previous"
				if isYoY {
					v.Display = "无同期"
				} else {
					v.Display = "无上期"
				}
			} else if rats[prevIdx] == nil {
				v.Status = "empty_denominator"
				if isYoY {
					v.Display = "同期无有效值"
				} else {
					v.Display = "上期无有效值"
				}
			} else {
				diff := new(big.Rat).Sub(rats[i], rats[prevIdx])
				if err := checkRational(diff); err != nil {
					return err
				}
				v.Numerator = decimalExact(diff)
				v.Denominator = decimalExact(rats[prevIdx])
				if isPct {
					if rats[prevIdx].Sign() == 0 {
						v.Status, v.Display = "zero_denominator", "分母为0"
					} else {
						ratio := new(big.Rat).Quo(diff, rats[prevIdx])
						if err := checkRational(ratio); err != nil {
							return err
						}
						v.Exact = decimalExact(ratio)
						v.Display = decimalDisplay(new(big.Rat).Mul(ratio, big.NewRat(100, 1)), precision) + "%"
					}
				} else {
					v.Exact = decimalExact(diff)
					v.Display = decimalDisplay(diff, precision)
				}
			}
			if err := reserveComparedValue(v, memory); err != nil {
				return err
			}
			c.Comparison = v
		}
	case "moving_avg":
		win := metric.ComparisonWindow
		if win == 0 {
			win = 3
		}
		for i, c := range cells {
			if err := ctx.Err(); err != nil {
				return err
			}
			v := &ComparedValue{Mode: metric.Comparison, Axis: axis}
			start := max(0, i-win+1)
			sum := new(big.Rat)
			var cnt int64
			for k := start; k <= i; k++ {
				if rats[k] != nil {
					sum.Add(sum, rats[k])
					if err := checkRational(sum); err != nil {
						return err
					}
					cnt++
				}
			}
			if cnt == 0 {
				v.Status, v.Display = "empty", "无有效值"
			} else {
				avg := new(big.Rat).Quo(sum, new(big.Rat).SetInt64(cnt))
				if err := checkRational(avg); err != nil {
					return err
				}
				v.Exact = decimalExact(avg)
				v.Display = decimalDisplay(avg, precision)
			}
			if err := reserveComparedValue(v, memory); err != nil {
				return err
			}
			c.Comparison = v
		}
	}
	return nil
}
