package workbook

// SearchSheet scans the extracted OOXML worksheet as a sequential byte stream.
// Unlike the general-purpose row reader it does not allocate a full XML decoder
// per row or materialize every cell. It is a search-only scanner: cell details
// are decoded when a hit is found, and regular XML decoding remains available
// for rendering, which makes unusual format features safer to maintain.

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"runtime"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"excellens/internal/excelformula"
	"excellens/internal/formats"
	"excellens/internal/searchresults"
	"excellens/internal/searchtext"
)

var (
	parallelSearchMinRows = 32768
	fastBangTag           = []byte("<!")
	fastColonFTag         = []byte(":f")
	fastTCloseIsClose     = []byte("</t></is>")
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
		state, err = runParallelSearchChunks(
			ctx, idx.XMLPath, total, state.Next, limit, state, save, progress, stream, budget,
			120*time.Millisecond,
			func(workCtx context.Context, wf *os.File, startPos, endPos int, addRow searchBatchRow) searchChunkResult {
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
				rowHits := searchRowHits{maxBytes: formats.SearchBatchBytes}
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
					if length > formats.SearchBatchBytes {
						return searchChunkResult{err: errSerialSearchRow, errPos: i}
					}
					if length <= 0 || length > 128<<20 {
						res.err = fmt.Errorf("行 %d 长度超出限制", rowOff.Number)
						res.errPos = i
						return res
					}
					row, _, err := rs.readRawOffset(rowOff)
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
					if rowHits.overflow {
						return searchChunkResult{err: errSerialSearchRow, errPos: i}
					}
					if len(rowHits.hits) > 0 && !addRow(i, rowHits.hits, rowHits.size) {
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
	rowHits := serialRowHits(stream, limit)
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
		row, _, err := rs.readRawOffset(rowOff)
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
		for _, hit := range rowHits.hits {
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
		if rowHits.overflow {
			return state, searchresults.ErrQuickLimit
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
	query             searchtext.Query
	refSheet          string
	refSheetKey       string
	sameSheet         bool
	relativeDependent bool
	cellPattern       *regexp.Regexp
	currentSheet      string
	targetCol         int
	targetRow         int
}

func newSearchMatcher(sheetName, query, mode string) (searchMatcher, error) {
	lowerQuery := query
	if mode == "reference" {
		lowerQuery = strings.ToLower(query)
	}
	m := searchMatcher{mode: mode, query: searchtext.CompileLower(lowerQuery), refSheet: sheetName, currentSheet: sheetName}
	// A translated address can change even a one-letter or a whole-column
	// substring. Only a function token ending in '(' is invariant under fill.
	function, call := strings.CutSuffix(lowerQuery, "(")
	m.relativeDependent = !call || function == "" || strings.IndexFunc(function, func(c rune) bool {
		return (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && c != '_' && c != '.'
	}) >= 0
	if mode != "reference" {
		return m, nil
	}
	ref := query
	if bang := strings.LastIndex(ref, "!"); bang >= 0 {
		rawSheet := ref[:bang]
		if len(rawSheet) >= 2 && rawSheet[0] == '\'' && rawSheet[len(rawSheet)-1] == '\'' {
			rawSheet = strings.ReplaceAll(rawSheet[1:len(rawSheet)-1], "''", "'")
		} else if strings.ContainsAny(rawSheet, "'!") {
			return m, errors.New("引用追踪地址无效")
		}
		if rawSheet == "" || strings.ContainsAny(rawSheet, "[]:") {
			return m, errors.New("引用追踪地址无效")
		}
		m.refSheet = rawSheet
		ref = ref[bang+1:]
	}
	col, row, err := ParseCellRef(ref)
	m.targetCol, m.targetRow = col, row
	if err != nil {
		return m, errors.New("引用追踪地址无效")
	}
	c := regexp.QuoteMeta(ColumnName(col))
	r := regexp.QuoteMeta(itoa(row))
	m.cellPattern = regexp.MustCompile(`(?i)\$?` + c + `\$?` + r + `([^A-Z0-9_.]|$)`)
	m.refSheetKey = excelformula.FoldString(m.refSheet)
	m.sameSheet = excelformula.FoldString(m.currentSheet) == m.refSheetKey
	m.relativeDependent = true
	return m, nil
}

func isUnquotedSheetRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '.'
}

func parseFormulaSheetBeforeBang(formula string, bangPos int) (sheet string, ok bool) {
	if bangPos <= 0 {
		return "", false
	}
	if formula[bangPos-1] == '\'' {
		i := bangPos - 2
		for i >= 0 {
			if formula[i] == '\'' {
				if i > 0 && formula[i-1] == '\'' {
					i -= 2
					continue
				}
				inner := strings.ReplaceAll(formula[i+1:bangPos-1], "''", "'")
				if inner == "" || strings.ContainsAny(inner, "[]:") {
					return "", false
				}
				if i > 0 && (formula[i-1] == ':' || formula[i-1] == ']') {
					return "", false
				}
				return inner, true
			}
			i--
		}
		return "", false
	}
	pos := bangPos
	for pos > 0 {
		r, size := utf8.DecodeLastRuneInString(formula[:pos])
		if !isUnquotedSheetRune(r) {
			break
		}
		pos -= size
	}
	if pos == bangPos {
		return "", false
	}
	if pos > 0 {
		prev, _ := utf8.DecodeLastRuneInString(formula[:pos])
		if prev == ']' || prev == ':' || prev == '\'' {
			return "", false
		}
	}
	return formula[pos:bangPos], true
}

func (m searchMatcher) matchFormula(formula string) bool {
	if m.mode != "reference" {
		return m.query.Contains(formula)
	}
	formula = stripFormulaStringLiterals(formula)
	locs := m.cellPattern.FindAllStringIndex(formula, -1)
	for _, loc := range locs {
		start := loc[0]
		if start > 0 && formula[start-1] == '!' {
			if qual, ok := parseFormulaSheetBeforeBang(formula, start-1); ok && excelformula.FoldString(qual) == m.refSheetKey {
				return true
			}
			continue
		}
		if !m.sameSheet {
			continue
		}
		if start > 0 {
			prev, _ := utf8.DecodeLastRuneInString(formula[:start])
			if isUnquotedSheetRune(prev) || prev == '\'' || prev == ']' {
				continue
			}
		}
		return true
	}
	return false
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
