package searchresults

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"sort"
	"strings"

	"excellens/internal/formats"
	"excellens/internal/searchtext"
)

// A scan owns one read buffer and decoder, even for interleaved sheet spans.
// Keep them local to a visit: sealed stores support concurrent readers.
type hitScan struct {
	reader  *bufio.Reader
	section io.SectionReader
	large   []byte
	decoder hitDecoder
}

func newHitScan(f Filter) *hitScan {
	q := searchtext.CompileLower(strings.ToLower(strings.TrimSpace(f.Text)))
	// Only the literal/ASCII paths guarantee that a matching source is
	// at least as long in bytes as the lowercased needle.
	minBytes := 0
	if q.CanScanRaw() {
		minBytes = len(q.Needle())
	}
	return &hitScan{
		reader: bufio.NewReaderSize(nil, 64<<10),
		decoder: hitDecoder{
			sheet:    f.Sheet,
			query:    q,
			minBytes: minBytes,
		},
	}
}

func Walk(ctx context.Context, r io.Reader, size int64, visit func(int64, Hit) error) error {
	return newHitScan(Filter{}).walk(ctx, r, 0, size, visit)
}

func (s *hitScan) walk(ctx context.Context, r io.Reader, start, end int64, visit func(int64, Hit) error) error {
	br := s.reader
	br.Reset(r)
	records := 0
	for pos := start; pos < end; {
		if records&511 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		records++
		if end-pos < 4 {
			return io.ErrUnexpectedEOF
		}
		header, err := br.Peek(4)
		if err != nil {
			return err
		}
		n := int64(binary.LittleEndian.Uint32(header))
		if n <= 0 || n > formats.SearchRecordBytes || n > end-pos-4 {
			return errors.New("搜索结果记录损坏")
		}
		var raw []byte
		frameSize := int(n) + 4
		if frameSize <= br.Size() {
			frame, peekErr := br.Peek(frameSize)
			if peekErr != nil {
				return peekErr
			}
			raw = frame[4:]
		} else {
			if _, err := br.Discard(4); err != nil {
				return err
			}
			if int64(cap(s.large)) < n {
				s.large = make([]byte, n)
			}
			raw = s.large[:n]
			if _, err := io.ReadFull(br, raw); err != nil {
				return err
			}
		}
		h, match, err := s.decoder.decode(raw)
		if err != nil {
			return err
		}
		if frameSize <= br.Size() {
			if _, err := br.Discard(frameSize); err != nil {
				return err
			}
		}
		if match {
			if err := visit(pos, h); err != nil {
				return err
			}
		}
		pos += n + 4
	}
	return ctx.Err()
}

func (s *Store) visit(ctx context.Context, start int64, f Filter, visit func(int64, Hit) error) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed || !s.sealed {
		return errors.New("搜索结果尚未就绪或已释放")
	}
	if start < 0 || start > s.size {
		return errors.New("结果游标越界")
	}
	if err := ctx.Err(); err != nil || start == s.size {
		return err
	}
	if f.Sheet == "" || s.sheetSpanLost {
		return newHitScan(f).walk(ctx, io.NewSectionReader(s.file, start, s.size-start), start, s.size, visit)
	}
	spans := s.sheetSpans[f.Sheet]
	first := sort.Search(len(spans), func(i int) bool { return spans[i][1] > start })
	if first == len(spans) {
		return nil
	}
	scan := newHitScan(f)
	for _, span := range spans[first:] {
		lo, hi := max(start, span[0]), span[1]
		scan.section = *io.NewSectionReader(s.file, lo, hi-lo)
		if err := scan.walk(ctx, &scan.section, lo, hi, visit); err != nil {
			return err
		}
	}
	return nil
}
