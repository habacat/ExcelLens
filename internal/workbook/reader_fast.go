package workbook

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"excellens/internal/formats"
)

// fastReadRowAt reads one XML row using the byte offsets already validated by
// the worksheet index. It only decodes cells in the requested column range.
//
// This is the hot path for virtual scrolling. It is deliberately separate from
// the strict encoding/xml reader, which remains the compatibility fallback and
// the reference implementation in tests. Nothing is written to the source.
func (w *Workbook) fastReadRowAt(f *os.File, idx *SheetIndex, rowIndex, firstCol, lastCol int, reuse *[]byte) (RowData, error) {
	return w.fastReadRowWithOptions(f, idx, rowIndex, firstCol, lastCol, nil, true, true, reuse)
}

// fastReadRowWithOptions shares the same byte scanner used for viewport reads.
// A sparse selected-column set prevents decoding unrelated cells during large
// multi-key sort/filter passes. The strict parser is the fallback for unusual
// OOXML constructs, preserving source fidelity over speed.
func (w *Workbook) fastReadRowWithOptions(f *os.File, idx *SheetIndex, rowIndex, firstCol, lastCol int, selected map[int]struct{}, formatValue, includeFormula bool, reuse *[]byte) (RowData, error) {
	if isExternalRows(idx.XMLPath) {
		return w.readExternalRow(f, idx, rowIndex, firstCol, lastCol, selected, RowReadOptions{FormatValue: formatValue, IncludeFormula: includeFormula}, reuse)
	}
	if rowIndex < 0 || rowIndex >= idx.RowCount() {
		return RowData{}, errors.New("row index out of range")
	}
	entry := idx.RowAt(rowIndex)
	length := entry.End - entry.Start
	if length <= 0 || length > idx.XMLSize || length > 128<<20 {
		return RowData{}, fmt.Errorf("invalid row length %d for row %d", length, entry.Number)
	}
	if int64(cap(*reuse)) < length {
		*reuse = make([]byte, length)
	}
	row := (*reuse)[:int(length)]
	if _, err := f.ReadAt(row, entry.Start); err != nil {
		// Indexed ranges must be entirely readable. Never silently truncate.
		if err == io.EOF {
			return RowData{}, io.ErrUnexpectedEOF
		}
		return RowData{}, err
	}
	return w.fastDecodeXMLRow(f, idx, rowIndex, firstCol, lastCol, selected, formatValue, includeFormula, row)
}

func (w *Workbook) fastDecodeXMLRow(f *os.File, idx *SheetIndex, rowIndex, firstCol, lastCol int, selected map[int]struct{}, formatValue, includeFormula bool, row []byte) (RowData, error) {
	return w.fastDecodeXMLRowWithOptions(f, idx, rowIndex, firstCol, lastCol, selected, RowReadOptions{FormatValue: formatValue, IncludeFormula: includeFormula}, row)
}

func (w *Workbook) fastDecodeXMLRowWithOptions(f *os.File, idx *SheetIndex, rowIndex, firstCol, lastCol int, selected map[int]struct{}, options RowReadOptions, row []byte) (RowData, error) {
	options = prepareRichRead(options)
	remaining := 0
	if options.richBudget != nil {
		remaining = options.richBudget.remaining
	}
	entry := idx.RowAt(rowIndex)
	fallback := func() (RowData, error) {
		if options.richBudget != nil {
			options.richBudget.remaining = remaining
		}
		return w.readRowFromFileWithOptions(f, idx, rowIndex, firstCol, lastCol, selected, options)
	}
	var headerEnd int
	var rowDigits []byte
	var rowSelfClosing bool
	rowNum := entry.Number
	style := 0
	if len(row) >= 11 && string(row[:8]) == `<row r="` {
		j := 8
		rn := 0
		for j < len(row) {
			d := row[j]
			if d < '0' || d > '9' {
				break
			}
			rn = rn*10 + int(d-'0')
			if rn > maxExternalRows {
				rn = -1
				break
			}
			j++
		}
		if j > 8 && rn > 0 && j+1 < len(row) && row[j] == '"' && row[j+1] == '>' {
			rowDigits = row[8:j]
			rowNum = rn
			headerEnd = j + 1
		}
	}
	if headerEnd == 0 {
		var headerAt int
		if len(row) >= 5 && row[0] == '<' && row[1] == 'r' && row[2] == 'o' && row[3] == 'w' &&
			(isXMLSpace(row[4]) || row[4] == '>' || row[4] == '/') {
			headerAt = 0
		} else {
			headerAt = bytes.Index(row, fastRowOpenTag)
			if headerAt < 0 || headerAt+4 >= len(row) || !isXMLSpace(row[headerAt+4]) && row[headerAt+4] != '>' && row[headerAt+4] != '/' {
				return fallback()
			}
			if headerAt > 0 && bytes.IndexByte(row[:headerAt], '<') >= 0 {
				return fallback()
			}
		}
		headerEnd = fastTagEnd(row, headerAt)
		if headerEnd < 0 {
			return fallback()
		}
		header := row[headerAt : headerEnd+1]
		rowSelfClosing = isSelfClosingTag(header)
		if options.FormatValue || !options.OmitRef || rowNum <= 0 || (len(w.Styles) > 0 && hasRowStyleAttr(header)) {
			rAttr, sAttr := parseRowHeaderAttrs(header)
			if n := parsePositiveIntBytes(rAttr); n > 0 {
				rowNum = n
			}
			if len(sAttr) > 0 {
				if n, ok := parseNonNegativeIntBytes(sAttr); ok && n < len(w.Styles) {
					style = n
				}
			}
		}
	}
	colFilter := options.colFilter
	var colMask0 uint64
	useMask0 := false
	if colFilter != nil {
		useMask0 = true
		lo := max(1, firstCol)
		hi := min(63, lastCol)
		if lo <= hi {
			if colFilter.count == 1 {
				if colFilter.single >= lo && colFilter.single <= hi {
					colMask0 = uint64(1) << uint(colFilter.single)
				}
			} else {
				rangeMask := ((uint64(1) << uint(hi-lo+1)) - 1) << uint(lo)
				colMask0 = colFilter.bits[0] & rangeMask
			}
		}
	} else if selected == nil {
		useMask0 = true
		lo := max(1, firstCol)
		hi := min(63, lastCol)
		if lo <= hi {
			colMask0 = ((uint64(1) << uint(hi-lo+1)) - 1) << uint(lo)
		}
	}
	// Project before sizing. Wide views used to grow every dense 37–80
	// cell row, yet reserved 36 cells even for a sparse one. Count only on
	// short or wide rows, and never rescan a large text payload for a hint.
	width := max(0, lastCol-firstCol+1)
	if colFilter != nil {
		width = min(width, colFilter.count)
	} else if selected != nil {
		width = min(width, len(selected))
	}
	capacity := min(width, 36)
	if rowSelfClosing {
		capacity = 0
	} else if options.cellScratch == nil && width >= 12 && len(row) <= 64<<10 && (width > 36 || len(row) < width*16) {
		capacity = min(width, 80, bytes.Count(row, []byte("<c")))
	}
	result := RowData{Number: rowNum, Style: style, Cells: options.cells(capacity)}
	if rowSelfClosing {
		if headerEnd+1 < len(row) && bytes.IndexByte(row[headerEnd+1:], '<') >= 0 {
			return fallback()
		}
		return result, nil
	}

	position := headerEnd + 1
	sawRowClose := false
	for position < len(row) {
		if row[position] != '<' {
			rel := bytes.IndexByte(row[position:], '<')
			if rel < 0 {
				break
			}
			position += rel
		}
		if position+1 >= len(row) {
			return fallback()
		}
		nextByte := row[position+1]
		if nextByte == '/' {
			if bytes.HasPrefix(row[position:], fastRowCloseTag) {
				sawRowClose = true
				position += len(fastRowCloseTag)
				if position < len(row) && bytes.IndexByte(row[position:], '<') >= 0 {
					return fallback()
				}
				break
			}
			return fallback()
		}
		if nextByte != 'c' || position+2 >= len(row) ||
			(!isXMLSpace(row[position+2]) && row[position+2] != '>' && row[position+2] != '/') {
			// Comments, CDATA, PIs, AlternateContent, extLst, or prefixed tags
			// at <row> child level go through the strict XML decoder.
			return fallback()
		}
		var ref, cellType, cellStyle []byte
		var col, end int
		var want, selfClosing, fastTag bool
		if position+8 < len(row) && row[position+2] == ' ' && row[position+3] == 'r' && row[position+4] == '=' && row[position+5] == '"' {
			j := position + 6
			c0 := row[j]
			if c0 >= 'A' && c0 <= 'Z' {
				col = int(c0 - 'A' + 1)
				j++
				if j < len(row) && row[j] >= 'A' && row[j] <= 'Z' {
					col = col*26 + int(row[j]-'A'+1)
					j++
					if j < len(row) && row[j] >= 'A' && row[j] <= 'Z' {
						col = col*26 + int(row[j]-'A'+1)
						j++
					}
				}
				if col <= formats.ExcelColumns {
					refValid := false
					if rdLen := len(rowDigits); rdLen > 0 && j+rdLen+1 < len(row) && row[j+rdLen] == '"' {
						eq := true
						for d := 0; d < rdLen; d++ {
							if row[j+d] != rowDigits[d] {
								eq = false
								break
							}
						}
						if eq {
							j += rdLen + 1
							refValid = true
						}
					}
					if !refValid {
						rowNumVal := 0
						digStart := j
						for j < len(row) {
							d := row[j]
							if d < '0' || d > '9' {
								break
							}
							rowNumVal = rowNumVal*10 + int(d-'0')
							if rowNumVal > maxExternalRows {
								rowNumVal = -1
								break
							}
							j++
						}
						if j > digStart && rowNumVal > 0 && j+1 < len(row) && row[j] == '"' {
							j++
							refValid = true
						}
					}
					if refValid {
						ref = row[position+6 : j-1]
						if useMask0 && col < 64 {
							want = (colMask0 & (uint64(1) << uint(col))) != 0
						} else {
							want = col >= firstCol && col <= lastCol
							if want {
								if colFilter != nil {
									want = colFilter.contains(col)
								} else if selected != nil {
									want = containsColumn(selected, col)
								}
							}
						}
						if !want {
							if row[j] == '>' {
								end = j
								fastTag = true
							} else if row[j] == '/' && j+1 < len(row) && row[j+1] == '>' {
								end = j + 1
								selfClosing = true
								fastTag = true
							} else if isXMLSpace(row[j]) {
								end = fastTagEnd(row, j)
								if end < 0 {
									return fallback()
								}
								selfClosing = isSelfClosingTag(row[position : end+1])
								fastTag = true
							}
						} else {
							switch row[j] {
							case '>':
								end = j
								fastTag = true
							case '/':
								if j+1 < len(row) && row[j+1] == '>' {
									end = j + 1
									selfClosing = true
									fastTag = true
								}
							case ' ':
								if j+7 <= len(row) && row[j+1] == 't' && row[j+2] == '=' && row[j+3] == '"' && row[j+4] == 's' && row[j+5] == '"' && row[j+6] == '>' {
									end = j + 6
									cellType = fastSTypeBytes
									fastTag = true
								} else if j+15 <= len(row) && row[j+1] == 't' && row[j+2] == '=' && row[j+3] == '"' &&
									string(row[j+4:j+13]) == "inlineStr" && row[j+13] == '"' && row[j+14] == '>' {
									end = j + 14
									cellType = fastInlineStrBytes
									fastTag = true
								} else if j+5 < len(row) && row[j+1] == 's' && row[j+2] == '=' && row[j+3] == '"' {
									sStart := j + 4
									k := sStart
									for k < len(row) && row[k] >= '0' && row[k] <= '9' {
										k++
									}
									if k < len(row) && row[k] == '"' {
										cellStyle = row[sStart:k]
										k++
										if k < len(row) {
											switch row[k] {
											case '>':
												end = k
												fastTag = true
											case ' ':
												if k+7 <= len(row) && row[k+1] == 't' && row[k+2] == '=' && row[k+3] == '"' && row[k+4] == 's' && row[k+5] == '"' && row[k+6] == '>' {
													end = k + 6
													cellType = fastSTypeBytes
													fastTag = true
												} else if k+15 <= len(row) && row[k+1] == 't' && row[k+2] == '=' && row[k+3] == '"' &&
													string(row[k+4:k+13]) == "inlineStr" && row[k+13] == '"' && row[k+14] == '>' {
													end = k + 14
													cellType = fastInlineStrBytes
													fastTag = true
												}
											}
										}
									}
								}
							}
						}
					}
				}
			}
		}
		if !fastTag {
			end, ref, cellType, cellStyle = readCellStart(row, position)
			if end < 0 {
				return fallback()
			}
			tag := row[position : end+1]

			if len(ref) == 0 {
				// The strict reader infers sequential coordinates; skipping such a
				// cell would silently lose data (even if it is not selected).
				return fallback()
			}
			var validRef bool
			col, validRef = parseCellRefColBytes(ref)
			if !validRef {
				return fallback()
			}
			if useMask0 && col < 64 {
				want = (colMask0 & (uint64(1) << uint(col))) != 0
			} else {
				want = col >= firstCol && col <= lastCol
				if want {
					if colFilter != nil {
						want = colFilter.contains(col)
					} else if selected != nil {
						want = containsColumn(selected, col)
					}
				}
			}
			selfClosing = isSelfClosingTag(tag)
		}
		bodyStart := end + 1
		if selfClosing {
			position = bodyStart
			if !want {
				continue
			}
			cStyle, ok := parseFastCellStyle(cellStyle, style)
			if !ok {
				return fallback()
			}
			typ := internCellType(cellType)
			var refStr string
			if !options.OmitRef {
				refStr = options.copyRef(ref)
			}
			c := CellData{
				Ref:   refStr,
				Col:   col,
				Type:  typ,
				Style: cStyle,
			}
			if typ == "s" {
				c.Raw = "[共享字符串索引无效]"
				c.Display = c.Raw
			}
			result.Cells = append(result.Cells, c)
			continue
		}

		// Ultra-fast direct path for <c ...><v>...</v></c> (covers ~95% of OOXML cells).
		if (!want || !bytes.Equal(cellType, fastInlineStrBytes)) && bodyStart+11 <= len(row) && row[bodyStart] == '<' && row[bodyStart+1] == 'v' && row[bodyStart+2] == '>' {
			valStart := bodyStart + 3
			k := valStart
			lim := min(len(row), valStart+32)
			for k < lim && row[k] != '<' {
				k++
			}
			if k == lim && k < len(row) {
				if rel := bytes.IndexByte(row[k:], '<'); rel >= 0 {
					k += rel
				} else {
					k = len(row)
				}
			}
			if k+8 <= len(row) && string(row[k:k+8]) == "</v></c>" {
				rawBytes := row[valStart:k]
				position = k + 8
				if !want {
					continue
				}
				cStyle, ok := parseFastCellStyle(cellStyle, style)
				if !ok {
					return fallback()
				}
				typ := internCellType(cellType)
				var refStr string
				if !options.OmitRef {
					refStr = options.copyRef(ref)
				}
				cell := w.resolveFastValueCell(refStr, col, typ, cStyle, rawBytes, options)
				result.Cells = append(result.Cells, cell)
				continue
			}
		}

		// Ultra-fast direct path for <c ... t="inlineStr"><is><t>...</t></is></c>
		// (and <is><t xml:space="preserve">...</t></is></c>).
		if (!want || bytes.Equal(cellType, fastInlineStrBytes)) && bodyStart+20 <= len(row) &&
			row[bodyStart] == '<' && row[bodyStart+1] == 'i' && row[bodyStart+2] == 's' &&
			row[bodyStart+3] == '>' && row[bodyStart+4] == '<' && row[bodyStart+5] == 't' {
			valStart := -1
			if row[bodyStart+6] == '>' {
				valStart = bodyStart + len(fastIsTOpen)
			} else if bodyStart+len(fastIsTPreserveOpen)+len(fastTCloseIsCloseCClose) <= len(row) &&
				bytes.Equal(row[bodyStart:bodyStart+len(fastIsTPreserveOpen)], fastIsTPreserveOpen) {
				valStart = bodyStart + len(fastIsTPreserveOpen)
			}
			if valStart > 0 {
				k := valStart
				lim := min(len(row), valStart+32)
				for k < lim && row[k] != '<' {
					k++
				}
				if k == lim && k < len(row) {
					if rel := bytes.IndexByte(row[k:], '<'); rel >= 0 {
						k += rel
					} else {
						k = len(row)
					}
				}
				if k+13 <= len(row) && string(row[k:k+13]) == "</t></is></c>" {
					rawBytes := row[valStart:k]
					position = k + 13
					if !want {
						continue
					}
					cStyle, ok := parseFastCellStyle(cellStyle, style)
					if !ok {
						return fallback()
					}
					var refStr string
					if !options.OmitRef {
						refStr = options.copyRef(ref)
					}
					var inline string
					if bytes.IndexByte(rawBytes, '&') < 0 && bytes.IndexByte(rawBytes, '\r') < 0 {
						inline = options.copyText(rawBytes)
					} else {
						inline = xmlUnescape(rawBytes)
					}
					result.Cells = append(result.Cells, CellData{
						Ref:     refStr,
						Col:     col,
						Raw:     inline,
						Display: inline,
						Type:    "inlineStr",
						Style:   cStyle,
					})
					continue
				}
			}
		}

		closing := bytes.Index(row[bodyStart:], fastCCloseTag)
		if closing < 0 {
			return fallback()
		}
		body := row[bodyStart : bodyStart+closing]
		if hasUnsafeXMLTag(body) {
			return fallback()
		}
		position = bodyStart + closing + len(fastCCloseTag)
		if !want {
			continue
		}

		cStyle, ok := parseFastCellStyle(cellStyle, style)
		if !ok {
			return fallback()
		}
		typ := internCellType(cellType)
		var refStr string
		if !options.OmitRef {
			refStr = options.copyRef(ref)
		}

		if typ == "inlineStr" && bytes.HasPrefix(body, fastIsTag) && bytes.HasSuffix(body, fastIsCloseTag) {
			inline, rich, ok := w.readInlineCell(body, options)
			if !ok {
				return fallback()
			}
			result.Cells = append(result.Cells, CellData{
				Ref:      refStr,
				Col:      col,
				Raw:      inline,
				Display:  inline,
				Type:     "inlineStr",
				Style:    cStyle,
				RichText: rich,
			})
			continue
		}

		// General cell body (formulas, inlineStr with extra tags, whitespace, etc.).
		var rawBytes []byte
		hasValue := false
		if typ != "inlineStr" {
			_, rawBytes, hasValue = fastElementBytes(body, fastVTag, fastVCloseTag)
		}
		hasFormula := false
		sharedFormula := false
		formula := ""
		if bytes.Contains(body, fastFTag) {
			if ftag, fbody, ok := fastElementBytes(body, fastFTag, fastFCloseTag); ok {
				if bytes.IndexByte(ftag, '&') >= 0 {
					return fallback()
				}
				hasFormula = true
				fType, _, fSI := parseFormulaAttrs(ftag)
				sharedFormula = bytes.Equal(fType, fastSharedVal)
				if options.IncludeFormula {
					fText := strings.TrimSpace(xmlUnescape(fbody))
					if fText != "" {
						formula = "=" + fText
					} else if sharedFormula {
						si := string(fSI)
						if anchor, ok := idx.SharedAnchors[si]; ok {
							cellRef := refStr
							if cellRef == "" {
								cellRef = string(ref)
							}
							formula = "=" + translateSharedFormula(anchor.Formula, anchor.Ref, cellRef)
						} else {
							formula = fmt.Sprintf("[共享公式组 si=%s：未找到主公式]", si)
						}
					}
				}
			}
		}

		var cell CellData
		if typ == "inlineStr" {
			inline, rich, ok := w.readInlineCell(body, options)
			if !ok {
				return fallback()
			}
			cell = CellData{
				Ref:           refStr,
				Col:           col,
				Raw:           inline,
				Display:       inline,
				Formula:       formula,
				HasFormula:    hasFormula,
				Type:          "inlineStr",
				Style:         cStyle,
				CacheMissing:  hasFormula && !hasValue,
				SharedFormula: sharedFormula,
				RichText:      rich,
			}
		} else {
			if hasValue {
				cell = w.resolveFastValueCell(refStr, col, typ, cStyle, rawBytes, options)
			} else {
				cell = CellData{
					Ref:   refStr,
					Col:   col,
					Type:  typ,
					Style: cStyle,
				}
				if typ == "s" {
					cell.Raw = "[共享字符串索引无效]"
					cell.Display = cell.Raw
				}
			}
			cell.Formula = formula
			cell.HasFormula = hasFormula
			cell.CacheMissing = hasFormula && !hasValue
			cell.SharedFormula = sharedFormula
		}
		result.Cells = append(result.Cells, cell)
	}
	if !sawRowClose {
		return fallback()
	}
	return result, nil
}

func (w *Workbook) resolveFastValueCell(ref string, col int, typ string, style int, rawBytes []byte, options RowReadOptions) CellData {
	switch typ {
	case "", "n":
		var raw string
		if bytes.IndexByte(rawBytes, '&') < 0 && bytes.IndexByte(rawBytes, '\r') < 0 {
			raw = options.numericText(rawBytes)
		} else {
			raw = xmlUnescape(rawBytes)
		}
		display := raw
		color := ""
		if options.FormatValue {
			color = w.numericTextColor(raw, style)
			display = w.formatNumeric(raw, style)
		}
		return CellData{
			Ref:        ref,
			Col:        col,
			Raw:        raw,
			Display:    display,
			Type:       typ,
			Style:      style,
			ValueColor: color,
		}
	case "s":
		id, ok := parseNonNegativeIntBytes(rawBytes)
		if !ok {
			if n, err := parseNonNegativeInt(xmlUnescape(rawBytes)); err == nil {
				id, ok = n, true
			}
		}
		var raw string
		var rich *RichText
		if ok && id < len(w.Shared) {
			raw = w.Shared[id]
			if options.RichText && w.richShared != nil {
				var err error
				rich, err = w.richShared.lookupWithBudget(id, raw, options.richBudget)
				if err != nil {
					rich = &RichText{Notice: "富文本样式不可用，原文保留：" + err.Error()}
				}
			}
		} else {
			raw = "[共享字符串索引无效]"
		}
		return CellData{
			Ref:      ref,
			Col:      col,
			Raw:      raw,
			Display:  raw,
			Type:     "s",
			Style:    style,
			RichText: rich,
		}
	case "b":
		var raw string
		if len(rawBytes) == 1 && rawBytes[0] == '1' {
			raw = "TRUE"
		} else if len(rawBytes) == 1 && rawBytes[0] == '0' {
			raw = "FALSE"
		} else {
			v := xmlUnescape(rawBytes)
			switch v {
			case "1":
				raw = "TRUE"
			case "0":
				raw = "FALSE"
			default:
				raw = v
			}
		}
		return CellData{
			Ref:     ref,
			Col:     col,
			Raw:     raw,
			Display: raw,
			Type:    "b",
			Style:   style,
		}
	default:
		var raw string
		if bytes.IndexByte(rawBytes, '&') < 0 && bytes.IndexByte(rawBytes, '\r') < 0 {
			raw = options.copyText(rawBytes)
		} else {
			raw = xmlUnescape(rawBytes)
		}
		return CellData{
			Ref:     ref,
			Col:     col,
			Raw:     raw,
			Display: raw,
			Type:    typ,
			Style:   style,
		}
	}
}

func admitInlineRich(rich *RichText, budget *richReadBudget) *RichText {
	// Keep parity with resolveCellWithPresentation's byte-budget check.
	encoded, err := json.Marshal(rich)
	if err != nil || !budget.admit(len(encoded)) {
		return richReadLimitNotice()
	}
	return rich
}

func (w *Workbook) readInlineCell(body []byte, options RowReadOptions) (string, *RichText, bool) {
	if !options.RichText || !(bytes.Contains(body, fastRTag) || bytes.Contains(body, fastColonRTag)) {
		value, ok := inlineStringValue(body)
		return value, nil, ok
	}
	text, rich, err := w.inlineStringStyled(body, options.richBudget)
	if err != nil {
		return "", nil, false
	}
	if rich != nil {
		rich = admitInlineRich(rich, options.richBudget)
	}
	return text, rich, true
}

func (w *Workbook) inlineStringStyled(body []byte, budget *richReadBudget) (string, *RichText, error) {
	if bytes.HasPrefix(body, []byte("<is>")) && bytes.HasSuffix(body, fastIsCloseTag) {
		if text, rich, ok := w.flatRichText(body[len("<is>"):len(body)-len(fastIsCloseTag)], budget); ok {
			return text, rich, nil
		}
	}
	d := xml.NewDecoder(bytes.NewReader(body))
	for {
		token, err := d.Token()
		if err == io.EOF {
			return "", nil, nil
		}
		if err != nil {
			return "", nil, err
		}
		if start, ok := token.(xml.StartElement); ok && start.Name.Local == "is" {
			return w.readRichTextStyled(d, start)
		}
	}
}
