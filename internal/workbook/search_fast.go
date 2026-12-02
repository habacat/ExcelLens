package workbook

// SearchSheet scans the extracted OOXML worksheet as a sequential byte stream.
// Unlike the general-purpose row reader it does not allocate a full XML decoder
// per row or materialize every cell. It is a search-only scanner: cell details
// are decoded when a hit is found, and regular XML decoding remains available
// for rendering, which makes unusual format features safer to maintain.

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math/bits"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"excellens/internal/formats"
	"excellens/internal/styles"
)

var (
	parallelSearchMinRows = 32768
	fastBangTag           = []byte("<!")
	fastColonFTag         = []byte(":f")
	fastTCloseIsClose     = []byte("</t></is>")
	fastSlashT            = []byte("/t")
	fastInlineStrBytes    = []byte("inlineStr")
)

func (w *Workbook) SearchSheet(idx *SheetIndex, sheetName, query, mode string, limit int, cancel <-chan struct{}, progress func(int, int, []SearchResult)) ([]SearchResult, bool, error) {
	if mode != "value" && mode != "reference" {
		mode = "formula"
	}
	ctx, stop := searchContext(cancel)
	defer stop()
	state, err := w.SearchSheetResumable(ctx, idx, sheetName, query, mode, limit, SearchCheckpoint{}, nil, progress)
	return state.Matches, state.Truncated, err
}

type searchChunkHit struct {
	pos int
	hit SearchResult
}

type searchChunkResult struct {
	final    bool
	startPos int
	endPos   int
	hits     []searchChunkHit
	err      error
	errPos   int
}

// runParallelSearchChunks partitions [start, total) into contiguous row chunks
// processed by up to min(GOMAXPROCS, 6) workers. Each worker opens its own
// read-only *os.File handle (avoiding Windows ReadAt serialization) and closes
// it before returning. Results are merged in strict ascending (row, col) order
// so matches, truncation cursors, checkpoints and streaming callbacks are 100%
// identical to the serial scanner.
func runParallelSearchChunks(
	ctx context.Context,
	xmlPath string,
	total, start, limit int,
	state SearchCheckpoint,
	save SearchCheckpointSave,
	progress func(int, int, []SearchResult),
	stream *searchStream,
	budget *searchHitBudget,
	progressInterval time.Duration,
	scanChunk func(workCtx context.Context, workerFile *os.File, startPos, endPos int, addRow func(int, []SearchResult) bool) searchChunkResult,
) (SearchCheckpoint, error) {
	remaining := total - start
	workers := min(runtime.GOMAXPROCS(0), 6)
	if workers < 2 {
		workers = 2
	}
	chunkSize := 16384
	if remaining < workers*chunkSize {
		chunkSize = max(4096, (remaining+workers-1)/workers)
	}
	numChunks := (remaining + chunkSize - 1) / chunkSize
	if workers > numChunks {
		workers = numChunks
	}
	// Allow one prefetched batch per worker. Sparse scans can start the next
	// chunk while earlier lanes finish; dense scans buffer at most one queued
	// and one in-progress batch per worker, each ending at a row boundary.
	const batchBytes = 256 << 10
	hitLimit := limit - len(state.Matches)
	workCtx, cancelWork := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer func() {
		cancelWork()
		wg.Wait()
	}()
	lanes := make([]chan searchChunkResult, workers)
	for lane := range workers {
		out := make(chan searchChunkResult, 1)
		lanes[lane] = out
		wg.Add(1)
		go func() {
			defer wg.Done()
			wf, openErr := os.Open(xmlPath)
			if openErr == nil {
				defer wf.Close()
			}
			for id := lane; id < numChunks && workCtx.Err() == nil; id += workers {
				cStart := start + id*chunkSize
				cEnd := min(cStart+chunkSize, total)
				next := cStart
				var hits []searchChunkHit
				size, count := 0, 0
				send := func(res searchChunkResult) bool {
					res.startPos, res.hits = next, hits
					select {
					case out <- res:
						next, hits, size = res.endPos, nil, 0
						return true
					case <-workCtx.Done():
						return false
					}
				}
				addRow := func(pos int, row []SearchResult) bool {
					for _, hit := range row {
						hits = append(hits, searchChunkHit{pos: pos, hit: hit})
						size += 112 + len(hit.Ref) + len(hit.Sheet) + len(hit.Value) + len(hit.Formula)
						count++
						if stream == nil && count >= hitLimit {
							return false
						}
					}
					return size < batchBytes || send(searchChunkResult{endPos: pos + 1})
				}
				res := searchChunkResult{err: openErr, errPos: cStart}
				if openErr == nil {
					res = scanChunk(workCtx, wf, cStart, cEnd, addRow)
				}
				res.endPos, res.final = cEnd, true
				if !send(res) || res.err != nil {
					return
				}
			}
		}()
	}

	matches := state.Matches
	lastProgress := time.Now()

	advanceCheckpoints := func(upToPos int) error {
		if save == nil {
			state.Next = upToPos
			state.Matches = matches
			state.Complete = state.Next == total
			return nil
		}
		for state.Next < upToPos {
			cp := ((state.Next / formats.CheckpointSearchRows) + 1) * formats.CheckpointSearchRows
			if cp <= upToPos {
				state.Next = cp
				state.Matches = matches
				state.Complete = state.Next == total
				if err := saveSearchCheckpoint(state, save, state.Complete, nil); err != nil {
					return err
				}
			} else {
				state.Next = upToPos
				state.Matches = matches
				state.Complete = state.Next == total
				break
			}
		}
		return nil
	}

	for expect := 0; expect < numChunks; {
		var res searchChunkResult
		select {
		case res = <-lanes[expect%workers]:
		case <-ctx.Done():
			return state, ctx.Err()
		}
		if res.final {
			expect++
		}
		if err := ctx.Err(); err != nil {
			return state, err
		}

		if stream != nil {
			hitIdx := 0
			endLimit := res.endPos
			if res.err != nil {
				endLimit = res.errPos
			}
			for pos := res.startPos; pos < endLimit; pos++ {
				for hitIdx < len(res.hits) && res.hits[hitIdx].pos == pos {
					if err := budget.collect(&matches, res.hits[hitIdx].hit); err != nil {
						return state, err
					}
					hitIdx++
				}
				state.Next, state.Matches, state.Complete = pos+1, matches, pos+1 == total
				if err := saveSearchCheckpoint(state, save, state.Complete, stream); err != nil {
					return state, err
				}
			}
			if res.err != nil {
				return state, res.err
			}
			if progress != nil && (res.endPos == total || time.Since(lastProgress) > progressInterval) {
				progress(res.endPos, total, matches)
				lastProgress = time.Now()
			}
			continue
		}

		for _, h := range res.hits {
			if h.pos > state.Next {
				if err := advanceCheckpoints(h.pos); err != nil {
					return state, err
				}
			}
			if err := budget.collect(&matches, h.hit); err != nil {
				return state, err
			}
			if len(matches) >= limit {
				state.Matches, state.Complete, state.Truncated = matches, true, true
				if err := saveSearchCheckpoint(state, save, true, nil); err != nil {
					return state, err
				}
				if progress != nil {
					progress(h.pos+1, total, matches)
				}
				return state, nil
			}
		}
		if res.err != nil {
			if res.errPos > state.Next {
				if err := advanceCheckpoints(res.errPos); err != nil {
					return state, err
				}
			}
			return state, res.err
		}
		if res.endPos > state.Next {
			if err := advanceCheckpoints(res.endPos); err != nil {
				return state, err
			}
		}
		if state.Complete && save != nil && state.Next%formats.CheckpointSearchRows != 0 {
			if err := saveSearchCheckpoint(state, save, true, nil); err != nil {
				return state, err
			}
		}
		if progress != nil && (res.endPos == total || time.Since(lastProgress) > progressInterval) {
			progress(res.endPos, total, matches)
			lastProgress = time.Now()
		}
	}
	return state, nil
}

type xlsxSearchPlan struct {
	w                    *Workbook
	idx                  *SheetIndex
	sheetName            string
	mode                 string
	matcher              searchMatcher
	styleTable           styles.Table
	sharedMatch          []bool
	sharedPrecomputed    bool
	matchedSSTCount      int
	singleMatchedSST     int
	singleSSTDigits      []byte
	canMatchFormattedNum bool
	canMatchZero         bool
	canMatchTrue         bool
	canMatchFalse        bool
	canMatchInvalidSST   bool
	canFastRejectRow     bool
	anchorMatches        map[string]bool
}

func newXLSXSearchPlan(w *Workbook, idx *SheetIndex, sheetName, mode string, matcher searchMatcher, remaining int) xlsxSearchPlan {
	p := xlsxSearchPlan{
		w:                w,
		idx:              idx,
		sheetName:        sheetName,
		mode:             mode,
		matcher:          matcher,
		styleTable:       styles.Table{Styles: w.Styles, NumFmts: w.NumFmts},
		singleMatchedSST: -1,
	}
	if mode == "value" {
		p.canMatchZero = matcher.query.contains("0")
		p.canMatchTrue = matcher.query.contains("TRUE")
		p.canMatchFalse = matcher.query.contains("FALSE")
		p.canMatchInvalidSST = matcher.query.contains("[共享字符串索引无效]")
		p.canMatchFormattedNum = p.styleTable.NumericFormatCanMatchAnyASCII(matcher.query.needle)
		if len(w.Shared) == 0 {
			p.sharedPrecomputed = true
		} else if len(w.Shared) <= 8192 || int64(remaining)*16 >= int64(len(w.Shared)) {
			p.sharedMatch = make([]bool, len(w.Shared))
			for si, s := range w.Shared {
				if matcher.query.contains(s) {
					p.sharedMatch[si] = true
					p.matchedSSTCount++
					p.singleMatchedSST = si
				}
			}
			p.sharedPrecomputed = true
			if p.matchedSSTCount == 1 {
				p.singleSSTDigits = []byte(strconv.Itoa(p.singleMatchedSST))
			}
		}
		p.canFastRejectRow = matcher.query.asciiNeedle &&
			!p.canMatchFormattedNum &&
			!p.canMatchTrue && !p.canMatchFalse &&
			!p.canMatchInvalidSST &&
			p.sharedPrecomputed &&
			p.matchedSSTCount <= 1 &&
			strings.IndexByte(matcher.query.needle, '\n') < 0 &&
			strings.IndexByte(matcher.query.needle, '\r') < 0
	} else if mode == "formula" && !matcher.relativeDependent {
		p.anchorMatches = make(map[string]bool, len(idx.SharedAnchors))
		for key, anchor := range idx.SharedAnchors {
			p.anchorMatches[key] = matcher.query.contains(anchor.Formula)
		}
	}
	return p
}

// hasXMLBang checks for "<!" (comments / CDATA) by scanning for the rare '!'
// byte instead of the ubiquitous '<' byte.
func hasXMLBang(b []byte) bool {
	for p := 0; p < len(b); {
		i := bytes.IndexByte(b[p:], '!')
		if i < 0 {
			return false
		}
		pos := p + i
		if pos > 0 && b[pos-1] == '<' {
			return true
		}
		p = pos + 1
	}
	return false
}

// hasXMLPI checks for "<?" (processing instructions) by scanning for the rare
// '?' byte instead of the ubiquitous '<' byte.
func hasXMLPI(b []byte) bool {
	for p := 0; p < len(b); {
		i := bytes.IndexByte(b[p:], '?')
		if i < 0 {
			return false
		}
		pos := p + i
		if pos > 0 && b[pos-1] == '<' {
			return true
		}
		p = pos + 1
	}
	return false
}

// hasColonRT checks for ":r" or ":t" (prefixed rich-text / phonetic / text tags)
// by scanning for the rare ':' byte.
func hasColonRT(b []byte) bool {
	for p := 0; p < len(b); {
		i := bytes.IndexByte(b[p:], ':')
		if i < 0 {
			return false
		}
		pos := p + i
		if pos+1 < len(b) && (b[pos+1] == 'r' || b[pos+1] == 't') {
			return true
		}
		p = pos + 1
	}
	return false
}

// hasIsTagFast checks for "<is" by scanning for the rare 'i' byte (zero hits
// on standard SST worksheets).
func hasIsTagFast(b []byte) bool {
	for p := 0; p < len(b); {
		i := bytes.IndexByte(b[p:], 'i')
		if i < 0 {
			return false
		}
		pos := p + i
		if pos > 0 && pos+1 < len(b) && b[pos-1] == '<' && b[pos+1] == 's' {
			return true
		}
		p = pos + 1
	}
	return false
}

// hasSplitInlineText reports whether b (already known to contain "<is") may
// split inline text across multiple <t> elements or rich-text <r> runs.
// Scanning for "/t" avoids false AVX2 pair hits on <row>, </c>, </v>, </is>,
// and </row>. Proving every "</t" is immediately followed by "></is>" proves
// neither <r><t>...</t></r> nor multiple <t> elements exist inside any <is>.
func hasSplitInlineText(b []byte, isFinal bool) bool {
	for p := 0; p < len(b); {
		i := bytes.Index(b[p:], fastSlashT)
		if i < 0 {
			return false
		}
		pos := p + i
		if pos > 0 && b[pos-1] == '<' {
			if pos+8 > len(b) {
				return isFinal
			}
			if b[pos+2] != '>' || b[pos+3] != '<' || b[pos+4] != '/' ||
				b[pos+5] != 'i' || b[pos+6] != 's' || b[pos+7] != '>' {
				return true
			}
			p = pos + 8
			continue
		}
		p = pos + 2
	}
	return false
}

// hasSSTIndexBytes reports whether b contains ">0*<digits><" (matching both
// <v>N</v> and leading-zero <v>00N</v> while rejecting unrelated numbers like
// <v>45041</v> and cell refs like r="A41"). Uses branchless 32-byte unrolled
// 64-bit SWAR on the trailing "<d_{n-2}><d_{n-1}><" (or "<d_0><") signature
// to avoid bytes.Index Cutover degradation and branch mispredictions.
func hasSSTIndexBytes(b, digits []byte) bool {
	n := len(digits)
	if n == 0 || len(b) < n+2 {
		return false
	}
	const (
		loBits = 0x0101010101010101
		hiBits = 0x8080808080808080
		ltMask = uint64('<') * loBits
	)
	checkAt := func(ltPos int) bool {
		start := ltPos - n
		if start < 1 || ltPos >= len(b) || b[ltPos] != '<' {
			return false
		}
		if !bytes.Equal(b[start:ltPos], digits) {
			return false
		}
		k := start - 1
		for k >= 0 && b[k] == '0' {
			k--
		}
		return k >= 0 && b[k] == '>'
	}
	if n >= 2 {
		m0 := uint64(digits[n-2]) * loBits
		m1 := uint64(digits[n-1]) * loBits
		i := n - 1 // position of digits[n-2] when start == 1
		for ; i+34 <= len(b); i += 32 {
			s := b[i : i+34]
			v0 := binary.LittleEndian.Uint64(s[0:8]) ^ m0
			v1 := binary.LittleEndian.Uint64(s[1:9]) ^ m1
			v2 := binary.LittleEndian.Uint64(s[2:10]) ^ ltMask
			b0 := ((v0 - loBits) &^ v0) & ((v1 - loBits) &^ v1) & ((v2 - loBits) &^ v2) & hiBits

			v0 = binary.LittleEndian.Uint64(s[8:16]) ^ m0
			v1 = binary.LittleEndian.Uint64(s[9:17]) ^ m1
			v2 = binary.LittleEndian.Uint64(s[10:18]) ^ ltMask
			b1 := ((v0 - loBits) &^ v0) & ((v1 - loBits) &^ v1) & ((v2 - loBits) &^ v2) & hiBits

			v0 = binary.LittleEndian.Uint64(s[16:24]) ^ m0
			v1 = binary.LittleEndian.Uint64(s[17:25]) ^ m1
			v2 = binary.LittleEndian.Uint64(s[18:26]) ^ ltMask
			b2 := ((v0 - loBits) &^ v0) & ((v1 - loBits) &^ v1) & ((v2 - loBits) &^ v2) & hiBits

			v0 = binary.LittleEndian.Uint64(s[24:32]) ^ m0
			v1 = binary.LittleEndian.Uint64(s[25:33]) ^ m1
			v2 = binary.LittleEndian.Uint64(s[26:34]) ^ ltMask
			b3 := ((v0 - loBits) &^ v0) & ((v1 - loBits) &^ v1) & ((v2 - loBits) &^ v2) & hiBits

			if (b0 | b1 | b2 | b3) != 0 {
				for b0 != 0 {
					lane := bits.TrailingZeros64(b0) >> 3
					if checkAt(i + lane + 2) {
						return true
					}
					b0 &= b0 - 1
				}
				for b1 != 0 {
					lane := bits.TrailingZeros64(b1) >> 3
					if checkAt(i + 8 + lane + 2) {
						return true
					}
					b1 &= b1 - 1
				}
				for b2 != 0 {
					lane := bits.TrailingZeros64(b2) >> 3
					if checkAt(i + 16 + lane + 2) {
						return true
					}
					b2 &= b2 - 1
				}
				for b3 != 0 {
					lane := bits.TrailingZeros64(b3) >> 3
					if checkAt(i + 24 + lane + 2) {
						return true
					}
					b3 &= b3 - 1
				}
			}
		}
		d0, d1 := digits[n-2], digits[n-1]
		for ; i+2 < len(b); i++ {
			if b[i] == d0 && b[i+1] == d1 && b[i+2] == '<' && checkAt(i+2) {
				return true
			}
		}
		return false
	}
	// Single-digit SST index (0..9): branchless 32-byte SWAR on "<d0><".
	d0 := digits[0]
	m0 := uint64(d0) * loBits
	i := 1
	for ; i+33 <= len(b); i += 32 {
		s := b[i : i+33]
		v0 := binary.LittleEndian.Uint64(s[0:8]) ^ m0
		v1 := binary.LittleEndian.Uint64(s[1:9]) ^ ltMask
		b0 := ((v0 - loBits) &^ v0) & ((v1 - loBits) &^ v1) & hiBits

		v0 = binary.LittleEndian.Uint64(s[8:16]) ^ m0
		v1 = binary.LittleEndian.Uint64(s[9:17]) ^ ltMask
		b1 := ((v0 - loBits) &^ v0) & ((v1 - loBits) &^ v1) & hiBits

		v0 = binary.LittleEndian.Uint64(s[16:24]) ^ m0
		v1 = binary.LittleEndian.Uint64(s[17:25]) ^ ltMask
		b2 := ((v0 - loBits) &^ v0) & ((v1 - loBits) &^ v1) & hiBits

		v0 = binary.LittleEndian.Uint64(s[24:32]) ^ m0
		v1 = binary.LittleEndian.Uint64(s[25:33]) ^ ltMask
		b3 := ((v0 - loBits) &^ v0) & ((v1 - loBits) &^ v1) & hiBits

		if (b0 | b1 | b2 | b3) != 0 {
			for b0 != 0 {
				lane := bits.TrailingZeros64(b0) >> 3
				if checkAt(i + lane + 1) {
					return true
				}
				b0 &= b0 - 1
			}
			for b1 != 0 {
				lane := bits.TrailingZeros64(b1) >> 3
				if checkAt(i + 8 + lane + 1) {
					return true
				}
				b1 &= b1 - 1
			}
			for b2 != 0 {
				lane := bits.TrailingZeros64(b2) >> 3
				if checkAt(i + 16 + lane + 1) {
					return true
				}
				b2 &= b2 - 1
			}
			for b3 != 0 {
				lane := bits.TrailingZeros64(b3) >> 3
				if checkAt(i + 24 + lane + 1) {
					return true
				}
				b3 &= b3 - 1
			}
		}
	}
	for ; i+1 < len(b); i++ {
		if b[i] == d0 && b[i+1] == '<' && checkAt(i+1) {
			return true
		}
	}
	return false
}

func (p *xlsxSearchPlan) rowInnerMayMatch(rowInner []byte) bool {
	if p.matchedSSTCount == 1 && hasSSTIndexBytes(rowInner, p.singleSSTDigits) {
		return true
	}
	if p.matcher.query.containsBytes(rowInner) {
		return true
	}
	if bytes.IndexByte(rowInner, '&') >= 0 ||
		hasXMLBang(rowInner) ||
		hasXMLPI(rowInner) ||
		hasColonRT(rowInner) {
		return true
	}
	if hasIsTagFast(rowInner) && hasSplitInlineText(rowInner, true) {
		return true
	}
	return false
}

func (p *xlsxSearchPlan) blockTileMayMatch(tile []byte, isFinal bool) bool {
	if p.matcher.query.containsBytes(tile) {
		return true
	}
	if bytes.IndexByte(tile, '&') >= 0 ||
		hasXMLBang(tile) ||
		hasXMLPI(tile) ||
		hasColonRT(tile) {
		return true
	}
	// The opening <is> may be in an earlier tile of the same long cell.
	if hasSplitInlineText(tile, isFinal) {
		return true
	}
	return false
}

// blockMayMatch performs a sound SIMD scan over a contiguous span of indexed
// worksheet rows using 64 KiB L2-resident overlapping tiles so all passes hit
// private L2 cache instead of re-streaming from DRAM. Returning false proves
// no row in span can match.
func (p *xlsxSearchPlan) blockMayMatch(span []byte) bool {
	const tileSize = 64 << 10
	// The decimal reference can have arbitrarily many leading zeroes.
	// Scan it once across the span so tile boundaries cannot split it.
	if p.matchedSSTCount == 1 && hasSSTIndexBytes(span, p.singleSSTDigits) {
		return true
	}
	if len(span) <= tileSize {
		return p.blockTileMayMatch(span, true)
	}
	overlap := max(64, len(p.matcher.query.needleBytes)+16)
	if overlap >= tileSize/2 {
		return p.blockTileMayMatch(span, true)
	}
	step := tileSize - overlap
	for off := 0; off < len(span); off += step {
		hi := min(off+tileSize, len(span))
		isFinal := hi == len(span)
		if p.blockTileMayMatch(span[off:hi], isFinal) {
			return true
		}
		if isFinal {
			break
		}
	}
	return false
}

func isDecimalZeroBytes(b []byte) bool {
	n := len(b)
	if n == 0 {
		return false
	}
	c0 := b[0]
	if c0 >= '1' && c0 <= '9' {
		return false
	}
	if (c0 == '-' || c0 == '+') && n > 1 && b[1] >= '1' && b[1] <= '9' {
		return false
	}
	if n == 1 {
		return c0 == '0'
	}
	return styles.IsDecimalZero(string(b))
}

// scanXLSXRow scans a single OOXML row and appends any matches to hitsOut.
// If any unusual OOXML construct (CDATA, comments, rPh, extLst, AlternateContent,
// prefixed tags) is encountered, it discards partial hits from this row and
// falls back cleanly to the structural XML decoder.
func (p *xlsxSearchPlan) scanXLSXRow(
	file *os.File,
	rowIdx int,
	rowOff RowOffset,
	row []byte,
	referenceGroups map[string]sharedRefCandidates,
	hitsOut *[]SearchResult,
) error {
	*hitsOut = (*hitsOut)[:0]
	rowInner := row
	hasHeader := false
	rowStyle := 0
	if len(row) >= 5 && row[0] == '<' && row[1] == 'r' && row[2] == 'o' && row[3] == 'w' &&
		(isXMLSpace(row[4]) || row[4] == '>' || row[4] == '/') {
		if headerEnd := fastTagEnd(row, 0); headerEnd >= 0 {
			hasHeader = true
			headerTag := row[:headerEnd+1]
			if isSelfClosingTag(headerTag) {
				if headerEnd+1 >= len(row) || bytes.IndexByte(row[headerEnd+1:], '<') < 0 {
					return nil
				}
				hasHeader = false
			} else {
				_, rowStyleAttr := parseRowHeaderAttrs(headerTag)
				rowStyle = resolveRowStyle(rowStyleAttr, len(p.w.Styles))
				rowInner = row[headerEnd+1:]
			}
		}
	}

	if p.mode == "value" {
		if p.canFastRejectRow && hasHeader && !p.rowInnerMayMatch(rowInner) {
			return nil
		}
	} else {
		if !bytes.Contains(rowInner, fastFTag) && !bytes.Contains(rowInner, fastColonFTag) && !bytes.Contains(rowInner, fastBangTag) && !hasXMLPI(rowInner) {
			return nil
		}
	}

	fallback := func() error {
		*hitsOut = (*hitsOut)[:0]
		parsed, parseErr := p.w.readRowFromFile(file, p.idx, rowIdx, 1, formats.ExcelColumns)
		if parseErr != nil {
			return parseErr
		}
		for _, cell := range parsed.Cells {
			matched := false
			if p.mode == "value" {
				matched = p.matcher.query.matchesCell(cell)
			} else if cell.HasFormula && cell.Formula != "" {
				matched = p.matcher.matchFormula(strings.TrimPrefix(cell.Formula, "="))
			}
			if !matched {
				continue
			}
			hit := SearchResult{Sheet: p.sheetName, Ref: cell.Ref, Row: rowOff.Number, Col: cell.Col, Value: cell.Display}
			if p.mode != "value" {
				hit.Formula = cell.Formula
			}
			*hitsOut = append(*hitsOut, hit)
		}
		return nil
	}

	if !hasHeader {
		return fallback()
	}

	*hitsOut = (*hitsOut)[:0]
	pos := 0
	lastColumn := 0

	for pos < len(rowInner) {
		rel := bytes.IndexByte(rowInner[pos:], '<')
		if rel < 0 {
			break
		}
		pos += rel
		if pos+1 >= len(rowInner) {
			return fallback()
		}
		nextByte := rowInner[pos+1]
		if nextByte == '/' {
			if bytes.HasPrefix(rowInner[pos:], fastRowCloseTag) {
				pos += len(fastRowCloseTag)
				if pos < len(rowInner) && bytes.IndexByte(rowInner[pos:], '<') >= 0 {
					return fallback()
				}
				return nil
			}
			return fallback()
		}
		if nextByte != 'c' || pos+2 >= len(rowInner) ||
			(!isXMLSpace(rowInner[pos+2]) && rowInner[pos+2] != '>' && rowInner[pos+2] != '/') {
			return fallback()
		}
		end, refRaw, typ, styleRaw := readCellStart(rowInner, pos)
		if end < 0 {
			return fallback()
		}
		tag := rowInner[pos : end+1]

		var col int
		if len(refRaw) == 0 {
			lastColumn++
			if lastColumn > formats.ExcelColumns {
				return fallback()
			}
			col = lastColumn
		} else {
			col = parseStrictCellRefColBytes(refRaw)
			if col == 0 {
				return fallback()
			}
			lastColumn = col
		}

		bodyStart := end + 1
		if isSelfClosingTag(tag) {
			pos = bodyStart
			if p.mode == "value" && p.canMatchInvalidSST && len(typ) == 1 && typ[0] == 's' {
				var ref string
				if len(refRaw) > 0 {
					ref = string(refRaw)
				} else {
					ref = ColumnName(col) + strconv.Itoa(rowOff.Number)
				}
				*hitsOut = append(*hitsOut, SearchResult{
					Sheet: p.sheetName, Ref: ref, Row: rowOff.Number, Col: col, Value: "[共享字符串索引无效]",
				})
			}
			continue
		}

		// Ultra-fast direct path for <c ...><v>...</v></c>.
		if bodyStart+11 <= len(rowInner) && rowInner[bodyStart] == '<' && rowInner[bodyStart+1] == 'v' && rowInner[bodyStart+2] == '>' {
			valStart := bodyStart + 3
			lt := bytes.IndexByte(rowInner[valStart:], '<')
			if lt >= 0 && valStart+lt+len(fastVCloseCClose) <= len(rowInner) &&
				bytes.Equal(rowInner[valStart+lt:valStart+lt+len(fastVCloseCClose)], fastVCloseCClose) {
				rawBytes := rowInner[valStart : valStart+lt]
				pos = valStart + lt + len(fastVCloseCClose)
				if p.mode != "value" {
					// No <f> element inside <c><v>...</v></c>.
					continue
				}
				if matched, display, ok := p.matchValueBytes(typ, styleRaw, rowStyle, rawBytes); ok && matched {
					var ref string
					if len(refRaw) > 0 {
						ref = string(refRaw)
					} else {
						ref = ColumnName(col) + strconv.Itoa(rowOff.Number)
					}
					*hitsOut = append(*hitsOut, SearchResult{
						Sheet: p.sheetName, Ref: ref, Row: rowOff.Number, Col: col, Value: display,
					})
				}
				continue
			}
		}

		closing := bytes.Index(rowInner[bodyStart:], fastCCloseTag)
		if closing < 0 {
			return fallback()
		}
		body := rowInner[bodyStart : bodyStart+closing]
		if hasUnsafeXMLTag(body) {
			return fallback()
		}
		pos = bodyStart + closing + len(fastCCloseTag)

		if p.mode == "value" {
			matched, display, hasVal := p.matchCellBodyValue(typ, styleRaw, rowStyle, body)
			if !hasVal || !matched {
				continue
			}
			var ref string
			if len(refRaw) > 0 {
				ref = string(refRaw)
			} else {
				ref = ColumnName(col) + strconv.Itoa(rowOff.Number)
			}
			*hitsOut = append(*hitsOut, SearchResult{
				Sheet: p.sheetName, Ref: ref, Row: rowOff.Number, Col: col, Value: display,
			})
			continue
		}

		formulaTag, formulaBytes, found := fastElementBytes(body, fastFTag, fastFCloseTag)
		if !found {
			continue
		}
		var ref string
		if len(refRaw) > 0 {
			ref = string(refRaw)
		} else {
			ref = ColumnName(col) + strconv.Itoa(rowOff.Number)
		}
		fType, _, fSI := parseFormulaAttrs(formulaTag)
		isShared := bytes.Equal(fType, fastSharedVal) || (bytes.IndexByte(fType, '&') >= 0 && xmlUnescape(fType) == "shared")
		var formula, hitFormula string
		if len(formulaBytes) > 0 {
			fText := strings.TrimSpace(xmlUnescape(formulaBytes))
			if fText != "" {
				formula = fText
				hitFormula = "=" + fText
			}
		}
		if hitFormula == "" && isShared {
			si := xmlUnescape(fSI)
			if anchor, ok := p.idx.SharedAnchors[si]; ok {
				if p.anchorMatches != nil && !p.anchorMatches[si] {
					continue
				}
				if p.mode == "reference" {
					candidates, ok := referenceGroups[si]
					if !ok {
						candidates = newSharedRefCandidates(anchor)
						referenceGroups[si] = candidates
					}
					if !candidates.potentiallyReferences(ref, p.matcher.targetCol, p.matcher.targetRow) {
						continue
					}
				}
				formula = translateSharedFormula(anchor.Formula, anchor.Ref, ref)
				hitFormula = "=" + formula
			} else {
				hitFormula = "[共享公式组 si=" + si + "：未找到主公式]"
				formula = hitFormula
			}
		}
		if hitFormula == "" {
			continue
		}
		if p.matcher.matchFormula(formula) {
			style := resolveCellStyle(styleRaw, rowStyle)
			display, _ := p.w.fastCellValueType(typ, style, body)
			*hitsOut = append(*hitsOut, SearchResult{
				Sheet: p.sheetName, Ref: ref, Row: rowOff.Number, Col: col, Formula: hitFormula, Value: display,
			})
		}
	}
	return nil
}

// matchValueBytes checks whether a <v>...</v> payload matches in value mode
// without heap allocations on non-matching cells, returning the formatted
// display string only when matched is true.
func (p *xlsxSearchPlan) matchValueBytes(typ, styleRaw []byte, rowStyle int, rawBytes []byte) (matched bool, display string, hasVal bool) {
	if len(typ) == 1 {
		switch typ[0] {
		case 's':
			n, ok := parseNonNegativeIntBytes(rawBytes)
			if !ok {
				if v, err := parseNonNegativeInt(xmlUnescape(rawBytes)); err == nil {
					n, ok = v, true
				}
			}
			if !ok || n >= len(p.w.Shared) {
				if p.canMatchInvalidSST {
					return true, "[共享字符串索引无效]", true
				}
				return false, "", true
			}
			if p.sharedMatch != nil {
				if p.sharedMatch[n] {
					return true, p.w.Shared[n], true
				}
				return false, "", true
			}
			s := p.w.Shared[n]
			if p.matcher.query.contains(s) {
				return true, s, true
			}
			return false, "", true
		case 'b':
			if len(rawBytes) == 1 {
				if rawBytes[0] == '1' {
					if p.canMatchTrue {
						return true, "TRUE", true
					}
					return false, "", true
				}
				if rawBytes[0] == '0' {
					if p.canMatchFalse {
						return true, "FALSE", true
					}
					return false, "", true
				}
			}
			v := xmlUnescape(rawBytes)
			switch v {
			case "1":
				v = "TRUE"
			case "0":
				v = "FALSE"
			}
			if p.matcher.query.contains(v) {
				return true, v, true
			}
			return false, "", true
		case 'n':
			return p.matchNumericValueBytes(styleRaw, rowStyle, rawBytes)
		}
	} else if len(typ) == 0 {
		return p.matchNumericValueBytes(styleRaw, rowStyle, rawBytes)
	}
	if bytes.IndexByte(rawBytes, '&') < 0 && bytes.IndexByte(rawBytes, '\r') < 0 {
		if p.matcher.query.containsBytes(rawBytes) {
			return true, string(rawBytes), true
		}
		return false, "", true
	}
	v := xmlUnescape(rawBytes)
	if p.matcher.query.contains(v) {
		return true, v, true
	}
	return false, "", true
}

func (p *xlsxSearchPlan) matchNumericValueBytes(styleRaw []byte, rowStyle int, rawBytes []byte) (matched bool, display string, hasVal bool) {
	noEscape := bytes.IndexByte(rawBytes, '&') < 0 && bytes.IndexByte(rawBytes, '\r') < 0
	var rawStr string
	var rawMatched bool
	if noEscape {
		rawMatched = p.matcher.query.containsBytes(rawBytes)
	} else {
		rawStr = xmlUnescape(rawBytes)
		rawMatched = p.matcher.query.contains(rawStr)
	}
	if rawMatched {
		if rawStr == "" {
			rawStr = string(rawBytes)
		}
		style := resolveCellStyle(styleRaw, rowStyle)
		return true, p.styleTable.FormatNumeric(rawStr, style, p.w.Date1904), true
	}
	if !p.canMatchFormattedNum {
		return false, "", true
	}
	style := resolveCellStyle(styleRaw, rowStyle)
	if p.styleTable.IsGeneralStyle(style) {
		if !p.canMatchZero {
			return false, "", true
		}
		if noEscape {
			if !isDecimalZeroBytes(rawBytes) {
				return false, "", true
			}
			rawStr = string(rawBytes)
		} else if !styles.IsDecimalZero(rawStr) {
			return false, "", true
		}
		formatted := p.styleTable.FormatNumeric(rawStr, style, p.w.Date1904)
		if formatted != rawStr && p.matcher.query.contains(formatted) {
			return true, formatted, true
		}
		return false, "", true
	}
	if !p.styleTable.NumericFormatCanMatchASCII(style, p.matcher.query.needle) {
		return false, "", true
	}
	if rawStr == "" {
		rawStr = xmlUnescape(rawBytes)
	}
	formatted := p.styleTable.FormatNumeric(rawStr, style, p.w.Date1904)
	if formatted != rawStr && p.matcher.query.contains(formatted) {
		return true, formatted, true
	}
	return false, "", true
}

func (p *xlsxSearchPlan) matchCellBodyValue(typ, styleRaw []byte, rowStyle int, body []byte) (matched bool, display string, hasVal bool) {
	if bytes.Equal(typ, fastInlineStrBytes) {
		if len(body) >= len(fastIsTOpen)+len(fastTCloseIsClose) &&
			bytes.HasPrefix(body, fastIsTOpen) &&
			bytes.HasSuffix(body, fastTCloseIsClose) {
			inner := body[len(fastIsTOpen) : len(body)-len(fastTCloseIsClose)]
			if bytes.IndexByte(inner, '<') < 0 && bytes.IndexByte(inner, '&') < 0 && bytes.IndexByte(inner, '\r') < 0 {
				if p.matcher.query.containsBytes(inner) {
					return true, string(inner), true
				}
				return false, "", true
			}
		}
		if inline, found := inlineStringValue(body); found {
			if p.matcher.query.contains(inline) {
				return true, inline, true
			}
			return false, "", true
		}
	}
	_, rawBytes, ok := fastElementBytes(body, fastVTag, fastVCloseTag)
	if !ok {
		if len(typ) == 1 && typ[0] == 's' {
			if p.canMatchInvalidSST {
				return true, "[共享字符串索引无效]", true
			}
			return false, "", true
		}
		return false, "", false
	}
	return p.matchValueBytes(typ, styleRaw, rowStyle, rawBytes)
}

func (w *Workbook) searchSimpleResumable(ctx context.Context, idx *SheetIndex, sheetName, query, mode string, limit int, state SearchCheckpoint, save SearchCheckpointSave, progress func(int, int, []SearchResult), stream *searchStream) (SearchCheckpoint, error) {
	matcher, err := newSearchMatcher(sheetName, query, mode)
	if err != nil {
		return state, err
	}
	if isExternalRows(idx.XMLPath) {
		return w.searchExternalResumable(ctx, idx, sheetName, query, mode, limit, state, save, progress, stream)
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
	remaining := total - state.Next
	plan := newXLSXSearchPlan(w, idx, sheetName, mode, matcher, remaining)

	if remaining >= parallelSearchMinRows && runtime.GOMAXPROCS(0) > 1 {
		return runParallelSearchChunks(
			ctx, idx.XMLPath, total, state.Next, limit, state, save, progress, stream, budget,
			120*time.Millisecond,
			func(workCtx context.Context, wf *os.File, startPos, endPos int, addRow func(int, []SearchResult) bool) searchChunkResult {
				var res searchChunkResult
				var refGroups map[string]sharedRefCandidates
				if mode == "reference" {
					refGroups = make(map[string]sharedRefCandidates, 16)
				}
				var shardMaxEnd int64
				if endPos > startPos {
					lastOff := idx.RowAt(endPos - 1)
					if lastOff.End > 0 && lastOff.End <= idx.XMLSize {
						shardMaxEnd = lastOff.End
					}
				}
				rs := indexedStream{f: wf, idx: idx, sequential: true, maxEnd: shardMaxEnd}
				defer rs.release()
				var rowHits []SearchResult
				var prevEnd int64 = -1
				var testedBlockEnd int64 = -1
				for i := startPos; i < endPos; i++ {
					if (i-startPos)&63 == 0 {
						if err := workCtx.Err(); err != nil {
							res.err = err
							res.errPos = i
							return res
						}
					}
					rowOff := idx.RowAt(i)
					if prevEnd >= 0 && rowOff.Start < prevEnd {
						res.err = fmt.Errorf("行索引重叠：%d", rowOff.Number)
						res.errPos = i
						return res
					}
					length := rowOff.End - rowOff.Start
					if length <= 0 || length > 128<<20 {
						res.err = fmt.Errorf("行 %d 长度超出限制", rowOff.Number)
						res.errPos = i
						return res
					}
					row, _, err := rs.readRaw(i)
					if err != nil {
						res.err = err
						res.errPos = i
						return res
					}
					// Sound block-level fast reject: scan up to 1 MiB of rows in one pass.
					if plan.canFastRejectRow && rs.end != testedBlockEnd {
						testedBlockEnd = rs.end
						blockLast := i
						lastEnd := rowOff.End
						validSpan := true
						for j := i + 1; j < endPos; j++ {
							ro := idx.RowAt(j)
							if ro.Start < lastEnd || ro.End-ro.Start <= 0 || ro.End-ro.Start > 128<<20 {
								validSpan = false
								break
							}
							if ro.End > rs.end {
								break
							}
							blockLast = j
							lastEnd = ro.End
						}
						if validSpan && blockLast-i >= 8 {
							span := rs.block[rowOff.Start-rs.start : lastEnd-rs.start]
							if !plan.blockMayMatch(span) {
								prevEnd = lastEnd
								i = blockLast
								continue
							}
						}
					}
					prevEnd = rowOff.End
					if err := plan.scanXLSXRow(wf, i, rowOff, row, refGroups, &rowHits); err != nil {
						res.err = err
						res.errPos = i
						return res
					}
					if len(rowHits) > 0 && !addRow(i, rowHits) {
						return res
					}
				}
				return res
			},
		)
	}

	matches := state.Matches
	file, err := os.Open(idx.XMLPath)
	if err != nil {
		return state, err
	}
	defer func() { _ = file.Close() }()
	rs := indexedStream{f: file, idx: idx, sequential: true}
	defer rs.release()

	var referenceGroups map[string]sharedRefCandidates
	if mode == "reference" {
		referenceGroups = make(map[string]sharedRefCandidates, 32)
	}
	var rowHits []SearchResult
	var prevEnd int64 = -1
	var testedBlockEnd int64 = -1
	lastProgress := time.Now()
	for i := state.Next; i < total; i++ {
		if i&63 == 0 {
			if err := ctx.Err(); err != nil {
				return state, err
			}
		}
		rowOff := idx.RowAt(i)
		if prevEnd >= 0 && rowOff.Start < prevEnd {
			return state, fmt.Errorf("行索引重叠：%d", rowOff.Number)
		}
		length := rowOff.End - rowOff.Start
		if length <= 0 || length > 128<<20 {
			return state, fmt.Errorf("行 %d 长度超出限制", rowOff.Number)
		}
		row, _, err := rs.readRaw(i)
		if err != nil {
			return state, err
		}
		if plan.canFastRejectRow && save == nil && stream == nil && rs.end != testedBlockEnd {
			testedBlockEnd = rs.end
			blockLast := i
			lastEnd := rowOff.End
			validSpan := true
			for j := i + 1; j < total; j++ {
				ro := idx.RowAt(j)
				if ro.Start < lastEnd || ro.End-ro.Start <= 0 || ro.End-ro.Start > 128<<20 {
					validSpan = false
					break
				}
				if ro.End > rs.end {
					break
				}
				blockLast = j
				lastEnd = ro.End
			}
			if validSpan && blockLast-i >= 8 {
				span := rs.block[rowOff.Start-rs.start : lastEnd-rs.start]
				if !plan.blockMayMatch(span) {
					prevEnd = lastEnd
					i = blockLast
					state.Next, state.Matches, state.Complete = i+1, matches, i+1 == total
					if progress != nil && (i == total-1 || time.Since(lastProgress) > 120*time.Millisecond) {
						progress(i+1, total, matches)
						lastProgress = time.Now()
					}
					continue
				}
			}
		}
		prevEnd = rowOff.End
		if err := plan.scanXLSXRow(file, i, rowOff, row, referenceGroups, &rowHits); err != nil {
			return state, err
		}
		truncated := false
		for _, hit := range rowHits {
			if err := budget.collect(&matches, hit); err != nil {
				return state, err
			}
			if len(matches) >= limit {
				truncated = true
				break
			}
		}
		if truncated {
			state.Matches, state.Complete, state.Truncated = matches, true, true
			if err := saveSearchCheckpoint(state, save, true, stream); err != nil {
				return state, err
			}
			if progress != nil {
				progress(i+1, total, matches)
			}
			return state, nil
		}
		state.Next, state.Matches, state.Complete = i+1, matches, i+1 == total
		if err := saveSearchCheckpoint(state, save, state.Complete, stream); err != nil {
			return state, err
		}
		if progress != nil && (i == total-1 || (i&4095 == 0 && time.Since(lastProgress) > 120*time.Millisecond)) {
			progress(i+1, total, matches)
			lastProgress = time.Now()
		}
	}
	return state, nil
}

type searchMatcher struct {
	mode              string
	query             searchTextQuery
	refSheet          string
	relativeDependent bool
	qualified         *regexp.Regexp
	unqualified       *regexp.Regexp
	currentSheet      string
	targetCol         int
	targetRow         int
}

func newSearchMatcher(sheetName, query, mode string) (searchMatcher, error) {
	m := searchMatcher{mode: mode, query: newSearchTextQuery(query), refSheet: sheetName, currentSheet: sheetName}
	// A translated address can change even a one-letter or a whole-column
	// substring. Only a function token ending in '(' is invariant under fill.
	function, call := strings.CutSuffix(query, "(")
	m.relativeDependent = !call || function == "" || strings.IndexFunc(function, func(c rune) bool {
		return (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && c != '_' && c != '.'
	}) >= 0
	if mode != "reference" {
		return m, nil
	}
	ref := query
	if bang := strings.LastIndex(ref, "!"); bang >= 0 {
		m.refSheet = strings.ReplaceAll(strings.Trim(ref[:bang], "'"), "''", "'")
		ref = ref[bang+1:]
	}
	col, row, err := ParseCellRef(ref)
	m.targetCol, m.targetRow = col, row
	if err != nil {
		return m, errors.New("引用追踪地址无效")
	}
	c := regexp.QuoteMeta(ColumnName(col))
	r := regexp.QuoteMeta(itoa(row))
	m.unqualified = regexp.MustCompile(`(?i)(^|[^A-Z0-9_.!])\$?` + c + `\$?` + r + `([^A-Z0-9_.]|$)`)
	quoted := regexp.QuoteMeta(strings.ReplaceAll(m.refSheet, "'", "''"))
	plain := regexp.QuoteMeta(m.refSheet)
	m.qualified = regexp.MustCompile(`(?i)(?:'` + quoted + `'|` + plain + `)!\$?` + c + `\$?` + r + `([^A-Z0-9_.]|$)`)
	m.relativeDependent = true
	return m, nil
}
func (m searchMatcher) matchFormula(formula string) bool {
	if m.mode != "reference" {
		return m.query.contains(formula)
	}
	formula = stripFormulaStringLiterals(formula)
	if m.qualified.MatchString(formula) {
		return true
	}
	return strings.EqualFold(m.currentSheet, m.refSheet) && m.unqualified.MatchString(formula)
}

func fastTagEnd(b []byte, start int) int {
	quote := byte(0)
	for i := start; i < len(b); i++ {
		c := b[i]
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			continue
		}
		if c == '>' {
			return i
		}
	}
	return -1
}

func (w *Workbook) fastCellValueType(typ []byte, style int, body []byte) (string, bool) {
	if bytes.Equal(typ, fastInlineStrBytes) {
		inline, found := inlineStringValue(body)
		if found {
			return inline, true
		}
		return "", false
	}
	_, raw, ok := fastElementBytes(body, fastVTag, fastVCloseTag)
	if !ok {
		if len(typ) == 1 && typ[0] == 's' {
			return "[共享字符串索引无效]", true
		}
		return "", false
	}
	v := xmlUnescape(raw)
	if len(typ) == 1 {
		switch typ[0] {
		case 's':
			n, e := parseNonNegativeInt(v)
			if e != nil || n >= len(w.Shared) {
				return "[共享字符串索引无效]", true
			}
			return w.Shared[n], true
		case 'b':
			if v == "1" {
				return "TRUE", true
			}
			if v == "0" {
				return "FALSE", true
			}
			return v, true
		case 'n':
			return w.formatNumeric(v, style), true
		}
	} else if len(typ) == 0 {
		return w.formatNumeric(v, style), true
	}
	return v, true
}
func inlineStringValue(body []byte) (string, bool) {
	_, inner, ok := fastElementBytes(body, fastIsTag, fastIsCloseTag)
	if !ok {
		return "", false
	}
	if value, simple := fastSimpleTextContent(bytes.TrimSpace(inner)); simple {
		return value, true
	}
	if value, simple := fastSimpleRichContent(inner); simple {
		return value, true
	}
	// Only direct plain text or the validated flat-run subset bypasses XML.
	// Phonetics, namespaces, nested font metadata and extensions share the
	// reference decoder; descendant <t> is never promoted into the value.
	dec := xml.NewDecoder(io.MultiReader(strings.NewReader("<is>"), bytes.NewReader(inner), strings.NewReader("</is>")))
	start, err := dec.Token()
	if err != nil {
		return "", false
	}
	value, err := readInlineText(dec, start.(xml.StartElement))
	return value, err == nil
}
