package analysis

import (
	"fmt"
	"math/big"
	"math/bits"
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
	if den.IsUint64() {
		rest := den.Uint64() >> two
		var five uint
		for rest%5 == 0 {
			rest /= 5
			five++
		}
		if rest != 1 {
			return v.RatString()
		}
		// Rats are reduced, so the shortest non-integral finite decimal
		// has a non-zero last digit.
		return v.FloatString(int(max(two, five)))
	}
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

func displayPrecision(precision int) int {
	if precision < 0 || precision > 10 {
		return 2
	}
	return precision
}

// fixedCell renders the exact value once and rounds only its display. Like
// Rat.FloatString, halfway values round away from zero. Magnitude division by
// at least ten leaves ample headroom for the carry, including at -2^127.
func fixedCell(n ExactNum, count int64, precision int) Cell {
	precision = displayPrecision(precision)
	exact := n.ExactString()
	display := exact
	if drop := int(n.scale) - precision; drop > 0 {
		lo, hi, neg := absInt128(n.lo, n.hi)
		divisor := pow10[drop]
		lo, hi, remainder := divUint128ByUint64(lo, hi, divisor)
		if remainder >= divisor/2 {
			var carry uint64
			lo, carry = bits.Add64(lo, 1, 0)
			hi += carry
		}
		lo, hi, _ = uint128ToSigned(lo, hi, neg)
		display = ExactNumFromFixed(lo, hi, uint8(precision)).ExactString()
	}
	if precision > 0 {
		const zeros = "0000000000"
		if dot := strings.IndexByte(display, '.'); dot < 0 {
			display += "." + zeros[:precision]
		} else if pad := precision - (len(display) - dot - 1); pad > 0 {
			display += zeros[:pad]
		}
	}
	return Cell{Display: display, Exact: exact, Count: count}
}

func decimalDisplay(v *big.Rat, precision int) string {
	if v == nil {
		return ""
	}
	out := v.FloatString(displayPrecision(precision))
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
