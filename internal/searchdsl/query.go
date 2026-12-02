// Package searchdsl parses an offline, read-only, row-oriented query language.
// It never evaluates Excel formulas, executes SQL, or performs filesystem access.
// Numeric comparisons use exact rational arithmetic and RE2 bounds regex work.
package searchdsl

import (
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
	field, op string
	args      []string
	regex     *regexp.Regexp
	nums      []*big.Rat
	dates     []*time.Time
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

var decimalNumericRe = regexp.MustCompile(`^[+-]?(?:\d+(?:\.\d*)?|\.\d+)(?:[eE]([+-]?\d{1,3}))?$`)

func numeric(s string) (*big.Rat, bool) {
	s = strings.TrimSpace(s)
	if len(s) == 0 || len(s) > 128 {
		return nil, false
	}
	match := decimalNumericRe.FindStringSubmatch(s)
	if match == nil {
		return nil, false
	}
	if match[1] != "" {
		exp, err := strconv.Atoi(match[1])
		if err != nil || exp > 308 || exp < -308 {
			return nil, false
		}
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
	switch op {
	case "=", "!=", ">", ">=", "<", "<=", "in", "between":
		p.nums = make([]*big.Rat, len(args))
		p.dates = make([]*time.Time, len(args))
		for i, v := range args {
			if n, ok := numeric(v); ok {
				p.nums[i] = n
			}
			if d, ok := date(v); ok {
				dd := d
				p.dates[i] = &dd
			}
		}
	}
	return p
}

func matchCmp(c Cell, v string, argNum *big.Rat, argDate *time.Time, op string) bool {
	if argNum != nil && c.Numeric && !c.MissingCache {
		n, ok := numeric(c.Raw)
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
		return strings.Contains(strings.ToLower(text), strings.ToLower(n.args[0]))
	case "=", "!=", ">", ">=", "<", "<=":
		var argNum *big.Rat
		var argDate *time.Time
		if len(n.nums) > 0 {
			argNum = n.nums[0]
		}
		if len(n.dates) > 0 {
			argDate = n.dates[0]
		}
		return matchCmp(c, n.args[0], argNum, argDate, n.op)
	case "regex":
		return n.regex != nil && n.regex.MatchString(text)
	case "empty":
		return c.Display == "" && c.Raw == "" && !c.MissingCache
	case "notempty":
		return c.Display != "" || c.Raw != ""
	case "in":
		for i, value := range n.args {
			var argNum *big.Rat
			var argDate *time.Time
			if i < len(n.nums) {
				argNum = n.nums[i]
			}
			if i < len(n.dates) {
				argDate = n.dates[i]
			}
			if matchCmp(c, value, argNum, argDate, "=") {
				return true
			}
		}
		return false
	case "between":
		if len(n.args) != 2 {
			return false
		}
		var loNum, hiNum *big.Rat
		var loDate, hiDate *time.Time
		if len(n.nums) == 2 {
			loNum, hiNum = n.nums[0], n.nums[1]
		}
		if len(n.dates) == 2 {
			loDate, hiDate = n.dates[0], n.dates[1]
		}
		return matchCmp(c, n.args[0], loNum, loDate, ">=") && matchCmp(c, n.args[1], hiNum, hiDate, "<=")
	}
	return false
}
