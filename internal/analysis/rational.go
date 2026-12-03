package analysis

import (
	"errors"
	"math/big"
	"math/bits"
)

// 12,288 bits per reduced component keeps even a signed numerator/denominator
// pair below the 8,192-character exact snapshot limit and bounds each big.Rat
// operation. Source literals still have their own 512-byte grammar.
const maxRationalBits = 12 * 1024

var errRationalLimit = errors.New("精确运算的分子或分母超过 12,288 位二进制上限，请缩小汇总范围或简化公式")

func checkRational(n *big.Rat) error {
	if n != nil && (n.Num().BitLen() > maxRationalBits || n.Denom().BitLen() > maxRationalBits) {
		return errRationalLimit
	}
	return nil
}

func rationalBytes(n *big.Rat) int64 {
	if n == nil {
		return 0
	}
	return int64(cap(n.Num().Bits())+cap(n.Denom().Bits())) * (bits.UintSize / 8)
}

// SetExact attaches a pre-parsed ExactNum to v so analysis skips redundant
// string parsing during aggregation and filtering.
func (v *Value) SetExact(exact ExactNum) {
	if exact.rat != nil {
		v.exact = exact.rat
		v.exactLo = 0
		v.exactHi = 0
		v.exactScale = 0
		v.exactState = exactStateRat
		return
	}
	v.exact = nil
	v.exactLo = exact.lo
	v.exactHi = exact.hi
	v.exactScale = exact.scale
	v.exactState = exactStateFixed
}

// SetExactInvalid marks v as already checked and invalid under accounting
// decimal rules (use only when v.Text cannot parse via AccountingDecimal).
func (v *Value) SetExactInvalid() {
	v.exact = nil
	v.exactLo = 0
	v.exactHi = 0
	v.exactScale = 0
	v.exactState = exactStateInvalid
}

// ValueWithNumber constructs a Value with a pre-parsed ExactNum attached when
// numeric is true. When numeric is false, exact parsing state remains unset so
// explicit numeric transforms ("number", NUM()) still evaluate v.Text normally.
func ValueWithNumber(text, display string, numeric bool, exact ExactNum) Value {
	v := Value{Text: text, Display: display, Numeric: numeric}
	if numeric {
		v.SetExact(exact)
	}
	return v
}

// exactNumber returns the exact numeric value without allocating *big.Rat when
// the value fits in fixed128 (or was pre-parsed onto v).
func (v Value) exactNumber() (ExactNum, bool) {
	return v.exactNumberPtr()
}

func (v *Value) exactNumberPtr() (ExactNum, bool) {
	if v.exact != nil {
		return ExactNum{rat: v.exact}, true
	}
	switch v.exactState {
	case exactStateFixed:
		return ExactNum{lo: v.exactLo, hi: v.exactHi, scale: v.exactScale}, true
	case exactStateInvalid:
		return ExactNum{}, false
	}
	return parseAccountingExact(v.Text)
}

// number returns a read-only operand. A numeric transform must use a separate
// receiver for arithmetic so another metric can still read the preceding value.
func (v Value) number() (*big.Rat, bool) {
	if v.exact != nil {
		return v.exact, true
	}
	switch v.exactState {
	case exactStateFixed:
		return fixed128ToRat(v.exactLo, v.exactHi, v.exactScale), true
	case exactStateInvalid:
		return nil, false
	}
	return AccountingDecimal(v.Text)
}

func calculatedNumber(n *big.Rat) (Value, error) {
	if err := checkRational(n); err != nil {
		return Value{ConversionFailed: true}, err
	}
	return Value{Text: decimalExact(n), Numeric: true, exact: n}, nil
}

func cellTextBytes(cells []Cell) int64 {
	var total int64
	for _, c := range cells {
		total += int64(len(c.Exact) + len(c.Display))
	}
	return total
}
