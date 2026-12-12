package searchdsl

import (
	"fmt"
	"strings"
)

func isValueOperator(kind string) bool {
	switch kind {
	case ":", "=", "!=", ">", ">=", "<", "<=", "~", "IN", "BETWEEN", "IS":
		return true
	}
	return false
}

// ParseValue compiles the row language for one displayed checklist option.
// Operators may omit "value"; predicates never read other cells or formulas.
func ParseValue(source string) (func(string) bool, error) {
	q, err := parse(source, true)
	if err != nil {
		return nil, err
	}
	return valueMatcher(q.root)
}

func valueMatcher(n node) (func(string) bool, error) {
	switch x := n.(type) {
	case andNode:
		return combineValues(x.a, x.b, true)
	case orNode:
		return combineValues(x.a, x.b, false)
	case notNode:
		match, err := valueMatcher(x.inner)
		if err != nil {
			return nil, err
		}
		return func(s string) bool { return !match(s) }, nil
	case pred:
		// Equality and IN compare labels, not numbers: 001 and 1 are
		// distinct options. Only explicit ordering opts into comparison.
		ordered := x.op == "between" || x.op == ">" || x.op == ">=" || x.op == "<" || x.op == "<="
		if !ordered {
			// Even ISO-shaped labels must obey exact text equality/inequality.
			x.dates = nil
		} else {
			for i, arg := range x.args {
				if x.dates[i] == nil && (x.nums[i] == nil || paddedID(arg)) {
					return nil, fmt.Errorf("比较条件需要十进制数或 YYYY-MM-DD 日期：%q", arg)
				}
				if i > 0 && (x.dates[i] == nil) != (x.dates[0] == nil) {
					return nil, fmt.Errorf("BETWEEN 两端应同为数字或日期")
				}
			}
		}
		return func(s string) bool {
			return matchesCell(Cell{Display: s, Raw: s, Numeric: ordered && !paddedID(s)}, x)
		}, nil
	default:
		return nil, fmt.Errorf("无效的列选项搜索条件")
	}
}

func combineValues(a, b node, and bool) (func(string) bool, error) {
	left, err := valueMatcher(a)
	if err != nil {
		return nil, err
	}
	right, err := valueMatcher(b)
	if err != nil {
		return nil, err
	}
	if and {
		return func(s string) bool { return left(s) && right(s) }, nil
	}
	return func(s string) bool { return left(s) || right(s) }, nil
}

func paddedID(s string) bool {
	s = strings.TrimSpace(s)
	if len(s) > 0 && (s[0] == '+' || s[0] == '-') {
		s = s[1:]
	}
	return len(s) > 1 && s[0] == '0' && s[1] >= '0' && s[1] <= '9'
}
