package styles

import (
	"math"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// FormatNumeric is the single entry point for ALL numeric cell display values,
// including cached results of SUMIF, INDEX, XLOOKUP, shared formulas, etc.
// Normalization happens before style lookup: valid XLSX files may omit styles
// entirely or reference a missing XF. A missing style must not leak "-0".
// Raw cache bytes are retained in CellData.Raw for lossless audit inspection.
func FormatNumeric(raw string, style int, table []StyleInfo, numFmts map[int]string, date1904 bool) string {
	if raw == "" {
		return raw
	}
	if style < 0 || style >= len(table) {
		return formatGeneralRaw(raw)
	}
	si := &table[style]
	if si.NumFmtID == 0 {
		return formatGeneralRaw(raw)
	}
	if c := si.compiled; c != nil && c.id == si.NumFmtID {
		return c.formatNumeric(raw, date1904)
	}
	return FormatNumericID(raw, si.NumFmtID, numFmts, date1904)
}

// FormatNumericID also serves newly entered formulas whose built-in number
// format has no cell XF in the source workbook yet.
func FormatNumericID(raw string, fmtID int, numFmts map[int]string, date1904 bool) string {
	if raw == "" {
		return raw
	}
	// General (or a missing XF) is by far the most common format in large
	// reporting sheets. ExcelLens preserves its exact numeric source spelling,
	// including long identifiers; the only normalization needed is an exact
	// signed/decimal zero. Avoid converting every ordinary number to float64.
	if fmtID == 0 {
		return formatGeneralRaw(raw)
	}
	var format string
	if len(numFmts) > 0 {
		format = numFmts[fmtID]
	}
	return resolveCompiledFormat(fmtID, format).formatNumeric(raw, date1904)
}

// IsDecimalZero tests the literal OOXML mantissa rather than the float64
// result. For example, -1e-999 is mathematically nonzero even when parsing
// it to float64 would underflow; it must never be silently changed to zero.
func IsDecimalZero(raw string) bool {
	n := len(raw)
	if n == 0 {
		return false
	}
	c0 := raw[0]
	if c0 >= '1' && c0 <= '9' {
		return false
	}
	if (c0 == '-' || c0 == '+') && n > 1 && raw[1] >= '1' && raw[1] <= '9' {
		return false
	}
	if n == 1 {
		return c0 == '0'
	}
	mantissa := raw
	if c0 <= ' ' || raw[n-1] <= ' ' || c0 >= 0x80 || raw[n-1] >= 0x80 {
		mantissa = strings.TrimSpace(raw)
	}
	for i := 0; i < len(mantissa); i++ {
		if mantissa[i] == 'e' || mantissa[i] == 'E' {
			mantissa = mantissa[:i]
			break
		}
	}
	if len(mantissa) > 0 && mantissa[0] == '+' {
		mantissa = mantissa[1:]
	}
	if len(mantissa) > 0 && mantissa[0] == '-' {
		mantissa = mantissa[1:]
	}
	if mantissa == "" {
		return false
	}
	digit := false
	for i := 0; i < len(mantissa); i++ {
		if mantissa[i] == '.' {
			continue
		}
		if mantissa[i] != '0' {
			return false
		}
		digit = true
	}
	return digit
}

func FormatCustomNumber(v float64, format string, date1904 bool) string {
	if format == "" {
		return ""
	}
	return compileFormatCached(0, format).formatCustomFloat(v, date1904)
}

// formatZeroSectionDash recognizes Excel's dash-for-zero accounting section.
// A quoted or escaped dash is meaningful text; optional #/? digit positions
// and spacer directives must not be converted into literal zero digits.
// This is deliberately narrow: formats with mandatory digit placeholders are
// left to the numeric formatter, and raw/cached numeric values stay intact.
func formatZeroSectionDash(section string) (string, bool) {
	// Detect only an alignment-padded dash, not a numeric or textual zero
	// section. Other visible literals (units, currency, parentheses, etc.)
	// invalidate this fast path: deleting them would falsify the display.
	dashCount := 0
	mandatory := false
	otherLiteral := false
	quoted, escaped := false, false
	for i := 0; i < len(section); i++ {
		c := section[i]
		if escaped {
			_, size := utf8.DecodeRuneInString(section[i:])
			if c == '-' {
				dashCount++
			} else if c != ' ' && c != '\t' {
				otherLiteral = true
			}
			i += size - 1
			escaped = false
			continue
		}
		if quoted {
			if c == '"' {
				quoted = false
			} else if c == '-' {
				dashCount++
			} else if c != ' ' && c != '\t' {
				otherLiteral = true
			}
			continue
		}
		if c == '\\' {
			escaped = true
			continue
		}
		if c == '"' {
			quoted = true
			continue
		}
		if c == '[' {
			if end := strings.IndexByte(section[i+1:], ']'); end >= 0 {
				i += end + 1
				continue
			}
			otherLiteral = true
			continue
		}
		if c == '_' || c == '*' {
			// Alignment consumes the next rune/character; it does not print.
			if i+1 < len(section) {
				_, size := utf8.DecodeRuneInString(section[i+1:])
				i += size
			}
			continue
		}
		switch c {
		case '-':
			dashCount++
		case '0':
			mandatory = true
		case '?', '#', ' ', '\t', '.', ',':
			// Optional digit spacing, thousands/decimal separators.
		default:
			otherLiteral = true
		}
	}
	return "-", !mandatory && !otherLiteral && !quoted && !escaped && dashCount == 1
}

func SplitFormatSections(format string) []string {
	parts := make([]string, 0, 4)
	start := 0
	quoted := false
	bracket := 0
	for i := 0; i < len(format); i++ {
		c := format[i]
		if quoted {
			if c == '"' {
				quoted = false
			}
			continue
		}
		if c == '"' {
			quoted = true
			continue
		}
		if c == '\\' || c == '_' || c == '*' {
			if i+1 < len(format) {
				_, size := utf8.DecodeRuneInString(format[i+1:])
				i += size
			}
			continue
		}
		if c == '[' {
			bracket++
		} else if c == ']' && bracket > 0 {
			bracket--
		} else if c == ';' && bracket == 0 {
			parts = append(parts, format[start:i])
			start = i + 1
		}
	}
	parts = append(parts, format[start:])
	return parts
}

func cleanNumberFormat(section string) (clean string, firstMask, lastMask int, parens bool) {
	var b strings.Builder
	firstMask, lastMask = -1, -1
	quoted := false
	for i := 0; i < len(section); {
		c := section[i]
		if c == '"' {
			quoted = !quoted
			i++
			continue
		}
		if quoted {
			b.WriteByte(c)
			i++
			continue
		}
		if c == '\\' {
			i++
			if i < len(section) {
				_, size := utf8.DecodeRuneInString(section[i:])
				b.WriteString(section[i : i+size])
				i += size
			}
			continue
		}
		if c == '[' {
			end := strings.IndexByte(section[i+1:], ']')
			if end >= 0 {
				content := section[i+1 : i+1+end]
				if strings.HasPrefix(content, "$") {
					code := strings.TrimPrefix(content, "$")
					if dash := strings.IndexByte(code, '-'); dash >= 0 {
						code = code[:dash]
					}
					b.WriteString(code)
				}
				i += end + 2
				continue
			}
		}
		if c == '_' || c == '*' {
			i++
			if i < len(section) {
				_, size := utf8.DecodeRuneInString(section[i:])
				i += size
			}
			continue
		}
		if c == '(' {
			parens = true
		}
		if c == '0' || c == '#' || c == '?' {
			if firstMask < 0 {
				firstMask = b.Len()
			}
			lastMask = b.Len()
		}
		b.WriteByte(c)
		i++
	}
	raw := b.String()
	leadTrim := len(raw) - len(strings.TrimLeftFunc(raw, unicode.IsSpace))
	clean = strings.TrimSpace(raw)
	if firstMask >= 0 {
		firstMask -= leadTrim
		lastMask -= leadTrim
		if firstMask < 0 || lastMask >= len(clean) {
			firstMask, lastMask = -1, -1
		}
	}
	return clean, firstMask, lastMask, parens
}

func decimalPlaces(format string) int {
	quoted, escaped := false, false
	inFraction := false
	count := 0
	for i := 0; i < len(format); i++ {
		c := format[i]
		if escaped {
			escaped = false
			continue
		}
		if c == '\\' || c == '_' || c == '*' {
			escaped = true
			continue
		}
		if c == '"' {
			quoted = !quoted
			continue
		}
		if quoted {
			continue
		}
		if c == '[' {
			if end := strings.IndexByte(format[i+1:], ']'); end >= 0 {
				i += end + 1
				continue
			}
		}
		if c == '.' {
			inFraction = true
			continue
		}
		if inFraction {
			if c == '0' || c == '#' || c == '?' {
				count++
			} else if c != ',' {
				break
			}
		}
	}
	return count
}

func hasGrouping(format string) bool {
	quoted, escaped := false, false
	for i := 0; i < len(format); i++ {
		c := format[i]
		if escaped {
			escaped = false
			continue
		}
		if c == '\\' || c == '_' || c == '*' {
			escaped = true
			continue
		}
		if c == '"' {
			quoted = !quoted
			continue
		}
		if quoted {
			continue
		}
		if c == ',' {
			return true
		}
	}
	return false
}

func FormatAccounting(v float64, decimals int, grouping bool) string {
	if v == 0 {
		return "-"
	}
	// Excel accounting formats round exact half values away from zero.
	// strconv.FormatFloat uses round-to-even for ties, so 1234.5 must
	// display as 1,235 rather than 1,234 in the zero-decimal formats.
	if decimals == 0 {
		v = math.Round(v)
	}
	if v < 0 {
		v = -v
		if grouping {
			return "(" + CommaNumber(v, decimals) + ")"
		}
		return "(" + strconv.FormatFloat(v, 'f', decimals, 64) + ")"
	}
	if grouping {
		return CommaNumber(v, decimals)
	}
	return strconv.FormatFloat(v, 'f', decimals, 64)
}

func CommaNumber(v float64, decimals int) string {
	var rawBuf [64]byte
	s := strconv.AppendFloat(rawBuf[:0], v, 'f', decimals, 64)
	neg := len(s) > 0 && s[0] == '-'
	if neg {
		s = s[1:]
	}
	dot := len(s)
	for i := 0; i < len(s); i++ {
		if s[i] == '.' {
			dot = i
			break
		}
	}
	wholeLen := dot
	if wholeLen <= 3 {
		if neg {
			var outBuf [64]byte
			out := append(outBuf[:0], '-')
			out = append(out, s...)
			return string(out)
		}
		return string(s)
	}
	commas := (wholeLen - 1) / 3
	total := len(s) + commas
	if neg {
		total++
	}
	var outBuf [80]byte
	var out []byte
	if total <= len(outBuf) {
		out = outBuf[:total]
	} else {
		out = make([]byte, total)
	}
	pos := 0
	if neg {
		out[0] = '-'
		pos = 1
	}
	firstGroup := wholeLen % 3
	if firstGroup == 0 {
		firstGroup = 3
	}
	pos += copy(out[pos:], s[:firstGroup])
	for i := firstGroup; i < wholeLen; i += 3 {
		out[pos] = ','
		out[pos+1] = s[i]
		out[pos+2] = s[i+1]
		out[pos+3] = s[i+2]
		pos += 4
	}
	copy(out[pos:], s[dot:])
	return string(out)
}
