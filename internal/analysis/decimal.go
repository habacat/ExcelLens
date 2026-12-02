package analysis

import (
	"fmt"
	"math/big"
	"strings"
)

const maxSourceNumberBytes = 512

// Decimal parses the exact finite decimal representation, including exponent
// notation, without passing through binary float64. A long account number is
// never approximated. Numeric calculations refuse infinite/NaN inputs.
func Decimal(input string) (*big.Rat, bool) {
	n, ok := parseExactCore(input, false, false)
	if !ok {
		return nil, false
	}
	if n.rat != nil {
		return n.rat, true
	}
	return fixed128ToRat(n.lo, n.hi, n.scale), true
}

func decimalExact(v *big.Rat) string {
	if v == nil {
		return ""
	}
	if v.IsInt() {
		return v.Num().String()
	}
	// If the denominator is a power of 2 and 5 only, represent exactly as a
	// finite decimal. Otherwise retain the exact fraction for traceability.
	den := v.Denom()
	two := den.TrailingZeroBits()
	if two > 320 {
		return v.RatString()
	}
	d := new(big.Int).Rsh(new(big.Int).Set(den), two)
	five := uint(0)
	quotient, remainder := new(big.Int), new(big.Int)
	for d.Cmp(big.NewInt(1)) > 0 && five < 320 {
		quotient.QuoRem(d, big.NewInt(5), remainder)
		if remainder.Sign() != 0 {
			return v.RatString()
		}
		d, quotient = quotient, d
		five++
	}
	if d.Cmp(big.NewInt(1)) == 0 {
		out := v.FloatString(int(max(two, five)))
		return strings.TrimRight(strings.TrimRight(out, "0"), ".")
	}
	return v.RatString()
}
func decimalDisplay(v *big.Rat, precision int) string {
	if v == nil {
		return ""
	}
	if precision < 0 || precision > 10 {
		precision = 2
	}
	out := v.FloatString(precision)
	// Normalize the visual -0 after display rounding, never the underlying value.
	if strings.HasPrefix(out, "-") && strings.Trim(out[1:], "0.") == "" {
		out = out[1:]
	}
	if len(out) > 1024 {
		return fmt.Sprintf("%s…", out[:1000])
	}
	return out
}

// ExactDecimalString shares the analysis engine's finite-decimal rendering.
// Non-terminating values retain an exact rational representation.
func ExactDecimalString(value *big.Rat) string { return decimalExact(value) }

// AccountingDecimal is an explicit opt-in parser for imported financial
// exports. Regular Decimal retains its strict grammar (e.g. "1,234" remains
// invalid in formulas) while imported literals may contain thousands groups
// and accounting parentheses. All arithmetic remains exact big.Rat.
func AccountingDecimal(raw string) (*big.Rat, bool) {
	n, ok := parseExactCore(raw, true, false)
	if !ok {
		return nil, false
	}
	if n.rat != nil {
		return n.rat, true
	}
	return fixed128ToRat(n.lo, n.hi, n.scale), true
}

// IsAccountingNumericLiteral rejects identifiers like 0000123 even if the
// string otherwise looks numeric. Do not reformat the user's original text.
func IsAccountingNumericLiteral(raw string) bool {
	_, ok := parseExactCore(raw, true, true)
	return ok
}

// AccountingNumericValue combines identifier protection and exact parsing so
// a caller needing the number does not parse each imported literal twice.
func AccountingNumericValue(raw string) (*big.Rat, bool) {
	n, ok := parseExactCore(raw, true, true)
	if !ok {
		return nil, false
	}
	if n.rat != nil {
		return n.rat, true
	}
	return fixed128ToRat(n.lo, n.hi, n.scale), true
}

// normalizeAccountingNumber accepts only genuine 3-digit grouping and
// accounting parentheses; malformed or ambiguous grouping remains text.
func normalizeAccountingNumber(s string) (string, bool) {
	if len(s) > 2 && s[0] == '(' && s[len(s)-1] == ')' {
		s = "-" + strings.TrimSpace(s[1:len(s)-1])
	}
	if !strings.Contains(s, ",") {
		return s, true
	}
	begin := 0
	if s[0] == '-' || s[0] == '+' {
		begin++
	}
	end := len(s)
	if i := strings.IndexAny(s, "eE"); i >= 0 {
		end = i
	}
	if dot := strings.IndexByte(s[:end], '.'); dot >= 0 {
		end = dot
	}
	whole := s[begin:end]
	groups := strings.Split(whole, ",")
	if len(groups) < 2 || len(groups[0]) == 0 || len(groups[0]) > 3 || groups[0] == "0" {
		return "", false
	}
	for i, g := range groups {
		if i > 0 && len(g) != 3 {
			return "", false
		}
		for _, c := range g {
			if c < '0' || c > '9' {
				return "", false
			}
		}
	}
	return s[:begin] + strings.ReplaceAll(whole, ",", "") + s[end:], true
}

// IsNumericLiteral is deliberately conservative for user-edited cells. Textual
// IDs with leading zeros stay text; a user may explicitly convert them with a
// "number" calculated field if numeric arithmetic is intended.
func IsNumericLiteral(raw string) bool {
	_, ok := parseExactCore(raw, false, true)
	return ok
}
