package workbook

import (
	"bytes"
	"strconv"
	"strings"
	"unicode"

	"excellens/internal/formats"
)

var (
	fastRowOpenTag          = []byte("<row")
	fastRowCloseTag         = []byte("</row>")
	fastCCloseTag           = []byte("</c>")
	fastVTag                = []byte("<v")
	fastVCloseTag           = []byte("</v>")
	fastVCloseCClose        = []byte("</v></c>")
	fastIsTOpen             = []byte("<is><t>")
	fastIsTPreserveOpen     = []byte(`<is><t xml:space="preserve">`)
	fastTCloseIsCloseCClose = []byte("</t></is></c>")
	fastFTag                = []byte("<f")
	fastFCloseTag           = []byte("</f>")
	fastIsTag               = []byte("<is")
	fastIsCloseTag          = []byte("</is>")
	fastSharedVal           = []byte("shared")
	fastRTag                = []byte("<r")
	fastColonRTag           = []byte(":r")
)

var fastSmallIntStrings = func() [4096]string {
	var t [4096]string
	for i := range t {
		t[i] = strconv.Itoa(i)
	}
	return t
}()

func internFastNumBytesState(st *streamInternState, intern map[string]string, raw []byte) string {
	n := len(raw)
	if n == 0 {
		return ""
	}
	if n == 1 {
		c := raw[0]
		if c >= '0' && c <= '9' {
			return fastSmallIntStrings[c-'0']
		}
	} else if n <= 4 && raw[0] >= '1' && raw[0] <= '9' {
		v := int(raw[0] - '0')
		allDigits := true
		for i := 1; i < n; i++ {
			c := raw[i]
			if c < '0' || c > '9' {
				allDigits = false
				break
			}
			v = v*10 + int(c-'0')
		}
		if allDigits && v < len(fastSmallIntStrings) {
			return fastSmallIntStrings[v]
		}
	}
	return internFastBytesState(st, intern, raw)
}

func hasRowStyleAttr(header []byte) bool {
	for i := 4; i+2 < len(header); i++ {
		if header[i] == 's' && isXMLSpace(header[i-1]) && (header[i+1] == '=' || isXMLSpace(header[i+1])) {
			return true
		}
	}
	return false
}

func internCellType(b []byte) string {
	switch len(b) {
	case 0:
		return ""
	case 1:
		switch b[0] {
		case 's':
			return "s"
		case 'n':
			return "n"
		case 'b':
			return "b"
		case 'e':
			return "e"
		case 'd':
			return "d"
		}
	case 3:
		if b[0] == 's' && b[1] == 't' && b[2] == 'r' {
			return "str"
		}
	case 9:
		if string(b) == "inlineStr" {
			return "inlineStr"
		}
	}
	return string(b)
}

func parseNonNegativeIntBytes(b []byte) (int, bool) {
	if len(b) == 0 {
		return 0, false
	}
	n := 0
	const maxInt = int(^uint(0) >> 1)
	for i := 0; i < len(b); i++ {
		c := b[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		d := int(c - '0')
		if n > (maxInt-d)/10 {
			return 0, false
		}
		n = n*10 + d
	}
	return n, true
}

func parseRowHeaderAttrs(header []byte) (rVal, sVal []byte) {
	i := 1
	for i < len(header) && !isXMLSpace(header[i]) && header[i] != '>' && header[i] != '/' {
		i++
	}
	for i < len(header) {
		for i < len(header) && (isXMLSpace(header[i]) || header[i] == '/') {
			i++
		}
		if i >= len(header) || header[i] == '>' || header[i] == '?' {
			break
		}
		nameStart := i
		for i < len(header) && !isXMLSpace(header[i]) && header[i] != '=' && header[i] != '/' && header[i] != '>' {
			i++
		}
		name := header[nameStart:i]
		for i < len(header) && isXMLSpace(header[i]) {
			i++
		}
		if i >= len(header) || header[i] != '=' {
			continue
		}
		i++
		for i < len(header) && isXMLSpace(header[i]) {
			i++
		}
		if i >= len(header) {
			break
		}
		quote := header[i]
		if quote != '\'' && quote != '"' {
			continue
		}
		i++
		valueStart := i
		for i < len(header) && header[i] != quote {
			i++
		}
		value := header[valueStart:i]
		if i < len(header) {
			i++
		}
		if len(name) == 1 {
			switch name[0] {
			case 'r':
				if rVal == nil {
					rVal = value
				}
			case 's':
				if sVal == nil {
					sVal = value
				}
			}
		}
	}
	return
}

func parseFormulaAttrs(tag []byte) (fType, fRef, fSI []byte) {
	i := 1
	for i < len(tag) && !isXMLSpace(tag[i]) && tag[i] != '>' && tag[i] != '/' {
		i++
	}
	for i < len(tag) {
		for i < len(tag) && (isXMLSpace(tag[i]) || tag[i] == '/') {
			i++
		}
		if i >= len(tag) || tag[i] == '>' || tag[i] == '?' {
			break
		}
		nameStart := i
		for i < len(tag) && !isXMLSpace(tag[i]) && tag[i] != '=' && tag[i] != '/' && tag[i] != '>' {
			i++
		}
		name := tag[nameStart:i]
		for i < len(tag) && isXMLSpace(tag[i]) {
			i++
		}
		if i >= len(tag) || tag[i] != '=' {
			continue
		}
		i++
		for i < len(tag) && isXMLSpace(tag[i]) {
			i++
		}
		if i >= len(tag) {
			break
		}
		quote := tag[i]
		if quote != '\'' && quote != '"' {
			continue
		}
		i++
		valueStart := i
		for i < len(tag) && tag[i] != quote {
			i++
		}
		value := tag[valueStart:i]
		if i < len(tag) {
			i++
		}
		switch len(name) {
		case 1:
			if name[0] == 't' && fType == nil {
				fType = value
			}
		case 2:
			if name[0] == 's' && name[1] == 'i' && fSI == nil {
				fSI = value
			}
		case 3:
			if name[0] == 'r' && name[1] == 'e' && name[2] == 'f' && fRef == nil {
				fRef = value
			}
		}
	}
	return
}

func fastElementBytes(body, openNeedle, closeNeedle []byte) (tag, content []byte, found bool) {
	p := 0
	for p < len(body) {
		i := bytes.Index(body[p:], openNeedle)
		if i < 0 {
			return nil, nil, false
		}
		i += p
		next := i + len(openNeedle)
		if next >= len(body) {
			return nil, nil, false
		}
		if !isXMLSpace(body[next]) && body[next] != '>' && body[next] != '/' {
			p = next
			continue
		}
		end := fastTagEnd(body, i)
		if end < 0 {
			return nil, nil, false
		}
		tag = body[i : end+1]
		if isSelfClosingTag(tag) {
			return tag, nil, true
		}
		k := bytes.Index(body[end+1:], closeNeedle)
		if k < 0 {
			return nil, nil, false
		}
		return tag, body[end+1 : end+1+k], true
	}
	return nil, nil, false
}

func isSelfClosingTag(tag []byte) bool {
	if len(tag) < 2 {
		return false
	}
	if tag[len(tag)-2] == '/' {
		return true
	}
	if !isXMLSpace(tag[len(tag)-2]) {
		return false
	}
	j := len(tag) - 2
	for j >= 0 && isXMLSpace(tag[j]) {
		j--
	}
	return j >= 0 && tag[j] == '/'
}

func isSafeCellBodyTagName(name []byte) bool {
	switch len(name) {
	case 1:
		switch name[0] {
		case 'v', 'f', 'r', 't', 'b', 'i', 'u':
			return true
		}
	case 2:
		return (name[0] == 'i' && name[1] == 's') || (name[0] == 's' && name[1] == 'z')
	case 3:
		return name[0] == 'r' && name[1] == 'P' && name[2] == 'r'
	case 5:
		return string(name) == "color" || string(name) == "rFont"
	case 6:
		switch string(name) {
		case "strike", "family", "scheme", "extend", "shadow":
			return true
		}
	case 7:
		return string(name) == "charset" || string(name) == "outline"
	case 8:
		return string(name) == "condense"
	case 9:
		return string(name) == "vertAlign"
	}
	return false
}

// parseCellRefColBytes strictly validates an OOXML cell coordinate matching
// ParseCellRef (optional '$', 1-3 ASCII letters, optional '$', positive row
// 1..maxExternalRows, no trailing garbage) and returns the 1-based column.
func parseCellRefColBytes(ref []byte) (int, bool) {
	if len(ref) == 0 {
		return 0, false
	}
	i := 0
	if ref[i] == '$' {
		i++
	}
	colStart := i
	col := 0
	for i < len(ref) {
		c := ref[i]
		if c >= 'a' && c <= 'z' {
			c -= 'a' - 'A'
		}
		if c < 'A' || c > 'Z' {
			break
		}
		col = col*26 + int(c-'A'+1)
		i++
	}
	colLen := i - colStart
	if colLen == 0 || colLen > 3 || col < 1 || col > formats.ExcelColumns {
		return 0, false
	}
	if i < len(ref) && ref[i] == '$' {
		i++
	}
	if i >= len(ref) {
		return 0, false
	}
	row := 0
	for i < len(ref) {
		c := ref[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		row = row*10 + int(c-'0')
		if row > maxExternalRows {
			return 0, false
		}
		i++
	}
	if row <= 0 {
		return 0, false
	}
	return col, true
}

func parseFastCellStyle(cellStyle []byte, rowStyle int) (int, bool) {
	if cellStyle == nil {
		return rowStyle, true
	}
	if len(cellStyle) == 0 {
		return 0, true
	}
	n, ok := parseNonNegativeIntBytes(cellStyle)
	if !ok || n > 100000 {
		return 0, false
	}
	return n, true
}

// hasUnsafeXMLTag scans '<' positions inside a cell body, forcing strict XML
// fallback for comments, CDATA, processing instructions, namespace-prefixed
// tags, embedded <c / </c tags, closing tags with whitespace before '>', or
// any tag outside the known safe cell/inlineStr whitelist.
func hasUnsafeXMLTag(body []byte) bool {
	p := 0
	for p < len(body) {
		i := bytes.IndexByte(body[p:], '<')
		if i < 0 {
			return false
		}
		p += i
		if p+1 >= len(body) {
			return true
		}
		next := body[p+1]
		if next == '!' || next == '?' {
			return true
		}
		if next == '/' {
			j := p + 2
			if j >= len(body) || isXMLSpace(body[j]) {
				return true
			}
			nameStart := j
			for j < len(body) && !isXMLSpace(body[j]) && body[j] != '>' && body[j] != '/' {
				if body[j] == ':' {
					return true
				}
				j++
			}
			if j == nameStart || j >= len(body) || body[j] != '>' {
				return true
			}
			if !isSafeCellBodyTagName(body[nameStart:j]) {
				return true
			}
			p = j + 1
			continue
		}
		j := p + 1
		nameStart := j
		for j < len(body) && !isXMLSpace(body[j]) && body[j] != '>' && body[j] != '/' {
			if body[j] == ':' {
				return true
			}
			j++
		}
		if j == nameStart || !isSafeCellBodyTagName(body[nameStart:j]) {
			return true
		}
		end := fastTagEnd(body, p)
		if end < 0 {
			return true
		}
		if j < end && bytes.IndexByte(body[j:end], '<') >= 0 {
			return true
		}
		p = end + 1
	}
	return false
}

func containsColumn(columns map[int]struct{}, col int) bool {
	_, ok := columns[col]
	return ok
}

func xmlUnescape(raw []byte) string {
	if bytes.IndexByte(raw, '&') < 0 && bytes.IndexByte(raw, '\r') < 0 {
		return string(raw)
	}
	// XML 1.0 normalizes literal CRLF / CR line endings BEFORE decoding character
	// references, and recognizes only the 5 predefined XML entities plus decimal
	// (&#...;) and lowercase-hex (&#x...;) numeric references. HTML-only entities
	// like &copy; or &nbsp; remain literal, matching encoding/xml with Entity==nil.
	var sb strings.Builder
	sb.Grow(len(raw))
	for i := 0; i < len(raw); {
		b := raw[i]
		if b == '\r' {
			sb.WriteByte('\n')
			if i+1 < len(raw) && raw[i+1] == '\n' {
				i += 2
			} else {
				i++
			}
			continue
		}
		if b == '&' {
			if r, adv, ok := decodeXMLEntity(raw[i:]); ok {
				sb.WriteRune(r)
				i += adv
				continue
			}
		}
		sb.WriteByte(b)
		i++
	}
	return sb.String()
}

func decodeXMLEntity(s []byte) (rune, int, bool) {
	if len(s) < 4 || s[0] != '&' {
		return 0, 0, false
	}
	if s[1] == '#' {
		j := 2
		base := uint64(10)
		if j < len(s) && s[j] == 'x' {
			base = 16
			j++
		}
		start := j
		var n uint64
		overflow := false
		for j < len(s) {
			c := s[j]
			var d uint64
			switch {
			case c >= '0' && c <= '9':
				d = uint64(c - '0')
			case base == 16 && c >= 'a' && c <= 'f':
				d = uint64(c-'a') + 10
			case base == 16 && c >= 'A' && c <= 'F':
				d = uint64(c-'A') + 10
			default:
				goto doneDigits
			}
			if !overflow {
				n = n*base + d
				if n > unicode.MaxRune {
					overflow = true
				}
			}
			j++
		}
	doneDigits:
		if j > start && j < len(s) && s[j] == ';' && !overflow {
			return rune(n), j + 1, true
		}
		return 0, 0, false
	}
	switch s[1] {
	case 'l':
		if len(s) >= 4 && s[2] == 't' && s[3] == ';' {
			return '<', 4, true
		}
	case 'g':
		if len(s) >= 4 && s[2] == 't' && s[3] == ';' {
			return '>', 4, true
		}
	case 'a':
		if len(s) >= 5 && s[2] == 'm' && s[3] == 'p' && s[4] == ';' {
			return '&', 5, true
		}
		if len(s) >= 6 && s[2] == 'p' && s[3] == 'o' && s[4] == 's' && s[5] == ';' {
			return '\'', 6, true
		}
	case 'q':
		if len(s) >= 6 && s[2] == 'u' && s[3] == 'o' && s[4] == 't' && s[5] == ';' {
			return '"', 6, true
		}
	}
	return 0, 0, false
}
