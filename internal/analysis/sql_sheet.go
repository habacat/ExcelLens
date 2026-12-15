package analysis

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"math/bits"
	"strconv"
	"strings"
)

// ParseResultNumber accepts the engine's exact output, whose numerator can grow
// beyond the source literal limit. Only bounded integers, decimals and fractions
// can take this fallback. Source-file parsing keeps its original limits.
func ParseResultNumber(raw string) (ExactNum, bool) {
	if n, ok := ParseExactNum(raw, false); ok {
		return n, true
	}
	if len(raw) <= maxSourceNumberBytes || !snapshotExact(raw) || strings.ContainsAny(raw, "eE") {
		return ExactNum{}, false
	}
	r, ok := new(big.Rat).SetString(raw)
	if !ok || checkRational(r) != nil {
		return ExactNum{}, false
	}
	return ExactNum{rat: r}, true
}

func divUint128ByUint64(ulo, uhi, d uint64) (qlo, qhi, rem uint64) {
	qhi = uhi / d
	rhi := uhi % d
	qlo, rem = bits.Div64(rhi, ulo, d)
	return qlo, qhi, rem
}

func divUint128By10(ulo, uhi uint64) (qlo, qhi, rem uint64) {
	return divUint128ByUint64(ulo, uhi, 10)
}

// CanonicalFixed returns the unique normalized 128-bit fixed-point representation
// (minimal scale 0..18 with no trailing fractional zeroes, zero always having
// scale 0) whenever n can be represented losslessly in signed fixed128.
// Every mathematically equal rational produces the identical (lo, hi, scale).
func (n ExactNum) CanonicalFixed() (lo, hi uint64, scale uint8, ok bool) {
	if n.rat == nil {
		if n.lo == 0 && n.hi == 0 {
			return 0, 0, 0, true
		}
		lo, hi, scale = n.lo, n.hi, n.scale
		if scale > 0 {
			ulo, uhi, neg := absInt128(lo, hi)
			for scale > 0 {
				qlo, qhi, rem := divUint128By10(ulo, uhi)
				if rem != 0 {
					break
				}
				ulo, uhi = qlo, qhi
				scale--
			}
			lo, hi, _ = uint128ToSigned(ulo, uhi, neg)
		}
		return lo, hi, scale, true
	}
	if n.rat.Sign() == 0 {
		return 0, 0, 0, true
	}
	den := n.rat.Denom()
	twos := den.TrailingZeroBits()
	if twos > maxFixedScale {
		return 0, 0, 0, false
	}
	var remDen big.Int
	remDen.Rsh(den, twos)
	if !remDen.IsUint64() {
		return 0, 0, 0, false
	}
	u := remDen.Uint64()
	var fives uint
	for u%5 == 0 {
		u /= 5
		fives++
		if fives > maxFixedScale {
			return 0, 0, 0, false
		}
	}
	if u != 1 {
		return 0, 0, 0, false
	}
	sc := max(twos, fives)
	num := n.rat.Num()
	if num.BitLen() > 128 {
		return 0, 0, 0, false
	}
	var ulo, uhi uint64
	if bits.UintSize == 64 {
		w := num.Bits()
		if len(w) > 0 {
			ulo = uint64(w[0])
		}
		if len(w) > 1 {
			uhi = uint64(w[1])
		}
	} else {
		var absNum big.Int
		absNum.Abs(num)
		ulo = absNum.Uint64()
		absNum.Rsh(&absNum, 64)
		uhi = absNum.Uint64()
	}
	if shift2 := sc - twos; shift2 > 0 {
		if uhi>>(64-shift2) != 0 {
			return 0, 0, 0, false
		}
		uhi = (uhi << shift2) | (ulo >> (64 - shift2))
		ulo <<= shift2
	}
	if shift5 := sc - fives; shift5 > 0 {
		var mult uint64 = 1
		for i := uint(0); i < shift5; i++ {
			mult *= 5
		}
		var mulOK bool
		ulo, uhi, mulOK = mulUint128ByUint64(ulo, uhi, mult)
		if !mulOK {
			return 0, 0, 0, false
		}
	}
	lo, hi, ok = uint128ToSigned(ulo, uhi, num.Sign() < 0)
	if !ok {
		return 0, 0, 0, false
	}
	return lo, hi, uint8(sc), true
}

// Add computes n + other exactly using the zero-allocation fixed128 fast path
// and falling back to *big.Rat when overflow or rational operands occur.
func (n ExactNum) Add(other ExactNum) (ExactNum, error) {
	sum := n.addExact(other)
	if err := checkRational(sum.rat); err != nil {
		return ExactNum{}, err
	}
	return sum, nil
}

func (n ExactNum) addExact(other ExactNum) ExactNum {
	if n.rat == nil && other.rat == nil {
		if lo, hi, scale, ok := addFixed128(n.lo, n.hi, n.scale, other.lo, other.hi, other.scale); ok {
			return ExactNum{lo: lo, hi: hi, scale: scale}
		}
	}
	var sum *big.Rat
	switch {
	case n.rat != nil && other.rat != nil:
		sum = new(big.Rat).Add(n.rat, other.rat)
	case n.rat != nil:
		sum = fixed128ToRat(other.lo, other.hi, other.scale)
		sum.Add(n.rat, sum)
	case other.rat != nil:
		sum = fixed128ToRat(n.lo, n.hi, n.scale)
		sum.Add(sum, other.rat)
	default:
		sum = fixed128ToRat(n.lo, n.hi, n.scale)
		sum.Add(sum, fixed128ToRat(other.lo, other.hi, other.scale))
	}
	return ExactNum{rat: sum}
}

// ExactNumFromFixed constructs an ExactNum directly from a signed 128-bit
// fixed-point value without allocating.
func ExactNumFromFixed(lo, hi uint64, scale uint8) ExactNum {
	return ExactNum{lo: lo, hi: hi, scale: scale}
}

// ExactNumFromInt64 constructs an ExactNum from an int64 without allocating.
func ExactNumFromInt64(v int64) ExactNum {
	var hi uint64
	if v < 0 {
		hi = ^uint64(0)
	}
	return ExactNum{lo: uint64(v), hi: hi, scale: 0}
}

// ExactAverage returns sum / count as an exact number and its canonical string.
// Terminating decimals within signed 128-bit fixed-point precision (scale 0..18)
// run without *big.Rat allocations; repeating fractions or out-of-range scales
// fall back transparently to exact *big.Rat arithmetic.
func ExactAverage(sum ExactNum, count int64) (ExactNum, string, error) {
	if sum.rat == nil && count > 0 {
		if sum.lo == 0 && sum.hi == 0 {
			return ExactNum{}, "0", nil
		}
		if res, ok := exactAverageFixed128(sum, uint64(count)); ok {
			return res, res.ExactString(), nil
		}
	}
	r := sum.Rat()
	r.Quo(r, new(big.Rat).SetInt64(count))
	if err := checkRational(r); err != nil {
		return ExactNum{}, "", err
	}
	return ExactNum{rat: r}, decimalExact(r), nil
}

func exactAverageFixed128(sum ExactNum, count uint64) (ExactNum, bool) {
	ulo, uhi, neg := absInt128(sum.lo, sum.hi)
	sc := int(sum.scale)

	c2 := bits.TrailingZeros64(count)
	rem := count >> c2
	c5 := 0
	for rem%5 == 0 {
		rem /= 5
		c5++
	}
	if rem > 1 {
		var r uint64
		ulo, uhi, r = divUint128ByUint64(ulo, uhi, rem)
		if r != 0 {
			return ExactNum{}, false
		}
	}
	if c2 > 0 {
		var tz int
		if ulo != 0 {
			tz = bits.TrailingZeros64(ulo)
		} else {
			tz = 64 + bits.TrailingZeros64(uhi)
		}
		if cancel := min(c2, tz); cancel > 0 {
			if cancel >= 64 {
				ulo = uhi >> (cancel - 64)
				uhi = 0
			} else {
				ulo = (ulo >> cancel) | (uhi << (64 - cancel))
				uhi >>= cancel
			}
			c2 -= cancel
		}
	}
	for c5 > 0 {
		qlo, qhi, r := divUint128ByUint64(ulo, uhi, 5)
		if r != 0 {
			break
		}
		ulo, uhi = qlo, qhi
		c5--
	}
	k := max(c2, c5)
	newScale := sc + k
	if newScale > maxFixedScale {
		return ExactNum{}, false
	}
	if shift2 := k - c2; shift2 > 0 {
		if uhi>>(64-shift2) != 0 {
			return ExactNum{}, false
		}
		uhi = (uhi << shift2) | (ulo >> (64 - shift2))
		ulo <<= shift2
	}
	if shift5 := k - c5; shift5 > 0 {
		var mult uint64 = 1
		for i := 0; i < shift5; i++ {
			mult *= 5
		}
		var ok bool
		ulo, uhi, ok = mulUint128ByUint64(ulo, uhi, mult)
		if !ok {
			return ExactNum{}, false
		}
	}
	lo, hi, ok := uint128ToSigned(ulo, uhi, neg)
	if !ok {
		return ExactNum{}, false
	}
	return ExactNum{lo: lo, hi: hi, scale: uint8(newScale)}, true
}

// ExactNumBytes returns the heap bytes retained by a fallback rational value.
func ExactNumBytes(n ExactNum) int64 {
	return rationalBytes(n.rat)
}

// AppendExact appends the canonical decimal (or reduced fraction) encoding of n
// matching ExactDecimalString(n.Rat()) identically without allocating *big.Rat
// on fixed128 values.
func (n ExactNum) AppendExact(dst []byte) []byte {
	if n.rat != nil {
		return append(dst, decimalExact(n.rat)...)
	}
	lo, hi, sc, _ := n.CanonicalFixed()
	if lo == 0 && hi == 0 {
		return append(dst, '0')
	}
	ulo, uhi, neg := absInt128(lo, hi)
	if neg {
		dst = append(dst, '-')
	}
	var digitsBuf [40]byte
	var digits []byte
	if uhi == 0 {
		digits = strconv.AppendUint(digitsBuf[:0], ulo, 10)
	} else {
		const base18 = uint64(1000000000000000000)
		qhi := uhi / base18
		rhi := uhi % base18
		qlo, rem0 := bits.Div64(rhi, ulo, base18)
		top, rem1 := bits.Div64(qhi, qlo, base18)
		digits = digitsBuf[:0]
		if top > 0 {
			digits = strconv.AppendUint(digits, top, 10)
			digits = appendZeroPadded18(digits, rem1)
			digits = appendZeroPadded18(digits, rem0)
		} else {
			digits = strconv.AppendUint(digits, rem1, 10)
			digits = appendZeroPadded18(digits, rem0)
		}
	}
	if sc == 0 {
		return append(dst, digits...)
	}
	s := int(sc)
	if len(digits) <= s {
		dst = append(dst, '0', '.')
		for i := len(digits); i < s; i++ {
			dst = append(dst, '0')
		}
		return append(dst, digits...)
	}
	split := len(digits) - s
	dst = append(dst, digits[:split]...)
	dst = append(dst, '.')
	return append(dst, digits[split:]...)
}

func appendZeroPadded18(dst []byte, v uint64) []byte {
	var tmp [18]byte
	for i := 17; i >= 0; i-- {
		tmp[i] = byte('0' + v%10)
		v /= 10
	}
	return append(dst, tmp[:]...)
}

// ExactString returns the canonical decimal or exact fraction string for n.
func (n ExactNum) ExactString() string {
	if n.rat != nil {
		return decimalExact(n.rat)
	}
	var buf [48]byte
	return string(n.AppendExact(buf[:0]))
}

// Kind strings retain one type per cell in immutable, saved SQL results.
// Ordinary editable sheets keep their historical numeric-literal rules.
func (s *Sheet) SourceValue(row, col int) (Value, string, bool) {
	if col < 0 || row < 0 || row >= len(s.Rows) || col >= len(s.Rows[row]) {
		return Value{}, "", false
	}
	raw := s.Rows[row][col]
	typ := "s"
	kind := byte(0)
	if s.SQLResult {
		kind = s.Kinds[row][col]
	}
	var n ExactNum
	var numeric bool
	switch kind {
	case '0':
		return Value{}, "", false
	case 'n':
		typ = "n"
		n, numeric = ParseResultNumber(raw)
	case 'a':
		n, numeric = ParseExactNum(raw, true)
	case 'b':
		typ = "b"
	case 'd':
		typ = "d"
	case 'e':
		typ = "e"
	case 0:
		n, numeric = ParseExactLiteral(raw)
	}
	v := Value{Text: raw, Display: raw, Numeric: numeric, Textual: typ == "s" && !numeric}
	if numeric {
		v.SetExact(n)
	}
	return v, typ, true
}
func (s *Sheet) validateKinds() error {
	if !s.SQLResult {
		if len(s.Kinds) != 0 {
			return errors.New("unexpected SQL cell types")
		}
		return nil
	}
	if len(s.Kinds) != len(s.Rows) {
		return errors.New("SQL result type rows do not match")
	}
	for i, row := range s.Rows {
		if len(row) != len(s.Columns) || len(s.Kinds[i]) != len(row) {
			return errors.New("SQL result type columns do not match")
		}
		for j, raw := range row {
			k := s.Kinds[i][j]
			if !strings.ContainsRune("0tnabdex", rune(k)) || k == '0' && raw != "" {
				return errors.New("invalid SQL result cell")
			}
			if k == 'n' || k == 'a' {
				if v, _, _ := s.SourceValue(i, j); !v.Numeric {
					return errors.New("invalid exact SQL result number")
				}
			}
		}
	}
	return nil
}

// SQLResultDigest hashes the header JSON line, then one {kinds,values} JSON
// line per row. The Encoder holds at most a row of transient JSON data.
func (s *Sheet) SQLResultDigest() (string, error) {
	if !s.SQLResult || len(s.Kinds) != len(s.Rows) {
		return "", errors.New("inconsistent SQL result types")
	}
	digest := sha256.New()
	enc := json.NewEncoder(digest)
	if err := enc.Encode(s.Columns); err != nil {
		return "", err
	}
	var item struct {
		Kinds  string   `json:"kinds"`
		Values []string `json:"values"`
	}
	for i, row := range s.Rows {
		if len(row) != len(s.Columns) || len(s.Kinds[i]) != len(row) {
			return "", errors.New("inconsistent SQL result row")
		}
		item.Kinds, item.Values = s.Kinds[i], row
		if err := enc.Encode(&item); err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

func (s *Sheet) validLineage() bool {
	l := s.Lineage
	return l == nil || s.SQLResult && l.SQL != "" && l.Engine != "" && l.Version != "" && l.ExecutedAt != "" && len(l.Sources) > 0 && len(l.ResultSHA256) == sha256.Size*2
}
