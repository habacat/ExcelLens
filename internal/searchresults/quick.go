package searchresults

import (
	"errors"
	"unicode/utf8"

	"excellens/internal/formats"
)

var ErrQuickLimit = errors.New("快速搜索结果过大，请缩小范围或使用全量搜索")

// QuickBytes bounds both retained text and its escaped JSON representation.
// The fixed part covers the struct, field names, delimiters and coordinates.
// Only long values need a scan. Short values use the worst-case expansion.
func (h Hit) QuickBytes() int64 {
	return 160 + escapedBytes(h.Sheet) + escapedBytes(h.Ref) + escapedBytes(h.Value) + escapedBytes(h.Formula)
}

func escapedBytes(s string) int64 {
	n := int64(len(s))
	if n < 64 {
		return 6 * n
	}
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			switch c {
			case '"', '\\', '\b', '\f', '\n', '\r', '\t':
				n++
			default:
				if c < 0x20 || c == '<' || c == '>' || c == '&' {
					n += 5
				}
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			n += 5
		} else if r == '\u2028' || r == '\u2029' {
			n += 3
		}
		i += size
	}
	return n
}

// Charge in delivery order, including hits retained from earlier sheets.
func ChargeQuick(used int64, hits []Hit) (int64, error) {
	for _, h := range hits {
		used += h.QuickBytes()
		if used > formats.QuickSearchBytes {
			return used, ErrQuickLimit
		}
	}
	return used, nil
}
