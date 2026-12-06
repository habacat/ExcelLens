package workbook

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"html"
	"io"
	"sort"
	"strconv"
	"strings"
	"sync"

	"excellens/internal/formats"
	"excellens/internal/rowindex"
)

var ioBuf1MPool = sync.Pool{
	New: func() any {
		b := make([]byte, 1<<20)
		return &b
	},
}

type countingReader struct {
	r io.Reader
	n int64
}

func (r *countingReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	r.n += int64(n)
	return n, err
}

type tagInfo struct {
	name        []byte
	closing     bool
	selfClosing bool
	valid       bool
}

func scanWorksheet(source io.Reader, total int64, cancel <-chan struct{}, progress func(done, total int64, stage string)) ([]RowOffset, map[string]SharedFormulaAnchor, string, int, int, error) {
	return scanWorksheetWithShared(source, total, cancel, progress, nil)
}

// scanWorksheetWithShared builds the *content* extent, not the styled extent.
// It deliberately ignores <c s="..."/> and empty v/t elements, including
// surrounding XML indentation. Shared-string references to blank strings are
// also excluded, without decoding a full XML tree for every cell.
func scanWorksheetWithShared(source io.Reader, total int64, cancel <-chan struct{}, progress func(done, total int64, stage string), shared []string) ([]RowOffset, map[string]SharedFormulaAnchor, string, int, int, error) {
	return scanWorksheetWithSharedHint(source, total, cancel, progress, shared, nil)
}

// The hyperlink tag offset is captured for free during the normal XML scan,
// avoiding an additional 500MB+ disk scan on initial viewport load.
func scanWorksheetWithSharedHint(source io.Reader, total int64, cancel <-chan struct{}, progress func(done, total int64, stage string), shared []string, hyperlinkStart *int64, layouts ...*SourceLayout) ([]RowOffset, map[string]SharedFormulaAnchor, string, int, int, error) {
	rows, _, anchors, dim, maxRow, maxCol, err := scanWorksheetToBuilder(source, total, cancel, progress, shared, hyperlinkStart, nil, layouts...)
	return rows, anchors, dim, maxRow, maxCol, err
}

func hasNonSpaceBytes(b []byte) bool {
	for _, c := range b {
		if c >= 0x80 {
			return len(bytes.TrimSpace(b)) > 0
		}
		if c > ' ' || (c != ' ' && c != '\t' && c != '\n' && c != '\v' && c != '\f' && c != '\r') {
			return true
		}
	}
	return false
}

func parseTrimmedNonNegativeInt(b []byte) (int, bool) {
	start, end := 0, len(b)
	for start < end && isXMLSpace(b[start]) {
		start++
	}
	for end > start && isXMLSpace(b[end-1]) {
		end--
	}
	if start >= end {
		return 0, false
	}
	n := 0
	const maxInt = int(^uint(0) >> 1)
	for i := start; i < end; i++ {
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

func scanWorksheetToBuilder(source io.Reader, total int64, cancel <-chan struct{}, progress func(done, total int64, stage string), shared []string, hyperlinkStart *int64, builder *rowindex.RowOffsetBuilder, layouts ...*SourceLayout) ([]RowOffset, int, map[string]SharedFormulaAnchor, string, int, int, error) {
	src := newReaderChunkSource(source, total)
	return scanWorksheetChunks(&src, total, cancel, progress, shared, hyperlinkStart, builder, nil, layouts...)
}

func scanWorksheetDirect(source io.Reader, total int64, cancel <-chan struct{}, progress func(done, total int64, stage string), shared []string, hyperlinkStart *int64, direct *directIndexBuilder, layouts ...*SourceLayout) ([]RowOffset, int, map[string]SharedFormulaAnchor, string, int, int, error) {
	src := newReaderChunkSource(source, total)
	return scanWorksheetChunks(&src, total, cancel, progress, shared, hyperlinkStart, nil, direct, layouts...)
}

type worksheetChunkSource struct {
	// Channel mode (3-stage pipeline in index.go): zero-copy slices into spoolChunk.data.
	ch    <-chan *spoolChunk
	free  chan<- *spoolChunk
	abort <-chan struct{}
	errFn func() error
	cur   *spoolChunk

	// Direct io.Reader mode (< 4 MiB, cached XML rebuilds, tests).
	r          io.Reader
	buf        []byte
	pooled     *[]byte
	eof        bool
	pendingErr error
}

func newReaderChunkSource(r io.Reader, sizeHint int64) worksheetChunkSource {
	bufSize := 1 << 20
	if sizeHint > 0 && sizeHint < int64(bufSize) {
		bufSize = max(64<<10, int(sizeHint)+64)
	}
	bp := ioBuf1MPool.Get().(*[]byte)
	return worksheetChunkSource{r: r, buf: (*bp)[:bufSize], pooled: bp}
}

func (s *worksheetChunkSource) release() {
	if s.cur != nil {
		c := s.cur
		s.cur = nil
		if c.refs.Add(-1) == 0 {
			s.free <- c
		}
	}
	if s.pooled != nil {
		bp := s.pooled
		s.pooled = nil
		s.buf = nil
		if cap(*bp) == 1<<20 {
			*bp = (*bp)[:1<<20]
			ioBuf1MPool.Put(bp)
		}
	}
}

func (s *worksheetChunkSource) nextChunk() ([]byte, error) {
	if s.ch != nil {
		s.release()
		select {
		case <-s.abort:
			return nil, errSpoolPipelineAborted
		default:
		}
		select {
		case <-s.abort:
			return nil, errSpoolPipelineAborted
		case c, ok := <-s.ch:
			if !ok {
				if err := s.errFn(); err != nil {
					return nil, err
				}
				return nil, io.EOF
			}
			s.cur = c
			return c.data, nil
		}
	}
	if s.pendingErr != nil {
		err := s.pendingErr
		s.pendingErr = nil
		return nil, err
	}
	if s.eof {
		return nil, io.EOF
	}
	// Fill a sizable chunk so the zero-copy slice fast loop stays hot even
	// when reading from a flate.Reader or small test reader.
	target := min(len(s.buf), 256<<10)
	total := 0
	for total < target {
		n, err := s.r.Read(s.buf[total:])
		total += n
		if err == io.EOF {
			s.eof = true
			break
		}
		if err != nil {
			if total > 0 {
				s.pendingErr = err
				return s.buf[:total], nil
			}
			return nil, err
		}
		if n == 0 {
			break
		}
	}
	if total == 0 {
		return nil, io.EOF
	}
	return s.buf[:total], nil
}

var (
	xmlCommentOpen = []byte("<!--")
	xmlCommentEnd  = []byte("-->")
	xmlCDATAOpen   = []byte("<![CDATA[")
	xmlCDATAHead   = []byte("[CDATA[")
	xmlCDATAEnd    = []byte("]]>")
	xmlPIEnd       = []byte("?>")
)

func isBytePrefixOf(b, target []byte) bool {
	if len(b) >= len(target) {
		return bytes.Equal(b[:len(target)], target)
	}
	return bytes.Equal(b, target[:len(b)])
}

func scanWorksheetChunks(src *worksheetChunkSource, total int64, cancel <-chan struct{}, progress func(done, total int64, stage string), shared []string, hyperlinkStart *int64, builder *rowindex.RowOffsetBuilder, direct *directIndexBuilder, layouts ...*SourceLayout) ([]RowOffset, int, map[string]SharedFormulaAnchor, string, int, int, error) {
	defer src.release()
	if cancel != nil {
		select {
		case <-cancel:
			return nil, 0, nil, "", 0, 0, errors.New("index cancelled")
		default:
		}
	}
	var layout *SourceLayout
	if len(layouts) > 0 {
		layout = layouts[0]
	}
	var sharedNonBlank []byte
	if len(shared) > 0 {
		sharedNonBlank = make([]byte, (len(shared)+7)>>3)
		for i, s := range shared {
			if strings.TrimSpace(s) != "" {
				sharedNonBlank[i>>3] |= 1 << (uint(i) & 7)
			}
		}
	}
	isSharedNonBlank := func(index int) bool {
		if len(shared) == 0 || index >= len(shared) {
			return true
		}
		return sharedNonBlank[index>>3]&(1<<(uint(index)&7)) != 0
	}

	var rows []RowOffset
	var batchBuf [4096]RowOffset
	var batch []RowOffset
	batchLastUsed := -1
	if builder != nil || direct != nil {
		batch = batchBuf[:0]
	} else {
		rows = make([]RowOffset, 0, 4096)
	}
	totalRows := 0
	usedRowCount := 0
	anchors := make(map[string]SharedFormulaAnchor)
	dimension := ""
	if direct != nil && direct.dimLenHint == nil {
		direct.dimLenHint = func() int { return len(dimension) }
	}
	maxRow, maxCol := 0, 0
	rowStart := int64(0)
	rowNumber := 0
	inRow := false
	rowHasPayload := false
	cellOpen := false
	cellColumn := 0
	cellPayload := false
	inCellValue := false
	inCellFormula := false
	cellDepth, inlineDepth, runDepth, valueDepth, formulaDepth := 0, 0, 0, 0, 0
	// Phonetic guidance / extension text must never count as a cell value.
	ignoredTextDepth := 0
	cellIsShared := false
	sharedValue := make([]byte, 0, 12)
	// A styled <c r="XFD1048576" s="17"/> is NOT used data.
	// Only formulas or nonempty cached/inline values extend the used range.
	currentCellRef := []byte(nil)
	anchorID := ""
	anchorRef := ""
	formulaText := make([]byte, 0, 128)
	inAnchorFormula := false
	lastProgress := int64(0)
	lastCancel := int64(0)
	// Reusable cross-chunk tag assembly buffer (only touched when a tag spans a chunk boundary).
	tagBuffer := make([]byte, 0, 256)
	var cellRefSmall [24]byte

	flushBatch := func() error {
		if len(batch) == 0 {
			return nil
		}
		var err error
		if direct != nil {
			err = direct.AppendBatchUsed(batch, batchLastUsed+1)
		} else if builder != nil {
			err = builder.AppendBatch(batch)
		}
		batch = batchBuf[:0]
		batchLastUsed = -1
		return err
	}

	emitRow := func(num int, start, end int64, hasPayload bool) error {
		totalRows++
		if num <= 0 {
			num = totalRows
		}
		if num > maxExcelRows || totalRows > maxExcelRows {
			return fmt.Errorf("工作表行号超出 Excel 上限：%d", num)
		}
		off := RowOffset{Number: num, Start: start, End: end}
		isUsed := hasPayload || num <= maxRow || (maxRow == 0 && num <= 1)
		if isUsed {
			usedRowCount = totalRows
		}
		if builder != nil || direct != nil {
			if isUsed {
				batchLastUsed = len(batch)
			}
			batch = append(batch, off)
			if len(batch) == len(batchBuf) {
				if err := flushBatch(); err != nil {
					return err
				}
				if cancel != nil {
					select {
					case <-cancel:
						return errors.New("index cancelled")
					default:
					}
				}
			}
		} else {
			rows = append(rows, off)
			if cancel != nil && totalRows&4095 == 0 {
				select {
				case <-cancel:
					return errors.New("index cancelled")
				default:
				}
			}
		}
		return nil
	}

	finishSharedValue := func() {
		if cellOpen && cellIsShared && len(sharedValue) > 0 {
			index, ok := parseTrimmedNonNegativeInt(sharedValue)
			if !ok || isSharedNonBlank(index) {
				cellPayload = true
			}
		}
	}

	canSkipInRowLayout := func() bool {
		return layout != nil && layout.capture != nil && layout.capture.root && layout.capture.extDepth == 0 && (layout.catalogue == nil || !layout.catalogue.rootClosed)
	}

	var chunk []byte
	var chunkBase int64
	pos := 0

	loadNextChunk := func() error {
		chunkBase += int64(len(chunk))
		next, err := src.nextChunk()
		if err != nil {
			chunk = nil
			pos = 0
			return err
		}
		chunk = next
		pos = 0
		if progress != nil && chunkBase-lastProgress >= 8<<20 {
			progress(chunkBase, total, "正在解压工作表并建立行索引")
			lastProgress = chunkBase
		}
		if cancel != nil && chunkBase-lastCancel >= 4<<20 {
			lastCancel = chunkBase
			select {
			case <-cancel:
				return errors.New("index cancelled")
			default:
			}
		}
		return nil
	}

	readTagUntilSequence := func(ending []byte, minLen int) ([]byte, int64, error) {
		el := len(ending)
		for {
			if len(tagBuffer) > maxWorksheetTagBytes {
				return nil, 0, errors.New("读取 XML 标签失败：XML 标签超过 8 MB 安全上限")
			}
			if pos >= len(chunk) {
				if err := loadNextChunk(); err != nil {
					return nil, 0, fmt.Errorf("读取 XML 标签失败：%w", err)
				}
			}
			// Advance byte-by-byte across the chunk seam (and while len(tagBuffer) < minLen-el)
			// so multi-byte delimiters split across chunks and minLen are handled exactly.
			seamBudget := max(el-1, minLen-len(tagBuffer))
			for seamBudget > 0 && pos < len(chunk) {
				if len(tagBuffer) >= maxWorksheetTagBytes {
					return nil, 0, errors.New("读取 XML 标签失败：XML 标签超过 8 MB 安全上限")
				}
				tagBuffer = append(tagBuffer, chunk[pos])
				pos++
				seamBudget--
				if len(tagBuffer) >= minLen && bytes.HasSuffix(tagBuffer, ending) {
					return tagBuffer, chunkBase + int64(pos), nil
				}
			}
			if pos >= len(chunk) {
				continue
			}
			if k := bytes.Index(chunk[pos:], ending); k >= 0 {
				need := k + el
				if len(tagBuffer)+need > maxWorksheetTagBytes {
					return nil, 0, errors.New("读取 XML 标签失败：XML 标签超过 8 MB 安全上限")
				}
				tagBuffer = append(tagBuffer, chunk[pos:pos+need]...)
				pos += need
				return tagBuffer, chunkBase + int64(pos), nil
			}
			if len(tagBuffer)+len(chunk)-pos > maxWorksheetTagBytes {
				return nil, 0, errors.New("读取 XML 标签失败：XML 标签超过 8 MB 安全上限")
			}
			tagBuffer = append(tagBuffer, chunk[pos:]...)
			pos = len(chunk)
		}
	}

	readQuotedTagTail := func() ([]byte, int64, error) {
		var quote byte
		for i := 1; i < len(tagBuffer); i++ {
			ch := tagBuffer[i]
			if quote != 0 {
				if ch == quote {
					quote = 0
				}
			} else if ch == '\'' || ch == '"' {
				quote = ch
			} else if ch == '>' {
				return tagBuffer[:i+1], chunkBase + int64(pos), nil
			}
		}
		for {
			if pos >= len(chunk) {
				if err := loadNextChunk(); err != nil {
					return nil, 0, fmt.Errorf("读取 XML 标签失败：%w", err)
				}
			}
			for i := pos; i < len(chunk); i++ {
				ch := chunk[i]
				if quote != 0 {
					if ch == quote {
						quote = 0
					}
					continue
				}
				if ch == '\'' || ch == '"' {
					quote = ch
					continue
				}
				if ch == '>' {
					need := i + 1 - pos
					if len(tagBuffer)+need > maxWorksheetTagBytes {
						return nil, 0, errors.New("读取 XML 标签失败：XML 标签超过 8 MB 安全上限")
					}
					tagBuffer = append(tagBuffer, chunk[pos:i+1]...)
					pos = i + 1
					return tagBuffer, chunkBase + int64(pos), nil
				}
			}
			if len(tagBuffer)+len(chunk)-pos > maxWorksheetTagBytes {
				return nil, 0, errors.New("读取 XML 标签失败：XML 标签超过 8 MB 安全上限")
			}
			tagBuffer = append(tagBuffer, chunk[pos:]...)
			pos = len(chunk)
		}
	}

	readTagFromChunks := func() ([]byte, int64, int64, error) {
		tagStart := chunkBase + int64(pos)
		if pos+1 < len(chunk) {
			first := chunk[pos+1]
			if first != '!' && first != '?' {
				if end := fastTagEnd(chunk, pos); end >= 0 {
					if end+1-pos > maxWorksheetTagBytes {
						return nil, 0, 0, errors.New("读取 XML 标签失败：XML 标签超过 8 MB 安全上限")
					}
					tag := chunk[pos : end+1]
					pos = end + 1
					return tag, tagStart, chunkBase + int64(pos), nil
				}
			} else if first == '?' {
				if pos+2 < len(chunk) {
					if k := bytes.Index(chunk[pos+2:], xmlPIEnd); k >= 0 {
						end := pos + 2 + k + len(xmlPIEnd)
						if end-pos > maxWorksheetTagBytes {
							return nil, 0, 0, errors.New("读取 XML 标签失败：XML 标签超过 8 MB 安全上限")
						}
						tag := chunk[pos:end]
						pos = end
						return tag, tagStart, chunkBase + int64(pos), nil
					}
				}
			} else if pos+9 <= len(chunk) {
				if chunk[pos+2] == '-' && chunk[pos+3] == '-' {
					if k := bytes.Index(chunk[pos+4:], xmlCommentEnd); k >= 0 {
						end := pos + 4 + k + len(xmlCommentEnd)
						if end-pos > maxWorksheetTagBytes {
							return nil, 0, 0, errors.New("读取 XML 标签失败：XML 标签超过 8 MB 安全上限")
						}
						tag := chunk[pos:end]
						pos = end
						return tag, tagStart, chunkBase + int64(pos), nil
					}
				} else if bytes.Equal(chunk[pos+2:pos+9], xmlCDATAHead) {
					if k := bytes.Index(chunk[pos+9:], xmlCDATAEnd); k >= 0 {
						end := pos + 9 + k + len(xmlCDATAEnd)
						if end-pos > maxWorksheetTagBytes {
							return nil, 0, 0, errors.New("读取 XML 标签失败：XML 标签超过 8 MB 安全上限")
						}
						tag := chunk[pos:end]
						pos = end
						return tag, tagStart, chunkBase + int64(pos), nil
					}
				} else if end := fastTagEnd(chunk, pos); end >= 0 {
					if end+1-pos > maxWorksheetTagBytes {
						return nil, 0, 0, errors.New("读取 XML 标签失败：XML 标签超过 8 MB 安全上限")
					}
					tag := chunk[pos : end+1]
					pos = end + 1
					return tag, tagStart, chunkBase + int64(pos), nil
				}
			}
		}

		// Cross-chunk tag assembly.
		tagBuffer = append(tagBuffer[:0], chunk[pos])
		pos++
		if pos >= len(chunk) {
			if err := loadNextChunk(); err != nil {
				return nil, 0, 0, fmt.Errorf("读取 XML 标签失败：%w", err)
			}
		}
		first := chunk[pos]
		tagBuffer = append(tagBuffer, first)
		pos++
		if first == '?' {
			tag, endOff, err := readTagUntilSequence(xmlPIEnd, len("<?")+len(xmlPIEnd))
			return tag, tagStart, endOff, err
		}
		if first == '!' {
			for (len(tagBuffer) < len(xmlCommentOpen) && isBytePrefixOf(tagBuffer, xmlCommentOpen)) ||
				(len(tagBuffer) < len(xmlCDATAOpen) && isBytePrefixOf(tagBuffer, xmlCDATAOpen)) {
				if pos >= len(chunk) {
					if err := loadNextChunk(); err != nil {
						return nil, 0, 0, fmt.Errorf("读取 XML 标签失败：%w", err)
					}
				}
				c := chunk[pos]
				tagBuffer = append(tagBuffer, c)
				pos++
				if c == '>' && !isBytePrefixOf(tagBuffer, xmlCommentOpen) && !isBytePrefixOf(tagBuffer, xmlCDATAOpen) {
					return tagBuffer, tagStart, chunkBase + int64(pos), nil
				}
			}
			if bytes.Equal(tagBuffer, xmlCommentOpen) {
				tag, endOff, err := readTagUntilSequence(xmlCommentEnd, len(xmlCommentOpen)+len(xmlCommentEnd))
				return tag, tagStart, endOff, err
			}
			if bytes.Equal(tagBuffer, xmlCDATAOpen) {
				tag, endOff, err := readTagUntilSequence(xmlCDATAEnd, len(xmlCDATAOpen)+len(xmlCDATAEnd))
				return tag, tagStart, endOff, err
			}
		}
		tag, endOff, err := readQuotedTagTail()
		return tag, tagStart, endOff, err
	}

	processTextPart := func(textPart []byte) error {
		if len(textPart) == 0 {
			return nil
		}
		if layout != nil && layout.catalogue != nil && layout.catalogue.rootClosed && hasNonSpaceBytes(textPart) {
			layout.catalogue.notice = "工作表根结束后含无效文字，表声明未确认"
		}
		if cellOpen && inCellValue && cellDepth == valueDepth && hasNonSpaceBytes(textPart) {
			if cellIsShared {
				// Shared-string indexes are tiny. Do not buffer hostile
				// arbitrarily long XML text into memory.
				if len(sharedValue)+len(textPart) > 32 {
					cellPayload = true
				} else {
					sharedValue = append(sharedValue, textPart...)
				}
			} else {
				cellPayload = true
			}
		}
		if cellOpen && inCellFormula && cellDepth == formulaDepth && hasNonSpaceBytes(textPart) {
			cellPayload = true
		}
		if inAnchorFormula && cellDepth == formulaDepth {
			if len(formulaText)+len(textPart) > 1<<20 {
				return errors.New("共享公式超过 1 MB 安全上限")
			}
			formulaText = append(formulaText, textPart...)
		}
		return nil
	}

	for {
		if pos >= len(chunk) {
			err := loadNextChunk()
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, 0, nil, "", 0, 0, err
			}
		}

		// Fused zero-copy fast loop for standard <row> / <c><v>...</v></c> /
		// <c><is><t>...</t></is></c> / </row> inside <sheetData>.
		for !cellOpen && ignoredTextDepth == 0 && pos < len(chunk) &&
			(layout == nil || (layout.capture != nil && layout.capture.root && layout.capture.extDepth == 0 && layout.capture.container == "sheetData" && (layout.catalogue == nil || !layout.catalogue.rootClosed))) {
			if !inRow {
				if layout != nil && layout.capture.depth != 2 {
					break
				}
				wsPos := pos
				for wsPos < len(chunk) && isXMLSpace(chunk[wsPos]) {
					wsPos++
				}
				if wsPos >= len(chunk) {
					pos = wsPos
					break
				}
				if chunk[wsPos] != '<' || wsPos+5 >= len(chunk) ||
					chunk[wsPos+1] != 'r' || chunk[wsPos+2] != 'o' || chunk[wsPos+3] != 'w' ||
					(chunk[wsPos+4] != ' ' && chunk[wsPos+4] != '>') {
					pos = wsPos
					break
				}
				tagEnd := fastTagEnd(chunk, wsPos)
				if tagEnd < 0 || chunk[tagEnd-1] == '/' || isXMLSpace(chunk[tagEnd-1]) {
					pos = wsPos
					break
				}
				parsedRowNum := 0
				fastRowAttr := false
				if chunk[wsPos+4] == ' ' && wsPos+9 <= tagEnd &&
					chunk[wsPos+5] == 'r' && chunk[wsPos+6] == '=' && chunk[wsPos+7] == '"' {
					k := wsPos + 8
					n := 0
					for k < tagEnd && chunk[k] >= '0' && chunk[k] <= '9' {
						n = n*10 + int(chunk[k]-'0')
						if n > maxExcelRows {
							n = 0
							break
						}
						k++
					}
					if k > wsPos+8 && k == tagEnd-1 && chunk[k] == '"' && n > 0 {
						parsedRowNum = n
						fastRowAttr = true
					}
				}
				if !fastRowAttr {
					tag := chunk[wsPos : tagEnd+1]
					rowRVal, rowHtVal, rowHiddenVal, rowOutlineVal, rowCollapsedVal := parseRowTagAttributes(tag)
					parsedRowNum = parsePositiveIntBytes(rowRVal)
					if parsedRowNum <= 0 {
						parsedRowNum = totalRows + 1
					}
					if layout != nil && parsedRowNum > 0 && parsedRowNum <= formats.ExcelRows &&
						(len(rowHtVal) > 0 || len(rowHiddenVal) > 0 || len(rowOutlineVal) > 0 || len(rowCollapsedVal) > 0) {
						layout.captureRowAttrs(parsedRowNum, rowHtVal, rowHiddenVal, rowOutlineVal, rowCollapsedVal)
					}
				}
				if layout != nil {
					layout.capture.depth++
				}
				inRow = true
				rowStart = chunkBase + int64(wsPos)
				rowNumber = parsedRowNum
				rowHasPayload = false
				cellColumn = 0
				pos = tagEnd + 1
			}

			// Inside <row ...>: scan standard cells until </row> or complex markup.
			if layout != nil && layout.capture.depth != 3 {
				break
			}
			brokeComplex := false
			for pos < len(chunk) {
				for pos < len(chunk) && isXMLSpace(chunk[pos]) {
					pos++
				}
				if pos >= len(chunk) {
					break
				}
				if chunk[pos] != '<' || pos+2 >= len(chunk) {
					brokeComplex = true
					break
				}
				b1 := chunk[pos+1]
				if b1 == 'c' {
					b2 := chunk[pos+2]
					if b2 != ' ' && b2 != '>' && b2 != '/' {
						brokeComplex = true
						break
					}
					tagEnd, refAttr, typeAttr, _ := readCellStart(chunk, pos)
					if tagEnd < 0 || isXMLSpace(chunk[tagEnd-1]) {
						brokeComplex = true
						break
					}

					parsedCol := parseColumnBytes(refAttr)
					if chunk[tagEnd-1] == '/' {
						if parsedCol > 0 {
							cellColumn = parsedCol
						} else {
							cellColumn++
						}
						pos = tagEnd + 1
						continue
					}
					b := tagEnd + 1
					if b+11 <= len(chunk) && chunk[b] == '<' && chunk[b+1] == 'v' && chunk[b+2] == '>' {
						valStart := b + 3
						lt := bytes.IndexByte(chunk[valStart:], '<')
						if lt >= 0 && valStart+lt+len(fastVCloseCClose) <= len(chunk) &&
							bytes.Equal(chunk[valStart+lt:valStart+lt+len(fastVCloseCClose)], fastVCloseCClose) {
							if parsedCol > 0 {
								cellColumn = parsedCol
							} else {
								cellColumn++
							}
							val := chunk[valStart : valStart+lt]
							var payload bool
							if len(typeAttr) == 1 && typeAttr[0] == 's' {
								if hasNonSpaceBytes(val) {
									if len(val) > 32 {
										payload = true
									} else {
										idx, ok := parseTrimmedNonNegativeInt(val)
										payload = !ok || isSharedNonBlank(idx)
									}
								}
							} else {
								payload = hasNonSpaceBytes(val)
							}
							if payload {
								rowHasPayload = true
								if rowNumber > maxRow {
									maxRow = rowNumber
								}
								if cellColumn > maxCol {
									maxCol = cellColumn
								}
							}
							pos = valStart + lt + len(fastVCloseCClose)
							continue
						}
					}
					if (len(typeAttr) != 1 || typeAttr[0] != 's') &&
						b+20 <= len(chunk) && bytes.Equal(chunk[b:b+len(fastIsTOpen)], fastIsTOpen) {
						valStart := b + len(fastIsTOpen)
						lt := bytes.IndexByte(chunk[valStart:], '<')
						if lt >= 0 && valStart+lt+len(fastTCloseIsCloseCClose) <= len(chunk) &&
							bytes.Equal(chunk[valStart+lt:valStart+lt+len(fastTCloseIsCloseCClose)], fastTCloseIsCloseCClose) {
							if parsedCol > 0 {
								cellColumn = parsedCol
							} else {
								cellColumn++
							}
							if hasNonSpaceBytes(chunk[valStart : valStart+lt]) {
								rowHasPayload = true
								if rowNumber > maxRow {
									maxRow = rowNumber
								}
								if cellColumn > maxCol {
									maxCol = cellColumn
								}
							}
							pos = valStart + lt + len(fastTCloseIsCloseCClose)
							continue
						}
					}
					brokeComplex = true
					break
				}
				if b1 == '/' && pos+6 <= len(chunk) &&
					chunk[pos+2] == 'r' && chunk[pos+3] == 'o' && chunk[pos+4] == 'w' && chunk[pos+5] == '>' {
					endOffset := chunkBase + int64(pos+6)
					if layout != nil {
						layout.capture.depth--
					}
					if err := emitRow(rowNumber, rowStart, endOffset, rowHasPayload); err != nil {
						return nil, 0, nil, "", 0, 0, err
					}
					inRow = false
					rowNumber = 0
					rowHasPayload = false
					currentCellRef = nil
					pos += 6
					break
				}
				brokeComplex = true
				break
			}
			if brokeComplex {
				break
			}
		}

		if pos >= len(chunk) {
			continue
		}

		lt := bytes.IndexByte(chunk[pos:], '<')
		if lt < 0 {
			if err := processTextPart(chunk[pos:]); err != nil {
				return nil, 0, nil, "", 0, 0, err
			}
			pos = len(chunk)
			continue
		}
		if lt > 0 {
			if err := processTextPart(chunk[pos : pos+lt]); err != nil {
				return nil, 0, nil, "", 0, 0, err
			}
			pos += lt
		}

		tag, tagStart, tagEndOffset, err := readTagFromChunks()
		if err != nil {
			return nil, 0, nil, "", 0, 0, err
		}
		handledFast := false
		if inRow && len(tag) >= 3 && tag[1] != '!' && tag[1] != '?' {
			switch tag[1] {
			case 'v':
				if len(tag) == 3 && tag[2] == '>' {
					if layout != nil {
						if canSkipInRowLayout() {
							layout.capture.depth++
						} else {
							layout.captureMetadataToken(tag, tagInfo{name: tag[1:2], valid: true}, tagStart, tagEndOffset, 0)
						}
					}
					if cellOpen {
						depth := cellDepth + 1
						cellDepth = depth
						if depth == 2 {
							inCellValue = ignoredTextDepth == 0
							if inCellValue {
								valueDepth = 2
							}
						}
					}
					handledFast = true
				}
			case 'c':
				if (tag[2] == ' ' || tag[2] == '>' || tag[2] == '/') && !isXMLSpace(tag[len(tag)-2]) {
					selfClosing := tag[len(tag)-2] == '/'
					if layout != nil {
						if canSkipInRowLayout() {
							if !selfClosing {
								layout.capture.depth++
							}
						} else {
							layout.captureMetadataToken(tag, tagInfo{name: tag[1:2], selfClosing: selfClosing, valid: true}, tagStart, tagEndOffset, 0)
						}
					}
					if cellOpen {
						if !selfClosing {
							cellDepth++
						}
					} else if ignoredTextDepth == 0 {
						refAttr, typeAttr, _ := xmlCellAttributes(tag)
						currentCellRef = append(cellRefSmall[:0], refAttr...)
						parsedCol := parseColumnBytes(currentCellRef)
						if parsedCol > 0 {
							cellColumn = parsedCol
						} else {
							cellColumn++
						}
						cellOpen = !selfClosing
						cellDepth, inlineDepth, runDepth, valueDepth, formulaDepth = 1, 0, 0, 0, 0
						cellPayload = false
						inCellValue = false
						inCellFormula = false
						cellIsShared = len(typeAttr) == 1 && typeAttr[0] == 's'
						sharedValue = sharedValue[:0]
					}
					handledFast = true
				}
			case 't':
				if len(tag) == 3 && tag[2] == '>' {
					if layout != nil {
						if canSkipInRowLayout() {
							layout.capture.depth++
						} else {
							layout.captureMetadataToken(tag, tagInfo{name: tag[1:2], valid: true}, tagStart, tagEndOffset, 0)
						}
					}
					if cellOpen {
						depth := cellDepth + 1
						cellDepth = depth
						if inlineDepth > 0 && (depth == inlineDepth+1 || runDepth > 0 && depth == runDepth+1) {
							inCellValue = ignoredTextDepth == 0
							if inCellValue {
								valueDepth = depth
							}
						}
					}
					handledFast = true
				}
			case 'i':
				if len(tag) == 4 && tag[2] == 's' && tag[3] == '>' {
					if layout != nil {
						if canSkipInRowLayout() {
							layout.capture.depth++
						} else {
							layout.captureMetadataToken(tag, tagInfo{name: tag[1:3], valid: true}, tagStart, tagEndOffset, 0)
						}
					}
					if cellOpen {
						depth := cellDepth + 1
						cellDepth = depth
						if depth == 2 {
							inlineDepth = 2
						}
					}
					handledFast = true
				}
			case '/':
				switch len(tag) {
				case 4:
					if tag[3] == '>' {
						switch tag[2] {
						case 'v':
							if layout != nil {
								if canSkipInRowLayout() && layout.capture.depth >= 4 {
									layout.capture.depth--
								} else {
									layout.captureMetadataToken(tag, tagInfo{name: tag[2:3], closing: true, valid: true}, tagStart, tagEndOffset, 0)
								}
							}
							if cellOpen {
								depth := cellDepth
								if cellDepth > 1 {
									cellDepth--
								}
								if depth == valueDepth {
									finishSharedValue()
									inCellValue = false
									valueDepth = 0
								}
							}
							handledFast = true
						case 'c':
							if layout != nil {
								if canSkipInRowLayout() && layout.capture.depth >= 4 {
									layout.capture.depth--
								} else {
									layout.captureMetadataToken(tag, tagInfo{name: tag[2:3], closing: true, valid: true}, tagStart, tagEndOffset, 0)
								}
							}
							if cellOpen {
								depth := cellDepth
								if cellDepth > 1 {
									cellDepth--
								}
								if depth == 1 {
									if cellPayload {
										rowHasPayload = true
										if rowNumber > maxRow {
											maxRow = rowNumber
										}
										if cellColumn > maxCol {
											maxCol = cellColumn
										}
									}
									cellOpen = false
									cellDepth, inlineDepth, runDepth, valueDepth, formulaDepth = 0, 0, 0, 0, 0
									inCellValue = false
									inCellFormula = false
									cellIsShared = false
									currentCellRef = nil
								}
							}
							handledFast = true
						case 't':
							if layout != nil {
								if canSkipInRowLayout() && layout.capture.depth >= 4 {
									layout.capture.depth--
								} else {
									layout.captureMetadataToken(tag, tagInfo{name: tag[2:3], closing: true, valid: true}, tagStart, tagEndOffset, 0)
								}
							}
							if cellOpen {
								depth := cellDepth
								if cellDepth > 1 {
									cellDepth--
								}
								if depth == valueDepth {
									inCellValue = false
									valueDepth = 0
								}
							}
							handledFast = true
						}
					}
				case 5:
					if tag[2] == 'i' && tag[3] == 's' && tag[4] == '>' {
						if layout != nil {
							if canSkipInRowLayout() && layout.capture.depth >= 4 {
								layout.capture.depth--
							} else {
								layout.captureMetadataToken(tag, tagInfo{name: tag[2:4], closing: true, valid: true}, tagStart, tagEndOffset, 0)
							}
						}
						if cellOpen {
							depth := cellDepth
							if cellDepth > 1 {
								cellDepth--
							}
							if depth == inlineDepth {
								inlineDepth, runDepth = 0, 0
							}
						}
						handledFast = true
					}
				case 6:
					if tag[2] == 'r' && tag[3] == 'o' && tag[4] == 'w' && tag[5] == '>' {
						if layout != nil {
							if canSkipInRowLayout() && layout.capture.depth == 3 {
								layout.capture.depth--
							} else {
								layout.captureMetadataToken(tag, tagInfo{name: tag[2:5], closing: true, valid: true}, tagStart, tagEndOffset, 0)
							}
						}
						if err := emitRow(rowNumber, rowStart, tagEndOffset, rowHasPayload); err != nil {
							return nil, 0, nil, "", 0, 0, err
						}
						inRow = false
						rowNumber = 0
						rowHasPayload = false
						currentCellRef = nil
						handledFast = true
					}
				}
			}
		}
		if !handledFast {
			// CDATA inside a value/formula is character data, not a
			// structural XML tag. Without this branch a valid cell whose
			// only contents are CDATA can disappear from used-range indexes.
			if len(tag) >= 12 && tag[1] == '!' && bytes.HasPrefix(tag, xmlCDATAOpen) && bytes.HasSuffix(tag, xmlCDATAEnd) {
				content := tag[len(xmlCDATAOpen) : len(tag)-len(xmlCDATAEnd)]
				if cellOpen && inCellValue && cellDepth == valueDepth && hasNonSpaceBytes(content) {
					if cellIsShared && len(sharedValue)+len(content) <= 32 {
						sharedValue = append(sharedValue, content...)
					} else {
						cellPayload = true
					}
				}
				if cellOpen && inCellFormula && cellDepth == formulaDepth && hasNonSpaceBytes(content) {
					cellPayload = true
				}
				if inAnchorFormula && cellDepth == formulaDepth {
					if len(formulaText)+len(content) > 1<<20 {
						return nil, 0, nil, "", 0, 0, errors.New("共享公式超过 1 MB 安全上限")
					}
					formulaText = append(formulaText, content...)
				}
			}
			info := inspectXMLTag(tag)
			var rowRVal, rowHtVal, rowHiddenVal, rowOutlineVal, rowCollapsedVal []byte
			rowOpen := info.valid && !info.closing && string(info.name) == "row"
			parsedRowNum := 0
			if rowOpen {
				rowRVal, rowHtVal, rowHiddenVal, rowOutlineVal, rowCollapsedVal = parseRowTagAttributes(tag)
				parsedRowNum = parsePositiveIntBytes(rowRVal)
				if parsedRowNum <= 0 {
					parsedRowNum = totalRows + 1
				}
			}
			if layout != nil && info.valid {
				if rowOpen {
					layout.captureRowToken(tag, info, tagStart, tagEndOffset, parsedRowNum, rowHtVal, rowHiddenVal, rowOutlineVal, rowCollapsedVal)
				} else if inRow && canSkipInRowLayout() && ((!info.closing && layout.capture.depth >= 3) || (info.closing && layout.capture.depth >= 4)) {
					if info.closing {
						layout.capture.depth--
					} else if !info.selfClosing {
						layout.capture.depth++
					}
				} else {
					layout.captureMetadataToken(tag, info, tagStart, tagEndOffset, 0)
				}
			}
			if info.valid && !info.closing && hyperlinkStart != nil &&
				string(info.name) == "hyperlinks" && *hyperlinkStart == -1 {
				*hyperlinkStart = tagStart
			}
			if info.valid {
				depth := 0
				if cellOpen {
					if info.closing {
						depth = cellDepth
						if cellDepth > 1 {
							cellDepth--
						}
					} else {
						depth = cellDepth + 1
						if !info.selfClosing {
							cellDepth = depth
						}
					}
				}
				if info.closing {
					if string(info.name) == "r" && depth == runDepth {
						runDepth = 0
					}
					if string(info.name) == "is" && depth == inlineDepth {
						inlineDepth, runDepth = 0, 0
					}
					if (string(info.name) == "rPh" || string(info.name) == "extLst") && ignoredTextDepth > 0 {
						ignoredTextDepth--
					}
					switch {
					case string(info.name) == "f" && depth == formulaDepth:
						inCellFormula = false
						if inAnchorFormula && anchorID != "" {
							formula := strings.TrimSpace(html.UnescapeString(string(formulaText)))
							if len(formulaText) > 1<<20 {
								return nil, 0, nil, "", 0, 0, errors.New("共享公式超过 1 MB 安全上限")
							}
							if formula != "" {
								anchors[anchorID] = SharedFormulaAnchor{Ref: anchorRef, Formula: formula}
							}
						}
						inAnchorFormula = false
						formulaDepth = 0
						anchorID, anchorRef = "", ""
						formulaText = formulaText[:0]
					case (string(info.name) == "v" || string(info.name) == "t") && depth == valueDepth:
						if string(info.name) == "v" {
							finishSharedValue()
						}
						// Whitespace *after* </v> but before </c> must not turn
						// a styled blank into a used cell.
						inCellValue = false
						valueDepth = 0
					case string(info.name) == "c" && depth == 1:
						if cellOpen && cellPayload {
							rowHasPayload = true
							if rowNumber > maxRow {
								maxRow = rowNumber
							}
							if cellColumn > maxCol {
								maxCol = cellColumn
							}
						}
						cellOpen = false
						cellDepth, inlineDepth, runDepth, valueDepth, formulaDepth = 0, 0, 0, 0, 0
						inCellValue = false
						inCellFormula = false
						cellIsShared = false
						currentCellRef = nil
					case string(info.name) == "row":
						if !inRow {
							return nil, 0, nil, "", 0, 0, errors.New("发现未匹配的工作表行结束标签")
						}
						if err := emitRow(rowNumber, rowStart, tagEndOffset, rowHasPayload); err != nil {
							return nil, 0, nil, "", 0, 0, err
						}
						inRow = false
						rowNumber = 0
						rowHasPayload = false
						currentCellRef = nil
					}
				} else {
					switch {
					case string(info.name) == "dimension":
						if ref := xmlAttribute(tag, "ref"); len(ref) > 0 {
							dimension = html.UnescapeString(string(ref))
						}
					case rowOpen:
						if inRow {
							return nil, 0, nil, "", 0, 0, errors.New("工作表行标签嵌套，XML 结构异常")
						}
						inRow = !info.selfClosing
						rowStart = tagStart
						rowNumber = parsedRowNum
						rowHasPayload = false
						cellColumn = 0
						if info.selfClosing {
							if err := emitRow(rowNumber, rowStart, tagEndOffset, false); err != nil {
								return nil, 0, nil, "", 0, 0, err
							}
							rowNumber = 0
						}
					case string(info.name) == "rPh" || string(info.name) == "extLst":
						if !info.selfClosing {
							ignoredTextDepth++
						}
					case string(info.name) == "c" && inRow && !cellOpen && ignoredTextDepth == 0:
						refAttr, typeAttr, _ := xmlCellAttributes(tag)
						currentCellRef = append(cellRefSmall[:0], refAttr...)
						parsedCol := parseColumnBytes(currentCellRef)
						if parsedCol > 0 {
							cellColumn = parsedCol
						} else {
							cellColumn++ // valid OOXML may omit the cell address
						}
						cellOpen = !info.selfClosing
						cellDepth, inlineDepth, runDepth, valueDepth, formulaDepth = 1, 0, 0, 0, 0
						cellPayload = false
						inCellValue = false
						inCellFormula = false
						cellIsShared = len(typeAttr) == 1 && typeAttr[0] == 's'
						sharedValue = sharedValue[:0]
					case string(info.name) == "is" && cellOpen && depth == 2 && !info.selfClosing:
						inlineDepth = depth
					case string(info.name) == "r" && inlineDepth > 0 && depth == inlineDepth+1 && !info.selfClosing:
						runDepth = depth
					case cellOpen && ((string(info.name) == "v" && depth == 2) || (string(info.name) == "t" && inlineDepth > 0 && (depth == inlineDepth+1 || runDepth > 0 && depth == runDepth+1))):
						inCellValue = !info.selfClosing && ignoredTextDepth == 0
						if inCellValue {
							valueDepth = depth
						}
					case string(info.name) == "f" && cellOpen && depth == 2:
						// A shared-formula follower often has no formula text,
						// but it still represents a real, nonempty formula.
						fType := string(xmlAttribute(tag, "t"))
						if fType == "shared" || fType == "array" || fType == "dataTable" {
							cellPayload = true
						}
						inCellFormula = !info.selfClosing
						if inCellFormula {
							formulaDepth = depth
						}
						if fType == "shared" {
							id := string(xmlAttribute(tag, "si"))
							ref := xmlAttribute(tag, "ref")
							if id != "" && len(ref) > 0 && !info.selfClosing {
								anchorID = id
								if len(currentCellRef) > 0 {
									anchorRef = string(currentCellRef)
								} else if cellColumn > 0 && rowNumber > 0 {
									anchorRef = ColumnName(cellColumn) + strconv.Itoa(rowNumber)
								} else {
									anchorRef = ""
								}
								inAnchorFormula = true
								formulaText = formulaText[:0]
							}
						}
					}
				}
			}
		}
	}
	if inRow {
		return nil, 0, nil, "", 0, 0, errors.New("工作表 XML 在行数据中意外结束")
	}
	if maxRow == 0 {
		maxRow = 1
	}
	if maxCol == 0 {
		maxCol = 1
	}
	if builder != nil || direct != nil {
		if err := flushBatch(); err != nil {
			return nil, 0, nil, "", 0, 0, err
		}
		if direct != nil {
			if err := direct.Finish(); err != nil {
				return nil, 0, nil, "", 0, 0, err
			}
		} else if err := builder.Finish(); err != nil {
			return nil, 0, nil, "", 0, 0, err
		}
	} else {
		// Formatting-only rows after the last content row must not keep the
		// viewport, auto-filters or searches scrolling for empty rows forever.
		end := sort.Search(len(rows), func(i int) bool { return rows[i].Number > maxRow })
		rows = rows[:end]
		usedRowCount = len(rows)
	}
	if layout != nil {
		layout.finishMetadataCapture()
	}
	return rows, usedRowCount, anchors, dimension, maxRow, maxCol, nil
}

// maxWorksheetTagBytes bounds memory even when a malformed or adversarial
// workbook omits the closing >. Legitimate OOXML cell tags are tiny; long
// inline strings are consumed by ReadSlice and do not count as a tag.
const maxWorksheetTagBytes = 8 << 20

// readXMLTag consumes a tag as buffered spans rather than issuing a ReadByte
// syscall-like method dispatch for every byte. A bare '>' is a terminator only
// when outside a quoted attribute; CDATA/comments retain the strict sentinel
// reader below. The destination is reused across tags and never aliases bufio's
// transient internal buffer, so callers can safely inspect the tag afterward.
func readXMLTag(reader *bufio.Reader, reuse []byte) ([]byte, error) {
	tag := append(reuse[:0], '<')
	first, err := reader.ReadByte()
	if err != nil {
		return tag, err
	}
	tag = append(tag, first)
	if first == '!' {
		if peek, _ := reader.Peek(2); bytes.Equal(peek, []byte("--")) {
			_, _ = reader.Discard(2)
			tag = append(tag, '-', '-')
			return readUntilSequence(reader, tag, []byte("-->"))
		}
		if peek, _ := reader.Peek(7); bytes.Equal(peek, []byte("[CDATA[")) {
			_, _ = reader.Discard(7)
			tag = append(tag, []byte("[CDATA[")...)
			return readUntilSequence(reader, tag, []byte("]]>"))
		}
	}
	if first == '?' {
		return readUntilSequence(reader, tag, []byte("?>"))
	}
	var quote byte
	for {
		part, readErr := reader.ReadSlice('>')
		if len(tag)+len(part) > maxWorksheetTagBytes {
			return tag, errors.New("XML 标签超过 8 MB 安全上限")
		}
		// A portion may end at '>' within an attribute string. Preserve the quote
		// state across buffered boundaries and do not split quoted markup.
		for _, ch := range part {
			if quote != 0 {
				if ch == quote {
					quote = 0
				}
			} else if ch == '\'' || ch == '"' {
				quote = ch
			}
		}
		tag = append(tag, part...)
		if readErr == nil && quote == 0 {
			return tag, nil
		}
		if readErr != nil && readErr != bufio.ErrBufferFull {
			return tag, readErr
		}
	}
}

func readUntilSequence(reader *bufio.Reader, prefix, ending []byte) ([]byte, error) {
	minLen := len(prefix) + len(ending)
	out := prefix
	for {
		if len(out) >= maxWorksheetTagBytes {
			return out, errors.New("XML 标签超过 8 MB 安全上限")
		}
		c, err := reader.ReadByte()
		if err != nil {
			return out, err
		}
		out = append(out, c)
		if len(out) >= minLen && bytes.Equal(out[len(out)-len(ending):], ending) {
			return out, nil
		}
	}
}

func inspectXMLTag(tag []byte) tagInfo {
	if len(tag) < 3 || tag[0] != '<' || tag[1] == '!' || tag[1] == '?' {
		return tagInfo{}
	}
	i := 1
	closing := false
	if tag[i] == '/' {
		closing = true
		i++
	}
	for i < len(tag) && isXMLSpace(tag[i]) {
		i++
	}
	start := i
	for i < len(tag) && !isXMLSpace(tag[i]) && tag[i] != '/' && tag[i] != '>' && tag[i] != '?' {
		i++
	}
	if start == i {
		return tagInfo{}
	}
	name := tag[start:i]
	if colon := bytes.LastIndexByte(name, ':'); colon >= 0 {
		name = name[colon+1:]
	}
	j := len(tag) - 2
	for j >= 0 && isXMLSpace(tag[j]) {
		j--
	}
	selfClosing := j >= 0 && tag[j] == '/'
	return tagInfo{name: name, closing: closing, selfClosing: selfClosing, valid: true}
}

func xmlAttribute(tag []byte, wanted string) []byte {
	i := 1
	if i < len(tag) && tag[i] == '/' {
		i++
	}
	for i < len(tag) && isXMLSpace(tag[i]) {
		i++
	}
	for i < len(tag) && !isXMLSpace(tag[i]) && tag[i] != '/' && tag[i] != '>' && tag[i] != '?' {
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
		if bytes.Equal(name, []byte(wanted)) {
			return value
		}
	}
	return nil
}

func parsePositiveIntBytes(value []byte) int {
	if len(value) == 0 {
		return 0
	}
	n := 0
	for _, c := range value {
		if c < '0' || c > '9' {
			return 0
		}
		n = n*10 + int(c-'0')
		if n > maxExcelRows {
			return 0
		}
	}
	return n
}

func parseColumnBytes(ref []byte) int {
	if len(ref) == 0 {
		return 0
	}
	i := 0
	for i < len(ref) && ref[i] == '$' {
		i++
	}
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
		if col > formats.ExcelColumns {
			return 0
		}
		i++
	}
	if col < 1 || col > formats.ExcelColumns {
		return 0
	}
	return col
}

func isXMLSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\r' || c == '\n' }
