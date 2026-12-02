package analysis

import (
	"fmt"
	"math/big"
	"strings"
	"time"
)

// preparedFilter eliminates repeated parsing of constants, lowercase
// conversion and map construction for every source record.
type preparedFilter struct {
	Filter
	slot                  int // dense slot index when bound for slot-indexed scans (-1 if unbound)
	lower                 string
	set                   map[string]struct{}
	first, second         *big.Rat
	firstNum, secondNum   ExactNum
	hasFirst, hasSecond   bool
	dateFirst, dateSecond time.Time
	dateMode              bool
	timeOnly              bool
}

func compileFilters(filters []Filter) ([]preparedFilter, error) {
	out := make([]preparedFilter, 0, len(filters))
	for _, f := range filters {
		p := preparedFilter{Filter: f, slot: -1, lower: strings.ToLower(f.Value)}
		switch f.Op {
		case "in":
			p.set = make(map[string]struct{})
			// Use '|' or ',' to separate options. Empty is a real option.
			sep := ","
			if strings.Contains(f.Value, "|") {
				sep = "|"
			}
			for _, v := range strings.Split(f.Value, sep) {
				p.set[strings.TrimSpace(v)] = struct{}{}
			}
			if len(p.set) > 128 {
				return nil, fmt.Errorf("多选条件最多128项")
			}
		case "gt", "gte", "lt", "lte":
			if n, ok := ParseExactNum(f.Value, false); ok {
				p.firstNum = n
				p.hasFirst = true
				p.first = n.Rat()
			} else if t, err := parseISODate(f.Value); err == nil {
				p.dateFirst = t
				p.dateMode = true
				p.timeOnly = t.Year() == 0
			} else {
				return nil, fmt.Errorf("范围条件需要有效数字、标准日期或时间：%s", f.Value)
			}
		case "between":
			parts := strings.SplitN(f.Value, "..", 2)
			if len(parts) != 2 {
				return nil, fmt.Errorf("区间请使用 100..200 或 2026-01-01..2026-12-31")
			}
			lo, hi := strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
			if first, ok := ParseExactNum(lo, false); ok {
				second, yes := ParseExactNum(hi, false)
				if !yes || first.Cmp(second) > 0 {
					return nil, fmt.Errorf("数字区间上下限无效")
				}
				p.firstNum, p.secondNum = first, second
				p.hasFirst, p.hasSecond = true, true
				p.first, p.second = first.Rat(), second.Rat()
			} else {
				l, e1 := parseISODate(lo)
				h, e2 := parseISODate(hi)
				if e1 != nil || e2 != nil || l.After(h) || (l.Year() == 0) != (h.Year() == 0) {
					return nil, fmt.Errorf("日期区间上下限无效")
				}
				p.dateFirst, p.dateSecond, p.dateMode = l, h, true
				p.timeOnly = l.Year() == 0
			}
		}
		out = append(out, p)
	}
	return out, nil
}
func parseISODate(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	for _, layout := range []string{"2006-01-02", "2006-01-02 15:04:05.999999999", "2006-01-02 15:04", "15:04:05.999999999", "15:04"} {
		if value, err := time.Parse(layout, s); err == nil {
			return value, nil
		}
	}
	return time.Time{}, fmt.Errorf("需要标准日期或时间")
}
func filterValueExact(v Value) (ExactNum, bool) {
	if v.Numeric {
		return v.exactNumber()
	}
	// Text identifiers with leading zeroes are not numeric evidence.
	if v.exact != nil {
		if !IsNumericLiteral(v.Text) {
			return ExactNum{}, false
		}
		return ExactNum{rat: v.exact}, true
	}
	return ParseExactLiteral(v.Text)
}
func matchSingleFilter(v Value, f preparedFilter) bool {
	a := v.Text
	b := f.Value
	switch f.Op {
	case "eq":
		return a == b
	case "neq":
		return a != b
	case "blank":
		return a == ""
	case "notblank":
		return a != ""
	case "in":
		_, ok := f.set[a]
		return ok
	case "contains":
		return strings.Contains(strings.ToLower(a), f.lower)
	case "notcontains":
		return !strings.Contains(strings.ToLower(a), f.lower)
	case "startswith":
		return strings.HasPrefix(strings.ToLower(a), f.lower)
	case "endswith":
		return strings.HasSuffix(strings.ToLower(a), f.lower)
	case "gt", "gte", "lt", "lte", "between":
		if f.dateMode {
			for _, s := range []string{v.Text, v.Display} {
				date, err := parseISODate(s)
				if err == nil && (date.Year() == 0) == f.timeOnly {
					switch f.Op {
					case "gt":
						return date.After(f.dateFirst)
					case "gte":
						return !date.Before(f.dateFirst)
					case "lt":
						return date.Before(f.dateFirst)
					case "lte":
						return !date.After(f.dateFirst)
					case "between":
						return !date.Before(f.dateFirst) && !date.After(f.dateSecond)
					}
				}
			}
			return false
		}
		if !f.hasFirst {
			return false
		}
		num, ok := filterValueExact(v)
		if !ok {
			return false
		}
		cmp := num.Cmp(f.firstNum)
		switch f.Op {
		case "gt":
			return cmp > 0
		case "gte":
			return cmp >= 0
		case "lt":
			return cmp < 0
		case "lte":
			return cmp <= 0
		case "between":
			return f.hasSecond && cmp >= 0 && num.Cmp(f.secondNum) <= 0
		}
	}
	return false
}

type queryFilters struct {
	report, dashboard []preparedFilter
	logic             string
}

func compileQueryFilters(q Query) (queryFilters, error) {
	report, err := compileFilters(q.Filters)
	if err != nil {
		return queryFilters{}, err
	}
	dashboard, err := compileFilters(q.DashboardFilters)
	return queryFilters{report: report, dashboard: dashboard, logic: q.FilterLogic}, err
}

func (f *queryFilters) bindSlots(slotOf map[string]int) {
	for i := range f.report {
		if slot, ok := slotOf[f.report[i].Field]; ok {
			f.report[i].slot = slot
		} else {
			f.report[i].slot = -1
		}
	}
	for i := range f.dashboard {
		if slot, ok := slotOf[f.dashboard[i].Field]; ok {
			f.dashboard[i].slot = slot
		} else {
			f.dashboard[i].slot = -1
		}
	}
}

func (f queryFilters) needsDisplay() bool {
	for _, p := range f.report {
		if p.dateMode {
			return true
		}
	}
	for _, p := range f.dashboard {
		if p.dateMode {
			return true
		}
	}
	return false
}

func (f queryFilters) matches(values map[string]Value) bool {
	return matchCompiledLogic(values, f.report, f.logic) && matchCompiled(values, f.dashboard)
}

func (f queryFilters) matchesSlots(values []Value) bool {
	return matchCompiledLogicSlots(values, f.report, f.logic) && matchCompiledLogicSlots(values, f.dashboard, "and")
}

func matchCompiledLogicSlots(vals []Value, filters []preparedFilter, logic string) bool {
	if len(filters) == 0 {
		return true
	}
	if logic == "or" {
		for i := range filters {
			f := &filters[i]
			var v Value
			if f.slot >= 0 && f.slot < len(vals) {
				v = vals[f.slot]
			}
			if matchSingleFilter(v, *f) {
				return true
			}
		}
		return false
	}
	for i := range filters {
		f := &filters[i]
		var v Value
		if f.slot >= 0 && f.slot < len(vals) {
			v = vals[f.slot]
		}
		if !matchSingleFilter(v, *f) {
			return false
		}
	}
	return true
}

func matchCompiled(vals map[string]Value, filters []preparedFilter) bool {
	return matchCompiledLogic(vals, filters, "and")
}

func matchCompiledLogic(vals map[string]Value, filters []preparedFilter, logic string) bool {
	if len(filters) == 0 {
		return true
	}
	if logic == "or" {
		for _, f := range filters {
			if matchSingleFilter(vals[f.Field], f) {
				return true
			}
		}
		return false
	}
	for _, f := range filters {
		if !matchSingleFilter(vals[f.Field], f) {
			return false
		}
	}
	return true
}

type preparedHaving struct {
	metricIndex int
	filter      preparedFilter
}

func parseHavingMetricIndex(field string, metricCount int) (int, bool) {
	if len(field) != 2 || field[0] != 'M' || field[1] < '0' || field[1] > '9' {
		return -1, false
	}
	idx := int(field[1] - '0')
	if idx < 0 || idx >= metricCount {
		return -1, false
	}
	return idx, true
}

func compileHaving(having []Filter, metricCount int) ([]preparedHaving, error) {
	if len(having) == 0 {
		return nil, nil
	}
	compiled, err := compileFilters(having)
	if err != nil {
		return nil, err
	}
	out := make([]preparedHaving, len(compiled))
	for i, f := range compiled {
		idx, ok := parseHavingMetricIndex(f.Field, metricCount)
		if !ok {
			return nil, fmt.Errorf("聚合筛选引用的指标无效：%s", f.Field)
		}
		if f.Op == "eq" || f.Op == "neq" {
			f.first, _ = Decimal(f.Value)
		}
		out[i] = preparedHaving{metricIndex: idx, filter: f}
	}
	return out, nil
}

func matchHaving(cells []Cell, filters []preparedHaving) bool {
	for _, h := range filters {
		if h.metricIndex < 0 || h.metricIndex >= len(cells) {
			return false
		}
		c := cells[h.metricIndex]
		v := Value{Text: c.Exact, Numeric: c.Exact != ""}
		if v.Numeric {
			v.exact, _ = new(big.Rat).SetString(c.Exact)
		}
		if (h.filter.Op == "eq" || h.filter.Op == "neq") && v.exact != nil && h.filter.first != nil {
			equal := v.exact.Cmp(h.filter.first) == 0
			if equal != (h.filter.Op == "eq") {
				return false
			}
			continue
		}
		if !matchSingleFilter(v, h.filter) {
			return false
		}
	}
	return true
}
