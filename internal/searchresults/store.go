// Package searchresults stores full search hits on disk and reads bounded pages.
package searchresults

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"excellens/internal/formats"
	"excellens/internal/separated"
)

const (
	maxIndexedSheets  = 256
	maxSheetSpans     = 4096
	appendBufMaxReuse = 64 << 10
	jsonHexDigits     = "0123456789abcdef"
)

// jsonInvalidUTF8Repl matches the active Go encoding/json replacement bytes
// for invalid UTF-8 (3-byte U+FFFD in jsonv2, 6-byte \ufffd in legacy jsonv1).
var jsonInvalidUTF8Repl = func() string {
	b, _ := json.Marshal("\xff")
	return string(b[1 : len(b)-1])
}()

type Hit struct {
	Sheet   string `json:"sheet,omitempty"`
	Ref     string `json:"ref"`
	Row     int    `json:"row"`
	Col     int    `json:"col"`
	Formula string `json:"formula,omitempty"`
	Value   string `json:"value,omitempty"`
}

type Store struct {
	mu             sync.RWMutex
	writer         *bufio.Writer
	file           io.ReaderAt
	cleanup        func() error
	size, count    int64
	sealed, closed bool
	buf            []byte
	sheetSpans     map[string][][2]int64
	sheetSpanCount int
	sheetSpanLost  bool
	lastSheet      string
	lastSpanSlice  [][2]int64
}

func New(w io.Writer, file io.ReaderAt, cleanup func() error) *Store {
	return &Store{
		writer:  bufio.NewWriterSize(w, 64<<10),
		file:    file,
		cleanup: cleanup,
		buf:     make([]byte, 0, 512),
	}
}

func appendJSONString(dst []byte, s string) []byte {
	dst = append(dst, '"')
	start := 0
	for i := 0; i < len(s); {
		b := s[i]
		if b < utf8.RuneSelf {
			if b >= 0x20 && b != '\\' && b != '"' && b != '<' && b != '>' && b != '&' {
				i++
				continue
			}
			if i > start {
				dst = append(dst, s[start:i]...)
			}
			switch b {
			case '\\':
				dst = append(dst, '\\', '\\')
			case '"':
				dst = append(dst, '\\', '"')
			case '\b':
				dst = append(dst, '\\', 'b')
			case '\f':
				dst = append(dst, '\\', 'f')
			case '\n':
				dst = append(dst, '\\', 'n')
			case '\r':
				dst = append(dst, '\\', 'r')
			case '\t':
				dst = append(dst, '\\', 't')
			default:
				dst = append(dst, '\\', 'u', '0', '0', jsonHexDigits[b>>4], jsonHexDigits[b&0xF])
			}
			i++
			start = i
			continue
		}
		c, size := utf8.DecodeRuneInString(s[i:])
		if c == utf8.RuneError && size == 1 {
			if i > start {
				dst = append(dst, s[start:i]...)
			}
			dst = append(dst, jsonInvalidUTF8Repl...)
			i++
			start = i
			continue
		}
		if c == '\u2028' || c == '\u2029' {
			if i > start {
				dst = append(dst, s[start:i]...)
			}
			dst = append(dst, '\\', 'u', '2', '0', '2', jsonHexDigits[c&0xF])
			i += size
			start = i
			continue
		}
		i += size
	}
	if start < len(s) {
		dst = append(dst, s[start:]...)
	}
	return append(dst, '"')
}

func (s *Store) recordSheetSpan(sheet string, start, end int64) {
	if s.sheetSpanLost || sheet == "" {
		return
	}
	if !utf8.ValidString(sheet) {
		s.dropSheetIndex()
		return
	}
	if s.sheetSpans != nil && sheet == s.lastSheet && len(s.lastSpanSlice) > 0 {
		last := &s.lastSpanSlice[len(s.lastSpanSlice)-1]
		if last[1] == start {
			last[1] = end
			return
		}
		if s.sheetSpanCount >= maxSheetSpans {
			s.dropSheetIndex()
			return
		}
		spans := append(s.lastSpanSlice, [2]int64{start, end})
		s.sheetSpans[s.lastSheet] = spans
		s.lastSpanSlice = spans
		s.sheetSpanCount++
		return
	}
	if s.sheetSpans == nil {
		s.sheetSpans = make(map[string][][2]int64, 8)
	}
	spans, exists := s.sheetSpans[sheet]
	if !exists && len(s.sheetSpans) >= maxIndexedSheets {
		s.dropSheetIndex()
		return
	}
	if len(spans) > 0 && spans[len(spans)-1][1] == start {
		spans[len(spans)-1][1] = end
		s.lastSheet = sheet
		s.lastSpanSlice = spans
		return
	}
	if s.sheetSpanCount >= maxSheetSpans {
		s.dropSheetIndex()
		return
	}
	key := sheet
	if !exists {
		key = strings.Clone(sheet)
	}
	spans = append(spans, [2]int64{start, end})
	s.sheetSpans[key] = spans
	s.sheetSpanCount++
	s.lastSheet = key
	s.lastSpanSlice = spans
}

func (s *Store) dropSheetIndex() {
	s.sheetSpanLost = true
	s.sheetSpans = nil
	s.lastSheet = ""
	s.lastSpanSlice = nil
}

// A single producer appends and checkpoints until Seal. The manager publishes
// only sealed results; Close waits for readers which already borrowed a stream.
func (s *Store) Append(hit Hit) error {
	buf := append(s.buf[:0], 0, 0, 0, 0, '{')
	if hit.Sheet != "" {
		buf = append(buf, `"sheet":`...)
		buf = appendJSONString(buf, hit.Sheet)
		buf = append(buf, ',')
	}
	buf = append(buf, `"ref":`...)
	buf = appendJSONString(buf, hit.Ref)
	buf = append(buf, `,"row":`...)
	buf = strconv.AppendInt(buf, int64(hit.Row), 10)
	buf = append(buf, `,"col":`...)
	buf = strconv.AppendInt(buf, int64(hit.Col), 10)
	if hit.Formula != "" {
		buf = append(buf, `,"formula":`...)
		buf = appendJSONString(buf, hit.Formula)
	}
	if hit.Value != "" {
		buf = append(buf, `,"value":`...)
		buf = appendJSONString(buf, hit.Value)
	}
	buf = append(buf, '}')

	payloadLen := len(buf) - 4
	if payloadLen > formats.SearchRecordBytes {
		if cap(buf) <= appendBufMaxReuse {
			s.buf = buf[:0]
		} else {
			s.buf = nil
		}
		return errors.New("单项搜索命中超过记录容量")
	}
	binary.LittleEndian.PutUint32(buf[:4], uint32(payloadLen))
	_, err := s.writer.Write(buf)
	if cap(buf) <= appendBufMaxReuse {
		s.buf = buf[:0]
	} else {
		s.buf = nil
	}
	if err == nil {
		recStart := s.size
		recEnd := recStart + int64(len(buf))
		s.size = recEnd
		s.count++
		s.recordSheetSpan(hit.Sheet, recStart, recEnd)
	}
	return err
}

func (s *Store) Count() int64 { return s.count }
func (s *Store) Size() int64  { return s.size }

func (s *Store) Range(start int64) (*io.SectionReader, error) {
	if err := s.writer.Flush(); err != nil {
		return nil, err
	}
	if start < 0 || start > s.size {
		return nil, errors.New("搜索结果游标无效")
	}
	return io.NewSectionReader(s.file, start, s.size-start), nil
}

func (s *Store) Seal() error {
	if err := s.writer.Flush(); err != nil {
		return err
	}
	s.buf = nil
	s.lastSheet = ""
	s.lastSpanSlice = nil
	s.sealed = true
	return nil
}

func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	return s.cleanup()
}

func parseJSONString(data []byte, start int, intern *string, scratch *[]byte) (string, int, bool) {
	n := len(data)
	if start >= n || data[start] != '"' {
		return "", 0, false
	}
	i := start + 1
	sawHigh := false
	for i < n {
		b := data[i]
		if b == '"' {
			raw := data[start+1 : i]
			if sawHigh && !utf8.Valid(raw) {
				return "", 0, false
			}
			if intern != nil && len(*intern) == len(raw) && string(raw) == *intern {
				return *intern, i + 1, true
			}
			out := string(raw)
			if intern != nil {
				*intern = out
			}
			return out, i + 1, true
		}
		if b == '\\' {
			break
		}
		if b < 0x20 {
			return "", 0, false
		}
		if b >= utf8.RuneSelf {
			sawHigh = true
		}
		i++
	}
	if i >= n {
		return "", 0, false
	}
	buf := (*scratch)[:0]
	buf = append(buf, data[start+1:i]...)
	for i < n {
		b := data[i]
		if b == '"' {
			if sawHigh && !utf8.Valid(buf) {
				return "", 0, false
			}
			if cap(buf) <= appendBufMaxReuse {
				*scratch = buf[:0]
			}
			if intern != nil && len(*intern) == len(buf) && string(buf) == *intern {
				return *intern, i + 1, true
			}
			out := string(buf)
			if intern != nil {
				*intern = out
			}
			return out, i + 1, true
		}
		if b == '\\' {
			i++
			if i >= n {
				return "", 0, false
			}
			switch data[i] {
			case '"', '\\', '/':
				buf = append(buf, data[i])
			case 'b':
				buf = append(buf, '\b')
			case 'f':
				buf = append(buf, '\f')
			case 'n':
				buf = append(buf, '\n')
			case 'r':
				buf = append(buf, '\r')
			case 't':
				buf = append(buf, '\t')
			default:
				// Delegate \uXXXX (including surrogate pairs) and invalid escapes to encoding/json.
				return "", 0, false
			}
			i++
			continue
		}
		if b < 0x20 {
			return "", 0, false
		}
		if b >= utf8.RuneSelf {
			sawHigh = true
		}
		buf = append(buf, b)
		i++
	}
	return "", 0, false
}

func parseJSONInt(data []byte, start int) (int, int, bool) {
	n := len(data)
	if start >= n {
		return 0, 0, false
	}
	i := start
	neg := false
	if data[i] == '-' {
		neg = true
		i++
		if i >= n {
			return 0, 0, false
		}
	}
	c0 := data[i]
	if c0 < '0' || c0 > '9' {
		return 0, 0, false
	}
	if c0 == '0' {
		i++
		if i < n && data[i] >= '0' && data[i] <= '9' {
			return 0, 0, false // leading zero invalid in JSON
		}
		if i < n && data[i] != ',' && data[i] != '}' {
			return 0, 0, false
		}
		return 0, i, true
	}
	var limit uint64 = math.MaxInt
	if neg {
		limit = uint64(math.MaxInt) + 1
	}
	var v uint64
	for i < n {
		c := data[i]
		if c < '0' || c > '9' {
			break
		}
		d := uint64(c - '0')
		if v > (limit-d)/10 {
			return 0, 0, false
		}
		v = v*10 + d
		i++
	}
	if i < n && data[i] != ',' && data[i] != '}' {
		return 0, 0, false
	}
	if neg {
		if v == uint64(math.MaxInt)+1 {
			return math.MinInt, i, true
		}
		return -int(v), i, true
	}
	return int(v), i, true
}

func parseHitJSON(data []byte, hit *Hit, lastSheet *string, scratch *[]byte) bool {
	n := len(data)
	if n < 2 || data[0] != '{' || data[n-1] != '}' {
		return false
	}
	end := n - 1
	i := 1
	if i == end {
		return true
	}
	for i < end {
		if i > 1 {
			if data[i] != ',' {
				return false
			}
			i++
		}
		if i >= end || data[i] != '"' {
			return false
		}
		keyStart := i + 1
		i = keyStart
		for i < end && data[i] != '"' {
			if data[i] == '\\' || data[i] < 0x20 {
				return false
			}
			i++
		}
		if i >= end {
			return false
		}
		key := data[keyStart:i]
		i++ // skip '"'
		if i >= end || data[i] != ':' {
			return false
		}
		i++ // skip ':'

		var ok bool
		switch len(key) {
		case 3:
			switch {
			case key[0] == 'r' && key[1] == 'e' && key[2] == 'f':
				hit.Ref, i, ok = parseJSONString(data, i, nil, scratch)
			case key[0] == 'r' && key[1] == 'o' && key[2] == 'w':
				hit.Row, i, ok = parseJSONInt(data, i)
			case key[0] == 'c' && key[1] == 'o' && key[2] == 'l':
				hit.Col, i, ok = parseJSONInt(data, i)
			default:
				return false
			}
		case 5:
			switch {
			case string(key) == "sheet":
				hit.Sheet, i, ok = parseJSONString(data, i, lastSheet, scratch)
			case string(key) == "value":
				hit.Value, i, ok = parseJSONString(data, i, nil, scratch)
			default:
				return false
			}
		case 7:
			if string(key) == "formula" {
				hit.Formula, i, ok = parseJSONString(data, i, nil, scratch)
			} else {
				return false
			}
		default:
			return false
		}
		if !ok {
			return false
		}
	}
	return i == end
}

func decodeHitFallback(raw []byte) (Hit, error) {
	var hit Hit
	if err := json.Unmarshal(raw, &hit); err != nil {
		return Hit{}, err
	}
	return hit, nil
}

func decodeHit(raw []byte, lastSheet *string, scratch *[]byte) (Hit, error) {
	var hit Hit
	if parseHitJSON(raw, &hit, lastSheet, scratch) {
		return hit, nil
	}
	return decodeHitFallback(raw)
}

func Walk(ctx context.Context, r io.Reader, size int64, visit func(int64, Hit) error) error {
	br := bufio.NewReaderSize(r, 64<<10)
	var head [4]byte
	var data []byte
	var scratch []byte
	var lastSheet string
	records := 0
	for pos := int64(0); pos < size; {
		if records&511 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		records++
		if _, err := io.ReadFull(br, head[:]); err != nil {
			return err
		}
		n := int64(binary.LittleEndian.Uint32(head[:]))
		if n <= 0 || n > formats.SearchRecordBytes || n > size-pos-4 {
			return errors.New("搜索结果记录损坏")
		}
		if int64(cap(data)) < n {
			data = make([]byte, n)
		}
		if _, err := io.ReadFull(br, data[:n]); err != nil {
			return err
		}
		hit, err := decodeHit(data[:n], &lastSheet, &scratch)
		if err != nil {
			return err
		}
		if err := visit(pos, hit); err != nil {
			return err
		}
		pos += n + 4
	}
	return ctx.Err()
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

func asciiLower(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

// containsLower reports strings.Contains(strings.ToLower(s), lowerNeedle)
// without heap allocations on pure-ASCII inputs or verbatim UTF-8 matches.
func containsLower(s, lowerNeedle string, asciiNeedle bool) bool {
	if len(lowerNeedle) == 0 {
		return true
	}
	if !asciiNeedle {
		if strings.Contains(s, lowerNeedle) {
			return true
		}
		if isASCII(s) {
			return false
		}
		return strings.Contains(strings.ToLower(s), lowerNeedle)
	}
	nlen := len(lowerNeedle)
	if len(s) < nlen {
		if isASCII(s) {
			return false
		}
		return strings.Contains(strings.ToLower(s), lowerNeedle)
	}
	// Check if s is pure ASCII while scanning for a case-insensitive match.
	first := lowerNeedle[0]
	limit := len(s) - nlen
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b >= utf8.RuneSelf {
			return strings.Contains(strings.ToLower(s), lowerNeedle)
		}
		if i <= limit && asciiLower(b) == first {
			matched := true
			for j := 1; j < nlen; j++ {
				sj := s[i+j]
				if sj >= utf8.RuneSelf {
					return strings.Contains(strings.ToLower(s), lowerNeedle)
				}
				if asciiLower(sj) != lowerNeedle[j] {
					matched = false
					break
				}
			}
			if matched {
				return true
			}
		}
	}
	return false
}

// rawMayContainASCIINeedle returns false only when raw is pure ASCII without
// JSON escape sequences and does not contain lowerNeedle (ASCII case-folded).
// Skipping parseHitJSON on false eliminates all allocations for non-matching hits.
func rawMayContainASCIINeedle(raw []byte, lowerNeedle string) bool {
	if len(raw) < 2 || raw[0] != '{' || raw[len(raw)-1] != '}' {
		return true
	}
	if bytes.IndexByte(raw, '\\') >= 0 {
		return true
	}
	nlen := len(lowerNeedle)
	first := lowerNeedle[0]
	limit := len(raw) - nlen
	for i := 0; i < len(raw); i++ {
		b := raw[i]
		if b >= utf8.RuneSelf {
			return true
		}
		if i <= limit && asciiLower(b) == first {
			matched := true
			for j := 1; j < nlen; j++ {
				rj := raw[i+j]
				if rj >= utf8.RuneSelf {
					return true
				}
				if asciiLower(rj) != lowerNeedle[j] {
					matched = false
					break
				}
			}
			if matched {
				return true
			}
		}
	}
	return false
}

func walkFiltered(ctx context.Context, r io.Reader, size int64, sheetFilter, needle string, asciiNeedle bool, visit func(int64, Hit) error) error {
	br := bufio.NewReaderSize(r, 64<<10)
	var head [4]byte
	var data []byte
	var scratch []byte
	var lastSheet string
	records := 0
	for pos := int64(0); pos < size; {
		if records&511 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		records++
		if _, err := io.ReadFull(br, head[:]); err != nil {
			return err
		}
		n := int64(binary.LittleEndian.Uint32(head[:]))
		if n <= 0 || n > formats.SearchRecordBytes || n > size-pos-4 {
			return errors.New("搜索结果记录损坏")
		}
		if int64(cap(data)) < n {
			data = make([]byte, n)
		}
		if _, err := io.ReadFull(br, data[:n]); err != nil {
			return err
		}
		raw := data[:n]
		if needle != "" && asciiNeedle && !rawMayContainASCIINeedle(raw, needle) {
			pos += n + 4
			continue
		}
		hit, err := decodeHit(raw, &lastSheet, &scratch)
		if err != nil {
			return err
		}
		if sheetFilter != "" && sheetFilter != hit.Sheet {
			pos += n + 4
			continue
		}
		if needle != "" &&
			!containsLower(hit.Sheet, needle, asciiNeedle) &&
			!containsLower(hit.Ref, needle, asciiNeedle) &&
			!containsLower(hit.Formula, needle, asciiNeedle) &&
			!containsLower(hit.Value, needle, asciiNeedle) {
			pos += n + 4
			continue
		}
		if err := visit(pos, hit); err != nil {
			return err
		}
		pos += n + 4
	}
	return ctx.Err()
}

type Filter struct{ Text, Sheet string }

func (s *Store) visit(ctx context.Context, start int64, f Filter, visit func(int64, Hit) error) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed || !s.sealed {
		return errors.New("搜索结果尚未就绪或已释放")
	}
	if start < 0 || start > s.size {
		return errors.New("结果游标越界")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	needle := strings.ToLower(strings.TrimSpace(f.Text))
	asciiNeedle := isASCII(needle)
	if f.Sheet != "" && !s.sheetSpanLost {
		spans := s.sheetSpans[f.Sheet]
		for _, span := range spans {
			lo, hi := span[0], span[1]
			if hi <= start {
				continue
			}
			if lo < start {
				lo = start
			}
			err := walkFiltered(ctx, io.NewSectionReader(s.file, lo, hi-lo), hi-lo, f.Sheet, needle, asciiNeedle, func(pos int64, h Hit) error {
				return visit(lo+pos, h)
			})
			if err != nil {
				return err
			}
		}
		return nil
	}
	return walkFiltered(ctx, io.NewSectionReader(s.file, start, s.size-start), s.size-start, f.Sheet, needle, asciiNeedle, func(pos int64, h Hit) error {
		return visit(start+pos, h)
	})
}

type Page struct {
	Matches        []Hit `json:"matches"`
	Next           int64 `json:"next"`
	More           bool  `json:"more"`
	PreviewClipped bool  `json:"previewClipped"`
}

func preview(value string) (string, bool) {
	count := 0
	for i := range value {
		if count == formats.SearchPreviewRunes {
			return value[:i] + "…", true
		}
		count++
	}
	return value, false
}

func (s *Store) Page(ctx context.Context, start int64, f Filter) (Page, error) {
	page := Page{Matches: []Hit{}}
	stop := errors.New("page complete")
	err := s.visit(ctx, start, f, func(pos int64, h Hit) error {
		if len(page.Matches) == formats.SearchPageRows {
			page.Next = pos
			page.More = true
			return stop
		}
		var a, b bool
		h.Value, a = preview(h.Value)
		h.Formula, b = preview(h.Formula)
		page.PreviewClipped = page.PreviewClipped || a || b
		page.Matches = append(page.Matches, h)
		return nil
	})
	if err == stop {
		err = nil
	}
	return page, err
}

func (s *Store) CSV(ctx context.Context, w io.Writer, f Filter) error {
	out := bufio.NewWriterSize(w, 64<<10)
	if _, err := io.WriteString(out, "\ufeff工作表,单元格,缓存显示值,原始公式\r\n"); err != nil {
		return err
	}
	err := s.visit(ctx, 0, f, func(_ int64, h Hit) error {
		fields := [4]string{h.Sheet, h.Ref, h.Value, h.Formula}
		for i, v := range fields {
			if i > 0 {
				if err := out.WriteByte(','); err != nil {
					return err
				}
			}
			left := strings.TrimLeftFunc(v, unicode.IsSpace)
			if len(left) > 0 && strings.ContainsAny(left[:1], "=+-@") {
				v = "'" + v
			}
			if err := separated.WriteField(out, v, ',', true); err != nil {
				return err
			}
		}
		_, err := out.WriteString("\r\n")
		return err
	})
	if err != nil {
		return err
	}
	return out.Flush()
}
