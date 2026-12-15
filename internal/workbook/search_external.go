package workbook

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"time"

	"excellens/internal/formats"
	"excellens/internal/searchresults"
	"excellens/internal/styles"
)

type externalSearchPlan struct {
	w                    *Workbook
	sheet                string
	mode                 string
	matcher              searchMatcher
	styleTable           styles.Table
	canRowReject         bool
	canMatchFormattedNum bool
	canMatchZero         bool
	canMatchTrue         bool
	canMatchFalse        bool
	canMatchNull         bool
}

func newExternalSearchPlan(w *Workbook, sheet, mode string, matcher searchMatcher) externalSearchPlan {
	p := externalSearchPlan{
		w:          w,
		sheet:      sheet,
		mode:       mode,
		matcher:    matcher,
		styleTable: styles.Table{Styles: w.Styles, NumFmts: w.NumFmts},
	}
	if mode == "value" {
		p.canRowReject = matcher.query.CanScanRaw()
		p.canMatchFormattedNum = matcher.canMatchNumericFormat(p.styleTable)
		p.canMatchZero = matcher.query.Contains("0")
		p.canMatchTrue = matcher.query.Contains("TRUE")
		p.canMatchFalse = matcher.query.Contains("FALSE")
		p.canMatchNull = matcher.query.Contains("[NULL]")
	}
	return p
}

// Search plans are shared by workers. Only the worker owns mutable row state.
type externalSearchBuffer struct {
	cells []CellData
	searchRowHits
	last  string
	shape denseRowShape
	refs  *strings.Builder
}

func newExternalSearchBuffer(mode string, maxCol int, streaming bool) externalSearchBuffer {
	var b externalSearchBuffer
	if streaming && mode == "value" {
		b.refs = new(strings.Builder)
	}
	if mode != "value" {
		b.cells = make([]CellData, 0, min(32, maxCol))
	}
	return b
}

// Retain at most one short, already-owned value for adjacent repeated labels.
func (b *externalSearchBuffer) text(raw []byte) string {
	if len(raw) > 256 {
		return string(raw)
	}
	if string(raw) != b.last {
		b.last = string(raw)
	}
	return b.last
}

// scanExternalRow scans one non-ODS external row record directly on borrowed
// bytes without heap allocations for non-matching rows, while validating every
// record length and trailing byte identically to decodeExternalRow.
func (p *externalSearchPlan) scanExternalRow(data []byte, rowNum int, buf *externalSearchBuffer) error {
	buf.reset()
	var ref rowAddresses
	count, pos, err := externalRowHeader(data)
	if err != nil {
		return err
	}
	get := func() (uint64, error) {
		if pos >= len(data) {
			return 0, io.ErrUnexpectedEOF
		}
		if b := data[pos]; b < 0x80 {
			pos++
			return uint64(b), nil
		}
		v, n := binary.Uvarint(data[pos:])
		if n <= 0 {
			return 0, errors.New("外部行缓存的整数编码损坏")
		}
		pos += n
		return v, nil
	}

	// Fast path for ELNROW03 dense text rows (CSV/TSV/TXT/SQLite).
	if count&denseTextRowFlag != 0 {
		cols := count &^ denseTextRowFlag
		first := len(data)
		if p.mode == "value" {
			if at, known := p.matcher.query.RawIndex(data[pos:]); known {
				if at >= 0 {
					first = pos + at
				}
			} else if !p.canRowReject || p.matcher.query.ContainsBytes(data[pos:]) {
				first = pos // No safe byte offset. Check each field.
			}
		}
		if first == len(data) {
			// Sparse queries reject most rows. Validate their framing with
			// the same bounded length cache used for whole-block misses.
			_, err := buf.shape.check(data)
			return err
		}
		for col := 1; col <= int(cols); col++ {
			start, end, err := denseCellBounds(data, pos)
			if err != nil {
				return err
			}
			pos = end
			if end <= first || start == end {
				continue
			}
			// A match may straddle a varint or two fields. Only a match
			// wholly inside the payload is conclusive. Always validate
			// every length, even past the last hit or on a rejected row.
			rawBytes := data[start:end]
			contained := first >= start && len(p.matcher.query.Needle()) <= end-first
			if !contained && !p.matcher.query.ContainsBytes(rawBytes) {
				continue
			}
			buf.add(SearchResult{
				Sheet: p.sheet, Row: rowNum, Col: col, Ref: ref.appendAddress(buf.refs, col, rowNum), Value: buf.text(rawBytes),
			})
		}
		if pos != len(data) {
			return errors.New("外部行缓存存在多余字节")
		}
		return nil
	}

	// Formula/reference search on ELNROW02 uses the full decoder.
	if p.mode != "value" {
		options := RowReadOptions{FormatValue: true, IncludeFormula: true, cellScratch: &buf.cells}
		row, err := p.w.decodeExternalRow(data, rowNum, 1, formats.ExcelColumns, nil, options)
		if err != nil {
			return err
		}
		for _, cell := range row.Cells {
			if cell.HasFormula && cell.Formula != "" && p.matcher.matchFormula(strings.TrimPrefix(cell.Formula, "=")) {
				buf.add(SearchResult{
					Sheet: p.sheet, Row: rowNum, Col: cell.Col, Ref: cell.Ref, Value: cell.Display, Formula: cell.Formula,
				})
			}
		}
		clear(buf.cells[:min(len(row.Cells), cap(buf.cells))])
		return nil
	}

	// Value search on ELNROW02 (XLS/XLSB/HTML/SQLite sparse rows).
	if count&(1<<15) != 0 && p.w.Format == "xlsb" {
		count &^= 1 << 15
		style, err := get()
		if err != nil || style >= uint64(len(p.w.Styles)) {
			return errors.New("XLSB 行缓存样式索引无效")
		}
	}
	if count > formats.ExcelColumns {
		return errors.New("外部行缓存列数损坏")
	}
	prev := uint64(0)
	for i := uint64(0); i < count; i++ {
		col, err := get()
		if err != nil {
			return err
		}
		if col <= prev || col > formats.ExcelColumns {
			return errors.New("外部行缓存列号无效")
		}
		prev = col
		if pos+2 > len(data) {
			return io.ErrUnexpectedEOF
		}
		kind, flags := data[pos], data[pos+1]
		pos += 2
		style, err := get()
		if err != nil {
			return err
		}
		if style > 1<<16 {
			return errors.New("外部行缓存样式索引无效")
		}
		size, err := get()
		if err != nil {
			return err
		}
		if size > maxExternalCell || size > uint64(len(data)-pos) {
			return errors.New("外部行缓存单元格长度损坏")
		}
		rawBytes := data[pos : pos+int(size)]
		pos += int(size)
		if flags&1 != 0 {
			fsize, err := get()
			if err != nil {
				return err
			}
			if fsize > maxExternalCell || fsize > uint64(len(data)-pos) {
				return errors.New("外部行缓存公式长度损坏")
			}
			pos += int(fsize)
		}
		if flags&4 != 0 {
			rsize, err := get()
			if err != nil {
				return err
			}
			if p.w.Format != "xlsb" || rsize < 1 || rsize > 4*formats.MaxCellRichRuns+1 || rsize > uint64(len(data)-pos) {
				return errors.New("外部行缓存富文本长度无效")
			}
			pos += int(rsize)
		}
		if flags&32 != 0 {
			r, e1 := get()
			c, e2 := get()
			if e1 != nil || e2 != nil || p.w.Format != "xlsb" || r < uint64(rowNum) || r > formats.ExcelRows || c < col || c > formats.ExcelColumns {
				return errors.New("XLSB 行缓存的数组公式范围无效")
			}
		}

		matched := false
		var display string
		switch kind {
		case 'n':
			if p.matcher.query.ContainsBytes(rawBytes) {
				matched = true
				display = p.styleTable.FormatNumeric(string(rawBytes), int(style), p.w.Date1904)
			} else if p.canMatchFormattedNum {
				st := int(style)
				if p.styleTable.IsGeneralStyle(st) {
					if p.canMatchZero && isDecimalZeroBytes(rawBytes) {
						rawStr := string(rawBytes)
						formatted := p.styleTable.FormatNumeric(rawStr, st, p.w.Date1904)
						if formatted != rawStr && p.matcher.query.Contains(formatted) {
							matched = true
							display = formatted
						}
					}
				} else if p.styleTable.NumericFormatCanMatchASCII(st, p.matcher.query.Needle()) {
					rawStr := string(rawBytes)
					formatted := p.styleTable.FormatNumeric(rawStr, st, p.w.Date1904)
					if formatted != rawStr && p.matcher.query.Contains(formatted) {
						matched = true
						display = formatted
					}
				}
			}
		case 'b':
			if len(rawBytes) == 1 && rawBytes[0] == '1' {
				if p.canMatchTrue {
					matched = true
					display = "TRUE"
				}
			} else if len(rawBytes) == 1 && rawBytes[0] == '0' {
				if p.canMatchFalse {
					matched = true
					display = "FALSE"
				}
			} else if p.matcher.query.ContainsBytes(rawBytes) {
				matched = true
				display = buf.text(rawBytes)
			}
		case '0':
			if p.canMatchNull || p.matcher.query.ContainsBytes(rawBytes) {
				matched = true
				display = "[NULL]"
			}
		default:
			if p.matcher.query.ContainsBytes(rawBytes) {
				matched = true
				display = buf.text(rawBytes)
			}
		}
		if matched {
			buf.add(SearchResult{
				Sheet: p.sheet, Row: rowNum, Col: int(col), Ref: ref.appendAddress(buf.refs, int(col), rowNum), Value: display,
			})
		}
	}
	if pos != len(data) {
		return errors.New("外部行缓存存在多余字节")
	}
	return nil
}

// A dense run often repeats its column widths. Verify every encoded length
// at the same offset as the previous row; a changed length, varint, or mixed
// row goes through the general framing checks. Cache only the common compact
// 1-byte lengths, and retain no references to the read-ahead buffer.
type denseRowShape struct {
	length int
	count  int
	at     [16]int
	sizes  [16]byte
}

func (s *denseRowShape) check(data []byte) (bool, error) {
	if len(data) < 3 || data[0] <= 0x80 || data[0] > 0x90 || data[1] != 0x80 || data[2] != 4 {
		return validateDenseRowFraming(data)
	}
	count := int(data[0] & 0x7f)
	if count == s.count && len(data) == s.length {
		i := 0
		for i < count && data[s.at[i]] == s.sizes[i] {
			i++
		}
		if i == count {
			return true, nil
		}
	}
	s.length = 0
	pos := 3
	for i := range count {
		if pos >= len(data) || data[pos] >= 0x80 {
			return validateDenseRowFraming(data)
		}
		s.at[i], s.sizes[i] = pos, data[pos]
		pos += int(data[pos]) + 1
	}
	if pos != len(data) {
		return validateDenseRowFraming(data)
	}
	s.count, s.length = count, pos
	return true, nil
}

func (w *Workbook) searchExternalResumable(ctx context.Context, idx *SheetIndex, sheet, query, mode string, limit int, state SearchCheckpoint, save SearchCheckpointSave, progress func(int, int, []SearchResult), stream *searchStream) (SearchCheckpoint, error) {
	matcher, err := newSearchMatcher(sheet, query, mode)
	if err != nil {
		return state, err
	}
	budget, err := newSearchHitBudget(save, state.Matches, stream)
	if err != nil {
		return state, err
	}
	total := idx.RowCount()
	if state.Next == total {
		state.Complete = true
		return state, saveSearchCheckpoint(state, save, true, stream)
	}

	isODS := idx.ODSRuns() != nil || (w.source != nil && w.source.ods != nil)
	if !isODS {
		plan := newExternalSearchPlan(w, sheet, mode, matcher)
		remaining := total - state.Next
		if remaining >= parallelSearchMinRows && runtime.GOMAXPROCS(0) > 1 {
			state, err = runParallelSearchChunks(
				ctx, idx.XMLPath, total, state.Next, limit, state, save, progress, stream, budget,
				250*time.Millisecond,
				func(workCtx context.Context, wf *os.File, startPos, endPos int, addRow searchBatchRow) searchChunkResult {
					var res searchChunkResult
					var shardMaxEnd int64
					if endPos > startPos {
						lastOff := idx.RowAt(endPos - 1)
						if lastOff.End > 0 && lastOff.End <= idx.XMLSize {
							shardMaxEnd = lastOff.End
						}
					}
					rs := indexedStream{f: wf, idx: idx, sequential: true, maxEnd: shardMaxEnd}
					defer rs.release()
					buf := newExternalSearchBuffer(mode, idx.MaxCol, stream != nil)
					buf.maxBytes = formats.SearchBatchBytes
					var prevEnd int64 = -1
					var blockNoMatchEnd int64 = -1
					var testedBlockEnd int64 = -1
					for i := startPos; i < endPos; i++ {
						if (i-startPos)&63 == 0 {
							if err := workCtx.Err(); err != nil {
								res.err = err
								res.errPos = i
								return res
							}
						}
						off := idx.RowAt(i)
						if prevEnd >= 0 && off.Start < prevEnd {
							res.err = errors.New("索引交叠")
							res.errPos = i
							return res
						}
						size := off.End - off.Start
						if size <= 0 || size > maxExternalRowBytes {
							res.err = errors.New("外部行索引损坏")
							res.errPos = i
							return res
						}
						if size > formats.SearchBatchBytes {
							return searchChunkResult{err: errSerialSearchRow, errPos: i}
						}
						rowBytes, _, err := rs.readRawOffset(off)
						if err != nil {
							res.err = err
							res.errPos = i
							return res
						}
						if plan.canRowReject && rs.end != testedBlockEnd {
							testedBlockEnd = rs.end
							blockNoMatchEnd = off.Start + int64(plan.matcher.query.UnmatchedPrefix(rs.block[off.Start-rs.start:]))
						}
						prevEnd = off.End
						if off.End <= blockNoMatchEnd {
							bStart := rs.start
							bEnd := blockNoMatchEnd
							block := rs.block
							nonDense := false
							for {
								rowData := block[off.Start-bStart : off.End-bStart]
								dense, verr := buf.shape.check(rowData)
								if verr != nil {
									res.err = fmt.Errorf("第 %d 行：%w", off.Number, verr)
									res.errPos = i
									return res
								}
								if !dense {
									rowBytes = rowData
									prevEnd = off.End
									nonDense = true
									break
								}
								prevEnd = off.End
								rs.lastStart, rs.hasLast = off.Start, true
								if i+1 >= endPos {
									break
								}
								if (i-startPos)&255 == 0 {
									if err := workCtx.Err(); err != nil {
										res.err = err
										res.errPos = i + 1
										return res
									}
								}
								nextOff := idx.RowAt(i + 1)
								if nextOff.Start < prevEnd || nextOff.End <= nextOff.Start || nextOff.End-nextOff.Start > maxExternalRowBytes || nextOff.Start < bStart || nextOff.End > bEnd {
									break
								}
								i++
								off = nextOff
							}
							if !nonDense {
								continue
							}
						}
						if err := plan.scanExternalRow(rowBytes, off.Number, &buf); err != nil {
							res.err = fmt.Errorf("第 %d 行：%w", off.Number, err)
							res.errPos = i
							return res
						}
						if buf.overflow {
							return searchChunkResult{err: errSerialSearchRow, errPos: i}
						}
						if len(buf.hits) > 0 && !addRow(i, buf.hits, buf.size) {
							return res
						}
					}
					return res
				},
			)
			if err != errSerialSearchRow {
				return state, err
			}
			if err = ctx.Err(); err != nil {
				return state, err
			}
		}

		results := state.Matches
		f, err := os.Open(idx.XMLPath)
		if err != nil {
			return state, err
		}
		defer func() { _ = f.Close() }()
		rs := indexedStream{f: f, idx: idx, sequential: true}
		defer rs.release()
		buf := newExternalSearchBuffer(mode, idx.MaxCol, stream != nil)
		buf.searchRowHits = serialRowHits(stream, limit)
		var prevEnd int64 = -1
		var blockNoMatchEnd int64 = -1
		var testedBlockEnd int64 = -1
		lastReport := time.Now()
		for i := state.Next; i < total; i++ {
			if i&63 == 0 {
				if err := ctx.Err(); err != nil {
					return state, err
				}
			}
			off := idx.RowAt(i)
			if prevEnd >= 0 && off.Start < prevEnd {
				return state, errors.New("索引交叠")
			}
			size := off.End - off.Start
			if size <= 0 || size > maxExternalRowBytes {
				return state, errors.New("外部行索引损坏")
			}
			rowBytes, _, err := rs.readRawOffset(off)
			if err != nil {
				return state, err
			}
			if plan.canRowReject && rs.end != testedBlockEnd {
				testedBlockEnd = rs.end
				blockNoMatchEnd = off.Start + int64(plan.matcher.query.UnmatchedPrefix(rs.block[off.Start-rs.start:]))
			}
			prevEnd = off.End
			if off.End <= blockNoMatchEnd {
				if save == nil && stream == nil {
					bStart := rs.start
					bEnd := blockNoMatchEnd
					block := rs.block
					nonDense := false
					for {
						rowData := block[off.Start-bStart : off.End-bStart]
						dense, verr := buf.shape.check(rowData)
						if verr != nil {
							return state, fmt.Errorf("第 %d 行：%w", off.Number, verr)
						}
						if !dense {
							rowBytes = rowData
							prevEnd = off.End
							nonDense = true
							break
						}
						prevEnd = off.End
						rs.lastStart, rs.hasLast = off.Start, true
						if i+1 >= total {
							break
						}
						if i&255 == 0 {
							if err := ctx.Err(); err != nil {
								return state, err
							}
						}
						nextOff := idx.RowAt(i + 1)
						if nextOff.Start < prevEnd || nextOff.End <= nextOff.Start || nextOff.End-nextOff.Start > maxExternalRowBytes || nextOff.Start < bStart || nextOff.End > bEnd {
							break
						}
						i++
						off = nextOff
					}
					if !nonDense {
						state.Next, state.Matches, state.Complete = i+1, results, i+1 == total
						if progress != nil && (i == total-1 || time.Since(lastReport) > 250*time.Millisecond) {
							progress(i+1, total, results)
							lastReport = time.Now()
						}
						continue
					}
				} else if dense, verr := buf.shape.check(rowBytes); verr != nil {
					return state, fmt.Errorf("第 %d 行：%w", off.Number, verr)
				} else if dense {
					state.Next, state.Matches, state.Complete = i+1, results, i+1 == total
					if err := saveSearchCheckpoint(state, save, state.Complete, stream); err != nil {
						return state, err
					}
					if progress != nil && (i == total-1 || (i&4095 == 0 && time.Since(lastReport) > 250*time.Millisecond)) {
						progress(i+1, total, results)
						lastReport = time.Now()
					}
					continue
				}
			}
			if err := plan.scanExternalRow(rowBytes, off.Number, &buf); err != nil {
				return state, fmt.Errorf("第 %d 行：%w", off.Number, err)
			}
			for _, hit := range buf.hits {
				if err := budget.collect(&results, hit); err != nil {
					return state, err
				}
				if len(results) >= limit {
					state.Matches, state.Complete, state.Truncated = results, true, true
					if err := saveSearchCheckpoint(state, save, true, stream); err != nil {
						return state, err
					}
					if progress != nil {
						progress(i+1, total, results)
					}
					return state, nil
				}
			}
			if buf.overflow {
				return state, searchresults.ErrQuickLimit
			}
			state.Next, state.Matches, state.Complete = i+1, results, i+1 == total
			if err := saveSearchCheckpoint(state, save, state.Complete, stream); err != nil {
				return state, err
			}
			if progress != nil && (i == total-1 || (i&4095 == 0 && time.Since(lastReport) > 250*time.Millisecond)) {
				progress(i+1, total, results)
				lastReport = time.Now()
			}
		}
		return state, nil
	}

	// ODS template-aware sequential path.
	results := state.Matches
	f, err := os.Open(idx.XMLPath)
	if err != nil {
		return state, err
	}
	defer func() { _ = f.Close() }()
	if _, err = f.Seek(idx.RowAt(state.Next).Start, io.SeekStart); err != nil {
		return state, err
	}
	br := bufio.NewReaderSize(f, 1<<20)
	offset := idx.RowAt(state.Next).Start
	buf := make([]byte, 0, 4096)
	scratch := make([]CellData, 0, min(32, idx.MaxCol))
	options := RowReadOptions{FormatValue: true, IncludeFormula: true, cellScratch: &scratch}
	lastReport := time.Now()
	for i := state.Next; i < total; i++ {
		off := idx.RowAt(i)
		if err := ctx.Err(); err != nil {
			return state, err
		}
		sameTemplate := idx.ODSRuns() != nil && len(buf) > 0 && off.End == offset && off.Start == offset-int64(len(buf))
		if skip := off.Start - offset; skip > 0 {
			if _, err = io.CopyN(io.Discard, br, skip); err != nil {
				return state, err
			}
			offset += skip
		} else if skip < 0 && !sameTemplate {
			return state, errors.New("索引交叠")
		}
		size := off.End - off.Start
		if size <= 0 || size > maxExternalRowBytes {
			return state, errors.New("外部行索引损坏")
		}
		if cap(buf) < int(size) {
			buf = make([]byte, size)
		}
		buf = buf[:int(size)]
		rowBytes := buf
		if !sameTemplate {
			if _, err = io.ReadFull(br, rowBytes); err != nil {
				return state, err
			}
			offset += size
		}
		row, err := w.decodeExternalRow(rowBytes, off.Number, 1, formats.ExcelColumns, nil, options)
		if err != nil {
			return state, fmt.Errorf("第 %d 行：%w", off.Number, err)
		}
		hitsBefore := budget.hits
		for _, cell := range row.Cells {
			matched := false
			if mode == "value" {
				matched = matchesCell(&matcher.query, cell)
			}
			if (mode == "formula" || mode == "reference") && cell.HasFormula && cell.Formula != "" {
				matched = matcher.matchFormula(strings.TrimPrefix(cell.Formula, "="))
			}
			if !matched {
				continue
			}
			hit := SearchResult{Sheet: sheet, Row: off.Number, Col: cell.Col, Ref: cell.Ref, Value: cell.Display}
			if mode != "value" {
				hit.Formula = cell.Formula
			}
			if err := budget.collect(&results, hit); err != nil {
				return state, err
			}
			if len(results) >= limit {
				state.Matches, state.Complete, state.Truncated = results, true, true
				if err := saveSearchCheckpoint(state, save, true, stream); err != nil {
					return state, err
				}
				if progress != nil {
					progress(i+1, total, results)
				}
				return state, nil
			}
		}
		clear(scratch[:min(len(row.Cells), cap(scratch))])
		if idx.ODSRuns() != nil && budget.hits == hitsBefore {
			// Simple search compares the stored values and formula text. Only
			// the result coordinate changes inside a repeated ODS template.
			run := idx.ODSRunAt(i)
			i = min(total, run.Position+run.Count) - 1
		}
		state.Next, state.Matches, state.Complete = i+1, results, i+1 == total
		if err := saveSearchCheckpoint(state, save, state.Complete, stream); err != nil {
			return state, err
		}
		if progress != nil && (i == total-1 || (i&4095 == 0 && time.Since(lastReport) > 250*time.Millisecond)) {
			progress(i+1, total, results)
			lastReport = time.Now()
		}
	}
	return state, nil
}
