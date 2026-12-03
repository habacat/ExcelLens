package editfile

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strconv"
	"sync"
	"unicode/utf8"

	"excellens/internal/formats"
)

const (
	xmlNS       = "http://www.w3.org/XML/1998/namespace"
	acNS        = "http://schemas.microsoft.com/office/spreadsheetml/2009/9/ac"
	revision2NS = "http://schemas.microsoft.com/office/spreadsheetml/2015/revision2"
)

var (
	commentStart = []byte("<!--")
	doubleDash   = []byte("--")
	cdataStart   = []byte("<![CDATA[")
	cdataEnd     = []byte("]]>")
	piEnd        = []byte("?>")
	mainNSBytes  = []byte(mainNS)
	sheetBufPool = sync.Pool{
		New: func() any {
			b := make([]byte, 256<<10)
			return &b
		},
	}
	smallStyleStrings [256]string
)

func init() {
	for i := range smallStyleStrings {
		smallStyleStrings[i] = strconv.Itoa(i)
	}
}

func parseCanonicalPositiveIntBytes(b []byte, limit int) (int, bool) {
	if len(b) == 0 || b[0] < '1' || b[0] > '9' {
		return 0, false
	}
	n := 0
	for _, c := range b {
		if c < '0' || c > '9' {
			return 0, false
		}
		if n > (limit-int(c-'0'))/10 {
			return 0, false
		}
		n = n*10 + int(c-'0')
	}
	return n, n >= 1 && n <= limit
}

func parseCanonicalNonNegIntBytes(b []byte, limit int) (int, bool) {
	if len(b) == 0 || limit < 0 {
		return 0, false
	}
	if b[0] == '0' {
		return 0, len(b) == 1
	}
	return parseCanonicalPositiveIntBytes(b, limit)
}

// parseCanonicalCellRefBytes validates canonical A1 coordinates (uppercase A..XFD,
// positive row 1..1048576, no leading zeros, no $, no whitespace) with zero allocations.
func parseCanonicalCellRefBytes(b []byte) (col, row int, ok bool) {
	n := len(b)
	if n < 2 || n > 10 {
		return 0, 0, false
	}
	i := 0
	for i < n && i < 3 {
		c := b[i]
		if c < 'A' || c > 'Z' {
			break
		}
		col = col*26 + int(c-'A'+1)
		i++
	}
	if i == 0 || i == n || col > formats.ExcelColumns {
		return 0, 0, false
	}
	if b[i] < '1' || b[i] > '9' {
		return 0, 0, false
	}
	for ; i < n; i++ {
		c := b[i]
		if c < '0' || c > '9' {
			return 0, 0, false
		}
		row = row*10 + int(c-'0')
		if row > formats.ExcelRows {
			return 0, 0, false
		}
	}
	return col, row, true
}

func (p *xlsxPackage) validStyleBytes(b []byte) bool {
	if len(b) == 0 || (len(b) == 1 && b[0] == '0') {
		return true
	}
	_, ok := parseCanonicalPositiveIntBytes(b, min(p.styles-1, formats.EditXLSXStyleIndex))
	return ok
}

func internStyleBytes(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	if n, ok := parseCanonicalNonNegIntBytes(b, len(smallStyleStrings)-1); ok {
		return smallStyleStrings[n]
	}
	return string(b)
}

func internCellKindBytes(b []byte) string {
	switch string(b) {
	case "":
		return ""
	case "n":
		return "n"
	case "s":
		return "s"
	case "b":
		return "b"
	case "e":
		return "e"
	case "str":
		return "str"
	case "d":
		return "d"
	case "inlineStr":
		return "inlineStr"
	default:
		return string(b)
	}
}

func isTrueBytes(b []byte) bool {
	return (len(b) == 1 && b[0] == '1') || string(b) == "true"
}

func ruleBoolBytes(b []byte) bool {
	switch string(b) {
	case "0", "1", "false", "true":
		return true
	}
	return false
}

func isXMLSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n'
}

func isASCIIXMLNameStart(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || b == '_'
}

func isASCIIXMLNameChar(b byte) bool {
	return isASCIIXMLNameStart(b) || (b >= '0' && b <= '9') || b == '-' || b == '.' || b == ':'
}

func validXMLCharRune(r rune) bool {
	return r == 0x09 || r == 0x0A || r == 0x0D ||
		(r >= 0x20 && r <= 0xD7FF) ||
		(r >= 0xE000 && r <= 0xFFFD) ||
		(r >= 0x10000 && r <= 0x10FFFF)
}

// validateCleanTextBytes verifies a slice without '&' or '\r' contains only
// valid XML 1.0 characters, valid UTF-8, and no unescaped "]]>".
func validateCleanTextBytes(b []byte) bool {
	nonASCII := false
	for i, c := range b {
		if c < 0x20 {
			if c != '\t' && c != '\n' {
				return false
			}
		} else if c == '>' {
			if i >= 2 && b[i-1] == ']' && b[i-2] == ']' {
				return false
			}
		} else if c >= 0x80 {
			nonASCII = true
		}
	}
	if !nonASCII {
		return true
	}
	for i := 0; i < len(b); {
		if b[i] < 0x80 {
			i++
			continue
		}
		r, sz := utf8.DecodeRune(b[i:])
		if r == utf8.RuneError && sz == 1 || !validXMLCharRune(r) {
			return false
		}
		i += sz
	}
	return true
}

// validateSkipTextBytes validates plain text skipped by officeWalkFast: rejects
// entities ('&'), unescaped "]]>", illegal XML 1.0 control bytes, and invalid UTF-8.
func validateSkipTextBytes(b []byte) bool {
	nonASCII := false
	for i, c := range b {
		if c < 0x20 {
			if c != '\t' && c != '\n' && c != '\r' {
				return false
			}
		} else if c == '&' {
			return false
		} else if c == '>' {
			if i >= 2 && b[i-1] == ']' && b[i-2] == ']' {
				return false
			}
		} else if c >= 0x80 {
			nonASCII = true
		}
	}
	if !nonASCII {
		return true
	}
	for i := 0; i < len(b); {
		if b[i] < 0x80 {
			i++
			continue
		}
		r, sz := utf8.DecodeRune(b[i:])
		if r == utf8.RuneError && sz == 1 || !validXMLCharRune(r) {
			return false
		}
		i += sz
	}
	return true
}

// trimIncompleteUTF8 backs safe up to the start of a trailing UTF-8 rune only
// when that rune is incomplete at avail[:safe]. Complete 2-, 3-, and 4-byte
// runes ending at safe are left intact.
func trimIncompleteUTF8(avail []byte, safe int) int {
	if safe <= 0 || avail[safe-1] < 0x80 {
		return safe
	}
	limit := max(0, safe-utf8.UTFMax)
	for k := safe - 1; k >= limit; k-- {
		if utf8.RuneStart(avail[k]) {
			if !utf8.FullRune(avail[k:safe]) {
				return k
			}
			return safe
		}
	}
	return safe
}

// unescapeXMLBytes decodes XML entities and normalizes CR/CRLF to LF into dst.
// Returns ok=false on any invalid entity, unescaped "]]>", invalid UTF-8, or illegal XML character.
func unescapeXMLBytes(dst, src []byte) ([]byte, bool) {
	for i := 0; i < len(src); {
		c := src[i]
		if c == '\r' {
			dst = append(dst, '\n')
			if i+1 < len(src) && src[i+1] == '\n' {
				i += 2
			} else {
				i++
			}
			continue
		}
		if c == '&' {
			semi := bytes.IndexByte(src[i+1:], ';')
			if semi <= 0 || semi > 16 {
				return dst, false
			}
			ent := src[i+1 : i+1+semi]
			i += semi + 2
			switch string(ent) {
			case "amp":
				dst = append(dst, '&')
			case "lt":
				dst = append(dst, '<')
			case "gt":
				dst = append(dst, '>')
			case "quot":
				dst = append(dst, '"')
			case "apos":
				dst = append(dst, '\'')
			default:
				if ent[0] != '#' || len(ent) < 2 {
					return dst, false
				}
				var v rune
				if ent[1] == 'x' {
					if len(ent) < 3 {
						return dst, false
					}
					for _, h := range ent[2:] {
						var d rune
						switch {
						case h >= '0' && h <= '9':
							d = rune(h - '0')
						case h >= 'a' && h <= 'f':
							d = rune(h-'a') + 10
						case h >= 'A' && h <= 'F':
							d = rune(h-'A') + 10
						default:
							return dst, false
						}
						v = v*16 + d
						if v > 0x10FFFF {
							return dst, false
						}
					}
				} else {
					for _, d := range ent[1:] {
						if d < '0' || d > '9' {
							return dst, false
						}
						v = v*10 + rune(d-'0')
						if v > 0x10FFFF {
							return dst, false
						}
					}
				}
				if !validXMLCharRune(v) {
					return dst, false
				}
				dst = utf8.AppendRune(dst, v)
			}
			continue
		}
		if c == '>' && i >= 2 && src[i-1] == ']' && src[i-2] == ']' {
			return dst, false
		}
		if c < 0x20 {
			if c != '\t' && c != '\n' {
				return dst, false
			}
			dst = append(dst, c)
			i++
			continue
		}
		if c >= 0x80 {
			r, sz := utf8.DecodeRune(src[i:])
			if r == utf8.RuneError && sz == 1 || !validXMLCharRune(r) {
				return dst, false
			}
			dst = append(dst, src[i:i+sz]...)
			i += sz
			continue
		}
		dst = append(dst, c)
		i++
	}
	return dst, true
}

func unescapeXMLAlloc(src []byte) ([]byte, bool) {
	return unescapeXMLBytes(make([]byte, 0, len(src)), src)
}

type officeWindowCapture struct {
	sbr      *sheetBufReader
	data     []byte
	pieces   []officePiece
	selected bool
	cursor   int64
	flushed  int64
	limit    int
}

func (c *officeWindowCapture) beforeFill(s *sheetBufReader) error {
	if !c.selected || s.r <= 0 {
		return nil
	}
	newBase := s.baseOff + int64(s.r)
	if newBase <= c.flushed {
		return nil
	}
	from := max(c.flushed, s.baseOff)
	chunk := s.buf[int(from-s.baseOff):s.r]
	// Allow up to 1 MiB transient lookahead headroom while xml.Decoder scans a
	// boundary tag; exact c.limit is enforced when each piece closes.
	if len(c.data)+len(chunk) > c.limit+(1<<20) {
		return fmt.Errorf("%w：单次选区的工作表数据过大", ErrXLSX)
	}
	c.data = append(c.data, chunk...)
	c.flushed = newBase
	return nil
}

func (c *officeWindowCapture) startPiece(at int64) error {
	c.selected = true
	c.cursor = at
	c.flushed = at
	s := c.sbr
	if s != nil && at < s.baseOff {
		var ok bool
		c.data, ok = s.appendRange(c.data, at, s.baseOff)
		if !ok {
			return ErrXLSX
		}
		if len(c.data) > c.limit+(1<<20) {
			return fmt.Errorf("%w：单次选区的工作表数据过大", ErrXLSX)
		}
		c.flushed = s.baseOff
	}
	return nil
}

func (c *officeWindowCapture) endPiece(at int64) error {
	if at < c.cursor {
		return ErrXLSX
	}
	if at == c.cursor {
		c.selected = false
		return nil
	}
	pieceLen := int(at - c.cursor)
	if c.flushed > at {
		rewind := int(c.flushed - at)
		if rewind > len(c.data) {
			return ErrXLSX
		}
		c.data = c.data[:len(c.data)-rewind]
		c.flushed = at
	} else if at > c.flushed {
		s := c.sbr
		if s == nil {
			return ErrXLSX
		}
		var ok bool
		c.data, ok = s.appendRange(c.data, c.flushed, at)
		if !ok {
			return ErrXLSX
		}
		c.flushed = at
	}
	if len(c.data) > c.limit {
		return fmt.Errorf("%w：单次选区的工作表数据过大", ErrXLSX)
	}
	localStart := len(c.data) - pieceLen
	c.pieces = append(c.pieces, officePiece{local: localStart, source: int(c.cursor), length: pieceLen})
	c.selected = false
	return nil
}

func (c *officeWindowCapture) finish() error {
	if c.selected && c.sbr != nil {
		return c.endPiece(c.sbr.total)
	}
	return nil
}

type sheetBufReader struct {
	ctx         context.Context
	src         io.Reader
	buf         []byte
	r, w        int
	baseOff     int64
	total       int64
	limit       int64
	expected    int64
	skip        int
	fastSkip    int64
	eof         bool
	err         error
	prefix      []byte
	capturing   bool
	record      []byte
	recordStart int64
	winCap      *officeWindowCapture
}

func (s *sheetBufReader) appendRange(dst []byte, from, to int64) ([]byte, bool) {
	if to <= from {
		return dst, true
	}
	if from < s.baseOff {
		recEnd := min(to, s.baseOff)
		if !s.capturing || from < s.recordStart || recEnd > s.recordStart+int64(len(s.record)) {
			return dst, false
		}
		dst = append(dst, s.record[int(from-s.recordStart):int(recEnd-s.recordStart)]...)
		from = recEnd
	}
	if from < to {
		bufEnd := s.baseOff + int64(s.w)
		if from < s.baseOff || to > bufEnd {
			return dst, false
		}
		dst = append(dst, s.buf[int(from-s.baseOff):int(to-s.baseOff)]...)
	}
	return dst, true
}

func newSheetBufReaderFromBytes(ctx context.Context, data []byte) *sheetBufReader {
	return &sheetBufReader{
		ctx:      ctx,
		buf:      data,
		w:        len(data),
		total:    int64(len(data)),
		expected: -1,
		eof:      true,
	}
}

func newSheetBufReader(ctx context.Context, src io.Reader, limit, expected int64) (*sheetBufReader, func()) {
	bp := sheetBufPool.Get().(*[]byte)
	s := &sheetBufReader{
		ctx:      ctx,
		src:      src,
		buf:      *bp,
		limit:    limit,
		expected: expected,
	}
	release := func() {
		if cap(s.buf) == 256<<10 {
			b := s.buf[:cap(s.buf)]
			*bp = b
			sheetBufPool.Put(bp)
		}
		s.buf = nil
	}
	return s, release
}

func (s *sheetBufReader) streamOffset() int64 {
	return s.baseOff + int64(s.r)
}

func (s *sheetBufReader) fill() error {
	if s.eof {
		return io.EOF
	}
	if s.err != nil {
		return s.err
	}
	if err := s.ctx.Err(); err != nil {
		s.err = err
		return err
	}
	if s.r > 0 {
		if s.winCap != nil {
			if err := s.winCap.beforeFill(s); err != nil {
				s.err = err
				return err
			}
		}
		if s.r < s.w {
			copy(s.buf, s.buf[s.r:s.w])
			s.w -= s.r
		} else {
			s.w = 0
		}
		s.baseOff += int64(s.r)
		s.r = 0
	}
	if s.w == len(s.buf) {
		const maxBuf = 4 << 20
		if len(s.buf) >= maxBuf {
			s.err = ErrXLSX
			return ErrXLSX
		}
		next := make([]byte, min(len(s.buf)*2, maxBuf))
		copy(next, s.buf[:s.w])
		s.buf = next
	}
	for {
		n, err := s.src.Read(s.buf[s.w:])
		if n > 0 {
			s.w += n
			s.total += int64(n)
			if s.limit > 0 && s.total > s.limit {
				s.err = ErrXLSX
				return ErrXLSX
			}
			if err == io.EOF {
				s.eof = true
			} else if err != nil {
				s.err = err
			}
			return nil
		}
		if err == io.EOF {
			s.eof = true
			return io.EOF
		}
		if err != nil {
			s.err = err
			return err
		}
		if cerr := s.ctx.Err(); cerr != nil {
			s.err = cerr
			return cerr
		}
	}
}

func (s *sheetBufReader) skipBOM() error {
	for s.w-s.r < 3 && !s.eof {
		err := s.fill()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
	}
	if s.w-s.r >= 3 && s.buf[s.r] == 0xef && s.buf[s.r+1] == 0xbb && s.buf[s.r+2] == 0xbf {
		s.r += 3
		s.skip = 3
	}
	return nil
}

func (s *sheetBufReader) Read(p []byte) (int, error) {
	if len(s.prefix) > 0 {
		n := copy(p, s.prefix)
		s.prefix = s.prefix[n:]
		return n, nil
	}
	if s.r == s.w {
		if err := s.fill(); err != nil {
			return 0, err
		}
	}
	n := copy(p, s.buf[s.r:s.w])
	if s.capturing {
		s.record = append(s.record, s.buf[s.r:s.r+n]...)
	}
	s.r += n
	return n, nil
}

func (s *sheetBufReader) ReadByte() (byte, error) {
	if len(s.prefix) > 0 {
		b := s.prefix[0]
		s.prefix = s.prefix[1:]
		return b, nil
	}
	if s.r == s.w {
		if err := s.fill(); err != nil {
			return 0, err
		}
	}
	b := s.buf[s.r]
	s.r++
	if s.capturing {
		s.record = append(s.record, b)
	}
	return b, nil
}

func (s *sheetBufReader) ensureAvail(n int) error {
	for s.w-s.r < n {
		err := s.fill()
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *sheetBufReader) checkEOF() error {
	if s.err != nil {
		return s.err
	}
	if s.expected >= 0 && s.total != s.expected {
		return ErrXLSX
	}
	return nil
}

// skipWSAndComments skips XML whitespace and <!-- ... --> comments between tags.
// Returns fallback=true (leaving s.r at the offending byte) if non-whitespace text,
// EOF, or an unsupported <! / <? construct is encountered.
func (s *sheetBufReader) skipWSAndComments() (fallback bool, err error) {
	for {
		if s.r == s.w {
			if err := s.fill(); err != nil {
				if err == io.EOF {
					return true, nil
				}
				return false, err
			}
		}
		for s.r < s.w && isXMLSpace(s.buf[s.r]) {
			s.r++
		}
		if s.r == s.w {
			continue
		}
		if s.buf[s.r] != '<' {
			return true, nil
		}
		// Ensure at least 2 bytes to inspect after '<'.
		if s.w-s.r < 2 {
			if err := s.ensureAvail(2); err != nil {
				if err == io.EOF {
					return true, nil
				}
				return false, err
			}
		}
		next := s.buf[s.r+1]
		if next == '!' {
			if s.w-s.r < 4 {
				if err := s.ensureAvail(4); err != nil {
					if err == io.EOF {
						return true, nil
					}
					return false, err
				}
			}
			if bytes.Equal(s.buf[s.r:s.r+4], commentStart) {
				fb, err := s.skipComment()
				if err != nil {
					return false, err
				}
				if fb {
					return true, nil
				}
				continue
			}
			return true, nil
		}
		if next == '?' {
			return true, nil
		}
		return false, nil
	}
}

// skipComment skips a well-formed XML 1.0 comment starting at s.buf[s.r:s.r+4] == "<!--".
// Rejects any "--" before "-->" (including "<!-- a --->", "<!-- a -- b -->") and
// unclosed comments (including "<!--->"). Leaves s.r at "<!--" and returns fallback=true
// when the invalid comment fits within the rewind window so xml.Decoder handles it identically.
func (s *sheetBufReader) skipComment() (fallback bool, err error) {
	const rewindLimit = 64 << 10
	scan := s.r + 4
	advanced := false
	for {
		if idx := bytes.Index(s.buf[scan:s.w], doubleDash); idx >= 0 {
			pos := scan + idx
			if pos+2 < s.w {
				if s.buf[pos+2] == '>' {
					s.r = pos + 3
					return false, nil
				}
				if !advanced {
					return true, nil
				}
				return false, fmt.Errorf("%w：XML 不完整或无效", ErrXLSX)
			}
			if s.eof {
				if !advanced {
					return true, nil
				}
				return false, fmt.Errorf("%w：XML 不完整或无效", ErrXLSX)
			}
			if !advanced && s.w-s.r < rewindLimit && s.w-s.r < len(s.buf) {
				oldR := s.r
				nextScan := pos - oldR
				if err := s.fill(); err != nil {
					if err == io.EOF {
						return true, nil
					}
					return false, err
				}
				scan = nextScan
			} else {
				s.r = pos
				advanced = true
				if err := s.fill(); err != nil {
					if err == io.EOF {
						return false, fmt.Errorf("%w：XML 不完整或无效", ErrXLSX)
					}
					return false, err
				}
				scan = s.r
			}
			continue
		}
		if s.eof {
			if !advanced {
				return true, nil
			}
			return false, fmt.Errorf("%w：XML 不完整或无效", ErrXLSX)
		}
		nextPos := max(scan, s.w-1)
		if !advanced && s.w-s.r < rewindLimit && s.w-s.r < len(s.buf) {
			oldR := s.r
			nextScan := nextPos - oldR
			if err := s.fill(); err != nil {
				if err == io.EOF {
					return true, nil
				}
				return false, err
			}
			scan = nextScan
		} else {
			s.r = nextPos
			advanced = true
			if err := s.fill(); err != nil {
				if err == io.EOF {
					return false, fmt.Errorf("%w：XML 不完整或无效", ErrXLSX)
				}
				return false, err
			}
			scan = s.r
		}
	}
}

func (s *sheetBufReader) skipCDATA() error {
	s.r += len(cdataStart)
	for {
		if idx := bytes.Index(s.buf[s.r:s.w], cdataEnd); idx >= 0 {
			s.r += idx + len(cdataEnd)
			return nil
		}
		if s.w-s.r > 2 {
			s.r = s.w - 2
		}
		if err := s.fill(); err != nil {
			if err == io.EOF {
				return fmt.Errorf("%w：XML 不完整或无效", ErrXLSX)
			}
			return err
		}
	}
}

func (s *sheetBufReader) skipPI() error {
	s.r += 2
	for {
		if idx := bytes.Index(s.buf[s.r:s.w], piEnd); idx >= 0 {
			s.r += idx + len(piEnd)
			return nil
		}
		if s.w-s.r > 1 {
			s.r = s.w - 1
		}
		if err := s.fill(); err != nil {
			if err == io.EOF {
				return fmt.Errorf("%w：XML 不完整或无效", ErrXLSX)
			}
			return err
		}
	}
}

// readTagSlice reads a single XML start or end tag starting at s.buf[s.r] == '<'.
// On fallback (ok=false), s.r is left unchanged pointing at '<'.
func (s *sheetBufReader) readTagSlice() (tag []byte, from, to int, ok bool, err error) {
	i := s.r + 1
	var quote byte
	for {
		buf := s.buf
		w := s.w
		for i < w {
			b := buf[i]
			if quote == 0 {
				if b == '>' {
					from = int(s.baseOff) + s.r
					to = int(s.baseOff) + i + 1
					tag = buf[s.r : i+1]
					s.r = i + 1
					return tag, from, to, true, nil
				}
				switch b {
				case '"', '\'':
					quote = b
				case '<':
					return nil, 0, 0, false, nil
				}
			} else {
				switch b {
				case quote:
					quote = 0
				case '<':
					return nil, 0, 0, false, nil
				}
			}
			i++
		}
		oldR := s.r
		if err := s.fill(); err != nil {
			if err == io.EOF {
				return nil, 0, 0, false, nil
			}
			return nil, 0, 0, false, err
		}
		i -= oldR
	}
}

// readElementText reads character data and comments inside <v>, <f>, or <t>
// until its matching closing tag </closeName>. On any exotic construct (child tag,
// CDATA, PI, invalid entity, EOF), flushes clean text into dst, leaves s.r at the
// offending byte, and returns fallback=true.
func (s *sheetBufReader) readElementText(dst []byte, maxBytes int, closeName []byte) (out []byte, endFrom, endTo int, fallback bool, err error) {
	out = dst
	for {
		if s.r == s.w {
			if err := s.fill(); err != nil {
				if err == io.EOF {
					return out, 0, 0, true, nil
				}
				return out, 0, 0, false, err
			}
		}
		lt := bytes.IndexByte(s.buf[s.r:s.w], '<')
		if lt > 0 {
			chunk := s.buf[s.r : s.r+lt]
			if bytes.IndexByte(chunk, '&') < 0 && bytes.IndexByte(chunk, '\r') < 0 {
				if !validateCleanTextBytes(chunk) {
					return out, 0, 0, true, nil
				}
				if maxBytes > 0 && len(out)+len(chunk) >= maxBytes {
					return out, 0, 0, false, fmt.Errorf("%w：公式原文超出编辑容量", ErrXLSX)
				}
				out = append(out, chunk...)
				s.r += lt
			} else {
				nextOut, ok := unescapeXMLBytes(out, chunk)
				if !ok {
					return out, 0, 0, true, nil
				}
				if maxBytes > 0 && len(nextOut) >= maxBytes {
					return nextOut, 0, 0, false, fmt.Errorf("%w：公式原文超出编辑容量", ErrXLSX)
				}
				out = nextOut
				s.r += lt
			}
		} else if lt < 0 {
			avail := s.buf[s.r:s.w]
			safe := len(avail)
			if !s.eof {
				// Avoid splitting CRLF, "]]>", an entity reference, or a UTF-8 rune across buffer refill.
				if safe > 0 && avail[safe-1] == ']' {
					if safe >= 2 && avail[safe-2] == ']' {
						safe -= 2
					} else {
						safe--
					}
				}
				if safe > 0 && avail[safe-1] == '\r' {
					safe--
				}
				back := min(safe, 18)
				if amp := bytes.LastIndexByte(avail[safe-back:safe], '&'); amp >= 0 {
					tail := avail[safe-back+amp : safe]
					if bytes.IndexByte(tail, ';') < 0 {
						safe = safe - back + amp
					}
				}
				safe = trimIncompleteUTF8(avail, safe)
			}
			if safe > 0 {
				chunk := avail[:safe]
				if bytes.IndexByte(chunk, '&') < 0 && bytes.IndexByte(chunk, '\r') < 0 {
					if !validateCleanTextBytes(chunk) {
						return out, 0, 0, true, nil
					}
					if maxBytes > 0 && len(out)+len(chunk) >= maxBytes {
						return out, 0, 0, false, fmt.Errorf("%w：公式原文超出编辑容量", ErrXLSX)
					}
					out = append(out, chunk...)
					s.r += safe
				} else {
					nextOut, ok := unescapeXMLBytes(out, chunk)
					if !ok {
						return out, 0, 0, true, nil
					}
					if maxBytes > 0 && len(nextOut) >= maxBytes {
						return nextOut, 0, 0, false, fmt.Errorf("%w：公式原文超出编辑容量", ErrXLSX)
					}
					out = nextOut
					s.r += safe
				}
			}
			if err := s.fill(); err != nil {
				if err == io.EOF {
					return out, 0, 0, true, nil
				}
				return out, 0, 0, false, err
			}
			continue
		}

		// Now s.buf[s.r] == '<'. Fast path for exact </closeName>.
		need := 3 + len(closeName)
		if s.r+need <= s.w && s.buf[s.r+1] == '/' && bytes.Equal(s.buf[s.r+2:s.r+2+len(closeName)], closeName) && s.buf[s.r+2+len(closeName)] == '>' {
			endFrom = int(s.baseOff) + s.r
			endTo = endFrom + need
			s.r += need
			return out, endFrom, endTo, false, nil
		}
		if s.w-s.r < 2 {
			if err := s.ensureAvail(2); err != nil {
				if err == io.EOF {
					return out, 0, 0, true, nil
				}
				return out, 0, 0, false, err
			}
		}
		if s.buf[s.r+1] == '/' {
			tag, tf, tt, ok, err := s.readTagSlice()
			if err != nil {
				return out, 0, 0, false, err
			}
			if !ok {
				return out, 0, 0, true, nil
			}
			if matchFastEndTag(tag, closeName) {
				return out, tf, tt, false, nil
			}
			s.r -= len(tag)
			return out, 0, 0, true, nil
		}
		if s.buf[s.r+1] == '!' {
			if s.w-s.r < 4 {
				if err := s.ensureAvail(4); err != nil {
					if err == io.EOF {
						return out, 0, 0, true, nil
					}
					return out, 0, 0, false, err
				}
			}
			if bytes.Equal(s.buf[s.r:s.r+4], commentStart) {
				fb, err := s.skipComment()
				if err != nil {
					return out, 0, 0, false, err
				}
				if fb {
					return out, 0, 0, true, nil
				}
				continue
			}
		}
		return out, 0, 0, true, nil
	}
}

// skipToCloseSheetData jumps directly to </closeName> (respecting comments,
// CDATA sections, and processing instructions) for verified formula-free sheets
// once all target rows have been collected.
func (s *sheetBufReader) skipToCloseSheetData(closeName []byte) (bool, error) {
	const (
		specialNone = iota
		specialComment
		specialCDATA
		specialPI
		specialRefill
	)
	needle := make([]byte, 2+len(closeName))
	needle[0] = '<'
	needle[1] = '/'
	copy(needle[2:], closeName)
	// Pick a byte inside needle that is rare in cell XML (avoiding '<' and '/',
	// which appear in every tag). 'h' in "sheetData" rarely occurs in cell data.
	pivotIdx := 2
	for i := 2; i < len(needle); i++ {
		if needle[i] == 'h' || needle[i] == 'D' {
			pivotIdx = i
			if needle[i] == 'h' {
				break
			}
		}
	}
	pivotByte := needle[pivotIdx]
	keep := max(len(needle), len(cdataStart))
	for {
		avail := s.buf[s.r:s.w]
		// Scan for needle via pivotByte to avoid millions of '<' false positives.
		idx := -1
		for off := pivotIdx; off < len(avail); {
			b := bytes.IndexByte(avail[off:], pivotByte)
			if b < 0 {
				break
			}
			cand := off + b - pivotIdx
			if cand+len(needle) <= len(avail) && bytes.Equal(avail[cand:cand+len(needle)], needle) {
				idx = cand
				break
			}
			off = off + b + 1
		}
		searchEnd := len(avail)
		if idx >= 0 {
			searchEnd = idx
		}
		// Find the earliest comment (<!--), CDATA (<![CDATA[), or PI (<?) before idx.
		specialPos := -1
		specialKind := specialNone
		for off := 0; off < searchEnd; {
			b := bytes.IndexByte(avail[off:searchEnd], '!')
			if b < 0 {
				break
			}
			pos := off + b
			if pos >= 1 && avail[pos-1] == '<' {
				start := pos - 1
				rem := avail[start:]
				if len(rem) >= 4 && bytes.Equal(rem[:4], commentStart) {
					specialPos = start
					specialKind = specialComment
					break
				}
				if len(rem) >= len(cdataStart) && bytes.Equal(rem[:len(cdataStart)], cdataStart) {
					specialPos = start
					specialKind = specialCDATA
					break
				}
				if !s.eof && ((len(rem) < 4 && bytes.HasPrefix(commentStart, rem)) || (len(rem) < len(cdataStart) && bytes.HasPrefix(cdataStart, rem))) {
					specialPos = start
					specialKind = specialRefill
					break
				}
			}
			off = pos + 1
		}
		piLimit := searchEnd
		if specialPos >= 0 {
			piLimit = specialPos
		}
		for off := 0; off < piLimit; {
			b := bytes.IndexByte(avail[off:piLimit], '?')
			if b < 0 {
				break
			}
			pos := off + b
			if pos >= 1 && avail[pos-1] == '<' {
				specialPos = pos - 1
				specialKind = specialPI
				break
			}
			off = pos + 1
		}
		if specialKind != specialNone {
			s.r += specialPos
			switch specialKind {
			case specialComment:
				fb, err := s.skipComment()
				if err != nil {
					return false, err
				}
				if fb {
					return false, fmt.Errorf("%w：XML 不完整或无效", ErrXLSX)
				}
			case specialCDATA:
				if err := s.skipCDATA(); err != nil {
					return false, err
				}
			case specialPI:
				if err := s.skipPI(); err != nil {
					return false, err
				}
			case specialRefill:
				if err := s.fill(); err != nil {
					if err == io.EOF {
						return false, nil
					}
					return false, err
				}
			}
			continue
		}
		if idx >= 0 {
			after := s.r + idx + len(needle)
			if after == s.w && !s.eof {
				s.r += idx
				if err := s.fill(); err != nil && err != io.EOF {
					return false, err
				}
				continue
			}
			if after < s.w && (s.buf[after] == '>' || isXMLSpace(s.buf[after])) {
				s.r += idx
				return true, nil
			}
			s.r += idx + len(needle)
			continue
		}
		if len(avail) > keep {
			s.r = s.w - keep
		}
		if err := s.fill(); err != nil {
			if err == io.EOF {
				return false, nil
			}
			return false, err
		}
	}
}

type nsTracker struct {
	defaultNS    string
	prefixes     map[string]string
	mainPrefix   []byte
	hasMainDef   bool
	defaultStack []bool // true => mainNS pushed by inline xmlns="mainNS"
}

func (n *nsTracker) applyStartAttrs(attrs []xml.Attr) {
	for _, a := range attrs {
		if a.Name.Space == "" && a.Name.Local == "xmlns" {
			n.defaultNS = a.Value
		} else if a.Name.Space == "xmlns" {
			if n.prefixes == nil {
				n.prefixes = map[string]string{}
			}
			n.prefixes[a.Name.Local] = a.Value
		}
	}
	n.hasMainDef = n.defaultNS == mainNS
}

func (n *nsTracker) currentDefaultIsMain() bool {
	if len(n.defaultStack) > 0 {
		return n.defaultStack[len(n.defaultStack)-1]
	}
	return n.hasMainDef
}

func (n *nsTracker) lookupPrefix(prefix []byte) (string, bool) {
	if string(prefix) == "xml" {
		return xmlNS, true
	}
	if len(n.mainPrefix) > 0 && bytes.Equal(prefix, n.mainPrefix) {
		return mainNS, true
	}
	uri, ok := n.prefixes[string(prefix)]
	return uri, ok
}

type parsedAttr struct {
	space string
	local []byte
	val   []byte
	isNS  bool
}

func attrBytes(attrs []parsedAttr, local string) ([]byte, bool) {
	for i := range attrs {
		if !attrs[i].isNS && attrs[i].space == "" && string(attrs[i].local) == local {
			return attrs[i].val, true
		}
	}
	return nil, false
}

func allowedMainAttrSpace(space string, local []byte) bool {
	switch space {
	case "", "xmlns":
		return true
	case markupNS:
		return string(local) == "Ignorable"
	case xmlNS:
		return string(local) == "space"
	case acNS:
		return string(local) == "dyDescent"
	case revisionNS, revision2NS:
		return string(local) == "uid"
	}
	return false
}

// parseFastOpenTag parses a start tag inside <sheetData> with zero allocations
// on the common path. Any exotic syntax, non-mainNS element, unsupported xmlns
// declaration, duplicate attribute, or non-ASCII tag/attr name returns fallback=true.
func parseFastOpenTag(tag []byte, ns *nsTracker, stackBuf *[16]parsedAttr) (rawName, local []byte, selfClose, hasMainXMLNS bool, attrs []parsedAttr, fallback bool) {
	if len(tag) < 3 || tag[0] != '<' || tag[len(tag)-1] != '>' || tag[1] == '/' || tag[1] == '!' || tag[1] == '?' {
		return nil, nil, false, false, nil, true
	}
	end := len(tag) - 1
	if tag[end-1] == '/' {
		selfClose = true
		end--
	}
	pos := 1
	if pos >= end || !isASCIIXMLNameStart(tag[pos]) {
		return nil, nil, false, false, nil, true
	}
	nameStart := pos
	colon := -1
	for pos < end && !isXMLSpace(tag[pos]) {
		b := tag[pos]
		if !isASCIIXMLNameChar(b) {
			return nil, nil, false, false, nil, true
		}
		if b == ':' {
			if colon >= 0 {
				return nil, nil, false, false, nil, true
			}
			colon = pos - nameStart
		}
		pos++
	}
	rawName = tag[nameStart:pos]
	if colon == 0 || colon == len(rawName)-1 {
		return nil, nil, false, false, nil, true
	}

	attrs = stackBuf[:0]
	for pos < end {
		wsStart := pos
		for pos < end && isXMLSpace(tag[pos]) {
			pos++
		}
		if pos == end {
			break
		}
		if pos == wsStart {
			// Missing whitespace between attributes.
			return nil, nil, false, false, nil, true
		}
		if len(attrs) >= 128 {
			return nil, nil, false, false, nil, true
		}
		aStart := pos
		if !isASCIIXMLNameStart(tag[pos]) {
			return nil, nil, false, false, nil, true
		}
		aColon := -1
		for pos < end && !isXMLSpace(tag[pos]) && tag[pos] != '=' {
			b := tag[pos]
			if !isASCIIXMLNameChar(b) {
				return nil, nil, false, false, nil, true
			}
			if b == ':' {
				if aColon >= 0 {
					return nil, nil, false, false, nil, true
				}
				aColon = pos - aStart
			}
			pos++
		}
		aRaw := tag[aStart:pos]
		if len(aRaw) == 0 || aColon == 0 || aColon == len(aRaw)-1 {
			return nil, nil, false, false, nil, true
		}
		for pos < end && isXMLSpace(tag[pos]) {
			pos++
		}
		if pos >= end || tag[pos] != '=' {
			return nil, nil, false, false, nil, true
		}
		pos++
		for pos < end && isXMLSpace(tag[pos]) {
			pos++
		}
		if pos >= end || (tag[pos] != '"' && tag[pos] != '\'') {
			return nil, nil, false, false, nil, true
		}
		quote := tag[pos]
		pos++
		vStart := pos
		for pos < end && tag[pos] != quote {
			pos++
		}
		if pos >= end {
			return nil, nil, false, false, nil, true
		}
		vRaw := tag[vStart:pos]
		pos++ // closing quote

		var val []byte
		if bytes.IndexByte(vRaw, '&') < 0 && bytes.IndexByte(vRaw, '\r') < 0 {
			if !validateCleanTextBytes(vRaw) {
				return nil, nil, false, false, nil, true
			}
			val = vRaw
		} else {
			var ok bool
			val, ok = unescapeXMLAlloc(vRaw)
			if !ok {
				return nil, nil, false, false, nil, true
			}
		}

		var pa parsedAttr
		if aColon < 0 {
			if string(aRaw) == "xmlns" {
				if !bytes.Equal(val, mainNSBytes) {
					return nil, nil, false, false, nil, true
				}
				hasMainXMLNS = true
				pa = parsedAttr{space: "", local: aRaw, val: val, isNS: true}
			} else {
				pa = parsedAttr{space: "", local: aRaw, val: val}
			}
		} else {
			prefix := aRaw[:aColon]
			aLocal := aRaw[aColon+1:]
			if string(prefix) == "xmlns" {
				// Defer xmlns:prefix declarations inside <sheetData> to xml.Decoder.
				return nil, nil, false, false, nil, true
			}
			uri, ok := ns.lookupPrefix(prefix)
			if !ok || !allowedMainAttrSpace(uri, aLocal) {
				return nil, nil, false, false, nil, true
			}
			pa = parsedAttr{space: uri, local: aLocal, val: val}
		}
		for i := range attrs {
			if attrs[i].space == pa.space && bytes.Equal(attrs[i].local, pa.local) {
				return nil, nil, false, false, nil, true
			}
		}
		attrs = append(attrs, pa)
	}

	// Resolve element namespace (taking any inline xmlns="mainNS" on this tag into account).
	if colon < 0 {
		if !hasMainXMLNS && !ns.currentDefaultIsMain() {
			return nil, nil, false, false, nil, true
		}
		local = rawName
	} else {
		uri, ok := ns.lookupPrefix(rawName[:colon])
		if !ok || uri != mainNS {
			return nil, nil, false, false, nil, true
		}
		local = rawName[colon+1:]
	}
	return rawName, local, selfClose, hasMainXMLNS, attrs, false
}

func matchFastEndTag(tag, openName []byte) bool {
	if len(tag) < 3+len(openName) || tag[0] != '<' || tag[1] != '/' || tag[len(tag)-1] != '>' {
		return false
	}
	if !bytes.Equal(tag[2:2+len(openName)], openName) {
		return false
	}
	for i := 2 + len(openName); i < len(tag)-1; i++ {
		if !isXMLSpace(tag[i]) {
			return false
		}
	}
	return true
}

func extractRawTagName(tag []byte) []byte {
	if len(tag) < 3 || tag[0] != '<' {
		return nil
	}
	end := len(tag) - 1
	if tag[end-1] == '/' {
		end--
	}
	pos := 1
	for pos < end && !isXMLSpace(tag[pos]) {
		pos++
	}
	return tag[1:pos]
}

type openTagFrame struct {
	name         []byte
	hasMainXMLNS bool
}

func buildFallbackReplay(frames []openTagFrame) []byte {
	if len(frames) == 0 {
		return nil
	}
	var out []byte
	for _, f := range frames {
		out = append(out, '<')
		out = append(out, f.name...)
		if f.hasMainXMLNS {
			out = append(out, ` xmlns="`...)
			out = append(out, mainNS...)
			out = append(out, '"')
		}
		out = append(out, '>')
	}
	return out
}

// walkWorksheetStream streams a worksheet XML part using xml.Decoder outside
// <sheetData> and invokes onSheetData (when non-nil) for the interior of a
// non-self-closing <sheetData> element. If onSheetData returns a replay prefix
// on an exotic construct, xml.Decoder seamlessly resumes from that exact byte.
func walkWorksheetStream(
	ctx context.Context,
	sbr *sheetBufReader,
	visit func(xmlEvent) error,
	onSheetData func(sbr *sheetBufReader, ns *nsTracker, closeName []byte) (replay []byte, skipStarts int, err error),
) error {
	if err := sbr.skipBOM(); err != nil {
		return err
	}
	sbr.capturing = true
	sbr.recordStart = int64(sbr.skip)
	sbr.record = sbr.record[:0]

	d := xml.NewDecoder(sbr)
	var stack []xml.Name
	var ns nsTracker
	roots := 0
	skipStarts := 0

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		dOffBefore := int64(sbr.skip) + d.InputOffset() + sbr.fastSkip
		if sbr.capturing && dOffBefore > sbr.recordStart {
			drop := int(dOffBefore - sbr.recordStart)
			if drop >= len(sbr.record) {
				sbr.record = sbr.record[:0]
			} else {
				copy(sbr.record, sbr.record[drop:])
				sbr.record = sbr.record[:len(sbr.record)-drop]
			}
			sbr.recordStart = dOffBefore
		}
		token, err := d.Token()
		if err == io.EOF && len(stack) == 0 && roots == 1 {
			return sbr.checkEOF()
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(sbr.err, zip.ErrChecksum) {
				return sbr.err
			}
			if errors.Is(sbr.err, ErrXLSX) {
				return sbr.err
			}
			return fmt.Errorf("%w：XML 不完整或无效", ErrXLSX)
		}
		dOffAfter := int64(sbr.skip) + d.InputOffset() + sbr.fastSkip

		var rawTag []byte
		if skipStarts == 0 && sbr.capturing {
			if _, isStart := token.(xml.StartElement); isStart {
				si := int(dOffBefore - sbr.recordStart)
				ei := int(dOffAfter - sbr.recordStart)
				if si >= 0 && si <= ei && ei <= len(sbr.record) {
					rawTag = sbr.record[si:ei]
				}
			}
		}

		switch t := token.(type) {
		case xml.StartElement:
			if skipStarts > 0 {
				stack = append(stack, t.Name)
				skipStarts--
				if skipStarts == 0 {
					sbr.capturing = true
					sbr.record = sbr.record[:0]
					sbr.recordStart = dOffAfter
				}
				continue
			}
			if len(stack) == 0 {
				roots++
			}
			if roots != 1 || len(stack) >= 64 || len(t.Attr) > 128 {
				return ErrXLSX
			}
			for i, a := range t.Attr {
				for _, prior := range t.Attr[:i] {
					if prior.Name == a.Name {
						return ErrXLSX
					}
				}
			}
			stack = append(stack, t.Name)
			if len(stack) == 1 || (len(stack) == 2 && t.Name == (xml.Name{Space: mainNS, Local: "sheetData"})) {
				ns.applyStartAttrs(t.Attr)
			}
		case xml.Directive:
			return ErrXLSX
		case xml.ProcInst:
			if t.Target != "xml" || dOffBefore != int64(sbr.skip) {
				return ErrXLSX
			}
			continue
		case xml.Comment:
			continue
		case xml.CharData:
			if len(stack) == 0 {
				if len(bytes.TrimSpace(t)) != 0 {
					return ErrXLSX
				}
				continue
			}
		}

		if err := visit(xmlEvent{stack: stack, token: token, from: int(dOffBefore), to: int(dOffAfter), rawTag: rawTag}); err != nil {
			return err
		}

		if start, ok := token.(xml.StartElement); ok && onSheetData != nil &&
			len(stack) == 2 && start.Name == (xml.Name{Space: mainNS, Local: "sheetData"}) &&
			len(rawTag) >= 2 && !bytes.HasSuffix(rawTag, []byte("/>")) &&
			sbr.streamOffset() == dOffAfter {
			closeName := bytes.Clone(extractRawTagName(rawTag))
			if colon := bytes.IndexByte(closeName, ':'); colon > 0 {
				ns.mainPrefix = closeName[:colon]
			}
			sbr.capturing = false
			beforeFast := sbr.streamOffset()
			replay, skipN, fastErr := onSheetData(sbr, &ns, closeName)
			if fastErr != nil {
				return fastErr
			}
			afterFast := sbr.streamOffset()
			sbr.fastSkip += (afterFast - beforeFast) - int64(len(replay))
			if len(replay) > 0 {
				sbr.prefix = replay
				skipStarts = skipN
			} else {
				sbr.capturing = true
				sbr.record = sbr.record[:0]
				sbr.recordStart = afterFast
			}
		}

		if _, ok := token.(xml.EndElement); ok {
			stack = stack[:len(stack)-1]
		}
	}
}

// officeSheetDataHandler provides zero-alloc callbacks inside <sheetData> for
// large (>48 MiB) Native workbooks, falling back seamlessly to xml.Decoder on
// any exotic element or syntax.
type officeSheetDataHandler struct {
	onRow            func(rAttr []byte, from int) error
	onCell           func(rAttr, cmAttr []byte) error
	onFormulaStart   func(tAttr, refAttr, siAttr []byte, from int) (wantBody bool, err error)
	onFormulaPartial func(chunk []byte) error
	onFormulaEnd     func(body []byte, to int) error
	onCellChild      func(local []byte) error // called on <v>, <is>, <f> inside <c>
}

func (s *sheetBufReader) skipElementText(closeName []byte) (fallback bool, err error) {
	need := 3 + len(closeName)
	for {
		if s.r == s.w {
			if err := s.fill(); err != nil {
				if err == io.EOF {
					return true, nil
				}
				return false, err
			}
		}
		lt := bytes.IndexByte(s.buf[s.r:s.w], '<')
		if lt > 0 {
			if !validateSkipTextBytes(s.buf[s.r : s.r+lt]) {
				return true, nil
			}
			s.r += lt
		} else if lt < 0 {
			avail := s.buf[s.r:s.w]
			safe := len(avail)
			if !s.eof {
				if safe > 0 && avail[safe-1] == ']' {
					if safe >= 2 && avail[safe-2] == ']' {
						safe -= 2
					} else {
						safe--
					}
				}
				safe = trimIncompleteUTF8(avail, safe)
			}
			if safe > 0 {
				if !validateSkipTextBytes(avail[:safe]) {
					return true, nil
				}
				s.r += safe
			}
			if err := s.fill(); err != nil {
				if err == io.EOF {
					return true, nil
				}
				return false, err
			}
			continue
		}
		if s.r+need <= s.w && s.buf[s.r+1] == '/' && bytes.Equal(s.buf[s.r+2:s.r+2+len(closeName)], closeName) && s.buf[s.r+2+len(closeName)] == '>' {
			s.r += need
			return false, nil
		}
		if s.w-s.r < 2 {
			if err := s.ensureAvail(2); err != nil {
				if err == io.EOF {
					return true, nil
				}
				return false, err
			}
		}
		if s.buf[s.r+1] == '/' {
			tag, _, _, ok, err := s.readTagSlice()
			if err != nil {
				return false, err
			}
			if !ok {
				return true, nil
			}
			if matchFastEndTag(tag, closeName) {
				return false, nil
			}
			s.r -= len(tag)
			return true, nil
		}
		if s.buf[s.r+1] == '!' {
			if s.w-s.r < 4 {
				if err := s.ensureAvail(4); err != nil {
					if err == io.EOF {
						return true, nil
					}
					return false, err
				}
			}
			if bytes.Equal(s.buf[s.r:s.r+4], commentStart) {
				fb, err := s.skipComment()
				if err != nil {
					return false, err
				}
				if fb {
					return true, nil
				}
				continue
			}
		}
		return true, nil
	}
}

func officeWalkFast(ctx context.Context, f *zip.File, handler *officeSheetDataHandler, visit func(xmlEvent) error) error {
	raw, err := f.Open()
	if err != nil {
		return err
	}
	defer raw.Close()
	return officeWalkFastReader(ctx, raw, -1, nil, handler, visit)
}

func officeWalkFastReader(ctx context.Context, raw io.Reader, expectedSize int64, winCap *officeWindowCapture, handler *officeSheetDataHandler, visit func(xmlEvent) error) error {
	sbr, release := newSheetBufReader(ctx, raw, formats.EditOfficePartBytes, expectedSize)
	defer release()
	if winCap != nil {
		sbr.winCap = winCap
		winCap.sbr = sbr
		defer func() { winCap.sbr = nil }()
	}

	var onSheetData func(sbr *sheetBufReader, ns *nsTracker, closeName []byte) ([]byte, int, error)
	if handler != nil {
		onSheetData = func(sbr *sheetBufReader, ns *nsTracker, closeName []byte) ([]byte, int, error) {
			return scanOfficeSheetDataFast(ctx, sbr, ns, closeName, handler)
		}
	}
	if err := walkWorksheetStream(ctx, sbr, visit, onSheetData); err != nil {
		return err
	}
	if winCap != nil {
		return winCap.finish()
	}
	return nil
}

func scanOfficeSheetDataFast(
	ctx context.Context,
	sbr *sheetBufReader,
	ns *nsTracker,
	closeSheetData []byte,
	h *officeSheetDataHandler,
) ([]byte, int, error) {
	var rowNameBuf, cNameBuf, childNameBuf, tNameBuf [32]byte
	var attrBuf [16]parsedAttr
	var exprBuf []byte
	var frames [4]openTagFrame
	rowsSeen := 0

	fallbackAt := func(depth int) ([]byte, int, error) {
		return buildFallbackReplay(frames[:depth]), depth, nil
	}

	for {
		fb, err := sbr.skipWSAndComments()
		if err != nil {
			return nil, 0, err
		}
		if fb {
			return fallbackAt(0)
		}
		tag, tagFrom, _, ok, err := sbr.readTagSlice()
		if err != nil {
			return nil, 0, err
		}
		if !ok {
			return fallbackAt(0)
		}
		if len(tag) >= 2 && tag[1] == '/' {
			if matchFastEndTag(tag, closeSheetData) {
				sbr.r -= len(tag)
				return nil, 0, nil
			}
			sbr.r -= len(tag)
			return fallbackAt(0)
		}
		rawName, local, selfClose, hasMainXMLNS, attrs, tagFB := parseFastOpenTag(tag, ns, &attrBuf)
		if tagFB || string(local) != "row" {
			sbr.r -= len(tag)
			return fallbackAt(0)
		}
		rowsSeen++
		if rowsSeen&4095 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, 0, err
			}
		}
		if h.onRow != nil {
			rAttr, _ := attrBytes(attrs, "r")
			if err := h.onRow(rAttr, tagFrom); err != nil {
				return nil, 0, err
			}
		}
		if selfClose {
			continue
		}
		rowName := append(rowNameBuf[:0], rawName...)
		frames[0] = openTagFrame{name: rowName, hasMainXMLNS: hasMainXMLNS}
		if hasMainXMLNS {
			ns.defaultStack = append(ns.defaultStack, true)
		}
		popRowNS := func() {
			if hasMainXMLNS {
				ns.defaultStack = ns.defaultStack[:len(ns.defaultStack)-1]
			}
		}

		// Cell loop inside <row>
		for {
			fb, err := sbr.skipWSAndComments()
			if err != nil {
				return nil, 0, err
			}
			if fb {
				return fallbackAt(1)
			}
			cTag, _, _, ok, err := sbr.readTagSlice()
			if err != nil {
				return nil, 0, err
			}
			if !ok {
				return fallbackAt(1)
			}
			if len(cTag) >= 2 && cTag[1] == '/' {
				if matchFastEndTag(cTag, rowName) {
					popRowNS()
					break
				}
				sbr.r -= len(cTag)
				return fallbackAt(1)
			}
			cRawName, cLocal, cSelfClose, cHasXMLNS, cAttrs, cFB := parseFastOpenTag(cTag, ns, &attrBuf)
			if cFB || string(cLocal) != "c" {
				sbr.r -= len(cTag)
				return fallbackAt(1)
			}
			if h.onCell != nil {
				rAttr, _ := attrBytes(cAttrs, "r")
				cmAttr, _ := attrBytes(cAttrs, "cm")
				if err := h.onCell(rAttr, cmAttr); err != nil {
					return nil, 0, err
				}
			}
			if cSelfClose {
				continue
			}
			cName := append(cNameBuf[:0], cRawName...)
			frames[1] = openTagFrame{name: cName, hasMainXMLNS: cHasXMLNS}
			if cHasXMLNS {
				ns.defaultStack = append(ns.defaultStack, true)
			}
			popCNS := func() {
				if cHasXMLNS {
					ns.defaultStack = ns.defaultStack[:len(ns.defaultStack)-1]
				}
			}

			// Child loop inside <c>
			for {
				fb, err := sbr.skipWSAndComments()
				if err != nil {
					return nil, 0, err
				}
				if fb {
					return fallbackAt(2)
				}
				chTag, chFrom, chTo, ok, err := sbr.readTagSlice()
				if err != nil {
					return nil, 0, err
				}
				if !ok {
					return fallbackAt(2)
				}
				if len(chTag) >= 2 && chTag[1] == '/' {
					if matchFastEndTag(chTag, cName) {
						popCNS()
						break
					}
					sbr.r -= len(chTag)
					return fallbackAt(2)
				}
				chRawName, chLocal, chSelfClose, chHasXMLNS, chAttrs, chFB := parseFastOpenTag(chTag, ns, &attrBuf)
				if chFB {
					sbr.r -= len(chTag)
					return fallbackAt(2)
				}
				switch string(chLocal) {
				case "v":
					if h.onCellChild != nil {
						if err := h.onCellChild(chLocal); err != nil {
							return nil, 0, err
						}
					}
					if !chSelfClose {
						chName := append(childNameBuf[:0], chRawName...)
						frames[2] = openTagFrame{name: chName, hasMainXMLNS: chHasXMLNS}
						textFB, err := sbr.skipElementText(chName)
						if err != nil {
							return nil, 0, err
						}
						if textFB {
							return fallbackAt(3)
						}
					}
				case "f":
					if h.onCellChild != nil {
						if err := h.onCellChild(chLocal); err != nil {
							return nil, 0, err
						}
					}
					wantBody := false
					if h.onFormulaStart != nil {
						tAttr, _ := attrBytes(chAttrs, "t")
						refAttr, _ := attrBytes(chAttrs, "ref")
						siAttr, _ := attrBytes(chAttrs, "si")
						wantBody, err = h.onFormulaStart(tAttr, refAttr, siAttr, chFrom)
						if err != nil {
							return nil, 0, err
						}
					}
					if chSelfClose {
						if h.onFormulaEnd != nil {
							if err := h.onFormulaEnd(nil, chTo); err != nil {
								return nil, 0, err
							}
						}
					} else {
						chName := append(childNameBuf[:0], chRawName...)
						frames[2] = openTagFrame{name: chName, hasMainXMLNS: chHasXMLNS}
						if !wantBody {
							textFB, err := sbr.skipElementText(chName)
							if err != nil {
								return nil, 0, err
							}
							if textFB {
								return fallbackAt(3)
							}
							if h.onFormulaEnd != nil {
								if err := h.onFormulaEnd(nil, int(sbr.streamOffset())); err != nil {
									return nil, 0, err
								}
							}
						} else {
							body, _, endTo, textFB, err := sbr.readElementText(exprBuf[:0], formats.EditFormulaBytes+1, chName)
							if err != nil {
								return nil, 0, err
							}
							if textFB {
								if len(body) > 0 && h.onFormulaPartial != nil {
									if err := h.onFormulaPartial(body); err != nil {
										return nil, 0, err
									}
								}
								return fallbackAt(3)
							}
							exprBuf = body[:0]
							if h.onFormulaEnd != nil {
								if err := h.onFormulaEnd(body, endTo); err != nil {
									return nil, 0, err
								}
							}
						}
					}
				case "is":
					if h.onCellChild != nil {
						if err := h.onCellChild(chLocal); err != nil {
							return nil, 0, err
						}
					}
					if !chSelfClose {
						chName := append(childNameBuf[:0], chRawName...)
						frames[2] = openTagFrame{name: chName, hasMainXMLNS: chHasXMLNS}
						if chHasXMLNS {
							ns.defaultStack = append(ns.defaultStack, true)
						}
						for {
							fb, err := sbr.skipWSAndComments()
							if err != nil {
								return nil, 0, err
							}
							if fb {
								return fallbackAt(3)
							}
							tTag, _, _, ok, err := sbr.readTagSlice()
							if err != nil {
								return nil, 0, err
							}
							if !ok {
								return fallbackAt(3)
							}
							if len(tTag) >= 2 && tTag[1] == '/' {
								if matchFastEndTag(tTag, chName) {
									if chHasXMLNS {
										ns.defaultStack = ns.defaultStack[:len(ns.defaultStack)-1]
									}
									break
								}
								sbr.r -= len(tTag)
								return fallbackAt(3)
							}
							tRawName, tLocal, tSelfClose, tHasXMLNS, _, tFB := parseFastOpenTag(tTag, ns, &attrBuf)
							if tFB || string(tLocal) != "t" {
								// Rich inlineStr <r> or other child -> seamless fallback to xml.Decoder!
								sbr.r -= len(tTag)
								return fallbackAt(3)
							}
							if !tSelfClose {
								tName := append(tNameBuf[:0], tRawName...)
								frames[3] = openTagFrame{name: tName, hasMainXMLNS: tHasXMLNS}
								textFB, err := sbr.skipElementText(tName)
								if err != nil {
									return nil, 0, err
								}
								if textFB {
									return fallbackAt(4)
								}
							}
						}
					}
				default:
					sbr.r -= len(chTag)
					return fallbackAt(2)
				}
			}
		}
	}
}
