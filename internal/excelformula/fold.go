package excelformula

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// FoldRune applies Excel's case-insensitive simple Unicode folding to a single rune.
func FoldRune(r rune) rune {
	if r < 0x80 {
		if r >= 'a' && r <= 'z' {
			return r - ('a' - 'A')
		}
		return r
	}
	if (r >= 0x4E00 && r <= 0x9FFF) ||
		(r >= 0x3000 && r <= 0x30FF) ||
		(r >= 0x3400 && r <= 0x4DBF) ||
		(r >= 0xAC00 && r <= 0xD7AF) {
		return r
	}
	minimum := r
	for folded := unicode.SimpleFold(r); folded != r; folded = unicode.SimpleFold(folded) {
		if folded < minimum {
			minimum = folded
		}
	}
	return minimum
}

// FoldString applies Excel's case-insensitive simple Unicode folding.
func FoldString(s string) string {
	for i := 0; i < len(s); {
		c := s[i]
		if c < 0x80 {
			if c >= 'a' && c <= 'z' {
				return foldStringSlow(s, i)
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if (r == utf8.RuneError && size == 1) || FoldRune(r) != r {
			return foldStringSlow(s, i)
		}
		i += size
	}
	return s
}

func foldStringSlow(s string, firstDiff int) string {
	var out strings.Builder
	out.Grow(len(s))
	out.WriteString(s[:firstDiff])
	for i := firstDiff; i < len(s); {
		c := s[i]
		if c < 0x80 {
			if c >= 'a' && c <= 'z' {
				c -= 'a' - 'A'
			}
			out.WriteByte(c)
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		out.WriteRune(FoldRune(r))
		i += size
	}
	return out.String()
}

// InFoldedSet looks up EqualFold-equivalent keys produced by FoldString.
// Short ASCII fields use the same stack buffer for byte and string input.
func InFoldedSet[T ~string | ~[]byte](value T, keys map[string]struct{}) bool {
	var up [128]byte
	if len(value) <= len(up) {
		i := 0
		for ; i < len(value); i++ {
			c := value[i]
			if c >= 0x80 {
				break
			}
			if c >= 'a' && c <= 'z' {
				c -= 'a' - 'A'
			}
			up[i] = c
		}
		if i == len(value) {
			_, ok := keys[string(up[:i])]
			return ok
		}
	}
	_, ok := keys[FoldString(string(value))]
	return ok
}
