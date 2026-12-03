package server

import (
	"strings"
	"unicode/utf8"
)

type sqlLikePattern struct {
	literal           string
	leading, trailing bool
	wildcards         []rune
}

func compileSQLLike(pattern string) sqlLikePattern {
	literal := strings.Trim(pattern, "%")
	if strings.ContainsAny(literal, "_%") {
		return sqlLikePattern{wildcards: []rune(pattern)}
	}
	return sqlLikePattern{literal: literal, leading: strings.HasPrefix(pattern, "%"), trailing: strings.HasSuffix(pattern, "%")}
}

func (p sqlLikePattern) matches(value string) bool {
	switch {
	case p.wildcards != nil:
		return matchSQLLike(value, p.wildcards)
	case p.leading && p.trailing:
		return strings.Contains(value, p.literal)
	case p.leading:
		return strings.HasSuffix(value, p.literal)
	case p.trailing:
		return strings.HasPrefix(value, p.literal)
	default:
		return value == p.literal
	}
}

func matchSQLLike(text string, pattern []rune) bool {
	si, pi := 0, 0
	starIdx, matchIdx := -1, 0
	for si < len(text) {
		r, size := utf8.DecodeRuneInString(text[si:])
		if pi < len(pattern) && (pattern[pi] == '_' || pattern[pi] != '%' && pattern[pi] == r) {
			si += size
			pi++
		} else if pi < len(pattern) && pattern[pi] == '%' {
			starIdx = pi
			matchIdx = si
			pi++
		} else if starIdx >= 0 {
			pi = starIdx + 1
			_, msize := utf8.DecodeRuneInString(text[matchIdx:])
			matchIdx += msize
			si = matchIdx
		} else {
			return false
		}
	}
	for pi < len(pattern) && pattern[pi] == '%' {
		pi++
	}
	return pi == len(pattern)
}
