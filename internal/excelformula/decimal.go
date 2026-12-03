package excelformula

import "strconv"

// Decimal represents a canonical base-10 value without float rounding or
// expanding hostile scientific exponents.
type Decimal struct {
	Digits   string
	Exponent int64
	Negative bool
}

// ParseDecimal parses an exact decimal or scientific literal without floating-point loss.
func ParseDecimal(raw string) (Decimal, bool) {
	s := raw
	negative := false
	if len(s) > 0 && (s[0] == '+' || s[0] == '-') {
		negative = s[0] == '-'
		s = s[1:]
	}
	var exponent int64
	dotPos := -1
	digits := 0
	firstNonZero := -1
	lastNonZero := -1
	mantissaEnd := len(s)
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch >= '0' && ch <= '9' {
			digits++
			if ch != '0' {
				if firstNonZero < 0 {
					firstNonZero = i
				}
				lastNonZero = i
			}
			continue
		}
		if ch == '.' && dotPos < 0 {
			dotPos = i
			continue
		}
		if ch == 'e' || ch == 'E' {
			var err error
			exponent, err = strconv.ParseInt(s[i+1:], 10, 32)
			if err != nil {
				return Decimal{}, false
			}
			mantissaEnd = i
			break
		}
		return Decimal{}, false
	}
	if digits == 0 {
		return Decimal{}, false
	}
	if firstNonZero < 0 {
		return Decimal{Digits: "0"}, true
	}
	var sig string
	switch {
	case dotPos < 0:
		exponent += int64(mantissaEnd - 1 - lastNonZero)
		sig = s[firstNonZero : lastNonZero+1]
	case lastNonZero < dotPos:
		exponent += int64(dotPos - 1 - lastNonZero)
		sig = s[firstNonZero : lastNonZero+1]
	case firstNonZero > dotPos:
		exponent += int64(dotPos - lastNonZero)
		sig = s[firstNonZero : lastNonZero+1]
	default:
		exponent += int64(dotPos - lastNonZero)
		sig = s[firstNonZero:dotPos] + s[dotPos+1:lastNonZero+1]
	}
	return Decimal{Digits: sig, Exponent: exponent, Negative: negative}, true
}

// CompareDecimal compares two canonical decimals without constructing large powers of ten.
func CompareDecimal(a, b Decimal) int {
	az, bz := a.Digits == "0", b.Digits == "0"
	if az && bz {
		return 0
	}
	if a.Negative != b.Negative {
		if a.Negative {
			return -1
		}
		return 1
	}
	cmp := 0
	if az {
		cmp = -1
	} else if bz {
		cmp = 1
	} else {
		am, bm := int64(len(a.Digits))+a.Exponent, int64(len(b.Digits))+b.Exponent
		if am < bm {
			cmp = -1
		} else if am > bm {
			cmp = 1
		} else {
			for i := 0; i < max(len(a.Digits), len(b.Digits)); i++ {
				x, y := byte('0'), byte('0')
				if i < len(a.Digits) {
					x = a.Digits[i]
				}
				if i < len(b.Digits) {
					y = b.Digits[i]
				}
				if x < y {
					cmp = -1
					break
				}
				if x > y {
					cmp = 1
					break
				}
			}
		}
	}
	if a.Negative {
		return -cmp
	}
	return cmp
}
