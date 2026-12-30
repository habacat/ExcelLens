package workbook

import (
	"fmt"
	"math"
	"strconv"

	"excellens/internal/conditional"
)

func (e *ConditionalEvaluator) applyGraphic(rule *compiledConditionalRule, out *ConditionalFormatResult) (bool, string, error) {
	v, notice := e.engine.CurrentValue()
	if notice != "" || v.Kind != "number" {
		return false, notice, nil
	}
	x, ok := conditional.NumericOperand(v)
	if !ok {
		return false, "图形条件的数值超出计算范围", nil
	}
	g := rule.source.graphic
	cuts, notice, err := e.graphicThresholds(rule, &e.index.groups[rule.group])
	if notice != "" || err != nil {
		return false, notice, err
	}
	for i := range g.thresholds {
		if math.IsInf(cuts[i], 0) || math.IsNaN(cuts[i]) || i > 0 && cuts[i] < cuts[i-1] && !(i == 1 && rule.source.Type == "iconSet") {
			return false, "图形条件阈值顺序或数值无效", nil
		}
	}
	switch rule.source.Type {
	case "colorScale":
		if out.Style.Background == nil {
			color := scaleColor(g.colors, cuts, x)
			out.Style.Background = &color
		}
	case "dataBar":
		if out.Bar == nil {
			bar := g.dataBar(x, cuts[0], cuts[1])
			if math.IsNaN(bar.Start) || math.IsNaN(bar.End) || math.IsNaN(bar.Axis) {
				return false, "数据条数值超出计算范围", nil
			}
			out.Bar = &bar
			out.HideValue = out.HideValue || g.hide
		}
	case "iconSet":
		if out.Icon == nil {
			level := 0
			for i := 1; i < len(g.thresholds); i++ {
				if x > cuts[i] || x == cuts[i] && !g.thresholds[i].strict {
					level = i
				}
			}
			if g.reverse {
				level = len(g.thresholds) - 1 - level
			}
			icon := ConditionalIcon{Set: g.iconSet, Index: level}
			if g.custom {
				icon = g.icons[level]
			}
			out.Icon = &icon
			out.HideValue = out.HideValue || g.hide
		}
	}
	return true, "", nil
}

func scaleColor(colors []string, cuts [5]float64, x float64) string {
	last := len(colors) - 1
	if x >= cuts[last] {
		return colors[last]
	}
	if x <= cuts[0] {
		return colors[0]
	}
	at := 0
	if last == 2 && x >= cuts[1] {
		at = 1
	}
	f := unitFraction(x, cuts[at], cuts[at+1])
	if last == 2 && at == 1 {
		// Excel places the upper interval in [0.5, 1] before computing
		// its channel deltas. Keeping this rounding step matters at thirds.
		f = (0.5+0.5*f)*2 - 1
	}
	lo, _ := strconv.ParseUint(colors[at][1:], 16, 24)
	hi, _ := strconv.ParseUint(colors[at+1][1:], 16, 24)
	var rgb int
	for _, shift := range []uint{16, 8, 0} {
		a, b := int(lo>>shift&255), int(hi>>shift&255)
		// Excel truncates the signed channel delta toward zero.
		rgb |= (a + int(float64(b-a)*f)) << shift
	}
	return fmt.Sprintf("#%06X", rgb)
}

func unitFraction(x, lo, hi float64) float64 {
	if x >= hi {
		return 1
	}
	if x <= lo {
		return 0
	}
	if math.IsInf(hi-lo, 0) {
		return (x/2 - lo/2) / (hi/2 - lo/2)
	}
	return (x - lo) / (hi - lo)
}

// Positions are fractions of the available cell width. The browser can
// resize and zoom without any new reads, and the sign controls the gradient.
func (g *conditionalGraphic) dataBar(x, lo, hi float64) ConditionalBar {
	bar := ConditionalBar{Color: g.colors[0], Gradient: g.gradient}
	if g.border {
		bar.Border = g.borderColor
	}
	if x < 0 {
		if !g.negativeSame {
			bar.Color = g.negativeFill
		}
		if g.border && !g.negativeBorderSame {
			bar.Border = g.negativeBorder
		}
	}
	minLen, maxLen := float64(g.minLength)/100, float64(g.maxLength)/100
	scale := func(f float64) float64 { return minLen + (maxLen-minLen)*f }
	switch {
	case g.axis == "none":
		bar.End = scale(unitFraction(x, lo, hi))
	case g.axis == "middle" || lo < 0 && hi > 0:
		bar.Axis = unitFraction(0, lo, hi)
		if g.axis == "middle" {
			bar.Axis = 0.5
		}
		bar.AxisColor = g.axisColor
		if bar.AxisColor == "" {
			bar.AxisColor = "#000000"
		}
		bar.Start, bar.End = bar.Axis, bar.Axis
		if x < 0 && lo < 0 {
			bar.End = bar.Axis * (1 - scale(unitFraction(-x, 0, -lo)))
		}
		if x > 0 && hi > 0 {
			bar.End = bar.Axis + (1-bar.Axis)*scale(unitFraction(x, 0, hi))
		}
	case hi <= 0 && lo < 0:
		bar.Start = 1
		bar.End = 1 - scale(unitFraction(-x, -hi, -lo))
	default:
		bar.End = scale(unitFraction(x, lo, hi))
		if x == 0 && lo == 0 && hi == 0 {
			bar.End = 0
		}
	}
	if g.direction == "rightToLeft" {
		bar.Start, bar.End = 1-bar.Start, 1-bar.End
		if bar.AxisColor != "" {
			bar.Axis = 1 - bar.Axis
		}
	}
	return bar
}
