package workbook

import (
	"bytes"
	"encoding/xml"
	"io"
	"strings"
	"unicode/utf8"
)

var (
	sstXMLDeclPrefix = []byte("<?xml")
	sstXMLDeclEnd    = []byte("?>")
	sstOpenPrefix    = []byte("<sst")
	sstCloseTag      = []byte("</sst>")
	siOpenTag        = []byte("<si>")
	siCloseTag       = []byte("</si>")
	siBangMarker     = []byte("<!")
	siColonOpen      = []byte("<si:")
	siColonClose     = []byte("</si:")
	tOpenPrefix      = []byte("<t")
	tCloseTag        = []byte("</t>")
	tPreserveDouble  = []byte(`<t xml:space="preserve">`)
	tPreserveSingle  = []byte(`<t xml:space='preserve'>`)
	tDefaultDouble   = []byte(`<t xml:space="default">`)
	tDefaultSingle   = []byte(`<t xml:space='default'>`)
)

// decodeSharedStringsFast handles bounded UTF-8 shared-string parts without
// allocating a decoder and token objects for each of the tens of thousands of
// ordinary <si><t>value</t></si> entries. It returns ok=false whenever the
// layout might be ambiguous: the existing strict streaming XML parser is the
// reference and the mandatory fallback. Complex rich text uses the same
// sharedStringItem decoder as before, so phonetic annotations remain excluded.
func decodeSharedStringsFast(data []byte) (values []string, ok bool) {
	return decodeSharedStringsFastWithPresentation(data, nil)
}

// Each builder is append-only. Strings already returned stay valid across
// writes and Reset, including when the sliding input window is overwritten.
type sstStringSlab struct {
	buf strings.Builder
}

func (s *sstStringSlab) text(contents []byte, capacity int) string {
	if len(contents) == 0 {
		return ""
	}
	if len(contents) > 32<<10 {
		return string(contents)
	}
	if s.buf.Cap()-s.buf.Len() < len(contents) {
		s.buf.Reset()
		s.buf.Grow(max(capacity, len(contents)))
	}
	start := s.buf.Len()
	s.buf.Write(contents)
	return s.buf.String()[start:]
}

func decodeComplexSharedItem(part []byte, index int, presentation *sharedStringPresentation) (string, bool) {
	if !utf8.Valid(part) || bytes.Contains(part, siBangMarker) || bytes.Contains(part, siColonOpen) || bytes.Contains(part, siColonClose) {
		return "", false
	}
	dec := xml.NewDecoder(bytes.NewReader(part))
	first, e := dec.Token()
	if e != nil {
		return "", false
	}
	start, yes := first.(xml.StartElement)
	if !yes || start.Name.Local != "si" {
		return "", false
	}
	var value string
	var rich *RichText
	if presentation != nil {
		value, rich, e = presentation.read(dec, start)
	} else {
		var item sharedStringItem
		e = dec.DecodeElement(&item, &start)
		value = item.Text
	}
	if e != nil {
		return "", false
	}
	if _, e = dec.Token(); e != io.EOF {
		return "", false
	}
	if presentation != nil && rich != nil {
		presentation.observe(index, value, rich)
	}
	return value, true
}

func decodeSharedStringsFastWithPresentation(data []byte, presentation *sharedStringPresentation) (values []string, ok bool) {
	values, ok, err := decodeSharedStringsStreamWithPresentation(bytes.NewReader(data), uint64(len(data)), presentation)
	return values, ok && err == nil
}

// decodeSharedStringsStreamWithPresentation streams the fast byte scanner over
// a 1 MiB sliding window, supporting sharedStrings.xml parts of arbitrary size
// (up to maxSharedStrings) with constant temporary buffer memory and slabbed
// string storage. Returns ok=false (with err==nil) for any unusual XML so the
// caller falls back to the strict streaming XML decoder.
func decodeSharedStringsStreamWithPresentation(r io.Reader, sizeHint uint64, presentation *sharedStringPresentation) ([]string, bool, error) {
	const (
		defaultWindow = 1 << 20
		maxItemWindow = 16 << 20
	)
	initSize := defaultWindow
	if sizeHint > 0 && sizeHint < uint64(defaultWindow) {
		initSize = int(sizeHint) + 1
	}
	buf := make([]byte, initSize)
	start, end := 0, 0
	eof := false

	refill := func() error {
		if start > 0 {
			n := copy(buf, buf[start:end])
			end = n
			start = 0
		}
		if end == len(buf) {
			if len(buf) >= maxItemWindow {
				return nil
			}
			grown := make([]byte, min(len(buf)*2, maxItemWindow))
			copy(grown, buf[:end])
			buf = grown
		}
		for emptyReads := 0; !eof && end < len(buf); {
			n, err := r.Read(buf[end:])
			end += n
			if err == io.EOF {
				eof = true
				return nil
			}
			if err != nil {
				return err
			}
			if n == 0 {
				emptyReads++
				if emptyReads >= 100 {
					return io.ErrNoProgress
				}
			} else {
				emptyReads = 0
			}
		}
		return nil
	}

	skipSpace := func() error {
		for {
			for start < end && isXMLSpace(buf[start]) {
				start++
			}
			if start < end || eof {
				return nil
			}
			if err := refill(); err != nil {
				return err
			}
		}
	}

	ensure := func(need int) error {
		for end-start < need && !eof {
			before := end - start
			if err := refill(); err != nil {
				return err
			}
			if end-start == before {
				break
			}
		}
		return nil
	}

	if err := skipSpace(); err != nil {
		return nil, false, err
	}
	if err := ensure(len(sstXMLDeclPrefix)); err != nil {
		return nil, false, err
	}
	if bytes.HasPrefix(buf[start:end], sstXMLDeclPrefix) {
		declEnd := -1
		for {
			declEnd = bytes.Index(buf[start:end], sstXMLDeclEnd)
			if declEnd >= 0 {
				break
			}
			if eof || end-start >= 64<<10 {
				return nil, false, nil
			}
			if err := refill(); err != nil {
				return nil, false, err
			}
		}
		decl := buf[start : start+declEnd+len(sstXMLDeclEnd)]
		token, err := xml.NewDecoder(bytes.NewReader(decl)).Token()
		if pi, ok := token.(xml.ProcInst); err != nil || !ok || pi.Target != "xml" {
			return nil, false, nil
		}
		start += declEnd + len(sstXMLDeclEnd)
		if err := skipSpace(); err != nil {
			return nil, false, err
		}
	}

	if err := ensure(len(sstOpenPrefix) + 1); err != nil {
		return nil, false, err
	}
	if end-start <= len(sstOpenPrefix) || !bytes.HasPrefix(buf[start:end], sstOpenPrefix) ||
		(!isXMLSpace(buf[start+4]) && buf[start+4] != '>') {
		return nil, false, nil
	}
	opening := -1
	for {
		opening = fastTagEnd(buf[start:end], 0)
		if opening >= 0 {
			break
		}
		if eof || end-start >= 64<<10 {
			return nil, false, nil
		}
		if err := refill(); err != nil {
			return nil, false, err
		}
	}
	header := buf[start : start+opening+1]
	token, headerErr := xml.NewDecoder(bytes.NewReader(header)).Token()
	if _, ok := token.(xml.StartElement); headerErr != nil || !ok || isSelfClosingTag(header) {
		return nil, false, nil
	}
	capHint := 4096
	if sizeHint > 0 {
		capHint = min(4096, max(16, int(min(sizeHint/16, 4096))))
	}
	if uc := xmlAttribute(header, "uniqueCount"); len(uc) > 0 {
		if n, valid := parseTrimmedNonNegativeInt(uc); valid && n > capHint {
			maxCap := 2_000_000
			if sizeHint > 0 {
				maxCap = min(maxCap, int(min(sizeHint/10, 2_000_000)))
			}
			capHint = min(n, maxCap)
		}
	}
	start += opening + 1

	result := make([]string, 0, capHint)
	slabSize := min(256<<10, max(64, initSize/2))
	var slab sstStringSlab
	for {
		if err := skipSpace(); err != nil {
			return nil, false, err
		}
		if start == end && eof {
			return nil, false, nil
		}
		if end-start < len(sstCloseTag) && !eof {
			if err := ensure(len(sstCloseTag)); err != nil {
				return nil, false, err
			}
		}
		win := buf[start:end]
		if bytes.HasPrefix(win, sstCloseTag) {
			start += len(sstCloseTag)
			// Drain to io.EOF so zip.checksumReader validates the part CRC32
			// and any trailing non-whitespace bytes trigger strict fallback.
			if err := skipSpace(); err != nil {
				return nil, false, err
			}
			if start < end {
				return nil, false, nil
			}
			return result, true, nil
		}
		if !bytes.HasPrefix(win, siOpenTag) {
			return nil, false, nil
		}
		searchFrom := len(siOpenTag)
		stop := -1
		for {
			win = buf[start:end]
			if searchFrom < len(win) {
				if k := bytes.Index(win[searchFrom:], siCloseTag); k >= 0 {
					stop = searchFrom + k
					break
				}
			}
			if eof || len(win) >= maxItemWindow {
				return nil, false, nil
			}
			prevLen := len(win)
			if err := refill(); err != nil {
				return nil, false, err
			}
			if end-start == prevLen {
				return nil, false, nil
			}
			searchFrom = max(len(siOpenTag), prevLen-len(siCloseTag)+1)
		}
		itemLen := stop + len(siCloseTag)
		part := buf[start : start+itemLen]
		if contents, simple := fastSimpleSharedItemBytes(part); simple {
			result = append(result, slab.text(contents, slabSize))
		} else {
			value, valid := decodeComplexSharedItem(part, len(result), presentation)
			if !valid {
				return nil, false, nil
			}
			result = append(result, value)
		}
		start += itemLen
	}
}

func fastSimpleSharedItemBytes(part []byte) ([]byte, bool) {
	if !bytes.HasPrefix(part, siOpenTag) || !bytes.HasSuffix(part, siCloseTag) {
		return nil, false
	}
	return fastSimpleTextBytes(part[len(siOpenTag) : len(part)-len(siCloseTag)])
}

// Recognizes only one direct text child. Character references, newlines,
// unexpected markup, invalid XML control bytes and rich text ALWAYS go
// through the strict decoder rather than a potentially divergent HTML entity
// unescaper. Most Excel-generated shared strings meet this fast contract.
func fastSimpleTextContent(part []byte) (string, bool) {
	contents, ok := fastSimpleTextBytes(part)
	return string(contents), ok
}

func fastSimpleTextBytes(part []byte) ([]byte, bool) {
	if !bytes.HasPrefix(part, tOpenPrefix) {
		return nil, false
	}
	at := len(tOpenPrefix)
	if at >= len(part) {
		return nil, false
	}
	if part[at] != '>' {
		if !isXMLSpace(part[at]) {
			return nil, false
		}
		end := fastTagEnd(part, 0)
		if end < 0 {
			return nil, false
		}
		// Only xml:space is supported on the fast path; all other attributes
		// remain supported via the strict parser.
		header := part[:end+1]
		if !bytes.Equal(header, tPreserveDouble) && !bytes.Equal(header, tPreserveSingle) && !bytes.Equal(header, tDefaultDouble) && !bytes.Equal(header, tDefaultSingle) {
			return nil, false
		}
		at = end
	}
	if !bytes.HasSuffix(part, tCloseTag) {
		return nil, false
	}
	contents := part[at+1 : len(part)-len(tCloseTag)]
	if !fastXMLTextBytes(contents) {
		return nil, false
	}
	return contents, true
}

func fastXMLTextBytes(contents []byte) bool {
	for i := 0; i < len(contents); i++ {
		c := contents[i]
		if c < 0x80 {
			if c < 32 {
				if c != 9 && c != 10 {
					return false
				}
				continue
			}
			if c == '<' || c == '&' {
				return false
			}
			if c == ']' && i+2 < len(contents) && contents[i+1] == ']' && contents[i+2] == '>' {
				return false
			}
			continue
		}
		r, size := utf8.DecodeRune(contents[i:])
		if (r == utf8.RuneError && size == 1) || r == 0xfffe || r == 0xffff {
			return false
		}
		i += size - 1
	}
	return true
}
