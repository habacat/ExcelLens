package workbook

import (
	"excellens/internal/conditional"
	"excellens/internal/formats"
)

func (s conditionalStatisticRule) measure() conditional.Measure {
	m := conditional.Measure{Kind: "average", Parameter: float64(s.deviations)}
	if s.rank != 0 {
		m.Kind = "rank"
		if s.percent {
			m.Kind = "rankPercent"
		}
		m.Parameter = float64(s.rank)
	}
	if s.below && m.Parameter != 0 {
		m.Parameter = -m.Parameter
	}
	return m
}

// One distribution per source rectangle, not per rule or viewport. Only
// requested scalar thresholds are persisted in the existing statistics file.
func (index *SourceConditionalFormats) addNativePlans(plans []conditional.StatPlan, idx *SheetIndex) []conditional.StatPlan {
	type key struct {
		rect CellMerge
		kind string
	}
	ids := make(map[key]int)
	seen := make(map[int]map[conditional.Measure]bool)
	remaining := int64(formats.ConditionalDistributionBytes / 8)
	for i := range index.rules {
		r := &index.rules[i]
		g := &index.groups[r.group]
		if r.predicateNotice != "" || len(g.ranges) != 1 {
			continue
		}
		rect := g.ranges[0]
		width, height := rect.EndCol-rect.Col+1, rect.EndRow-rect.Row+1
		if width > formats.ConditionalStatsColumns || height <= formats.ConditionalDependencyReads && int64(width)*int64(height) <= formats.ConditionalRangeCells {
			continue
		}
		// A whole-column rule on a short sheet does not need a disk task.
		occupied := idx.FindRowOffset(rect.EndRow+1) - idx.FindRowOffset(rect.Row)
		size := int64(width) * int64(occupied)
		if occupied <= formats.ConditionalDependencyReads && size <= formats.ConditionalRangeCells {
			continue
		}
		kind := "distribution"
		var measures []conditional.Measure
		switch r.source.Type {
		case "uniqueValues", "duplicateValues":
			kind = "frequency"
		case "top10", "aboveAverage":
			measures = []conditional.Measure{r.stat.measure()}
		case "colorScale", "dataBar", "iconSet":
			for _, t := range r.source.graphic.thresholds {
				if t.kind != "formula" && t.kind != "num" {
					measures = append(measures, conditional.Measure{Kind: t.kind, Parameter: t.value})
				}
			}
			if len(measures) == 0 {
				continue
			}
		default:
			continue
		}
		k := key{rect, kind}
		id, ok := ids[k]
		if !ok {
			if len(plans) >= formats.ConditionalStatsPlans {
				continue
			}
			if kind == "distribution" {
				if size > remaining {
					continue
				}
				remaining -= size
			}
			p := conditional.StatPlan{Strategy: conditional.StrategyDiskGroup, Kind: kind, From: rect.Row, To: rect.EndRow, SampleLimit: int(size)}
			for col := rect.Col; col <= rect.EndCol; col++ {
				p.Cols = append(p.Cols, col)
			}
			id = len(plans)
			ids[k] = id
			seen[id] = make(map[conditional.Measure]bool)
			plans = append(plans, p)
		}
		for _, m := range measures {
			if !seen[id][m] {
				seen[id][m] = true
				plans[id].Measures = append(plans[id].Measures, m)
			}
		}
		r.nativePlan = id + 1
	}
	return plans
}

func (r *conditionalRead) lookupNativeStatistic(id int, key string) (conditional.LookupResult, string, error) {
	why, pending, err, _ := r.ensureStatistics()
	r.evaluator.engine.Pending = pending
	if err != nil || why != "" {
		return conditional.LookupResult{}, why, err
	}
	res, err := r.statistics.LookupFloat(id, []byte(key), false)
	if err != nil {
		return res, "条件统计查询失败：" + conditionalNotice(err.Error()), nil
	}
	if res.Fault != "" || res.Unknown {
		return res, "条件统计无法确定：" + conditionalNotice(res.Fault), nil
	}
	return res, "", nil
}

func (e *ConditionalEvaluator) measure(rule *compiledConditionalRule, m conditional.Measure) (float64, bool, string, error) {
	if rule.nativePlan > 0 && e.nativeLookup != nil {
		result, why, err := e.nativeLookup(rule.nativePlan-1, m.Key())
		if err != nil || why != "" {
			return 0, false, why, err
		}
		if result.Count == 0 && (m.Kind != "average" || m.Parameter == 0) {
			return 0, false, "条件统计未找到所需阈值", nil
		}
		return result.Sum, result.Count > 0, "", nil
	}
	d, why, err := e.distributions.Read(e.engine, rule.group, e.index.groups[rule.group].areas)
	if why != "" || err != nil {
		return 0, false, why, err
	}
	x, ok := d.Threshold(m)
	return x, ok, "", nil
}

func (e *ConditionalEvaluator) matchFrequency(rule *compiledConditionalRule, group *conditionalGroup) (bool, string, error) {
	unique := rule.source.Type == "uniqueValues"
	if rule.nativePlan > 0 && e.nativeLookup != nil {
		v, why := e.engine.CurrentValue()
		if why != "" || v.Kind == "blank" {
			return false, why, nil
		}
		if key, ok := conditional.FrequencyLookupKey(v); ok {
			result, why, err := e.nativeLookup(rule.nativePlan-1, key)
			if why != "" || err != nil {
				return false, why, err
			}
			if result.Count == 0 {
				return false, "重复值统计未找到源值", nil
			}
			return (result.Count == 1) == unique, "", nil
		}
	}
	return e.frequencies.Match(e.engine, rule.group, group.areas, unique)
}
