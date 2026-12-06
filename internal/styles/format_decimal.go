package styles

// Fixed decimal display uses the original decimal spelling. Converting a
// large amount to float64 first can change even its integer digits. General
// source display keeps its existing fast path; dates retain serial semantics.
import (
	"strings"
	"unicode/utf8"

	"excellens/internal/excelformula"
	"excellens/internal/formats"
)

func FormatDecimalDisplay(raw, format string, id int) (string, bool) {
	if format == "" && builtinDecimalCode(id) == "" {
		return "", false
	}
	return resolveCompiledFormat(id, format).formatDecimalOnly(raw)
}

func decimalGeneralDisplay(n excelformula.Decimal) (string, bool) {
	return formatDecimalGeneralParts([]byte(n.Digits), n.Exponent, n.Negative, n.Digits == "0")
}

// Quoted/escaped digit placeholders cannot be inferred from the cleaned mask.
// Leave those and conditional/scaled/scientific masks to their existing path.
func ambiguousFixedLiterals(section string) bool {
	quoted, escaped := false, false
	for i := 0; i < len(section); i++ {
		c := section[i]
		if escaped {
			if strings.ContainsRune("0#?.,%", rune(c)) {
				return true
			}
			_, size := utf8.DecodeRuneInString(section[i:])
			if size > 1 {
				i += size - 1
			}
			escaped = false
			continue
		}
		if quoted {
			if c == '"' {
				quoted = false
			} else if strings.ContainsRune("0#?.,%", rune(c)) {
				return true
			}
			continue
		}
		if c == '"' {
			quoted = true
			continue
		}
		if c == '\\' {
			escaped = true
			continue
		}
		if c == '_' || c == '*' {
			if i+1 >= len(section) {
				return true
			}
			_, size := utf8.DecodeRuneInString(section[i+1:])
			i += size
			continue
		}
		if c == '[' {
			at := strings.IndexByte(section[i+1:], ']')
			if at < 0 || strings.ContainsAny(section[i+1:i+1+at], "<>=") {
				return true
			}
			i += at + 1
		}
	}
	return quoted || escaped
}

func decimalFixedAbs(n excelformula.Decimal, decimals, shift, minimumInteger int, grouping bool) (string, bool) {
	return formatDecimalWithAffix([]byte(n.Digits), n.Exponent, n.Digits == "0", decimals, shift, minimumInteger, grouping, "", "")
}

func formatDecimalWithAffix(digits []byte, exponent int64, isZero bool, decimals, shift, minimumInteger int, grouping bool, prefix, suffix string) (string, bool) {
	point := int64(len(digits)) + exponent + int64(shift)
	cut := point + int64(decimals)
	if decimals < 0 || minimumInteger < 1 || max(point, int64(minimumInteger))+int64(decimals)+2 > formats.NumericDisplayBytes {
		return "", false
	}
	minDigits := decimals + minimumInteger
	var dBuf [128]byte
	var d []byte
	allocDigits := func(n int) []byte {
		if n <= len(dBuf) {
			return dBuf[:n]
		}
		return make([]byte, n)
	}

	if isZero || cut < 0 {
		totalLen := max(1, minDigits)
		d = allocDigits(totalLen)
		for i := range d {
			d[i] = '0'
		}
	} else {
		if cut > formats.NumericDisplayBytes {
			return "", false
		}
		end := int(cut)
		if end < len(digits) {
			if digits[end] >= '5' {
				carryIdx := end - 1
				for carryIdx >= 0 && digits[carryIdx] == '9' {
					carryIdx--
				}
				if carryIdx < 0 {
					rawLen := end + 1
					pad := max(0, minDigits-rawLen)
					d = allocDigits(pad + rawLen)
					for i := 0; i < pad; i++ {
						d[i] = '0'
					}
					d[pad] = '1'
					for i := pad + 1; i < len(d); i++ {
						d[i] = '0'
					}
				} else {
					rawLen := end
					pad := max(0, minDigits-rawLen)
					d = allocDigits(pad + rawLen)
					for i := 0; i < pad; i++ {
						d[i] = '0'
					}
					copy(d[pad:], digits[:carryIdx])
					d[pad+carryIdx] = digits[carryIdx] + 1
					for i := pad + carryIdx + 1; i < len(d); i++ {
						d[i] = '0'
					}
				}
			} else {
				rawLen := end
				pad := max(0, minDigits-rawLen)
				d = allocDigits(pad + rawLen)
				for i := 0; i < pad; i++ {
					d[i] = '0'
				}
				copy(d[pad:], digits[:end])
			}
		} else {
			rawLen := end
			pad := max(0, minDigits-rawLen)
			d = allocDigits(pad + rawLen)
			for i := 0; i < pad; i++ {
				d[i] = '0'
			}
			copy(d[pad:], digits)
			for i := pad + len(digits); i < len(d); i++ {
				d[i] = '0'
			}
		}
	}

	wholeLen := len(d) - decimals
	commas := 0
	if grouping && wholeLen > 3 {
		commas = (wholeLen - 1) / 3
	}
	dotLen := 0
	if decimals > 0 {
		dotLen = 1
	}
	numLen := wholeLen + commas + dotLen + decimals
	totalOut := len(prefix) + numLen + len(suffix)
	if totalOut > formats.NumericDisplayBytes {
		return "", false
	}

	var outBuf [160]byte
	var out []byte
	if totalOut <= len(outBuf) {
		out = outBuf[:totalOut]
	} else {
		out = make([]byte, totalOut)
	}
	pos := copy(out, prefix)
	if commas > 0 {
		firstGroup := wholeLen % 3
		if firstGroup == 0 {
			firstGroup = 3
		}
		pos += copy(out[pos:], d[:firstGroup])
		for i := firstGroup; i < wholeLen; i += 3 {
			out[pos] = ','
			out[pos+1] = d[i]
			out[pos+2] = d[i+1]
			out[pos+3] = d[i+2]
			pos += 4
		}
	} else {
		pos += copy(out[pos:], d[:wholeLen])
	}
	if decimals > 0 {
		out[pos] = '.'
		pos++
		pos += copy(out[pos:], d[wholeLen:])
	}
	copy(out[pos:], suffix)
	return string(out), true
}
