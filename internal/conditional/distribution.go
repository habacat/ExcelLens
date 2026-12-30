package conditional

import (
	"math"
	"slices"
	"strconv"

	"excellens/internal/formats"
)

// visitAreas walks a sparse union of source rectangles. Overlap never
// duplicates a value, and no missing dependency is treated as a blank.
func (e *Engine) visitAreas(areas []Area, visit func(EvalValue) string) (bool, string, error) {
	var seen map[[2]int]bool
	if len(areas) > 1 {
		seen = make(map[[2]int]bool)
	}
	remaining := formats.ConditionalRangeCells
	hasBlank := false
	for _, a := range areas {
		if err := e.Ctx.Err(); err != nil {
			return false, "", err
		}
		if !e.Spend(1) {
			return false, WorkNotice, nil
		}
		data, notice, err := e.loadLocalRange(a.Row, a.Col, a.EndRow, a.EndCol)
		if notice != "" || err != nil {
			return false, notice, err
		}
		if len(data.Cells) > remaining {
			return false, "条件格式适用范围超过本次读取容量，未扫描整表", nil
		}
		remaining -= len(data.Cells)
		hasBlank = hasBlank || data.BlankCount > 0
		for _, item := range data.Cells {
			if err := e.Ctx.Err(); err != nil {
				return false, "", err
			}
			if !e.Spend(1) {
				return false, WorkNotice, nil
			}
			if seen != nil {
				pos := [2]int{item.Row, item.Col}
				if seen[pos] {
					continue
				}
				seen[pos] = true
			}
			v, notice := e.CellValue(item.Cell)
			if notice != "" {
				return false, notice, nil
			}
			if notice := visit(v); notice != "" {
				return false, notice, nil
			}
		}
	}
	return hasBlank, "", nil
}

// Distribution is scoped to one read. Excel uses only numeric values for
// ranking and interpolating colors, regardless of the source number format.
type Distribution struct {
	Values       []float64
	Mean, StdDev float64
	HasError     bool
}

type DistributionCache struct {
	groups map[int]*Distribution
	bytes  int
}

func NumericOperand(v EvalValue) (float64, bool) {
	if v.Kind != "number" {
		return 0, false
	}
	n, ok := evalValueFloat64(v)
	return n, ok && !math.IsInf(n, 0) && !math.IsNaN(n)
}

func (c *DistributionCache) Read(e *Engine, group int, areas []Area) (*Distribution, string, error) {
	if existing := c.groups[group]; existing != nil {
		return existing, "", nil
	}
	out := &Distribution{}
	_, notice, err := e.visitAreas(areas, out.add)
	if notice != "" || err != nil {
		return nil, notice, err
	}
	if len(out.Values) == 0 {
		return nil, "条件格式范围内没有可核对的数值", nil
	}
	if !e.Spend(len(out.Values) * int(math.Log2(float64(len(out.Values)))+1)) {
		return nil, WorkNotice, nil
	}
	out.finish()
	size := 128 + 8*cap(out.Values)
	if e.RangeResolver != nil && len(c.groups) < formats.ConditionalRangeCacheEntries && size <= formats.ConditionalDependencyCacheBytes-c.bytes {
		if c.groups == nil {
			c.groups = make(map[int]*Distribution)
		}
		c.groups[group] = out
		c.bytes += size
	}
	return out, "", nil
}

func (d *Distribution) add(v EvalValue) string {
	if v.Kind == "error" {
		d.HasError = true
	}
	if v.Kind != "number" {
		return ""
	}
	x, ok := NumericOperand(v)
	if !ok {
		return "条件统计数值超出计算范围"
	}
	d.Values = append(d.Values, x)
	// Online population variance avoids subtracting two large squares.
	delta := x - d.Mean
	d.Mean += delta / float64(len(d.Values))
	d.StdDev += delta * (x - d.Mean)
	return ""
}

func (d *Distribution) finish() {
	d.StdDev = math.Sqrt(max(0, d.StdDev/float64(len(d.Values))))
	slices.Sort(d.Values)
}

type Measure struct {
	Kind      string
	Parameter float64
}

func (m Measure) Key() string { return m.Kind + ":" + strconv.FormatFloat(m.Parameter, 'g', -1, 64) }

// Threshold is shared by the direct viewport path and the disk builder.
func (d *Distribution) Threshold(m Measure) (float64, bool) {
	n := len(d.Values)
	if n == 0 {
		return 0, false
	}
	lo, hi := d.Values[0], d.Values[n-1]
	switch m.Kind {
	case "min":
		return lo, true
	case "max":
		return hi, true
	case "autoMin":
		return min(0, lo), true
	case "autoMax":
		return max(0, hi), true
	case "percent":
		f := m.Parameter / 100
		return lo*(1-f) + hi*f, true
	case "percentile":
		return d.Percentile(m.Parameter), true
	case "average":
		if m.Parameter == 0 {
			return d.Mean, true
		}
		return d.Mean + m.Parameter*d.StdDev, !d.HasError
	case "rank", "rankPercent":
		k := min(n, int(math.Abs(m.Parameter)))
		if m.Kind == "rankPercent" {
			k = max(1, n*int(math.Abs(m.Parameter))/100)
		}
		if k < 1 || k > n {
			return 0, false
		}
		if m.Parameter < 0 {
			return d.Values[k-1], true
		}
		return d.Values[n-k], true
	}
	return 0, false
}

func (d *Distribution) Percentile(percent float64) float64 {
	at := float64(len(d.Values)-1) * (percent / 100)
	i := int(at)
	if i == len(d.Values)-1 {
		return d.Values[i]
	}
	f := at - float64(i)
	return d.Values[i]*(1-f) + d.Values[i+1]*f
}
