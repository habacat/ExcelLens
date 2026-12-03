package workbook

import (
	"bytes"
	"strings"

	"excellens/internal/formats"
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

// stripFormulaStringLiterals removes double-quoted string constants before
// reference matching so text such as "A1" is not treated as a cell reference.
func stripFormulaStringLiterals(formula string) string {
	var out strings.Builder
	out.Grow(len(formula))
	inString := false
	for i := 0; i < len(formula); i++ {
		c := formula[i]
		if c == '"' {
			if inString && i+1 < len(formula) && formula[i+1] == '"' {
				out.WriteString("  ")
				i++
				continue
			}
			inString = !inString
			out.WriteByte(' ')
			continue
		}
		if inString {
			out.WriteByte(' ')
		} else {
			out.WriteByte(c)
		}
	}
	return out.String()
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

type searchTextQuery struct {
	needle         string
	needleBytes    []byte
	literal        bool
	asciiNeedle    bool
	mixedASCII     bool
	needDotI       bool
	needKelvin     bool
	anchorPos      int
	anchorLower    byte
	anchorUpper    byte
	checkPos       int
	checkLower     byte
	checkUpper     byte
	litAnchor      string
	litAnchorBytes []byte
	litAnchorPos   int
}

// Lowercasing cannot introduce or remove ASCII nonletters or basic Han
// characters. For these common amount, ID and Chinese queries, strings.Contains
// can use the standard library's architecture-dispatched substring search.
// For pure-ASCII case-folded queries (and mixed literal + ASCII-letter queries),
// only U+0130 ('İ' -> 'i') and U+212A ('K' -> 'k') in the entire Unicode
// standard lowercase to ASCII; all other UTF-8 haystacks (including Chinese
// text) can be scanned directly at byte level with zero allocations.
func newSearchTextQuery(lower string) searchTextQuery {
	q := searchTextQuery{
		needle:      lower,
		needleBytes: []byte(lower),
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
	if !q.asciiNeedle {
		if mixedOK && bestEnd > bestStart {
			q.mixedASCII = true
			q.litAnchor = lower[bestStart:bestEnd]
			q.litAnchorBytes = q.needleBytes[bestStart:bestEnd]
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

func (q searchTextQuery) contains(value string) bool {
	if q.literal {
		return strings.Contains(value, q.needle)
	}
	if q.asciiNeedle {
		return q.containsASCIIStr(value)
	}
	if q.mixedASCII {
		return q.containsMixedStr(value)
	}
	return strings.Contains(strings.ToLower(value), q.needle)
}

func (q searchTextQuery) containsBytes(value []byte) bool {
	if q.literal {
		return bytes.Contains(value, q.needleBytes)
	}
	if q.asciiNeedle {
		return q.containsASCIIBytes(value)
	}
	if q.mixedASCII {
		return q.containsMixedBytes(value)
	}
	return strings.Contains(strings.ToLower(string(value)), q.needle)
}

func (q searchTextQuery) containsMixedStr(value string) bool {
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
		idx := strings.Index(value[pos+anchorPos:limit+anchorEnd], anchor)
		if idx < 0 {
			break
		}
		sawAnchor = true
		cand := pos + idx
		if (anchorPos == 0 || matchFoldASCIIStr(value[cand:cand+anchorPos], q.needle[:anchorPos])) &&
			(anchorEnd == n || matchFoldASCIIStr(value[cand+anchorEnd:cand+n], q.needle[anchorEnd:])) {
			return true
		}
		pos = cand + 1
	}
	if !sawAnchor {
		return false
	}
	if q.needDotI && strings.Contains(value, "\xc4\xb0") {
		return strings.Contains(strings.ToLower(value), q.needle)
	}
	if q.needKelvin && strings.Contains(value, "\xe2\x84\xaa") {
		return strings.Contains(strings.ToLower(value), q.needle)
	}
	return false
}

func (q searchTextQuery) containsMixedBytes(value []byte) bool {
	n := len(q.needleBytes)
	if n == 0 {
		return true
	}
	if len(value) < n {
		return false
	}
	limit := len(value) - n
	anchorPos := q.litAnchorPos
	anchor := q.litAnchorBytes
	anchorEnd := anchorPos + len(anchor)
	pos := 0
	sawAnchor := false
	for pos <= limit {
		idx := bytes.Index(value[pos+anchorPos:limit+anchorEnd], anchor)
		if idx < 0 {
			break
		}
		sawAnchor = true
		cand := pos + idx
		if (anchorPos == 0 || matchFoldASCIIBytes(value[cand:cand+anchorPos], q.needleBytes[:anchorPos])) &&
			(anchorEnd == n || matchFoldASCIIBytes(value[cand+anchorEnd:cand+n], q.needleBytes[anchorEnd:])) {
			return true
		}
		pos = cand + 1
	}
	if !sawAnchor {
		return false
	}
	if q.needDotI && bytes.Contains(value, utf8DotI) {
		return strings.Contains(strings.ToLower(string(value)), q.needle)
	}
	if q.needKelvin && bytes.Contains(value, utf8Kelvin) {
		return strings.Contains(strings.ToLower(string(value)), q.needle)
	}
	return false
}

func (q searchTextQuery) containsASCIIStr(value string) bool {
	n := len(q.needle)
	if n == 0 {
		return true
	}
	if len(value) < n {
		return false
	}
	limit := len(value) - n
	pos := 0
	anchorPos := q.anchorPos
	lo, hi := q.anchorLower, q.anchorUpper
	sawAnchor := false
	if lo == hi {
		for pos <= limit {
			idx := strings.IndexByte(value[pos+anchorPos:limit+anchorPos+1], lo)
			if idx < 0 {
				break
			}
			sawAnchor = true
			cand := pos + idx
			if n == 1 || ((q.checkPos < 0 || value[cand+q.checkPos] == q.checkLower || value[cand+q.checkPos] == q.checkUpper) && matchFoldASCIIStr(value[cand:cand+n], q.needle)) {
				return true
			}
			pos = cand + 1
		}
	} else {
		loNext, hiNext := -2, -2
		for pos <= limit {
			var cand int
			if limit-pos < 32 && loNext < pos && hiNext < pos {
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
				if loNext != -1 && loNext < pos {
					if i := strings.IndexByte(value[pos+anchorPos:limit+anchorPos+1], lo); i >= 0 {
						loNext = pos + i
					} else {
						loNext = -1
					}
				}
				if hiNext != -1 && hiNext < pos {
					hiEnd := limit + anchorPos + 1
					if loNext >= 0 && loNext+anchorPos < hiEnd {
						hiEnd = loNext + anchorPos
					}
					if hiEnd > pos+anchorPos {
						if i := strings.IndexByte(value[pos+anchorPos:hiEnd], hi); i >= 0 {
							hiNext = pos + i
						} else if hiEnd == limit+anchorPos+1 {
							hiNext = -1
						} else {
							hiNext = -2
						}
					}
				}
				if loNext >= 0 && (hiNext < 0 || loNext <= hiNext) {
					cand = loNext
				} else if hiNext >= 0 {
					cand = hiNext
				} else {
					break
				}
			}
			sawAnchor = true
			if n == 1 || ((q.checkPos < 0 || value[cand+q.checkPos] == q.checkLower || value[cand+q.checkPos] == q.checkUpper) && matchFoldASCIIStr(value[cand:cand+n], q.needle)) {
				return true
			}
			pos = cand + 1
		}
	}
	if !sawAnchor && lo != 'i' && lo != 'k' {
		return false
	}
	if q.needDotI && strings.Contains(value, "\xc4\xb0") {
		return strings.Contains(strings.ToLower(value), q.needle)
	}
	if q.needKelvin && strings.Contains(value, "\xe2\x84\xaa") {
		return strings.Contains(strings.ToLower(value), q.needle)
	}
	return false
}

func (q searchTextQuery) containsASCIIBytes(value []byte) bool {
	n := len(q.needleBytes)
	if n == 0 {
		return true
	}
	if len(value) < n {
		return false
	}
	limit := len(value) - n
	pos := 0
	anchorPos := q.anchorPos
	lo, hi := q.anchorLower, q.anchorUpper
	sawAnchor := false
	if lo == hi {
		for pos <= limit {
			idx := bytes.IndexByte(value[pos+anchorPos:limit+anchorPos+1], lo)
			if idx < 0 {
				break
			}
			sawAnchor = true
			cand := pos + idx
			if n == 1 || ((q.checkPos < 0 || value[cand+q.checkPos] == q.checkLower || value[cand+q.checkPos] == q.checkUpper) && matchFoldASCIIBytes(value[cand:cand+n], q.needleBytes)) {
				return true
			}
			pos = cand + 1
		}
	} else {
		loNext, hiNext := -2, -2
		for pos <= limit {
			var cand int
			if limit-pos < 32 && loNext < pos && hiNext < pos {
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
				if loNext != -1 && loNext < pos {
					if i := bytes.IndexByte(value[pos+anchorPos:limit+anchorPos+1], lo); i >= 0 {
						loNext = pos + i
					} else {
						loNext = -1
					}
				}
				if hiNext != -1 && hiNext < pos {
					hiEnd := limit + anchorPos + 1
					if loNext >= 0 && loNext+anchorPos < hiEnd {
						hiEnd = loNext + anchorPos
					}
					if hiEnd > pos+anchorPos {
						if i := bytes.IndexByte(value[pos+anchorPos:hiEnd], hi); i >= 0 {
							hiNext = pos + i
						} else if hiEnd == limit+anchorPos+1 {
							hiNext = -1
						} else {
							hiNext = -2
						}
					}
				}
				if loNext >= 0 && (hiNext < 0 || loNext <= hiNext) {
					cand = loNext
				} else if hiNext >= 0 {
					cand = hiNext
				} else {
					break
				}
			}
			sawAnchor = true
			if n == 1 || ((q.checkPos < 0 || value[cand+q.checkPos] == q.checkLower || value[cand+q.checkPos] == q.checkUpper) && matchFoldASCIIBytes(value[cand:cand+n], q.needleBytes)) {
				return true
			}
			pos = cand + 1
		}
	}
	if !sawAnchor && lo != 'i' && lo != 'k' {
		return false
	}
	if q.needDotI && bytes.Contains(value, utf8DotI) {
		return strings.Contains(strings.ToLower(string(value)), q.needle)
	}
	if q.needKelvin && bytes.Contains(value, utf8Kelvin) {
		return strings.Contains(strings.ToLower(string(value)), q.needle)
	}
	return false
}

func matchFoldASCIIStr(s, lowerNeedle string) bool {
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

func matchFoldASCIIBytes(b, lowerNeedle []byte) bool {
	if len(b) != len(lowerNeedle) {
		return false
	}
	for i := 0; i < len(lowerNeedle); i++ {
		c := b[i]
		n := lowerNeedle[i]
		if c != n {
			if c < 'A' || c > 'Z' || c+('a'-'A') != n {
				return false
			}
		}
	}
	return true
}

func (q searchTextQuery) matchesCell(c CellData) bool {
	return q.contains(c.Raw) || (c.Display != c.Raw && q.contains(c.Display))
}

func containsFold(value, lowerNeedle string) bool {
	if lowerNeedle == "" {
		return true
	}
	return newSearchTextQuery(lowerNeedle).contains(value)
}

// parseStrictCellRefColBytes validates a canonical A1-style OOXML cell
// reference (1-3 ASCII letters + positive row digits <= maxExternalRows,
// column <= formats.ExcelColumns) without heap allocations. Returns 0 for
// invalid or non-canonical refs (e.g. "A0", "Afoo", "A1foo", "$A$1") so
// callers fall back to strict XML / ParseCellRef validation.
func parseStrictCellRefColBytes(ref []byte) int {
	n := len(ref)
	if n < 2 {
		return 0
	}
	i := 0
	col := 0
	for i < n && i < 3 {
		c := ref[i]
		if c >= 'A' && c <= 'Z' {
			col = col*26 + int(c-'A'+1)
			i++
		} else if c >= 'a' && c <= 'z' {
			col = col*26 + int(c-'a'+1)
			i++
		} else {
			break
		}
	}
	if i == 0 || i == n || col > formats.ExcelColumns {
		return 0
	}
	row := 0
	for ; i < n; i++ {
		c := ref[i]
		if c < '0' || c > '9' {
			return 0
		}
		row = row*10 + int(c-'0')
		if row > maxExternalRows {
			return 0
		}
	}
	if row <= 0 {
		return 0
	}
	return col
}

// resolveRowStyle decodes <row s="N"> matching readRowFromFile (bounded by numStyles).
func resolveRowStyle(styleAttr []byte, numStyles int) int {
	if len(styleAttr) == 0 || numStyles <= 0 {
		return 0
	}
	if n, ok := parseNonNegativeIntBytes(styleAttr); ok {
		if n < numStyles {
			return n
		}
		return 0
	}
	if bytes.IndexByte(styleAttr, '&') >= 0 {
		if n, err := parseNonNegativeInt(xmlUnescape(styleAttr)); err == nil && n < numStyles {
			return n
		}
	}
	return 0
}

// resolveCellStyle decodes <c s="..."> matching readRowFromFile + xmlCell.UnmarshalXML:
// when s attribute is absent (styleRaw == nil), inherit rowStyle; when s="" is
// explicitly present (styleRaw != nil && len == 0), StyleDefined is true so style is 0.
func resolveCellStyle(styleRaw []byte, rowStyle int) int {
	if styleRaw == nil {
		return rowStyle
	}
	if len(styleRaw) == 0 {
		return 0
	}
	if n, ok := parseNonNegativeIntBytes(styleRaw); ok {
		return n
	}
	if bytes.IndexByte(styleRaw, '&') >= 0 {
		return parseBoundedAttrInt(xmlUnescape(styleRaw))
	}
	return parseBoundedAttrInt(string(styleRaw))
}
