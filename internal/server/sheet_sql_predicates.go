package server

import (
	"errors"
	"strings"

	"excellens/internal/analysis"
	"excellens/internal/sheetsql"
)

type sqlTestOp uint8

const (
	sqlOpInvalid sqlTestOp = iota
	sqlOpEq
	sqlOpNeq
	sqlOpLt
	sqlOpLte
	sqlOpGt
	sqlOpGte
	sqlOpIsNull
	sqlOpIsNotNull
	sqlOpIn
	sqlOpNotIn
	sqlOpBetween
	sqlOpNotBetween
	sqlOpLike
	sqlOpNotLike
)

func parseSQLTestOp(op string) sqlTestOp {
	switch op {
	case "=":
		return sqlOpEq
	case "!=", "<>":
		return sqlOpNeq
	case "<":
		return sqlOpLt
	case "<=":
		return sqlOpLte
	case ">":
		return sqlOpGt
	case ">=":
		return sqlOpGte
	case "IS NULL":
		return sqlOpIsNull
	case "IS NOT NULL":
		return sqlOpIsNotNull
	case "IN":
		return sqlOpIn
	case "NOT IN":
		return sqlOpNotIn
	case "BETWEEN":
		return sqlOpBetween
	case "NOT BETWEEN":
		return sqlOpNotBetween
	case "LIKE":
		return sqlOpLike
	case "NOT LIKE":
		return sqlOpNotLike
	default:
		return sqlOpInvalid
	}
}

type sqlCompiledLiteral struct {
	kind    string
	text    string
	num     analysis.ExactNum
	boolVal bool
}

type sqlTest struct {
	col    int
	op     string
	opCode sqlTestOp
	v      sqlCompiledLiteral
	list   []sqlCompiledLiteral
	like   sqlLikePattern

	// Precompiled O(1) IN / NOT IN lookup structures.
	inTextSet   map[string]struct{}
	inPackedNum map[uint64]struct{}
	inFixedNum  map[sqlJoinFixedKey]struct{}
	inOtherNums []analysis.ExactNum
	inHasNull   bool
	inHasText   bool
	inHasNum    bool
	inHasBool   bool
	inHasTrue   bool
	inHasFalse  bool
}

func compileSQLLiteral(lit sheetsql.Literal) (sqlCompiledLiteral, error) {
	out := sqlCompiledLiteral{kind: lit.Kind, text: lit.Text}
	switch lit.Kind {
	case "number":
		v, ok := analysis.ParseExactNum(lit.Text, false)
		if !ok {
			return sqlCompiledLiteral{}, errors.New("invalid numeric literal")
		}
		out.num = v
	case "boolean":
		out.boolVal = strings.EqualFold(lit.Text, "true")
	}
	return out, nil
}

func compileSQLTest(col int, w sheetsql.Condition) (sqlTest, error) {
	t := sqlTest{col: col, op: w.Op, opCode: parseSQLTestOp(w.Op)}
	switch t.opCode {
	case sqlOpIsNull, sqlOpIsNotNull:
		return t, nil
	case sqlOpIn, sqlOpNotIn:
		t.list = make([]sqlCompiledLiteral, len(w.Values))
		for i, lit := range w.Values {
			compiled, err := compileSQLLiteral(lit)
			if err != nil {
				return sqlTest{}, err
			}
			t.list[i] = compiled
			switch compiled.kind {
			case "null":
				t.inHasNull = true
			case "number":
				t.inHasNum = true
				if lo, hi, sc, ok := compiled.num.CanonicalFixed(); ok {
					if pk, ok := packSQLFixedKey(lo, hi, sc); ok {
						if t.inPackedNum == nil {
							t.inPackedNum = make(map[uint64]struct{}, len(w.Values))
						}
						t.inPackedNum[pk] = struct{}{}
					} else {
						if t.inFixedNum == nil {
							t.inFixedNum = make(map[sqlJoinFixedKey]struct{})
						}
						t.inFixedNum[sqlJoinFixedKey{lo: lo, hi: hi, scale: sc}] = struct{}{}
					}
				} else {
					t.inOtherNums = append(t.inOtherNums, compiled.num)
				}
			case "boolean":
				t.inHasBool = true
				if compiled.boolVal {
					t.inHasTrue = true
				} else {
					t.inHasFalse = true
				}
			default:
				t.inHasText = true
				if t.inTextSet == nil {
					t.inTextSet = make(map[string]struct{}, len(w.Values))
				}
				t.inTextSet[compiled.text] = struct{}{}
			}
		}
		return t, nil
	case sqlOpBetween, sqlOpNotBetween:
		if len(w.Values) != 2 {
			return sqlTest{}, errors.New("invalid BETWEEN bounds")
		}
		lo, err := compileSQLLiteral(w.Values[0])
		if err != nil {
			return sqlTest{}, err
		}
		hi, err := compileSQLLiteral(w.Values[1])
		if err != nil {
			return sqlTest{}, err
		}
		t.list = []sqlCompiledLiteral{lo, hi}
		return t, nil
	case sqlOpLike, sqlOpNotLike:
		compiled, err := compileSQLLiteral(w.Value)
		if err != nil {
			return sqlTest{}, err
		}
		t.v = compiled
		t.like = compileSQLLike(compiled.text)
		return t, nil
	default:
		compiled, err := compileSQLLiteral(w.Value)
		if err != nil {
			return sqlTest{}, err
		}
		t.v = compiled
		return t, nil
	}
}

func (t *sqlTest) matchInNum(n analysis.ExactNum) bool {
	if lo, hi, sc, ok := n.CanonicalFixed(); ok {
		if pk, ok := packSQLFixedKey(lo, hi, sc); ok {
			_, hit := t.inPackedNum[pk]
			return hit
		}
		_, hit := t.inFixedNum[sqlJoinFixedKey{lo: lo, hi: hi, scale: sc}]
		return hit
	}
	for i := range t.inOtherNums {
		if n.Cmp(t.inOtherNums[i]) == 0 {
			return true
		}
	}
	return false
}

func compareSQLCellLiteralPtr(c *sqlCell, textAmounts bool, lit sqlCompiledLiteral) (int, bool) {
	switch lit.kind {
	case "null":
		return 0, false
	case "number":
		n, yes := sqlCellExactPtr(textAmounts, c)
		if !yes {
			return 0, false
		}
		return n.Cmp(lit.num), true
	case "boolean":
		if c.typ != "b" {
			return 0, false
		}
		v := c.raw == "1" || strings.EqualFold(c.raw, "true")
		if v == lit.boolVal {
			return 0, true
		}
		if v {
			return 1, true
		}
		return -1, true
	default:
		if c.typ == "n" || c.typ == "" || c.typ == "b" {
			return 0, false
		}
		return strings.Compare(c.raw, lit.text), true
	}
}

func evalSQLCompareOp(op sqlTestOp, cmp int) bool {
	switch op {
	case sqlOpEq:
		return cmp == 0
	case sqlOpNeq:
		return cmp != 0
	case sqlOpLt:
		return cmp < 0
	case sqlOpLte:
		return cmp <= 0
	case sqlOpGt:
		return cmp > 0
	case sqlOpGte:
		return cmp >= 0
	default:
		return false
	}
}

func evalSQLTestOnCell(c sqlCell, ok, textAmounts bool, t sqlTest) bool {
	return evalSQLTestOnCellPtr(&c, ok, textAmounts, &t)
}

func evalSQLTestOnCellPtr(c *sqlCell, ok, textAmounts bool, t *sqlTest) bool {
	op := t.opCode
	if op == sqlOpIsNull {
		return !ok
	}
	if op == sqlOpIsNotNull {
		return ok
	}
	if !ok {
		return false
	}
	switch op {
	case sqlOpLike, sqlOpNotLike:
		if c.typ == "n" || c.typ == "" || c.typ == "b" {
			return false
		}
		matched := t.like.matches(c.raw)
		if op == sqlOpLike {
			return matched
		}
		return !matched
	case sqlOpIn, sqlOpNotIn:
		isIn := op == sqlOpIn
		switch c.typ {
		case "b":
			if t.inHasBool {
				v := c.raw == "1" || strings.EqualFold(c.raw, "true")
				if (v && t.inHasTrue) || (!v && t.inHasFalse) {
					return isIn
				}
			}
			if isIn {
				return false
			}
			return !t.inHasNull && !t.inHasNum && !t.inHasText
		case "n", "":
			if t.inHasNum {
				n, isNum := sqlCellExactPtr(textAmounts, c)
				if isNum {
					if t.matchInNum(n) {
						return isIn
					}
					if isIn {
						return false
					}
					return !t.inHasNull && !t.inHasBool && !t.inHasText
				}
				// Numeric literal comparison is invalid/unknown when cell fails numeric parse.
				return false
			}
			if isIn {
				return false
			}
			return !t.inHasNull && !t.inHasBool && !t.inHasText
		default:
			if t.inHasText {
				if _, hit := t.inTextSet[c.raw]; hit {
					return isIn
				}
			}
			unknown := t.inHasNull || t.inHasBool
			if t.inHasNum {
				n, isNum := sqlCellExactPtr(textAmounts, c)
				if isNum {
					if t.matchInNum(n) {
						return isIn
					}
				} else {
					unknown = true
				}
			}
			if isIn {
				return false
			}
			return !unknown
		}
	case sqlOpBetween, sqlOpNotBetween:
		lo, hi := t.list[0], t.list[1]
		var inRange bool
		if lo.kind == "number" && hi.kind == "number" {
			n, yes := sqlCellExactPtr(textAmounts, c)
			if !yes {
				return false
			}
			inRange = n.Cmp(lo.num) >= 0 && n.Cmp(hi.num) <= 0
		} else if lo.kind == "text" && hi.kind == "text" {
			if c.typ == "n" || c.typ == "" || c.typ == "b" {
				return false
			}
			inRange = c.raw >= lo.text && c.raw <= hi.text
		} else {
			cmpLo, okLo := compareSQLCellLiteralPtr(c, textAmounts, lo)
			if !okLo {
				return false
			}
			cmpHi, okHi := compareSQLCellLiteralPtr(c, textAmounts, hi)
			if !okHi {
				return false
			}
			inRange = cmpLo >= 0 && cmpHi <= 0
		}
		if op == sqlOpBetween {
			return inRange
		}
		return !inRange
	default:
		cmp, valid := compareSQLCellLiteralPtr(c, textAmounts, t.v)
		if !valid {
			return false
		}
		return evalSQLCompareOp(op, cmp)
	}
}

func evalSQLTestOnExactNum(n analysis.ExactNum, ok bool, t sqlTest) bool {
	op := t.opCode
	if op == sqlOpIsNull {
		return !ok
	}
	if op == sqlOpIsNotNull {
		return ok
	}
	if !ok {
		return false
	}
	switch op {
	case sqlOpLike, sqlOpNotLike:
		return false
	case sqlOpIn, sqlOpNotIn:
		isIn := op == sqlOpIn
		if t.inHasNum && t.matchInNum(n) {
			return isIn
		}
		if isIn {
			return false
		}
		return !t.inHasNull && !t.inHasText && !t.inHasBool
	case sqlOpBetween, sqlOpNotBetween:
		if t.list[0].kind != "number" || t.list[1].kind != "number" {
			return false
		}
		inRange := n.Cmp(t.list[0].num) >= 0 && n.Cmp(t.list[1].num) <= 0
		if op == sqlOpBetween {
			return inRange
		}
		return !inRange
	default:
		if t.v.kind != "number" {
			return false
		}
		return evalSQLCompareOp(op, n.Cmp(t.v.num))
	}
}
