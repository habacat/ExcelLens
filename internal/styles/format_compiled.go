package styles

import (
	"math"
	"strconv"
	"strings"
	"sync/atomic"
	"unicode"
	"unicode/utf8"

	"excellens/internal/excelformula"
	"excellens/internal/formats"
)

const (
	generalASCIIMask uint32 = 1 << ('e' - 'a')
)

var (
	shortMonthASCIIMask   = computeLiteralASCIIMask("JanFebMarAprMayJunJulAugSepOctNovDec")
	longMonthASCIIMask    = computeLiteralASCIIMask("JanuaryFebruaryMarchAprilMayJuneJulyAugustSeptemberOctoberNovemberDecember")
	shortWeekdayASCIIMask = computeLiteralASCIIMask("SunMonTueWedThuFriSat")
	longWeekdayASCIIMask  = computeLiteralASCIIMask("SundayMondayTuesdayWednesdayThursdayFridaySaturday")
	ampmASCIIMask         = computeLiteralASCIIMask("AMPM")
	apASCIIMask           = computeLiteralASCIIMask("AP")
)

func hasNonASCIIByte(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return true
		}
	}
	return false
}

// isBuiltinCJKFormatID conservatively flags Excel built-in East Asian / CJK
// date and numeric format IDs (27..36, 50..58, 71..81) that may represent
// localized non-ASCII formats.
func isBuiltinCJKFormatID(id int) bool {
	return (id >= 27 && id <= 36) || (id >= 50 && id <= 58) || (id >= 71 && id <= 81)
}

func computeLiteralASCIIMask(s string) uint32 {
	var mask uint32
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z':
			mask |= uint32(1) << (r - 'a')
		case r >= 'A' && r <= 'Z':
			mask |= uint32(1) << (r - 'A')
		case r == '\u0130': // Latin capital letter I with dot above -> unicode.ToLower = 'i'
			mask |= uint32(1) << ('i' - 'a')
		case r == '\u212a': // Kelvin sign simple-folds to 'k'
			mask |= uint32(1) << ('k' - 'a')
		case r == '\u017f': // Latin small letter long s simple-folds to 's'
			mask |= uint32(1) << ('s' - 'a')
		}
	}
	return mask
}

// maskCanMatchASCII reports whether every ASCII letter [a-zA-Z] present in
// needle has its bit set in mask. Non-ASCII bytes are ignored so Unicode text
// never triggers a false negative.
func maskCanMatchASCII(mask uint32, needle string) bool {
	for i := 0; i < len(needle); i++ {
		c := needle[i]
		if c >= 'a' && c <= 'z' {
			if mask&(uint32(1)<<(c-'a')) == 0 {
				return false
			}
		} else if c >= 'A' && c <= 'Z' {
			if mask&(uint32(1)<<(c-'A')) == 0 {
				return false
			}
		}
	}
	return true
}

type compiledKind uint8

const (
	compiledGeneral compiledKind = iota
	compiledBuiltinDate
	compiledBuiltinSci
	compiledCustomGeneral
	compiledRawFallback
	compiledSections
)

type sectionDecimalKind uint8

const (
	secDecNone sectionDecimalKind = iota
	secDecGeneral
	secDecLiteral
	secDecFixed
)

type sectionCustomKind uint8

const (
	secCustEmpty sectionCustomKind = iota
	secCustGeneral
	secCustDate
	secCustLiteral
	secCustScientific
	secCustNumber
)

type compiledSection struct {
	raw string

	// Exact decimal path (FormatDecimalDisplay).
	decKind      sectionDecimalKind
	decLiteral   string
	decDecimals  int
	decShift     int
	decMinInt    int
	decGrouping  bool
	decPrefix    string
	decSuffix    string
	decNegPrefix string
	decNegSuffix string

	// Float/custom path (FormatCustomNumber).
	custKind      sectionCustomKind
	custLiteral   string
	custDecimals  int
	custGrouping  bool
	custPercent   bool
	custPrefix    string
	custSuffix    string
	custNegPrefix string
	custNegSuffix string

	// Pre-compiled date ops when custKind == secCustDate.
	dateOps []compiledDateOp

	asciiMask       uint32
	canEmitNonASCII bool
}

type compiledFormat struct {
	id                int
	code              string // empty for built-in formats without explicit formatCode
	kind              compiledKind
	hasDecimalSection bool
	canEmitNonASCII   bool
	numSections       int
	sections          [3]compiledSection
	asciiMask         uint32
}

var (
	builtinGeneral  *compiledFormat
	builtinCompiled [49]*compiledFormat
	// Direct-mapped lock-free cache for custom formats when callers invoke
	// FormatNumericID / FormatDecimalDisplay / FormatCustomNumber without a
	// pre-built Table. Bounded to 256 small immutable descriptors process-wide.
	compiledCache [256]atomic.Pointer[compiledFormat]
)

func init() {
	builtinGeneral = &compiledFormat{
		id:        0,
		kind:      compiledGeneral,
		asciiMask: generalASCIIMask,
	}
	builtinCompiled[0] = builtinGeneral
	for id := 1; id < len(builtinCompiled); id++ {
		builtinCompiled[id] = compileFormat(id, "")
	}
}

func builtinDecimalCode(id int) string {
	switch id {
	case 1:
		return "0"
	case 2:
		return "0.00"
	case 3:
		return "#,##0"
	case 4:
		return "#,##0.00"
	case 5, 6:
		return `$#,##0;($#,##0)`
	case 7, 8:
		return `$#,##0.00;($#,##0.00)`
	case 9:
		return "0%"
	case 10:
		return "0.00%"
	case 37, 38, 41, 42:
		return `#,##0;(#,##0);"-"`
	case 39, 40, 43, 44:
		return `#,##0.00;(#,##0.00);"-"`
	default:
		return ""
	}
}

func builtinDateASCIIMask(id int) uint32 {
	switch id {
	case 15, 16, 17:
		return shortMonthASCIIMask
	case 18, 19:
		return ampmASCIIMask
	default:
		return 0
	}
}

func compileFormat(id int, code string) *compiledFormat {
	if code == "" {
		if id == 0 {
			return builtinGeneral
		}
		if decCode := builtinDecimalCode(id); decCode != "" {
			c := compileSectionsFormat(id, "", decCode)
			return c
		}
		switch id {
		case 11, 48:
			return &compiledFormat{
				id:        id,
				kind:      compiledBuiltinSci,
				asciiMask: generalASCIIMask,
			}
		case 14, 15, 16, 17, 18, 19, 20, 21, 22, 45, 46, 47:
			return &compiledFormat{
				id:        id,
				kind:      compiledBuiltinDate,
				asciiMask: builtinDateASCIIMask(id),
			}
		default:
			return &compiledFormat{
				id:              id,
				kind:            compiledRawFallback,
				asciiMask:       generalASCIIMask,
				canEmitNonASCII: isBuiltinCJKFormatID(id),
			}
		}
	}
	if strings.EqualFold(strings.TrimSpace(code), "General") {
		return &compiledFormat{
			id:        id,
			code:      code,
			kind:      compiledCustomGeneral,
			asciiMask: generalASCIIMask,
		}
	}
	return compileSectionsFormat(id, code, code)
}

func compileSectionsFormat(id int, origCode, parseCode string) *compiledFormat {
	rawSections := SplitFormatSections(parseCode)
	c := &compiledFormat{
		id:          id,
		code:        origCode,
		kind:        compiledSections,
		numSections: len(rawSections),
	}
	limit := min(len(rawSections), 3)
	var unionMask uint32
	var nonASCII bool
	for i := 0; i < limit; i++ {
		c.sections[i] = compileSection(rawSections[i], i, len(rawSections))
		if c.sections[i].decKind != secDecNone {
			c.hasDecimalSection = true
		}
		unionMask |= c.sections[i].asciiMask
		if c.sections[i].canEmitNonASCII {
			nonASCII = true
		}
	}
	c.asciiMask = unionMask
	c.canEmitNonASCII = nonASCII
	return c
}

func compileSection(section string, secIdx, totalSections int) compiledSection {
	cs := compiledSection{raw: section}
	if section == "" {
		cs.decKind = secDecLiteral
		cs.decLiteral = ""
		cs.custKind = secCustEmpty
		return cs
	}
	if IsDateFormat(section) {
		ops, mask := compileDateOps(section)
		cs.decKind = secDecNone
		cs.custKind = secCustDate
		cs.dateOps = ops
		cs.asciiMask = mask
		for _, op := range ops {
			if op.kind == dateOpLiteral && hasNonASCIIByte(op.literal) {
				cs.canEmitNonASCII = true
				break
			}
		}
		return cs
	}

	ambig := ambiguousFixedLiterals(section)
	clean, first, last, parens := cleanNumberFormat(section)
	genPrefix, genSuffix, genParens, unquotedGeneral := unquotedGeneralAffixes(section)
	zeroDash := false
	if secIdx == 2 && totalSections >= 3 {
		_, zeroDash = formatZeroSectionDash(section)
	}

	// 1. Compile FormatDecimalDisplay metadata.
	if !ambig {
		if unquotedGeneral {
			cs.decKind = secDecGeneral
			cs.decPrefix = genPrefix
			cs.decSuffix = genSuffix
			cs.decNegPrefix, cs.decNegSuffix = precomputeNegativeAffixes(genPrefix, genSuffix, genParens)
		} else if zeroDash {
			cs.decKind = secDecLiteral
			cs.decLiteral = "-"
		} else if first == -1 {
			cs.decKind = secDecLiteral
			cs.decLiteral = clean
		} else {
			spec := clean[first : last+1]
			parts := strings.Split(spec, ".")
			if len(parts) <= 2 {
				grouping := parts[0] == "#,##0"
				minInt := 1
				valid := true
				if !grouping {
					if strings.Trim(parts[0], "0") != "" || parts[0] == "" {
						valid = false
					} else {
						minInt = len(parts[0])
					}
				}
				decimals := 0
				if valid && len(parts) == 2 {
					if strings.Trim(parts[1], "0") != "" || len(parts[1]) > 10 {
						valid = false
					} else {
						decimals = len(parts[1])
					}
				}
				if valid {
					prefix, suffix := clean[:first], clean[last+1:]
					percent := strings.Count(prefix, "%") + strings.Count(suffix, "%")
					if percent <= 1 {
						cs.decKind = secDecFixed
						cs.decDecimals = decimals
						cs.decShift = percent * 2
						cs.decMinInt = minInt
						cs.decGrouping = grouping
						cs.decPrefix = prefix
						cs.decSuffix = suffix
						cs.decNegPrefix, cs.decNegSuffix = precomputeNegativeAffixes(prefix, suffix, parens)
					}
				}
			}
		}
	}

	// 2. Compile FormatCustomNumber metadata.
	if unquotedGeneral {
		cs.custKind = secCustGeneral
		cs.custPrefix = genPrefix
		cs.custSuffix = genSuffix
		cs.custNegPrefix, cs.custNegSuffix = precomputeNegativeAffixes(genPrefix, genSuffix, genParens)
	} else if clean == "" {
		cs.custKind = secCustEmpty
	} else if zeroDash {
		cs.custKind = secCustLiteral
		cs.custLiteral = "-"
	} else if first < 0 {
		cs.custKind = secCustLiteral
		cs.custLiteral = clean
	} else {
		prefix, suffix := clean[:first], clean[last+1:]
		spec := clean[first : last+1]
		percent := strings.Contains(spec, "%") || strings.Contains(suffix, "%")
		spec = strings.ReplaceAll(spec, "%", "")
		suffix = strings.ReplaceAll(suffix, "%", "")
		upperSpec := strings.ToUpper(spec)
		if strings.Contains(upperSpec, "E+") || strings.Contains(upperSpec, "E-") {
			cs.custKind = secCustScientific
			cs.custDecimals = decimalPlaces(spec)
		} else {
			dec := decimalPlaces(spec)
			if dec > 10 {
				dec = 10
			}
			cs.custKind = secCustNumber
			cs.custDecimals = dec
			cs.custGrouping = hasGrouping(spec)
			cs.custPercent = percent
			cs.custPrefix = prefix
			cs.custSuffix = suffix
			useParens := parens || (strings.Contains(section, "(") && strings.Contains(section, ")"))
			cs.custNegPrefix, cs.custNegSuffix = precomputeNegativeAffixes(prefix, suffix, useParens)
		}
	}

	// 3. Compute exact emittable ASCII letter bitmask and non-ASCII emission flag.
	var mask uint32
	var nonASCII bool
	switch cs.decKind {
	case secDecGeneral:
		mask |= generalASCIIMask
		mask |= computeLiteralASCIIMask(cs.decPrefix)
		mask |= computeLiteralASCIIMask(cs.decSuffix)
		nonASCII = nonASCII || hasNonASCIIByte(cs.decPrefix) || hasNonASCIIByte(cs.decSuffix)
	case secDecLiteral:
		mask |= computeLiteralASCIIMask(cs.decLiteral)
		nonASCII = nonASCII || hasNonASCIIByte(cs.decLiteral)
	case secDecFixed:
		mask |= computeLiteralASCIIMask(cs.decPrefix)
		mask |= computeLiteralASCIIMask(cs.decSuffix)
		nonASCII = nonASCII || hasNonASCIIByte(cs.decPrefix) || hasNonASCIIByte(cs.decSuffix)
	}
	switch cs.custKind {
	case secCustGeneral:
		mask |= generalASCIIMask
		mask |= computeLiteralASCIIMask(cs.custPrefix)
		mask |= computeLiteralASCIIMask(cs.custSuffix)
		nonASCII = nonASCII || hasNonASCIIByte(cs.custPrefix) || hasNonASCIIByte(cs.custSuffix)
	case secCustLiteral:
		mask |= computeLiteralASCIIMask(cs.custLiteral)
		nonASCII = nonASCII || hasNonASCIIByte(cs.custLiteral)
	case secCustScientific:
		mask |= generalASCIIMask
	case secCustNumber:
		mask |= computeLiteralASCIIMask(cs.custPrefix)
		mask |= computeLiteralASCIIMask(cs.custSuffix)
		nonASCII = nonASCII || hasNonASCIIByte(cs.custPrefix) || hasNonASCIIByte(cs.custSuffix)
	}
	cs.asciiMask = mask
	cs.canEmitNonASCII = nonASCII
	return cs
}

func isASCIILetterByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func unquotedGeneralAffixes(section string) (prefix, suffix string, parens, ok bool) {
	var b strings.Builder
	genStart, genEnd := -1, -1
	hasDigitPlaceholder := false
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
			if end := strings.IndexByte(section[i+1:], ']'); end >= 0 {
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
			hasDigitPlaceholder = true
		}
		if genStart < 0 && i+7 <= len(section) && strings.EqualFold(section[i:i+7], "general") &&
			(i == 0 || !isASCIILetterByte(section[i-1])) &&
			(i+7 == len(section) || !isASCIILetterByte(section[i+7])) {
			genStart = b.Len()
			b.WriteString(section[i : i+7])
			genEnd = b.Len()
			i += 7
			continue
		}
		b.WriteByte(c)
		i++
	}
	if hasDigitPlaceholder || genStart < 0 || quoted {
		return "", "", false, false
	}
	raw := b.String()
	leadTrim := len(raw) - len(strings.TrimLeftFunc(raw, unicode.IsSpace))
	clean := strings.TrimSpace(raw)
	genStart -= leadTrim
	genEnd -= leadTrim
	if genStart < 0 || genEnd > len(clean) {
		return "", "", false, false
	}
	return clean[:genStart], clean[genEnd:], parens, true
}

func precomputeNegativeAffixes(prefix, suffix string, parens bool) (negPrefix, negSuffix string) {
	if parens {
		if (strings.Contains(prefix, "(") && strings.Contains(suffix, ")")) || strings.HasPrefix(prefix, "(") {
			return prefix, suffix
		}
		return "(" + strings.TrimPrefix(prefix, "-"), suffix + ")"
	}
	if strings.Contains(prefix, "-") || strings.Contains(suffix, "-") {
		return prefix, suffix
	}
	return "-" + prefix, suffix
}

func hashFormatKey(id int, code string) uint32 {
	h := uint32(2166136261)
	h = (h ^ uint32(id)) * 16777619
	for i := 0; i < len(code); i++ {
		h = (h ^ uint32(code[i])) * 16777619
	}
	return h
}

func resolveCompiledFormat(id int, code string) *compiledFormat {
	if code == "" {
		if id >= 0 && id < len(builtinCompiled) {
			return builtinCompiled[id]
		}
		return compileFormatCached(id, "")
	}
	return compileFormatCached(id, code)
}

func compileFormatCached(id int, code string) *compiledFormat {
	slot := hashFormatKey(id, code) & uint32(len(compiledCache)-1)
	if c := compiledCache[slot].Load(); c != nil && c.id == id && c.code == code {
		return c
	}
	c := compileFormat(id, code)
	compiledCache[slot].Store(c)
	return c
}

func (c *compiledFormat) selectSection(negative, zero bool) *compiledSection {
	if c.numSections <= 1 {
		return &c.sections[0]
	}
	if negative {
		return &c.sections[1]
	}
	if !zero || c.numSections == 2 {
		return &c.sections[0]
	}
	return &c.sections[2]
}

var zeroDigitByte = [1]byte{'0'}

// parseFastPlainDecimal parses plain decimal numbers of length <= 64 (no
// exponent, no whitespace) into a stack buffer with zero heap allocations.
// Every accepted number is guaranteed strictly finite and non-underflowing in
// float64 (10^-64 <= |val| <= 10^64, or exact decimal zero).
func parseFastPlainDecimal(raw string, buf *[64]byte) (digits []byte, exponent int64, negative, isZero, ok bool) {
	n := len(raw)
	if n == 0 || n > 64 {
		return nil, 0, false, false, false
	}
	i := 0
	switch raw[0] {
	case '-':
		negative = true
		i = 1
	case '+':
		i = 1
	}
	if i >= n {
		return nil, 0, false, false, false
	}
	seenPoint := false
	totalDigits := 0
	dLen := 0
	for ; i < n; i++ {
		ch := raw[i]
		if ch >= '0' && ch <= '9' {
			totalDigits++
			if seenPoint {
				exponent--
			}
			if dLen > 0 || ch != '0' {
				buf[dLen] = ch
				dLen++
			}
			continue
		}
		if ch == '.' && !seenPoint {
			seenPoint = true
			continue
		}
		return nil, 0, false, false, false
	}
	if totalDigits == 0 {
		return nil, 0, false, false, false
	}
	if dLen == 0 {
		return zeroDigitByte[:], 0, false, true, true
	}
	for dLen > 0 && buf[dLen-1] == '0' {
		dLen--
		exponent++
	}
	return buf[:dLen], exponent, negative, false, true
}

func (c *compiledFormat) formatNumeric(raw string, date1904 bool) string {
	if raw == "" {
		return raw
	}
	if c.kind == compiledGeneral {
		return formatGeneralRaw(raw)
	}
	// Fast path for plain decimals on section/custom-general formats: avoids
	// strconv.ParseFloat and excelformula.ParseDecimal heap allocations.
	if c.hasDecimalSection || c.kind == compiledCustomGeneral {
		var digitBuf [64]byte
		if digits, exp, neg, isZero, ok := parseFastPlainDecimal(raw, &digitBuf); ok {
			if c.kind == compiledCustomGeneral {
				if out, ok := formatDecimalGeneralParts(digits, exp, neg, isZero); ok {
					return out
				}
			} else {
				sec := c.selectSection(neg, isZero)
				if sec.decKind != secDecNone {
					if out, ok := sec.formatDecimalParts(digits, exp, neg, isZero); ok {
						return out
					}
				}
			}
		}
	}
	// Full float64 validation path (handles scientific notation, dates,
	// non-decimal custom formats, overflow/underflow/NaN/Inf, >64 byte inputs).
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return raw
	}
	if v == 0 {
		if !IsDecimalZero(raw) {
			return raw
		}
		v = 0
		raw = "0"
	}
	switch c.kind {
	case compiledBuiltinDate:
		return FormatExcelDate(v, date1904, c.id)
	case compiledBuiltinSci:
		return strconv.FormatFloat(v, 'E', 2, 64)
	case compiledRawFallback:
		return raw
	case compiledCustomGeneral:
		if n, ok := excelformula.ParseDecimal(raw); ok {
			if out, ok := decimalGeneralDisplay(n); ok {
				return out
			}
		}
		return strconv.FormatFloat(v, 'f', -1, 64)
	case compiledSections:
		if c.hasDecimalSection {
			sec := c.selectSection(v < 0, v == 0)
			if sec.decKind != secDecNone {
				if n, ok := excelformula.ParseDecimal(raw); ok {
					sec = c.selectSection(n.Negative, n.Digits == "0")
					if out, ok := sec.formatDecimal(n); ok {
						return out
					}
				}
			}
		}
		if c.code != "" {
			return c.formatCustomFloat(v, date1904)
		}
		return formatBuiltinFallback(v, c.id, date1904)
	}
	return raw
}

func (c *compiledFormat) formatDecimalOnly(raw string) (string, bool) {
	if c.kind != compiledSections && c.kind != compiledCustomGeneral {
		return "", false
	}
	var digitBuf [64]byte
	if digits, exp, neg, isZero, ok := parseFastPlainDecimal(raw, &digitBuf); ok {
		if c.kind == compiledCustomGeneral {
			return formatDecimalGeneralParts(digits, exp, neg, isZero)
		}
		return c.selectSection(neg, isZero).formatDecimalParts(digits, exp, neg, isZero)
	}
	n, ok := excelformula.ParseDecimal(raw)
	if !ok {
		return "", false
	}
	if c.kind == compiledCustomGeneral {
		return decimalGeneralDisplay(n)
	}
	return c.selectSection(n.Negative, n.Digits == "0").formatDecimal(n)
}

func (c *compiledFormat) formatCustomFloat(v float64, date1904 bool) string {
	if c.kind == compiledCustomGeneral {
		return strconv.FormatFloat(v, 'f', -1, 64)
	}
	if c.kind != compiledSections {
		return ""
	}
	sec := c.selectSection(v < 0, v == 0)
	switch sec.custKind {
	case secCustEmpty:
		return ""
	case secCustGeneral:
		prefix, suffix := sec.custPrefix, sec.custSuffix
		if v < 0 {
			prefix, suffix = sec.custNegPrefix, sec.custNegSuffix
		}
		return prefix + strconv.FormatFloat(math.Abs(v), 'f', -1, 64) + suffix
	case secCustDate:
		return formatCompiledDate(v, sec.dateOps, date1904)
	case secCustLiteral:
		return sec.custLiteral
	case secCustScientific:
		return strconv.FormatFloat(v, 'E', sec.custDecimals, 64)
	case secCustNumber:
		negative := v < 0
		abs := math.Abs(v)
		if sec.custPercent {
			abs *= 100
		}
		prefix, suffix := sec.custPrefix, sec.custSuffix
		if negative {
			prefix, suffix = sec.custNegPrefix, sec.custNegSuffix
		}
		return formatFloatNumberWithAffix(abs, sec.custDecimals, sec.custGrouping, sec.custPercent, prefix, suffix)
	default:
		return ""
	}
}

func (sec *compiledSection) formatDecimal(n excelformula.Decimal) (string, bool) {
	return sec.formatDecimalParts([]byte(n.Digits), n.Exponent, n.Negative, n.Digits == "0")
}

func (sec *compiledSection) formatDecimalParts(digits []byte, exponent int64, negative, isZero bool) (string, bool) {
	switch sec.decKind {
	case secDecFixed:
		prefix, suffix := sec.decPrefix, sec.decSuffix
		if negative {
			prefix, suffix = sec.decNegPrefix, sec.decNegSuffix
		}
		return formatDecimalWithAffix(digits, exponent, isZero, sec.decDecimals, sec.decShift, sec.decMinInt, sec.decGrouping, prefix, suffix)
	case secDecLiteral:
		return sec.decLiteral, true
	case secDecGeneral:
		body, ok := formatDecimalGeneralParts(digits, exponent, false, isZero)
		if !ok {
			return "", false
		}
		prefix, suffix := sec.decPrefix, sec.decSuffix
		if negative {
			prefix, suffix = sec.decNegPrefix, sec.decNegSuffix
		}
		if len(prefix)+len(body)+len(suffix) > formats.NumericDisplayBytes {
			return "", false
		}
		return prefix + body + suffix, true
	default:
		return "", false
	}
}

func formatDecimalGeneralParts(digits []byte, exponent int64, negative, isZero bool) (string, bool) {
	decimals := max(0, -exponent)
	if decimals > formats.NumericDisplayBytes {
		return "", false
	}
	prefix := ""
	if negative {
		prefix = "-"
	}
	return formatDecimalWithAffix(digits, exponent, isZero, int(decimals), 0, 1, false, prefix, "")
}

func formatFloatNumberWithAffix(abs float64, decimals int, grouping, percent bool, prefix, suffix string) string {
	var rawBuf [64]byte
	raw := strconv.AppendFloat(rawBuf[:0], abs, 'f', decimals, 64)
	if !grouping && !percent && prefix == "" && suffix == "" {
		return string(raw)
	}
	dot := len(raw)
	for i := 0; i < len(raw); i++ {
		if raw[i] == '.' {
			dot = i
			break
		}
	}
	wholeLen := dot
	commas := 0
	if grouping && wholeLen > 3 {
		commas = (wholeLen - 1) / 3
	}
	pctLen := 0
	if percent {
		pctLen = 1
	}
	totalLen := len(prefix) + len(raw) + commas + pctLen + len(suffix)
	var outBuf [128]byte
	var out []byte
	if totalLen <= len(outBuf) {
		out = outBuf[:totalLen]
	} else {
		out = make([]byte, totalLen)
	}
	pos := copy(out, prefix)
	if commas > 0 {
		firstGroup := wholeLen % 3
		if firstGroup == 0 {
			firstGroup = 3
		}
		pos += copy(out[pos:], raw[:firstGroup])
		for i := firstGroup; i < wholeLen; i += 3 {
			out[pos] = ','
			pos++
			out[pos] = raw[i]
			out[pos+1] = raw[i+1]
			out[pos+2] = raw[i+2]
			pos += 3
		}
		pos += copy(out[pos:], raw[dot:])
	} else {
		pos += copy(out[pos:], raw)
	}
	if percent {
		out[pos] = '%'
		pos++
	}
	copy(out[pos:], suffix)
	return string(out)
}

func formatGeneralRaw(raw string) string {
	if raw == "" {
		return raw
	}
	if IsDecimalZero(raw) {
		if v, err := strconv.ParseFloat(raw, 64); err == nil && v == 0 {
			return "0"
		}
	}
	return raw
}

func formatBuiltinFallback(v float64, fmtID int, date1904 bool) string {
	switch fmtID {
	case 0:
		return strconv.FormatFloat(v, 'f', -1, 64)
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
	case 37, 38, 41, 42:
		return FormatAccounting(v, 0, true)
	case 39, 40, 43, 44:
		return FormatAccounting(v, 2, true)
	}
	return strconv.FormatFloat(v, 'f', -1, 64)
}

// --- Read-only, thread-safe helper methods on *Table ---

// IsGeneralStyle reports whether style resolves to the built-in General format
// (fmtID == 0 with no custom format override).
func (t *Table) IsGeneralStyle(style int) bool {
	if t == nil {
		return true
	}
	if style < 0 || style >= len(t.Styles) {
		return len(t.NumFmts) == 0 || t.NumFmts[0] == ""
	}
	id := t.Styles[style].NumFmtID
	if id != 0 {
		return false
	}
	return len(t.NumFmts) == 0 || t.NumFmts[0] == ""
}

func (t *Table) styleASCIIMask(style int) uint32 {
	if t == nil || style < 0 || style >= len(t.Styles) {
		return generalASCIIMask
	}
	si := &t.Styles[style]
	if si.NumFmtID == 0 {
		return generalASCIIMask
	}
	if c := si.compiled; c != nil && c.id == si.NumFmtID {
		return c.asciiMask
	}
	var code string
	if len(t.NumFmts) > 0 {
		code = t.NumFmts[si.NumFmtID]
	}
	return resolveCompiledFormat(si.NumFmtID, code).asciiMask
}

func (t *Table) anyStyleASCIIMask() uint32 {
	if t == nil || len(t.Styles) == 0 {
		return generalASCIIMask
	}
	if t.compiledReady {
		return t.anyASCIIMask
	}
	var union uint32
	for i := range t.Styles {
		union |= t.styleASCIIMask(i)
	}
	return union
}

// NumericFormatCanEmitLetters reports whether style's compiled numeric format
// can ever emit any ASCII letter [a-zA-Z] for valid numeric values (including
// 'e'/'E' for General or scientific formats, month/weekday names, AM/PM, or
// literal letters in custom formats).
func (t *Table) NumericFormatCanEmitLetters(style int) bool {
	return t.styleASCIIMask(style) != 0
}

// NumericFormatCanMatchASCII reports whether style's compiled numeric format
// could possibly emit all ASCII letters [a-z] contained in lowerNeedle.
// Returning false guarantees no valid numeric value with this style can format
// to a string matching lowerNeedle (zero false negatives).
func (t *Table) NumericFormatCanMatchASCII(style int, lowerNeedle string) bool {
	return maskCanMatchASCII(t.styleASCIIMask(style), lowerNeedle)
}

// NumericFormatCanMatchAnyASCII reports whether ANY style in the workbook could
// format a valid numeric value to emit all ASCII letters in lowerNeedle.
func (t *Table) NumericFormatCanMatchAnyASCII(lowerNeedle string) bool {
	return maskCanMatchASCII(t.anyStyleASCIIMask(), lowerNeedle)
}

func (t *Table) styleCanEmitNonASCII(style int) bool {
	if t == nil || style < 0 || style >= len(t.Styles) {
		return false
	}
	si := &t.Styles[style]
	if si.NumFmtID == 0 {
		return false
	}
	if c := si.compiled; c != nil && c.id == si.NumFmtID {
		return c.canEmitNonASCII
	}
	var code string
	if len(t.NumFmts) > 0 {
		code = t.NumFmts[si.NumFmtID]
	}
	return resolveCompiledFormat(si.NumFmtID, code).canEmitNonASCII
}

// NumericFormatCanMatchNonASCII reports whether ANY style in the workbook could
// format a valid numeric value to emit any non-ASCII byte (>= 0x80).
// Nil-safe: returns false when t is nil or has no non-ASCII numeric formats.
func (t *Table) NumericFormatCanMatchNonASCII() bool {
	if t == nil || len(t.Styles) == 0 {
		return false
	}
	if t.compiledReady {
		return t.anyNonASCII
	}
	for i := range t.Styles {
		if t.styleCanEmitNonASCII(i) {
			return true
		}
	}
	return false
}

// FormatNumeric formats raw using the pre-compiled style descriptor on t.
func (t *Table) FormatNumeric(raw string, style int, date1904 bool) string {
	if raw == "" {
		return raw
	}
	if t == nil || style < 0 || style >= len(t.Styles) {
		return formatGeneralRaw(raw)
	}
	si := &t.Styles[style]
	if si.NumFmtID == 0 {
		return formatGeneralRaw(raw)
	}
	if c := si.compiled; c != nil && c.id == si.NumFmtID {
		return c.formatNumeric(raw, date1904)
	}
	return FormatNumericID(raw, si.NumFmtID, t.NumFmts, date1904)
}

// FormatNumericID formats raw using the pre-compiled format descriptor for fmtID on t.
func (t *Table) FormatNumericID(raw string, fmtID int, date1904 bool) string {
	if raw == "" {
		return raw
	}
	if fmtID == 0 {
		return formatGeneralRaw(raw)
	}
	if t != nil {
		if c := t.compiledByID[fmtID]; c != nil {
			return c.formatNumeric(raw, date1904)
		}
		return FormatNumericID(raw, fmtID, t.NumFmts, date1904)
	}
	return FormatNumericID(raw, fmtID, nil, date1904)
}

// CompileDateOps pre-compiles a custom Excel date/time format section and
// computes the exact 26-bit mask of ASCII letters it can emit.
type dateOpKind uint8

const (
	dateOpLiteral dateOpKind = iota
	dateOpElapsedH
	dateOpElapsedHH
	dateOpElapsedM
	dateOpElapsedMM
	dateOpElapsedS
	dateOpElapsedSS
	dateOpAMPM
	dateOpAP
	dateOpYear4
	dateOpYear2
	dateOpWeekdayLong
	dateOpWeekdayShort
	dateOpDay2
	dateOpDay1
	dateOpHour12_2
	dateOpHour12_1
	dateOpHour24
	dateOpSec2
	dateOpSec1
	dateOpMin2
	dateOpMin1
	dateOpMonthLong
	dateOpMonthShort
	dateOpMonth2
	dateOpMonth1
)

type compiledDateOp struct {
	kind    dateOpKind
	literal string
	amByte  byte
	pmByte  byte
}

func compileDateOps(format string) ([]compiledDateOp, uint32) {
	hasDatePart := FormatHasToken(format, 'y') || FormatHasToken(format, 'd')
	hasH := FormatHasToken(format, 'h')
	hasS := FormatHasToken(format, 's')
	timeStart := firstFormatToken(format, 'h')
	upper := strings.ToUpper(format)
	has12Hour := strings.Contains(upper, "AM/PM") || strings.Contains(upper, "A/P")

	var ops []compiledDateOp
	var lit strings.Builder
	var mask uint32
	flushLit := func() {
		if lit.Len() > 0 {
			s := lit.String()
			ops = append(ops, compiledDateOp{kind: dateOpLiteral, literal: s})
			mask |= computeLiteralASCIIMask(s)
			lit.Reset()
		}
	}

	quoted := false
	for i := 0; i < len(format); {
		c := format[i]
		if c == '"' {
			quoted = !quoted
			i++
			continue
		}
		if quoted {
			lit.WriteByte(c)
			i++
			continue
		}
		if c == '\\' {
			i++
			if i < len(format) {
				_, size := utf8.DecodeRuneInString(format[i:])
				lit.WriteString(format[i : i+size])
				i += size
			}
			continue
		}
		if c == '_' || c == '*' {
			i++
			if i < len(format) {
				_, size := utf8.DecodeRuneInString(format[i:])
				i += size
			}
			continue
		}
		if c == '[' {
			if end := strings.IndexByte(format[i+1:], ']'); end >= 0 {
				content := strings.ToLower(format[i+1 : i+1+end])
				switch content {
				case "h":
					flushLit()
					ops = append(ops, compiledDateOp{kind: dateOpElapsedH})
				case "hh":
					flushLit()
					ops = append(ops, compiledDateOp{kind: dateOpElapsedHH})
				case "m":
					flushLit()
					ops = append(ops, compiledDateOp{kind: dateOpElapsedM})
				case "mm":
					flushLit()
					ops = append(ops, compiledDateOp{kind: dateOpElapsedMM})
				case "s":
					flushLit()
					ops = append(ops, compiledDateOp{kind: dateOpElapsedS})
				case "ss":
					flushLit()
					ops = append(ops, compiledDateOp{kind: dateOpElapsedSS})
				}
				i += end + 2
				continue
			}
		}
		if len(format)-i >= 5 && strings.EqualFold(format[i:i+5], "AM/PM") {
			flushLit()
			ops = append(ops, compiledDateOp{kind: dateOpAMPM})
			mask |= ampmASCIIMask
			i += 5
			continue
		}
		if len(format)-i >= 3 && strings.EqualFold(format[i:i+3], "A/P") {
			flushLit()
			amB, pmB := byte('A'), byte('P')
			if format[i] == 'a' {
				amB = 'a'
			}
			if format[i+2] == 'p' {
				pmB = 'p'
			}
			ops = append(ops, compiledDateOp{kind: dateOpAP, amByte: amB, pmByte: pmB})
			mask |= apASCIIMask
			i += 3
			continue
		}
		low := asciiLowerByte(c)
		if low == 'y' || low == 'm' || low == 'd' || low == 'h' || low == 's' {
			j := i + 1
			for j < len(format) && asciiLowerByte(format[j]) == low {
				j++
			}
			tokenLen := j - i
			flushLit()
			switch low {
			case 'y':
				if tokenLen >= 4 {
					ops = append(ops, compiledDateOp{kind: dateOpYear4})
				} else {
					ops = append(ops, compiledDateOp{kind: dateOpYear2})
				}
			case 'd':
				if tokenLen >= 4 {
					ops = append(ops, compiledDateOp{kind: dateOpWeekdayLong})
					mask |= longWeekdayASCIIMask
				} else if tokenLen == 3 {
					ops = append(ops, compiledDateOp{kind: dateOpWeekdayShort})
					mask |= shortWeekdayASCIIMask
				} else if tokenLen == 2 {
					ops = append(ops, compiledDateOp{kind: dateOpDay2})
				} else {
					ops = append(ops, compiledDateOp{kind: dateOpDay1})
				}
			case 'h':
				if has12Hour {
					if tokenLen >= 2 {
						ops = append(ops, compiledDateOp{kind: dateOpHour12_2})
					} else {
						ops = append(ops, compiledDateOp{kind: dateOpHour12_1})
					}
				} else {
					ops = append(ops, compiledDateOp{kind: dateOpHour24})
				}
			case 's':
				if tokenLen >= 2 {
					ops = append(ops, compiledDateOp{kind: dateOpSec2})
				} else {
					ops = append(ops, compiledDateOp{kind: dateOpSec1})
				}
			case 'm':
				isMinute := (timeStart >= 0 && i > timeStart) || (!hasDatePart && (hasH || hasS))
				if isMinute {
					if tokenLen >= 2 {
						ops = append(ops, compiledDateOp{kind: dateOpMin2})
					} else {
						ops = append(ops, compiledDateOp{kind: dateOpMin1})
					}
				} else if tokenLen >= 4 {
					ops = append(ops, compiledDateOp{kind: dateOpMonthLong})
					mask |= longMonthASCIIMask
				} else if tokenLen == 3 {
					ops = append(ops, compiledDateOp{kind: dateOpMonthShort})
					mask |= shortMonthASCIIMask
				} else if tokenLen == 2 {
					ops = append(ops, compiledDateOp{kind: dateOpMonth2})
				} else {
					ops = append(ops, compiledDateOp{kind: dateOpMonth1})
				}
			}
			i = j
			continue
		}
		lit.WriteByte(c)
		i++
	}
	flushLit()
	return ops, mask
}
