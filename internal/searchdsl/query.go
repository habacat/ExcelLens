// Package searchdsl parses an offline, read-only, row-oriented query language.
// It never evaluates Excel formulas, executes SQL, or performs filesystem access.
// Numeric comparisons use exact rational arithmetic and RE2 bounds regex work.
package searchdsl

import (
	"math"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const MaxQueryLength = 2048

type Cell struct {
	Column       int
	Display      string
	Raw          string
	Formula      string
	Numeric      bool
	MissingCache bool
}

type Row struct {
	Sheet string
	Cells map[int]Cell
}

type node interface {
	eval(Row, *Schema) bool
	columns(*Schema, map[int]struct{})
	allColumns() bool
}

type andNode struct{ a, b node }
type orNode struct{ a, b node }
type notNode struct{ inner node }

func (n andNode) eval(r Row, s *Schema) bool            { return n.a.eval(r, s) && n.b.eval(r, s) }
func (n orNode) eval(r Row, s *Schema) bool             { return n.a.eval(r, s) || n.b.eval(r, s) }
func (n notNode) eval(r Row, s *Schema) bool            { return !n.inner.eval(r, s) }
func (n andNode) columns(s *Schema, c map[int]struct{}) { n.a.columns(s, c); n.b.columns(s, c) }
func (n orNode) columns(s *Schema, c map[int]struct{})  { n.a.columns(s, c); n.b.columns(s, c) }
func (n notNode) columns(s *Schema, c map[int]struct{}) { n.inner.columns(s, c) }
func (n andNode) allColumns() bool                      { return n.a.allColumns() || n.b.allColumns() }
func (n orNode) allColumns() bool                       { return n.a.allColumns() || n.b.allColumns() }
func (n notNode) allColumns() bool                      { return n.inner.allColumns() }

type pred struct {
	field, op   string
	args        []string
	lowerArg0   string
	asciiLower0 bool
	needDotI0   bool
	needKelvin0 bool
	regex       *regexp.Regexp
	nums        []*big.Rat
	floatNums   []float64
	hasFloat    []bool
	trimmedArgs []string
	dates       []*time.Time
}

func (n pred) allColumns() bool {
	return n.field == "" || n.field == "value" || n.field == "raw" || n.field == "formula"
}

func (n pred) columns(s *Schema, c map[int]struct{}) {
	if n.allColumns() || n.field == "sheet" {
		return
	}
	if col, ok := s.resolve(n.field); ok {
		c[col] = struct{}{}
	}
}

// validDecimalString checks the exact grammar ^[+-]?(?:\d+(?:\.\d*)?|\.\d+)(?:[eE]([+-]?\d{1,3}))?$
// with length <= 128 and exponent in [-308, 308], avoiding RE2 and slice allocations.
func validDecimalString(s string) bool {
	n := len(s)
	if n == 0 || n > 128 {
		return false
	}
	i := 0
	if s[0] == '+' || s[0] == '-' {
		i = 1
	}
	if i >= n {
		return false
	}
	intDigits := 0
	for i < n && s[i] >= '0' && s[i] <= '9' {
		intDigits++
		i++
	}
	fracDigits := 0
	if i < n && s[i] == '.' {
		i++
		for i < n && s[i] >= '0' && s[i] <= '9' {
			fracDigits++
			i++
		}
	}
	if intDigits == 0 && fracDigits == 0 {
		return false
	}
	if i == n {
		return true
	}
	if s[i] != 'e' && s[i] != 'E' {
		return false
	}
	i++
	if i >= n {
		return false
	}
	negExp := false
	switch s[i] {
	case '+':
		i++
	case '-':
		negExp = true
		i++
	}
	expDigits := 0
	exp := 0
	for i < n && s[i] >= '0' && s[i] <= '9' {
		expDigits++
		if expDigits > 3 {
			return false
		}
		exp = exp*10 + int(s[i]-'0')
		i++
	}
	if expDigits == 0 || i != n {
		return false
	}
	if negExp {
		exp = -exp
	}
	return exp >= -308 && exp <= 308
}

func numeric(s string) (*big.Rat, bool) {
	s = strings.TrimSpace(s)
	if !validDecimalString(s) {
		return nil, false
	}
	v, ok := new(big.Rat).SetString(s)
	if !ok {
		return nil, false
	}
	return v, true
}

func date(s string) (time.Time, bool) {
	d, e := time.Parse("2006-01-02", strings.TrimSpace(s))
	return d, e == nil
}

func evalOrderCmp(cmp int, op string) bool {
	switch op {
	case "=":
		return cmp == 0
	case "!=":
		return cmp != 0
	case ">":
		return cmp > 0
	case ">=":
		return cmp >= 0
	case "<":
		return cmp < 0
	case "<=":
		return cmp <= 0
	default:
		return false
	}
}

func makePred(field, op string, args []string) pred {
	p := pred{field: field, op: op, args: args}
	if len(args) > 0 {
		lo := strings.ToLower(args[0])
		p.lowerArg0 = lo
		ascii := true
		for i := 0; i < len(lo); i++ {
			if lo[i] >= 0x80 {
				ascii = false
				break
			}
		}
		p.asciiLower0 = ascii
		if ascii {
			p.needDotI0 = strings.IndexByte(lo, 'i') >= 0
			p.needKelvin0 = strings.IndexByte(lo, 'k') >= 0
		}
	}
	switch op {
	case "=", "!=", ">", ">=", "<", "<=", "in", "between":
		p.nums = make([]*big.Rat, len(args))
		p.floatNums = make([]float64, len(args))
		p.hasFloat = make([]bool, len(args))
		p.trimmedArgs = make([]string, len(args))
		p.dates = make([]*time.Time, len(args))
		for i, v := range args {
			trimmed := strings.TrimSpace(v)
			p.trimmedArgs[i] = trimmed
			if n, ok := numeric(trimmed); ok {
				p.nums[i] = n
				if f, err := strconv.ParseFloat(trimmed, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
					p.floatNums[i] = f
					p.hasFloat[i] = true
				}
			}
			if d, ok := date(v); ok {
				dd := d
				p.dates[i] = &dd
			}
		}
	}
	return p
}

func containsFoldLower(value, lowerNeedle string, ascii, needDotI, needKelvin bool) bool {
	n := len(lowerNeedle)
	if n == 0 {
		return true
	}
	if !ascii {
		return strings.Contains(strings.ToLower(value), lowerNeedle)
	}
	if len(value) < n {
		return false
	}
	first := lowerNeedle[0]
	limit := len(value) - n
	if first < 'a' || first > 'z' {
		for pos := 0; pos <= limit; {
			idx := strings.IndexByte(value[pos:limit+1], first)
			if idx < 0 {
				break
			}
			cand := pos + idx
			if matchFoldASCII(value[cand:cand+n], lowerNeedle) {
				return true
			}
			pos = cand + 1
		}
	} else {
		hi := first - ('a' - 'A')
		for pos := 0; pos <= limit; {
			sub := value[pos : limit+1]
			idx := strings.IndexByte(sub, first)
			hiLimit := len(sub)
			if idx >= 0 {
				hiLimit = idx
			}
			if hiIdx := strings.IndexByte(sub[:hiLimit], hi); hiIdx >= 0 {
				idx = hiIdx
			}
			if idx < 0 {
				break
			}
			cand := pos + idx
			if n == 1 || matchFoldASCII(value[cand:cand+n], lowerNeedle) {
				return true
			}
			pos = cand + 1
		}
	}
	if needDotI && strings.Contains(value, "\xc4\xb0") {
		return strings.Contains(strings.ToLower(value), lowerNeedle)
	}
	if needKelvin && strings.Contains(value, "\xe2\x84\xaa") {
		return strings.Contains(strings.ToLower(value), lowerNeedle)
	}
	return false
}

func matchFoldASCII(s, lowerNeedle string) bool {
	for i := 0; i < len(lowerNeedle); i++ {
		c := s[i]
		n := lowerNeedle[i]
		if c != n {
			if c < 'A' || c > 'Z' || c+('a'-'A') != n {
				return false
			}
		}
	}
	return true
}

func matchCmp(c Cell, v, trimmedV string, argNum *big.Rat, argFloat float64, hasArgFloat bool, argDate *time.Time, op string) bool {
	if argNum != nil && c.Numeric && !c.MissingCache {
		raw := strings.TrimSpace(c.Raw)
		if !validDecimalString(raw) {
			return false
		}
		// IEEE 754 strconv.ParseFloat is monotonic, so a strict float64
		// inequality proves the exact rational order without allocating big.Rat.
		if hasArgFloat {
			if cf, err := strconv.ParseFloat(raw, 64); err == nil && !math.IsNaN(cf) && !math.IsInf(cf, 0) {
				if cf < argFloat {
					return evalOrderCmp(-1, op)
				}
				if cf > argFloat {
					return evalOrderCmp(1, op)
				}
				if raw == trimmedV {
					return evalOrderCmp(0, op)
				}
			}
		}
		n, ok := new(big.Rat).SetString(raw)
		if !ok {
			return false
		}
		return evalOrderCmp(n.Cmp(argNum), op)
	}
	if argDate != nil {
		val, ok := date(c.Display)
		if !ok {
			val, ok = date(c.Raw)
		}
		if !ok {
			return false
		}
		cmp := 0
		if val.Before(*argDate) {
			cmp = -1
		} else if val.After(*argDate) {
			cmp = 1
		}
		return evalOrderCmp(cmp, op)
	}
	// Exact text equality is case-insensitive; ordered text comparisons are
	// deliberately unsupported rather than silently sorting formatted values.
	if op == "=" {
		return strings.EqualFold(c.Display, v) || strings.EqualFold(c.Raw, v)
	}
	if op == "!=" {
		return !strings.EqualFold(c.Display, v) && !strings.EqualFold(c.Raw, v)
	}
	return false
}

func (n pred) eval(r Row, s *Schema) bool {
	if n.field == "sheet" {
		return compareString(r.Sheet, n)
	}
	if n.field == "formula" || n.field == "raw" || n.field == "value" || n.field == "" {
		for _, c := range r.Cells {
			selected := c
			if n.field == "formula" {
				selected.Display = c.Formula
				selected.Raw = c.Formula
				selected.Numeric = false
			}
			if n.field == "raw" {
				selected.Display = c.Raw
				selected.Numeric = false
			}
			if matchesCell(selected, n) {
				return true
			}
		}
		return false
	}
	col, ok := s.resolve(n.field)
	if !ok {
		return false
	}
	c, ok := r.Cells[col]
	if !ok {
		return matchesCell(Cell{}, n)
	}
	return matchesCell(c, n)
}

func compareString(v string, n pred) bool { return matchesCell(Cell{Display: v, Raw: v}, n) }

func matchesCell(c Cell, n pred) bool {
	text := c.Display
	if text == "" {
		text = c.Raw
	}
	switch n.op {
	case "term", ":":
		return containsFoldLower(text, n.lowerArg0, n.asciiLower0, n.needDotI0, n.needKelvin0)
	case "=", "!=", ">", ">=", "<", "<=":
		var argNum *big.Rat
		var argFloat float64
		var hasArgFloat bool
		var trimmedV string
		var argDate *time.Time
		if len(n.nums) > 0 {
			argNum = n.nums[0]
			argFloat = n.floatNums[0]
			hasArgFloat = n.hasFloat[0]
			trimmedV = n.trimmedArgs[0]
		}
		if len(n.dates) > 0 {
			argDate = n.dates[0]
		}
		return matchCmp(c, n.args[0], trimmedV, argNum, argFloat, hasArgFloat, argDate, n.op)
	case "regex":
		return n.regex != nil && n.regex.MatchString(text)
	case "empty":
		return c.Display == "" && c.Raw == "" && !c.MissingCache
	case "notempty":
		return c.Display != "" || c.Raw != ""
	case "in":
		for i, value := range n.args {
			var argNum *big.Rat
			var argFloat float64
			var hasArgFloat bool
			var trimmedV string
			var argDate *time.Time
			if i < len(n.nums) {
				argNum = n.nums[i]
				argFloat = n.floatNums[i]
				hasArgFloat = n.hasFloat[i]
				trimmedV = n.trimmedArgs[i]
			}
			if i < len(n.dates) {
				argDate = n.dates[i]
			}
			if matchCmp(c, value, trimmedV, argNum, argFloat, hasArgFloat, argDate, "=") {
				return true
			}
		}
		return false
	case "between":
		if len(n.args) != 2 {
			return false
		}
		var loNum, hiNum *big.Rat
		var loFloat, hiFloat float64
		var hasLoFloat, hasHiFloat bool
		var loTrim, hiTrim string
		var loDate, hiDate *time.Time
		if len(n.nums) == 2 {
			loNum, hiNum = n.nums[0], n.nums[1]
			loFloat, hiFloat = n.floatNums[0], n.floatNums[1]
			hasLoFloat, hasHiFloat = n.hasFloat[0], n.hasFloat[1]
			loTrim, hiTrim = n.trimmedArgs[0], n.trimmedArgs[1]
		}
		if len(n.dates) == 2 {
			loDate, hiDate = n.dates[0], n.dates[1]
		}
		return matchCmp(c, n.args[0], loTrim, loNum, loFloat, hasLoFloat, loDate, ">=") &&
			matchCmp(c, n.args[1], hiTrim, hiNum, hiFloat, hasHiFloat, hiDate, "<=")
	}
	return false
}
