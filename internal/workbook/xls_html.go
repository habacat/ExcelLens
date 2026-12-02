package workbook

// Office/WPS also export HTML tables under the .xls extension. Read their
// stored cell text into the native row cache without Office, a browser, script
// execution, external resources, or an in-memory HTML document tree.
import (
	"excellens/internal/fileidentity"

	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

const htmlReaderVersion = 5

// Files at or above this threshold fuse cold metadata discovery and sheet 0's
// native .rows/.idx build into a single streaming pass so BuildIndex hits the
// warm cache immediately without re-parsing the HTML file. Smaller files retain
// lazy indexing so prefix previews exercise the streaming preview path.
const htmlFusedIndexMinBytes = 64 << 10

func htmlMetadataPath(dir string) string {
	return filepath.Join(dir, fmt.Sprintf("html-metadata-v%d.json", htmlReaderVersion))
}

func openXLSWorkbook(filePath string) (*Workbook, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return nil, err
	}
	sample := make([]byte, 256<<10)
	n, err := io.ReadFull(f, sample)
	_ = f.Close()
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return nil, err
	}
	sample = sample[:n]
	if !bytes.HasPrefix(sample, []byte("\xd0\xcf\x11\xe0\xa1\xb1\x1a\xe1")) {
		encoding := detectTextEncoding(sample)
		if text, err := decodeTextSample(sample, encoding); err == nil {
			prefix := strings.ToLower(strings.TrimSpace(text))
			if strings.HasPrefix(prefix, "<html") || strings.HasPrefix(prefix, "<!doctype html") ||
				strings.HasPrefix(prefix, "<table") || strings.HasPrefix(prefix, "<!--") ||
				strings.HasPrefix(prefix, "<?xml") && strings.Contains(prefix, "<html") {
				if encoding == "UTF-8" && isPureASCII(sample) && htmlSampleDeclaresGBEncoding(sample) {
					encoding = "GB18030"
				}
				return openHTMLXLSWorkbook(filePath, encoding)
			}
		}
	}
	return openBIFFWorkbook(filePath)
}

func isPureASCII(b []byte) bool {
	for _, c := range b {
		if c >= 0x80 {
			return false
		}
	}
	return true
}

func htmlSampleDeclaresGBEncoding(sample []byte) bool {
	for i := 0; i < len(sample); {
		rel := bytes.IndexByte(sample[i:], '<')
		if rel < 0 {
			return false
		}
		i += rel
		if i+4 <= len(sample) && sample[i+1] == '!' && sample[i+2] == '-' && sample[i+3] == '-' {
			end := bytes.Index(sample[i+4:], xmlCommentEnd)
			if end < 0 {
				return false
			}
			i = i + 4 + end + len(xmlCommentEnd)
			continue
		}
		if i+6 < len(sample) && asciiEqualFoldBytes(sample[i+1:i+5], "meta") && htmlSpace(sample[i+5]) {
			end := i + 6
			var quote byte
			for end < len(sample) && end-i < 4096 {
				ch := sample[end]
				if quote != 0 {
					if ch == quote {
						quote = 0
					}
				} else if ch == '"' || ch == '\'' {
					quote = ch
				} else if ch == '>' {
					break
				}
				end++
			}
			if htmlMetaTagDeclaresGB(sample[i+5 : end]) {
				return true
			}
			i = end + 1
			continue
		}
		i++
	}
	return false
}

func htmlMetaTagDeclaresGB(tag []byte) bool {
	for i := 0; i+7 < len(tag); i++ {
		if (tag[i] == 'c' || tag[i] == 'C') && asciiEqualFoldBytes(tag[i:i+7], "charset") {
			if i > 0 {
				prev := tag[i-1]
				if (prev >= 'a' && prev <= 'z') || (prev >= 'A' && prev <= 'Z') || (prev >= '0' && prev <= '9') || prev == '-' || prev == '_' {
					continue
				}
			}
			j := i + 7
			for j < len(tag) && htmlSpace(tag[j]) {
				j++
			}
			if j >= len(tag) || tag[j] != '=' {
				continue
			}
			j++
			for j < len(tag) && htmlSpace(tag[j]) {
				j++
			}
			if j < len(tag) && (tag[j] == '"' || tag[j] == '\'') {
				j++
			}
			for j < len(tag) && htmlSpace(tag[j]) {
				j++
			}
			valStart := j
			for j < len(tag) {
				c := tag[j]
				if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
					j++
					continue
				}
				break
			}
			val := tag[valStart:j]
			if asciiEqualFoldBytes(val, "gbk") ||
				asciiEqualFoldBytes(val, "gb2312") ||
				asciiEqualFoldBytes(val, "gb18030") ||
				asciiEqualFoldBytes(val, "x-gbk") ||
				asciiEqualFoldBytes(val, "gb_2312") ||
				asciiEqualFoldBytes(val, "gb_2312-80") {
				return true
			}
		}
	}
	return false
}

func openHTMLXLSWorkbook(filePath, encoding string) (*Workbook, error) {
	// Display metadata has its own version. Keep the workbook identity so local
	// annotations, analysis sheets and user layout settings remain associated.
	fingerprint, st, err := fileidentity.Fingerprint(filePath, "xls-html-v3-document")
	if err != nil {
		return nil, err
	}
	wb, err := newExternalWorkbook(filePath, "xls-html", fingerprint, st)
	if err != nil {
		return nil, err
	}
	wb.source.fingerprintDomain = "xls-html-v3-document"
	cachePath := htmlMetadataPath(wb.CacheDir)
	if cache, e := os.Open(cachePath); e == nil {
		raw, readErr := io.ReadAll(io.LimitReader(cache, (8<<20)+1))
		_ = cache.Close()
		var cached htmlWorkbookMetadata
		if readErr == nil && len(raw) < 8<<20 && json.Unmarshal(raw, &cached) == nil &&
			cached.Version == htmlReaderVersion && cached.Fingerprint == wb.Fingerprint && cached.Checksum != "" &&
			len(cached.Names) > 0 && len(cached.Names) <= 4096 && cached.Styles.valid() && cached.Checksum == cached.checksum() {
			return finishHTMLWorkbook(wb, encoding, cached.Names, &cached.Styles), nil
		}
	}
	f, err := os.Open(filePath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	styles := newHTMLStyleMetadata()
	var (
		names       []string
		fusedOK     bool
		tmpFile     *os.File
		tmpName     string
		fusedWriter *externalRowWriter
	)
	if st.Size() >= htmlFusedIndexMinBytes {
		if t, e := os.CreateTemp(wb.CacheDir, ".import-*.rows"); e == nil {
			if w, e := newExternalRowWriterDirect(t, nil); e == nil {
				tmpFile = t
				tmpName = t.Name()
				fusedWriter = w
			} else {
				_ = t.Close()
				_ = os.Remove(t.Name())
			}
		}
	}
	if tmpFile != nil {
		defer func() {
			if fusedWriter != nil {
				fusedWriter.closeOffsets()
			}
			if tmpFile != nil {
				_ = tmpFile.Close()
			}
			if tmpName != "" {
				_ = os.Remove(tmpName)
			}
		}()
		input := &countingReader{r: f}
		fusedWriter.setDimLenHint(func() int {
			rows := max(fusedWriter.rows, 1)
			cols := max(fusedWriter.cols, 1)
			estRows := rows
			if input.n > 0 && st.Size() > input.n {
				est := int64(rows) * st.Size() / input.n
				if est > int64(estRows) {
					estRows = int(min(est, int64(maxExternalRows)))
				}
			}
			return 3 + len(ColumnName(cols)) + len(strconv.Itoa(estRows))
		})
		cells := make([]externalCell, 0, 32)
		names, fusedOK, err = readStyledHTMLTablesFusedBytes(newDecodedTextReader(input, encoding), styles, func(rawBuf []byte, spans []htmlCellSpan) error {
			cells = cells[:0]
			for i, sp := range spans {
				if sp.end > sp.start || sp.style != 0 {
					cells = append(cells, htmlExternalCellBytes(rawBuf[sp.start:sp.end], sp.style, i+1))
				}
			}
			return fusedWriter.cells(cells, len(spans))
		})
	} else {
		names, err = readStyledHTMLTables(newDecodedTextReader(f, encoding), -1, nil, nil, styles)
	}
	if err != nil {
		return nil, fmt.Errorf("解析 HTML 格式 XLS 失败：%w", err)
	}
	if len(names) == 0 {
		return nil, errors.New("HTML 格式 XLS 中没有可读取的表格")
	}
	if fusedOK {
		for i := range styles.Sheets {
			styles.Sheets[i].widthVotes = nil
			styles.Sheets[i].explicitCols = nil
		}
		styles.rules = nil
		styles.base = ""
	} else {
		styles.seal()
	}
	metadata := htmlWorkbookMetadata{Version: htmlReaderVersion, Fingerprint: wb.Fingerprint, Names: names, Styles: *styles}
	metadata.Checksum = metadata.checksum()
	if raw, e := json.Marshal(metadata); e == nil && len(raw) < 8<<20 {
		tmp, e := os.CreateTemp(wb.CacheDir, ".html-meta-*")
		if e == nil {
			name := tmp.Name()
			if _, e = tmp.Write(raw); e == nil {
				e = tmp.Close()
				if e == nil {
					_ = replaceFile(name, cachePath)
				}
			}
			_ = tmp.Close()
			_ = os.Remove(name)
		}
	}
	wb = finishHTMLWorkbook(wb, encoding, names, styles)
	if fusedOK && fusedWriter != nil && tmpFile != nil && len(wb.Sheets) > 0 {
		if finishErr := fusedWriter.finish(); finishErr == nil {
			closeErr := tmpFile.Close()
			tmpFile = nil
			if closeErr == nil && wb.checkExternalUnchanged() == nil {
				xmlPath, idxPath := wb.cachePaths(wb.Sheets[0].Path)
				if replaceFile(tmpName, xmlPath) == nil {
					tmpName = ""
					_, _ = wb.publishExternalIndex(wb.Sheets[0], xmlPath, idxPath, fusedWriter)
				}
			}
		}
	}
	return wb, nil
}

func finishHTMLWorkbook(wb *Workbook, encoding string, names []string, styles *htmlStyleMetadata) *Workbook {
	wb.source.encoding = encoding
	wb.source.html = styles
	wb.VisualStyles = styles.Palette
	wb.Styles = make([]StyleInfo, len(styles.Palette))
	wb.SourceInfo = SourceInfo{Format: "xls-html", Encoding: encoding, ReadOnly: true,
		Notice: "此 .xls 实际为 HTML 工作表。按文档顺序读取多段表格和段落；保留常见字体、填色、对齐、边框及合并位置。仅静态识别 Oracle 的 =\"字面量\"，不执行其他公式、脚本或外部资源；不保证完整 HTML/CSS 排版。"}
	used := make(map[string]bool)
	for i, name := range names {
		if name == "" {
			wb.source.htmlDefaultName = true
			name = htmlDefaultSheetName(wb.DisplayName)
		}
		base := name
		for suffix := 2; used[name]; suffix++ {
			name = fmt.Sprintf("%s (%d)", base, suffix)
		}
		used[name] = true
		wb.Sheets = append(wb.Sheets, SheetMeta{Name: name, Path: fmt.Sprintf("external/html/%d", i)})
	}
	return wb
}

func htmlDefaultSheetName(name string) string {
	name = strings.TrimSuffix(filepath.Base(name), filepath.Ext(name))
	name = strings.Map(func(r rune) rune {
		if strings.ContainsRune("[]:*?/\\", r) {
			return '_'
		}
		return r
	}, name)
	name = strings.Trim(name, " '")
	if name == "" {
		name = "数据"
	}
	return string([]rune(name)[:min(31, len([]rune(name)))])
}

// SetDisplayName preserves an original archive/upload filename as the default
// HTML sheet name, rather than exposing the hashed local cache filename.
func (w *Workbook) SetDisplayName(name string) {
	w.DisplayName = name
	if w.source != nil && w.source.htmlDefaultName && len(w.Sheets) == 1 {
		w.Sheets[0].Name = htmlDefaultSheetName(name)
	}
}

func (w *Workbook) streamHTMLXLSStyledToWriter(meta SheetMeta, writer *externalRowWriter, cancel <-chan struct{}, progress func(int64, int64, string)) error {
	target, err := strconv.Atoi(strings.TrimPrefix(meta.Path, "external/html/"))
	if err != nil || target < 0 || target >= len(w.Sheets) {
		return errors.New("HTML 数据表不存在")
	}
	f, err := os.Open(w.Path)
	if err != nil {
		return err
	}
	defer f.Close()
	input := &countingReader{r: f}
	seen := int64(0)
	cells := make([]externalCell, 0, 32)
	_, err = readStyledHTMLTablesBytes(newDecodedTextReader(input, w.source.encoding), target, func(rawBuf []byte, spans []htmlCellSpan) error {
		if cancel != nil {
			select {
			case <-cancel:
				return errors.New("读取已取消")
			default:
			}
		}
		cells = cells[:0]
		for i, sp := range spans {
			if sp.end > sp.start || sp.style != 0 {
				cells = append(cells, htmlExternalCellBytes(rawBuf[sp.start:sp.end], sp.style, i+1))
			}
		}
		if err := writer.cells(cells, len(spans)); err != nil {
			return err
		}
		if progress != nil && input.n-seen >= 1<<20 {
			seen = input.n
			progress(min(input.n, w.source.size), w.source.size, "正在解析 HTML 财务表格并建立只读索引")
		}
		return nil
	}, w.source.html)
	return err
}

func (w *Workbook) streamHTMLXLSStyled(meta SheetMeta, emit func([]string, []int) error, progress func(int64, int64, string)) error {
	target, err := strconv.Atoi(strings.TrimPrefix(meta.Path, "external/html/"))
	if err != nil || target < 0 || target >= len(w.Sheets) {
		return errors.New("HTML 数据表不存在")
	}
	f, err := os.Open(w.Path)
	if err != nil {
		return err
	}
	defer f.Close()
	input := &countingReader{r: f}
	seen := int64(0)
	_, err = readStyledHTMLTables(newDecodedTextReader(input, w.source.encoding), target, nil, func(fields []string, styles []int) error {
		if err := emit(fields, styles); err != nil {
			return err
		}
		if progress != nil && input.n-seen >= 1<<20 {
			seen = input.n
			progress(min(input.n, w.source.size), w.source.size, "正在解析 HTML 财务表格并建立只读索引")
		}
		return nil
	}, w.source.html)
	return err
}

type htmlTableToken struct {
	kind byte // t text, s start tag, e end tag, c comment, d declaration
	name string
	data string
}

func htmlSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '\f' }

// Only inspect attributes actually needed for table coordinates. Boolean
// x:num / x:str attributes and > characters inside quoted values are legal.
func (t htmlTableToken) attr(want string) (string, bool) {
	s := t.data
	for i := 0; i < len(s); {
		for i < len(s) && (htmlSpace(s[i]) || s[i] == '/') {
			i++
		}
		start := i
		for i < len(s) && !htmlSpace(s[i]) && s[i] != '=' && s[i] != '/' {
			i++
		}
		if start == i {
			i++
			continue
		}
		name := s[start:i]
		for i < len(s) && htmlSpace(s[i]) {
			i++
		}
		value := ""
		if i < len(s) && s[i] == '=' {
			i++
			for i < len(s) && htmlSpace(s[i]) {
				i++
			}
			if i < len(s) && (s[i] == '\'' || s[i] == '"') {
				quote := s[i]
				i++
				start = i
				for i < len(s) && s[i] != quote {
					i++
				}
				value = s[start:i]
				if i < len(s) {
					i++
				}
			} else {
				start = i
				for i < len(s) && !htmlSpace(s[i]) {
					i++
				}
				value = s[start:i]
			}
		}
		if strings.EqualFold(name, want) {
			if strings.IndexByte(value, '&') >= 0 {
				return html.UnescapeString(value), true
			}
			return value, true
		}
	}
	return "", false
}

type htmlTableReader struct {
	r      *bufio.Reader
	tagBuf []byte
}

func (h *htmlTableReader) until(end string, limit int) (string, error) {
	var b strings.Builder
	for {
		c, err := h.r.ReadByte()
		if err != nil {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return "", err
		}
		b.WriteByte(c)
		if b.Len() > limit {
			return "", errors.New("HTML 标记超过解析安全上限")
		}
		if c == end[len(end)-1] && (strings.HasSuffix(b.String(), end) || end[0] == '<' && b.Len() >= len(end) && strings.EqualFold(b.String()[b.Len()-len(end):], end)) {
			return b.String()[:b.Len()-len(end)], nil
		}
	}
}

func asciiEqualFoldBytes(b []byte, lower string) bool {
	if len(b) != len(lower) {
		return false
	}
	for i := 0; i < len(b); i++ {
		c := b[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != lower[i] {
			return false
		}
	}
	return true
}

func internHTMLTagName(b []byte) string {
	switch len(b) {
	case 1:
		switch b[0] | 0x20 {
		case 'p':
			if b[0] == 'p' || b[0] == 'P' {
				return "p"
			}
		case 'b':
			if b[0] == 'b' || b[0] == 'B' {
				return "b"
			}
		case 'i':
			if b[0] == 'i' || b[0] == 'I' {
				return "i"
			}
		case 'u':
			if b[0] == 'u' || b[0] == 'U' {
				return "u"
			}
		case 's':
			if b[0] == 's' || b[0] == 'S' {
				return "s"
			}
		case 'a':
			if b[0] == 'a' || b[0] == 'A' {
				return "a"
			}
		}
	case 2:
		c0, c1 := b[0], b[1]
		if c0 >= 'A' && c0 <= 'Z' {
			c0 += 'a' - 'A'
		}
		if c1 >= 'A' && c1 <= 'Z' {
			c1 += 'a' - 'A'
		}
		switch uint16(c0)<<8 | uint16(c1) {
		case 't'<<8 | 'd':
			return "td"
		case 't'<<8 | 'r':
			return "tr"
		case 't'<<8 | 'h':
			return "th"
		case 'b'<<8 | 'r':
			return "br"
		case 'e'<<8 | 'm':
			return "em"
		}
	case 3:
		if asciiEqualFoldBytes(b, "div") {
			return "div"
		}
		if asciiEqualFoldBytes(b, "col") {
			return "col"
		}
	case 4:
		if asciiEqualFoldBytes(b, "span") {
			return "span"
		}
		if asciiEqualFoldBytes(b, "font") {
			return "font"
		}
		if asciiEqualFoldBytes(b, "head") {
			return "head"
		}
		if asciiEqualFoldBytes(b, "body") {
			return "body"
		}
		if asciiEqualFoldBytes(b, "html") {
			return "html"
		}
		if asciiEqualFoldBytes(b, "meta") {
			return "meta"
		}
	case 5:
		if asciiEqualFoldBytes(b, "table") {
			return "table"
		}
		if asciiEqualFoldBytes(b, "tbody") {
			return "tbody"
		}
		if asciiEqualFoldBytes(b, "thead") {
			return "thead"
		}
		if asciiEqualFoldBytes(b, "tfoot") {
			return "tfoot"
		}
		if asciiEqualFoldBytes(b, "style") {
			return "style"
		}
	case 6:
		if asciiEqualFoldBytes(b, "script") {
			return "script"
		}
		if asciiEqualFoldBytes(b, "strong") {
			return "strong"
		}
		if asciiEqualFoldBytes(b, "strike") {
			return "strike"
		}
	}
	return strings.ToLower(string(b))
}

func trimSpaceBytesFast(b []byte) []byte {
	for len(b) > 0 && b[0] < 0x80 && (b[0] == ' ' || b[0] == '\t' || b[0] == '\r' || b[0] == '\n' || b[0] == '\v' || b[0] == '\f') {
		b = b[1:]
	}
	for len(b) > 0 && b[len(b)-1] < 0x80 && (b[len(b)-1] == ' ' || b[len(b)-1] == '\t' || b[len(b)-1] == '\r' || b[len(b)-1] == '\n' || b[len(b)-1] == '\v' || b[len(b)-1] == '\f') {
		b = b[:len(b)-1]
	}
	if len(b) > 0 && (b[0] >= 0x80 || b[len(b)-1] >= 0x80) {
		return bytes.TrimSpace(b)
	}
	return b
}

var htmlLessThanByte = []byte("<")

// nextRaw returns the next HTML token with borrowed dataBytes valid until the
// next call to nextRaw or next. Avoiding per-token string allocations lets hot
// callers perform zero-alloc tag/attribute memoization lookups.
func (h *htmlTableReader) nextRaw() (byte, string, []byte, error) {
	c, err := h.r.ReadByte()
	if err != nil {
		return 0, "", nil, err
	}
	if c != '<' {
		_ = h.r.UnreadByte()
		part, readErr := h.r.ReadSlice('<')
		if readErr == nil || readErr == io.EOF {
			if len(part) > 0 && part[len(part)-1] == '<' {
				_ = h.r.UnreadByte()
				part = part[:len(part)-1]
			}
			if len(part) > maxExternalCell {
				return 0, "", nil, errors.New("HTML 文本片段超过 8MB 安全上限")
			}
			return 't', "", part, nil
		}
		if readErr != bufio.ErrBufferFull {
			return 0, "", nil, readErr
		}
		buf := append(h.tagBuf[:0], part...)
		for {
			if len(buf) > maxExternalCell {
				h.tagBuf = buf[:0]
				return 0, "", nil, errors.New("HTML 文本片段超过 8MB 安全上限")
			}
			part, readErr = h.r.ReadSlice('<')
			if len(part) > 0 && part[len(part)-1] == '<' {
				_ = h.r.UnreadByte()
				part = part[:len(part)-1]
			}
			buf = append(buf, part...)
			if len(buf) > maxExternalCell {
				h.tagBuf = buf[:0]
				return 0, "", nil, errors.New("HTML 文本片段超过 8MB 安全上限")
			}
			if readErr != bufio.ErrBufferFull {
				if readErr != nil && readErr != io.EOF {
					h.tagBuf = buf[:0]
					return 0, "", nil, readErr
				}
				break
			}
		}
		h.tagBuf = buf
		return 't', "", buf, nil
	}
	peek, _ := h.r.Peek(3)
	if len(peek) > 0 && ((peek[0] < 'A' || peek[0] > 'Z') && (peek[0] < 'a' || peek[0] > 'z') && peek[0] != '/' && peek[0] != '!' && peek[0] != '?') {
		return 't', "", htmlLessThanByte, nil
	}
	if len(peek) == 3 && peek[0] == '!' && peek[1] == '-' && peek[2] == '-' {
		_, _ = h.r.Discard(3)
		comment, err := h.until("-->", maxMetadataPart)
		return 'c', "", []byte(comment), err
	}
	var raw []byte
	var quote byte
	expectValue := false
	inUnquoted := false
	buffered := false
	for {
		part, readErr := h.r.ReadSlice('>')
		if len(part) > 0 {
			needScan := quote != 0 || expectValue || inUnquoted || readErr == bufio.ErrBufferFull ||
				bytes.IndexByte(part, '"') >= 0 || bytes.IndexByte(part, '\'') >= 0
			if needScan {
				for _, ch := range part {
					if quote != 0 {
						if ch == quote {
							quote = 0
						}
						continue
					}
					if inUnquoted {
						if htmlSpace(ch) {
							inUnquoted = false
						}
						continue
					}
					if expectValue {
						if htmlSpace(ch) {
							continue
						}
						if ch == '\'' || ch == '"' {
							quote = ch
							expectValue = false
							continue
						}
						expectValue = false
						inUnquoted = true
						continue
					}
					if ch == '=' {
						expectValue = true
					}
				}
			}
		}
		if readErr == nil && quote == 0 {
			endPart := part[:len(part)-1]
			if !buffered {
				if len(endPart) > 1<<20 {
					return 0, "", nil, errors.New("HTML 标签超过 1MB 安全上限")
				}
				raw = endPart
			} else {
				if len(raw)+len(endPart) > 1<<20 {
					h.tagBuf = raw[:0]
					return 0, "", nil, errors.New("HTML 标签超过 1MB 安全上限")
				}
				raw = append(raw, endPart...)
				h.tagBuf = raw
			}
			break
		}
		if !buffered {
			raw = append(h.tagBuf[:0], part...)
			buffered = true
		} else {
			raw = append(raw, part...)
		}
		if len(raw) > 1<<20 {
			h.tagBuf = raw[:0]
			return 0, "", nil, errors.New("HTML 标签超过 1MB 安全上限")
		}
		if readErr != nil && readErr != bufio.ErrBufferFull {
			h.tagBuf = raw[:0]
			if readErr == io.EOF {
				readErr = io.ErrUnexpectedEOF
			}
			return 0, "", nil, readErr
		}
	}
	s := trimSpaceBytesFast(raw)
	if len(s) == 0 || s[0] == '!' || s[0] == '?' {
		return 'd', "", s, nil
	}
	kind := byte('s')
	if s[0] == '/' {
		kind = 'e'
		s = trimSpaceBytesFast(s[1:])
	}
	i := 0
	for i < len(s) && !htmlSpace(s[i]) && s[i] != '/' {
		i++
	}
	return kind, internHTMLTagName(s[:i]), s[i:], nil
}

// Raw HTML script/style content can contain unescaped < and >. Skip it as
// bytes rather than interpreting it as tags; nothing is executed or loaded.
func (h *htmlTableReader) skipRaw(name string) error {
	_, err := h.readRaw(name, 0, false)
	return err
}

func (h *htmlTableReader) readRaw(name string, limit int, keep bool) (string, error) {
	end := "/" + name
	var b strings.Builder
	for {
		part, err := h.r.ReadSlice('<')
		if err == bufio.ErrBufferFull {
			if keep {
				if b.Len()+len(part) > limit {
					return "", errors.New("HTML 标记超过解析安全上限")
				}
				b.Write(part)
			}
			continue
		}
		if err != nil {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return "", err
		}
		if len(part) == 0 {
			continue
		}
		peek, _ := h.r.Peek(len(end) + 1)
		if len(peek) > len(end) && strings.EqualFold(string(peek[:len(end)]), end) && (peek[len(end)] == '>' || htmlSpace(peek[len(end)])) {
			if keep {
				content := part[:len(part)-1]
				if b.Len()+len(content) > limit {
					return "", errors.New("HTML 标记超过解析安全上限")
				}
				b.Write(content)
			}
			_, _ = h.r.Discard(len(end))
			if _, err = h.until(">", 1<<20); err != nil {
				return "", err
			}
			return b.String(), nil
		}
		if keep {
			if b.Len()+len(part) > limit {
				return "", errors.New("HTML 标记超过解析安全上限")
			}
			b.Write(part)
		}
	}
}

var htmlWorksheetNames = regexp.MustCompile(`(?is)<x:ExcelWorksheet\b[^>]*>.*?<x:Name\b[^>]*>([^<]*)</x:Name\s*>`)
