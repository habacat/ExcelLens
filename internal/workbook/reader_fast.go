package workbook

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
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

func internFastNumBytes(intern map[string]string, raw []byte) string {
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
	return internFastBytes(intern, raw)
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

// fastReadRowAt reads one XML row using the byte offsets already validated by
// the worksheet index. It only decodes cells in the requested column range.
//
// This is the hot path for virtual scrolling. It is deliberately separate from
// the strict encoding/xml reader, which remains the compatibility fallback and
// the reference implementation in tests. Nothing is written to the source.
func (w *Workbook) fastReadRowAt(f *os.File, idx *SheetIndex, rowIndex, firstCol, lastCol int, reuse *[]byte) (RowData, error) {
	return w.fastReadRowWithOptions(f, idx, rowIndex, firstCol, lastCol, nil, true, true, reuse)
}

// fastReadRowWithOptions shares the same byte scanner used for viewport reads.
// A sparse selected-column set prevents decoding unrelated cells during large
// multi-key sort/filter passes. The strict parser is the fallback for unusual
// OOXML constructs, preserving source fidelity over speed.
func (w *Workbook) fastReadRowWithOptions(f *os.File, idx *SheetIndex, rowIndex, firstCol, lastCol int, selected map[int]struct{}, formatValue, includeFormula bool, reuse *[]byte) (RowData, error) {
	if isExternalRows(idx.XMLPath) {
		return w.readExternalRow(f, idx, rowIndex, firstCol, lastCol, selected, RowReadOptions{FormatValue: formatValue, IncludeFormula: includeFormula}, reuse)
	}
	if rowIndex < 0 || rowIndex >= idx.RowCount() {
		return RowData{}, errors.New("row index out of range")
	}
	entry := idx.RowAt(rowIndex)
	length := entry.End - entry.Start
	if length <= 0 || length > idx.XMLSize || length > 128<<20 {
		return RowData{}, fmt.Errorf("invalid row length %d for row %d", length, entry.Number)
	}
	if int64(cap(*reuse)) < length {
		*reuse = make([]byte, length)
	}
	row := (*reuse)[:int(length)]
	if _, err := f.ReadAt(row, entry.Start); err != nil {
		// Indexed ranges must be entirely readable. Never silently truncate.
		if err == io.EOF {
			return RowData{}, io.ErrUnexpectedEOF
		}
		return RowData{}, err
	}
	return w.fastDecodeXMLRow(f, idx, rowIndex, firstCol, lastCol, selected, formatValue, includeFormula, row)
}

func (w *Workbook) fastDecodeXMLRow(f *os.File, idx *SheetIndex, rowIndex, firstCol, lastCol int, selected map[int]struct{}, formatValue, includeFormula bool, row []byte) (RowData, error) {
	return w.fastDecodeXMLRowWithOptions(f, idx, rowIndex, firstCol, lastCol, selected, RowReadOptions{FormatValue: formatValue, IncludeFormula: includeFormula}, row)
}

func (w *Workbook) fastDecodeXMLRowWithOptions(f *os.File, idx *SheetIndex, rowIndex, firstCol, lastCol int, selected map[int]struct{}, options RowReadOptions, row []byte) (RowData, error) {
	options = prepareRichRead(options)
	remaining := 0
	if options.richBudget != nil {
		remaining = options.richBudget.remaining
	}
	entry := idx.RowAt(rowIndex)
	fallback := func() (RowData, error) {
		if options.richBudget != nil {
			options.richBudget.remaining = remaining
		}
		return w.readRowFromFileWithOptions(f, idx, rowIndex, firstCol, lastCol, selected, options)
	}
	var headerAt int
	if len(row) >= 5 && row[0] == '<' && row[1] == 'r' && row[2] == 'o' && row[3] == 'w' &&
		(isXMLSpace(row[4]) || row[4] == '>' || row[4] == '/') {
		headerAt = 0
	} else {
		headerAt = bytes.Index(row, fastRowOpenTag)
		if headerAt < 0 || headerAt+4 >= len(row) || !isXMLSpace(row[headerAt+4]) && row[headerAt+4] != '>' && row[headerAt+4] != '/' {
			return fallback()
		}
		if headerAt > 0 && bytes.IndexByte(row[:headerAt], '<') >= 0 {
			return fallback()
		}
	}
	headerEnd := fastTagEnd(row, headerAt)
	if headerEnd < 0 {
		return fallback()
	}
	header := row[headerAt : headerEnd+1]
	rowNum := entry.Number
	style := 0
	if options.FormatValue || !options.OmitRef || rowNum <= 0 || (len(w.Styles) > 0 && hasRowStyleAttr(header)) {
		rAttr, sAttr := parseRowHeaderAttrs(header)
		if n := parsePositiveIntBytes(rAttr); n > 0 {
			rowNum = n
		}
		if len(sAttr) > 0 {
			if n, ok := parseNonNegativeIntBytes(sAttr); ok && n < len(w.Styles) {
				style = n
			}
		}
	}
	colFilter := options.colFilter
	// A sparse filter over A, M and XFD must not allocate a 36-cell slice
	// for each source row when it only materializes three cells.
	capacity := minInt(lastCol-firstCol+1, 36)
	if colFilter != nil {
		capacity = minInt(colFilter.count, capacity)
	} else if selected != nil {
		capacity = minInt(len(selected), capacity)
	}
	result := RowData{Number: rowNum, Style: style, Cells: options.cells(capacity)}
	if isSelfClosingTag(header) {
		if headerEnd+1 < len(row) && bytes.IndexByte(row[headerEnd+1:], '<') >= 0 {
			return fallback()
		}
		return result, nil
	}

	position := headerEnd + 1
	sawRowClose := false
	for position < len(row) {
		rel := bytes.IndexByte(row[position:], '<')
		if rel < 0 {
			break
		}
		position += rel
		if position+1 >= len(row) {
			return fallback()
		}
		nextByte := row[position+1]
		if nextByte == '/' {
			if bytes.HasPrefix(row[position:], fastRowCloseTag) {
				sawRowClose = true
				position += len(fastRowCloseTag)
				if position < len(row) && bytes.IndexByte(row[position:], '<') >= 0 {
					return fallback()
				}
				break
			}
			return fallback()
		}
		if nextByte != 'c' || position+2 >= len(row) ||
			(!isXMLSpace(row[position+2]) && row[position+2] != '>' && row[position+2] != '/') {
			// Comments, CDATA, PIs, AlternateContent, extLst, or prefixed tags
			// at <row> child level go through the strict XML decoder.
			return fallback()
		}
		end, ref, cellType, cellStyle := readCellStart(row, position)
		if end < 0 {
			return fallback()
		}
		tag := row[position : end+1]

		if len(ref) == 0 {
			// The strict reader infers sequential coordinates; skipping such a
			// cell would silently lose data (even if it is not selected).
			return fallback()
		}
		col, validRef := parseCellRefColBytes(ref)
		if !validRef {
			return fallback()
		}
		want := col >= firstCol && col <= lastCol
		if want {
			if colFilter != nil {
				want = colFilter.contains(col)
			} else if selected != nil {
				want = containsColumn(selected, col)
			}
		}
		selfClosing := isSelfClosingTag(tag)
		bodyStart := end + 1
		if selfClosing {
			position = bodyStart
			if !want {
				continue
			}
			cStyle, ok := parseFastCellStyle(cellStyle, style)
			if !ok {
				return fallback()
			}
			typ := internCellType(cellType)
			var refStr string
			if !options.OmitRef {
				refStr = string(ref)
			}
			c := CellData{
				Ref:   refStr,
				Col:   col,
				Type:  typ,
				Style: cStyle,
			}
			if typ == "s" {
				c.Raw = "[共享字符串索引无效]"
				c.Display = c.Raw
			}
			result.Cells = append(result.Cells, c)
			continue
		}

		// Ultra-fast direct path for <c ...><v>...</v></c> (covers ~95% of OOXML cells).
		if !bytes.Equal(cellType, fastInlineStrBytes) && bodyStart+11 <= len(row) && row[bodyStart] == '<' && row[bodyStart+1] == 'v' && row[bodyStart+2] == '>' {
			valStart := bodyStart + 3
			lt := bytes.IndexByte(row[valStart:], '<')
			if lt >= 0 && valStart+lt+len(fastVCloseCClose) <= len(row) &&
				bytes.Equal(row[valStart+lt:valStart+lt+len(fastVCloseCClose)], fastVCloseCClose) {
				rawBytes := row[valStart : valStart+lt]
				position = valStart + lt + len(fastVCloseCClose)
				if !want {
					continue
				}
				cStyle, ok := parseFastCellStyle(cellStyle, style)
				if !ok {
					return fallback()
				}
				typ := internCellType(cellType)
				var refStr string
				if !options.OmitRef {
					refStr = string(ref)
				}
				cell := w.resolveFastValueCell(refStr, col, typ, cStyle, rawBytes, options)
				result.Cells = append(result.Cells, cell)
				continue
			}
		}

		// Ultra-fast direct path for <c ... t="inlineStr"><is><t>...</t></is></c>
		// (and <is><t xml:space="preserve">...</t></is></c>).
		if bytes.Equal(cellType, fastInlineStrBytes) && bodyStart+20 <= len(row) &&
			row[bodyStart] == '<' && row[bodyStart+1] == 'i' && row[bodyStart+2] == 's' &&
			row[bodyStart+3] == '>' && row[bodyStart+4] == '<' && row[bodyStart+5] == 't' {
			valStart := -1
			if row[bodyStart+6] == '>' {
				valStart = bodyStart + len(fastIsTOpen)
			} else if bodyStart+len(fastIsTPreserveOpen)+len(fastTCloseIsCloseCClose) <= len(row) &&
				bytes.Equal(row[bodyStart:bodyStart+len(fastIsTPreserveOpen)], fastIsTPreserveOpen) {
				valStart = bodyStart + len(fastIsTPreserveOpen)
			}
			if valStart > 0 {
				lt := bytes.IndexByte(row[valStart:], '<')
				if lt >= 0 && valStart+lt+len(fastTCloseIsCloseCClose) <= len(row) &&
					bytes.Equal(row[valStart+lt:valStart+lt+len(fastTCloseIsCloseCClose)], fastTCloseIsCloseCClose) {
					rawBytes := row[valStart : valStart+lt]
					position = valStart + lt + len(fastTCloseIsCloseCClose)
					if !want {
						continue
					}
					cStyle, ok := parseFastCellStyle(cellStyle, style)
					if !ok {
						return fallback()
					}
					var refStr string
					if !options.OmitRef {
						refStr = string(ref)
					}
					var inline string
					if bytes.IndexByte(rawBytes, '&') < 0 && bytes.IndexByte(rawBytes, '\r') < 0 {
						inline = internFastBytes(options.stringIntern, rawBytes)
					} else {
						inline = xmlUnescape(rawBytes)
					}
					result.Cells = append(result.Cells, CellData{
						Ref:     refStr,
						Col:     col,
						Raw:     inline,
						Display: inline,
						Type:    "inlineStr",
						Style:   cStyle,
					})
					continue
				}
			}
		}

		closing := bytes.Index(row[bodyStart:], fastCCloseTag)
		if closing < 0 {
			return fallback()
		}
		body := row[bodyStart : bodyStart+closing]
		if hasUnsafeXMLTag(body) {
			return fallback()
		}
		position = bodyStart + closing + len(fastCCloseTag)
		if !want {
			continue
		}

		cStyle, ok := parseFastCellStyle(cellStyle, style)
		if !ok {
			return fallback()
		}
		typ := internCellType(cellType)
		var refStr string
		if !options.OmitRef {
			refStr = string(ref)
		}

		if typ == "inlineStr" && bytes.HasPrefix(body, fastIsTag) && bytes.HasSuffix(body, fastIsCloseTag) {
			var inline string
			var rich *RichText
			if options.RichText && (bytes.Contains(body, fastRTag) || bytes.Contains(body, fastColonRTag)) {
				var err error
				inline, rich, err = w.inlineStringStyled(body)
				if err != nil {
					return fallback()
				}
				if rich != nil && options.richBudget != nil {
					rich = admitInlineRich(rich, options.richBudget)
				}
			} else {
				var ok bool
				inline, ok = inlineStringValue(body)
				if !ok {
					return fallback()
				}
			}
			result.Cells = append(result.Cells, CellData{
				Ref:      refStr,
				Col:      col,
				Raw:      inline,
				Display:  inline,
				Type:     "inlineStr",
				Style:    cStyle,
				RichText: rich,
			})
			continue
		}

		// General cell body (formulas, inlineStr with extra tags, whitespace, etc.).
		var rawBytes []byte
		hasValue := false
		if typ != "inlineStr" {
			_, rawBytes, hasValue = fastElementBytes(body, fastVTag, fastVCloseTag)
		}
		hasFormula := false
		sharedFormula := false
		formula := ""
		if bytes.Contains(body, fastFTag) {
			if ftag, fbody, ok := fastElementBytes(body, fastFTag, fastFCloseTag); ok {
				hasFormula = true
				fType, _, fSI := parseFormulaAttrs(ftag)
				sharedFormula = bytes.Equal(fType, fastSharedVal)
				if options.IncludeFormula {
					if len(fbody) > 0 {
						fText := xmlUnescape(fbody)
						if fText != "" {
							formula = "=" + strings.TrimSpace(fText)
						}
					} else if sharedFormula {
						si := string(fSI)
						if anchor, ok := idx.SharedAnchors[si]; ok {
							cellRef := refStr
							if cellRef == "" {
								cellRef = string(ref)
							}
							formula = "=" + translateSharedFormula(anchor.Formula, anchor.Ref, cellRef)
						} else {
							formula = fmt.Sprintf("[共享公式组 si=%s：未找到主公式]", si)
						}
					}
				}
			}
		}

		var cell CellData
		if typ == "inlineStr" {
			var inline string
			var rich *RichText
			if options.RichText && (bytes.Contains(body, fastRTag) || bytes.Contains(body, fastColonRTag)) {
				var err error
				inline, rich, err = w.inlineStringStyled(body)
				if err != nil {
					return fallback()
				}
				if rich != nil && options.richBudget != nil {
					rich = admitInlineRich(rich, options.richBudget)
				}
			} else {
				var ok bool
				inline, ok = inlineStringValue(body)
				if !ok {
					return fallback()
				}
			}
			cell = CellData{
				Ref:           refStr,
				Col:           col,
				Raw:           inline,
				Display:       inline,
				Formula:       formula,
				HasFormula:    hasFormula,
				Type:          "inlineStr",
				Style:         cStyle,
				CacheMissing:  hasFormula && !hasValue,
				SharedFormula: sharedFormula,
				RichText:      rich,
			}
		} else {
			if hasValue {
				cell = w.resolveFastValueCell(refStr, col, typ, cStyle, rawBytes, options)
			} else {
				cell = CellData{
					Ref:   refStr,
					Col:   col,
					Type:  typ,
					Style: cStyle,
				}
				if typ == "s" {
					cell.Raw = "[共享字符串索引无效]"
					cell.Display = cell.Raw
				}
			}
			cell.Formula = formula
			cell.HasFormula = hasFormula
			cell.CacheMissing = hasFormula && !hasValue
			cell.SharedFormula = sharedFormula
		}
		result.Cells = append(result.Cells, cell)
	}
	if !sawRowClose {
		return fallback()
	}
	return result, nil
}

func (w *Workbook) resolveFastValueCell(ref string, col int, typ string, style int, rawBytes []byte, options RowReadOptions) CellData {
	switch typ {
	case "", "n":
		var raw string
		if bytes.IndexByte(rawBytes, '&') < 0 && bytes.IndexByte(rawBytes, '\r') < 0 {
			raw = internFastNumBytes(options.stringIntern, rawBytes)
		} else {
			raw = xmlUnescape(rawBytes)
		}
		display := raw
		color := ""
		if options.FormatValue {
			color = w.numericTextColor(raw, style)
			display = w.formatNumeric(raw, style)
		}
		return CellData{
			Ref:        ref,
			Col:        col,
			Raw:        raw,
			Display:    display,
			Type:       typ,
			Style:      style,
			ValueColor: color,
		}
	case "s":
		id, ok := parseNonNegativeIntBytes(rawBytes)
		if !ok {
			if n, err := parseNonNegativeInt(xmlUnescape(rawBytes)); err == nil {
				id, ok = n, true
			}
		}
		var raw string
		var rich *RichText
		if ok && id < len(w.Shared) {
			raw = w.Shared[id]
			if options.RichText && w.richShared != nil {
				var err error
				rich, err = w.richShared.lookupWithBudget(id, raw, options.richBudget)
				if err != nil {
					rich = &RichText{Notice: "富文本样式不可用，原文保留：" + err.Error()}
				}
			}
		} else {
			raw = "[共享字符串索引无效]"
		}
		return CellData{
			Ref:      ref,
			Col:      col,
			Raw:      raw,
			Display:  raw,
			Type:     "s",
			Style:    style,
			RichText: rich,
		}
	case "b":
		var raw string
		if len(rawBytes) == 1 && rawBytes[0] == '1' {
			raw = "TRUE"
		} else if len(rawBytes) == 1 && rawBytes[0] == '0' {
			raw = "FALSE"
		} else {
			v := xmlUnescape(rawBytes)
			switch v {
			case "1":
				raw = "TRUE"
			case "0":
				raw = "FALSE"
			default:
				raw = v
			}
		}
		return CellData{
			Ref:     ref,
			Col:     col,
			Raw:     raw,
			Display: raw,
			Type:    "b",
			Style:   style,
		}
	default:
		var raw string
		if bytes.IndexByte(rawBytes, '&') < 0 && bytes.IndexByte(rawBytes, '\r') < 0 {
			raw = internFastBytes(options.stringIntern, rawBytes)
		} else {
			raw = xmlUnescape(rawBytes)
		}
		return CellData{
			Ref:     ref,
			Col:     col,
			Raw:     raw,
			Display: raw,
			Type:    typ,
			Style:   style,
		}
	}
}

func admitInlineRich(rich *RichText, budget *richReadBudget) *RichText {
	// Keep parity with resolveCellWithPresentation's byte-budget check.
	encoded, err := json.Marshal(rich)
	if err != nil || !budget.admit(len(encoded)) {
		return richReadLimitNotice()
	}
	return rich
}

func (w *Workbook) inlineStringStyled(body []byte) (string, *RichText, error) {
	d := xml.NewDecoder(bytes.NewReader(body))
	for {
		token, err := d.Token()
		if err == io.EOF {
			return "", nil, nil
		}
		if err != nil {
			return "", nil, err
		}
		if start, ok := token.(xml.StartElement); ok && start.Name.Local == "is" {
			return w.readRichTextStyled(d, start)
		}
	}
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
