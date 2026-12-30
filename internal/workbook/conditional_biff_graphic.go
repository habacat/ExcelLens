package workbook

import "strconv"

// CF12 packs each graphic into the tail of the record. Check its actual
// bounds, including the optional formula payload of each threshold.
func (w *Workbook) biffCFGraphic(kind string, data []byte, group conditionalGroup) *conditionalGraphic {
	g := newConditionalGraphic(false)
	f := xlsbFields{data: data}
	color := func() string { typ := f.u32(); v := f.take(4); return w.biffCFColor(typ, v, f.f64()) }
	f.take(3)
	count := 2
	switch kind {
	case "dataBar":
		flags := f.u8()
		if flags&1 != 0 {
			g.direction = "rightToLeft"
		}
		// In files saved by Excel, bit 1 is set for a bar-only display.
		g.hide = flags&2 != 0
		g.minLength, g.maxLength = int(f.u8()), int(f.u8())
		g.colors = []string{color()}
	case "iconSet":
		count = int(f.u8())
		set, flags := int(f.u8()), f.u8()
		if count < 3 || count > 5 || set >= len(conditionalIconSets) {
			g.invalid = true
			return g
		}
		g.iconSet = conditionalIconSets[set]
		g.hide, g.reverse = flags&1 != 0, flags&4 != 0
	case "colorScale":
		count = int(f.u8())
		if n := int(f.u8()); count < 2 || count > 3 || count != n {
			g.invalid = true
			return g
		}
		f.u8()
	default:
		g.invalid = true
		return g
	}
	for i := 0; i < count; i++ {
		t := graphicThreshold{}
		typ := f.u8()
		n := int(f.u16())
		switch typ {
		case 1:
			t.kind = "num"
		case 2:
			t.kind = "min"
		case 3:
			t.kind = "max"
		case 4:
			t.kind = "percent"
		case 5:
			t.kind = "percentile"
		case 7:
			t.kind = "formula"
		default:
			g.invalid = true
			return g
		}
		if n > 0 {
			if typ != 1 && typ != 7 {
				g.invalid = true
				return g
			}
			t.kind = "formula"
			t.raw = w.biffCFFormula(f.take(n), group)
		} else if typ != 2 && typ != 3 {
			if typ == 7 {
				g.invalid = true
				return g
			}
			t.raw = strconv.FormatFloat(f.f64(), 'g', -1, 64)
		}
		switch kind {
		case "iconSet":
			v := f.u8()
			if v > 1 {
				g.invalid = true
			}
			t.strict = v == 0
			f.take(4)
		case "colorScale":
			if f.f64() != float64(i)/float64(count-1) {
				g.invalid = true
			}
		}
		g.thresholds = append(g.thresholds, t)
	}
	if kind == "colorScale" {
		for i := 0; i < count; i++ {
			if f.f64() != float64(i)/float64(count-1) {
				g.invalid = true
			}
			g.colors = append(g.colors, color())
		}
	}
	if f.err != nil || len(f.data) != 0 {
		g.invalid = true
	}
	return g
}
