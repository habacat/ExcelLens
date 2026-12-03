package server

import (
	"strings"
	"unicode/utf8"
)

type sqlLikePattern struct {
	literal           string
	segments          []string
	leading, trailing bool
	wildcards         []rune
}

func compileSQLLike(pattern string) sqlLikePattern {
	leading := strings.HasPrefix(pattern, "%")
	trailing := strings.HasSuffix(pattern, "%")
	literal := strings.Trim(pattern, "%")
	if strings.ContainsRune(pattern, '_') {
		return sqlLikePattern{wildcards: []rune(pattern)}
	}
	if strings.ContainsRune(literal, '%') {
		rawParts := strings.Split(literal, "%")
		segments := make([]string, 0, len(rawParts))
		for _, seg := range rawParts {
			if seg != "" {
				segments = append(segments, seg)
			}
		}
		return sqlLikePattern{segments: segments, leading: leading, trailing: trailing}
	}
	return sqlLikePattern{literal: literal, leading: leading, trailing: trailing}
}

func (p sqlLikePattern) matches(value string) bool {
	switch {
	case p.wildcards != nil:
		return matchSQLLike(value, p.wildcards)
	case len(p.segments) > 0:
		segs := p.segments
		first := segs[0]
		if !p.leading {
			if !strings.HasPrefix(value, first) {
				return false
			}
			value = value[len(first):]
		} else {
			idx := strings.Index(value, first)
			if idx < 0 {
				return false
			}
			value = value[idx+len(first):]
		}
		end := len(segs)
		if !p.trailing {
			last := segs[end-1]
			if !strings.HasSuffix(value, last) {
				return false
			}
			value = value[:len(value)-len(last)]
			end--
		}
		for i := 1; i < end; i++ {
			idx := strings.Index(value, segs[i])
			if idx < 0 {
				return false
			}
			value = value[idx+len(segs[i]):]
		}
		return true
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
		var r rune
		var size int
		if b := text[si]; b < utf8.RuneSelf {
			r = rune(b)
			size = 1
		} else {
			r, size = utf8.DecodeRuneInString(text[si:])
		}
		if pi < len(pattern) && (pattern[pi] == '_' || pattern[pi] != '%' && pattern[pi] == r) {
			si += size
			pi++
		} else if pi < len(pattern) && pattern[pi] == '%' {
			starIdx = pi
			matchIdx = si
			pi++
		} else if starIdx >= 0 {
			pi = starIdx + 1
			if text[matchIdx] < utf8.RuneSelf {
				matchIdx++
			} else {
				_, msize := utf8.DecodeRuneInString(text[matchIdx:])
				matchIdx += msize
			}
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
