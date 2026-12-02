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
	id := 0
	if style >= 0 && style < len(table) {
		id = table[style].NumFmtID
	}
	return FormatNumericID(raw, id, numFmts, date1904)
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
		if IsDecimalZero(raw) {
			if v, err := strconv.ParseFloat(raw, 64); err == nil && v == 0 {
				return "0"
			}
		}
		return raw
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return raw
	}
	// Only normalize an *exact decimal zero*, never a nonzero value which
	// underflowed float64 or merely rounds to zero at a format's precision.
	if v == 0 {
		if !IsDecimalZero(raw) {
			// A decimal smaller than float64's minimum magnitude must not be
			// turned into a fabricated zero during number formatting.
			return raw
		}
		v = 0
		raw = "0"
	}
	format := numFmts[fmtID]
	if display, ok := FormatDecimalDisplay(raw, format, fmtID); ok {
		return display
	}
	// An explicit or source-localized format overrides the built-in fallback.
	if format != "" {
		return FormatCustomNumber(v, format, date1904)
	}
	switch fmtID {
	case 0:
		return raw
	case 1:
		return strconv.FormatFloat(v, 'f', 0, 64)
	case 2:
		return strconv.FormatFloat(v, 'f', 2, 64)
	case 3:
		return CommaNumber(v, 0)
	case 4:
		return CommaNumber(v, 2)
	case 5, 6:
		return FormatCustomNumber(v, `$#,##0;($#,##0)`, date1904)
	case 7, 8:
		return FormatCustomNumber(v, `$#,##0.00;($#,##0.00)`, date1904)
	case 9:
		return strconv.FormatFloat(v*100, 'f', 0, 64) + "%"
	case 10:
		return strconv.FormatFloat(v*100, 'f', 2, 64) + "%"
	case 11, 48:
		return strconv.FormatFloat(v, 'E', 2, 64)
	case 14, 15, 16, 17, 18, 19, 20, 21, 22, 45, 46, 47:
		return FormatExcelDate(v, date1904, fmtID)
	case 37, 38:
		return FormatAccounting(v, 0, true)
	case 39, 40:
		return FormatAccounting(v, 2, true)
	case 41, 42:
		return FormatAccounting(v, 0, true)
	case 43, 44:
		return FormatAccounting(v, 2, true)
	}
	if format == "" {
		return raw
	}
	return FormatCustomNumber(v, format, date1904)
}

// IsDecimalZero tests the literal OOXML mantissa rather than the float64
// result. For example, -1e-999 is mathematically nonzero even when parsing
// it to float64 would underflow; it must never be silently changed to zero.
func IsDecimalZero(raw string) bool {
	mantissa := strings.TrimSpace(raw)
	if i := strings.IndexAny(mantissa, "eE"); i >= 0 {
		mantissa = mantissa[:i]
	}
	mantissa = strings.TrimPrefix(strings.TrimPrefix(mantissa, "+"), "-")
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
	if strings.EqualFold(strings.TrimSpace(format), "General") {
		return strconv.FormatFloat(v, 'f', -1, 64)
	}
	sections := SplitFormatSections(format)
	section := numericFormatSection(sections, v < 0, v == 0)
	if section == "" {
		return ""
	}
	if IsDateFormat(section) {
		return FormatCustomDate(v, section, date1904)
	}
	clean, first, last, parens := cleanNumberFormat(section)
	if clean == "" {
		return ""
	}
	if v == 0 && len(sections) >= 3 {
		// Excel's accounting zero sections commonly contain a literal dash
		// followed by '?' alignment placeholders, e.g. _(* "-"??_).
		// Those '?' placeholders reserve digit space; they are NOT zeros.
		// Treating them as mandatory digits produces the infamous "-0".
		if dash, ok := formatZeroSectionDash(section); ok {
			return dash
		}
		if first < 0 {
			return clean
		}
	}
	if first < 0 {
		return clean
	}
	prefix, suffix := clean[:first], clean[last+1:]
	spec := clean[first : last+1]
	percent := strings.Contains(spec, "%") || strings.Contains(suffix, "%")
	spec = strings.ReplaceAll(spec, "%", "")
	suffix = strings.ReplaceAll(suffix, "%", "")
	negative := v < 0
	abs := math.Abs(v)
	if percent {
		abs *= 100
	}
	if strings.Contains(strings.ToUpper(spec), "E+") || strings.Contains(strings.ToUpper(spec), "E-") {
		dec := decimalPlaces(spec)
		return strconv.FormatFloat(v, 'E', dec, 64)
	}
	dec := decimalPlaces(spec)
	if dec > 10 {
		dec = 10
	}
	var number string
	if hasGrouping(spec) {
		number = CommaNumber(abs, dec)
	} else {
		number = strconv.FormatFloat(abs, 'f', dec, 64)
	}
	if percent {
		number += "%"
	}
	number = prefix + number + suffix
	if negative {
		if parens || strings.Contains(section, "(") && strings.Contains(section, ")") {
			if !strings.HasPrefix(number, "(") {
				number = "(" + strings.TrimPrefix(number, "-") + ")"
			}
		} else if !strings.HasPrefix(number, "-") {
			number = "-" + number
		}
	}
	return number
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
			if c == '-' {
				dashCount++
			} else if c != ' ' && c != '\t' {
				otherLiteral = true
			}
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
				i++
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
	quoted, escaped := false, false
	bracket := 0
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
	s := strconv.FormatFloat(v, 'f', decimals, 64)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	parts := strings.SplitN(s, ".", 2)
	whole := parts[0]
	for i := len(whole) - 3; i > 0; i -= 3 {
		whole = whole[:i] + "," + whole[i:]
	}
	if len(parts) == 2 {
		whole += "." + parts[1]
	}
	if neg {
		whole = "-" + whole
	}
	return whole
}
