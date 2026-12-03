package workbook

import (
	"bytes"
	"excellens/internal/formats"
	"excellens/internal/styles"
)

func (ws *filterWorkerState) evalFastXLSXRow(pos int, header, needSortKeys bool, row []byte) (matched, handled bool, err error) {
	s := ws.s
	if len(row) < 5 || row[0] != '<' || row[1] != 'r' || row[2] != 'o' || row[3] != 'w' ||
		(!isXMLSpace(row[4]) && row[4] != '>' && row[4] != '/') {
		return false, false, nil
	}
	var headerEnd int
	var rowStyle int
	var rowDigits []byte
	var rowSelfClosing bool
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
			headerEnd = j + 1
		}
	}
	if headerEnd == 0 {
		headerEnd = fastTagEnd(row, 0)
		if headerEnd < 0 {
			return false, false, nil
		}
		headerTag := row[:headerEnd+1]
		rowSelfClosing = isSelfClosingTag(headerTag)
		if bytes.IndexByte(headerTag, 's') >= 0 {
			_, rowStyleAttr := parseRowHeaderAttrs(headerTag)
			rowStyle = resolveRowStyle(rowStyleAttr, len(s.w.Styles))
		}
	}

	phase1Filter := &s.allColFilter
	phase1First, phase1Last := s.first, s.last
	if s.lateMaterialize {
		phase1Filter = &s.missingRuleFilter
		phase1First, phase1Last = s.ruleFirst, s.ruleLast
	}
	var phase1Mask0 uint64
	if phase1Filter.count == 1 {
		if phase1Filter.single > 0 && phase1Filter.single < 64 {
			phase1Mask0 = uint64(1) << uint(phase1Filter.single)
		}
	} else {
		phase1Mask0 = phase1Filter.bits[0]
	}

	if !rowSelfClosing && phase1First <= phase1Last {
		p := headerEnd + 1
		sawClose := false
		for p < len(row) {
			if row[p] != '<' {
				rel := bytes.IndexByte(row[p:], '<')
				if rel < 0 {
					break
				}
				p += rel
			}
			if p+1 >= len(row) {
				return false, false, nil
			}
			nextByte := row[p+1]
			if nextByte == '/' {
				if bytes.HasPrefix(row[p:], fastRowCloseTag) {
					sawClose = true
					p += len(fastRowCloseTag)
					if p < len(row) && bytes.IndexByte(row[p:], '<') >= 0 {
						return false, false, nil
					}
					break
				}
				return false, false, nil
			}
			if nextByte != 'c' || p+2 >= len(row) ||
				(!isXMLSpace(row[p+2]) && row[p+2] != '>' && row[p+2] != '/') {
				return false, false, nil
			}
			var cellType, cellStyle []byte
			var col, end int
			var want, selfClosing, fastTag bool
			if p+8 < len(row) && row[p+2] == ' ' && row[p+3] == 'r' && row[p+4] == '=' && row[p+5] == '"' {
				j := p + 6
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
							rowNum := 0
							digStart := j
							for j < len(row) {
								d := row[j]
								if d < '0' || d > '9' {
									break
								}
								rowNum = rowNum*10 + int(d-'0')
								if rowNum > maxExternalRows {
									rowNum = -1
									break
								}
								j++
							}
							if j > digStart && rowNum > 0 && j+1 < len(row) && row[j] == '"' {
								j++
								refValid = true
							}
						}
						if refValid {
							if col < 64 {
								want = (phase1Mask0 & (uint64(1) << uint(col))) != 0
							} else {
								want = col >= phase1First && col <= phase1Last && phase1Filter.contains(col)
							}
							if !want {
								if row[j] == '>' {
									end = j
									fastTag = true
								} else if row[j] == '/' && j+1 < len(row) && row[j+1] == '>' {
									end = j + 1
									selfClosing = true
									fastTag = true
								} else if row[j] == ' ' && j+7 <= len(row) && row[j+1] == 't' && row[j+2] == '=' && row[j+3] == '"' && row[j+4] == 's' && row[j+5] == '"' && row[j+6] == '>' {
									end = j + 6
									fastTag = true
								} else if row[j] == ' ' && j+15 <= len(row) && row[j+1] == 't' && row[j+2] == '=' && row[j+3] == '"' &&
									string(row[j+4:j+13]) == "inlineStr" && row[j+13] == '"' && row[j+14] == '>' {
									end = j + 14
									fastTag = true
								} else if isXMLSpace(row[j]) {
									k := j + 1
									var q byte
									for k < len(row) {
										c := row[k]
										if q != 0 {
											if c == q {
												q = 0
											}
										} else if c == '>' {
											break
										} else if c == '"' || c == '\'' {
											q = c
										}
										k++
									}
									if k >= len(row) {
										return false, false, nil
									}
									end = k
									selfClosing = row[k-1] == '/' || (isXMLSpace(row[k-1]) && isSelfClosingTag(row[p:k+1]))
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
				end = fastTagEnd(row, p)
				if end < 0 {
					return false, false, nil
				}
				tag := row[p : end+1]
				var ref []byte
				ref, cellType, cellStyle = xmlCellAttributes(tag)
				if len(ref) == 0 {
					return false, false, nil
				}
				col = parseStrictCellRefColBytes(ref)
				if col == 0 {
					return false, false, nil
				}
				if col < 64 {
					want = (phase1Mask0 & (uint64(1) << uint(col))) != 0
				} else {
					want = col >= phase1First && col <= phase1Last && phase1Filter.contains(col)
				}
				selfClosing = isSelfClosingTag(tag)
			}
			bodyStart := end + 1
			if selfClosing {
				p = bodyStart
				if !want {
					continue
				}
				slot := s.slotOf(col)
				if slot < 0 || s.views[slot] != nil {
					continue
				}
				cStyle := resolveCellStyle(cellStyle, rowStyle)
				typ := internCellType(cellType)
				c := CellData{Col: col, Type: typ, Style: cStyle}
				if typ == "s" {
					c.Raw = "[共享字符串索引无效]"
					c.Display = c.Raw
					ws.sstIDs[slot] = -2
				}
				ws.cells[slot] = c
				ws.exists[slot] = true
				ws.hasCell[slot] = true
				continue
			}

			// Ultra-fast direct path for <c ...><v>...</v></c>.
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
					p = k + 8
					if !want {
						continue
					}
					slot := s.slotOf(col)
					if slot < 0 || s.views[slot] != nil {
						continue
					}
					cStyle := resolveCellStyle(cellStyle, rowStyle)
					ws.decodeXLSXValueSlot(slot, col, cellType, cStyle, rawBytes)
					continue
				}
			}

			// Sibling ultra-fast direct path for <c ...><is><t>...</t></is></c>.
			if bodyStart+20 <= len(row) && string(row[bodyStart:bodyStart+7]) == "<is><t>" {
				valStart := bodyStart + 7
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
					inner := row[valStart:k]
					p = k + 13
					if !want {
						continue
					}
					slot := s.slotOf(col)
					if slot < 0 || s.views[slot] != nil {
						continue
					}
					cStyle := resolveCellStyle(cellStyle, rowStyle)
					if bytes.Equal(cellType, fastInlineStrBytes) {
						if bytes.IndexByte(inner, '&') < 0 && bytes.IndexByte(inner, '\r') < 0 {
							ws.rawSlices[slot] = inner
							ws.rawIsText[slot] = true
							ws.exists[slot] = true
							ws.hasCell[slot] = false
							continue
						}
						inline := xmlUnescape(inner)
						ws.cells[slot] = CellData{Col: col, Raw: inline, Display: inline, Type: "inlineStr", Style: cStyle}
						ws.exists[slot] = true
						ws.hasCell[slot] = true
						continue
					}
					typ := internCellType(cellType)
					c := CellData{Col: col, Type: typ, Style: cStyle}
					if typ == "s" {
						c.Raw = "[共享字符串索引无效]"
						c.Display = c.Raw
						ws.sstIDs[slot] = -2
					}
					ws.cells[slot] = c
					ws.exists[slot] = true
					ws.hasCell[slot] = true
					continue
				}
			}

			closing := bytes.Index(row[bodyStart:], fastCCloseTag)
			if closing < 0 {
				return false, false, nil
			}
			body := row[bodyStart : bodyStart+closing]
			if hasUnsafeXMLTag(body) {
				return false, false, nil
			}
			p = bodyStart + closing + len(fastCCloseTag)
			if !want {
				continue
			}
			slot := s.slotOf(col)
			if slot < 0 || s.views[slot] != nil {
				continue
			}
			cStyle := resolveCellStyle(cellStyle, rowStyle)
			if bytes.Equal(cellType, fastInlineStrBytes) {
				if len(body) >= len(fastIsTOpen)+len(fastTCloseIsClose) &&
					bytes.HasPrefix(body, fastIsTOpen) && bytes.HasSuffix(body, fastTCloseIsClose) {
					inner := body[len(fastIsTOpen) : len(body)-len(fastTCloseIsClose)]
					if bytes.IndexByte(inner, '<') < 0 && bytes.IndexByte(inner, '&') < 0 && bytes.IndexByte(inner, '\r') < 0 {
						ws.rawSlices[slot] = inner
						ws.rawIsText[slot] = true
						ws.exists[slot] = true
						ws.hasCell[slot] = false
						continue
					}
				}
				inline, ok := inlineStringValue(body)
				if !ok {
					return false, false, nil
				}
				ws.cells[slot] = CellData{Col: col, Raw: inline, Display: inline, Type: "inlineStr", Style: cStyle}
				ws.exists[slot] = true
				ws.hasCell[slot] = true
				continue
			}
			_, rawBytes, hasVal := fastElementBytes(body, fastVTag, fastVCloseTag)
			if hasVal {
				ws.decodeXLSXValueSlot(slot, col, cellType, cStyle, rawBytes)
			} else {
				typ := internCellType(cellType)
				c := CellData{Col: col, Type: typ, Style: cStyle}
				if typ == "s" {
					c.Raw = "[共享字符串索引无效]"
					c.Display = c.Raw
					ws.sstIDs[slot] = -2
				}
				ws.cells[slot] = c
				ws.exists[slot] = true
				ws.hasCell[slot] = true
			}
		}
		if !sawClose {
			return false, false, nil
		}
	} else if rowSelfClosing {
		if headerEnd+1 < len(row) && bytes.IndexByte(row[headerEnd+1:], '<') >= 0 {
			return false, false, nil
		}
	}

	ws.recordCellBuilders(pos)
	if header {
		return false, true, nil
	}

	// Evaluate all filter rules (O(1) SST bitset, O(1) chunkDict cache, zero-alloc bytes, or cell).
	for _, rule := range s.prepared {
		slot := rule.slot
		if view := s.views[slot]; view != nil {
			if !ws.hasCell[slot] {
				ws.cells[slot], ws.exists[slot] = cacheCell(view, pos)
				ws.hasCell[slot] = true
			}
			if !matchCompiledFilter(ws.cells[slot], ws.exists[slot], rule) {
				return false, true, nil
			}
			continue
		}
		if sm := ws.slotMatch[slot]; sm != 0 {
			if sm == 1 {
				return false, true, nil
			}
			continue
		}
		if sstID := ws.sstIDs[slot]; sstID >= 0 {
			if rule.sharedAlwaysFalse {
				return false, true, nil
			}
			if rule.sharedMatch != nil {
				if !rule.sharedMatch[sstID] {
					return false, true, nil
				}
				continue
			}
		} else if sstID == -2 && rule.sharedMatch != nil {
			if !rule.invalidSSTMatch {
				return false, true, nil
			}
			continue
		}
		if ws.exists[slot] && !ws.hasCell[slot] {
			if !matchCompiledFilterBytes(ws.rawSlices[slot], ws.rawIsText[slot], true, rule) {
				return false, true, nil
			}
			continue
		}
		if !matchCompiledFilter(ws.cells[slot], ws.exists[slot], rule) {
			return false, true, nil
		}
	}

	// Phase 2: decode uncached sort-only columns ONLY on matched rows from the
	// already-in-buffer row bytes.
	if needSortKeys {
		if s.lateMaterialize && s.hasMissingSortOnly {
			decodedRow, err := s.w.fastDecodeXMLRowWithOptions(ws.file, s.idx, pos, s.sortOnlyFirst, s.sortOnlyLast, nil, RowReadOptions{
				FormatValue: s.sortOnlyNeedsFormat,
				OmitRef:     true,
				colFilter:   &s.missingSortOnlyFilter,
				cellScratch: &ws.decoded,
			}, row)
			if err != nil {
				return false, true, err
			}
			for _, cell := range decodedRow.Cells {
				if slot := s.slotOf(cell.Col); slot >= 0 && s.views[slot] == nil {
					ws.cells[slot] = cell
					ws.exists[slot] = true
					ws.hasCell[slot] = true
				}
			}
			clear(ws.decoded[:min(len(decodedRow.Cells), cap(ws.decoded))])
		}
		for _, slot := range s.sortSlots {
			if view := s.views[slot]; view != nil {
				if !ws.hasCell[slot] {
					ws.cells[slot], ws.exists[slot] = cacheCell(view, pos)
					ws.hasCell[slot] = true
				}
			} else if ws.exists[slot] && !ws.hasCell[slot] {
				val := string(ws.rawSlices[slot])
				typ := "n"
				if ws.rawIsText[slot] {
					typ = "inlineStr"
				}
				ws.cells[slot] = CellData{Col: s.columns[slot], Raw: val, Display: val, Type: typ}
				ws.hasCell[slot] = true
			}
		}
	}
	return true, true, nil
}

func (ws *filterWorkerState) decodeXLSXValueSlot(slot, col int, cellType []byte, cStyle int, rawBytes []byte) {
	s := ws.s
	if len(cellType) == 1 {
		switch cellType[0] {
		case 's':
			id, ok := parseNonNegativeIntBytes(rawBytes)
			if !ok {
				if n, err := parseNonNegativeInt(xmlUnescape(rawBytes)); err == nil {
					id, ok = n, true
				}
			}
			if ok && id < len(s.w.Shared) {
				str := s.w.Shared[id]
				ws.cells[slot] = CellData{Col: col, Raw: str, Display: str, Type: "s", Style: cStyle}
				ws.exists[slot] = true
				ws.hasCell[slot] = true
				ws.sstIDs[slot] = id
			} else {
				ws.cells[slot] = CellData{Col: col, Raw: "[共享字符串索引无效]", Display: "[共享字符串索引无效]", Type: "s", Style: cStyle}
				ws.exists[slot] = true
				ws.hasCell[slot] = true
				ws.sstIDs[slot] = -2
			}
			return
		case 'b':
			var val string
			if len(rawBytes) == 1 && rawBytes[0] == '1' {
				val = "TRUE"
			} else if len(rawBytes) == 1 && rawBytes[0] == '0' {
				val = "FALSE"
			} else {
				v := xmlUnescape(rawBytes)
				switch v {
				case "1":
					val = "TRUE"
				case "0":
					val = "FALSE"
				default:
					val = v
				}
			}
			ws.cells[slot] = CellData{Col: col, Raw: val, Display: val, Type: "b", Style: cStyle}
			ws.exists[slot] = true
			ws.hasCell[slot] = true
			return
		case 'n':
			ws.decodeXLSXNumericSlot(slot, col, "n", cStyle, rawBytes)
			return
		}
	} else if len(cellType) == 0 {
		ws.decodeXLSXNumericSlot(slot, col, "", cStyle, rawBytes)
		return
	}
	raw := xmlUnescape(rawBytes)
	ws.cells[slot] = CellData{Col: col, Raw: raw, Display: raw, Type: internCellType(cellType), Style: cStyle}
	ws.exists[slot] = true
	ws.hasCell[slot] = true
}

func (ws *filterWorkerState) decodeXLSXNumericSlot(slot, col int, typ string, cStyle int, rawBytes []byte) {
	s := ws.s
	isGeneral := s.styleTable.IsGeneralStyle(cStyle)
	if isGeneral &&
		!isDecimalZeroBytes(rawBytes) &&
		bytes.IndexByte(rawBytes, '&') < 0 && bytes.IndexByte(rawBytes, '\r') < 0 {
		ws.rawSlices[slot] = rawBytes
		ws.rawIsText[slot] = false
		ws.exists[slot] = true
		ws.hasCell[slot] = false
		return
	}
	raw := xmlUnescape(rawBytes)
	display := raw
	if s.slotNeedsFormat[slot] {
		if !isGeneral || styles.IsDecimalZero(raw) {
			display = s.styleTable.FormatNumeric(raw, cStyle, s.w.Date1904)
		}
	}
	ws.cells[slot] = CellData{Col: col, Raw: raw, Display: display, Type: typ, Style: cStyle}
	ws.exists[slot] = true
	ws.hasCell[slot] = true
}
