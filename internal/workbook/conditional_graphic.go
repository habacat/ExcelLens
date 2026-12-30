package workbook

import (
	"encoding/xml"
	"math"
	"slices"
	"strconv"
	"strings"

	"excellens/internal/conditional"
	"excellens/internal/formats"
	"excellens/internal/styles"
)

// Names in BIFF12 order. The index of an icon is always low-to-high, even
// for a reversed set (reversal happens when choosing the icon).
var conditionalIconSets = [...]string{
	"3Arrows", "3ArrowsGray", "3Flags", "3TrafficLights1", "3TrafficLights2", "3Signs", "3Symbols", "3Symbols2",
	"4Arrows", "4ArrowsGray", "4RedToBlack", "4Rating", "4TrafficLights", "5Arrows", "5ArrowsGray", "5Rating",
	"5Quarters", "3Stars", "3Triangles", "5Boxes",
}

type ConditionalIcon struct {
	Set   string `json:"set"`
	Index int    `json:"index"`
}

type ConditionalBar struct {
	Start     float64 `json:"start"`
	End       float64 `json:"end"`
	Color     string  `json:"color"`
	Axis      float64 `json:"axis,omitempty"`
	AxisColor string  `json:"axisColor,omitempty"`
	Border    string  `json:"border,omitempty"`
	Gradient  bool    `json:"gradient,omitempty"`
}

type graphicThreshold struct {
	kind, raw string
	strict    bool
	value     float64
	expr      *conditionalExpr
}

type conditionalGraphic struct {
	thresholds                                                            []graphicThreshold
	colors                                                                []string
	iconSet                                                               string
	icons                                                                 []ConditionalIcon
	reverse, hide, custom                                                 bool
	minLength, maxLength                                                  int
	gradient, border, negativeSame, negativeBorderSame                    bool
	axis, direction, negativeFill, negativeBorder, borderColor, axisColor string
	invalid                                                               bool
}

func isGraphicType(kind string) bool {
	return kind == "colorScale" || kind == "dataBar" || kind == "iconSet"
}

func newConditionalGraphic(extended bool) *conditionalGraphic {
	g := &conditionalGraphic{iconSet: "3TrafficLights1", gradient: true, minLength: 10, maxLength: 90, axis: "none", negativeSame: true, negativeBorderSame: true}
	if extended {
		g.axis = "automatic"
		g.negativeSame = false
		g.minLength = 0
		g.maxLength = 100
	}
	return g
}

func mergeConditionalGraphic(base, ext *conditionalGraphic) *conditionalGraphic {
	g := *ext
	if len(g.colors) == 0 {
		g.colors = base.colors
	}
	if len(g.thresholds) == 0 {
		g.thresholds = base.thresholds
	}
	g.hide = g.hide || base.hide
	g.invalid = g.invalid || base.invalid
	return &g
}

func (g *conditionalGraphic) flag(value string) bool {
	b, ok := sourceBool([]byte(value))
	if !ok {
		g.invalid = true
	}
	return b
}

func (g *conditionalGraphic) integer(value string) int {
	n, err := strconv.Atoi(value)
	if err != nil || n < 0 || n > 100 {
		g.invalid = true
	}
	return n
}

func (w *Workbook) readConditionalGraphic(d *xml.Decoder, start xml.StartElement) (*conditionalGraphic, error) {
	g := newConditionalGraphic(start.Name.Space == cfX14)
	seen := make(map[string]bool)
	for _, a := range start.Attr {
		if a.Name.Space == "xmlns" || a.Name.Local == "xmlns" {
			continue
		}
		if a.Name.Space != "" || seen[a.Name.Local] || len(a.Value) > formats.ConditionalFormulaBytes {
			g.invalid = true
			continue
		}
		seen[a.Name.Local] = true
		switch a.Name.Local {
		case "showValue":
			g.hide = !g.flag(a.Value)
		case "reverse":
			g.reverse = g.flag(a.Value)
		case "custom":
			g.custom = g.flag(a.Value)
		case "iconSet":
			g.iconSet = a.Value
		case "percent":
			g.flag(a.Value) // each cfvo specifies its own unit
		case "minLength":
			g.minLength = g.integer(a.Value)
		case "maxLength":
			g.maxLength = g.integer(a.Value)
		case "gradient":
			g.gradient = g.flag(a.Value)
		case "border":
			g.border = g.flag(a.Value)
		case "negativeBarColorSameAsPositive":
			g.negativeSame = g.flag(a.Value)
		case "negativeBarBorderColorSameAsPositive":
			g.negativeBorderSame = g.flag(a.Value)
		case "direction":
			g.direction = a.Value
		case "axisPosition":
			g.axis = a.Value
		default:
			g.invalid = true
		}
	}
	err := conditionalChildren(d, start, func(n xml.StartElement) error {
		if n.Name.Space != start.Name.Space {
			g.invalid = true
			return d.Skip()
		}
		switch n.Name.Local {
		case "cfvo":
			if len(g.thresholds) >= 5 {
				g.invalid = true
				return d.Skip()
			}
			t := graphicThreshold{}
			for _, a := range n.Attr {
				if a.Name.Space == "xmlns" || a.Name.Local == "xmlns" {
					continue
				}
				if a.Name.Space != "" || len(a.Value) > formats.ConditionalFormulaBytes {
					g.invalid = true
					continue
				}
				switch a.Name.Local {
				case "type":
					t.kind = a.Value
				case "val":
					t.raw = a.Value
				case "gte":
					t.strict = !g.flag(a.Value)
				default:
					g.invalid = true
				}
			}
			err := conditionalChildren(d, n, func(child xml.StartElement) error {
				if child.Name != (xml.Name{Space: cfXM, Local: "f"}) || t.raw != "" {
					g.invalid = true
					return d.Skip()
				}
				v, ok, err := readConditionalFormula(d, child)
				if !ok {
					g.invalid = true
				}
				t.raw = v
				return err
			})
			g.thresholds = append(g.thresholds, t)
			return err
		case "color", "fillColor", "negativeFillColor", "borderColor", "negativeBorderColor", "axisColor":
			color, err := styles.ReadConditionalColor(d, n, w.ThemeColors, w.IndexedColors)
			if color == "" {
				g.invalid = true
			}
			if n.Name.Local != "color" && seen[n.Name.Local] {
				g.invalid = true
			}
			seen[n.Name.Local] = true
			switch n.Name.Local {
			case "color", "fillColor":
				if len(g.colors) < 3 {
					g.colors = append(g.colors, color)
				} else {
					g.invalid = true
				}
			case "negativeFillColor":
				g.negativeFill = color
			case "borderColor":
				g.borderColor = color
			case "negativeBorderColor":
				g.negativeBorder = color
			case "axisColor":
				g.axisColor = color
			}
			return err
		case "cfIcon":
			set := conditionalAttr(n, "iconSet")
			if len(g.icons) >= 5 || len(set) > formats.ConditionalFormulaBytes {
				g.invalid = true
				return d.Skip()
			}
			g.icons = append(g.icons, ConditionalIcon{Set: set, Index: g.integer(conditionalAttr(n, "iconId"))})
			return d.Skip()
		default:
			g.invalid = true
			return d.Skip()
		}
	})
	return g, err
}

func (w *Workbook) compileGraphic(rule *compiledConditionalRule, sheet string) string {
	const invalid = "条件格式的图形参数或阈值无效，未应用该规则"
	s := &rule.source
	g := s.graphic
	if g == nil || g.invalid || len(s.Formulas) != 0 || len(s.Parameters) > 0 && w.Format != "xlsb" {
		return invalid
	}
	n := len(g.thresholds)
	switch s.Type {
	case "colorScale":
		if n < 2 || n > 3 || len(g.colors) != n {
			return invalid
		}
	case "iconSet":
		if !slices.Contains(conditionalIconSets[:], g.iconSet) || n != int(g.iconSet[0]-'0') {
			return invalid
		}
		if g.custom != (len(g.icons) > 0) || g.custom && len(g.icons) != n {
			return invalid
		}
		for _, icon := range g.icons {
			if icon.Set != "NoIcons" && (!slices.Contains(conditionalIconSets[:], icon.Set) || icon.Index < 0 || icon.Index >= int(icon.Set[0]-'0')) {
				return invalid
			}
		}
	case "dataBar":
		if n != 2 || len(g.colors) != 1 || g.minLength < 0 || g.maxLength > 100 || g.minLength > g.maxLength {
			return invalid
		}
		if g.axis != "automatic" && g.axis != "middle" && g.axis != "none" || g.direction != "" && g.direction != "context" && g.direction != "leftToRight" && g.direction != "rightToLeft" {
			return invalid
		}
		if g.border && g.borderColor == "" || !g.negativeSame && g.negativeFill == "" || g.border && !g.negativeBorderSame && g.negativeBorder == "" {
			return invalid
		}
	}
	for _, color := range g.colors {
		if len(color) != 7 {
			return invalid
		}
	}
	for i := range g.thresholds {
		t := &g.thresholds[i]
		switch t.kind {
		case "min", "autoMin":
			if i != 0 {
				return invalid
			}
		case "max", "autoMax":
			if i != n-1 {
				return invalid
			}
		case "num", "percent", "percentile":
			v, err := strconv.ParseFloat(strings.TrimSpace(t.raw), 64)
			if err != nil || math.IsInf(v, 0) || math.IsNaN(v) || t.kind != "num" && (v < 0 || v > 100) {
				return invalid
			}
			t.value = v
		case "formula":
			expr, nodes, notice := w.compileConditionalExpr(t.raw, sheet)
			if notice != "" {
				return notice
			}
			t.expr = expr
			rule.exprs = append(rule.exprs, expr)
			rule.exprNodes += nodes
		default:
			return invalid
		}
	}
	return ""
}

func (e *ConditionalEvaluator) graphicThresholds(rule *compiledConditionalRule, group *conditionalGroup) ([5]float64, string, error) {
	var cuts [5]float64
	for i, t := range rule.source.graphic.thresholds {
		if t.kind == "formula" {
			v, notice, err := e.engine.Eval(t.expr, group.anchorRow, group.anchorCol, group.areas)
			if notice != "" || err != nil {
				return cuts, notice, err
			}
			x, ok := conditional.NumericOperand(v)
			if !ok {
				return cuts, "条件格式的图形阈值公式没有返回数值", nil
			}
			cuts[i] = x
			continue
		}
		if t.kind == "num" {
			cuts[i] = t.value
			continue
		}
		value, ok, notice, err := e.measure(rule, conditional.Measure{Kind: t.kind, Parameter: t.value})
		if notice != "" || err != nil {
			return cuts, notice, err
		}
		if !ok {
			return cuts, "无法取得图形条件阈值", nil
		}
		cuts[i] = value
	}
	return cuts, "", nil
}
