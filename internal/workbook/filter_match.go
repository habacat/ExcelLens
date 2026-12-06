package workbook

import (
	"bytes"
	"math"
	"strconv"
	"strings"

	"excellens/internal/excelformula"
	"excellens/internal/rowindex"
)

// filterFoldKey is canonically equivalent to strings.EqualFold, not merely
// ToLower. Unicode simple-fold groups include U+017F (long s) and the Kelvin
// sign; dropping that distinction would make optimized filters incorrect.
func filterFoldKey(s string) string {
	return excelformula.FoldString(s)
}

func isTextCell(cell CellData) bool {
	switch cell.Type {
	case "s", "str", "inlineStr":
		return true
	}
	return false
}

func equalFoldLowerStr(value, lowerNeedle string, ascii, needDotI, needKelvin bool) bool {
	if !ascii {
		return strings.ToLower(value) == lowerNeedle
	}
	if len(value) < len(lowerNeedle) {
		return false
	}
	if len(value) == len(lowerNeedle) {
		return matchFoldASCIIStr(value, lowerNeedle)
	}
	if !needDotI && !needKelvin {
		return false
	}
	if (needDotI && strings.Contains(value, "\xc4\xb0")) || (needKelvin && strings.Contains(value, "\xe2\x84\xaa")) {
		return strings.ToLower(value) == lowerNeedle
	}
	return false
}

func equalFoldLowerBytes(value, lowerNeedle []byte, lowerStr string, ascii, needDotI, needKelvin bool) bool {
	if !ascii {
		return strings.ToLower(string(value)) == lowerStr
	}
	if len(value) < len(lowerNeedle) {
		return false
	}
	if len(value) == len(lowerNeedle) {
		return matchFoldASCIIBytes(value, lowerNeedle)
	}
	if !needDotI && !needKelvin {
		return false
	}
	if (needDotI && bytes.Contains(value, utf8DotI)) || (needKelvin && bytes.Contains(value, utf8Kelvin)) {
		return strings.ToLower(string(value)) == lowerStr
	}
	return false
}

func hasPrefixFoldLowerStr(value, lowerNeedle string, ascii, needDotI, needKelvin bool) bool {
	if !ascii {
		return strings.HasPrefix(strings.ToLower(value), lowerNeedle)
	}
	n := len(lowerNeedle)
	if n == 0 {
		return true
	}
	if len(value) < n {
		return false
	}
	if matchFoldASCIIStr(value[:n], lowerNeedle) {
		return true
	}
	if !needDotI && !needKelvin {
		return false
	}
	w := min(len(value), n*3)
	sub := value[:w]
	if (needDotI && strings.Contains(sub, "\xc4\xb0")) || (needKelvin && strings.Contains(sub, "\xe2\x84\xaa")) {
		return strings.HasPrefix(strings.ToLower(value), lowerNeedle)
	}
	return false
}

func hasPrefixFoldLowerBytes(value, lowerNeedle []byte, lowerStr string, ascii, needDotI, needKelvin bool) bool {
	if !ascii {
		return strings.HasPrefix(strings.ToLower(string(value)), lowerStr)
	}
	n := len(lowerNeedle)
	if n == 0 {
		return true
	}
	if len(value) < n {
		return false
	}
	if matchFoldASCIIBytes(value[:n], lowerNeedle) {
		return true
	}
	if !needDotI && !needKelvin {
		return false
	}
	w := min(len(value), n*3)
	sub := value[:w]
	if (needDotI && bytes.Contains(sub, utf8DotI)) || (needKelvin && bytes.Contains(sub, utf8Kelvin)) {
		return strings.HasPrefix(strings.ToLower(string(value)), lowerStr)
	}
	return false
}

func hasSuffixFoldLowerStr(value, lowerNeedle string, ascii, needDotI, needKelvin bool) bool {
	if !ascii {
		return strings.HasSuffix(strings.ToLower(value), lowerNeedle)
	}
	n := len(lowerNeedle)
	if n == 0 {
		return true
	}
	if len(value) < n {
		return false
	}
	if matchFoldASCIIStr(value[len(value)-n:], lowerNeedle) {
		return true
	}
	if !needDotI && !needKelvin {
		return false
	}
	start := max(0, len(value)-n*3)
	sub := value[start:]
	if (needDotI && strings.Contains(sub, "\xc4\xb0")) || (needKelvin && strings.Contains(sub, "\xe2\x84\xaa")) {
		return strings.HasSuffix(strings.ToLower(value), lowerNeedle)
	}
	return false
}

func hasSuffixFoldLowerBytes(value, lowerNeedle []byte, lowerStr string, ascii, needDotI, needKelvin bool) bool {
	if !ascii {
		return strings.HasSuffix(strings.ToLower(string(value)), lowerStr)
	}
	n := len(lowerNeedle)
	if n == 0 {
		return true
	}
	if len(value) < n {
		return false
	}
	if matchFoldASCIIBytes(value[len(value)-n:], lowerNeedle) {
		return true
	}
	if !needDotI && !needKelvin {
		return false
	}
	start := max(0, len(value)-n*3)
	sub := value[start:]
	if (needDotI && bytes.Contains(sub, utf8DotI)) || (needKelvin && bytes.Contains(sub, utf8Kelvin)) {
		return strings.HasSuffix(strings.ToLower(string(value)), lowerStr)
	}
	return false
}

func matchInFoldStr(value string, allowedExact, allowed map[string]struct{}) bool {
	if _, ok := allowedExact[value]; ok {
		return true
	}
	if len(value) <= 128 {
		var up [128]byte
		ascii := true
		for i := 0; i < len(value); i++ {
			c := value[i]
			if c >= 0x80 {
				ascii = false
				break
			}
			if c >= 'a' && c <= 'z' {
				c -= 'a' - 'A'
			}
			up[i] = c
		}
		if ascii {
			_, ok := allowed[string(up[:len(value)])]
			return ok
		}
	}
	_, ok := allowed[filterFoldKey(value)]
	return ok
}

func matchInFoldBytes(value []byte, allowedExact, allowed map[string]struct{}) bool {
	if _, ok := allowedExact[string(value)]; ok {
		return true
	}
	if len(value) <= 128 {
		var up [128]byte
		ascii := true
		for i := 0; i < len(value); i++ {
			c := value[i]
			if c >= 0x80 {
				ascii = false
				break
			}
			if c >= 'a' && c <= 'z' {
				c -= 'a' - 'A'
			}
			up[i] = c
		}
		if ascii {
			_, ok := allowed[string(up[:len(value)])]
			return ok
		}
	}
	_, ok := allowed[filterFoldKey(string(value))]
	return ok
}

func isBlankStr(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x80 {
			return strings.TrimSpace(s) == ""
		}
		if c != ' ' && c != '\t' && c != '\n' && c != '\r' && c != '\v' && c != '\f' {
			return false
		}
	}
	return true
}

func isBlankBytes(b []byte) bool {
	for i := 0; i < len(b); i++ {
		c := b[i]
		if c >= 0x80 {
			return len(bytes.TrimSpace(b)) == 0
		}
		if c != ' ' && c != '\t' && c != '\n' && c != '\r' && c != '\v' && c != '\f' {
			return false
		}
	}
	return true
}

func matchCompiledFilter(cell CellData, exists bool, rule compiledFilterRule) bool {
	value := ""
	if exists {
		value = filterValue(cell)
	}
	switch rule.Operator {
	case "in":
		return matchInFoldStr(value, rule.allowedExact, rule.allowed)
	case "blank":
		return !exists || isBlankStr(value)
	case "notBlank":
		return exists && !isBlankStr(value)
	case "contains":
		return rule.query.contains(value)
	case "notContains":
		return !rule.query.contains(value)
	case "startsWith":
		return hasPrefixFoldLowerStr(value, rule.needle, rule.asciiNeedle, rule.needDotI, rule.needKelvin)
	case "endsWith":
		return hasSuffixFoldLowerStr(value, rule.needle, rule.asciiNeedle, rule.needDotI, rule.needKelvin)
	case "equals", "notEquals", "gt", "gte", "lt", "lte":
		var left float64
		var numeric bool
		if rule.hasNumeric && !isTextCell(cell) {
			left, numeric = parseFilterNumber(value)
		}
		if rule.Operator == "equals" || rule.Operator == "notEquals" {
			var equal bool
			if numeric {
				equal = compareFilterNumeric(value, rule.Value, left, rule.numericValue) == 0
			} else {
				equal = equalFoldLowerStr(value, rule.needle, rule.asciiNeedle, rule.needDotI, rule.needKelvin)
			}
			if rule.Operator == "equals" {
				return equal
			}
			return !equal
		}
		if !numeric {
			return false
		}
		cmp := compareFilterNumeric(value, rule.Value, left, rule.numericValue)
		switch rule.Operator {
		case "gt":
			return cmp > 0
		case "gte":
			return cmp >= 0
		case "lt":
			return cmp < 0
		default:
			return cmp <= 0
		}
	}
	return false
}

// matchCompiledFilterBytes evaluates a compiled filter rule directly on borrowed
// display bytes without heap allocations for text and plain-ASCII numeric cells.
func matchCompiledFilterBytes(raw []byte, isText, exists bool, rule compiledFilterRule) bool {
	if !exists {
		raw = nil
	}
	switch rule.Operator {
	case "in":
		return matchInFoldBytes(raw, rule.allowedExact, rule.allowed)
	case "blank":
		return !exists || isBlankBytes(raw)
	case "notBlank":
		return exists && !isBlankBytes(raw)
	case "contains":
		return rule.query.containsBytes(raw)
	case "notContains":
		return !rule.query.containsBytes(raw)
	case "startsWith":
		return hasPrefixFoldLowerBytes(raw, rule.needleBytes, rule.needle, rule.asciiNeedle, rule.needDotI, rule.needKelvin)
	case "endsWith":
		return hasSuffixFoldLowerBytes(raw, rule.needleBytes, rule.needle, rule.asciiNeedle, rule.needDotI, rule.needKelvin)
	case "equals", "notEquals", "gt", "gte", "lt", "lte":
		var left float64
		var numeric bool
		if rule.hasNumeric && !isText {
			left, numeric = parseFilterNumberBytes(raw)
		}
		if rule.Operator == "equals" || rule.Operator == "notEquals" {
			var equal bool
			if numeric {
				if left != rule.numericValue {
					equal = false
				} else {
					equal = compareFilterNumeric(string(raw), rule.Value, left, rule.numericValue) == 0
				}
			} else {
				equal = equalFoldLowerBytes(raw, rule.needleBytes, rule.needle, rule.asciiNeedle, rule.needDotI, rule.needKelvin)
			}
			if rule.Operator == "equals" {
				return equal
			}
			return !equal
		}
		if !numeric {
			return false
		}
		var cmp int
		if left < rule.numericValue {
			cmp = -1
		} else if left > rule.numericValue {
			cmp = 1
		} else {
			cmp = compareFilterNumeric(string(raw), rule.Value, left, rule.numericValue)
		}
		switch rule.Operator {
		case "gt":
			return cmp > 0
		case "gte":
			return cmp >= 0
		case "lt":
			return cmp < 0
		default:
			return cmp <= 0
		}
	}
	return false
}

// Numeric float64 comparisons are fast for ordinary Excel numbers. For
// identifiers or decimals beyond float64's exact integer range, a tie must
// be broken using exact base-10 arithmetic, not rounded binary floats.
// It only takes the slower branch when rounded float64 values are identical.
func compareFilterNumeric(a, b string, af, bf float64) int {
	if af < bf {
		return -1
	}
	if af > bf {
		return 1
	}
	if a == b {
		return 0
	}
	ar, aok := rowindex.ExactNumericRat(a)
	br, bok := rowindex.ExactNumericRat(b)
	if aok && bok {
		return ar.Cmp(br)
	}
	return 0 // same representable number, e.g. rounding in formatting
}

func matchFilter(cell CellData, exists bool, rule FilterRule) bool {
	return matchCompiledFilter(cell, exists, compileFilterRule(rule, 0))
}

func filterValue(cell CellData) string {
	if cell.Display != "" {
		return cell.Display
	}
	return cell.Raw
}

func isPlainASCIINumber(s string) bool {
	n := len(s)
	if n == 0 {
		return false
	}
	i := 0
	if s[0] == '+' || s[0] == '-' {
		i = 1
	}
	if i >= n {
		return false
	}
	digits := 0
	for i < n && s[i] >= '0' && s[i] <= '9' {
		digits++
		i++
	}
	if i < n && s[i] == '.' {
		i++
		for i < n && s[i] >= '0' && s[i] <= '9' {
			digits++
			i++
		}
	}
	if digits == 0 {
		return false
	}
	if i == n {
		return true
	}
	if s[i] == 'e' || s[i] == 'E' {
		i++
		if i < n && (s[i] == '+' || s[i] == '-') {
			i++
		}
		expDigits := 0
		for i < n && s[i] >= '0' && s[i] <= '9' {
			expDigits++
			i++
		}
		return expDigits > 0 && i == n
	}
	return false
}

func isPlainASCIINumberBytes(b []byte) bool {
	n := len(b)
	if n == 0 {
		return false
	}
	i := 0
	if b[0] == '+' || b[0] == '-' {
		i = 1
	}
	if i >= n {
		return false
	}
	digits := 0
	for i < n && b[i] >= '0' && b[i] <= '9' {
		digits++
		i++
	}
	if i < n && b[i] == '.' {
		i++
		for i < n && b[i] >= '0' && b[i] <= '9' {
			digits++
			i++
		}
	}
	if digits == 0 {
		return false
	}
	if i == n {
		return true
	}
	if b[i] == 'e' || b[i] == 'E' {
		i++
		if i < n && (b[i] == '+' || b[i] == '-') {
			i++
		}
		expDigits := 0
		for i < n && b[i] >= '0' && b[i] <= '9' {
			expDigits++
			i++
		}
		return expDigits > 0 && i == n
	}
	return false
}

// parseFilterNumber accepts common Excel display forms (thousands separators,
// currency suffixes, percentages and accounting-style negative numbers).
// Percentages are compared in their displayed percentage units, so 12.5%
// compares equal to an entered filter value of 12.5% or 12.5.
func parseFilterNumber(value string) (float64, bool) {
	start, end := 0, len(value)
	for start < end && (value[start] == ' ' || value[start] == '\t' || value[start] == '\n' || value[start] == '\r' || value[start] == '\v' || value[start] == '\f') {
		start++
	}
	for end > start && (value[end-1] == ' ' || value[end-1] == '\t' || value[end-1] == '\n' || value[end-1] == '\r' || value[end-1] == '\v' || value[end-1] == '\f') {
		end--
	}
	if start >= end {
		return 0, false
	}
	s := value[start:end]
	if isPlainASCIINumber(s) {
		n, err := strconv.ParseFloat(s, 64)
		if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
			return 0, false
		}
		return n, true
	}
	hasDigit := false
	hasNonASCII := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= '0' && c <= '9' {
			hasDigit = true
		} else if c >= 0x80 {
			hasNonASCII = true
		}
	}
	if !hasDigit {
		return 0, false
	}
	if hasNonASCII {
		s = strings.TrimSpace(value)
		if s == "" {
			return 0, false
		}
	}
	negative := false
	if len(s) >= 2 && s[0] == '(' && s[len(s)-1] == ')' {
		negative = true
		s = strings.TrimSpace(s[1 : len(s)-1])
	}
	if strings.IndexByte(s, ',') >= 0 {
		s = strings.ReplaceAll(s, ",", "")
	}
	if strings.IndexByte(s, '$') >= 0 {
		s = strings.ReplaceAll(s, "$", "")
	}
	if hasNonASCII {
		s = strings.ReplaceAll(s, "￥", "")
		s = strings.ReplaceAll(s, "¥", "")
		s = strings.ReplaceAll(s, "元", "")
		s = strings.ReplaceAll(s, "人民币", "")
	}
	s = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(s), "%"))
	if !isPlainASCIINumber(s) {
		return 0, false
	}
	n, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
		return 0, false
	}
	if negative {
		n = -n
	}
	return n, true
}

func parseFilterNumberBytes(raw []byte) (float64, bool) {
	start, end := 0, len(raw)
	for start < end && (raw[start] == ' ' || raw[start] == '\t' || raw[start] == '\n' || raw[start] == '\r' || raw[start] == '\v' || raw[start] == '\f') {
		start++
	}
	for end > start && (raw[end-1] == ' ' || raw[end-1] == '\t' || raw[end-1] == '\n' || raw[end-1] == '\r' || raw[end-1] == '\v' || raw[end-1] == '\f') {
		end--
	}
	if start >= end {
		return 0, false
	}
	s := raw[start:end]
	if isPlainASCIINumberBytes(s) {
		n, err := strconv.ParseFloat(string(s), 64)
		if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
			return 0, false
		}
		return n, true
	}
	hasDigit := false
	for i := 0; i < len(s); i++ {
		if s[i] >= '0' && s[i] <= '9' {
			hasDigit = true
			break
		}
	}
	if !hasDigit {
		return 0, false
	}
	return parseFilterNumber(string(raw))
}
