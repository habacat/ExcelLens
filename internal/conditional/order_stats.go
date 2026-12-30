package conditional

import (
	"math"
	"slices"
	"strings"

	"excellens/internal/formats"
)

// Order statistics consume actual range values. Referenced text, booleans and
// blanks do not enter the sample. Excel errors and unread cells stay distinct.
func (e *Engine) evalDistribution(op string, args []*Expression[EvalValue], ar, ac int, areas []Area) (EvalValue, string, error) {
	rank := strings.HasPrefix(op, "RANK")
	stdev := strings.HasPrefix(op, "STDEV")
	sources := args[:1]
	if rank {
		sources = args[1:2]
	} else if stdev || op == "MEDIAN" {
		sources = args
	}
	var values []float64
	var mean, m2 float64
	add := func(x float64) {
		values = append(values, x)
		delta := x - mean
		mean += delta / float64(len(values))
		m2 += delta * (x - mean)
	}
	for _, arg := range sources {
		if arg.Kind != Range && arg.Kind != ReferenceCell {
			if op != "MEDIAN" && !stdev {
				return EvalValue{}, "统计函数的数组表达式尚未支持", nil
			}
			v, why, err := e.Eval(arg, ar, ac, areas)
			if why != "" || err != nil {
				return EvalValue{}, why, err
			}
			x, fault := asFloat64(v)
			if fault != nil {
				return *fault, "", nil
			}
			add(x)
			continue
		}
		data, fault, why, err := e.loadRange(arg, ar, ac)
		if err != nil || why != "" || fault.Kind == "error" {
			return fault, why, err
		}
		for _, cell := range data.Cells {
			if !e.Spend(1) {
				return EvalValue{}, WorkNotice, nil
			}
			v, why := e.CellValue(cell.Cell)
			if why != "" || v.Kind == "error" {
				return v, why, nil
			}
			if v.Kind == "number" {
				x, ok := NumericOperand(v)
				if !ok {
					return ErrorValue("#NUM!"), "", nil
				}
				if len(values) >= formats.ConditionalRangeCells {
					return EvalValue{}, "统计函数范围超过本次计算容量", nil
				}
				add(x)
			}
		}
	}
	n := len(values)
	if stdev {
		if op == "STDEV" || op == "STDEV.S" {
			n--
		}
		if n <= 0 {
			return ErrorValue("#DIV/0!"), "", nil
		}
		return FloatResult(math.Sqrt(max(0, m2/float64(n)))), "", nil
	}
	if n == 0 {
		return ErrorValue("#NUM!"), "", nil
	}
	if !e.Spend(n * int(math.Log2(float64(n))+1)) {
		return EvalValue{}, WorkNotice, nil
	}
	slices.Sort(values)
	if op == "MEDIAN" {
		return FloatResult(values[(n-1)/2]/2 + values[n/2]/2), "", nil
	}
	parameter := args[1]
	if rank {
		parameter = args[0]
	}
	v, why, err := e.Eval(parameter, ar, ac, areas)
	if why != "" || err != nil {
		return EvalValue{}, why, err
	}
	x, fault := asFloat64(v)
	if fault != nil {
		return *fault, "", nil
	}
	if rank {
		ascending := false
		if len(args) == 3 {
			order, why, err := e.Eval(args[2], ar, ac, areas)
			if why != "" || err != nil {
				return EvalValue{}, why, err
			}
			num, fault := asFloat64(order)
			if fault != nil {
				return *fault, "", nil
			}
			ascending = num != 0
		}
		first, ok := slices.BinarySearch(values, x)
		if !ok {
			return ErrorValue("#N/A"), "", nil
		}
		last := first
		for last+1 < n && values[last+1] == x {
			last++
		}
		if !ascending {
			first, last = n-1-last, n-1-first
		}
		if op == "RANK.AVG" {
			return FloatResult(1 + float64(first+last)/2), "", nil
		}
		return IntValue(int64(first + 1)), "", nil
	}
	if op == "LARGE" || op == "SMALL" {
		if x <= 0 || x > float64(n) {
			return ErrorValue("#NUM!"), "", nil
		}
		i := int(math.Ceil(x)) - 1
		if op == "LARGE" {
			i = n - 1 - i
		}
		return FloatResult(values[i]), "", nil
	}
	if strings.HasPrefix(op, "QUARTILE") {
		x = math.Trunc(x) / 4
	}
	if x < 0 || x > 1 {
		return ErrorValue("#NUM!"), "", nil
	}
	pos := x * float64(n-1)
	if strings.HasSuffix(op, ".EXC") {
		pos = x*float64(n+1) - 1
		if pos < 0 || pos > float64(n-1) {
			return ErrorValue("#NUM!"), "", nil
		}
	}
	i := int(pos)
	if i == n-1 {
		return FloatResult(values[i]), "", nil
	}
	f := pos - float64(i)
	return FloatResult((1-f)*values[i] + f*values[i+1]), "", nil
}
