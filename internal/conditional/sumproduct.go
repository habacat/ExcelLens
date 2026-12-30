package conditional

import "excellens/internal/formats"

// productArray is used only for bounded array arithmetic inside SUMPRODUCT.
// Scalar formula evaluation retains its normal reference semantics.
type productArray struct {
	rows, cols int
	values     []EvalValue
	scalar     EvalValue
}

func (a productArray) at(i int) EvalValue {
	if a.values == nil {
		return a.scalar
	}
	return a.values[i]
}

func (e *Engine) evalSumProduct(args []*Expression[EvalValue], ar, ac int, areas []Area) (EvalValue, string, error) {
	remaining := formats.ConditionalRangeCells
	arrays := make([]productArray, len(args))
	for i, arg := range args {
		a, why, err := e.productArray(arg, ar, ac, areas, &remaining)
		if why != "" || err != nil {
			return EvalValue{}, why, err
		}
		if a.scalar.Kind == "error" {
			return a.scalar, "", nil
		}
		if i > 0 && (a.rows != arrays[0].rows || a.cols != arrays[0].cols) {
			return ErrorValue("#VALUE!"), "", nil
		}
		arrays[i] = a
	}
	var sum float64
	for i := 0; i < arrays[0].rows*arrays[0].cols; i++ {
		if !e.Spend(len(arrays)) {
			return EvalValue{}, WorkNotice, nil
		}
		product := 1.0
		for _, a := range arrays {
			v := a.at(i)
			if v.Kind == "error" {
				return v, "", nil
			}
			if v.Kind != "number" {
				product = 0
				continue
			}
			x, ok := NumericOperand(v)
			if !ok {
				return ErrorValue("#NUM!"), "", nil
			}
			product *= x
		}
		sum += product
	}
	return FloatResult(sum), "", nil
}

func (e *Engine) productArray(n *Expression[EvalValue], ar, ac int, areas []Area, remaining *int) (productArray, string, error) {
	if !e.Spend(1) {
		return productArray{}, WorkNotice, nil
	}
	scalar := func(v EvalValue) productArray { return productArray{rows: 1, cols: 1, scalar: v} }
	switch n.Kind {
	case Range:
		r1, c1, r2, c2, ok := e.ResolveRangeBounds(n, ar, ac)
		if !ok {
			return scalar(ErrorValue("#REF!")), "", nil
		}
		size := int64(r2-r1+1) * int64(c2-c1+1)
		if size > int64(*remaining) {
			return productArray{}, "SUMPRODUCT 数组超过本次计算容量", nil
		}
		*remaining -= int(size)
		data, fault, why, err := e.loadRange(n, ar, ac)
		if why != "" || err != nil || fault.Kind == "error" {
			return scalar(fault), why, err
		}
		a := productArray{rows: r2 - r1 + 1, cols: c2 - c1 + 1, values: make([]EvalValue, int(size))}
		for i := range a.values {
			a.values[i] = BlankValue()
		}
		for _, cell := range data.Cells {
			v, why := e.CellValue(cell.Cell)
			if why != "" {
				return productArray{}, why, nil
			}
			a.values[(cell.Row-r1)*a.cols+cell.Col-c1] = v
		}
		return a, "", nil
	case Unary, Binary:
		left, why, err := e.productArray(n.Args[0], ar, ac, areas, remaining)
		if why != "" || err != nil || left.scalar.Kind == "error" {
			return left, why, err
		}
		right := scalar(IntValue(-1))
		op := "*"
		if n.Kind == Binary {
			op = n.Op
			right, why, err = e.productArray(n.Args[1], ar, ac, areas, remaining)
			if why != "" || err != nil || right.scalar.Kind == "error" {
				return right, why, err
			}
		} else if n.Op == "+" {
			return left, "", nil
		}
		if left.values != nil && right.values != nil && (left.cols != right.cols || left.rows != right.rows) {
			return scalar(ErrorValue("#VALUE!")), "", nil
		}
		out := left
		if out.values == nil {
			out = right
		}
		if !e.Spend(out.rows * out.cols) {
			return productArray{}, WorkNotice, nil
		}
		for i := 0; i < out.rows*out.cols; i++ {
			l, r := left.at(i), right.at(i)
			if l.Kind == "error" {
				return scalar(l), "", nil
			}
			if r.Kind == "error" {
				return scalar(r), "", nil
			}
			v, why, err := e.binaryValues(op, l, r)
			if why != "" || err != nil || v.Kind == "error" {
				return scalar(v), why, err
			}
			if out.values == nil {
				out.scalar = v
			} else {
				out.values[i] = v
			}
		}
		return out, "", nil
	default:
		v, why, err := e.Eval(n, ar, ac, areas)
		return scalar(v), why, err
	}
}
