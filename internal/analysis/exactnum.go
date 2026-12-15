package analysis

import (
	"bytes"
	"math"
	"math/big"
	"math/bits"
	"strings"
)

const maxFixedScale = 18

var pow10 = [19]uint64{
	1,
	10,
	100,
	1000,
	10000,
	100000,
	1000000,
	10000000,
	100000000,
	1000000000,
	10000000000,
	100000000000,
	1000000000000,
	10000000000000,
	100000000000000,
	1000000000000000,
	10000000000000000,
	100000000000000000,
	1000000000000000000,
}

type fixed128 struct {
	lo    uint64
	hi    uint64
	scale uint8
}

// ExactNum represents a lossless exact rational value using a zero-allocation
// signed 128-bit fixed-point fast path (mantissa * 10^(-scale), scale 0..18,
// range ±1.70e38) with seamless exact fallback to *big.Rat for fractions,
// exponents beyond scale 18, or values exceeding 128 bits.
//
// The zero value of ExactNum is exact zero (0). Values are immutable.
type ExactNum struct {
	lo    uint64
	hi    uint64
	scale uint8
	rat   *big.Rat
}

// ExactNumFromRat wraps an exact rational into an ExactNum (copying r so the
// returned value is immutable). A nil r produces exact zero.
func ExactNumFromRat(r *big.Rat) ExactNum {
	if r == nil || r.Sign() == 0 {
		return ExactNum{}
	}
	return ExactNum{rat: new(big.Rat).Set(r)}
}

// IsZero reports whether n equals exact zero.
func (n ExactNum) IsZero() bool {
	if n.rat != nil {
		return n.rat.Sign() == 0
	}
	return n.lo == 0 && n.hi == 0
}

// IsFixed reports whether n is stored in the zero-allocation 128-bit
// fixed-point representation (without a *big.Rat fallback).
func (n ExactNum) IsFixed() bool {
	return n.rat == nil
}

// Rat returns a freshly allocated *big.Rat equal to n.
func (n ExactNum) Rat() *big.Rat {
	if n.rat != nil {
		return new(big.Rat).Set(n.rat)
	}
	return fixed128ToRat(n.lo, n.hi, n.scale)
}

// Sub subtracts exactly. Negating the least signed 128-bit mantissa needs
// one more bit, even when the final difference would fit.
func (n ExactNum) Sub(other ExactNum) (ExactNum, error) {
	if other.rat == nil && !(other.hi == 1<<63 && other.lo == 0) {
		lo, borrow := bits.Sub64(0, other.lo, 0)
		hi, _ := bits.Sub64(0, other.hi, borrow)
		return n.Add(ExactNum{lo: lo, hi: hi, scale: other.scale})
	}
	delta := n.Rat()
	delta.Sub(delta, other.Rat())
	if err := checkRational(delta); err != nil {
		return ExactNum{}, err
	}
	return ExactNum{rat: delta}, nil
}

// Cmp compares n and other exactly, returning -1, 0, or +1.
func (n ExactNum) Cmp(other ExactNum) int {
	if n.rat == nil && other.rat == nil {
		return cmpFixed128(n.lo, n.hi, n.scale, other.lo, other.hi, other.scale)
	}
	var a, b *big.Rat
	if n.rat != nil {
		a = n.rat
	} else {
		a = fixed128ToRat(n.lo, n.hi, n.scale)
	}
	if other.rat != nil {
		b = other.rat
	} else {
		b = fixed128ToRat(other.lo, other.hi, other.scale)
	}
	return a.Cmp(b)
}

type byteSeq interface {
	~string | ~[]byte
}

// ParseExactNum parses an exact number in a single pass with zero heap
// allocations for all 128-bit fixed-point numbers (scale 0..18) and for all
// rejected non-numeric inputs.
//
// When accounting is false, it matches Decimal grammar identically.
// When accounting is true, it matches AccountingNumericValue grammar
// identically (accounting parentheses, strict 3-digit comma grouping, and
// leading-zero identifier rejection).
func ParseExactNum(input string, accounting bool) (ExactNum, bool) {
	return parseExactCore(input, accounting, accounting)
}

// ParseExactNumBytes parses an exact number directly from a UTF-8 byte slice
// with zero heap allocations for all 128-bit fixed-point numbers (scale 0..18)
// and for all rejected non-numeric inputs. Its grammar and results match
// ParseExactNum(string(input), accounting) identically.
func ParseExactNumBytes(input []byte, accounting bool) (ExactNum, bool) {
	return parseExactSeq(input, bytes.TrimSpace, accounting, accounting)
}

// ParseExactLiteral parses a strict non-accounting numeric literal while
// rejecting leading-zero identifiers (matching IsNumericLiteral grammar).
func ParseExactLiteral(input string) (ExactNum, bool) {
	return parseExactCore(input, false, true)
}

// ParseExactLiteralBytes parses a strict non-accounting numeric literal
// directly from a UTF-8 byte slice while rejecting leading-zero identifiers,
// matching ParseExactLiteral(string(input)) identically with zero heap
// allocations on fixed-point numbers and rejected inputs.
func ParseExactLiteralBytes(input []byte) (ExactNum, bool) {
	return parseExactSeq(input, bytes.TrimSpace, false, true)
}

func parseAccountingExact(input string) (ExactNum, bool) {
	return parseExactCore(input, true, false)
}

func isASCIISpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f'
}

func trimSpaceSeq[S byteSeq](s S, trimUnicode func(S) S) S {
	start := 0
	end := len(s)
	for start < end && isASCIISpace(s[start]) {
		start++
	}
	for end > start && isASCIISpace(s[end-1]) {
		end--
	}
	s = s[start:end]
	if len(s) > 0 && (s[0] >= 0x80 || s[len(s)-1] >= 0x80) {
		return trimUnicode(s)
	}
	return s
}

func parseExactCore(input string, allowAccounting bool, rejectLeadingZero bool) (ExactNum, bool) {
	return parseExactSeq(input, strings.TrimSpace, allowAccounting, rejectLeadingZero)
}

func parseExactSeq[S byteSeq](input S, trimUnicode func(S) S, allowAccounting bool, rejectLeadingZero bool) (ExactNum, bool) {
	s := trimSpaceSeq(input, trimUnicode)
	if len(s) == 0 {
		return ExactNum{}, false
	}
	// Imported literals historically apply the byte limit to the normalized
	// amount. AccountingDecimal and strict literals limit the source spelling.
	if len(s) > maxSourceNumberBytes && (!allowAccounting || !rejectLeadingZero) {
		return ExactNum{}, false
	}
	signed := s[0] == '-' || s[0] == '+' || s[0] == '('
	neg := false
	if allowAccounting && len(s) > 2 && s[0] == '(' && s[len(s)-1] == ')' {
		neg = true
		s = trimSpaceSeq(s[1:len(s)-1], trimUnicode)
		if len(s) == 0 || s[0] == '-' || s[0] == '+' {
			return ExactNum{}, false
		}
	} else {
		switch s[0] {
		case '-':
			neg = true
			s = s[1:]
		case '+':
			s = s[1:]
		}
		if len(s) == 0 {
			return ExactNum{}, false
		}
	}
	c0 := s[0]
	if (c0 < '0' || c0 > '9') && c0 != '.' {
		return ExactNum{}, false
	}
	if rejectLeadingZero && len(s) > 1 && c0 == '0' && s[1] >= '0' && s[1] <= '9' {
		return ExactNum{}, false
	}
	// Bank amounts and identifiers admitted above commonly contain only a
	// sign, integral digits and a short fractional part. Two base-10 limbs
	// avoid repeated 128-bit multiplication in the general grammar.
	if len(s) <= 37 {
		if value, ok := plainFixed(s, neg); ok {
			return value, true
		}
	}
	if len(s) >= maxSourceNumberBytes {
		length := len(s)
		if signed {
			length++
		}
		if length > maxSourceNumberBytes {
			if length > maxSourceNumberBytes+maxSourceNumberBytes/3 {
				return ExactNum{}, false
			}
			for i := 0; i < len(s); i++ {
				if s[i] == ',' {
					length--
				}
			}
			if length > maxSourceNumberBytes {
				return ExactNum{}, false
			}
		}
	}

	var ulo, uhi uint64
	hasDigit := false
	dot := false
	dec := 0
	trailingZeros := 0
	overflow := false
	sawComma := false
	groupLen := 0
	firstDigit := byte(0)
	expIdx := -1
	slashIdx := -1

	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= '0' && c <= '9' {
			if !dot && !sawComma && groupLen == 0 {
				firstDigit = c
			}
			hasDigit = true
			if !dot {
				groupLen++
			} else {
				dec++
			}
			if !overflow {
				if c == '0' {
					if ulo != 0 || uhi != 0 {
						trailingZeros++
					}
				} else {
					if trailingZeros > 0 {
						var ok bool
						ulo, uhi, ok = mulUint128ByPow10(ulo, uhi, trailingZeros)
						if !ok {
							overflow = true
						}
						trailingZeros = 0
					}
					if !overflow {
						if uhi == 0 && ulo <= (math.MaxUint64-9)/10 {
							ulo = ulo*10 + uint64(c-'0')
							continue
						}
						p0hi, p0lo := bits.Mul64(ulo, 10)
						p1hi, p1lo := bits.Mul64(uhi, 10)
						if p1hi != 0 {
							overflow = true
						} else {
							nhi, c1 := bits.Add64(p1lo, p0hi, 0)
							nlo, c2 := bits.Add64(p0lo, uint64(c-'0'), 0)
							nhi, c3 := bits.Add64(nhi, 0, c2)
							if c1 != 0 || c3 != 0 {
								overflow = true
							} else {
								ulo, uhi = nlo, nhi
							}
						}
					}
				}
			}
			continue
		}
		if c == '.' {
			if dot {
				return ExactNum{}, false
			}
			if sawComma && groupLen != 3 {
				return ExactNum{}, false
			}
			dot = true
			continue
		}
		if c == ',' {
			if !allowAccounting || dot {
				return ExactNum{}, false
			}
			if !sawComma {
				if groupLen == 0 || groupLen > 3 || (groupLen == 1 && firstDigit == '0') {
					return ExactNum{}, false
				}
				sawComma = true
			} else if groupLen != 3 {
				return ExactNum{}, false
			}
			groupLen = 0
			continue
		}
		if c == 'e' || c == 'E' {
			if sawComma && !dot && groupLen != 3 {
				return ExactNum{}, false
			}
			expIdx = i
			break
		}
		if c == '/' {
			if dot || sawComma || !hasDigit {
				return ExactNum{}, false
			}
			slashIdx = i
			break
		}
		return ExactNum{}, false
	}

	if slashIdx >= 0 {
		return parseExactFraction(s[:slashIdx], s[slashIdx+1:], neg)
	}
	if !dot && expIdx < 0 && sawComma && groupLen != 3 {
		return ExactNum{}, false
	}
	if !hasDigit {
		return ExactNum{}, false
	}

	exponent := 0
	if expIdx >= 0 {
		expStr := s[expIdx+1:]
		if len(expStr) == 0 {
			return ExactNum{}, false
		}
		expNeg := false
		ei := 0
		switch expStr[0] {
		case '-':
			expNeg = true
			ei = 1
		case '+':
			ei = 1
		}
		if ei >= len(expStr) {
			return ExactNum{}, false
		}
		expVal := 0
		for ; ei < len(expStr); ei++ {
			c := expStr[ei]
			if c < '0' || c > '9' {
				return ExactNum{}, false
			}
			if expVal <= 308 {
				expVal = expVal*10 + int(c-'0')
			}
		}
		if expVal > 308 {
			return ExactNum{}, false
		}
		if expNeg {
			exponent = -expVal
		} else {
			exponent = expVal
		}
	}

	if !overflow && ulo == 0 && uhi == 0 {
		return ExactNum{}, true
	}

	exp10 := trailingZeros - dec + exponent
	if !overflow {
		if exp10 == 0 {
			if lo, hi, ok := uint128ToSigned(ulo, uhi, neg); ok {
				return ExactNum{lo: lo, hi: hi, scale: 0}, true
			}
		} else if exp10 < 0 {
			sc := -exp10
			if sc <= maxFixedScale {
				if lo, hi, ok := uint128ToSigned(ulo, uhi, neg); ok {
					return ExactNum{lo: lo, hi: hi, scale: uint8(sc)}, true
				}
			}
		} else if exp10 <= 38 {
			if mlo, mhi, ok := mulUint128ByPow10(ulo, uhi, exp10); ok {
				if lo, hi, ok := uint128ToSigned(mlo, mhi, neg); ok {
					return ExactNum{lo: lo, hi: hi, scale: 0}, true
				}
			}
		}
	}

	mant := s
	if expIdx >= 0 {
		mant = s[:expIdx]
	}
	return buildFallbackRat(mant, neg, dec-exponent)
}

// plainFixed accepts up to 36 digits, so the signed mantissa always fits.
func plainFixed[S byteSeq](s S, neg bool) (ExactNum, bool) {
	var upper, lower uint64
	digits, dot := 0, -1
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '.' && dot < 0 {
			dot = digits
			continue
		}
		if c < '0' || c > '9' {
			return ExactNum{}, false
		}
		if digits == 18 {
			upper, lower = lower, 0
		}
		lower = lower*10 + uint64(c-'0')
		digits++
	}
	if digits == 0 || digits > 36 {
		return ExactNum{}, false
	}
	scale := 0
	if dot >= 0 {
		scale = digits - dot
		if scale > maxFixedScale {
			return ExactNum{}, false
		}
	}
	// Let the general path normalize trailing fractional zeroes.
	if scale > 0 && s[len(s)-1] == '0' {
		return ExactNum{}, false
	}
	var hi uint64
	if digits > 18 {
		var lo, carry uint64
		hi, lo = bits.Mul64(upper, pow10[digits-18])
		lower, carry = bits.Add64(lo, lower, 0)
		hi += carry
	}
	lo, hi, _ := uint128ToSigned(lower, hi, neg)
	return ExactNum{lo: lo, hi: hi, scale: uint8(scale)}, true
}

func parseExactFraction[S byteSeq](numStr, denStr S, neg bool) (ExactNum, bool) {
	if len(numStr) == 0 || len(denStr) == 0 {
		return ExactNum{}, false
	}
	denNeg := false
	di := 0
	switch denStr[0] {
	case '-':
		denNeg = true
		di = 1
	case '+':
		di = 1
	}
	if di >= len(denStr) {
		return ExactNum{}, false
	}
	denNonZero := false
	var denVal uint64
	denFits64 := true
	for i := di; i < len(denStr); i++ {
		c := denStr[i]
		if c < '0' || c > '9' {
			return ExactNum{}, false
		}
		if c != '0' {
			denNonZero = true
		}
		if denFits64 {
			d := uint64(c - '0')
			if denVal > (math.MaxInt64-d)/10 {
				denFits64 = false
			} else {
				denVal = denVal*10 + d
			}
		}
	}
	if !denNonZero {
		return ExactNum{}, false
	}
	var numVal uint64
	numFits64 := true
	for i := 0; i < len(numStr); i++ {
		d := uint64(numStr[i] - '0')
		if numVal > (math.MaxInt64-d)/10 {
			numFits64 = false
			break
		}
		numVal = numVal*10 + d
	}
	if numFits64 && denFits64 {
		n := int64(numVal)
		if neg != denNeg {
			n = -n
		}
		return ExactNum{rat: new(big.Rat).SetFrac64(n, int64(denVal))}, true
	}
	n, nok := new(big.Int).SetString(string(numStr), 10)
	d, dok := new(big.Int).SetString(string(denStr[di:]), 10)
	if !nok || !dok || d.Sign() == 0 {
		return ExactNum{}, false
	}
	if neg != denNeg {
		n.Neg(n)
	}
	return ExactNum{rat: new(big.Rat).SetFrac(n, d)}, true
}

func buildFallbackRat[S byteSeq](mant S, neg bool, shift int) (ExactNum, bool) {
	var buf [maxSourceNumberBytes + 1]byte
	n := 0
	if neg {
		buf[n] = '-'
		n++
	}
	for i := 0; i < len(mant); i++ {
		c := mant[i]
		if c >= '0' && c <= '9' {
			buf[n] = c
			n++
		}
	}
	numerator, ok := new(big.Int).SetString(string(buf[:n]), 10)
	if !ok {
		return ExactNum{}, false
	}
	if shift < 0 {
		numerator.Mul(numerator, new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(-shift)), nil))
		return ExactNum{rat: new(big.Rat).SetInt(numerator)}, true
	}
	if shift == 0 {
		return ExactNum{rat: new(big.Rat).SetInt(numerator)}, true
	}
	denominator := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(shift)), nil)
	return ExactNum{rat: new(big.Rat).SetFrac(numerator, denominator)}, true
}

func mulUint128ByUint64(ulo, uhi, m uint64) (uint64, uint64, bool) {
	p0hi, p0lo := bits.Mul64(ulo, m)
	p1hi, p1lo := bits.Mul64(uhi, m)
	if p1hi != 0 {
		return 0, 0, false
	}
	rhi, carry := bits.Add64(p1lo, p0hi, 0)
	if carry != 0 {
		return 0, 0, false
	}
	return p0lo, rhi, true
}

func mulUint128ByPow10(ulo, uhi uint64, exp int) (uint64, uint64, bool) {
	if exp == 0 || (ulo == 0 && uhi == 0) {
		return ulo, uhi, true
	}
	if exp > 38 {
		return 0, 0, false
	}
	for exp > 0 {
		step := min(exp, maxFixedScale)
		var ok bool
		ulo, uhi, ok = mulUint128ByUint64(ulo, uhi, pow10[step])
		if !ok {
			return 0, 0, false
		}
		exp -= step
	}
	return ulo, uhi, true
}

func uint128ToSigned(ulo, uhi uint64, neg bool) (uint64, uint64, bool) {
	if !neg {
		if uhi >= (1 << 63) {
			return 0, 0, false
		}
		return ulo, uhi, true
	}
	if uhi > (1<<63) || (uhi == (1<<63) && ulo != 0) {
		return 0, 0, false
	}
	slo, borrow := bits.Sub64(0, ulo, 0)
	shi, _ := bits.Sub64(0, uhi, borrow)
	return slo, shi, true
}

func absInt128(lo, hi uint64) (ulo, uhi uint64, neg bool) {
	if int64(hi) < 0 {
		var borrow uint64
		ulo, borrow = bits.Sub64(0, lo, 0)
		uhi, _ = bits.Sub64(0, hi, borrow)
		return ulo, uhi, true
	}
	return lo, hi, false
}

func cmpInt128(aLo, aHi, bLo, bHi uint64) int {
	sa, sb := int64(aHi), int64(bHi)
	if sa < sb {
		return -1
	}
	if sa > sb {
		return 1
	}
	if aLo < bLo {
		return -1
	}
	if aLo > bLo {
		return 1
	}
	return 0
}

func scaleInt128(lo, hi uint64, delta uint8) (uint64, uint64, bool) {
	if delta == 0 || (lo == 0 && hi == 0) {
		return lo, hi, true
	}
	ulo, uhi, neg := absInt128(lo, hi)
	mlo, mhi, ok := mulUint128ByUint64(ulo, uhi, pow10[delta])
	if !ok {
		return 0, 0, false
	}
	return uint128ToSigned(mlo, mhi, neg)
}

func scaleUint128(lo, hi uint64, delta uint8) (uint64, uint64, bool) {
	if delta == 0 || (lo == 0 && hi == 0) {
		return lo, hi, true
	}
	return mulUint128ByUint64(lo, hi, pow10[delta])
}

func addFixed128(aLo, aHi uint64, aScale uint8, bLo, bHi uint64, bScale uint8) (lo, hi uint64, scale uint8, ok bool) {
	if aScale == bScale {
		lo, carry := bits.Add64(aLo, bLo, 0)
		hi, _ = bits.Add64(aHi, bHi, carry)
		if int64((^(aHi ^ bHi))&(aHi^hi)) < 0 {
			return 0, 0, 0, false
		}
		if lo == 0 && hi == 0 {
			return 0, 0, 0, true
		}
		return lo, hi, aScale, true
	}
	if aLo == 0 && aHi == 0 {
		return bLo, bHi, bScale, true
	}
	if bLo == 0 && bHi == 0 {
		return aLo, aHi, aScale, true
	}
	if aScale < bScale {
		aLo, aHi, ok = scaleInt128(aLo, aHi, bScale-aScale)
		if !ok {
			return 0, 0, 0, false
		}
		scale = bScale
	} else {
		bLo, bHi, ok = scaleInt128(bLo, bHi, aScale-bScale)
		if !ok {
			return 0, 0, 0, false
		}
		scale = aScale
	}
	lo, carry := bits.Add64(aLo, bLo, 0)
	hi, _ = bits.Add64(aHi, bHi, carry)
	if int64((^(aHi ^ bHi))&(aHi^hi)) < 0 {
		return 0, 0, 0, false
	}
	if lo == 0 && hi == 0 {
		scale = 0
	}
	return lo, hi, scale, true
}

func addUFixed128(aLo, aHi uint64, aScale uint8, bLo, bHi uint64, bScale uint8) (lo, hi uint64, scale uint8, ok bool) {
	if aLo == 0 && aHi == 0 {
		return bLo, bHi, bScale, true
	}
	if bLo == 0 && bHi == 0 {
		return aLo, aHi, aScale, true
	}
	if aScale == bScale {
		scale = aScale
	} else if aScale < bScale {
		aLo, aHi, ok = scaleUint128(aLo, aHi, bScale-aScale)
		if !ok {
			return 0, 0, 0, false
		}
		scale = bScale
	} else {
		bLo, bHi, ok = scaleUint128(bLo, bHi, aScale-bScale)
		if !ok {
			return 0, 0, 0, false
		}
		scale = aScale
	}
	var c1, c2 uint64
	lo, c1 = bits.Add64(aLo, bLo, 0)
	hi, c2 = bits.Add64(aHi, bHi, c1)
	if c2 != 0 {
		return 0, 0, 0, false
	}
	return lo, hi, scale, true
}

func squareFixed128(lo, hi uint64, scale uint8) (sqLo, sqHi uint64, sqScale uint8, ok bool) {
	if lo == 0 && hi == 0 {
		return 0, 0, 0, true
	}
	if scale > 9 {
		return 0, 0, 0, false
	}
	ulo, uhi, _ := absInt128(lo, hi)
	if uhi != 0 {
		return 0, 0, 0, false
	}
	sqHi, sqLo = bits.Mul64(ulo, ulo)
	return sqLo, sqHi, scale * 2, true
}

func cmpFixed128(aLo, aHi uint64, aScale uint8, bLo, bHi uint64, bScale uint8) int {
	if aScale == bScale {
		return cmpInt128(aLo, aHi, bLo, bHi)
	}
	aZero := aLo == 0 && aHi == 0
	bZero := bLo == 0 && bHi == 0
	if aZero && bZero {
		return 0
	}
	aNeg := int64(aHi) < 0
	bNeg := int64(bHi) < 0
	if aZero {
		if bNeg {
			return 1
		}
		return -1
	}
	if bZero {
		if aNeg {
			return -1
		}
		return 1
	}
	if aNeg != bNeg {
		if aNeg {
			return -1
		}
		return 1
	}
	if aScale < bScale {
		saLo, saHi, ok := scaleInt128(aLo, aHi, bScale-aScale)
		if ok {
			return cmpInt128(saLo, saHi, bLo, bHi)
		}
		if aNeg {
			return -1
		}
		return 1
	}
	sbLo, sbHi, ok := scaleInt128(bLo, bHi, aScale-bScale)
	if ok {
		return cmpInt128(aLo, aHi, sbLo, sbHi)
	}
	if bNeg {
		return 1
	}
	return -1
}

func fixed128ToRat(lo, hi uint64, scale uint8) *big.Rat {
	if lo == 0 && hi == 0 {
		return new(big.Rat)
	}
	// Fast path: signed int64 (covers >99.9% of financial numbers).
	if (hi == 0 && lo <= math.MaxInt64) || (hi == ^uint64(0) && lo >= uint64(1)<<63) {
		n := int64(lo)
		if scale == 0 {
			return new(big.Rat).SetInt64(n)
		}
		return new(big.Rat).SetFrac64(n, int64(pow10[scale]))
	}
	ulo, uhi, neg := absInt128(lo, hi)
	num := uint128ToBigInt(ulo, uhi)
	if neg {
		num.Neg(num)
	}
	if scale == 0 {
		return new(big.Rat).SetInt(num)
	}
	return new(big.Rat).SetFrac(num, new(big.Int).SetUint64(pow10[scale]))
}

func ufixed128ToRat(lo, hi uint64, scale uint8) *big.Rat {
	if lo == 0 && hi == 0 {
		return new(big.Rat)
	}
	if hi == 0 && lo <= math.MaxInt64 {
		if scale == 0 {
			return new(big.Rat).SetInt64(int64(lo))
		}
		return new(big.Rat).SetFrac64(int64(lo), int64(pow10[scale]))
	}
	num := uint128ToBigInt(lo, hi)
	if scale == 0 {
		return new(big.Rat).SetInt(num)
	}
	return new(big.Rat).SetFrac(num, new(big.Int).SetUint64(pow10[scale]))
}

func uint128ToBigInt(ulo, uhi uint64) *big.Int {
	if uhi == 0 {
		return new(big.Int).SetUint64(ulo)
	}
	if bits.UintSize == 64 {
		return new(big.Int).SetBits([]big.Word{big.Word(ulo), big.Word(uhi)})
	}
	num := new(big.Int).SetUint64(uhi)
	num.Lsh(num, 64)
	num.Or(num, new(big.Int).SetUint64(ulo))
	return num
}
