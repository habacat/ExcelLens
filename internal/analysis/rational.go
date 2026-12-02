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

// number returns a read-only operand. A numeric transform must use a separate
// receiver for arithmetic so another metric can still read the preceding value.
func (v Value) number() (*big.Rat, bool) {
	if v.exact != nil {
		return v.exact, true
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
