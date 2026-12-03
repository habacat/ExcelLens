// Package sheetsql parses the SQL dialect used by workbook views
// and the online database browser. It never opens files or connections.
package sheetsql

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const PageSize = 100
const MaxFields = 128
const MaxOffset = 10_000_000
const MaxInValues = 64

type Identifier struct {
	Text            string
	Quoted          bool
	Qualifier       string
	QualifierQuoted bool
	Position        int // bound projection position; never accepted from SQL text
}

func (id Identifier) Wildcard() bool { return !id.Quoted && id.Text == "*" }

func (id Identifier) Matches(name string) bool {
	if id.Quoted {
		return id.Text == name
	}
	return strings.EqualFold(id.Text, name)
}

type Field struct {
	Identifier
	Function, Alias string
	Distinct        bool
	ImplicitAlias   bool
}

func (f Field) Label() string {
	if f.Alias != "" {
		return f.Alias
	}
	if f.Function != "" {
		if f.Distinct {
			return f.Function + "(DISTINCT " + f.Text + ")"
		}
		return f.Function + "(" + f.Text + ")"
	}
	return f.Text
}

type Literal struct{ Kind, Text string }
type Condition struct {
	Field    Identifier
	Function string
	Distinct bool
	Op       string
	Value    Literal
	Values   []Literal
}
type Sort struct {
	Field Identifier
	Desc  bool
}
type Assignment struct {
	Field Identifier
	Value Literal
}
type JoinKey struct{ Left, Right Identifier }
type Join struct {
	Table       Identifier
	Alias       string
	AliasQuoted bool
	Left        bool
	Right       bool
	Keys        []JoinKey
}

type Statement struct {
	Alias         string
	AliasQuoted   bool
	Distinct      bool
	Join          *Join
	Union         []Statement
	Command       string
	Table         Identifier
	Fields        []Field
	Where         []Condition
	Groups        []Identifier
	Having        []Condition
	Order         []Sort
	Set           []Assignment
	Limit, Offset int
}

func (s Statement) ReadOnly() bool { return s.Command == "SELECT" || s.Command == "DESCRIBE" }

// RefersTo binds the unquoted sheet shorthand to the current selection.
func (s Statement) RefersTo(table string) bool {
	if s.Table.Qualifier != "" {
		return false
	}
	return !s.Table.Quoted && s.Table.Matches("sheet") || s.Table.Matches(table)
}

type token struct {
	kind, value string
	pos         int
}
type parser struct {
	tokens []token
	i      int
	err    error
}

var number = regexp.MustCompile(`^[+-]?(?:[0-9]+(?:\.[0-9]*)?|\.[0-9]+)(?:[eE][+-]?[0-9]+)?`)

func lex(s string) ([]token, error) {
	if len(s) > 16*1024 || !utf8.ValidString(s) || strings.ContainsRune(s, 0) {
		return nil, fmt.Errorf("SQL exceeds 16 KiB or contains invalid text")
	}
	var out []token
	for i := 0; i < len(s); {
		start := i
		r, n := utf8.DecodeRuneInString(s[i:])
		if unicode.IsSpace(r) {
			i += n
			continue
		}
		kind, value := "symbol", ""
		switch {
		case r == '\'' || r == '"':
			quote := byte(r)
			i++
			var b strings.Builder
			for {
				j := strings.IndexByte(s[i:], quote)
				if j < 0 {
					return nil, fmt.Errorf("SQL at byte %d: unclosed quote", start+1)
				}
				b.WriteString(s[i : i+j])
				i += j + 1
				if i == len(s) || s[i] != quote {
					break
				}
				b.WriteByte(quote)
				i++
			}
			value = b.String()
			kind = "name"
			if quote == '\'' {
				kind = "text"
			}
		case unicode.IsLetter(r) || r == '_':
			i += n
			for i < len(s) {
				r, n = utf8.DecodeRuneInString(s[i:])
				if !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsMark(r) && r != '_' {
					break
				}
				i += n
			}
			kind, value = "word", s[start:i]
		case r == '-' && i+1 < len(s) && s[i+1] == '-':
			i += 2
			for i < len(s) && s[i] != '\n' {
				i++
			}
			continue
		case r == '/' && i+1 < len(s) && s[i+1] == '*':
			i += 2
			end := strings.Index(s[i:], "*/")
			if end < 0 {
				return nil, fmt.Errorf("SQL at byte %d: unclosed comment", start+1)
			}
			i += end + 2
			continue
		case r == '.' && (i+1 == len(s) || s[i+1] < '0' || s[i+1] > '9'):
			i++
			value = "."
		case strings.ContainsRune("+-0123456789.", r):
			value = number.FindString(s[i:])
			if value == "" {
				return nil, fmt.Errorf("SQL at byte %d: expected number", start+1)
			}
			kind = "number"
			i += len(value)
		case strings.ContainsRune("(),;*=!<>", r):
			i += n
			if i < len(s) && (r == '<' || r == '>' || r == '!') && (s[i] == '=' || r == '<' && s[i] == '>') {
				i++
			}
			value = s[start:i]
		default:
			return nil, fmt.Errorf("SQL at byte %d: unexpected %q", i+1, r)
		}
		out = append(out, token{kind, value, start + 1})
	}
	return append(out, token{kind: "end", pos: len(s) + 1}), nil
}
func (p *parser) peek() token { return p.tokens[p.i] }
func (p *parser) fail(msg string) {
	if p.err == nil {
		p.err = fmt.Errorf("SQL at byte %d: %s", p.peek().pos, msg)
	}
}
func (p *parser) take(s string) bool {
	t := p.peek()
	if p.err != nil || (t.kind != "word" && t.kind != "symbol") || !strings.EqualFold(t.value, s) {
		return false
	}
	p.i++
	return true
}
func (p *parser) need(s string) {
	if !p.take(s) {
		p.fail("expected " + s)
	}
}
func (p *parser) name() Identifier {
	t := p.peek()
	if (t.kind != "word" && t.kind != "name") || t.value == "" {
		p.fail("expected field or table name")
		return Identifier{}
	}
	p.i++
	return Identifier{Text: t.value, Quoted: t.kind == "name"}
}
func (p *parser) column() Identifier {
	id := p.name()
	if p.take(".") {
		qualifier := id
		id = p.name()
		id.Qualifier, id.QualifierQuoted = qualifier.Text, qualifier.Quoted
	}
	return id
}
func (p *parser) alias() (string, bool) {
	if p.take("AS") {
		id := p.name()
		return id.Text, id.Quoted
	}
	t := p.peek()
	if t.kind == "name" {
		id := p.name()
		return id.Text, true
	}
	if t.kind == "word" {
		switch strings.ToUpper(t.value) {
		case "INNER", "LEFT", "OUTER", "JOIN", "ON", "WHERE", "GROUP", "HAVING", "ORDER", "LIMIT", "OFFSET", "UNION", "RIGHT", "FULL", "CROSS", "AND":
			return "", false
		}
		id := p.name()
		return id.Text, false
	}
	return "", false
}
func (p *parser) source(s *Statement) {
	s.Table = p.column()
	s.Alias, s.AliasQuoted = p.alias()
	left := p.take("LEFT")
	right := false
	inner := false
	if left {
		p.take("OUTER")
	} else if p.take("RIGHT") {
		right = true
		p.take("OUTER")
	} else {
		inner = p.take("INNER")
	}
	if left || right || inner {
		p.need("JOIN")
	} else if !p.take("JOIN") {
		return
	}
	j := &Join{Left: left, Right: right, Table: p.column()}
	j.Alias, j.AliasQuoted = p.alias()
	p.need("ON")
	for {
		a := p.column()
		p.need("=")
		b := p.column()
		j.Keys = append(j.Keys, JoinKey{a, b})
		if len(j.Keys) > 4 {
			p.fail("JOIN accepts up to four equality keys")
		}
		if !p.take("AND") {
			break
		}
	}
	s.Join = j
}
func (p *parser) selectCore() Statement {
	s := Statement{Command: "SELECT", Limit: -1}
	if p.take("DISTINCT") {
		s.Distinct = true
	}
	s.Fields = p.fields()
	p.need("FROM")
	p.source(&s)
	if p.take("WHERE") {
		s.Where = p.conditions(false)
	}
	if p.take("GROUP") {
		p.need("BY")
		s.Groups = p.names()
	}
	if p.take("HAVING") {
		s.Having = p.conditions(true)
	}
	p.checkSize(s)
	return s
}
func (p *parser) checkSize(s Statement) {
	if len(s.Fields) > MaxFields || len(s.Set) > MaxFields || len(s.Groups) > 8 || len(s.Order) > 8 || len(s.Where) > 16 || len(s.Having) > 16 {
		p.fail("too many fields or conditions")
	}
	for _, f := range s.Fields {
		if f.Wildcard() && f.Function == "" && (len(s.Fields) != 1 || f.Alias != "") {
			p.fail("select * on its own")
		}
	}
}
func (p *parser) literal() Literal {
	t := p.peek()
	if t.kind == "text" || t.kind == "number" {
		p.i++
		return Literal{t.kind, t.value}
	}
	if p.take("NULL") {
		return Literal{Kind: "null"}
	}
	if p.take("TRUE") {
		return Literal{"boolean", "true"}
	}
	if p.take("FALSE") {
		return Literal{"boolean", "false"}
	}
	p.fail("expected a quoted string, number, TRUE, FALSE or NULL")
	return Literal{}
}
func (p *parser) bound(max int) int {
	t := p.peek()
	n, e := strconv.Atoi(t.value)
	if t.kind != "number" || e != nil || n < 0 || n > max {
		p.fail(fmt.Sprintf("expected integer 0..%d", max))
		return 0
	}
	p.i++
	return n
}
func (p *parser) names() []Identifier {
	var v []Identifier
	for {
		v = append(v, p.column())
		if !p.take(",") {
			return v
		}
	}
}
func (p *parser) fields() []Field {
	var fields []Field
	for {
		var f Field
		if p.take("*") {
			f.Identifier = Identifier{Text: "*"}
		} else {
			t := p.peek()
			f.Identifier = p.column()
			if p.take("(") {
				f.Function = strings.ToUpper(f.Text)
				switch f.Function {
				case "COUNT", "SUM", "AVG", "MIN", "MAX":
				default:
					p.fail("unknown aggregate")
				}
				if t.kind != "word" || f.Qualifier != "" {
					p.fail("expected aggregate")
				}
				if p.take("DISTINCT") {
					if f.Function != "COUNT" {
						p.fail("DISTINCT is only supported in COUNT")
					}
					f.Distinct = true
					f.Identifier = p.column()
				} else if p.take("*") {
					f.Identifier = Identifier{Text: "*"}
					if f.Function != "COUNT" {
						p.fail("only COUNT accepts *")
					}
				} else {
					f.Identifier = p.column()
				}
				p.need(")")
			}
		}
		if p.take("AS") {
			f.Alias = p.name().Text
		}
		fields = append(fields, f)
		if !p.take(",") {
			return fields
		}
	}
}
func (p *parser) conditions(allowAgg bool) []Condition {
	var v []Condition
	for {
		t0 := p.peek()
		c := Condition{Field: p.column()}
		if allowAgg && p.take("(") {
			c.Function = strings.ToUpper(c.Field.Text)
			switch c.Function {
			case "COUNT", "SUM", "AVG", "MIN", "MAX":
			default:
				p.fail("unknown aggregate")
			}
			if t0.kind != "word" || c.Field.Qualifier != "" {
				p.fail("expected aggregate")
			}
			if p.take("DISTINCT") {
				if c.Function != "COUNT" {
					p.fail("DISTINCT is only supported in COUNT")
				}
				c.Distinct = true
				c.Field = p.column()
			} else if p.take("*") {
				c.Field = Identifier{Text: "*"}
				if c.Function != "COUNT" {
					p.fail("only COUNT accepts *")
				}
			} else {
				c.Field = p.column()
			}
			p.need(")")
		}
		if p.take("IS") {
			c.Op = "IS NULL"
			if p.take("NOT") {
				c.Op = "IS NOT NULL"
			}
			p.need("NULL")
		} else {
			neg := p.take("NOT")
			switch {
			case p.take("IN"):
				c.Op = "IN"
				if neg {
					c.Op = "NOT IN"
				}
				p.need("(")
				for {
					c.Values = append(c.Values, p.literal())
					if len(c.Values) > MaxInValues {
						p.fail("IN accepts up to 64 values")
					}
					if !p.take(",") {
						break
					}
				}
				p.need(")")
			case p.take("BETWEEN"):
				c.Op = "BETWEEN"
				if neg {
					c.Op = "NOT BETWEEN"
				}
				lo := p.literal()
				p.need("AND")
				hi := p.literal()
				if lo.Kind == "null" || hi.Kind == "null" {
					p.fail("BETWEEN bounds cannot be NULL")
				}
				if lo.Kind != hi.Kind {
					p.fail("BETWEEN bounds must have the same type")
				}
				c.Values = []Literal{lo, hi}
			case p.take("LIKE"):
				c.Op = "LIKE"
				if neg {
					c.Op = "NOT LIKE"
				}
				c.Value = p.literal()
				if c.Value.Kind != "text" {
					p.fail("LIKE requires a quoted string pattern")
				}
			case neg:
				p.fail("expected IN, BETWEEN or LIKE after NOT")
			default:
				t := p.peek()
				switch t.value {
				case "=", "<>", "!=", "<", "<=", ">", ">=":
					p.need(t.value)
					c.Op = t.value
				default:
					p.fail("expected comparison or IS NULL")
				}
				c.Value = p.literal()
				if c.Value.Kind == "null" {
					p.fail("use IS NULL or IS NOT NULL")
				}
			}
		}
		v = append(v, c)
		if !p.take("AND") {
			return v
		}
	}
}
func Parse(input string) (Statement, error) {
	tokens, err := lex(input)
	if err != nil {
		return Statement{}, err
	}
	p := parser{tokens: tokens}
	s := Statement{Limit: -1}
	switch {
	case p.take("DESCRIBE"), p.take("DESC"):
		s.Command = "DESCRIBE"
		s.Table = p.column()
	case p.take("SELECT"):
		s = p.selectCore()
		for p.take("UNION") {
			p.need("ALL")
			p.need("SELECT")
			s.Union = append(s.Union, p.selectCore())
			if len(s.Union) > 15 {
				p.fail("UNION ALL accepts up to 16 inputs")
			}
		}
	case p.take("UPDATE"):
		s.Command = "UPDATE"
		s.Table = p.name()
		p.need("SET")
		for {
			f := p.name()
			p.need("=")
			s.Set = append(s.Set, Assignment{f, p.literal()})
			if !p.take(",") {
				break
			}
		}
	case p.take("INSERT"):
		s.Command = "INSERT"
		p.need("INTO")
		s.Table = p.name()
		p.need("(")
		names := p.names()
		p.need(")")
		p.need("VALUES")
		p.need("(")
		for i, n := range names {
			if i > 0 {
				p.need(",")
			}
			s.Set = append(s.Set, Assignment{n, p.literal()})
		}
		p.need(")")
	case p.take("DELETE"):
		s.Command = "DELETE"
		p.need("FROM")
		s.Table = p.name()
	default:
		p.fail("expected SELECT, DESCRIBE, INSERT, UPDATE or DELETE")
	}
	if (s.Command == "UPDATE" || s.Command == "DELETE") && p.take("WHERE") {
		s.Where = p.conditions(false)
	}
	if (s.Command == "UPDATE" || s.Command == "DELETE") && len(s.Where) == 0 {
		p.fail("WHERE is required for edits")
	}
	if s.Command == "SELECT" {
		if p.take("ORDER") {
			p.need("BY")
			for {
				o := Sort{Field: p.column()}
				if p.take("DESC") {
					o.Desc = true
				} else {
					p.take("ASC")
				}
				s.Order = append(s.Order, o)
				if !p.take(",") {
					break
				}
			}
		}
		if p.take("LIMIT") {
			s.Limit = p.bound(MaxOffset)
		}
		if p.take("OFFSET") {
			s.Offset = p.bound(MaxOffset)
		}
	}
	p.take(";")
	if p.peek().kind != "end" {
		p.fail("unexpected clause or second statement")
	}
	p.checkSize(s)
	return s, p.err
}

// Window returns the first row and number to fetch, including at most one
// lookahead row to determine whether another page exists within LIMIT.
func (s Statement) Window(page int) (int, int, error) {
	if page < 0 || page > MaxOffset/PageSize || s.Offset+page*PageSize > MaxOffset {
		return 0, 0, fmt.Errorf("page offset exceeds %d", MaxOffset)
	}
	n := PageSize + 1
	if s.Limit >= 0 {
		n = max(0, min(n, s.Limit-page*PageSize))
	}
	return s.Offset + page*PageSize, n, nil
}
