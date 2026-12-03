package workbook

import (
	"bytes"
	"errors"
	"io"
	"os"
	"sync"
)

const (
	maxStreamInternEntries  = 4096
	maxStreamInternSoftCap  = 2048
	maxStreamInternLen      = 64
	streamInternMissLimit   = 64
	streamInternBypassCount = 255
)

// streamInternState tracks a single-goroutine bounded string intern table and
// automatically throttles map probes on high-cardinality streams once the soft
// cap is reached and consecutive misses exceed streamInternMissLimit.
type streamInternState struct {
	m          map[string]string
	missStreak uint32
	skipLeft   uint32
}

func (st *streamInternState) intern(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	if len(raw) > maxStreamInternLen {
		return string(raw)
	}
	if st.skipLeft > 0 {
		st.skipLeft--
		return string(raw)
	}
	if s, ok := st.m[string(raw)]; ok {
		st.missStreak = 0
		return s
	}
	s := string(raw)
	n := len(st.m)
	if n < maxStreamInternEntries {
		// Keep the upper half of the table available for text dimension keys
		// so high-cardinality decimal amounts in CSV cannot crowd them out.
		if n < maxStreamInternSoftCap || !looksLikeDecimalAmount(raw) {
			st.m[s] = s
		}
	}
	if n >= maxStreamInternSoftCap {
		st.missStreak++
		if st.missStreak >= streamInternMissLimit {
			st.skipLeft = streamInternBypassCount
		}
	}
	return s
}

func internFastBytesState(st *streamInternState, intern map[string]string, raw []byte) string {
	if st != nil && st.m != nil {
		return st.intern(raw)
	}
	return internFastBytes(intern, raw)
}

func internFastBytes(intern map[string]string, raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	if intern != nil && len(raw) <= maxStreamInternLen {
		if s, ok := intern[string(raw)]; ok {
			return s
		}
		s := string(raw)
		n := len(intern)
		if n < maxStreamInternEntries {
			// Keep the upper half of the table available for text dimension keys
			// so high-cardinality decimal amounts in CSV cannot crowd them out.
			if n < maxStreamInternSoftCap || !looksLikeDecimalAmount(raw) {
				intern[s] = s
			}
		}
		return s
	}
	return string(raw)
}

func looksLikeDecimalAmount(b []byte) bool {
	if len(b) < 3 {
		return false
	}
	c0 := b[0]
	if (c0 < '0' || c0 > '9') && c0 != '-' {
		return false
	}
	return bytes.IndexByte(b, '.') >= 0
}

// Scan-local read-ahead: a million-row filter needs roughly one disk read per
// MiB instead of one read per row. Reordered/sparse source rows stay valid;
// unusual XML still uses the strict fallback in fastDecodeXMLRow.
type indexedStream struct {
	f            *os.File
	idx          *SheetIndex
	block        []byte
	pooled       *[]byte
	internState  streamInternState
	start, end   int64
	lastStart    int64
	maxEnd       int64
	hasLast      bool
	sequential   bool
	enableIntern bool
}

const indexedReadAhead int64 = 1 << 20
const indexedRandomBlock int64 = 16 << 10

var streamBlockPool = sync.Pool{
	New: func() any {
		b := make([]byte, 0, indexedReadAhead)
		return &b
	},
}

func (s *indexedStream) release() {
	s.internState = streamInternState{}
	if s.pooled != nil {
		if cap(s.block) <= int(indexedReadAhead) {
			*s.pooled = s.block[:0]
			streamBlockPool.Put(s.pooled)
		}
		s.pooled = nil
		s.block = nil
	}
}

func (s *indexedStream) read(w *Workbook, row, first, last int, selected map[int]struct{}, format, formula bool) (RowData, error) {
	return s.readWithOptions(w, row, first, last, selected, RowReadOptions{FormatValue: format, IncludeFormula: formula})
}

func (s *indexedStream) readWithOptions(w *Workbook, row, first, last int, selected map[int]struct{}, options RowReadOptions) (RowData, error) {
	options = prepareRichRead(options)
	if s.enableIntern && options.stringIntern == nil && options.internState == nil {
		if s.internState.m == nil {
			s.internState.m = make(map[string]string, 128)
		}
		options.internState = &s.internState
	}
	if row < 0 || row >= s.idx.RowCount() {
		return RowData{}, errors.New("invalid row index")
	}
	off := s.idx.RowAt(row)
	if off.Start < 0 || off.End <= off.Start || off.End > s.idx.XMLSize || off.End-off.Start > maxExternalRowBytes {
		return RowData{}, errors.New("行缓存范围无效")
	}
	if len(s.block) == 0 || off.Start < s.start || off.End > s.end {
		s.start = off.Start
		s.end = off.End
		limitEnd := s.idx.XMLSize
		if s.maxEnd > 0 && off.End <= s.maxEnd && s.maxEnd < limitEnd {
			limitEnd = s.maxEnd
		}
		distance := off.Start - s.lastStart
		ahead := indexedReadAhead
		if !s.sequential && int64(len(s.block)) <= indexedRandomBlock {
			ahead = indexedReadAhead / 8
		}
		switch {
		case s.sequential && (!s.hasLast || (distance >= 0 && distance <= indexedReadAhead/8)):
			s.end = min(limitEnd, max(off.End, off.Start+indexedReadAhead))
		case !s.hasLast:
			// A single lookup has no observed direction. Grow only when the
			// next refill establishes a sequential or reverse scan.
			s.end = min(limitEnd, max(off.End, off.Start+indexedRandomBlock))
		case distance >= 0 && distance <= indexedReadAhead/8:
			s.end = min(limitEnd, max(off.End, off.Start+ahead))
		case distance < 0 && -distance <= indexedReadAhead/8:
			// A reversed sort walks backwards through the source. Reading
			// forwards here would reload a MiB for every preceding tiny row.
			s.start = max(0, min(off.Start, off.End-ahead))
		default:
			// Scattered sort keys should not amplify each random row into a
			// MiB read. Align a small window; nearby rows can still reuse it.
			s.start = off.Start / indexedRandomBlock * indexedRandomBlock
			s.end = min(s.idx.XMLSize, max(off.End, s.start+indexedRandomBlock))
		}
		size := int(s.end - s.start)
		if cap(s.block) < size {
			if s.pooled == nil && size <= int(indexedReadAhead) {
				bp := streamBlockPool.Get().(*[]byte)
				s.pooled = bp
				s.block = *bp
			}
			if cap(s.block) < size {
				s.block = make([]byte, size)
			}
		}
		s.block = s.block[:size]
		if _, err := s.f.ReadAt(s.block, s.start); err != nil {
			s.block = s.block[:0]
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return RowData{}, err
		}
	}
	s.lastStart, s.hasLast = off.Start, true
	data := s.block[off.Start-s.start : off.End-s.start]
	if isExternalRows(s.idx.XMLPath) {
		return w.decodeExternalRow(data, off.Number, first, last, selected, options)
	}
	return w.fastDecodeXMLRowWithOptions(s.f, s.idx, row, first, last, selected, options, data)
}
