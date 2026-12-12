package searchtext

import (
	"bytes"
	"strings"
)

// Only İ and K can shrink to ASCII when lowercased. An ASCII prefix or
// suffix of length n can therefore consume at most 3*n input bytes.
func mayShrink[T string | []byte](q *Query, value T) bool {
	if !q.needDotI && !q.needKelvin {
		return false
	}
	if s, ok := any(value).(string); ok {
		return q.needDotI && strings.Contains(s, "İ") || q.needKelvin && strings.Contains(s, "K")
	}
	b := any(value).([]byte)
	return q.needDotI && bytes.Contains(b, utf8DotI) || q.needKelvin && bytes.Contains(b, utf8Kelvin)
}

func Equal[T string | []byte](q *Query, value T) bool {
	if q.asciiNeedle {
		if len(value) == len(q.needle) {
			return matchASCII(value, q.needle)
		}
		if len(value) < len(q.needle) || !mayShrink(q, value) {
			return false
		}
	}
	return strings.ToLower(string(value)) == q.needle
}

func HasPrefix[T string | []byte](q *Query, value T) bool {
	if q.asciiNeedle {
		n := len(q.needle)
		if len(value) < n {
			return false
		}
		if matchASCII(value[:n], q.needle) {
			return true
		}
		if !mayShrink(q, value[:min(len(value), 3*n)]) {
			return false
		}
	}
	return strings.HasPrefix(strings.ToLower(string(value)), q.needle)
}

func HasSuffix[T string | []byte](q *Query, value T) bool {
	if q.asciiNeedle {
		n := len(q.needle)
		if len(value) < n {
			return false
		}
		if matchASCII(value[len(value)-n:], q.needle) {
			return true
		}
		if !mayShrink(q, value[max(0, len(value)-3*n):]) {
			return false
		}
	}
	return strings.HasSuffix(strings.ToLower(string(value)), q.needle)
}
