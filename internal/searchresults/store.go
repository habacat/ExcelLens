// Package searchresults stores full search hits on disk and reads bounded pages.
package searchresults

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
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

type Filter struct{ Text, Sheet string }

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
