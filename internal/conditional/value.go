package conditional

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"math/big"
	"strconv"
	"strings"

	"excellens/internal/excelformula"
	"excellens/internal/formats"
)

// CellOperand is the minimal source cell snapshot required to evaluate a
// conditional formatting expression without coupling to presentation styles.
type CellOperand struct {
	Raw          string
	Type         string
	CacheMissing bool
	HasFormula   bool
}

// Decimal represents a canonical base-10 value without float rounding or
// expanding hostile scientific exponents.
type Decimal = excelformula.Decimal

// EvalValue is a typed runtime value produced by conditional formula evaluation.
type EvalValue struct {
	CalculatedFloat bool
	Boolean         bool
	hasFloat        bool
	Kind            string
	Text, Folded    string
	Number          Decimal
	Rat             *big.Rat
	floatVal        float64
}

// Area represents a 1-based inclusive worksheet rectangle.
type Area struct {
	Row, Col       int
	EndRow, EndCol int
}

var pow10Float64 = [...]float64{
	1e0, 1e1, 1e2, 1e3, 1e4, 1e5, 1e6, 1e7, 1e8, 1e9, 1e10,
	1e11, 1e12, 1e13, 1e14, 1e15, 1e16, 1e17, 1e18, 1e19, 1e20, 1e21, 1e22,
}

type excelNumStatus uint8

const (
	excelNumInvalid  excelNumStatus = iota // syntax rejected by ParseDecimal
	excelNumOverflow                       // valid syntax, rejected by DecimalToRat or overflows binary64
	excelNumOK                             // exact IEEE 754 float64 matching ParseDecimal+DecimalToRat.Float64
)

// parseExcelFloat64 parses raw according to Excel's exact decimal grammar
// without constructing *big.Rat, matching ParseDecimal + DecimalToRat -> Float64.
func parseExcelFloat64(raw string) (float64, bool) {
	f, st := parseExcelFloat64Status(raw)
	return f, st == excelNumOK
}

func parseExcelFloat64Status(raw string) (float64, excelNumStatus) {
	n := len(raw)
	if n == 0 {
		return 0, excelNumInvalid
	}
	i := 0
	neg := false
	switch raw[0] {
	case '-':
		neg = true
		i = 1
	case '+':
		i = 1
	}
	if i >= n {
		return 0, excelNumInvalid
	}
	var (
		mantissa      uint64
		totalDigits   int
		sigDigits     int
		fracDigits    int
		trailingZeros int
		seenDot       bool
		seenNonZero   bool
		expIdx        = -1
	)
	for ; i < n; i++ {
		c := raw[i]
		if c >= '0' && c <= '9' {
			totalDigits++
			if seenDot {
				fracDigits++
			}
			if c != '0' {
				if !seenNonZero {
					seenNonZero = true
					sigDigits = 1
					mantissa = uint64(c - '0')
				} else {
					sigDigits += trailingZeros + 1
					if sigDigits <= 18 {
						for k := 0; k < trailingZeros; k++ {
							mantissa *= 10
						}
						mantissa = mantissa*10 + uint64(c-'0')
					}
				}
				trailingZeros = 0
			} else if seenNonZero {
				trailingZeros++
			}
			continue
		}
		if c == '.' && !seenDot {
			seenDot = true
			continue
		}
		if c == 'e' || c == 'E' {
			expIdx = i
			break
		}
		return 0, excelNumInvalid
	}
	if totalDigits == 0 {
		return 0, excelNumInvalid
	}
	var parsedExp int64
	if expIdx >= 0 {
		var err error
		parsedExp, err = strconv.ParseInt(raw[expIdx+1:], 10, 32)
		if err != nil {
			return 0, excelNumInvalid
		}
	}
	if !seenNonZero {
		return 0, excelNumOK
	}
	canonicalExp := parsedExp - int64(fracDigits) + int64(trailingZeros)
	if sigDigits > 128 || canonicalExp > formats.ConditionalArithExponent || canonicalExp < -formats.ConditionalArithExponent {
		return 0, excelNumOverflow
	}
	// Exact IEEE 754 fast path (Clinger 1990): mantissa < 2^53 and |exp| <= 22
	// guarantees both operands are exact in binary64, yielding exact nearest-even rounding.
	if sigDigits <= 18 && mantissa < (1<<53) && canonicalExp >= -22 && canonicalExp <= 22 {
		f := float64(mantissa)
		if canonicalExp > 0 {
			f *= pow10Float64[canonicalExp]
		} else if canonicalExp < 0 {
			f /= pow10Float64[-canonicalExp]
		}
		if neg {
			f = -f
		}
		return f, excelNumOK
	}
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
		return 0, excelNumOverflow
	}
	return f, excelNumOK
}

// parseExcelFloat64StatusBytes matches parseExcelFloat64Status identically on
// borrowed byte slices without allocating strings on the common path.
func parseExcelFloat64StatusBytes(raw []byte) (float64, excelNumStatus) {
	n := len(raw)
	if n == 0 {
		return 0, excelNumInvalid
	}
	i := 0
	neg := false
	switch raw[0] {
	case '-':
		neg = true
		i = 1
	case '+':
		i = 1
	}
	if i >= n {
		return 0, excelNumInvalid
	}
	var (
		mantissa      uint64
		totalDigits   int
		sigDigits     int
		fracDigits    int
		trailingZeros int
		seenDot       bool
		seenNonZero   bool
		expIdx        = -1
	)
	for ; i < n; i++ {
		c := raw[i]
		if c >= '0' && c <= '9' {
			totalDigits++
			if seenDot {
				fracDigits++
			}
			if c != '0' {
				if !seenNonZero {
					seenNonZero = true
					sigDigits = 1
					mantissa = uint64(c - '0')
				} else {
					sigDigits += trailingZeros + 1
					if sigDigits <= 18 {
						for k := 0; k < trailingZeros; k++ {
							mantissa *= 10
						}
						mantissa = mantissa*10 + uint64(c-'0')
					}
				}
				trailingZeros = 0
			} else if seenNonZero {
				trailingZeros++
			}
			continue
		}
		if c == '.' && !seenDot {
			seenDot = true
			continue
		}
		if c == 'e' || c == 'E' {
			expIdx = i
			break
		}
		return 0, excelNumInvalid
	}
	if totalDigits == 0 {
		return 0, excelNumInvalid
	}
	var parsedExp int64
	if expIdx >= 0 {
		j := expIdx + 1
		if j >= n {
			return 0, excelNumInvalid
		}
		expNeg := false
		switch raw[j] {
		case '-':
			expNeg = true
			j++
		case '+':
			j++
		}
		if j >= n {
			return 0, excelNumInvalid
		}
		const maxInt32 = 1<<31 - 1
		const minInt32Abs = 1 << 31
		var u uint64
		for ; j < n; j++ {
			c := raw[j]
			if c < '0' || c > '9' {
				return 0, excelNumInvalid
			}
			u = u*10 + uint64(c-'0')
			if expNeg {
				if u > minInt32Abs {
					return 0, excelNumInvalid
				}
			} else if u > maxInt32 {
				return 0, excelNumInvalid
			}
		}
		if expNeg {
			parsedExp = -int64(u)
		} else {
			parsedExp = int64(u)
		}
	}
	if !seenNonZero {
		return 0, excelNumOK
	}
	canonicalExp := parsedExp - int64(fracDigits) + int64(trailingZeros)
	if sigDigits > 128 || canonicalExp > formats.ConditionalArithExponent || canonicalExp < -formats.ConditionalArithExponent {
		return 0, excelNumOverflow
	}
	if sigDigits <= 18 && mantissa < (1<<53) && canonicalExp >= -22 && canonicalExp <= 22 {
		f := float64(mantissa)
		if canonicalExp > 0 {
			f *= pow10Float64[canonicalExp]
		} else if canonicalExp < 0 {
			f /= pow10Float64[-canonicalExp]
		}
		if neg {
			f = -f
		}
		return f, excelNumOK
	}
	f, err := strconv.ParseFloat(string(raw), 64)
	if err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
		return 0, excelNumOverflow
	}
	return f, excelNumOK
}

func parseDecimalFast(raw string) (Decimal, bool) {
	n := len(raw)
	if n == 0 {
		return Decimal{}, false
	}
	if n == 1 {
		c := raw[0]
		if c >= '0' && c <= '9' {
			return Decimal{Digits: raw}, true
		}
		return Decimal{}, false
	}
	start := 0
	neg := false
	switch raw[0] {
	case '-':
		neg = true
		start = 1
	case '+':
		start = 1
	}
	if start >= n {
		return Decimal{}, false
	}
	if raw[start] >= '1' && raw[start] <= '9' {
		allDigits := true
		for i := start + 1; i < n; i++ {
			c := raw[i]
			if c < '0' || c > '9' {
				allDigits = false
				break
			}
		}
		if allDigits {
			end := n
			for end > start && raw[end-1] == '0' {
				end--
			}
			return Decimal{Digits: raw[start:end], Exponent: int64(n - end), Negative: neg}, true
		}
	}
	return excelformula.ParseDecimal(raw)
}

func foldStringFast(s string) string {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x80 {
			return excelformula.FoldString(s)
		}
		if c >= 'a' && c <= 'z' {
			var b strings.Builder
			b.Grow(len(s))
			b.WriteString(s[:i])
			b.WriteByte(c - ('a' - 'A'))
			for j := i + 1; j < len(s); j++ {
				ch := s[j]
				if ch >= 0x80 {
					return excelformula.FoldString(s)
				}
				if ch >= 'a' && ch <= 'z' {
					ch -= 'a' - 'A'
				}
				b.WriteByte(ch)
			}
			return b.String()
		}
	}
	return s
}

func maybeNumericText(s string) bool {
	if len(s) == 0 {
		return false
	}
	c := s[0]
	if c >= '0' && c <= '9' || c == '+' || c == '-' || c == '.' {
		return true
	}
	if c > ' ' && c < 0x80 {
		return false
	}
	trimmed := strings.TrimSpace(s)
	if len(trimmed) == 0 {
		return false
	}
	c = trimmed[0]
	return c >= '0' && c <= '9' || c == '+' || c == '-' || c == '.'
}

// ParseDecimal parses an exact decimal or scientific literal without floating-point loss.
func ParseDecimal(raw string) (Decimal, bool) {
	return parseDecimalFast(raw)
}

// CompareDecimal compares two canonical decimals without constructing large powers of ten.
func CompareDecimal(a, b Decimal) int {
	return excelformula.CompareDecimal(a, b)
}

func TextValue(value string) EvalValue {
	return EvalValue{Kind: "text", Text: value, Folded: foldStringFast(value)}
}

func NumberValue(d Decimal) EvalValue {
	return EvalValue{Kind: "number", Number: d}
}

func IntValue(n int64) EvalValue {
	if n == 0 {
		return EvalValue{Kind: "number", Number: Decimal{Digits: "0"}}
	}
	d, _ := parseDecimalFast(strconv.FormatInt(n, 10))
	return EvalValue{Kind: "number", Number: d}
}

func BoolValue(b bool) EvalValue {
	return EvalValue{Kind: "boolean", Boolean: b}
}

func ErrorValue(code string) EvalValue {
	return EvalValue{Kind: "error", Text: code}
}

func BlankValue() EvalValue {
	return EvalValue{Kind: "blank"}
}

// CompileExpression parses a conditional formatting expression using EvalValue literals.
func CompileExpression(raw, sheet string, lookupName func(string) (Reference, string)) (*Expression[EvalValue], int, string) {
	return CompileWorkbookExpression(raw, sheet, lookupName, nil)
}

func CompileWorkbookExpression(raw, sheet string, lookupName func(string) (Reference, string), lookupSheet func(string) (string, bool)) (*Expression[EvalValue], int, string) {
	return Compile(raw, sheet, Bindings[EvalValue]{
		Text:  TextValue,
		Bool:  BoolValue,
		Error: ErrorValue,
		Blank: BlankValue(),
		Number: func(raw string) (EvalValue, bool) {
			d, ok := ParseDecimal(raw)
			return NumberValue(d), ok
		},
		Fold: func(v *EvalValue, op string) bool {
			if v.Kind != "number" {
				return false
			}
			switch op {
			case "%":
				if v.Number.Digits != "0" {
					v.Number.Exponent -= 2
				}
			case "-":
				if v.Number.Digits != "0" {
					v.Number.Negative = !v.Number.Negative
				}
			}
			return true
		},
		Name:  lookupName,
		Sheet: lookupSheet,
	})
}

func DecimalToRat(d Decimal) (*big.Rat, bool) {
	if d.Digits == "" || d.Digits == "0" {
		return new(big.Rat), true
	}
	if len(d.Digits) > 128 || d.Exponent > formats.ConditionalArithExponent || d.Exponent < -formats.ConditionalArithExponent {
		return nil, false
	}
	num, ok := new(big.Int).SetString(d.Digits, 10)
	if !ok {
		return nil, false
	}
	if d.Negative {
		num.Neg(num)
	}
	den := big.NewInt(1)
	if d.Exponent > 0 {
		scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(d.Exponent), nil)
		num.Mul(num, scale)
	} else if d.Exponent < 0 {
		den.Exp(big.NewInt(10), big.NewInt(-d.Exponent), nil)
	}
	return new(big.Rat).SetFrac(num, den), true
}

func ValueToRat(v EvalValue) (*big.Rat, bool) {
	if v.Rat != nil {
		return new(big.Rat).Set(v.Rat), true
	}
	if v.hasFloat {
		return new(big.Rat).SetFloat64(v.floatVal), true
	}
	return DecimalToRat(v.Number)
}

// decimalToFloat64 matches r, ok := DecimalToRat(d); f, _ := r.Float64()
// without constructing *big.Rat on the common path.
func decimalToFloat64(d Decimal) (float64, bool) {
	if d.Digits == "" || d.Digits == "0" {
		return 0, true
	}
	if len(d.Digits) > 128 || d.Exponent > formats.ConditionalArithExponent || d.Exponent < -formats.ConditionalArithExponent {
		return 0, false
	}
	if len(d.Digits) <= 15 && d.Exponent >= -22 && d.Exponent <= 22 {
		var m uint64
		for i := 0; i < len(d.Digits); i++ {
			c := d.Digits[i]
			if c < '0' || c > '9' {
				return 0, false
			}
			m = m*10 + uint64(c-'0')
		}
		f := float64(m)
		if d.Exponent > 0 {
			f *= pow10Float64[d.Exponent]
		} else if d.Exponent < 0 {
			f /= pow10Float64[-d.Exponent]
		}
		if d.Negative {
			f = -f
		}
		return f, true
	}
	var buf [160]byte
	b := buf[:0]
	if d.Negative {
		b = append(b, '-')
	}
	b = append(b, d.Digits...)
	if d.Exponent != 0 {
		b = append(b, 'e')
		b = strconv.AppendInt(b, d.Exponent, 10)
	}
	f, err := strconv.ParseFloat(string(b), 64)
	if err != nil {
		if errors.Is(err, strconv.ErrRange) && math.IsInf(f, 0) {
			return f, true
		}
		return 0, false
	}
	return f, true
}

func evalValueFloat64(v EvalValue) (float64, bool) {
	if v.hasFloat {
		return v.floatVal, true
	}
	if v.Rat != nil {
		if v.Rat.IsInt() && v.Rat.Num().IsInt64() {
			return float64(v.Rat.Num().Int64()), true
		}
		f, _ := v.Rat.Float64()
		return f, true
	}
	return decimalToFloat64(v.Number)
}

func evalValueDecimal(v EvalValue) Decimal {
	if v.Number.Digits != "" {
		return v.Number
	}
	if v.hasFloat {
		d, _ := parseDecimalFast(strconv.FormatFloat(v.floatVal, 'g', 15, 64))
		return d
	}
	return v.Number
}

// FloatResult converts a binary calculation result keeping both the exact binary64
// value (for intermediate arithmetic/ValueToRat) and Excel's 15-significant-digit
// comparison semantics without eager *big.Rat or formatting allocations.
func FloatResult(f float64) EvalValue {
	if math.IsInf(f, 0) || math.IsNaN(f) {
		return ErrorValue("#NUM!")
	}
	if f == 0 {
		f = 0
	}
	return EvalValue{Kind: "number", CalculatedFloat: true, floatVal: f, hasFloat: true}
}

func SumResult(r *big.Rat) EvalValue {
	if r == nil {
		return FloatResult(0)
	}
	if r.IsInt() && r.Num().IsInt64() {
		return FloatResult(float64(r.Num().Int64()))
	}
	f, _ := r.Float64()
	return FloatResult(f)
}

func RatToValue(r *big.Rat) EvalValue {
	if r == nil || r.Sign() == 0 {
		return EvalValue{Kind: "number", Number: Decimal{Digits: "0"}}
	}
	// Guard bit length and Excel numeric range (~1e308).
	if f, _ := r.Float64(); math.IsInf(f, 0) || math.IsNaN(f) {
		return ErrorValue("#NUM!")
	}
	if r.Num().BitLen() > formats.ConditionalArithBits || r.Denom().BitLen() > formats.ConditionalArithBits {
		f, _ := r.Float64()
		d, ok := ParseDecimal(strconv.FormatFloat(f, 'g', 15, 64))
		if !ok {
			return ErrorValue("#NUM!")
		}
		return EvalValue{Kind: "number", Number: d}
	}
	if s, ok := ExactRatDecimalString(r, 30); ok {
		if d, dok := ParseDecimal(s); dok {
			return EvalValue{Kind: "number", Number: d}
		}
	}
	f, _ := r.Float64()
	d, ok := ParseDecimal(strconv.FormatFloat(f, 'g', 15, 64))
	if !ok {
		return ErrorValue("#NUM!")
	}
	return EvalValue{Kind: "number", Number: d, Rat: new(big.Rat).Set(r)}
}

func ExactRatDecimalString(r *big.Rat, maxFrac int) (string, bool) {
	if r.IsInt() {
		return r.Num().String(), true
	}
	den := new(big.Int).Set(r.Denom())
	twos, fives := 0, 0
	rem := new(big.Int)
	five := big.NewInt(5)
	for den.Bit(0) == 0 {
		den.Rsh(den, 1)
		twos++
	}
	for {
		q, _ := new(big.Int).QuoRem(den, five, rem)
		if rem.Sign() != 0 {
			break
		}
		den = q
		fives++
	}
	if den.Cmp(big.NewInt(1)) != 0 {
		return "", false
	}
	frac := max(twos, fives)
	if frac > maxFrac {
		return "", false
	}
	return r.FloatString(frac), true
}

func compareNumbersExact(a, b EvalValue) int {
	ar, aok := ValueToRat(a)
	br, bok := ValueToRat(b)
	if aok && bok {
		return ar.Cmp(br)
	}
	return CompareDecimal(evalValueDecimal(a), evalValueDecimal(b))
}

func IsNonZero(v EvalValue) bool {
	if v.Rat != nil {
		return v.Rat.Sign() != 0
	}
	if v.hasFloat {
		return v.floatVal != 0
	}
	return v.Number.Digits != "0"
}

func compareFloat15(af, bf float64) (int, bool) {
	if math.IsInf(af, 0) || math.IsInf(bf, 0) || math.IsNaN(af) || math.IsNaN(bf) {
		return 0, false
	}
	if af == 0 {
		af = 0
	}
	if bf == 0 {
		bf = 0
	}
	if af == bf {
		return 0, true
	}
	if af <= 0 && bf > 0 || af < 0 && bf >= 0 {
		return -1, true
	}
	if af >= 0 && bf < 0 || af > 0 && bf <= 0 {
		return 1, true
	}
	// Same sign and non-zero. 15-significant-digit rounding shifts a value by at
	// most 5e-15 relative, so a gap > 1e-13 * hi cannot round to the same decimal.
	lo, hi := af, bf
	if lo < 0 {
		lo, hi = -bf, -af
	}
	if lo > hi {
		lo, hi = hi, lo
	}
	if hi > 1e-290 && hi-lo > hi*1e-13 {
		if af < bf {
			return -1, true
		}
		return 1, true
	}
	var bufA, bufB [32]byte
	sa := strconv.AppendFloat(bufA[:0], af, 'g', 15, 64)
	sb := strconv.AppendFloat(bufB[:0], bf, 'g', 15, 64)
	if bytes.Equal(sa, sb) {
		return 0, true
	}
	da, oka := parseDecimalFast(string(sa))
	db, okb := parseDecimalFast(string(sb))
	if !oka || !okb {
		return 0, false
	}
	return CompareDecimal(da, db), true
}

func CompareValues(a, b EvalValue) (int, bool) {
	if a.Kind == "error" || b.Kind == "error" {
		return 0, false
	}
	if a.Kind == "blank" {
		a = blankAs(b.Kind)
	}
	if b.Kind == "blank" {
		b = blankAs(a.Kind)
	}
	rank := func(kind string) int {
		switch kind {
		case "number":
			return 0
		case "text":
			return 1
		case "boolean":
			return 2
		}
		return -1
	}
	if a.Kind != b.Kind {
		return rank(a.Kind) - rank(b.Kind), true
	}
	switch a.Kind {
	case "number":
		if a.CalculatedFloat || b.CalculatedFloat {
			af, ok1 := evalValueFloat64(a)
			bf, ok2 := evalValueFloat64(b)
			if ok1 && ok2 {
				if cmp, ok := compareFloat15(af, bf); ok {
					return cmp, true
				}
			}
		}
		if a.Rat != nil || b.Rat != nil || a.hasFloat || b.hasFloat {
			return compareNumbersExact(a, b), true
		}
		return CompareDecimal(a.Number, b.Number), true
	case "text":
		return strings.Compare(a.Folded, b.Folded), true
	case "boolean":
		if a.Boolean == b.Boolean {
			return 0, true
		}
		if a.Boolean {
			return 1, true
		}
		return -1, true
	}
	return 0, false
}

func blankAs(kind string) EvalValue {
	switch kind {
	case "text":
		return TextValue("")
	case "boolean":
		return EvalValue{Kind: "boolean"}
	}
	return EvalValue{Kind: "number", Number: Decimal{Digits: "0"}}
}

func AsRat(v EvalValue) (*big.Rat, *EvalValue) {
	switch v.Kind {
	case "error":
		return nil, &v
	case "blank":
		return new(big.Rat), nil
	case "boolean":
		if v.Boolean {
			return big.NewRat(1, 1), nil
		}
		return new(big.Rat), nil
	case "number":
		r, ok := ValueToRat(v)
		if !ok {
			e := ErrorValue("#NUM!")
			return nil, &e
		}
		return r, nil
	case "text":
		s := strings.TrimSpace(v.Text)
		percent := strings.HasSuffix(s, "%")
		if percent {
			s = strings.TrimSpace(strings.TrimSuffix(s, "%"))
		}
		d, ok := ParseDecimal(s)
		if !ok {
			e := ErrorValue("#VALUE!")
			return nil, &e
		}
		if percent {
			d.Exponent -= 2
		}
		r, ok := DecimalToRat(d)
		if !ok {
			e := ErrorValue("#NUM!")
			return nil, &e
		}
		return r, nil
	}
	e := ErrorValue("#VALUE!")
	return nil, &e
}

func AsBool(v EvalValue) (bool, *EvalValue) {
	switch v.Kind {
	case "error":
		return false, &v
	case "boolean":
		return v.Boolean, nil
	case "blank":
		return false, nil
	case "text":
		if b, ok := excelformula.BooleanText(v.Text); ok {
			return b, nil
		}
	case "number":
		return IsNonZero(v), nil
	}
	e := ErrorValue("#VALUE!")
	return false, &e
}

func asFloat64(v EvalValue) (float64, *EvalValue) {
	switch v.Kind {
	case "error":
		return 0, &v
	case "blank":
		return 0, nil
	case "boolean":
		if v.Boolean {
			return 1, nil
		}
		return 0, nil
	case "number":
		f, ok := evalValueFloat64(v)
		if !ok {
			e := ErrorValue("#NUM!")
			return 0, &e
		}
		return f, nil
	case "text":
		r, errVal := AsRat(v)
		if errVal != nil {
			return 0, errVal
		}
		f, _ := r.Float64()
		return f, nil
	}
	e := ErrorValue("#VALUE!")
	return 0, &e
}

func FormatDecimalText(v EvalValue) string {
	if v.Rat != nil {
		if s, ok := ExactRatDecimalString(v.Rat, 15); ok {
			return trimTrailingDecimalZeros(s)
		}
		f, _ := v.Rat.Float64()
		return strconv.FormatFloat(f, 'G', 15, 64)
	}
	if v.hasFloat {
		f := v.floatVal
		if f == 0 {
			return "0"
		}
		if math.Abs(f) <= 1<<53 && math.Trunc(f) == f {
			return strconv.FormatInt(int64(f), 10)
		}
		r := new(big.Rat).SetFloat64(f)
		if s, ok := ExactRatDecimalString(r, 15); ok {
			return trimTrailingDecimalZeros(s)
		}
		return strconv.FormatFloat(f, 'G', 15, 64)
	}
	d := v.Number
	if d.Digits == "" || d.Digits == "0" {
		return "0"
	}
	if r, ok := DecimalToRat(d); ok {
		if s, ok := ExactRatDecimalString(r, 15); ok {
			return trimTrailingDecimalZeros(s)
		}
	}
	sign := ""
	if d.Negative {
		sign = "-"
	}
	if d.Exponent == 0 {
		return sign + d.Digits
	}
	if len(d.Digits) == 1 {
		return sign + d.Digits + "E" + strconv.FormatInt(d.Exponent, 10)
	}
	exp := d.Exponent + int64(len(d.Digits)-1)
	return sign + d.Digits[:1] + "." + d.Digits[1:] + "E" + strconv.FormatInt(exp, 10)
}

func trimTrailingDecimalZeros(s string) string {
	if !strings.ContainsRune(s, '.') {
		return s
	}
	s = strings.TrimRight(s, "0")
	return strings.TrimRight(s, ".")
}

func Power(a, b *big.Rat) EvalValue {
	if a.Sign() == 0 && b.Sign() == 0 {
		return ErrorValue("#NUM!")
	}
	if a.Sign() == 0 && b.Sign() < 0 {
		return ErrorValue("#DIV/0!")
	}
	if b.IsInt() && b.Num().IsInt64() {
		exp := b.Num().Int64()
		if exp >= -64 && exp <= 64 {
			res := big.NewRat(1, 1)
			base := new(big.Rat).Set(a)
			neg := exp < 0
			if neg {
				exp = -exp
			}
			for exp > 0 {
				if exp&1 != 0 {
					res.Mul(res, base)
					if res.Num().BitLen() > formats.ConditionalArithBits || res.Denom().BitLen() > formats.ConditionalArithBits {
						goto floatPow
					}
				}
				exp >>= 1
				if exp > 0 {
					base.Mul(base, base)
					if base.Num().BitLen() > formats.ConditionalArithBits || base.Denom().BitLen() > formats.ConditionalArithBits {
						goto floatPow
					}
				}
			}
			if neg {
				if res.Sign() == 0 {
					return ErrorValue("#DIV/0!")
				}
				res.Inv(res)
			}
			return RatToValue(res)
		}
	}
floatPow:
	af, _ := a.Float64()
	bf, _ := b.Float64()
	res := math.Pow(af, bf)
	if math.IsNaN(res) || math.IsInf(res, 0) {
		return ErrorValue("#NUM!")
	}
	d, ok := ParseDecimal(strconv.FormatFloat(res, 'g', 15, 64))
	if !ok {
		return ErrorValue("#NUM!")
	}
	return NumberValue(d)
}

func typedKey(v EvalValue) string {
	switch v.Kind {
	case "number":
		d := evalValueDecimal(v)
		return "n" + strconv.FormatBool(d.Negative) + d.Digits + "e" + strconv.FormatInt(d.Exponent, 10)
	case "text":
		return "t" + v.Folded
	case "boolean":
		if v.Boolean {
			return "b1"
		}
		return "b0"
	case "error":
		return "e" + v.Text
	default:
		return "z"
	}
}

func appendTypedKeyPart(dst []byte, v EvalValue) []byte {
	switch v.Kind {
	case "number":
		d := evalValueDecimal(v)
		var expBuf [24]byte
		exp := strconv.AppendInt(expBuf[:0], d.Exponent, 10)
		boolStr := "false"
		if d.Negative {
			boolStr = "true"
		}
		n := 1 + len(boolStr) + len(d.Digits) + 1 + len(exp)
		if n < 128 {
			dst = append(dst, byte(n))
		} else {
			dst = binary.AppendUvarint(dst, uint64(n))
		}
		dst = append(dst, 'n')
		dst = append(dst, boolStr...)
		dst = append(dst, d.Digits...)
		dst = append(dst, 'e')
		return append(dst, exp...)
	case "text":
		n := 1 + len(v.Folded)
		if n < 128 {
			dst = append(dst, byte(n))
		} else {
			dst = binary.AppendUvarint(dst, uint64(n))
		}
		dst = append(dst, 't')
		return append(dst, v.Folded...)
	case "boolean":
		if v.Boolean {
			return append(dst, 2, 'b', '1')
		}
		return append(dst, 2, 'b', '0')
	case "error":
		n := 1 + len(v.Text)
		if n < 128 {
			dst = append(dst, byte(n))
		} else {
			dst = binary.AppendUvarint(dst, uint64(n))
		}
		dst = append(dst, 'e')
		return append(dst, v.Text...)
	default:
		return append(dst, 1, 'z')
	}
}

func maybeNumericTextBytes(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	c := b[0]
	if c >= '0' && c <= '9' || c == '+' || c == '-' || c == '.' {
		return true
	}
	if c > ' ' && c < 0x80 {
		return false
	}
	trimmed := bytes.TrimSpace(b)
	if len(trimmed) == 0 {
		return false
	}
	c = trimmed[0]
	return c >= '0' && c <= '9' || c == '+' || c == '-' || c == '.'
}

func appendASCIIFoldedTextKeyPart(dst, raw []byte) ([]byte, bool) {
	for i := 0; i < len(raw); i++ {
		if raw[i] >= 0x80 {
			return dst, false
		}
	}
	n := 1 + len(raw)
	if n < 128 {
		dst = append(dst, byte(n))
	} else {
		dst = binary.AppendUvarint(dst, uint64(n))
	}
	dst = append(dst, 't')
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c >= 'a' && c <= 'z' {
			c -= 'a' - 'A'
		}
		dst = append(dst, c)
	}
	return dst, true
}

func appendSimpleIntKeyPart(dst, raw []byte) ([]byte, bool) {
	n := len(raw)
	if n == 0 {
		return dst, false
	}
	if n == 1 {
		c := raw[0]
		if c < '0' || c > '9' {
			return dst, false
		}
		return append(dst, 9, 'n', 'f', 'a', 'l', 's', 'e', c, 'e', '0'), true
	}
	start := 0
	neg := false
	if raw[0] == '-' {
		neg = true
		start = 1
	}
	if start >= n || raw[start] < '1' || raw[start] > '9' {
		return dst, false
	}
	for i := start + 1; i < n; i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return dst, false
		}
	}
	end := n
	for end > start && raw[end-1] == '0' {
		end--
	}
	digits := raw[start:end]
	exp := int64(n - end)
	var expBuf [24]byte
	expBytes := strconv.AppendInt(expBuf[:0], exp, 10)
	boolStr := "false"
	if neg {
		boolStr = "true"
	}
	total := 1 + len(boolStr) + len(digits) + 1 + len(expBytes)
	if total < 128 {
		dst = append(dst, byte(total))
	} else {
		dst = binary.AppendUvarint(dst, uint64(total))
	}
	dst = append(dst, 'n')
	dst = append(dst, boolStr...)
	dst = append(dst, digits...)
	dst = append(dst, 'e')
	return append(dst, expBytes...), true
}

func groupKey(v EvalValue) string {
	if v.Kind == "text" {
		if v.Text == "" {
			return "z"
		}
		if maybeNumericText(v.Text) {
			if d, ok := parseDecimalFast(strings.TrimSpace(v.Text)); ok {
				return typedKey(NumberValue(d))
			}
		}
	}
	return typedKey(v)
}

func hasWildcardChar(s string) bool {
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '*', '?', '~':
			return true
		}
	}
	return false
}

func appendFoldedTextKeyPart(dst []byte, s string) []byte {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return appendTypedKeyPart(dst, TextValue(s))
		}
	}
	n := 1 + len(s)
	if n < 128 {
		dst = append(dst, byte(n))
	} else {
		dst = binary.AppendUvarint(dst, uint64(n))
	}
	dst = append(dst, 't')
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' {
			c -= 'a' - 'A'
		}
		dst = append(dst, c)
	}
	return dst
}

// AppendLookupKeyPart appends the length-prefixed lookup key for v directly
// into dst without allocating intermediate strings, matching LookupKey+Tuple.
func AppendLookupKeyPart(dst []byte, v EvalValue, match bool) ([]byte, bool) {
	if v.CalculatedFloat || v.Rat != nil {
		return dst, false
	}
	if v.Kind == "blank" {
		v = EvalValue{Kind: "number", Number: Decimal{Digits: "0"}}
	}
	if match {
		if v.Kind == "text" && hasWildcardChar(v.Text) {
			return dst, false
		}
		return appendTypedKeyPart(dst, v), true
	}
	if v.Kind == "text" {
		text := v.Text
		if len(text) > 0 && (text[0] == '<' || text[0] == '>') {
			return dst, false
		}
		trimmed := text
		hadEq := false
		if len(text) > 0 && text[0] == '=' {
			trimmed = text[1:]
			hadEq = true
		}
		if hasWildcardChar(trimmed) || (len(trimmed) > 0 && trimmed[0] == '#') {
			return dst, false
		}
		if len(trimmed) == 4 && strings.EqualFold(trimmed, "TRUE") {
			return append(dst, 2, 'b', '1'), true
		}
		if strings.EqualFold(trimmed, "FALSE") {
			return append(dst, 2, 'b', '0'), true
		}
		if trimmed == "" {
			return append(dst, 1, 'z'), true
		}
		if maybeNumericText(trimmed) {
			if d, ok := parseDecimalFast(strings.TrimSpace(trimmed)); ok {
				return appendTypedKeyPart(dst, NumberValue(d)), true
			}
		}
		if hadEq {
			return appendFoldedTextKeyPart(dst, trimmed), true
		}
		return appendTypedKeyPart(dst, v), true
	}
	return appendTypedKeyPart(dst, v), true
}

func LookupKey(v EvalValue, match bool) (string, bool) {
	// A rounded calculated criterion may compare equal to several different
	// exact source keys. Only use the direct lookup if equality is exact.
	if v.CalculatedFloat || v.Rat != nil {
		return "", false
	}
	if match {
		if v.Kind == "blank" {
			v = IntValue(0)
		}
		if v.Kind == "text" && hasWildcardChar(v.Text) {
			return "", false
		}
		return typedKey(v), true
	}
	if v.Kind == "blank" {
		v = IntValue(0)
	}
	if v.Kind == "text" {
		text := v.Text
		if len(text) > 0 && (text[0] == '<' || text[0] == '>') {
			return "", false
		}
		trimmed := strings.TrimPrefix(text, "=")
		if hasWildcardChar(trimmed) || (len(trimmed) > 0 && trimmed[0] == '#') {
			return "", false
		}
		if strings.EqualFold(trimmed, "TRUE") || strings.EqualFold(trimmed, "FALSE") {
			return typedKey(BoolValue(strings.EqualFold(trimmed, "TRUE"))), true
		}
		if len(trimmed) != len(text) {
			v = TextValue(trimmed)
		}
	}
	return groupKey(v), true
}

// DecodeOperand converts a source cell operand into a typed conditional value
// while enforcing operand and per-request text budgets.
func DecodeOperand(cell CellOperand, textBytes *int) (EvalValue, string) {
	if cell.CacheMissing {
		return EvalValue{}, "所引用公式没有保存计算结果"
	}
	if len(cell.Raw) > formats.ConditionalOperandBytes || len(cell.Raw) > *textBytes {
		return EvalValue{}, "条件操作数超过本次文本容量"
	}
	*textBytes -= len(cell.Raw)
	switch cell.Type {
	case "e":
		return EvalValue{Kind: "error", Text: cell.Raw}, ""
	case "s", "str", "inlineStr", "text", "string":
		return TextValue(cell.Raw), ""
	case "b":
		switch strings.ToUpper(cell.Raw) {
		case "TRUE", "1":
			return EvalValue{Kind: "boolean", Boolean: true}, ""
		case "FALSE", "0":
			return EvalValue{Kind: "boolean"}, ""
		}
		return EvalValue{}, "布尔源值无效"
	case "", "n":
		if cell.Raw == "" {
			return EvalValue{Kind: "blank"}, ""
		}
		number, ok := ParseDecimal(cell.Raw)
		if !ok {
			return EvalValue{}, "数值源值无效，未按文本或零替代"
		}
		return EvalValue{Kind: "number", Number: number}, ""
	default:
		return EvalValue{}, "条件规则遇到尚未支持的源类型"
	}
}
