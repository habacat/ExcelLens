package workbook

import (
	"bytes"
	"encoding/binary"
	"math/bits"
	"os"
	"strconv"
	"strings"

	"excellens/internal/formats"
	"excellens/internal/styles"
)

type xlsxSearchPlan struct {
	w                    *Workbook
	idx                  *SheetIndex
	sheetName            string
	mode                 string
	matcher              searchMatcher
	styleTable           styles.Table
	sharedMatch          []bool
	sharedPrecomputed    bool
	matchedSSTCount      int
	singleMatchedSST     int
	singleSSTDigits      []byte
	canMatchFormattedNum bool
	canMatchZero         bool
	canMatchTrue         bool
	canMatchFalse        bool
	canMatchInvalidSST   bool
	canFastRejectRow     bool
	anchorMatches        map[string]bool
}

func newXLSXSearchPlan(w *Workbook, idx *SheetIndex, sheetName, mode string, matcher searchMatcher, remaining int) xlsxSearchPlan {
	p := xlsxSearchPlan{
		w:                w,
		idx:              idx,
		sheetName:        sheetName,
		mode:             mode,
		matcher:          matcher,
		styleTable:       styles.Table{Styles: w.Styles, NumFmts: w.NumFmts},
		singleMatchedSST: -1,
	}
	if mode == "value" {
		p.canMatchZero = matcher.query.contains("0")
		p.canMatchTrue = matcher.query.contains("TRUE")
		p.canMatchFalse = matcher.query.contains("FALSE")
		p.canMatchInvalidSST = matcher.query.contains("[共享字符串索引无效]")
		hasNonASCII := false
		for i := 0; i < len(matcher.query.needle); i++ {
			if matcher.query.needle[i] >= 0x80 {
				hasNonASCII = true
				break
			}
		}
		if hasNonASCII {
			p.canMatchFormattedNum = p.styleTable.NumericFormatCanMatchNonASCII() &&
				p.styleTable.NumericFormatCanMatchAnyASCII(matcher.query.needle)
		} else {
			p.canMatchFormattedNum = p.styleTable.NumericFormatCanMatchAnyASCII(matcher.query.needle)
		}
		if len(w.Shared) == 0 {
			p.sharedPrecomputed = true
		} else if len(w.Shared) <= 8192 || int64(remaining)*16 >= int64(len(w.Shared)) {
			p.sharedMatch = make([]bool, len(w.Shared))
			for si, s := range w.Shared {
				if matcher.query.contains(s) {
					p.sharedMatch[si] = true
					p.matchedSSTCount++
					p.singleMatchedSST = si
				}
			}
			p.sharedPrecomputed = true
			if p.matchedSSTCount == 1 {
				p.singleSSTDigits = []byte(strconv.Itoa(p.singleMatchedSST))
			}
		}
		p.canFastRejectRow = (matcher.query.literal || matcher.query.asciiNeedle || matcher.query.mixedASCII) &&
			!p.canMatchFormattedNum &&
			!p.canMatchTrue && !p.canMatchFalse &&
			!p.canMatchInvalidSST &&
			p.sharedPrecomputed &&
			p.matchedSSTCount <= 1 &&
			strings.IndexByte(matcher.query.needle, '\n') < 0 &&
			strings.IndexByte(matcher.query.needle, '\r') < 0
	} else if mode == "formula" && !matcher.relativeDependent {
		p.anchorMatches = make(map[string]bool, len(idx.SharedAnchors))
		for key, anchor := range idx.SharedAnchors {
			p.anchorMatches[key] = matcher.query.contains(anchor.Formula)
		}
	}
	return p
}

// hasXMLBang checks for "<!" (comments / CDATA) by scanning for the rare '!'
// byte instead of the ubiquitous '<' byte.
func hasXMLBang(b []byte) bool {
	for p := 0; p < len(b); {
		i := bytes.IndexByte(b[p:], '!')
		if i < 0 {
			return false
		}
		pos := p + i
		if pos > 0 && b[pos-1] == '<' {
			return true
		}
		p = pos + 1
	}
	return false
}

// hasXMLPI checks for "<?" (processing instructions) by scanning for the rare
// '?' byte instead of the ubiquitous '<' byte.
func hasXMLPI(b []byte) bool {
	for p := 0; p < len(b); {
		i := bytes.IndexByte(b[p:], '?')
		if i < 0 {
			return false
		}
		pos := p + i
		if pos > 0 && b[pos-1] == '<' {
			return true
		}
		p = pos + 1
	}
	return false
}

// hasColonRT checks for ":r" or ":t" (prefixed rich-text / phonetic / text tags)
// by scanning for the rare ':' byte.
func hasColonRT(b []byte) bool {
	for p := 0; p < len(b); {
		i := bytes.IndexByte(b[p:], ':')
		if i < 0 {
			return false
		}
		pos := p + i
		if pos+1 < len(b) && (b[pos+1] == 'r' || b[pos+1] == 't') {
			return true
		}
		p = pos + 1
	}
	return false
}

// hasIsTagFast checks for "<is" by scanning for the rare 'i' byte (zero hits
// on standard SST worksheets).
func hasIsTagFast(b []byte) bool {
	for p := 0; p < len(b); {
		i := bytes.IndexByte(b[p:], 'i')
		if i < 0 {
			return false
		}
		pos := p + i
		if pos > 0 && pos+1 < len(b) && b[pos-1] == '<' && b[pos+1] == 's' {
			return true
		}
		p = pos + 1
	}
	return false
}

// hasSplitInlineText reports whether a complete row/span b may split inline
// text across multiple <t> elements or rich-text <r> runs. Short-circuits
// immediately when b contains no "<is" element.
func hasSplitInlineText(b []byte, isFinal bool) bool {
	if !hasIsTagFast(b) {
		return false
	}
	return hasSplitInlineTextScan(b, isFinal)
}

// hasSplitInlineTextScan scans a tile (whose enclosing span is already known
// to contain "<is") for any "</t" not immediately followed by "></is>".
// Uses branchless 32-byte unrolled 64-bit SWAR on "/t" to avoid false hits on
// </c>, </v>, </is>, </row> and eliminate per-cell bytes.Index call overhead.
func hasSplitInlineTextScan(b []byte, isFinal bool) bool {
	if len(b) < 3 {
		return false
	}
	const (
		loBits               = 0x0101010101010101
		hiBits               = 0x8080808080808080
		slashMask            = uint64('/') * loBits
		tMask                = uint64('t') * loBits
		slashTCloseIsCloseLE = uint64(0x3e73692f3c3e742f) // "/t></is>" in little-endian
	)
	checkAt := func(pos int) bool {
		if pos == 0 || b[pos-1] != '<' {
			return false
		}
		if pos+8 > len(b) {
			return isFinal
		}
		return binary.LittleEndian.Uint64(b[pos:pos+8]) != slashTCloseIsCloseLE
	}
	i := 1
	for ; i+33 <= len(b); i += 32 {
		s := b[i : i+33]
		v0 := binary.LittleEndian.Uint64(s[0:8]) ^ slashMask
		v1 := binary.LittleEndian.Uint64(s[1:9]) ^ tMask
		b0 := ((v0 - loBits) &^ v0) & ((v1 - loBits) &^ v1) & hiBits

		v0 = binary.LittleEndian.Uint64(s[8:16]) ^ slashMask
		v1 = binary.LittleEndian.Uint64(s[9:17]) ^ tMask
		b1 := ((v0 - loBits) &^ v0) & ((v1 - loBits) &^ v1) & hiBits

		v0 = binary.LittleEndian.Uint64(s[16:24]) ^ slashMask
		v1 = binary.LittleEndian.Uint64(s[17:25]) ^ tMask
		b2 := ((v0 - loBits) &^ v0) & ((v1 - loBits) &^ v1) & hiBits

		v0 = binary.LittleEndian.Uint64(s[24:32]) ^ slashMask
		v1 = binary.LittleEndian.Uint64(s[25:33]) ^ tMask
		b3 := ((v0 - loBits) &^ v0) & ((v1 - loBits) &^ v1) & hiBits

		if (b0 | b1 | b2 | b3) != 0 {
			for b0 != 0 {
				if checkAt(i + (bits.TrailingZeros64(b0) >> 3)) {
					return true
				}
				b0 &= b0 - 1
			}
			for b1 != 0 {
				if checkAt(i + 8 + (bits.TrailingZeros64(b1) >> 3)) {
					return true
				}
				b1 &= b1 - 1
			}
			for b2 != 0 {
				if checkAt(i + 16 + (bits.TrailingZeros64(b2) >> 3)) {
					return true
				}
				b2 &= b2 - 1
			}
			for b3 != 0 {
				if checkAt(i + 24 + (bits.TrailingZeros64(b3) >> 3)) {
					return true
				}
				b3 &= b3 - 1
			}
		}
	}
	for ; i+1 < len(b); i++ {
		if b[i] == '/' && b[i+1] == 't' && checkAt(i) {
			return true
		}
	}
	return false
}

// hasSSTIndexBytes reports whether b contains ">0*<digits><" (matching both
// <v>N</v> and leading-zero <v>00N</v> while rejecting unrelated numbers like
// <v>45041</v> and cell refs like r="A41"). Uses branchless 32-byte unrolled
// 64-bit SWAR on the trailing "<d_{n-2}><d_{n-1}><" (or "<d_0><") signature
// to avoid bytes.Index Cutover degradation and branch mispredictions.
func hasSSTIndexBytes(b, digits []byte) bool {
	n := len(digits)
	if n == 0 || len(b) < n+2 {
		return false
	}
	const (
		loBits = 0x0101010101010101
		hiBits = 0x8080808080808080
		ltMask = uint64('<') * loBits
	)
	checkAt := func(ltPos int) bool {
		start := ltPos - n
		if start < 1 || ltPos >= len(b) || b[ltPos] != '<' {
			return false
		}
		if !bytes.Equal(b[start:ltPos], digits) {
			return false
		}
		k := start - 1
		for k >= 0 && b[k] == '0' {
			k--
		}
		return k >= 0 && b[k] == '>'
	}
	if n >= 2 {
		m0 := uint64(digits[n-2]) * loBits
		m1 := uint64(digits[n-1]) * loBits
		i := n - 1 // position of digits[n-2] when start == 1
		for ; i+34 <= len(b); i += 32 {
			s := b[i : i+34]
			v0 := binary.LittleEndian.Uint64(s[0:8]) ^ m0
			v1 := binary.LittleEndian.Uint64(s[1:9]) ^ m1
			v2 := binary.LittleEndian.Uint64(s[2:10]) ^ ltMask
			b0 := ((v0 - loBits) &^ v0) & ((v1 - loBits) &^ v1) & ((v2 - loBits) &^ v2) & hiBits

			v0 = binary.LittleEndian.Uint64(s[8:16]) ^ m0
			v1 = binary.LittleEndian.Uint64(s[9:17]) ^ m1
			v2 = binary.LittleEndian.Uint64(s[10:18]) ^ ltMask
			b1 := ((v0 - loBits) &^ v0) & ((v1 - loBits) &^ v1) & ((v2 - loBits) &^ v2) & hiBits

			v0 = binary.LittleEndian.Uint64(s[16:24]) ^ m0
			v1 = binary.LittleEndian.Uint64(s[17:25]) ^ m1
			v2 = binary.LittleEndian.Uint64(s[18:26]) ^ ltMask
			b2 := ((v0 - loBits) &^ v0) & ((v1 - loBits) &^ v1) & ((v2 - loBits) &^ v2) & hiBits

			v0 = binary.LittleEndian.Uint64(s[24:32]) ^ m0
			v1 = binary.LittleEndian.Uint64(s[25:33]) ^ m1
			v2 = binary.LittleEndian.Uint64(s[26:34]) ^ ltMask
			b3 := ((v0 - loBits) &^ v0) & ((v1 - loBits) &^ v1) & ((v2 - loBits) &^ v2) & hiBits

			if (b0 | b1 | b2 | b3) != 0 {
				for b0 != 0 {
					lane := bits.TrailingZeros64(b0) >> 3
					if checkAt(i + lane + 2) {
						return true
					}
					b0 &= b0 - 1
				}
				for b1 != 0 {
					lane := bits.TrailingZeros64(b1) >> 3
					if checkAt(i + 8 + lane + 2) {
						return true
					}
					b1 &= b1 - 1
				}
				for b2 != 0 {
					lane := bits.TrailingZeros64(b2) >> 3
					if checkAt(i + 16 + lane + 2) {
						return true
					}
					b2 &= b2 - 1
				}
				for b3 != 0 {
					lane := bits.TrailingZeros64(b3) >> 3
					if checkAt(i + 24 + lane + 2) {
						return true
					}
					b3 &= b3 - 1
				}
			}
		}
		d0, d1 := digits[n-2], digits[n-1]
		for ; i+2 < len(b); i++ {
			if b[i] == d0 && b[i+1] == d1 && b[i+2] == '<' && checkAt(i+2) {
				return true
			}
		}
		return false
	}
	// Single-digit SST index (0..9): branchless 32-byte SWAR on "<d0><".
	d0 := digits[0]
	m0 := uint64(d0) * loBits
	i := 1
	for ; i+33 <= len(b); i += 32 {
		s := b[i : i+33]
		v0 := binary.LittleEndian.Uint64(s[0:8]) ^ m0
		v1 := binary.LittleEndian.Uint64(s[1:9]) ^ ltMask
		b0 := ((v0 - loBits) &^ v0) & ((v1 - loBits) &^ v1) & hiBits

		v0 = binary.LittleEndian.Uint64(s[8:16]) ^ m0
		v1 = binary.LittleEndian.Uint64(s[9:17]) ^ ltMask
		b1 := ((v0 - loBits) &^ v0) & ((v1 - loBits) &^ v1) & hiBits

		v0 = binary.LittleEndian.Uint64(s[16:24]) ^ m0
		v1 = binary.LittleEndian.Uint64(s[17:25]) ^ ltMask
		b2 := ((v0 - loBits) &^ v0) & ((v1 - loBits) &^ v1) & hiBits

		v0 = binary.LittleEndian.Uint64(s[24:32]) ^ m0
		v1 = binary.LittleEndian.Uint64(s[25:33]) ^ ltMask
		b3 := ((v0 - loBits) &^ v0) & ((v1 - loBits) &^ v1) & hiBits

		if (b0 | b1 | b2 | b3) != 0 {
			for b0 != 0 {
				lane := bits.TrailingZeros64(b0) >> 3
				if checkAt(i + lane + 1) {
					return true
				}
				b0 &= b0 - 1
			}
			for b1 != 0 {
				lane := bits.TrailingZeros64(b1) >> 3
				if checkAt(i + 8 + lane + 1) {
					return true
				}
				b1 &= b1 - 1
			}
			for b2 != 0 {
				lane := bits.TrailingZeros64(b2) >> 3
				if checkAt(i + 16 + lane + 1) {
					return true
				}
				b2 &= b2 - 1
			}
			for b3 != 0 {
				lane := bits.TrailingZeros64(b3) >> 3
				if checkAt(i + 24 + lane + 1) {
					return true
				}
				b3 &= b3 - 1
			}
		}
	}
	for ; i+1 < len(b); i++ {
		if b[i] == d0 && b[i+1] == '<' && checkAt(i+1) {
			return true
		}
	}
	return false
}

// hasSSTTypeAttr reports whether b contains `"s"` or `'s'` using branchless
// 32-byte unrolled 64-bit SWAR on (`"`|`'`) + `'s'`. Both `"` (0x22) and `'`
// (0x27) satisfy `(c|0x05)^0x27 == 0`, allowing a 2-load SWAR check that avoids
// bytes.Contains(`"s"`) stalling on every attribute quote in inlineStr sheets.
func hasSSTTypeAttr(b []byte) bool {
	if len(b) < 3 {
		return false
	}
	const (
		loBits = 0x0101010101010101
		hiBits = 0x8080808080808080
		mask05 = uint64(0x05) * loBits
		mask27 = uint64(0x27) * loBits
		sMask  = uint64('s') * loBits
	)
	checkAt := func(pos int) bool {
		q := b[pos]
		return (q == '"' || q == '\'') && b[pos+1] == 's' && b[pos+2] == q
	}
	i := 0
	for ; i+34 <= len(b); i += 32 {
		s := b[i : i+34]
		v0 := (binary.LittleEndian.Uint64(s[0:8]) | mask05) ^ mask27
		v1 := binary.LittleEndian.Uint64(s[1:9]) ^ sMask
		b0 := ((v0 - loBits) &^ v0) & ((v1 - loBits) &^ v1) & hiBits

		v0 = (binary.LittleEndian.Uint64(s[8:16]) | mask05) ^ mask27
		v1 = binary.LittleEndian.Uint64(s[9:17]) ^ sMask
		b1 := ((v0 - loBits) &^ v0) & ((v1 - loBits) &^ v1) & hiBits

		v0 = (binary.LittleEndian.Uint64(s[16:24]) | mask05) ^ mask27
		v1 = binary.LittleEndian.Uint64(s[17:25]) ^ sMask
		b2 := ((v0 - loBits) &^ v0) & ((v1 - loBits) &^ v1) & hiBits

		v0 = (binary.LittleEndian.Uint64(s[24:32]) | mask05) ^ mask27
		v1 = binary.LittleEndian.Uint64(s[25:33]) ^ sMask
		b3 := ((v0 - loBits) &^ v0) & ((v1 - loBits) &^ v1) & hiBits

		if (b0 | b1 | b2 | b3) != 0 {
			for b0 != 0 {
				if checkAt(i + (bits.TrailingZeros64(b0) >> 3)) {
					return true
				}
				b0 &= b0 - 1
			}
			for b1 != 0 {
				if checkAt(i + 8 + (bits.TrailingZeros64(b1) >> 3)) {
					return true
				}
				b1 &= b1 - 1
			}
			for b2 != 0 {
				if checkAt(i + 16 + (bits.TrailingZeros64(b2) >> 3)) {
					return true
				}
				b2 &= b2 - 1
			}
			for b3 != 0 {
				if checkAt(i + 24 + (bits.TrailingZeros64(b3) >> 3)) {
					return true
				}
				b3 &= b3 - 1
			}
		}
	}
	for ; i+2 < len(b); i++ {
		if checkAt(i) {
			return true
		}
	}
	return false
}

func (p *xlsxSearchPlan) rowInnerMayMatch(rowInner []byte) bool {
	if p.matchedSSTCount == 1 && hasSSTTypeAttr(rowInner) && hasSSTIndexBytes(rowInner, p.singleSSTDigits) {
		return true
	}
	if p.matcher.query.containsBytes(rowInner) {
		return true
	}
	if bytes.IndexByte(rowInner, '&') >= 0 ||
		hasXMLBang(rowInner) ||
		hasXMLPI(rowInner) ||
		hasColonRT(rowInner) {
		return true
	}
	if hasSplitInlineText(rowInner, true) {
		return true
	}
	return false
}

func (p *xlsxSearchPlan) blockTileMayMatch(tile []byte, isFinal, hasIs bool) bool {
	if p.matcher.query.containsBytes(tile) {
		return true
	}
	if bytes.IndexByte(tile, '&') >= 0 ||
		hasXMLBang(tile) ||
		hasXMLPI(tile) ||
		hasColonRT(tile) {
		return true
	}
	// The opening <is> may be in an earlier tile of the same long cell, so
	// check whenever the enclosing complete-row span contains "<is".
	if hasIs && hasSplitInlineTextScan(tile, isFinal) {
		return true
	}
	return false
}

// blockMayMatch performs a sound SIMD scan over a contiguous span of indexed
// worksheet rows using 64 KiB L2-resident overlapping tiles so all passes hit
// private L2 cache instead of re-streaming from DRAM. Returning false proves
// no row in span can match.
func (p *xlsxSearchPlan) blockMayMatch(span []byte) bool {
	const tileSize = 64 << 10
	hasIs := hasIsTagFast(span)
	if len(span) <= tileSize {
		if p.matchedSSTCount == 1 && hasSSTTypeAttr(span) && hasSSTIndexBytes(span, p.singleSSTDigits) {
			return true
		}
		return p.blockTileMayMatch(span, true, hasIs)
	}
	maxMatchBytes := len(p.matcher.query.needleBytes)
	for _, b := range p.matcher.query.needleBytes {
		switch b {
		case 'i', 'I':
			maxMatchBytes++ // U+0130 ('İ') is 2 UTF-8 bytes
		case 'k', 'K':
			maxMatchBytes += 2 // U+212A ('K') is 3 UTF-8 bytes
		}
	}
	overlap := max(64, maxMatchBytes+16)
	if overlap >= tileSize/2 {
		if p.matchedSSTCount == 1 && hasSSTTypeAttr(span) && hasSSTIndexBytes(span, p.singleSSTDigits) {
			return true
		}
		return p.blockTileMayMatch(span, true, hasIs)
	}
	step := tileSize - overlap
	checkSST := p.matchedSSTCount == 1
	for off := 0; off < len(span); off += step {
		hi := min(off+tileSize, len(span))
		isFinal := hi == len(span)
		tile := span[off:hi]
		if checkSST && hasSSTTypeAttr(tile) {
			// Checked once across the full span so arbitrarily many leading zeroes
			// cannot be split by a tile boundary.
			if hasSSTIndexBytes(span, p.singleSSTDigits) {
				return true
			}
			checkSST = false
		}
		if p.blockTileMayMatch(tile, isFinal, hasIs) {
			return true
		}
		if isFinal {
			break
		}
	}
	return false
}

func isDecimalZeroBytes(b []byte) bool {
	n := len(b)
	if n == 0 {
		return false
	}
	c0 := b[0]
	if c0 >= '1' && c0 <= '9' {
		return false
	}
	if (c0 == '-' || c0 == '+') && n > 1 && b[1] >= '1' && b[1] <= '9' {
		return false
	}
	if n == 1 {
		return c0 == '0'
	}
	return styles.IsDecimalZero(string(b))
}

// scanXLSXRow scans a single OOXML row and appends any matches to hitsOut.
// If any unusual OOXML construct (CDATA, comments, rPh, extLst, AlternateContent,
// prefixed tags) is encountered, it discards partial hits from this row and
// falls back cleanly to the structural XML decoder.
func (p *xlsxSearchPlan) scanXLSXRow(
	file *os.File,
	rowIdx int,
	rowOff RowOffset,
	row []byte,
	referenceGroups map[string]sharedRefCandidates,
	hitsOut *[]SearchResult,
) error {
	*hitsOut = (*hitsOut)[:0]
	rowInner := row
	hasHeader := false
	rowStyle := 0
	if len(row) >= 5 && row[0] == '<' && row[1] == 'r' && row[2] == 'o' && row[3] == 'w' &&
		(isXMLSpace(row[4]) || row[4] == '>' || row[4] == '/') {
		if headerEnd := fastTagEnd(row, 0); headerEnd >= 0 {
			hasHeader = true
			headerTag := row[:headerEnd+1]
			if isSelfClosingTag(headerTag) {
				if headerEnd+1 >= len(row) || bytes.IndexByte(row[headerEnd+1:], '<') < 0 {
					return nil
				}
				hasHeader = false
			} else {
				_, rowStyleAttr := parseRowHeaderAttrs(headerTag)
				rowStyle = resolveRowStyle(rowStyleAttr, len(p.w.Styles))
				rowInner = row[headerEnd+1:]
			}
		}
	}

	if p.mode == "value" {
		if p.canFastRejectRow && hasHeader && !p.rowInnerMayMatch(rowInner) {
			return nil
		}
	} else {
		if !bytes.Contains(rowInner, fastFTag) && !bytes.Contains(rowInner, fastColonFTag) && !bytes.Contains(rowInner, fastBangTag) && !hasXMLPI(rowInner) {
			return nil
		}
	}

	fallback := func() error {
		*hitsOut = (*hitsOut)[:0]
		parsed, parseErr := p.w.readRowFromFile(file, p.idx, rowIdx, 1, formats.ExcelColumns)
		if parseErr != nil {
			return parseErr
		}
		for _, cell := range parsed.Cells {
			matched := false
			if p.mode == "value" {
				matched = p.matcher.query.matchesCell(cell)
			} else if cell.HasFormula && cell.Formula != "" {
				matched = p.matcher.matchFormula(strings.TrimPrefix(cell.Formula, "="))
			}
			if !matched {
				continue
			}
			hit := SearchResult{Sheet: p.sheetName, Ref: cell.Ref, Row: rowOff.Number, Col: cell.Col, Value: cell.Display}
			if p.mode != "value" {
				hit.Formula = cell.Formula
			}
			*hitsOut = append(*hitsOut, hit)
		}
		return nil
	}

	if !hasHeader {
		return fallback()
	}

	*hitsOut = (*hitsOut)[:0]
	pos := 0
	lastColumn := 0

	for pos < len(rowInner) {
		rel := bytes.IndexByte(rowInner[pos:], '<')
		if rel < 0 {
			break
		}
		pos += rel
		if pos+1 >= len(rowInner) {
			return fallback()
		}
		nextByte := rowInner[pos+1]
		if nextByte == '/' {
			if bytes.HasPrefix(rowInner[pos:], fastRowCloseTag) {
				pos += len(fastRowCloseTag)
				if pos < len(rowInner) && bytes.IndexByte(rowInner[pos:], '<') >= 0 {
					return fallback()
				}
				return nil
			}
			return fallback()
		}
		if nextByte != 'c' || pos+2 >= len(rowInner) ||
			(!isXMLSpace(rowInner[pos+2]) && rowInner[pos+2] != '>' && rowInner[pos+2] != '/') {
			return fallback()
		}
		end, refRaw, typ, styleRaw := readCellStart(rowInner, pos)
		if end < 0 {
			return fallback()
		}
		tag := rowInner[pos : end+1]

		var col int
		if len(refRaw) == 0 {
			lastColumn++
			if lastColumn > formats.ExcelColumns {
				return fallback()
			}
			col = lastColumn
		} else {
			col = parseStrictCellRefColBytes(refRaw)
			if col == 0 {
				return fallback()
			}
			lastColumn = col
		}

		bodyStart := end + 1
		if isSelfClosingTag(tag) {
			pos = bodyStart
			if p.mode == "value" && p.canMatchInvalidSST && len(typ) == 1 && typ[0] == 's' {
				var ref string
				if len(refRaw) > 0 {
					ref = string(refRaw)
				} else {
					ref = ColumnName(col) + strconv.Itoa(rowOff.Number)
				}
				*hitsOut = append(*hitsOut, SearchResult{
					Sheet: p.sheetName, Ref: ref, Row: rowOff.Number, Col: col, Value: "[共享字符串索引无效]",
				})
			}
			continue
		}

		// Ultra-fast direct path for <c ...><v>...</v></c>.
		if !bytes.Equal(typ, fastInlineStrBytes) && bodyStart+11 <= len(rowInner) && rowInner[bodyStart] == '<' && rowInner[bodyStart+1] == 'v' && rowInner[bodyStart+2] == '>' {
			valStart := bodyStart + 3
			lt := bytes.IndexByte(rowInner[valStart:], '<')
			if lt >= 0 && valStart+lt+len(fastVCloseCClose) <= len(rowInner) &&
				bytes.Equal(rowInner[valStart+lt:valStart+lt+len(fastVCloseCClose)], fastVCloseCClose) {
				rawBytes := rowInner[valStart : valStart+lt]
				pos = valStart + lt + len(fastVCloseCClose)
				if p.mode != "value" {
					// No <f> element inside <c><v>...</v></c>.
					continue
				}
				if matched, display, ok := p.matchValueBytes(typ, styleRaw, rowStyle, rawBytes); ok && matched {
					var ref string
					if len(refRaw) > 0 {
						ref = string(refRaw)
					} else {
						ref = ColumnName(col) + strconv.Itoa(rowOff.Number)
					}
					*hitsOut = append(*hitsOut, SearchResult{
						Sheet: p.sheetName, Ref: ref, Row: rowOff.Number, Col: col, Value: display,
					})
				}
				continue
			}
		}

		closing := bytes.Index(rowInner[bodyStart:], fastCCloseTag)
		if closing < 0 {
			return fallback()
		}
		body := rowInner[bodyStart : bodyStart+closing]
		if hasUnsafeXMLTag(body) {
			return fallback()
		}
		pos = bodyStart + closing + len(fastCCloseTag)

		if p.mode == "value" {
			matched, display, hasVal := p.matchCellBodyValue(typ, styleRaw, rowStyle, body)
			if !hasVal || !matched {
				continue
			}
			var ref string
			if len(refRaw) > 0 {
				ref = string(refRaw)
			} else {
				ref = ColumnName(col) + strconv.Itoa(rowOff.Number)
			}
			*hitsOut = append(*hitsOut, SearchResult{
				Sheet: p.sheetName, Ref: ref, Row: rowOff.Number, Col: col, Value: display,
			})
			continue
		}

		formulaTag, formulaBytes, found := fastElementBytes(body, fastFTag, fastFCloseTag)
		if !found {
			continue
		}
		var ref string
		if len(refRaw) > 0 {
			ref = string(refRaw)
		} else {
			ref = ColumnName(col) + strconv.Itoa(rowOff.Number)
		}
		fType, _, fSI := parseFormulaAttrs(formulaTag)
		isShared := bytes.Equal(fType, fastSharedVal) || (bytes.IndexByte(fType, '&') >= 0 && xmlUnescape(fType) == "shared")
		var formula, hitFormula string
		if len(formulaBytes) > 0 {
			fText := strings.TrimSpace(xmlUnescape(formulaBytes))
			if fText != "" {
				formula = fText
				hitFormula = "=" + fText
			}
		}
		if hitFormula == "" && isShared {
			si := xmlUnescape(fSI)
			if anchor, ok := p.idx.SharedAnchors[si]; ok {
				if p.anchorMatches != nil && !p.anchorMatches[si] {
					continue
				}
				if p.mode == "reference" {
					candidates, ok := referenceGroups[si]
					if !ok {
						candidates = newSharedRefCandidates(anchor)
						referenceGroups[si] = candidates
					}
					if !candidates.potentiallyReferences(ref, p.matcher.targetCol, p.matcher.targetRow) {
						continue
					}
				}
				formula = translateSharedFormula(anchor.Formula, anchor.Ref, ref)
				hitFormula = "=" + formula
			} else {
				hitFormula = "[共享公式组 si=" + si + "：未找到主公式]"
				formula = hitFormula
			}
		}
		if hitFormula == "" {
			continue
		}
		if p.matcher.matchFormula(formula) {
			style := resolveCellStyle(styleRaw, rowStyle)
			display, _ := p.w.fastCellValueType(typ, style, body)
			*hitsOut = append(*hitsOut, SearchResult{
				Sheet: p.sheetName, Ref: ref, Row: rowOff.Number, Col: col, Formula: hitFormula, Value: display,
			})
		}
	}
	return nil
}

// matchValueBytes checks whether a <v>...</v> payload matches in value mode
// without heap allocations on non-matching cells, returning the formatted
// display string only when matched is true.
func (p *xlsxSearchPlan) matchValueBytes(typ, styleRaw []byte, rowStyle int, rawBytes []byte) (matched bool, display string, hasVal bool) {
	if len(typ) == 1 {
		switch typ[0] {
		case 's':
			n, ok := parseNonNegativeIntBytes(rawBytes)
			if !ok {
				if v, err := parseNonNegativeInt(xmlUnescape(rawBytes)); err == nil {
					n, ok = v, true
				}
			}
			if !ok || n >= len(p.w.Shared) {
				if p.canMatchInvalidSST {
					return true, "[共享字符串索引无效]", true
				}
				return false, "", true
			}
			if p.sharedMatch != nil {
				if p.sharedMatch[n] {
					return true, p.w.Shared[n], true
				}
				return false, "", true
			}
			s := p.w.Shared[n]
			if p.matcher.query.contains(s) {
				return true, s, true
			}
			return false, "", true
		case 'b':
			if len(rawBytes) == 1 {
				if rawBytes[0] == '1' {
					if p.canMatchTrue {
						return true, "TRUE", true
					}
					return false, "", true
				}
				if rawBytes[0] == '0' {
					if p.canMatchFalse {
						return true, "FALSE", true
					}
					return false, "", true
				}
			}
			v := xmlUnescape(rawBytes)
			switch v {
			case "1":
				v = "TRUE"
			case "0":
				v = "FALSE"
			}
			if p.matcher.query.contains(v) {
				return true, v, true
			}
			return false, "", true
		case 'n':
			return p.matchNumericValueBytes(styleRaw, rowStyle, rawBytes)
		}
	} else if len(typ) == 0 {
		return p.matchNumericValueBytes(styleRaw, rowStyle, rawBytes)
	}
	if bytes.IndexByte(rawBytes, '&') < 0 && bytes.IndexByte(rawBytes, '\r') < 0 {
		if p.matcher.query.containsBytes(rawBytes) {
			return true, string(rawBytes), true
		}
		return false, "", true
	}
	v := xmlUnescape(rawBytes)
	if p.matcher.query.contains(v) {
		return true, v, true
	}
	return false, "", true
}

func (p *xlsxSearchPlan) matchNumericValueBytes(styleRaw []byte, rowStyle int, rawBytes []byte) (matched bool, display string, hasVal bool) {
	noEscape := bytes.IndexByte(rawBytes, '&') < 0 && bytes.IndexByte(rawBytes, '\r') < 0
	var rawStr string
	var rawMatched bool
	if noEscape {
		rawMatched = p.matcher.query.containsBytes(rawBytes)
	} else {
		rawStr = xmlUnescape(rawBytes)
		rawMatched = p.matcher.query.contains(rawStr)
	}
	if rawMatched {
		if rawStr == "" {
			rawStr = string(rawBytes)
		}
		style := resolveCellStyle(styleRaw, rowStyle)
		return true, p.styleTable.FormatNumeric(rawStr, style, p.w.Date1904), true
	}
	if !p.canMatchFormattedNum {
		return false, "", true
	}
	style := resolveCellStyle(styleRaw, rowStyle)
	if p.styleTable.IsGeneralStyle(style) {
		if !p.canMatchZero {
			return false, "", true
		}
		if noEscape {
			if !isDecimalZeroBytes(rawBytes) {
				return false, "", true
			}
			rawStr = string(rawBytes)
		} else if !styles.IsDecimalZero(rawStr) {
			return false, "", true
		}
		formatted := p.styleTable.FormatNumeric(rawStr, style, p.w.Date1904)
		if formatted != rawStr && p.matcher.query.contains(formatted) {
			return true, formatted, true
		}
		return false, "", true
	}
	if !p.styleTable.NumericFormatCanMatchASCII(style, p.matcher.query.needle) {
		return false, "", true
	}
	if rawStr == "" {
		rawStr = xmlUnescape(rawBytes)
	}
	formatted := p.styleTable.FormatNumeric(rawStr, style, p.w.Date1904)
	if formatted != rawStr && p.matcher.query.contains(formatted) {
		return true, formatted, true
	}
	return false, "", true
}

func (p *xlsxSearchPlan) matchCellBodyValue(typ, styleRaw []byte, rowStyle int, body []byte) (matched bool, display string, hasVal bool) {
	if bytes.Equal(typ, fastInlineStrBytes) {
		if len(body) >= len(fastIsTOpen)+len(fastTCloseIsClose) &&
			bytes.HasPrefix(body, fastIsTOpen) &&
			bytes.HasSuffix(body, fastTCloseIsClose) {
			inner := body[len(fastIsTOpen) : len(body)-len(fastTCloseIsClose)]
			if bytes.IndexByte(inner, '<') < 0 && bytes.IndexByte(inner, '&') < 0 && bytes.IndexByte(inner, '\r') < 0 {
				if p.matcher.query.containsBytes(inner) {
					return true, string(inner), true
				}
				return false, "", true
			}
		}
		if inline, found := inlineStringValue(body); found {
			if p.matcher.query.contains(inline) {
				return true, inline, true
			}
			return false, "", true
		}
		return false, "", true
	}
	_, rawBytes, ok := fastElementBytes(body, fastVTag, fastVCloseTag)
	if !ok {
		if len(typ) == 1 && typ[0] == 's' {
			if p.canMatchInvalidSST {
				return true, "[共享字符串索引无效]", true
			}
			return false, "", true
		}
		return false, "", false
	}
	return p.matchValueBytes(typ, styleRaw, rowStyle, rawBytes)
}
