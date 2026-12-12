package server

import (
	"context"
	"errors"
	"io"
	"slices"
	"sort"
)

func (c *sqlCapture) verifyHeader() error {
	if c.bytes < int64(len(sqlCaptureMagic)) {
		return errors.New("corrupt frozen SQL capture header")
	}
	var hdr [len(sqlCaptureMagic)]byte
	if _, err := c.file.ReadAt(hdr[:], 0); err != nil {
		return err
	}
	if string(hdr[:]) != sqlCaptureMagic {
		return errors.New("corrupt frozen SQL capture header")
	}
	return nil
}

func (c *sqlCapture) captureStartOffset(start capturePage) (int64, error) {
	offset := start.offset
	if offset == 0 && start.row == 0 {
		offset = int64(len(sqlCaptureMagic))
	}
	if offset < int64(len(sqlCaptureMagic)) || offset > c.bytes {
		return 0, errors.New("invalid frozen SQL capture page offset")
	}
	return offset, nil
}

// Replay is defined only for complete indexed pages. A missing start must
// never become an unchecked read, and a partial end cannot verify a page CRC.
func (c *sqlCapture) replay(ctx context.Context, start capturePage, end int, consume func(*captureBatchReader) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := c.verifyHeader(); err != nil {
		return err
	}
	offset, err := c.captureStartOffset(start)
	if err != nil {
		return err
	}
	find := func(row int) int {
		return sort.Search(len(c.pages), func(i int) bool { return c.pages[i].row >= row })
	}
	first := find(start.row)
	if first == len(c.pages) || c.pages[first].row != start.row || c.pages[first].offset != offset {
		return errors.New("invalid frozen SQL capture start page")
	}
	after := len(c.pages)
	endOffset := c.bytes
	if end != c.count {
		after = find(end)
		if after == len(c.pages) || c.pages[after].row != end {
			return errors.New("invalid frozen SQL capture end page")
		}
		endOffset = c.pages[after].offset
	}
	if endOffset <= offset || endOffset > c.bytes {
		return errors.New("invalid frozen SQL capture page offset")
	}
	length := endOffset - offset
	reader := newCaptureBatchReader(io.NewSectionReader(c.file, offset, length), length, len(c.columns))
	reader.pages = c.pages[first:after]
	reader.pageIdx, reader.streamOff, reader.totalBytes = 0, offset, endOffset
	for left := end - start.row; left > 0; left -= len(reader.meta) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := reader.readBatch(min(captureSlabRows, left)); err != nil {
			return err
		}
		if len(reader.meta) == 0 {
			return errors.New("corrupt frozen SQL capture batch")
		}
		if err := consume(reader); err != nil {
			return err
		}
	}
	if reader.remaining != 0 || reader.pageIdx != len(reader.pages) {
		return errors.New("corrupt frozen SQL capture trailing bytes")
	}
	return nil
}

func (m decodedCaptureRow) missing(indices []int) []int {
	if m.uncachedStart == m.uncachedEnd {
		return nil
	}
	return indices[m.uncachedStart:m.uncachedEnd:m.uncachedEnd]
}

func (c *sqlCapture) visit(ctx context.Context, start capturePage, end int, emit func(sqlResultRow) error) error {
	if start.row < 0 || end > c.count || start.row > end {
		return errors.New("invalid SQL capture row range")
	}
	if start.row == end {
		return nil
	}
	if c.file == nil {
		for i := start.row; i < end; i++ {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := emit(c.memory[i]); err != nil {
				return err
			}
		}
		return nil
	}
	return c.replay(ctx, start, end, func(reader *captureBatchReader) error {
		// Transfer ordinary, exactly sized batches. Keep the decoder's
		// workspace for wide or byte-limited batches so it doesn't repeatedly
		// grow or pin a mostly empty backing array for every retained row.
		valsSlab := reader.values
		if len(valsSlab) == cap(valsSlab) && len(valsSlab) <= capturePreallocCells {
			reader.values = nil
		} else {
			valsSlab = slices.Clone(valsSlab)
		}
		ptrsSlab := make([]*string, len(valsSlab))
		for i := range valsSlab {
			ptrsSlab[i] = &valsSlab[i]
		}
		for _, i := range reader.nulls {
			ptrsSlab[i] = nil
		}
		uncachedSlab := slices.Clone(reader.uncached)
		for _, m := range reader.meta {
			if err := ctx.Err(); err != nil {
				return err
			}
			row := sqlResultRow{
				Number:   m.number,
				Kinds:    m.kinds,
				Uncached: m.missing(uncachedSlab),
				Values:   ptrsSlab[m.colStart : m.colStart+m.colCount : m.colStart+m.colCount],
			}
			if err := emit(row); err != nil {
				return err
			}
		}
		return nil
	})
}

// visitRaw streams captured rows into a reusable []string buffer without
// allocating per-cell *string pointers, for non-retaining consumers such as
// XLSX export.
func (c *sqlCapture) visitRaw(ctx context.Context, start capturePage, end int, emit func(values []string, kinds string, uncached []int) error) error {
	if c.file == nil {
		vals := make([]string, len(c.columns))
		return c.visit(ctx, start, end, func(row sqlResultRow) error {
			if len(vals) != len(row.Values) {
				vals = make([]string, len(row.Values))
			}
			for j, v := range row.Values {
				if v == nil {
					vals[j] = ""
				} else {
					vals[j] = *v
				}
			}
			return emit(vals, row.Kinds, row.Uncached)
		})
	}
	if start.row < 0 || end > c.count || start.row > end {
		return errors.New("invalid SQL capture row range")
	}
	if start.row == end {
		return nil
	}
	return c.replay(ctx, start, end, func(reader *captureBatchReader) error {
		for _, m := range reader.meta {
			if err := ctx.Err(); err != nil {
				return err
			}
			endCol := m.colStart + m.colCount
			vals := reader.values[m.colStart:endCol:endCol]
			if err := emit(vals, m.kinds, m.missing(reader.uncached)); err != nil {
				return err
			}
		}
		return nil
	})
}
