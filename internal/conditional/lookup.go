package conditional

import (
	"strings"

	"excellens/internal/excelformula"
)

// INDEX and the two table lookups use the resolver's source coordinates,
// including sparse gaps. An unread result is never synthesized as zero.
func (e *Engine) evalLookup(op string, args []*Expression[EvalValue], ar, ac int, areas []Area) (EvalValue, string, error) {
	arg := args[0]
	if op != "INDEX" {
		arg = args[1]
	}
	if arg.Kind != Range && arg.Kind != ReferenceCell {
		return EvalValue{}, "查找函数需要可读取的单元格区域", nil
	}
	data, fault, why, err := e.loadRange(arg, ar, ac)
	if err != nil || why != "" || fault.Kind == "error" {
		return fault, why, err
	}
	rows, cols := data.R2-data.R1+1, data.C2-data.C1+1
	number := func(i int) (int, EvalValue, string, error) {
		v, why, err := e.Eval(args[i], ar, ac, areas)
		if why != "" || err != nil {
			return 0, EvalValue{}, why, err
		}
		x, f := asFloat64(v)
		if f != nil {
			return 0, *f, "", nil
		}
		if x < 0 {
			return 0, ErrorValue("#VALUE!"), "", nil
		}
		if x > float64(max(rows, cols))+1 {
			return 0, ErrorValue("#REF!"), "", nil
		}
		return int(x), EvalValue{}, "", nil
	}
	get := func(row, col int) (EvalValue, string, error) {
		if row == 0 && rows == 1 {
			row = 1
		}
		if col == 0 && cols == 1 {
			col = 1
		}
		if row == 0 || col == 0 {
			return EvalValue{}, "INDEX 返回多个单元格，未按单值处理", nil
		}
		if row > rows || col > cols {
			return ErrorValue("#REF!"), "", nil
		}
		for _, item := range data.Cells {
			if !e.Spend(1) {
				return EvalValue{}, WorkNotice, nil
			}
			if item.Row == data.R1+row-1 && item.Col == data.C1+col-1 {
				v, why := e.CellValue(item.Cell)
				if v.Kind == "blank" {
					v = IntValue(0)
				}
				return v, why, nil
			}
		}
		return IntValue(0), "", nil
	}
	if op == "INDEX" {
		row, fault, why, err := number(1)
		if err != nil || why != "" || fault.Kind == "error" {
			return fault, why, err
		}
		col := 1
		if len(args) == 3 {
			col, fault, why, err = number(2)
			if err != nil || why != "" || fault.Kind == "error" {
				return fault, why, err
			}
		} else if rows == 1 {
			col, row = row, 1
		}
		return get(row, col)
	}
	lookup, why, err := e.Eval(args[0], ar, ac, areas)
	if err != nil || why != "" || lookup.Kind == "error" {
		return lookup, why, err
	}
	if lookup.Kind == "blank" {
		lookup = IntValue(0)
	}
	offset, fault, why, err := number(2)
	if err != nil || why != "" || fault.Kind == "error" {
		return fault, why, err
	}
	if offset < 1 {
		return ErrorValue("#VALUE!"), "", nil
	}
	if op == "VLOOKUP" && offset > cols || op == "HLOOKUP" && offset > rows {
		return ErrorValue("#REF!"), "", nil
	}
	approx := true
	if len(args) == 4 {
		v, why, err := e.Eval(args[3], ar, ac, areas)
		if err != nil || why != "" {
			return EvalValue{}, why, err
		}
		b, f := AsBool(v)
		if f != nil {
			return *f, "", nil
		}
		approx = b
	}
	var wild []excelformula.Token
	if !approx && lookup.Kind == "text" && strings.ContainsAny(lookup.Text, "*?~") {
		wild = excelformula.Wildcard(lookup.Text, false)
	}
	best := 0
	for _, item := range data.Cells {
		if !e.Spend(1) {
			return EvalValue{}, WorkNotice, nil
		}
		if op == "VLOOKUP" && item.Col != data.C1 || op == "HLOOKUP" && item.Row != data.R1 {
			continue
		}
		v, why := e.CellValue(item.Cell)
		if why != "" {
			return EvalValue{}, why, nil
		}
		if v.Kind != lookup.Kind {
			continue
		}
		cmp, ok := CompareValues(v, lookup)
		if wild != nil {
			pos, complete := e.WildcardPosition(wild, []rune(v.Text), false)
			if !complete {
				return EvalValue{}, WorkNotice, nil
			}
			ok, cmp = pos >= 0, 0
		}
		if !ok {
			continue
		}
		if approx && cmp > 0 {
			break
		}
		if cmp == 0 || approx {
			best = item.Row - data.R1 + 1
			if op == "HLOOKUP" {
				best = item.Col - data.C1 + 1
			}
			if !approx {
				break
			}
		}
	}
	if best == 0 {
		return ErrorValue("#N/A"), "", nil
	}
	if op == "HLOOKUP" {
		return get(offset, best)
	}
	return get(best, offset)
}

// XLOOKUP and XMATCH return one value/position. Keep the vector sparse so
// an entire-column reference cannot allocate a million empty operands.
func (e *Engine) evalXLookup(op string, args []*Expression[EvalValue], ar, ac int, areas []Area) (EvalValue, string, error) {
	eval := func(i int) (EvalValue, string, error) { return e.Eval(args[i], ar, ac, areas) }
	key, why, err := eval(0)
	if why != "" || err != nil || key.Kind == "error" {
		return key, why, err
	}
	data, fault, why, err := e.loadRange(args[1], ar, ac)
	if why != "" || err != nil || fault.Kind == "error" {
		return fault, why, err
	}
	rows, cols := data.R2-data.R1+1, data.C2-data.C1+1
	if rows > 1 && cols > 1 {
		return ErrorValue("#VALUE!"), "", nil
	}
	start := 2
	var r1, c1 int
	if op == "XLOOKUP" {
		start = 4
		if args[2].Kind != ReferenceCell && args[2].Kind != Range {
			return EvalValue{}, "XLOOKUP 的返回值需要单行或单列区域", nil
		}
		var r2, c2 int
		var ok bool
		r1, c1, r2, c2, ok = e.ResolveRangeBounds(args[2], ar, ac)
		if !ok {
			return ErrorValue("#REF!"), "", nil
		}
		if r2-r1+1 != rows || c2-c1+1 != cols {
			return ErrorValue("#VALUE!"), "", nil
		}
	}
	modes := [2]int64{0, 1}
	for i := start; i < len(args); i++ {
		v, why, err := eval(i)
		if why != "" || err != nil {
			return EvalValue{}, why, err
		}
		if v.Kind == "blank" {
			continue
		}
		n, fault := AsRat(v)
		if fault != nil {
			return *fault, "", nil
		}
		mode, ok := ratTruncInt64(n)
		if !ok {
			return ErrorValue("#VALUE!"), "", nil
		}
		modes[i-start] = mode
	}
	mode, dir := modes[0], modes[1]
	if mode < -1 || mode > 2 || dir == 0 || dir < -2 || dir > 2 {
		return ErrorValue("#VALUE!"), "", nil
	}
	if dir == 2 || dir == -2 {
		return EvalValue{}, "条件格式暂不支持二分查找模式", nil
	}
	var pattern []excelformula.Token
	if mode == 2 && key.Kind == "text" {
		pattern = excelformula.Wildcard(key.Text, false)
	}
	pos := -1
	var best EvalValue
	last := -1
	if dir < 0 {
		last = max(rows, cols)
	}
	for j := range data.Cells {
		if !e.Spend(1) {
			return EvalValue{}, WorkNotice, nil
		}
		i := j
		if dir < 0 {
			i = len(data.Cells) - 1 - j
		}
		item := data.Cells[i]
		at := item.Row - data.R1 + item.Col - data.C1
		if key.Kind == "blank" && at != last+int(dir) {
			pos = last + int(dir)
			break
		}
		last = at
		v, why := e.CellValue(item.Cell)
		if why != "" {
			return EvalValue{}, why, nil
		}
		if v.Kind == "error" {
			return v, "", nil
		}
		if key.Kind != v.Kind {
			continue
		}
		cmp, ok := CompareValues(v, key)
		if pattern != nil {
			match, done := e.WildcardPosition(pattern, []rune(v.Text), false)
			if !done {
				return EvalValue{}, WorkNotice, nil
			}
			cmp, ok = 0, match >= 0
		}
		if !ok {
			continue
		}
		if cmp == 0 {
			pos = at
			break
		}
		if mode != -1 && mode != 1 || mode == 1 && cmp < 0 || mode == -1 && cmp > 0 {
			continue
		}
		if pos < 0 {
			pos, best = at, v
		} else if c, valid := CompareValues(v, best); valid && (mode == 1 && c < 0 || mode == -1 && c > 0) {
			pos, best = at, v
		}
	}
	if pos < 0 && key.Kind == "blank" && last+int(dir) >= 0 && last+int(dir) < max(rows, cols) {
		pos = last + int(dir)
	}
	if pos < 0 {
		if op == "XLOOKUP" && len(args) >= 4 {
			return eval(3)
		}
		return ErrorValue("#N/A"), "", nil
	}
	if op == "XMATCH" {
		return IntValue(int64(pos + 1)), "", nil
	}
	if rows > 1 {
		r1 += pos
	} else {
		c1 += pos
	}
	cell, why, err := e.readOperand(args[2].Ref.ForeignSheet, r1, c1)
	if err != nil || why != "" {
		return EvalValue{}, why, err
	}
	v, why := e.CellValue(cell)
	if v.Kind == "blank" {
		v = IntValue(0)
	}
	return v, why, nil
}
