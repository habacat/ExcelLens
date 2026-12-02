package analysis

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"unicode/utf8"
)

type exprValKind uint8

const (
	valBlank exprValKind = iota
	valNum
	valText
	valBool
)

type exprVal struct {
	kind exprValKind
	num  *big.Rat
	text string
	b    bool
}

func (v exprVal) asText() string {
	switch v.kind {
	case valBlank:
		return ""
	case valNum:
		return decimalExact(v.num)
	case valBool:
		if v.b {
			return "TRUE"
		}
		return "FALSE"
	default:
		return v.text
	}
}

func (v exprVal) asBool() (bool, bool) {
	switch v.kind {
	case valBool:
		return v.b, true
	case valNum:
		return v.num.Sign() != 0, true
	case valBlank:
		return false, true
	default:
		return false, false
	}
}

var (
	errExprMissingCache = errors.New("missing cache")
	errExprEval         = errors.New("eval failed")
)

func capacityError(err error) error {
	if errors.Is(err, errExprEval) || errors.Is(err, errExprMissingCache) {
		return nil
	}
	return err
}

func bindExprFieldSlots(n *exprNode, slotOf map[string]int) {
	if n == nil {
		return
	}
	if n.kind == nodeField {
		if slot, ok := slotOf[n.str]; ok {
			n.slot = slot
		} else {
			n.slot = -1
		}
		return
	}
	bindExprFieldSlots(n.left, slotOf)
	bindExprFieldSlots(n.right, slotOf)
	for _, arg := range n.args {
		bindExprFieldSlots(arg, slotOf)
	}
}

func evalFieldValue(v Value) (exprVal, error) {
	if v.MissingCache {
		return exprVal{}, errExprMissingCache
	}
	if v.ConversionFailed {
		return exprVal{}, errExprEval
	}
	if v.Text == "" {
		return exprVal{kind: valBlank}, nil
	}
	if v.Numeric {
		if d, ok := v.number(); ok {
			return exprVal{kind: valNum, num: d}, nil
		}
		return exprVal{}, errExprEval
	}
	return exprVal{kind: valText, text: v.Text}, nil
}

func evalRowNode(n *exprNode, vals map[string]Value) (exprVal, error) {
	switch n.kind {
	case nodeNum:
		return exprVal{kind: valNum, num: new(big.Rat).Set(n.num)}, nil
	case nodeStr:
		return exprVal{kind: valText, text: n.str}, nil
	case nodeBool:
		return exprVal{kind: valBool, b: n.b}, nil
	case nodeField:
		return evalFieldValue(vals[n.str])
	case nodeUnary:
		v, err := evalRowNode(n.left, vals)
		if err != nil {
			return exprVal{}, err
		}
		return applyUnary(n.op, v)
	case nodeBinary:
		return evalBinary(n.op, func() (exprVal, error) { return evalRowNode(n.left, vals) }, func() (exprVal, error) { return evalRowNode(n.right, vals) })
	case nodeFunc:
		return evalFunc(n.str, n.args, func(arg *exprNode) (exprVal, error) { return evalRowNode(arg, vals) })
	default:
		return exprVal{}, errExprEval
	}
}

func evalRowNodeSlots(n *exprNode, vals []Value) (exprVal, error) {
	switch n.kind {
	case nodeNum:
		return exprVal{kind: valNum, num: new(big.Rat).Set(n.num)}, nil
	case nodeStr:
		return exprVal{kind: valText, text: n.str}, nil
	case nodeBool:
		return exprVal{kind: valBool, b: n.b}, nil
	case nodeField:
		var v Value
		if n.slot >= 0 && n.slot < len(vals) {
			v = vals[n.slot]
		}
		return evalFieldValue(v)
	case nodeUnary:
		v, err := evalRowNodeSlots(n.left, vals)
		if err != nil {
			return exprVal{}, err
		}
		return applyUnary(n.op, v)
	case nodeBinary:
		return evalBinary(n.op, func() (exprVal, error) { return evalRowNodeSlots(n.left, vals) }, func() (exprVal, error) { return evalRowNodeSlots(n.right, vals) })
	case nodeFunc:
		return evalFunc(n.str, n.args, func(arg *exprNode) (exprVal, error) { return evalRowNodeSlots(arg, vals) })
	default:
		return exprVal{}, errExprEval
	}
}

func (e *compiledExpr) EvalRow(vals map[string]Value) Value {
	value, _ := e.evalRow(vals)
	return value
}

func (e *compiledExpr) evalRow(vals map[string]Value) (Value, error) {
	v, err := evalRowNode(e.root, vals)
	return finalizeRowExprVal(v, err)
}

func (e *compiledExpr) evalRowSlots(vals []Value) (Value, error) {
	v, err := evalRowNodeSlots(e.root, vals)
	return finalizeRowExprVal(v, err)
}

func finalizeRowExprVal(v exprVal, err error) (Value, error) {
	if errors.Is(err, errExprMissingCache) {
		return Value{MissingCache: true}, nil
	}
	if err != nil {
		return Value{ConversionFailed: true}, capacityError(err)
	}
	switch v.kind {
	case valBlank:
		return Value{Text: "", Numeric: false, Textual: true}, nil
	case valNum:
		return calculatedNumber(v.num)
	case valBool:
		return Value{Text: v.asText(), Numeric: false, Textual: true}, nil
	default:
		if len(v.text) > 1<<20 {
			return Value{ConversionFailed: true}, nil
		}
		return Value{Text: v.text, Numeric: false, Textual: true}, nil
	}
}

func evalAggNode(ctx context.Context, n *exprNode, accs []accumulator) (exprVal, error) {
	switch n.kind {
	case nodeNum:
		return exprVal{kind: valNum, num: new(big.Rat).Set(n.num)}, nil
	case nodeBool:
		return exprVal{kind: valBool, b: n.b}, nil
	case nodeStr:
		return exprVal{kind: valText, text: n.str}, nil
	case nodeAggCall:
		if n.slot < 0 || n.slot >= len(accs) {
			return exprVal{kind: valBlank}, nil
		}
		r, _, err := accs[n.slot].exactRat(ctx, n.agg.agg)
		if err != nil {
			return exprVal{}, err
		}
		if r == nil {
			return exprVal{kind: valBlank}, nil
		}
		return exprVal{kind: valNum, num: r}, checkRational(r)
	case nodeUnary:
		v, err := evalAggNode(ctx, n.left, accs)
		if err != nil {
			return exprVal{}, err
		}
		return applyUnary(n.op, v)
	case nodeBinary:
		return evalBinary(n.op, func() (exprVal, error) { return evalAggNode(ctx, n.left, accs) }, func() (exprVal, error) { return evalAggNode(ctx, n.right, accs) })
	case nodeFunc:
		return evalFunc(n.str, n.args, func(arg *exprNode) (exprVal, error) { return evalAggNode(ctx, arg, accs) })
	default:
		return exprVal{}, errExprEval
	}
}

func (e *compiledExpr) EvalAggregate(ctx context.Context, accs []accumulator, precision int) (Cell, error) {
	if e == nil || e.root == nil || len(accs) == 0 {
		return Cell{}, nil
	}
	var maxCount int64
	for _, node := range e.aggRefs {
		acc := &accs[node.slot]
		count := acc.numericCount
		if node.agg.agg == "count" || node.agg.agg == "distinct" {
			count = acc.count
		}
		maxCount = max(maxCount, count)
	}
	v, err := evalAggNode(ctx, e.root, accs)
	if err != nil || v.kind != valNum || v.num == nil {
		return Cell{Count: maxCount}, capacityError(err)
	}
	return rationalCell(v.num, maxCount, precision)
}

func applyUnary(op exprTokKind, v exprVal) (exprVal, error) {
	switch op {
	case tokNot:
		b, ok := v.asBool()
		if !ok {
			return exprVal{}, errExprEval
		}
		return exprVal{kind: valBool, b: !b}, nil
	case tokPlus:
		if v.kind == valBlank {
			return exprVal{kind: valBlank}, nil
		}
		if v.kind != valNum {
			return exprVal{}, errExprEval
		}
		return v, nil
	case tokMinus:
		if v.kind == valBlank {
			return exprVal{kind: valBlank}, nil
		}
		if v.kind != valNum {
			return exprVal{}, errExprEval
		}
		return exprVal{kind: valNum, num: new(big.Rat).Neg(v.num)}, nil
	default:
		return exprVal{}, errExprEval
	}
}

func evalBinary(op exprTokKind, evalLeft, evalRight func() (exprVal, error)) (exprVal, error) {
	// Short-circuit logical operators
	if op == tokAnd || op == tokOr {
		lv, err := evalLeft()
		if err != nil {
			return exprVal{}, err
		}
		lb, ok := lv.asBool()
		if !ok {
			return exprVal{}, errExprEval
		}
		if op == tokAnd && !lb {
			return exprVal{kind: valBool, b: false}, nil
		}
		if op == tokOr && lb {
			return exprVal{kind: valBool, b: true}, nil
		}
		rv, err := evalRight()
		if err != nil {
			return exprVal{}, err
		}
		rb, ok := rv.asBool()
		if !ok {
			return exprVal{}, errExprEval
		}
		return exprVal{kind: valBool, b: rb}, nil
	}
	lv, err := evalLeft()
	if err != nil {
		return exprVal{}, err
	}
	rv, err := evalRight()
	if err != nil {
		return exprVal{}, err
	}
	switch op {
	case tokAmp:
		out := lv.asText() + rv.asText()
		if len(out) > 1<<20 {
			return exprVal{}, errExprEval
		}
		return exprVal{kind: valText, text: out}, nil
	case tokPlus, tokMinus, tokStar, tokSlash:
		if lv.kind == valBlank || rv.kind == valBlank {
			return exprVal{kind: valBlank}, nil
		}
		if lv.kind != valNum || rv.kind != valNum {
			return exprVal{}, errExprEval
		}
		res := new(big.Rat)
		switch op {
		case tokPlus:
			res.Add(lv.num, rv.num)
		case tokMinus:
			res.Sub(lv.num, rv.num)
		case tokStar:
			res.Mul(lv.num, rv.num)
		case tokSlash:
			if rv.num.Sign() == 0 {
				return exprVal{}, errExprEval
			}
			res.Quo(lv.num, rv.num)
		}
		return exprVal{kind: valNum, num: res}, checkRational(res)
	case tokEq, tokNeq, tokLt, tokLte, tokGt, tokGte:
		cmp, comparable := compareExprVals(lv, rv)
		if !comparable {
			if op == tokEq {
				return exprVal{kind: valBool, b: false}, nil
			}
			if op == tokNeq {
				return exprVal{kind: valBool, b: true}, nil
			}
			return exprVal{kind: valBool, b: false}, nil
		}
		var b bool
		switch op {
		case tokEq:
			b = cmp == 0
		case tokNeq:
			b = cmp != 0
		case tokLt:
			b = cmp < 0
		case tokLte:
			b = cmp <= 0
		case tokGt:
			b = cmp > 0
		case tokGte:
			b = cmp >= 0
		}
		return exprVal{kind: valBool, b: b}, nil
	default:
		return exprVal{}, errExprEval
	}
}

func compareExprVals(a, b exprVal) (int, bool) {
	if a.kind == valNum && b.kind == valNum {
		return a.num.Cmp(b.num), true
	}
	if a.kind == valBool && b.kind == valBool {
		if a.b == b.b {
			return 0, true
		}
		if !a.b && b.b {
			return -1, true
		}
		return 1, true
	}
	if a.kind == valBlank && b.kind == valBlank {
		return 0, true
	}
	if (a.kind == valText || a.kind == valBlank) && (b.kind == valText || b.kind == valBlank) {
		return strings.Compare(a.asText(), b.asText()), true
	}
	return 0, false
}

// Integer arguments keep missing-cache errors and never wrap big.Int into int64.
func evalInteger(node *exprNode, eval func(*exprNode) (exprVal, error)) (int64, error) {
	v, err := eval(node)
	if err != nil {
		return 0, err
	}
	if v.kind != valNum || !v.num.IsInt() || !v.num.Num().IsInt64() {
		return 0, errExprEval
	}
	return v.num.Num().Int64(), nil
}

func evalFunc(name string, args []*exprNode, eval func(*exprNode) (exprVal, error)) (exprVal, error) {
	switch name {
	case "IF":
		cond, err := eval(args[0])
		if err != nil {
			return exprVal{}, err
		}
		b, ok := cond.asBool()
		if !ok {
			return exprVal{}, errExprEval
		}
		if b {
			return eval(args[1])
		}
		return eval(args[2])
	case "ISBLANK":
		v, err := eval(args[0])
		if err != nil {
			return exprVal{}, err
		}
		return exprVal{kind: valBool, b: v.kind == valBlank || (v.kind == valText && v.text == "")}, nil
	case "COALESCE":
		for _, a := range args {
			v, err := eval(a)
			if err != nil {
				return exprVal{}, err
			}
			if v.kind != valBlank && (v.kind != valText || v.text != "") {
				return v, nil
			}
		}
		return exprVal{kind: valBlank}, nil
	case "ABS":
		v, err := eval(args[0])
		if err != nil {
			return exprVal{}, err
		}
		if v.kind == valBlank {
			return exprVal{kind: valBlank}, nil
		}
		if v.kind != valNum {
			return exprVal{}, errExprEval
		}
		return exprVal{kind: valNum, num: new(big.Rat).Abs(v.num)}, nil
	case "ROUND":
		v, err := eval(args[0])
		if err != nil {
			return exprVal{}, err
		}
		if v.kind == valBlank {
			return exprVal{kind: valBlank}, nil
		}
		if v.kind != valNum {
			return exprVal{}, errExprEval
		}
		digits := 0
		if len(args) == 2 {
			d64, err := evalInteger(args[1], eval)
			if err != nil {
				return exprVal{}, err
			}
			if d64 < -20 || d64 > 20 {
				return exprVal{}, errExprEval
			}
			digits = int(d64)
		}
		rounded := roundRatHalfAway(v.num, digits)
		return exprVal{kind: valNum, num: rounded}, checkRational(rounded)
	case "FLOOR", "CEIL":
		v, err := eval(args[0])
		if err != nil {
			return exprVal{}, err
		}
		if v.kind == valBlank {
			return exprVal{kind: valBlank}, nil
		}
		if v.kind != valNum {
			return exprVal{}, errExprEval
		}
		return exprVal{kind: valNum, num: floorOrCeilRat(v.num, name == "CEIL")}, nil
	case "MIN", "MAX":
		var best *big.Rat
		for _, a := range args {
			v, err := eval(a)
			if err != nil {
				return exprVal{}, err
			}
			if v.kind == valBlank {
				continue
			}
			if v.kind != valNum {
				return exprVal{}, errExprEval
			}
			if best == nil || (name == "MIN" && v.num.Cmp(best) < 0) || (name == "MAX" && v.num.Cmp(best) > 0) {
				best = new(big.Rat).Set(v.num)
			}
		}
		if best == nil {
			return exprVal{kind: valBlank}, nil
		}
		return exprVal{kind: valNum, num: best}, nil
	case "CONCAT":
		var sb strings.Builder
		for _, a := range args {
			v, err := eval(a)
			if err != nil {
				return exprVal{}, err
			}
			t := v.asText()
			if sb.Len()+len(t) > 1<<20 {
				return exprVal{}, errExprEval
			}
			sb.WriteString(t)
		}
		return exprVal{kind: valText, text: sb.String()}, nil
	case "LEN":
		v, err := eval(args[0])
		if err != nil {
			return exprVal{}, err
		}
		return exprVal{kind: valNum, num: new(big.Rat).SetInt64(int64(utf8.RuneCountInString(v.asText())))}, nil
	case "LOWER":
		v, err := eval(args[0])
		if err != nil {
			return exprVal{}, err
		}
		return exprVal{kind: valText, text: strings.ToLower(v.asText())}, nil
	case "UPPER":
		v, err := eval(args[0])
		if err != nil {
			return exprVal{}, err
		}
		return exprVal{kind: valText, text: strings.ToUpper(v.asText())}, nil
	case "TRIM":
		v, err := eval(args[0])
		if err != nil {
			return exprVal{}, err
		}
		return exprVal{kind: valText, text: strings.TrimSpace(v.asText())}, nil
	case "NUM":
		v, err := eval(args[0])
		if err != nil {
			return exprVal{}, err
		}
		if v.kind == valBlank {
			return exprVal{kind: valBlank}, nil
		}
		if v.kind == valNum {
			return v, nil
		}
		d, ok := AccountingDecimal(v.asText())
		if !ok {
			return exprVal{}, errExprEval
		}
		return exprVal{kind: valNum, num: d}, nil
	case "TEXT":
		v, err := eval(args[0])
		if err != nil {
			return exprVal{}, err
		}
		return exprVal{kind: valText, text: v.asText()}, nil
	case "CONTAINS":
		lv, err := eval(args[0])
		if err != nil {
			return exprVal{}, err
		}
		rv, err := eval(args[1])
		if err != nil {
			return exprVal{}, err
		}
		return exprVal{kind: valBool, b: strings.Contains(strings.ToLower(lv.asText()), strings.ToLower(rv.asText()))}, nil
	case "LEFT", "RIGHT":
		sv, err := eval(args[0])
		if err != nil {
			return exprVal{}, err
		}
		n, err := evalInteger(args[1], eval)
		if err != nil {
			return exprVal{}, err
		}
		if n < 0 {
			return exprVal{}, errExprEval
		}
		runes := []rune(sv.asText())
		if int64(len(runes)) <= n {
			return exprVal{kind: valText, text: sv.asText()}, nil
		}
		if name == "LEFT" {
			return exprVal{kind: valText, text: string(runes[:n])}, nil
		}
		return exprVal{kind: valText, text: string(runes[int64(len(runes))-n:])}, nil
	case "MID":
		sv, err := eval(args[0])
		if err != nil {
			return exprVal{}, err
		}
		start, err := evalInteger(args[1], eval)
		if err != nil {
			return exprVal{}, err
		}
		length, err := evalInteger(args[2], eval)
		if err != nil {
			return exprVal{}, err
		}
		if start < 1 || length < 0 {
			return exprVal{}, errExprEval
		}
		runes := []rune(sv.asText())
		from := start - 1
		if from >= int64(len(runes)) || length == 0 {
			return exprVal{kind: valText, text: ""}, nil
		}
		to := from + min(length, int64(len(runes))-from)
		return exprVal{kind: valText, text: string(runes[from:to])}, nil
	default:
		return exprVal{}, errExprEval
	}
}

func roundRatHalfAway(r *big.Rat, digits int) *big.Rat {
	if r.Sign() == 0 {
		return new(big.Rat)
	}
	neg := r.Sign() < 0
	abs := new(big.Rat).Abs(r)
	scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(absInt(digits))), nil)
	scaled := new(big.Rat).Set(abs)
	if digits >= 0 {
		scaled.Mul(scaled, new(big.Rat).SetInt(scale))
	} else {
		scaled.Quo(scaled, new(big.Rat).SetInt(scale))
	}
	scaled.Add(scaled, big.NewRat(1, 2))
	whole := new(big.Int).Quo(scaled.Num(), scaled.Denom())
	out := new(big.Rat)
	if digits >= 0 {
		out.SetFrac(whole, scale)
	} else {
		whole.Mul(whole, scale)
		out.SetInt(whole)
	}
	if neg && out.Sign() != 0 {
		out.Neg(out)
	}
	return out
}

func floorOrCeilRat(r *big.Rat, ceil bool) *big.Rat {
	if r.IsInt() {
		return new(big.Rat).Set(r)
	}
	q := new(big.Int).Quo(r.Num(), r.Denom())
	if ceil {
		if r.Sign() > 0 {
			q.Add(q, big.NewInt(1))
		}
	} else {
		if r.Sign() < 0 {
			q.Sub(q, big.NewInt(1))
		}
	}
	return new(big.Rat).SetInt(q)
}

func absInt(x int) int {
	if x < 0 {
		return -x
	}
	return x
}
