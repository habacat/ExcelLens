package analysis

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"excellens/internal/valueconv"
)

type bucketRule struct {
	op    string // "<", "<=", ">", ">=", "=", "..", "else"
	lo    *big.Rat
	hi    *big.Rat
	label string
}

func parseBucketRules(spec string) ([]bucketRule, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return nil, errors.New("分箱规则不能为空，示例：<100:低;100..500:中;>500:高")
	}
	if len(spec) > MaxExprBytes {
		return nil, fmt.Errorf("分箱规则长度不能超过 %d 字节", MaxExprBytes)
	}
	parts := strings.Split(spec, ";")
	rules := make([]bucketRule, 0, len(parts))
	for _, raw := range parts {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if len(rules) >= 32 {
			return nil, errors.New("分箱规则最多支持 32 个分段")
		}
		cond, label, ok := strings.Cut(raw, ":")
		if !ok {
			return nil, fmt.Errorf("分箱规则缺少冒号分隔条件与标签：%s", raw)
		}
		cond, label = strings.TrimSpace(cond), strings.TrimSpace(label)
		if cond == "" || label == "" || len(label) > 80 {
			return nil, fmt.Errorf("分箱规则条件或标签无效：%s", raw)
		}
		lower := strings.ToLower(cond)
		if lower == "else" || lower == "*" {
			rules = append(rules, bucketRule{op: "else", label: label})
			continue
		}
		if loStr, hiStr, isRange := strings.Cut(cond, ".."); isRange {
			lo, ok1 := Decimal(strings.TrimSpace(loStr))
			hi, ok2 := Decimal(strings.TrimSpace(hiStr))
			if !ok1 || !ok2 || lo.Cmp(hi) > 0 {
				return nil, fmt.Errorf("分箱区间无效：%s", cond)
			}
			rules = append(rules, bucketRule{op: "..", lo: lo, hi: hi, label: label})
			continue
		}
		var op, valStr string
		switch {
		case strings.HasPrefix(cond, "<="):
			op, valStr = "<=", cond[2:]
		case strings.HasPrefix(cond, ">="):
			op, valStr = ">=", cond[2:]
		case strings.HasPrefix(cond, "<"):
			op, valStr = "<", cond[1:]
		case strings.HasPrefix(cond, ">"):
			op, valStr = ">", cond[1:]
		case strings.HasPrefix(cond, "="):
			op, valStr = "=", cond[1:]
		default:
			return nil, fmt.Errorf("分箱条件无效：%s", cond)
		}
		v, valid := Decimal(strings.TrimSpace(valStr))
		if !valid {
			return nil, fmt.Errorf("分箱边界数值无效：%s", cond)
		}
		rules = append(rules, bucketRule{op: op, lo: v, label: label})
	}
	if len(rules) == 0 {
		return nil, errors.New("分箱规则不能为空")
	}
	return rules, nil
}

func matchBucket(d *big.Rat, rules []bucketRule) (string, bool) {
	for _, r := range rules {
		switch r.op {
		case "<":
			if d.Cmp(r.lo) < 0 {
				return r.label, true
			}
		case "<=":
			if d.Cmp(r.lo) <= 0 {
				return r.label, true
			}
		case ">":
			if d.Cmp(r.lo) > 0 {
				return r.label, true
			}
		case ">=":
			if d.Cmp(r.lo) >= 0 {
				return r.label, true
			}
		case "=":
			if d.Cmp(r.lo) == 0 {
				return r.label, true
			}
		case "..":
			if d.Cmp(r.lo) >= 0 && d.Cmp(r.hi) <= 0 {
				return r.label, true
			}
		case "else":
			return r.label, true
		}
	}
	return "", false
}

func parseSplitArg(arg string) (string, int, error) {
	delim, idxStr, ok := strings.Cut(arg, "=>")
	if !ok || delim == "" {
		return "", 0, errors.New("拆分参数请使用 分隔符=>段号，例如 -=>1")
	}
	idx, err := strconv.Atoi(strings.TrimSpace(idxStr))
	if err != nil || idx == 0 || idx < -100 || idx > 100 {
		return "", 0, errors.New("拆分段号应为非零整数（1 表示第 1 段，-1 表示最后一段）")
	}
	return delim, idx, nil
}

func parseSubstrArg(arg string) (int, int, bool, error) {
	parts := strings.Split(strings.TrimSpace(arg), ",")
	if len(parts) < 1 || len(parts) > 2 {
		return 0, 0, false, errors.New("截取参数请使用 起始位,长度（如 1,4）")
	}
	start, err := strconv.Atoi(strings.TrimSpace(parts[0]))
	if err != nil || start < 1 || start > 100000 {
		return 0, 0, false, errors.New("截取起始位需为正整数")
	}
	if len(parts) == 1 {
		return start, 0, false, nil
	}
	length, err := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err != nil || length < 0 || length > 100000 {
		return 0, 0, false, errors.New("截取长度需为非负整数")
	}
	return start, length, true, nil
}

type compiledTransform struct {
	step      Transform
	srcSlot   int // slot index of step.Source (-1 if empty/unbound)
	dstSlot   int // slot index of step.ID (-1 if unbound)
	expr      *compiledExpr
	factor    *big.Rat
	buckets   []bucketRule
	splitSep  string
	splitIdx  int
	subStart  int
	subLen    int
	subHasLen bool
}

func compileTransforms(steps []Transform) []compiledTransform {
	if len(steps) == 0 {
		return nil
	}
	out := make([]compiledTransform, len(steps))
	for i, step := range steps {
		ct := compiledTransform{step: step, srcSlot: -1, dstSlot: -1}
		switch step.Op {
		case "multiply", "divide":
			ct.factor, _ = Decimal(step.Arg)
		case "expr":
			ct.expr, _ = CompileRowExpr(step.Arg, nil)
		case "bucket":
			ct.buckets, _ = parseBucketRules(step.Arg)
		case "split":
			ct.splitSep, ct.splitIdx, _ = parseSplitArg(step.Arg)
		case "substr":
			ct.subStart, ct.subLen, ct.subHasLen, _ = parseSubstrArg(step.Arg)
		}
		out[i] = ct
	}
	return out
}

func bindTransformSlots(steps []compiledTransform, slotOf map[string]int) {
	for i := range steps {
		ct := &steps[i]
		if ct.step.Source != "" {
			if slot, ok := slotOf[ct.step.Source]; ok {
				ct.srcSlot = slot
			}
		}
		if slot, ok := slotOf[ct.step.ID]; ok {
			ct.dstSlot = slot
		}
		if ct.expr != nil {
			bindExprFieldSlots(ct.expr.root, slotOf)
		}
	}
}

func transformsNeedDisplay(steps []Transform) bool {
	for _, t := range steps {
		switch t.Op {
		case "date", "time", "datetime", "year", "quarter", "month", "yearmonth", "week", "day", "weekday", "hour":
			return true
		}
	}
	return false
}

func ApplyTransforms(vals map[string]Value, steps []Transform) error {
	return applyCompiledTransforms(context.Background(), vals, compileTransforms(steps))
}

func applyCompiledTransforms(ctx context.Context, vals map[string]Value, steps []compiledTransform) error {
	for i := range steps {
		if err := ctx.Err(); err != nil {
			return err
		}
		ct := &steps[i]
		step := ct.step
		if step.Op == "expr" {
			if ct.expr == nil {
				vals[step.ID] = Value{ConversionFailed: true}
			} else {
				value, err := ct.expr.evalRow(vals)
				if err != nil {
					return err
				}
				vals[step.ID] = value
			}
			continue
		}
		out, err := evalSingleTransformStep(ct, vals[step.Source])
		if err != nil {
			return err
		}
		vals[step.ID] = out
	}
	return nil
}

func applyCompiledTransformsSlots(ctx context.Context, vals []Value, steps []compiledTransform) error {
	for i := range steps {
		if err := ctx.Err(); err != nil {
			return err
		}
		ct := &steps[i]
		if ct.step.Op == "expr" {
			var out Value
			if ct.expr == nil {
				out = Value{ConversionFailed: true}
			} else {
				var err error
				out, err = ct.expr.evalRowSlots(vals)
				if err != nil {
					return err
				}
			}
			if ct.dstSlot >= 0 && ct.dstSlot < len(vals) {
				vals[ct.dstSlot] = out
			}
			continue
		}
		var src Value
		if ct.srcSlot >= 0 && ct.srcSlot < len(vals) {
			src = vals[ct.srcSlot]
		}
		out, err := evalSingleTransformStep(ct, src)
		if err != nil {
			return err
		}
		if ct.dstSlot >= 0 && ct.dstSlot < len(vals) {
			vals[ct.dstSlot] = out
		}
	}
	return nil
}

func evalSingleTransformStep(ct *compiledTransform, src Value) (Value, error) {
	step := ct.step
	s := src.Text
	out := Value{Text: s, Numeric: src.Numeric, MissingCache: src.MissingCache, ConversionFailed: src.ConversionFailed, Textual: src.Textual}
	if step.Op == "map_text" {
		out.Display = src.Display
	}
	if src.MissingCache {
		out.Numeric = false
		return out, nil
	}
	failed := func() {
		out.Text, out.Display = s, src.Display
		out.Numeric, out.ConversionFailed = false, true
	}
	switch step.Op {
	case "map_text":
		// Unknown, numeric, boolean and error inputs cannot accidentally
		// match a text identifier. An explicit prior text conversion can.
		out.Display = src.Display
		if src.Textual && !src.Numeric && !src.ConversionFailed {
			if text, matched := mappedText(s, step.Mapping); matched {
				out.Text, out.Display, out.Numeric, out.Textual = text, text, false, true
			}
		}
	case "text":
		out.Numeric = false
	case "date", "time", "datetime":
		out.Numeric = false
		if strings.TrimSpace(s) == "" || src.MissingCache {
			break
		}
		dateSource := s
		if src.Numeric && src.Display != "" {
			dateSource = src.Display
		}
		converted, err := valueconv.Convert(dateSource, step.Op, step.Arg)
		if err != nil {
			failed()
		} else {
			out.Text = converted
			out.Display = converted
		}
	case "trim":
		out.Text = strings.TrimSpace(s)
	case "upper":
		out.Text = strings.ToUpper(s)
		out.Numeric = false
	case "lower":
		out.Text = strings.ToLower(s)
		out.Numeric = false
	case "prefix":
		out.Text = step.Arg + s
		out.Numeric = false
	case "suffix":
		out.Text = s + step.Arg
		out.Numeric = false
	case "length":
		out.Text = fmt.Sprint(utf8.RuneCountInString(s))
		out.Numeric = true
	case "coalesce":
		if strings.TrimSpace(s) == "" {
			out.Text = step.Arg
			out.Display = step.Arg
			out.Numeric = false
		}
	case "split":
		out.Numeric = false
		if s == "" || ct.splitSep == "" || ct.splitIdx == 0 {
			if ct.splitSep == "" || ct.splitIdx == 0 {
				failed()
			}
			break
		}
		index := ct.splitIdx
		if index < 0 {
			index += strings.Count(s, ct.splitSep) + 2
		}
		out.Text = ""
		if index > 0 {
			for part := range strings.SplitSeq(s, ct.splitSep) {
				index--
				if index == 0 {
					out.Text = part
					break
				}
			}
		}
	case "substr":
		out.Numeric = false
		if ct.subStart < 1 {
			failed()
			break
		}
		if s == "" {
			break
		}
		runes := []rune(s)
		from := ct.subStart - 1
		if from >= len(runes) {
			out.Text = ""
		} else if !ct.subHasLen {
			out.Text = string(runes[from:])
		} else {
			to := min(from+ct.subLen, len(runes))
			out.Text = string(runes[from:to])
		}
	case "replace":
		parts := strings.SplitN(step.Arg, "=>", 2)
		if len(parts) == 2 {
			oldText, newText := parts[0], parts[1]
			const maxTransformBytes = 1 << 20
			if len(newText) > len(oldText) {
				hits := int64(strings.Count(s, oldText))
				if int64(len(s))+hits*int64(len(newText)-len(oldText)) > maxTransformBytes {
					failed()
					break
				}
			}
			out.Text = strings.ReplaceAll(s, oldText, newText)
		}
		out.Numeric = false
	case "year", "quarter", "month", "yearmonth", "week", "day", "weekday", "hour":
		out.Numeric = false
		if strings.TrimSpace(s) == "" {
			break
		}
		dateSource := s
		if src.Display != "" {
			dateSource = src.Display
		}
		value, ok := parseDate(dateSource)
		if ok {
			switch step.Op {
			case "year":
				out.Text = value.Format("2006")
			case "quarter":
				q := (int(value.Month())-1)/3 + 1
				out.Text = fmt.Sprintf("%04d-Q%d", value.Year(), q)
			case "month":
				out.Text = value.Format("01")
			case "yearmonth":
				out.Text = value.Format("2006-01")
			case "week":
				yr, wk := value.ISOWeek()
				out.Text = fmt.Sprintf("%04d-W%02d", yr, wk)
			case "day":
				out.Text = value.Format("2006-01-02")
			case "weekday":
				wd := int(value.Weekday())
				if wd == 0 {
					wd = 7
				}
				out.Text = strconv.Itoa(wd)
			case "hour":
				out.Text = value.Format("15")
			}
		} else {
			failed()
		}
	case "bucket":
		out.Numeric = false
		if strings.TrimSpace(s) == "" {
			break
		}
		if len(ct.buckets) == 0 {
			failed()
			break
		}
		d, ok := numericOrEmpty(src)
		if !ok {
			failed()
			break
		}
		if label, matched := matchBucket(d, ct.buckets); matched {
			out.Text = label
			out.Display = label
		} else {
			out.Text = ""
			out.Display = ""
		}
	case "number":
		out.Numeric = false
		if strings.TrimSpace(s) == "" || src.MissingCache {
			break
		}
		if d, ok := src.number(); ok {
			out.exact, out.Text, out.Numeric = d, decimalExact(d), true
		} else {
			failed()
		}
	case "abs", "multiply", "divide":
		d, ok := src.number()
		if !ok || (!src.Numeric && step.Op != "abs") {
			if strings.TrimSpace(s) != "" {
				failed()
			}
			out.Numeric = false
			break
		}
		if step.Op == "abs" {
			d = new(big.Rat).Abs(d)
		} else {
			factor := ct.factor
			if factor == nil {
				failed()
				break
			}
			if step.Op == "divide" {
				if factor.Sign() == 0 {
					failed()
					break
				}
				d = new(big.Rat).Quo(d, factor)
			} else {
				d = new(big.Rat).Mul(d, factor)
			}
		}
		if err := checkRational(d); err != nil {
			return Value{}, err
		}
		out.exact, out.Text, out.Numeric = d, decimalExact(d), true
	}
	if step.Op != "map_text" && !out.MissingCache && !out.ConversionFailed {
		out.Textual = !out.Numeric
	}
	if out.Numeric && out.exact == nil && out.exactState == exactStateUnset && out.Text == src.Text {
		out.exact = src.exact
		out.exactLo = src.exactLo
		out.exactHi = src.exactHi
		out.exactScale = src.exactScale
		out.exactState = src.exactState
	}
	return out, nil
}
func parseDate(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	for _, layout := range []string{
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04",
		"2006/01/02 15:04:05",
		"2006/01/02 15:04",
		"2006-01-02",
		"2006/01/02",
		"2006/1/2",
		"2006.01.02",
		"2006年1月2日",
		"2006-01",
		"2006/01",
		"2006",
	} {
		if v, e := time.ParseInLocation(layout, s, time.Local); e == nil {
			return v, true
		}
	}
	return time.Time{}, false
}
func numericOrEmpty(v Value) (*big.Rat, bool) {
	if !v.Numeric || v.MissingCache {
		return nil, false
	}
	return v.number()
}
func numericExactOrEmpty(v Value) (ExactNum, bool) {
	if !v.Numeric || v.MissingCache {
		return ExactNum{}, false
	}
	return v.exactNumber()
}
