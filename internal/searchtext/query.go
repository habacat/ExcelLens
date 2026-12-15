// Package searchtext implements the lowercase substring semantics shared by source scans and result filters.
package searchtext

import (
	"bytes"
	"strings"
)

var (
	utf8DotI   = []byte("\xc4\xb0")     // U+0130 'İ' -> unicode.ToLower = 'i'
	utf8Kelvin = []byte("\xe2\x84\xaa") // U+212A 'K' -> unicode.ToLower = 'k'
)

// Lower English/tabular letter frequency rank (higher = rarer = better SIMD anchor).
var asciiLetterRarity = [26]uint8{
	0: 3, 'b' - 'a': 17, 'c' - 'a': 11, 'd' - 'a': 10, 'e' - 'a': 1,
	'f' - 'a': 16, 'g' - 'a': 15, 'h' - 'a': 9, 'i' - 'a': 5, 'j' - 'a': 22,
	'k' - 'a': 21, 'l' - 'a': 8, 'm' - 'a': 13, 'n' - 'a': 6, 'o' - 'a': 4,
	'p' - 'a': 14, 'q' - 'a': 24, 'r' - 'a': 7, 's' - 'a': 7, 't' - 'a': 2,
	'u' - 'a': 12, 'v' - 'a': 20, 'w' - 'a': 19, 'x' - 'a': 23, 'y' - 'a': 18,
	'z' - 'a': 25,
}

// Query is immutable after compilation. It uses ToLower, not EqualFold.
type Query struct {
	needle       string
	literal      bool
	asciiNeedle  bool
	mixedASCII   bool
	needDotI     bool
	needKelvin   bool
	anchorPos    int
	anchorLower  byte
	anchorUpper  byte
	checkPos     int
	checkLower   byte
	checkUpper   byte
	litAnchor    string
	litAnchorPos int
}

func (q *Query) Needle() string { return q.needle }
func (q *Query) ASCII() bool    { return q.asciiNeedle }

// CanScanRaw reports whether unescaped byte spans can be searched without
// decoding the entire span. Callers still handle formatted values and escapes.
func (q *Query) CanScanRaw() bool { return q.literal || q.asciiNeedle || q.mixedASCII }

// RawIndex locates the first match when case conversion preserves offsets.
// A true second result guarantees byte coordinates, including -1 for a miss.
// With a width-changing fold, callers must search individual decoded fields.
func (q *Query) RawIndex(data []byte) (int, bool) {
	if q.literal {
		return bytes.Index(data, []byte(q.needle)), true
	}
	if q.asciiNeedle && !q.mixedASCII && !q.needDotI && !q.needKelvin {
		return indexASCII(q, data), true
	}
	return 0, false
}

// UnmatchedPrefix returns a conservative length in input bytes. An entire
// block can still be rejected when the first match cannot be located safely.
func (q *Query) UnmatchedPrefix(data []byte) int {
	if i, known := q.RawIndex(data); known {
		if i >= 0 {
			return i
		}
	} else if !q.CanScanRaw() || q.ContainsBytes(data) {
		return 0
	}
	return len(data)
}

// CompileLower takes a needle already normalized with strings.ToLower.
//
// Lowercasing cannot introduce or remove ASCII nonletters or basic Han
// characters. For these common amount, ID and Chinese queries, strings.Contains
// can use the standard library's architecture-dispatched substring search.
// For pure-ASCII case-folded queries (and mixed literal + ASCII-letter queries),
// only U+0130 ('İ' -> 'i') and U+212A ('K' -> 'k') in the entire Unicode
// standard lowercase to ASCII; all other UTF-8 haystacks (including Chinese
// text) can be scanned directly at byte level with zero allocations.
func CompileLower(lower string) Query {
	q := Query{
		needle:      lower,
		literal:     true,
		asciiNeedle: true,
		checkPos:    -1,
	}
	mixedOK := true
	runStart := -1
	bestStart, bestEnd := 0, 0
	for i, r := range lower {
		isLit := literalSearchRune(r)
		if !isLit {
			q.literal = false
			if runStart >= 0 {
				if i-runStart > bestEnd-bestStart {
					bestStart, bestEnd = runStart, i
				}
				runStart = -1
			}
			if r < 'a' || r > 'z' {
				mixedOK = false
			}
		} else if runStart < 0 {
			runStart = i
		}
		if r >= 0x80 {
			q.asciiNeedle = false
		}
	}
	if runStart >= 0 && len(lower)-runStart > bestEnd-bestStart {
		bestStart, bestEnd = runStart, len(lower)
	}
	if q.literal || len(lower) == 0 {
		return q
	}
	// A run of digits or punctuation is a better anchor than a single common
	// digit in identifiers such as ITEM-00999. It cannot change case or width.
	if !q.asciiNeedle || bestEnd-bestStart >= 3 {
		if mixedOK && bestEnd > bestStart {
			q.mixedASCII = true
			q.litAnchor = lower[bestStart:bestEnd]
			q.litAnchorPos = bestStart
			q.needDotI = strings.IndexByte(lower, 'i') >= 0
			q.needKelvin = strings.IndexByte(lower, 'k') >= 0
		}
		return q
	}
	bestScore := -1
	secondScore := -1
	for i := 0; i < len(lower); i++ {
		c := lower[i]
		switch c {
		case 'i':
			q.needDotI = true
		case 'k':
			q.needKelvin = true
		}
		var score int
		if c < 'a' || c > 'z' {
			switch c {
			case ' ', '<', '>', '=', '"', '\'':
				score = 3
			case '-', '_', '/', ':', '.', ',':
				score = 5
			default:
				if c >= '0' && c <= '9' {
					score = 30
				} else {
					score = 60 // rare non-letter single-byte SIMD anchor
				}
			}
		} else if c == 'i' || c == 'k' {
			// Prefer non-'i'/non-'k' anchors so !sawAnchor proves neither
			// U+0130 ('İ' -> 'i') nor U+212A ('K' -> 'k') can produce a match.
			score = 0
		} else {
			score = int(asciiLetterRarity[c-'a'])
		}
		if score > bestScore {
			if bestScore >= 0 {
				secondScore = bestScore
				q.checkPos = q.anchorPos
				q.checkLower = q.anchorLower
				q.checkUpper = q.anchorUpper
			}
			bestScore = score
			q.anchorPos = i
			q.anchorLower = c
			if c >= 'a' && c <= 'z' {
				q.anchorUpper = c - ('a' - 'A')
			} else {
				q.anchorUpper = c
			}
		} else if score > secondScore {
			secondScore = score
			q.checkPos = i
			q.checkLower = c
			if c >= 'a' && c <= 'z' {
				q.checkUpper = c - ('a' - 'A')
			} else {
				q.checkUpper = c
			}
		}
	}
	return q
}

func literalSearchRune(r rune) bool {
	if r < 128 {
		return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z')
	}
	return r >= 0x4e00 && r <= 0x9fff
}

func (q *Query) Contains(value string) bool {
	if q.literal {
		return strings.Contains(value, q.needle)
	}
	if q.mixedASCII {
		return containsMixed(q, value)
	}
	if q.asciiNeedle {
		return indexASCII(q, value) >= 0
	}
	return strings.Contains(strings.ToLower(value), q.needle)
}

func (q *Query) ContainsBytes(value []byte) bool {
	if q.literal {
		return bytes.Contains(value, []byte(q.needle))
	}
	if q.mixedASCII {
		return containsMixed(q, value)
	}
	if q.asciiNeedle {
		return indexASCII(q, value) >= 0
	}
	return strings.Contains(strings.ToLower(string(value)), q.needle)
}

// Keep the standard library's optimized searches for both storage forms;
// never convert an entire borrowed block to a string just to locate an anchor.
func index[T string | []byte](value T, needle string) int {
	if s, ok := any(value).(string); ok {
		return strings.Index(s, needle)
	}
	return bytes.Index(any(value).([]byte), []byte(needle))
}

func indexByte[T string | []byte](value T, b byte) int {
	if s, ok := any(value).(string); ok {
		return strings.IndexByte(s, b)
	}
	return bytes.IndexByte(any(value).([]byte), b)
}

func containsMixed[T string | []byte](q *Query, value T) bool {
	n := len(q.needle)
	if n == 0 {
		return true
	}
	if len(value) < n {
		return false
	}
	limit := len(value) - n
	anchorPos := q.litAnchorPos
	anchor := q.litAnchor
	anchorEnd := anchorPos + len(anchor)
	pos := 0
	sawAnchor := false
	for pos <= limit {
		idx := index(value[pos+anchorPos:limit+anchorEnd], anchor)
		if idx < 0 {
			break
		}
		sawAnchor = true
		cand := pos + idx
		if (anchorPos == 0 || matchASCII(value[cand:cand+anchorPos], q.needle[:anchorPos])) &&
			(anchorEnd == n || matchASCII(value[cand+anchorEnd:cand+n], q.needle[anchorEnd:])) {
			return true
		}
		pos = cand + 1
	}
	if !sawAnchor {
		return false
	}
	return mayShrink(q, value) && strings.Contains(strings.ToLower(string(value)), q.needle)
}

func indexASCII[T string | []byte](q *Query, value T) int {
	n := len(q.needle)
	if n == 0 {
		return 0
	}
	if len(value) < n {
		return -1
	}
	limit := len(value) - n
	pos := 0
	anchorPos := q.anchorPos
	lo, hi := q.anchorLower, q.anchorUpper
	sawAnchor := false
	if lo == hi {
		for pos <= limit {
			idx := indexByte(value[pos+anchorPos:limit+anchorPos+1], lo)
			if idx < 0 {
				break
			}
			sawAnchor = true
			cand := pos + idx
			if n == 1 || ((q.checkPos < 0 || value[cand+q.checkPos] == q.checkLower || value[cand+q.checkPos] == q.checkUpper) && matchASCII(value[cand:cand+n], q.needle)) {
				return cand
			}
			pos = cand + 1
		}
	} else {
		// Keep only the next lowercase candidate (limit+1 if exhausted).
		// An uppercase candidate before it is consumed immediately. Caching
		// that candidate could revisit it when the next gap is empty.
		loNext := -1
		for pos <= limit {
			var cand int
			if limit-pos < 32 && loNext < pos {
				sub := value[pos+anchorPos : limit+anchorPos+1]
				idx := -1
				for i := 0; i < len(sub); i++ {
					if sub[i]|0x20 == lo {
						idx = i
						break
					}
				}
				if idx < 0 {
					break
				}
				cand = pos + idx
			} else {
				if loNext < pos {
					if i := indexByte(value[pos+anchorPos:limit+anchorPos+1], lo); i >= 0 {
						loNext = pos + i
					} else {
						loNext = limit + 1
					}
				}
				cand = loNext
				if pos < loNext {
					if i := indexByte(value[pos+anchorPos:loNext+anchorPos], hi); i >= 0 {
						cand = pos + i
					}
				}
				if cand > limit {
					break
				}
			}
			sawAnchor = true
			if n == 1 || ((q.checkPos < 0 || value[cand+q.checkPos] == q.checkLower || value[cand+q.checkPos] == q.checkUpper) && matchASCII(value[cand:cand+n], q.needle)) {
				return cand
			}
			pos = cand + 1
		}
	}
	if !sawAnchor && lo != 'i' && lo != 'k' {
		return -1
	}
	if mayShrink(q, value) {
		return strings.Index(strings.ToLower(string(value)), q.needle)
	}
	return -1
}

func matchASCII[T string | []byte](s T, lowerNeedle string) bool {
	if len(s) != len(lowerNeedle) {
		return false
	}
	for i := 0; i < len(lowerNeedle); i++ {
		c := s[i]
		n := lowerNeedle[i]
		if c != n {
			if c < 'A' || c > 'Z' || c+('a'-'A') != n {
				return false
			}
		}
	}
	return true
}
