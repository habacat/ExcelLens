package analysis

import (
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	MaxExprBytes = 512
	MaxExprNodes = 128
	MaxExprDepth = 24
)

type exprTokKind uint8

const (
	tokEOF exprTokKind = iota
	tokNum
	tokStr
	tokIdent
	tokField
	tokLParen
	tokRParen
	tokComma
	tokPlus
	tokMinus
	tokStar
	tokSlash
	tokAmp
	tokEq
	tokNeq
	tokLt
	tokLte
	tokGt
	tokGte
	tokAnd
	tokOr
	tokNot
)

type exprToken struct {
	start, end int // original byte range of field tokens
	kind       exprTokKind
	text       string
}

func tokenizeExpr(src string) ([]exprToken, error) {
	if len(src) > MaxExprBytes {
		return nil, fmt.Errorf("表达式长度不能超过 %d 字节", MaxExprBytes)
	}
	if !utf8.ValidString(src) {
		return nil, errors.New("表达式包含无效字符")
	}
	var out []exprToken
	i := 0
	for i < len(src) {
		c := src[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			i++
			continue
		}
		switch c {
		case '(':
			out = append(out, exprToken{kind: tokLParen, text: "("})
			i++
		case ')':
			out = append(out, exprToken{kind: tokRParen, text: ")"})
			i++
		case ',':
			out = append(out, exprToken{kind: tokComma, text: ","})
			i++
		case '+':
			out = append(out, exprToken{kind: tokPlus, text: "+"})
			i++
		case '-':
			out = append(out, exprToken{kind: tokMinus, text: "-"})
			i++
		case '*':
			out = append(out, exprToken{kind: tokStar, text: "*"})
			i++
		case '/':
			out = append(out, exprToken{kind: tokSlash, text: "/"})
			i++
		case '&':
			if i+1 < len(src) && src[i+1] == '&' {
				out = append(out, exprToken{kind: tokAnd, text: "&&"})
				i += 2
			} else {
				out = append(out, exprToken{kind: tokAmp, text: "&"})
				i++
			}
		case '|':
			if i+1 < len(src) && src[i+1] == '|' {
				out = append(out, exprToken{kind: tokOr, text: "||"})
				i += 2
			} else {
				return nil, errors.New("表达式语法无效：不支持单个 |")
			}
		case '=':
			if i+1 < len(src) && src[i+1] == '=' {
				i += 2
			} else {
				i++
			}
			out = append(out, exprToken{kind: tokEq, text: "="})
		case '!':
			if i+1 < len(src) && src[i+1] == '=' {
				out = append(out, exprToken{kind: tokNeq, text: "!="})
				i += 2
			} else {
				out = append(out, exprToken{kind: tokNot, text: "!"})
				i++
			}
		case '<':
			if i+1 < len(src) && src[i+1] == '=' {
				out = append(out, exprToken{kind: tokLte, text: "<="})
				i += 2
			} else if i+1 < len(src) && src[i+1] == '>' {
				out = append(out, exprToken{kind: tokNeq, text: "<>"})
				i += 2
			} else {
				out = append(out, exprToken{kind: tokLt, text: "<"})
				i++
			}
		case '>':
			if i+1 < len(src) && src[i+1] == '=' {
				out = append(out, exprToken{kind: tokGte, text: ">="})
				i += 2
			} else {
				out = append(out, exprToken{kind: tokGt, text: ">"})
				i++
			}
		case '[':
			start := i + 1
			end := strings.IndexByte(src[start:], ']')
			if end <= 0 {
				return nil, errors.New("字段引用缺少闭合 ] 或字段标识为空")
			}
			id := strings.TrimSpace(src[start : start+end])
			if id == "" || len(id) > 72 {
				return nil, errors.New("字段引用标识无效")
			}
			for j := 0; j < len(id); j++ {
				ch := id[j]
				if !isIdentPart(ch) && ch != '-' {
					return nil, fmt.Errorf("字段引用包含非法字符：%s", id)
				}
			}
			out = append(out, exprToken{kind: tokField, text: id, start: i, end: start + end + 1})
			i = start + end + 1
		case '"', '\'':
			quote := c
			i++
			var sb strings.Builder
			closed := false
			for i < len(src) {
				ch := src[i]
				if ch == '\\' && i+1 < len(src) {
					next := src[i+1]
					switch next {
					case 'n':
						sb.WriteByte('\n')
					case 't':
						sb.WriteByte('\t')
					case '\\', '"', '\'':
						sb.WriteByte(next)
					default:
						sb.WriteByte(next)
					}
					i += 2
					continue
				}
				if ch == quote {
					i++
					closed = true
					break
				}
				sb.WriteByte(ch)
				i++
			}
			if !closed {
				return nil, errors.New("表达式字符串缺少闭合引号")
			}
			out = append(out, exprToken{kind: tokStr, text: sb.String()})
		default:
			if c >= '0' && c <= '9' || (c == '.' && i+1 < len(src) && src[i+1] >= '0' && src[i+1] <= '9') {
				start := i
				dot := false
				for i < len(src) {
					ch := src[i]
					if ch >= '0' && ch <= '9' {
						i++
					} else if ch == '.' && !dot {
						dot = true
						i++
					} else {
						break
					}
				}
				if i < len(src) && (src[i] == 'e' || src[i] == 'E') {
					j := i + 1
					if j < len(src) && (src[j] == '+' || src[j] == '-') {
						j++
					}
					digits := j
					for j < len(src) && src[j] >= '0' && src[j] <= '9' {
						j++
					}
					if j > digits {
						i = j
					}
				}
				out = append(out, exprToken{kind: tokNum, text: src[start:i]})
			} else if isIdentStart(c) {
				start := i
				for i < len(src) && isIdentPart(src[i]) {
					i++
				}
				word := src[start:i]
				upper := strings.ToUpper(word)
				switch upper {
				case "AND":
					out = append(out, exprToken{kind: tokAnd, text: upper})
				case "OR":
					out = append(out, exprToken{kind: tokOr, text: upper})
				case "NOT":
					out = append(out, exprToken{kind: tokNot, text: upper})
				default:
					out = append(out, exprToken{kind: tokIdent, text: upper})
				}
			} else {
				r, _ := utf8.DecodeRuneInString(src[i:])
				if unicode.IsSpace(r) {
					i += utf8.RuneLen(r)
					continue
				}
				return nil, fmt.Errorf("表达式包含无法识别的字符：%q", r)
			}
		}
	}
	out = append(out, exprToken{kind: tokEOF})
	return out, nil
}

func isIdentStart(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_'
}

func isIdentPart(c byte) bool {
	return isIdentStart(c) || c >= '0' && c <= '9'
}

type exprNodeKind uint8

const (
	nodeNum exprNodeKind = iota
	nodeStr
	nodeBool
	nodeField
	nodeAggCall
	nodeUnary
	nodeBinary
	nodeFunc
)

type aggRef struct {
	field string
	agg   string
}

type exprNode struct {
	kind  exprNodeKind
	num   *big.Rat
	str   string
	b     bool
	op    exprTokKind
	agg   aggRef
	slot  int // bound by compileMetrics for aggregate formulas
	left  *exprNode
	right *exprNode
	args  []*exprNode
}

type exprParser struct {
	tokens    []exprToken
	pos       int
	nodes     int
	depth     int
	aggregate bool // true for Metric.Formula, false for row Transform.Op == "expr"
	fieldSet  map[string]bool
	aggRefs   []*exprNode
}

func (p *exprParser) peek() exprToken {
	if p.pos >= len(p.tokens) {
		return exprToken{kind: tokEOF}
	}
	return p.tokens[p.pos]
}

func (p *exprParser) next() exprToken {
	tok := p.peek()
	if p.pos < len(p.tokens) {
		p.pos++
	}
	return tok
}

func (p *exprParser) newNode(n exprNode) (*exprNode, error) {
	p.nodes++
	if p.nodes > MaxExprNodes {
		return nil, fmt.Errorf("表达式节点数超过上限 %d", MaxExprNodes)
	}
	if n.kind == nodeAggCall {
		p.aggRefs = append(p.aggRefs, &n)
	}
	return &n, nil
}

func (p *exprParser) enter() error {
	p.depth++
	if p.depth > MaxExprDepth {
		return fmt.Errorf("表达式嵌套层数超过上限 %d", MaxExprDepth)
	}
	return nil
}

func (p *exprParser) leave() { p.depth-- }

func (p *exprParser) parseOr() (*exprNode, error) {
	if err := p.enter(); err != nil {
		return nil, err
	}
	defer p.leave()
	left, err := p.parseAnd()
	if err != nil {
		return nil, err
	}
	for p.peek().kind == tokOr {
		p.next()
		right, err := p.parseAnd()
		if err != nil {
			return nil, err
		}
		left, err = p.newNode(exprNode{kind: nodeBinary, op: tokOr, left: left, right: right})
		if err != nil {
			return nil, err
		}
	}
	return left, nil
}

func (p *exprParser) parseAnd() (*exprNode, error) {
	left, err := p.parseNot()
	if err != nil {
		return nil, err
	}
	for p.peek().kind == tokAnd {
		p.next()
		right, err := p.parseNot()
		if err != nil {
			return nil, err
		}
		left, err = p.newNode(exprNode{kind: nodeBinary, op: tokAnd, left: left, right: right})
		if err != nil {
			return nil, err
		}
	}
	return left, nil
}

func (p *exprParser) parseNot() (*exprNode, error) {
	if p.peek().kind == tokNot {
		p.next()
		if err := p.enter(); err != nil {
			return nil, err
		}
		defer p.leave()
		arg, err := p.parseNot()
		if err != nil {
			return nil, err
		}
		return p.newNode(exprNode{kind: nodeUnary, op: tokNot, left: arg})
	}
	return p.parseCompare()
}

func (p *exprParser) parseCompare() (*exprNode, error) {
	left, err := p.parseConcat()
	if err != nil {
		return nil, err
	}
	switch p.peek().kind {
	case tokEq, tokNeq, tokLt, tokLte, tokGt, tokGte:
		op := p.next().kind
		right, err := p.parseConcat()
		if err != nil {
			return nil, err
		}
		return p.newNode(exprNode{kind: nodeBinary, op: op, left: left, right: right})
	}
	return left, nil
}

func (p *exprParser) parseConcat() (*exprNode, error) {
	left, err := p.parseAdd()
	if err != nil {
		return nil, err
	}
	for p.peek().kind == tokAmp {
		if p.aggregate {
			return nil, errors.New("聚合计算指标不支持文本拼接运算符 &")
		}
		p.next()
		right, err := p.parseAdd()
		if err != nil {
			return nil, err
		}
		left, err = p.newNode(exprNode{kind: nodeBinary, op: tokAmp, left: left, right: right})
		if err != nil {
			return nil, err
		}
	}
	return left, nil
}

func (p *exprParser) parseAdd() (*exprNode, error) {
	left, err := p.parseMul()
	if err != nil {
		return nil, err
	}
	for p.peek().kind == tokPlus || p.peek().kind == tokMinus {
		op := p.next().kind
		right, err := p.parseMul()
		if err != nil {
			return nil, err
		}
		left, err = p.newNode(exprNode{kind: nodeBinary, op: op, left: left, right: right})
		if err != nil {
			return nil, err
		}
	}
	return left, nil
}

func (p *exprParser) parseMul() (*exprNode, error) {
	left, err := p.parseUnary()
	if err != nil {
		return nil, err
	}
	for p.peek().kind == tokStar || p.peek().kind == tokSlash {
		op := p.next().kind
		right, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		left, err = p.newNode(exprNode{kind: nodeBinary, op: op, left: left, right: right})
		if err != nil {
			return nil, err
		}
	}
	return left, nil
}

func (p *exprParser) parseUnary() (*exprNode, error) {
	if p.peek().kind == tokPlus || p.peek().kind == tokMinus {
		op := p.next().kind
		if err := p.enter(); err != nil {
			return nil, err
		}
		defer p.leave()
		arg, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		return p.newNode(exprNode{kind: nodeUnary, op: op, left: arg})
	}
	return p.parsePrimary()
}

func normalizeAggFuncName(name string) (string, bool) {
	switch name {
	case "SUM", "SUM_AGG":
		return "sum", true
	case "AVG", "AVERAGE", "AVG_AGG":
		return "average", true
	case "COUNT", "COUNT_AGG":
		return "count", true
	case "COUNTD", "DISTINCT", "COUNTD_AGG":
		return "distinct", true
	case "MIN", "MIN_AGG":
		return "min", true
	case "MAX", "MAX_AGG":
		return "max", true
	case "MEDIAN", "MEDIAN_AGG":
		return "median", true
	case "P25":
		return "p25", true
	case "P75":
		return "p75", true
	case "P90":
		return "p90", true
	case "P95":
		return "p95", true
	case "STDDEV", "STDEV", "STDDEV_AGG":
		return "stddev", true
	default:
		return "", false
	}
}

func (p *exprParser) parsePrimary() (*exprNode, error) {
	tok := p.next()
	switch tok.kind {
	case tokNum:
		d, ok := Decimal(tok.text)
		if !ok {
			return nil, fmt.Errorf("数字字面量无效：%s", tok.text)
		}
		return p.newNode(exprNode{kind: nodeNum, num: d})
	case tokStr:
		if p.aggregate {
			return nil, errors.New("聚合计算指标仅支持数值计算")
		}
		return p.newNode(exprNode{kind: nodeStr, str: tok.text})
	case tokField:
		if p.aggregate {
			return nil, fmt.Errorf("聚合计算指标中的字段 [%s] 必须放在聚合函数内，如 SUM([%s])", tok.text, tok.text)
		}
		if p.fieldSet != nil && !p.fieldSet[tok.text] {
			return nil, fmt.Errorf("计算列表达式引用了不存在的字段：%s", tok.text)
		}
		return p.newNode(exprNode{kind: nodeField, str: tok.text})
	case tokLParen:
		inner, err := p.parseOr()
		if err != nil {
			return nil, err
		}
		if p.next().kind != tokRParen {
			return nil, errors.New("表达式缺少闭合括号 )")
		}
		return inner, nil
	case tokIdent:
		if tok.text == "TRUE" {
			return p.newNode(exprNode{kind: nodeBool, b: true})
		}
		if tok.text == "FALSE" {
			return p.newNode(exprNode{kind: nodeBool, b: false})
		}
		if p.peek().kind != tokLParen {
			return nil, fmt.Errorf("未知标识符 %s（引用字段请使用 [%s]）", tok.text, tok.text)
		}
		p.next() // consume '('
		// In aggregate mode, check if this is an aggregate call like SUM([C1]) or COUNT()
		if p.aggregate {
			if agg, isAgg := normalizeAggFuncName(tok.text); isAgg {
				// Distinguish MIN([C1]) (1 field ref = aggregate) vs MIN(expr1, expr2) (multi-arg scalar function)
				if p.peek().kind == tokRParen {
					if agg != "count" {
						return nil, fmt.Errorf("聚合函数 %s 需要字段参数，如 %s([C1])", tok.text, tok.text)
					}
					p.next()
					ref := aggRef{field: "", agg: "count"}
					return p.newNode(exprNode{kind: nodeAggCall, agg: ref})
				}
				if p.peek().kind == tokField && p.pos+1 < len(p.tokens) && p.tokens[p.pos+1].kind == tokRParen {
					fieldTok := p.next()
					p.next() // consume ')'
					if p.fieldSet != nil && !p.fieldSet[fieldTok.text] {
						return nil, fmt.Errorf("计算指标引用了不存在的字段：%s", fieldTok.text)
					}
					ref := aggRef{field: fieldTok.text, agg: agg}
					return p.newNode(exprNode{kind: nodeAggCall, agg: ref})
				}
				if tok.text != "MIN" && tok.text != "MAX" {
					return nil, fmt.Errorf("聚合函数 %s 的参数必须是单个字段引用，如 %s([C1])", tok.text, tok.text)
				}
			}
		}
		var args []*exprNode
		if p.peek().kind != tokRParen {
			for {
				if len(args) >= 16 {
					return nil, fmt.Errorf("函数 %s 参数个数超过上限 16", tok.text)
				}
				arg, err := p.parseOr()
				if err != nil {
					return nil, err
				}
				args = append(args, arg)
				if p.peek().kind == tokComma {
					p.next()
					continue
				}
				break
			}
		}
		if p.next().kind != tokRParen {
			return nil, fmt.Errorf("函数 %s 缺少闭合括号 )", tok.text)
		}
		if err := validateExprFunc(tok.text, len(args), p.aggregate); err != nil {
			return nil, err
		}
		return p.newNode(exprNode{kind: nodeFunc, str: tok.text, args: args})
	default:
		return nil, errors.New("表达式语法不完整或存在意外符号")
	}
}

func validateExprFunc(name string, argc int, aggregate bool) error {
	switch name {
	case "IF":
		if argc != 3 {
			return errors.New("IF 需要 3 个参数：IF(条件, 成立值, 不成立值)")
		}
	case "ABS", "FLOOR", "CEIL", "ISBLANK":
		if argc != 1 {
			return fmt.Errorf("函数 %s 需要 1 个参数", name)
		}
	case "ROUND":
		if argc != 1 && argc != 2 {
			return errors.New("ROUND 需要 1 或 2 个参数")
		}
	case "MIN", "MAX", "COALESCE":
		if argc < 2 {
			return fmt.Errorf("函数 %s 至少需要 2 个参数", name)
		}
	case "CONCAT":
		if aggregate {
			return errors.New("聚合计算指标不支持文本函数 CONCAT")
		}
		if argc < 2 {
			return errors.New("CONCAT 至少需要 2 个参数")
		}
	case "LEN", "LOWER", "UPPER", "TRIM", "NUM", "TEXT":
		if aggregate {
			return fmt.Errorf("聚合计算指标不支持行级函数 %s", name)
		}
		if argc != 1 {
			return fmt.Errorf("函数 %s 需要 1 个参数", name)
		}
	case "LEFT", "RIGHT", "CONTAINS":
		if aggregate {
			return fmt.Errorf("聚合计算指标不支持文本函数 %s", name)
		}
		if argc != 2 {
			return fmt.Errorf("函数 %s 需要 2 个参数", name)
		}
	case "MID":
		if aggregate {
			return errors.New("聚合计算指标不支持文本函数 MID")
		}
		if argc != 3 {
			return errors.New("MID 需要 3 个参数：MID(文本, 起始位, 长度)")
		}
	default:
		return fmt.Errorf("不支持的函数：%s", name)
	}
	return nil
}

type compiledExpr struct {
	root    *exprNode
	aggRefs []*exprNode
}

func CompileRowExpr(src string, fieldSet map[string]bool) (*compiledExpr, error) {
	if strings.TrimSpace(src) == "" {
		return nil, errors.New("计算列表达式不能为空")
	}
	tokens, err := tokenizeExpr(src)
	if err != nil {
		return nil, err
	}
	p := &exprParser{tokens: tokens, aggregate: false, fieldSet: fieldSet}
	root, err := p.parseOr()
	if err != nil {
		return nil, err
	}
	if p.peek().kind != tokEOF {
		return nil, errors.New("表达式末尾存在多余符号")
	}
	return &compiledExpr{root: root}, nil
}

func CompileAggregateExpr(src string, fieldSet map[string]bool) (*compiledExpr, error) {
	if strings.TrimSpace(src) == "" {
		return nil, errors.New("计算指标公式不能为空")
	}
	tokens, err := tokenizeExpr(src)
	if err != nil {
		return nil, err
	}
	p := &exprParser{tokens: tokens, aggregate: true, fieldSet: fieldSet}
	root, err := p.parseOr()
	if err != nil {
		return nil, err
	}
	if p.peek().kind != tokEOF {
		return nil, errors.New("计算指标公式末尾存在多余符号")
	}
	if len(p.aggRefs) == 0 {
		return nil, errors.New("计算指标公式至少需要包含一个聚合函数，如 SUM([C1])")
	}
	return &compiledExpr{root: root, aggRefs: p.aggRefs}, nil
}

// ExtractExprFieldRefs extracts referenced field IDs from an expression without
// requiring a field set (used by required(q) before full validation).
func ExtractExprFieldRefs(src string) []string {
	tokens, err := tokenizeExpr(src)
	if err != nil {
		return nil
	}
	seen := make(map[string]struct{})
	for _, t := range tokens {
		if t.kind == tokField {
			seen[t.text] = struct{}{}
		}
	}
	out := make([]string, 0, len(seen))
	for id := range seen {
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

// RebindExpr replaces field tokens only. Quoted text and other syntax retain their spelling.
func RebindExpr(src string, resolve func(string) (string, error)) (string, error) {
	tokens, err := tokenizeExpr(src)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	start := 0
	for _, t := range tokens {
		if t.kind != tokField {
			continue
		}
		id, err := resolve(t.text)
		if err != nil {
			return "", err
		}
		if id == t.text {
			continue
		}
		out.WriteString(src[start:t.start])
		out.WriteByte('[')
		out.WriteString(id)
		out.WriteByte(']')
		start = t.end
	}
	out.WriteString(src[start:])
	return out.String(), nil
}
