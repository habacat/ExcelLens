package workbook

import (
	"math"
	"strconv"
	"time"

	"excellens/internal/conditional"
	"excellens/internal/excelformula"
)

type conditionalStatisticRule struct {
	rank, deviations      int
	percent, below, equal bool
}

var conditionalPeriods = [...]string{"today", "tomorrow", "yesterday", "last7Days", "lastMonth", "nextMonth", "thisWeek", "nextWeek", "lastWeek", "thisMonth"}

func (w *Workbook) compileStatisticRule(rule *compiledConditionalRule, sheet string) {
	s := rule.source
	rule.predicateNotice = "条件格式的统计参数无效或尚未支持"
	if s.Operator != "" || s.Text != "" {
		return
	}
	p := s.Parameters
	if s.Type == "timePeriod" {
		if len(p) != 1 || len(s.Formulas) > 1 {
			return
		}
		for _, period := range conditionalPeriods {
			if p["timePeriod"] == period {
				rule.period = period
			}
		}
		if rule.period == "" {
			return
		}
		rule.predicateNotice = ""
		// Excel saves a worksheet expression for date conditions. Honor it
		// when present, including its own anchor and any explicit cutoffs.
		if len(s.Formulas) == 1 {
			expr, n, notice := w.compileConditionalExpr(s.Formulas[0], sheet)
			rule.predicateNotice = notice
			if notice == "" {
				rule.exprs = []*conditionalExpr{expr}
				rule.exprNodes = n
			}
		}
		return
	}
	if len(s.Formulas) != 0 {
		return
	}
	top := s.Type == "top10"
	for key, value := range p {
		switch {
		case top && key == "rank":
			n, err := strconv.Atoi(value)
			if err != nil || n < 1 || n > 1000 {
				return
			}
			rule.stat.rank = n
		case !top && key == "stdDev":
			n, err := strconv.Atoi(value)
			if err != nil || n < 0 || n > 3 {
				return
			}
			rule.stat.deviations = n
		default:
			b, ok := sourceBool([]byte(value))
			if !ok {
				return
			}
			switch {
			case top && key == "bottom":
				rule.stat.below = b
			case top && key == "percent":
				rule.stat.percent = b
			case !top && key == "aboveAverage":
				rule.stat.below = !b
			case !top && key == "equalAverage":
				rule.stat.equal = b
			default:
				return
			}
		}
	}
	if top && (rule.stat.rank == 0 || rule.stat.percent && rule.stat.rank > 100) {
		return
	}
	rule.predicateNotice = ""
}

func (e *ConditionalEvaluator) matchStatistic(rule *compiledConditionalRule) (bool, string, error) {
	v, notice := e.engine.CurrentValue()
	if notice != "" || v.Kind != "number" {
		return false, notice, nil
	}
	x, ok := conditional.NumericOperand(v)
	if !ok {
		return false, "条件统计数值超出计算范围", nil
	}
	s := rule.stat
	cut, ok, notice, err := e.measure(rule, s.measure())
	if notice != "" || err != nil || !ok {
		return false, notice, err
	}
	if math.IsNaN(cut) || math.IsInf(cut, 0) {
		return false, "条件格式平均值或标准差超出计算范围", nil
	}
	if x == cut {
		return s.rank > 0 || s.equal || s.deviations > 0, "", nil
	}
	return (x < cut) == s.below, "", nil
}

func (e *ConditionalEvaluator) matchPeriod(period string) (bool, string, error) {
	v, notice := e.engine.CurrentValue()
	if notice != "" || v.Kind == "blank" || v.Kind == "error" {
		return false, notice, nil
	}
	value, fault := conditional.AsRat(v)
	if fault != nil || value.Sign() < 0 {
		return false, "", nil
	}
	x, _ := value.Float64()
	if x >= float64(excelformula.MaxSerial(e.index.date1904)+1) {
		return false, "", nil
	}
	day := int64(x)
	now := e.engine.Now
	today := excelformula.Serial(now, e.index.date1904)
	start, end := today, today
	switch period {
	case "today":
	case "yesterday":
		start--
		end--
	case "tomorrow":
		start++
		end++
	case "last7Days":
		start -= 6
	case "lastWeek", "thisWeek", "nextWeek":
		start -= int64(now.Weekday())
		if period == "lastWeek" {
			start -= 7
		} else if period == "nextWeek" {
			start += 7
		}
		end = start + 6
	case "lastMonth", "thisMonth", "nextMonth":
		first := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
		if period == "lastMonth" {
			first = first.AddDate(0, -1, 0)
		} else if period == "nextMonth" {
			first = first.AddDate(0, 1, 0)
		}
		start = excelformula.Serial(first, e.index.date1904)
		end = excelformula.Serial(first.AddDate(0, 1, 0), e.index.date1904) - 1
	default:
		return false, "条件格式时间段无效", nil
	}
	return day >= start && day <= end, "", nil
}
