package workbook

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"html"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"

	"excellens/internal/formats"
)

// HTMLMerge describes a source range. Covered cells remain empty and keep
// their original coordinates; only its upper-left anchor holds a value.
type HTMLMerge = CellMerge

type htmlDocumentSheet struct {
	Merges       []HTMLMerge       `json:"merges,omitempty"`
	Rows         []SourceSizeRange `json:"rows,omitempty"`
	Cols         map[int]float64   `json:"cols,omitempty"`
	GridLines    bool              `json:"gridLines,omitempty"`
	widthVotes   map[int]map[float64]int
	explicitCols map[int]bool
}

// SourceSizeRange keeps repeated report row sizes compact even for large TXT-like
// HTML reports. Dimensions describe display only and never alter source values.
func (w *Workbook) HTMLLayout(meta SheetMeta) ([]SourceSizeRange, map[int]float64, *bool) {
	if w.source == nil || w.source.html == nil {
		return nil, nil, nil
	}
	i, err := strconv.Atoi(strings.TrimPrefix(meta.Path, "external/html/"))
	if err != nil || i < 0 || i >= len(w.source.html.Sheets) {
		return nil, nil, nil
	}
	sheet := &w.source.html.Sheets[i]
	return sheet.Rows, sheet.Cols, &sheet.GridLines
}

func (w *Workbook) HTMLMerges(meta SheetMeta) []HTMLMerge {
	if w.source == nil || w.source.html == nil {
		return nil
	}
	i, err := strconv.Atoi(strings.TrimPrefix(meta.Path, "external/html/"))
	if err != nil || i < 0 || i >= len(w.source.html.Sheets) {
		return nil
	}
	return w.source.html.Sheets[i].Merges
}

const maxHTMLAttrCacheEntries = 4096

type htmlTDCacheEntry struct {
	rawData     string
	colspan     int
	rowspan     int
	width       float64
	height      float64
	widthValid  bool
	heightValid bool
	styleID     int
}

type htmlTRCacheEntry struct {
	rawData string
	height  float64
}

func buildHTMLStyleChainKey(tokens []htmlTableToken) (string, error) {
	var chain strings.Builder
	for i, token := range tokens {
		if i > 0 {
			chain.WriteByte(1)
		}
		class, _ := token.attr("class")
		inline, _ := token.attr("style")
		extra := ""
		switch token.name {
		case "b", "strong":
			extra = "font-weight:bold;"
		case "i", "em":
			extra = "font-style:italic;"
		case "u":
			extra = "text-decoration:underline;"
		case "s", "strike":
			extra = "text-decoration:line-through;"
		}
		if value, ok := token.attr("align"); ok {
			extra += "text-align:" + value + ";"
		}
		if value, ok := token.attr("valign"); ok {
			extra += "vertical-align:" + value + ";"
		}
		if token.name == "font" {
			if value, ok := token.attr("face"); ok {
				extra += "font-family:" + value + ";"
			}
			if value, ok := token.attr("color"); ok {
				extra += "color:" + value + ";"
			}
		}
		chain.WriteString(class)
		chain.WriteByte(0)
		chain.WriteString(relevantHTMLCSS(extra + inline))
	}
	key := chain.String()
	if len(key) > 16384 {
		return "", errors.New("HTML 样式继承链超过安全上限")
	}
	return key, nil
}

func resolveHTMLStyleLive(m *htmlStyleMetadata, palette map[VisualStyle]int, tokens []htmlTableToken) (int, error) {
	key, err := buildHTMLStyleChainKey(tokens)
	if err != nil {
		return 0, err
	}
	if id, ok := m.IDs[key]; ok {
		return id, nil
	}
	if len(m.IDs) >= 65536 {
		return 0, errors.New("HTML 样式组合超过 65,536 安全上限")
	}
	v := VisualStyle{}
	applyHTMLCSS(&v, m.base)
	for _, part := range strings.Split(key, "\x01") {
		class, inline, _ := strings.Cut(part, "\x00")
		for _, name := range strings.Fields(class) {
			applyHTMLCSS(&v, m.rules[name])
		}
		applyHTMLCSS(&v, inline)
	}
	id, ok := palette[v]
	if !ok {
		if len(m.Palette) >= 65536 {
			return 0, errors.New("HTML 样式组合超过 65,536 安全上限")
		}
		id = len(m.Palette)
		m.Palette = append(m.Palette, v)
		palette[v] = id
	}
	m.IDs[key] = id
	return id, nil
}

func trimHTMLSpaceBytes(b []byte) []byte {
	start := 0
	for start < len(b) && htmlSpace(b[start]) {
		start++
	}
	end := len(b)
	for end > start && htmlSpace(b[end-1]) {
		end--
	}
	return b[start:end]
}

type htmlCellSpan struct {
	start int
	end   int
	style int
}

func appendTrimmedCollapsedHTML(dst, b []byte) []byte {
	trimmed := trimHTMLSpaceBytes(b)
	if len(trimmed) == 0 {
		return dst
	}
	hasSpace := false
	for i := 0; i < len(trimmed); i++ {
		if htmlSpace(trimmed[i]) {
			hasSpace = true
			break
		}
	}
	if !hasSpace {
		return append(dst, trimmed...)
	}
	i := 0
	for i < len(trimmed) {
		if htmlSpace(trimmed[i]) {
			dst = append(dst, ' ')
			i++
			for i < len(trimmed) && htmlSpace(trimmed[i]) {
				i++
			}
			continue
		}
		start := i
		for i < len(trimmed) && !htmlSpace(trimmed[i]) {
			i++
		}
		dst = append(dst, trimmed[start:i]...)
	}
	return dst
}

// One HTML document is one worksheet unless Office explicitly declares
// multiple worksheets. Report sections / page breaks / table IDs are not tabs.
func readStyledHTMLTables(src io.Reader, target int, emit func([]string) error, styled func([]string, []int) error, metadata *htmlStyleMetadata) ([]string, error) {
	names, _, err := readStyledHTMLTablesCore(src, target, emit, styled, nil, nil, metadata)
	return names, err
}

func readStyledHTMLTablesBytes(src io.Reader, target int, styledBytes func(rawBuf []byte, spans []htmlCellSpan) error, metadata *htmlStyleMetadata) ([]string, error) {
	names, _, err := readStyledHTMLTablesCore(src, target, nil, nil, styledBytes, nil, metadata)
	return names, err
}

func readStyledHTMLTablesFusedBytes(src io.Reader, metadata *htmlStyleMetadata, fusedBytes func(rawBuf []byte, spans []htmlCellSpan) error) ([]string, bool, error) {
	return readStyledHTMLTablesCore(src, -1, nil, nil, nil, fusedBytes, metadata)
}

func readStyledHTMLTablesCore(src io.Reader, target int, emit func([]string) error, styled func([]string, []int) error, styledBytes func([]byte, []htmlCellSpan) error, fusedBytes func([]byte, []htmlCellSpan) error, metadata *htmlStyleMetadata) ([]string, bool, error) {
	// Stream decoders from newDecodedTextReader already guarantee valid UTF-8 chunks.
	_, prevalidatedUTF8 := src.(*decodedTextReader)
	h := htmlTableReader{r: bufio.NewReaderSize(src, 1<<20)}
	var officeNames []string
	tables, sheet, row, col, occupiedMax := 0, 0, 0, 1, 0
	inside, rowOpen, cellOpen, helper, body := false, false, false, false, true
	useBytes := (target >= 0 && styledBytes != nil) || (target < 0 && fusedBytes != nil)
	fields := make([]string, 0, 32)
	cellStyles := make([]int, 0, 32)
	rowTextBuf := make([]byte, 0, 1024)
	cellSpans := make([]htmlCellSpan, 0, 32)
	plainCellStart, plainCellEnd := 0, 0
	hasPlainSpan := false
	stack := make([]htmlTableToken, 0, 8)
	var text, paragraph strings.Builder
	var singleText string
	var textEndsNewline bool
	paragraphOpen, pendingSpace, chosenStyle := false, false, false
	colspan, rowspan, cellStyle := 1, 1, 0
	tableWidth, cachedTableWidth, rowSize, cellWidth, layoutCol := 0.0, 0.0, 0.0, 0.0, 1
	occupied := make([]int, 16385)

	liveSeal := fusedBytes != nil && metadata != nil && target < 0
	styleAfterData := false
	var livePalette map[VisualStyle]int
	if liveSeal {
		livePalette = map[VisualStyle]int{{}: 0}
	}

	tdCache := make(map[string]*htmlTDCacheEntry, 64)
	var lastTD *htmlTDCacheEntry
	var colLastTD [32]*htmlTDCacheEntry
	var bareTD htmlTDCacheEntry
	var bareTDValid bool
	trCache := make(map[string]htmlTRCacheEntry, 32)
	var lastTR htmlTRCacheEntry
	var lastTRValid bool
	var bareTRHeight float64
	var bareTRValid bool
	chainCache := make(map[string]int, 64)
	chainKeyBuf := make([]byte, 0, 128)
	inlineAttrCache := make(map[string]string, 64)

	invalidateCaches := func() {
		clear(tdCache)
		lastTD = nil
		clear(colLastTD[:])
		bareTDValid = false
		clear(trCache)
		lastTRValid = false
		bareTRValid = false
		clear(chainCache)
	}

	collectMeta := metadata != nil && target < 0
	emitActive := func() bool {
		if target >= 0 {
			return target == sheet
		}
		return liveSeal && !styleAfterData && sheet == 0
	}
	ensureSheet := func() {
		if collectMeta {
			for len(metadata.Sheets) <= sheet {
				metadata.Sheets = append(metadata.Sheets, htmlDocumentSheet{})
			}
		}
	}
	resolveStyle := func(tokens []htmlTableToken) (int, error) {
		if metadata == nil {
			return 0, nil
		}
		if liveSeal && !styleAfterData {
			return resolveHTMLStyleLive(metadata, livePalette, tokens)
		}
		return metadata.styleForChain(tokens, target < 0)
	}
	materializeSingle := func() {
		if singleText != "" {
			text.WriteString(singleText)
			textEndsNewline = singleText[len(singleText)-1] == '\n'
			singleText = ""
		}
	}
	appendTextBytes := func(b []byte) {
		if len(b) == 0 {
			return
		}
		// Fast path: single clean token into empty cell with no internal HTML whitespace.
		if text.Len() == 0 && singleText == "" {
			trimmed := trimHTMLSpaceBytes(b)
			if len(trimmed) == 0 {
				pendingSpace = true
				return
			}
			hasInnerSpace := false
			for i := 0; i < len(trimmed); i++ {
				if htmlSpace(trimmed[i]) {
					hasInnerSpace = true
					break
				}
			}
			if !hasInnerSpace {
				singleText = string(trimmed)
				pendingSpace = htmlSpace(b[len(b)-1])
				return
			}
		}
		materializeSingle()
		i := 0
		for i < len(b) {
			if htmlSpace(b[i]) {
				pendingSpace = true
				i++
				for i < len(b) && htmlSpace(b[i]) {
					i++
				}
				continue
			}
			if pendingSpace && text.Len() > 0 && !textEndsNewline {
				text.WriteByte(' ')
				textEndsNewline = false
			}
			pendingSpace = false
			start := i
			for i < len(b) && !htmlSpace(b[i]) {
				i++
			}
			text.Write(b[start:i])
			textEndsNewline = b[i-1] == '\n'
		}
	}
	appendTextString := func(s string) {
		if len(s) == 0 {
			return
		}
		if text.Len() == 0 && singleText == "" {
			trimmed := strings.Trim(s, " \t\r\n\f")
			if len(trimmed) == 0 {
				pendingSpace = true
				return
			}
			hasInnerSpace := false
			for i := 0; i < len(trimmed); i++ {
				if htmlSpace(trimmed[i]) {
					hasInnerSpace = true
					break
				}
			}
			if !hasInnerSpace {
				singleText = trimmed
				pendingSpace = htmlSpace(s[len(s)-1])
				return
			}
		}
		materializeSingle()
		i := 0
		for i < len(s) {
			if htmlSpace(s[i]) {
				pendingSpace = true
				i++
				for i < len(s) && htmlSpace(s[i]) {
					i++
				}
				continue
			}
			if pendingSpace && text.Len() > 0 && !textEndsNewline {
				text.WriteByte(' ')
				textEndsNewline = false
			}
			pendingSpace = false
			start := i
			for i < len(s) && !htmlSpace(s[i]) {
				i++
			}
			text.WriteString(s[start:i])
			textEndsNewline = s[i-1] == '\n'
		}
	}
	output := func(values []string, styles []int) error {
		if target < 0 {
			return nil
		}
		if target != sheet {
			return nil
		}
		if styled != nil {
			return styled(values, styles)
		}
		if emit != nil {
			return emit(values)
		}
		return nil
	}
	outputBytes := func(rawBuf []byte, spans []htmlCellSpan) error {
		if target < 0 {
			if liveSeal && !styleAfterData && sheet == 0 {
				return fusedBytes(rawBuf, spans)
			}
			return nil
		}
		if target != sheet {
			return nil
		}
		if styledBytes != nil {
			return styledBytes(rawBuf, spans)
		}
		return nil
	}
	flushCell := func() error {
		if !cellOpen {
			return nil
		}
		cellOpen = false
		for col <= formats.ExcelColumns && occupied[col] >= row {
			col++
		}
		last := col + colspan - 1
		if last > formats.ExcelColumns || row+rowspan-1 > maxExternalRows {
			return errors.New("HTML 合并单元格超出行列安全上限")
		}
		for c := col; c <= last; c++ {
			if occupied[c] >= row {
				return errors.New("HTML 合并单元格位置重叠")
			}
			occupied[c] = row + rowspan - 1
		}
		occupiedMax = max(occupiedMax, last)
		if collectMeta && (rowspan > 1 || colspan > 1) {
			ensureSheet()
			if len(metadata.Sheets[sheet].Merges) >= 100000 {
				return errors.New("HTML 合并范围超过 100,000 安全上限")
			}
			metadata.Sheets[sheet].Merges = append(metadata.Sheets[sheet].Merges, HTMLMerge{row, col, row + rowspan - 1, last})
		}
		if collectMeta && cellWidth > 0 && colspan == 1 {
			ensureSheet()
			metadata.Sheets[sheet].addColumns(col, 1, cellWidth)
		}
		if emitActive() {
			if useBytes {
				for len(cellSpans) < last {
					cellSpans = append(cellSpans, htmlCellSpan{})
				}
				if hasPlainSpan {
					cellSpans[col-1] = htmlCellSpan{start: plainCellStart, end: plainCellEnd, style: cellStyle}
					hasPlainSpan = false
				} else {
					start := len(rowTextBuf)
					if text.Len() == 0 {
						rowTextBuf = append(rowTextBuf, singleText...)
					} else {
						rowTextBuf = append(rowTextBuf, strings.Trim(text.String(), " \t\r\n\f")...)
					}
					cellSpans[col-1] = htmlCellSpan{start: start, end: len(rowTextBuf), style: cellStyle}
				}
			} else {
				for len(fields) < last {
					fields = append(fields, "")
					cellStyles = append(cellStyles, 0)
				}
				if text.Len() == 0 {
					fields[col-1] = singleText
				} else {
					fields[col-1] = strings.Trim(text.String(), " \t\r\n\f")
				}
				cellStyles[col-1] = cellStyle
			}
		} else {
			hasPlainSpan = false
		}
		if text.Len() > 0 {
			text.Reset()
		}
		singleText = ""
		textEndsNewline = false
		pendingSpace = false
		clear(stack)
		stack = stack[:0]
		col = last + 1
		return nil
	}
	flushRow := func() error {
		if !rowOpen {
			return nil
		}
		if err := flushCell(); err != nil {
			return err
		}
		rowOpen = false
		if collectMeta && rowSize > 0 {
			ensureSheet()
			metadata.Sheets[sheet].addRowSize(row, rowSize)
		}
		if useBytes {
			return outputBytes(rowTextBuf, cellSpans)
		}
		return output(fields, cellStyles)
	}
	var paragraphRow [1]string
	var paragraphSpan [1]htmlCellSpan
	for {
		kind, name, dataBytes, err := h.nextRaw()
		if err == io.EOF {
			if inside {
				return nil, false, errors.New("HTML 表格缺少结束标签，文件可能不完整")
			}
			if tables == 0 {
				return nil, false, nil
			}
			fusedOK := liveSeal && !styleAfterData
			if len(officeNames) > 1 {
				if tables != len(officeNames) {
					return nil, false, errors.New("HTML 中声明的工作表与表格段无法可靠对应，请另存为 XLSX")
				}
				return officeNames, fusedOK, nil
			}
			if len(officeNames) == 1 {
				return officeNames, fusedOK, nil
			}
			return []string{""}, fusedOK, nil
		}
		if err != nil {
			return nil, false, err
		}
		if kind == 'c' && !inside && tables == 0 {
			comment := string(dataBytes)
			if collectMeta && strings.Contains(strings.ToLower(comment), "<x:displaygridlines") {
				ensureSheet()
				metadata.Sheets[sheet].GridLines = true
			}
			for _, match := range htmlWorksheetNames.FindAllStringSubmatch(comment, -1) {
				wsName := match[1]
				if strings.IndexByte(wsName, '&') >= 0 {
					wsName = html.UnescapeString(wsName)
				}
				officeNames = append(officeNames, wsName)
				if len(officeNames) > 4096 {
					return nil, false, errors.New("HTML 工作表数量超过安全上限")
				}
			}
			continue
		}
		if kind == 'd' {
			if bytes.IndexByte(dataBytes, '[') >= 0 {
				lower := strings.ToLower(string(dataBytes))
				if strings.Contains(lower, "[if supportmisalignedcolumns]") {
					helper = true
				} else if strings.Contains(lower, "[endif]") {
					helper = false
				}
			}
			continue
		}
		if kind == 's' && name == "head" {
			body = false
			continue
		}
		if kind == 'e' && name == "head" {
			body = true
			continue
		}
		if kind == 's' && name == "style" && collectMeta {
			css, e := h.readRaw("style", maxMetadataPart, true)
			if e != nil {
				return nil, false, e
			}
			if liveSeal && len(metadata.IDs) > 0 {
				styleAfterData = true
			}
			metadata.addCSS(css)
			invalidateCaches()
			continue
		}
		if kind == 's' && (name == "script" || name == "style") {
			if err := h.skipRaw(name); err != nil {
				return nil, false, err
			}
			continue
		}
		if helper {
			continue
		}
		if kind == 's' && name == "table" {
			if inside {
				return nil, false, errors.New("暂不支持 HTML 嵌套表格，请导出为平面表格或 XLSX")
			}
			if tables >= 200000 {
				return nil, false, errors.New("HTML 表格段数量超过安全上限")
			}
			if len(officeNames) > 1 {
				sheet = tables
				row = 0
			}
			tables++
			ensureSheet()
			inside = true
			col = 1
			layoutCol = 1
			if collectMeta {
				tableWidth = metadata.dimension(htmlTableToken{kind: 's', name: name, data: string(dataBytes)}, "width", 0)
				if tableWidth != cachedTableWidth {
					clear(tdCache)
					lastTD = nil
					clear(colLastTD[:])
					bareTDValid = false
					cachedTableWidth = tableWidth
				}
			}
			clear(occupied[:occupiedMax+1])
			occupiedMax = 0
			paragraphOpen = false
			continue
		}
		if inside && !rowOpen && kind == 's' && name == "col" && collectMeta {
			tok := htmlTableToken{kind: 's', name: name, data: string(dataBytes)}
			span := 1
			if value, ok := tok.attr("span"); ok {
				if parsed, e := strconv.Atoi(value); e == nil && parsed > 0 && parsed <= formats.ExcelColumns {
					span = parsed
				}
			}
			metadata.Sheets[sheet].addColumns(layoutCol, span, metadata.dimension(tok, "width", tableWidth), true)
			layoutCol += span
			continue
		}
		if kind == 'e' && name == "table" && inside {
			if err := flushRow(); err != nil {
				return nil, false, err
			}
			inside = false
			continue
		}
		if !inside {
			if !body {
				continue
			}
			if kind == 's' && name == "p" {
				paragraphOpen = true
				paragraph.Reset()
			}
			if paragraphOpen && kind == 't' {
				if bytes.IndexByte(dataBytes, '&') >= 0 {
					paragraph.WriteString(html.UnescapeString(string(dataBytes)))
				} else {
					paragraph.Write(dataBytes)
				}
				if paragraph.Len() > maxExternalCell {
					return nil, false, errors.New("HTML 段落超过 8MB 安全上限")
				}
			}
			if paragraphOpen && kind == 'e' && name == "p" {
				paragraphOpen = false
				row++
				if row > maxExternalRows {
					return nil, false, errors.New("HTML 工作表超过行数安全上限")
				}
				trimmed := strings.TrimSpace(paragraph.String())
				if useBytes {
					rowTextBuf = append(rowTextBuf[:0], trimmed...)
					paragraphSpan[0] = htmlCellSpan{start: 0, end: len(rowTextBuf)}
					if err := outputBytes(rowTextBuf, paragraphSpan[:]); err != nil {
						return nil, false, err
					}
				} else {
					paragraphRow[0] = trimmed
					if err := output(paragraphRow[:], nil); err != nil {
						return nil, false, err
					}
				}
			}
			continue
		}
		if kind == 's' && name == "tr" {
			if err := flushRow(); err != nil {
				return nil, false, err
			}
			row++
			if row > maxExternalRows {
				return nil, false, errors.New("HTML 工作表超过行数安全上限")
			}
			rowOpen = true
			rowSize = 0
			if collectMeta {
				if len(dataBytes) == 0 {
					if !bareTRValid {
						bareTRHeight = metadata.dimension(htmlTableToken{kind: 's', name: name}, "height", 0)
						bareTRValid = true
					}
					rowSize = bareTRHeight
				} else if lastTRValid && len(dataBytes) == len(lastTR.rawData) && string(dataBytes) == lastTR.rawData {
					rowSize = lastTR.height
				} else if trEntry, ok := trCache[string(dataBytes)]; ok {
					rowSize = trEntry.height
					lastTR = trEntry
					lastTRValid = true
				} else {
					rawStr := string(dataBytes)
					rowSize = metadata.dimension(htmlTableToken{kind: 's', name: name, data: rawStr}, "height", 0)
					trEntry := htmlTRCacheEntry{rawData: rawStr, height: rowSize}
					if len(trCache) < maxHTMLAttrCacheEntries {
						trCache[rawStr] = trEntry
					}
					lastTR = trEntry
					lastTRValid = true
				}
			}
			col = 1
			if useBytes {
				if cap(rowTextBuf) > 1<<20 {
					rowTextBuf = make([]byte, 0, 1024)
				} else {
					rowTextBuf = rowTextBuf[:0]
				}
				cellSpans = cellSpans[:0]
				if emitActive() {
					for c := 1; c <= occupiedMax; c++ {
						if occupied[c] >= row {
							for len(cellSpans) < c {
								cellSpans = append(cellSpans, htmlCellSpan{})
							}
						}
					}
				}
			} else {
				clear(fields)
				fields = fields[:0]
				cellStyles = cellStyles[:0]
				if emitActive() {
					for c := 1; c <= occupiedMax; c++ {
						if occupied[c] >= row {
							for len(fields) < c {
								fields = append(fields, "")
								cellStyles = append(cellStyles, 0)
							}
						}
					}
				}
			}
		} else if kind == 'e' && name == "tr" {
			if err := flushRow(); err != nil {
				return nil, false, err
			}
		} else if kind == 's' && (name == "td" || name == "th") {
			if !rowOpen {
				return nil, false, errors.New("HTML 单元格缺少所属行")
			}
			if err := flushCell(); err != nil {
				return nil, false, err
			}
			var entry *htmlTDCacheEntry
			if len(dataBytes) == 0 {
				if bareTDValid {
					entry = &bareTD
				}
			} else if col < len(colLastTD) && colLastTD[col] != nil &&
				len(dataBytes) == len(colLastTD[col].rawData) && string(dataBytes) == colLastTD[col].rawData {
				entry = colLastTD[col]
			} else if lastTD != nil && len(dataBytes) == len(lastTD.rawData) && string(dataBytes) == lastTD.rawData {
				entry = lastTD
				if col < len(colLastTD) {
					colLastTD[col] = entry
				}
			} else {
				entry = tdCache[string(dataBytes)]
				if entry != nil {
					lastTD = entry
					if col < len(colLastTD) {
						colLastTD[col] = entry
					}
				}
			}
			if entry != nil {
				colspan = entry.colspan
				rowspan = entry.rowspan
				cellOpen = true
				cellWidth = 0
				if collectMeta {
					if !entry.widthValid {
						entry.width = metadata.dimension(htmlTableToken{kind: 's', name: name, data: entry.rawData}, "width", tableWidth)
						entry.widthValid = true
					}
					cellWidth = entry.width
					if rowSize == 0 && rowspan == 1 {
						if !entry.heightValid {
							entry.height = metadata.dimension(htmlTableToken{kind: 's', name: name, data: entry.rawData}, "height", 0)
							entry.heightValid = true
						}
						rowSize = entry.height
					}
				}
				chosenStyle = false
				stack = append(stack[:0], htmlTableToken{kind: 's', name: name, data: entry.rawData})
				cellStyle = entry.styleID
			} else {
				rawStr := ""
				if len(dataBytes) > 0 {
					rawStr = string(dataBytes)
				}
				tok := htmlTableToken{kind: 's', name: name, data: rawStr}
				colspan, rowspan = 1, 1
				if rawStr != "" {
					if value, ok := tok.attr("colspan"); ok {
						span, e := strconv.Atoi(value)
						if e != nil || span < 1 || span > formats.ExcelColumns {
							return nil, false, fmt.Errorf("HTML colspan 范围无效：%q", value)
						}
						colspan = span
					}
					if value, ok := tok.attr("rowspan"); ok {
						span, e := strconv.Atoi(value)
						if e != nil || span < 1 || span > maxExternalRows {
							return nil, false, fmt.Errorf("HTML rowspan 范围无效：%q", value)
						}
						rowspan = span
					}
				}
				cellOpen = true
				cellWidth = 0
				var hVal float64
				var wValid, hValid bool
				if collectMeta {
					cellWidth = metadata.dimension(tok, "width", tableWidth)
					wValid = true
					if rowSize == 0 && rowspan == 1 {
						hVal = metadata.dimension(tok, "height", 0)
						hValid = true
						rowSize = hVal
					}
				}
				chosenStyle = false
				stack = append(stack[:0], tok)
				cellStyle = 0
				if metadata != nil {
					cellStyle, err = resolveStyle(stack)
					if err != nil {
						return nil, false, err
					}
				}
				if rawStr == "" {
					bareTD = htmlTDCacheEntry{
						rawData:     "",
						colspan:     1,
						rowspan:     1,
						width:       cellWidth,
						height:      hVal,
						widthValid:  wValid,
						heightValid: hValid,
						styleID:     cellStyle,
					}
					bareTDValid = true
				} else if len(tdCache) < maxHTMLAttrCacheEntries {
					e := &htmlTDCacheEntry{
						rawData:     rawStr,
						colspan:     colspan,
						rowspan:     rowspan,
						width:       cellWidth,
						height:      hVal,
						widthValid:  wValid,
						heightValid: hValid,
						styleID:     cellStyle,
					}
					tdCache[rawStr] = e
					lastTD = e
					if col < len(colLastTD) {
						colLastTD[col] = e
					}
				}
			}
			// Ultra-fast plain <td>text</td> (or <th>text</th>) scanner directly over
			// h.r's buffer, avoiding two nextRaw() calls and per-cell string allocations.
			if avail := h.r.Buffered(); avail >= 5 {
				if peek, peekErr := h.r.Peek(avail); peekErr == nil || peekErr == io.EOF {
					if lt := bytes.IndexByte(peek, '<'); lt >= 0 && lt+5 <= len(peek) &&
						peek[lt+1] == '/' && (peek[lt+2] == 't' || peek[lt+2] == 'T') &&
						((name == "td" && (peek[lt+3] == 'd' || peek[lt+3] == 'D')) ||
							(name == "th" && (peek[lt+3] == 'h' || peek[lt+3] == 'H'))) &&
						peek[lt+4] == '>' &&
						lt <= maxExternalCell &&
						bytes.IndexByte(peek[:lt], '&') < 0 &&
						(prevalidatedUTF8 || utf8.Valid(peek[:lt])) {
						rawCell := peek[:lt]
						if emitActive() {
							if useBytes {
								plainCellStart = len(rowTextBuf)
								rowTextBuf = appendTrimmedCollapsedHTML(rowTextBuf, rawCell)
								plainCellEnd = len(rowTextBuf)
								hasPlainSpan = true
							} else {
								appendTextBytes(rawCell)
							}
						}
						_, _ = h.r.Discard(lt + 5)
						if err := flushCell(); err != nil {
							return nil, false, err
						}
					}
				}
			}
		} else if kind == 'e' && (name == "td" || name == "th") {
			if err := flushCell(); err != nil {
				return nil, false, err
			}
		} else if cellOpen {
			if kind == 's' && htmlInlineStyleTag(name) {
				if len(stack) >= 64 {
					return nil, false, errors.New("HTML 单元格样式嵌套超过 64 层安全上限")
				}
				attrStr := ""
				if len(dataBytes) > 0 {
					if cached, ok := inlineAttrCache[string(dataBytes)]; ok {
						attrStr = cached
					} else {
						attrStr = string(dataBytes)
						if len(inlineAttrCache) < maxHTMLAttrCacheEntries {
							inlineAttrCache[attrStr] = attrStr
						}
					}
				}
				stack = append(stack, htmlTableToken{kind: 's', name: name, data: attrStr})
			} else if kind == 'e' && htmlInlineStyleTag(name) {
				for i := len(stack) - 1; i >= 1; i-- {
					if stack[i].name == name {
						stack = stack[:i]
						break
					}
				}
				if name == "p" && emitActive() {
					materializeSingle()
					if text.Len() > 0 && !textEndsNewline {
						text.WriteByte('\n')
						textEndsNewline = true
						pendingSpace = false
					}
				}
			} else if kind == 't' {
				if !prevalidatedUTF8 && !utf8.Valid(dataBytes) {
					return nil, false, errors.New("HTML 单元格含无效 UTF-8 编码")
				}
				hasEntity := bytes.IndexByte(dataBytes, '&') >= 0
				if hasEntity {
					value := html.UnescapeString(string(dataBytes))
					if !chosenStyle && metadata != nil && strings.Trim(value, " \t\r\n\f") != "" {
						if len(stack) > 1 {
							chainKeyBuf = chainKeyBuf[:0]
							for _, stTok := range stack {
								chainKeyBuf = append(chainKeyBuf, stTok.name...)
								chainKeyBuf = append(chainKeyBuf, 2)
								chainKeyBuf = append(chainKeyBuf, stTok.data...)
								chainKeyBuf = append(chainKeyBuf, 3)
							}
							if id, ok := chainCache[string(chainKeyBuf)]; ok {
								cellStyle = id
							} else {
								cellStyle, err = resolveStyle(stack)
								if err != nil {
									return nil, false, err
								}
								if len(chainCache) < maxHTMLAttrCacheEntries {
									chainCache[string(chainKeyBuf)] = cellStyle
								}
							}
						}
						chosenStyle = true
					}
					if emitActive() {
						appendTextString(value)
					}
				} else {
					if !chosenStyle && metadata != nil && len(trimHTMLSpaceBytes(dataBytes)) > 0 {
						if len(stack) > 1 {
							chainKeyBuf = chainKeyBuf[:0]
							for _, stTok := range stack {
								chainKeyBuf = append(chainKeyBuf, stTok.name...)
								chainKeyBuf = append(chainKeyBuf, 2)
								chainKeyBuf = append(chainKeyBuf, stTok.data...)
								chainKeyBuf = append(chainKeyBuf, 3)
							}
							if id, ok := chainCache[string(chainKeyBuf)]; ok {
								cellStyle = id
							} else {
								cellStyle, err = resolveStyle(stack)
								if err != nil {
									return nil, false, err
								}
								if len(chainCache) < maxHTMLAttrCacheEntries {
									chainCache[string(chainKeyBuf)] = cellStyle
								}
							}
						}
						chosenStyle = true
					}
					if emitActive() {
						appendTextBytes(dataBytes)
					}
				}
			} else if kind == 's' && name == "br" && emitActive() {
				materializeSingle()
				text.WriteByte('\n')
				textEndsNewline = true
				pendingSpace = false
			}
			if text.Len()+len(singleText) > maxExternalCell {
				return nil, false, errors.New("HTML 单元格超过 8MB 安全上限")
			}
		}
	}
}

func htmlInlineStyleTag(name string) bool {
	switch name {
	case "p", "span", "b", "strong", "i", "em", "u", "s", "strike", "font", "div":
		return true
	}
	return false
}

func htmlLiteralValue(raw string) (string, bool) {
	if len(raw) < 3 || !strings.HasPrefix(raw, "=\"") || !strings.HasSuffix(raw, "\"") {
		return raw, false
	}
	inner := raw[2 : len(raw)-1]
	var value strings.Builder
	for i := 0; i < len(inner); i++ {
		if inner[i] == '"' {
			if i+1 >= len(inner) || inner[i+1] != '"' {
				return raw, false
			}
			i++
		}
		value.WriteByte(inner[i])
	}
	return value.String(), true
}

func htmlExternalCell(raw string, style, col int) externalCell {
	c := externalCell{Col: col, Raw: raw, Style: style, Type: 's'}
	if value, ok := htmlLiteralValue(raw); ok {
		c.Raw = value
		c.Formula = raw
		c.HasFormula = true
	}
	return c
}

func htmlExternalCellBytes(raw []byte, style, col int) externalCell {
	if len(raw) >= 3 && raw[0] == '=' && raw[1] == '"' && raw[len(raw)-1] == '"' {
		return htmlExternalCell(string(raw), style, col)
	}
	return externalCell{Col: col, RawBytes: raw, Style: style, Type: 's'}
}
