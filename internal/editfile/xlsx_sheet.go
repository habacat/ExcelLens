package editfile

import (
	"bytes"
	"cmp"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"excellens/internal/editdoc"
	"excellens/internal/formats"
	"excellens/internal/workbook"
)

var (
	errEarlyStop       = errors.New("early stop")
	xmlSpacePreserveGT = []byte(` xml:space="preserve">`)
)

var sheetElements = map[string][]string{
	"":                {"worksheet"},
	"worksheet":       {"sheetPr", "dimension", "sheetViews", "sheetFormatPr", "cols", "sheetData", "dataValidations", "printOptions", "pageMargins", "pageSetup", "headerFooter"},
	"sheetPr":         {"tabColor", "outlinePr", "pageSetUpPr"},
	"sheetViews":      {"sheetView"},
	"sheetView":       {"pane", "selection"},
	"cols":            {"col"},
	"sheetData":       {"row"},
	"row":             {"c"},
	"c":               {"f", "v", "is"},
	"is":              {"t"},
	"dataValidations": {"dataValidation"},
	"dataValidation":  {"formula1", "formula2"},
	"headerFooter":    {"oddHeader", "oddFooter", "evenHeader", "evenFooter", "firstHeader", "firstFooter"},
}

type sheetCell struct {
	array                                    *ArrayOwner
	protected                                bool
	rules                                    []validatedRule
	value                                    editdoc.Value
	cache                                    *editdoc.Value
	style, kind                              string
	openTag                                  []byte
	from, tagEnd, to                         int
	cacheFrom, cacheTo                       int
	readOnly                                 string
	formula                                  sourceFormulaTag
	formulaFrom, bodyFrom, bodyTo, formulaTo int
}

type cellTarget struct {
	address  editdoc.Address
	original sheetCell
}

type rowTarget struct {
	row      int
	cells    []cellTarget
	next     int
	insert   bool
	from, to int
	closeTag string
	style    string
}

type sheetTargets struct {
	rows                         []rowTarget
	next                         int
	active                       *rowTarget
	dimension                    cellRect
	dimensionStart, dimensionEnd int
	dimensionTag                 []byte
	emptyDataStart               int
	emptyDataClose               string
	spanBlocks                   map[int][]xmlPatch
	changedGroups                map[int]bool
	formulaEdit                  bool
}

func newSheetTargets(shape XLSXSheet, cells []editdoc.Address) (*sheetTargets, error) {
	ordered := slices.Clone(cells)
	slices.SortFunc(ordered, func(a, b editdoc.Address) int {
		if a.Row != b.Row {
			return cmp.Compare(a.Row, b.Row)
		}
		return cmp.Compare(a.Col, b.Col)
	})
	targets := &sheetTargets{spanBlocks: map[int][]xmlPatch{}}
	for i, a := range ordered {
		if a.Sheet != shape.Name || a.Row < 1 || a.Row > formats.ExcelRows || a.Col < 1 || a.Col > formats.ExcelColumns || i > 0 && a == ordered[i-1] {
			return nil, ErrTarget
		}
		if len(targets.rows) == 0 || targets.rows[len(targets.rows)-1].row != a.Row {
			targets.rows = append(targets.rows, rowTarget{row: a.Row})
		}
		targets.spanBlocks[(a.Row-1)/16] = nil
		r := &targets.rows[len(targets.rows)-1]
		r.cells = append(r.cells, cellTarget{address: a})
	}
	return targets, nil
}

func (t *sheetTargets) startRow(row, from int, style string) {
	if t == nil {
		return
	}
	for t.next < len(t.rows) && t.rows[t.next].row < row {
		r := &t.rows[t.next]
		r.insert, r.from, r.to = true, from, from
		for i := range r.cells {
			r.cells[i].original.value.Kind = "missing"
		}
		t.next++
	}
	if t.next < len(t.rows) && t.rows[t.next].row == row {
		t.active = &t.rows[t.next]
		t.active.style = style
		t.next++
	}
}

func (t *sheetTargets) isTargetRow(row int) bool {
	if t == nil || t.next >= len(t.rows) {
		return false
	}
	for i := t.next; i < len(t.rows) && t.rows[i].row <= row; i++ {
		if t.rows[i].row == row {
			return true
		}
	}
	return false
}

func inheritedStyle(row, col string) string {
	if row != "" {
		return row
	}
	if col != "" {
		return col
	}
	return "0"
}

func (p *xlsxPackage) validStyle(style string) bool {
	if style == "" || style == "0" {
		return true
	}
	_, ok := positiveInt(style, min(p.styles-1, formats.EditXLSXStyleIndex))
	return ok
}

func (t *sheetTargets) wants(col int) bool {
	if t == nil || t.active == nil {
		return false
	}
	_, ok := slices.BinarySearchFunc(t.active.cells, col, func(c cellTarget, v int) int { return cmp.Compare(c.address.Col, v) })
	return ok
}

func (t *sheetTargets) cell(col int, cell sheetCell) {
	if t == nil || t.active == nil {
		return
	}
	r := t.active
	for r.next < len(r.cells) && r.cells[r.next].address.Col < col {
		r.cells[r.next].original = sheetCell{value: editdoc.Value{Kind: "missing"}, from: cell.from, to: cell.from}
		r.next++
	}
	if r.next < len(r.cells) && r.cells[r.next].address.Col == col {
		r.cells[r.next].original = cell
		r.next++
	}
}

func (t *sheetTargets) endRowTag(openTag []byte, tagEnd, end int) {
	if t == nil || t.active == nil {
		return
	}
	r := t.active
	t.cell(formats.ExcelColumns+1, sheetCell{from: end})
	if tagEnd == end && bytes.HasSuffix(openTag, []byte("/>")) {
		// Expand a source self-closing row without replacing its attributes.
		r.from, r.to, r.closeTag = end-2, end, closingTag(openTag)
	}
	t.active = nil
}

func closingTag(open []byte) string {
	name := strings.FieldsFunc(string(open[1:len(open)-2]), func(c rune) bool { return c == ' ' || c == '\t' || c == '\r' || c == '\n' })[0]
	return "</" + name + ">"
}

func (p *xlsxPackage) scanSheet(ctx context.Context, data []byte, shape XLSXSheet, targets *sheetTargets, rules *xlsxRuleScan, visitFormula func(row, col int, cell sheetCell) error, structure *worksheetStructure) (XLSXSheet, error) {
	sbr := newSheetBufReaderFromBytes(ctx, data)
	return p.scanSheetStream(ctx, sbr, data, shape, targets, rules, visitFormula, structure, 0)
}

func (p *xlsxPackage) scanSheetReader(ctx context.Context, src io.Reader, limit, expected int64, shape XLSXSheet, targets *sheetTargets, rules *xlsxRuleScan, visitFormula func(row, col int, cell sheetCell) error, structure *worksheetStructure, fastSkipUntil int) (XLSXSheet, error) {
	sbr, release := newSheetBufReader(ctx, src, limit, expected)
	defer release()
	return p.scanSheetStream(ctx, sbr, nil, shape, targets, rules, visitFormula, structure, fastSkipUntil)
}

func (p *xlsxPackage) scanSheetPart(ctx context.Context, shape XLSXSheet, targets *sheetTargets, rules *xlsxRuleScan, visitFormula func(row, col int, cell sheetCell) error, structure *worksheetStructure, fastSkipUntil int) (XLSXSheet, error) {
	if raw, ok := p.revisedParts[shape.Part]; ok {
		if len(raw) > formats.EditXLSXPartBytes {
			return XLSXSheet{}, ErrCalcCapacity
		}
		if err := ctx.Err(); err != nil {
			return XLSXSheet{}, err
		}
		sbr := newSheetBufReaderFromBytes(ctx, raw)
		return p.scanSheetStream(ctx, sbr, raw, shape, targets, rules, visitFormula, structure, fastSkipUntil)
	}
	f := p.files[shape.Part]
	if f == nil {
		return XLSXSheet{}, ErrXLSX
	}
	limit := int64(formats.EditXLSXPartBytes)
	if p.layout.Native {
		limit = formats.EditOfficePartBytes
	} else if f.UncompressedSize64 > formats.EditXLSXPartBytes {
		return XLSXSheet{}, fmt.Errorf("%w：%s 超过单个内存部件的大小上限", ErrXLSX, shape.Part)
	}
	r, err := f.Open()
	if err != nil {
		return XLSXSheet{}, err
	}
	defer r.Close()
	return p.scanSheetReader(ctx, r, limit, int64(f.UncompressedSize64), shape, targets, rules, visitFormula, structure, fastSkipUntil)
}

func (p *xlsxPackage) scanSheetStream(ctx context.Context, sbr *sheetBufReader, data []byte, shape XLSXSheet, targets *sheetTargets, rules *xlsxRuleScan, visitFormula func(row, col int, cell sheetCell) error, structure *worksheetStructure, fastSkipUntil int) (XLSXSheet, error) {
	if rules == nil {
		rules = &xlsxRuleScan{}
	}
	rules.sheet = shape.Name
	seen := map[string]bool{}
	var declaredFirstRow, declaredFirstCol, declaredLastRow, declaredLastCol int
	var row, col, rowStart, rowTagEnd, sheetDataStart int
	var rowOpenTag, sheetDataOpenTag []byte
	var rowStyle string
	columnStyles := map[int]string{}
	var cell sheetCell
	var stored, inline, text, formula bool
	var cm, vm string
	var formulaTag sourceFormulaTag
	var raw, expression strings.Builder
	summary := XLSXSheet{Name: shape.Name, Part: shape.Part, ReadOnly: shape.ReadOnly}
	if structure == nil {
		structure = &worksheetStructure{}
	}
	cachedTail, hasCachedTail := p.layout.checkedTails[shape.Name]
	useCachedTail := fastSkipUntil > 0 && hasCachedTail && cachedTail.validTail && !p.layout.Native

	tagSlice := func(e xmlEvent) []byte {
		if len(e.rawTag) > 0 {
			return e.rawTag
		}
		if data != nil && e.from >= 0 && e.to <= len(data) && e.from <= e.to {
			return data[e.from:e.to]
		}
		return nil
	}

	finishCell := func(rawBytes, exprBytes []byte) error {
		isTarget := targets.wants(col)
		needValue := isTarget || structure.visitCell != nil || (structure.visitArrayResult != nil && structure.arrayThrough[col] >= row)
		if formula {
			if structure.arrayThrough[col] >= row {
				return fmt.Errorf("%w：数组结果中含独立公式", ErrXLSX)
			}
			body := ""
			if len(exprBytes) > 0 {
				body = strings.TrimSpace(string(exprBytes))
			}
			if err := p.checkSourceFormula(ctx, structure, formulaTag, body, shape.Name, row, col); err != nil {
				return fmt.Errorf("%w：%s%d %w", ErrXLSX, workbook.ColumnName(col), row, err)
			}
			cell.value = editdoc.Value{Kind: "formula"}
			if body != "" {
				cell.value.Raw = "=" + body
			}
			if formulaTag.kind == "shared" {
				group, known := structure.groups[formulaTag.group]
				if p.layout.Native && !known && isTarget {
					return fmt.Errorf("%w：共享公式从格缺少有效锚点", ErrXLSX)
				}
				cell.readOnly = group.readOnly
				if body == "" && (isTarget || structure.visitCell != nil) && cell.readOnly == "" {
					var err error
					cell.value.Raw, err = group.formula.Shift(row-group.area.firstRow, col-group.area.firstCol)
					if err != nil {
						return err
					}
				}
			}
			var hasCache bool
			if !needValue && visitFormula == nil {
				var err error
				hasCache, err = validateFormulaCacheBytes(cell.kind, rawBytes, stored, p.shared)
				if err != nil {
					return err
				}
			} else {
				cache, err := readFormulaCacheBytes(cell.kind, rawBytes, stored, p.shared)
				if err != nil {
					return err
				}
				if vm != "" && cache != nil {
					cache.Raw = p.rich.code(vm)
				}
				cell.cache = cache
				hasCache = cache != nil
			}
			summary.Formulas++
			if formulaTag.kind == "array" {
				summary.Arrays++
			}
			if hasCache {
				summary.Cached++
				if cell.kind == "s" {
					summary.SharedCached++
				}
			}
			if visitFormula != nil {
				if err := visitFormula(row, col, cell); err != nil {
					return err
				}
			}
		} else {
			if cm != "" {
				return fmt.Errorf("%w：动态数组元数据需绑定公式", ErrXLSX)
			}
			if !needValue {
				if cell.kind != "str" || structure.arrayThrough[col] < row {
					if !validateCellValueBytes(cell.kind, rawBytes, stored, inline, p.shared) {
						return fmt.Errorf("%w：单元格原值或类型无法确认", ErrXLSX)
					}
				}
			} else {
				var v editdoc.Value
				var err error
				if cell.kind == "str" && structure.arrayThrough[col] >= row {
					v = editdoc.Value{Kind: "blank"}
					if stored {
						v = editdoc.Value{Kind: "text", Raw: string(rawBytes)}
					}
				} else {
					v, err = xlsxOriginalValueBytes(cell.kind, rawBytes, stored, inline, p.shared)
				}
				if err != nil {
					return err
				}
				if vm != "" {
					v.Raw = p.rich.code(vm)
				}
				cell.value = v
				if structure.visitArrayResult != nil && structure.arrayThrough[col] >= row && v.Kind != "blank" {
					if err := structure.visitArrayResult(row, col, cell); err != nil {
						return err
					}
				}
			}
		}
		if needValue || visitFormula != nil {
			// CT_Cell gives an allocated cell without @s style 0. The
			// row and column defaults apply when a new cell is created.
			cell.value.Style = inheritedStyle(cell.style, "")
		}
		if structure.visitCell != nil {
			if err := structure.visitCell(row, col, cell); err != nil {
				return err
			}
		}
		if summary.FirstRow == 0 {
			summary.FirstRow = row
		}
		if summary.FirstCol == 0 || col < summary.FirstCol {
			summary.FirstCol = col
		}
		summary.Rows, summary.Cols = row, max(summary.Cols, col)
		if targets != nil && targets.active != nil {
			targets.cell(col, cell)
		}
		return nil
	}

	onSheetData := func(sbr *sheetBufReader, ns *nsTracker, closeSheetData []byte) ([]byte, int, error) {
		var rowNameBuf, cNameBuf, childNameBuf, tNameBuf [32]byte
		var attrBuf [16]parsedAttr
		var rawBuf, exprBuf, cTagScratch []byte
		var frames [4]openTagFrame
		rowsSeen := 0

		syncTextAndFallback := func(depth int, copyRaw, copyExpr bool) ([]byte, int, error) {
			if copyRaw && len(rawBuf) > 0 {
				raw.Write(rawBuf)
			}
			if copyExpr && len(exprBuf) > 0 {
				expression.Write(exprBuf)
			}
			return buildFallbackReplay(frames[:depth]), depth, nil
		}

		tryFastSkip := func() (bool, error) {
			if fastSkipUntil <= 0 || targets == nil || targets.active != nil || targets.next < len(targets.rows) || row < fastSkipUntil {
				return false, nil
			}
			if useCachedTail {
				return false, errEarlyStop
			}
			return sbr.skipToCloseSheetData(closeSheetData)
		}

		for {
			if skipped, err := tryFastSkip(); err != nil {
				return nil, 0, err
			} else if skipped {
				return nil, 0, nil
			}
			// Atomic turbo path for consecutive ordinary unprefixed rows in sbr.buf.
			// On any target row, span block, formula, rich inlineStr, comment, exotic attr,
			// invalid syntax, or buffer tail, leaves sbr.r at the start of that <row>
			// and drops cleanly into the general loop below.
			if ns.hasMainDef && len(ns.defaultStack) == 0 && structure.hidden == nil && structure.visitCell == nil && visitFormula == nil && len(structure.arrayThrough) == 0 {
				buf := sbr.buf
				pos := sbr.r
				end := sbr.w
				maxStyle := min(p.styles-1, formats.EditXLSXStyleIndex)
				sharedLen := len(p.shared)
				nextTargetRow := formats.ExcelRows + 1
				if targets != nil && targets.next < len(targets.rows) {
					nextTargetRow = targets.rows[targets.next].row
				}
				for end-pos >= 64 {
					if buf[pos] != '<' || buf[pos+1] != 'r' || buf[pos+2] != 'o' || buf[pos+3] != 'w' || buf[pos+4] != ' ' {
						break
					}
					pRow := pos + 5
					rowNum := 0
					var rowNumBytes []byte
					var rSeen uint8 // 1=r, 2=spans, 4=s
					rowOK := true
					rowClosed := false
					for pRow < end {
						b := buf[pRow]
						if b == '>' {
							pRow++
							rowClosed = true
							break
						}
						if b == '/' {
							rowOK = false
							break
						}
						if b == 'r' && pRow+3 < end && buf[pRow+1] == '=' && buf[pRow+2] == '"' {
							if rSeen&1 != 0 {
								rowOK = false
								break
							}
							rSeen |= 1
							q := pRow + 3
							if q >= end || buf[q] < '1' || buf[q] > '9' {
								rowOK = false
								break
							}
							rowNumStart := q
							n := 0
							for q < end && buf[q] >= '0' && buf[q] <= '9' {
								n = n*10 + int(buf[q]-'0')
								if n > formats.ExcelRows {
									rowOK = false
									break
								}
								q++
							}
							if !rowOK || q >= end || buf[q] != '"' {
								rowOK = false
								break
							}
							rowNum = n
							rowNumBytes = buf[rowNumStart:q]
							pRow = q + 1
						} else if b == 's' && pRow+8 < end && buf[pRow+1] == 'p' && buf[pRow+2] == 'a' && buf[pRow+3] == 'n' && buf[pRow+4] == 's' && buf[pRow+5] == '=' && buf[pRow+6] == '"' {
							if rSeen&2 != 0 {
								rowOK = false
								break
							}
							rSeen |= 2
							q := pRow + 7
							for q < end {
								c := buf[q]
								if c == '"' {
									break
								}
								if c < 0x20 || c == '<' || c == '&' || c >= 0x80 {
									rowOK = false
									break
								}
								q++
							}
							if !rowOK || q >= end {
								rowOK = false
								break
							}
							pRow = q + 1
						} else if b == 's' && pRow+3 < end && buf[pRow+1] == '=' && buf[pRow+2] == '"' {
							if rSeen&4 != 0 {
								rowOK = false
								break
							}
							rSeen |= 4
							q := pRow + 3
							if q >= end {
								rowOK = false
								break
							}
							if buf[q] == '0' {
								q++
								if q >= end || buf[q] != '"' {
									rowOK = false
									break
								}
							} else if buf[q] >= '1' && buf[q] <= '9' {
								sv := 0
								for q < end && buf[q] >= '0' && buf[q] <= '9' {
									sv = sv*10 + int(buf[q]-'0')
									if sv > maxStyle {
										rowOK = false
										break
									}
									q++
								}
								if !rowOK || q >= end || buf[q] != '"' {
									rowOK = false
									break
								}
							} else {
								rowOK = false
								break
							}
							pRow = q + 1
						} else {
							rowOK = false
							break
						}
						if pRow < end && buf[pRow] == ' ' {
							pRow++
							if pRow < end && isXMLSpace(buf[pRow]) {
								rowOK = false
								break
							}
						} else if pRow < end && buf[pRow] != '>' {
							rowOK = false
							break
						}
					}
					if !rowClosed || !rowOK || rSeen&1 == 0 || rowNum <= row || rowNum >= nextTargetRow {
						break
					}
					if targets != nil && rSeen&2 != 0 {
						if _, needSpan := targets.spanBlocks[(rowNum-1)/16]; needSpan {
							break
						}
					}
					p := pRow
					rowCol := 0
					rowFirstCol := 0
					rowDone := false
					for end-p >= 8 {
						if buf[p] == '<' && buf[p+1] == '/' {
							if buf[p+2] == 'r' && buf[p+3] == 'o' && buf[p+4] == 'w' && buf[p+5] == '>' {
								p += 6
								rowDone = true
							}
							break
						}
						if buf[p] != '<' || buf[p+1] != 'c' || buf[p+2] != ' ' {
							break
						}
						p += 3
						cCol := 0
						var cKind byte
						var cSeen uint8 // 1=r, 2=s, 4=t
						cSelfClose := false
						cOK := true
						cClosed := false
						for p < end {
							b := buf[p]
							if b == '>' {
								p++
								cClosed = true
								break
							}
							if b == '/' {
								if p+1 < end && buf[p+1] == '>' {
									cSelfClose = true
									cClosed = true
									p += 2
									break
								}
								cOK = false
								break
							}
							if p+3 >= end || buf[p+1] != '=' || buf[p+2] != '"' {
								cOK = false
								break
							}
							q := p + 3
							switch b {
							case 'r':
								if cSeen&1 != 0 {
									cOK = false
									break
								}
								cSeen |= 1
								colAcc := 0
								letters := 0
								for q < end && letters < 3 {
									ch := buf[q]
									if ch < 'A' || ch > 'Z' {
										break
									}
									colAcc = colAcc*26 + int(ch-'A'+1)
									letters++
									q++
								}
								rnLen := len(rowNumBytes)
								if letters == 0 || colAcc > formats.ExcelColumns || colAcc <= rowCol ||
									q+rnLen >= end || !bytes.Equal(buf[q:q+rnLen], rowNumBytes) || buf[q+rnLen] != '"' {
									cOK = false
									break
								}
								cCol = colAcc
								p = q + rnLen + 1
							case 's':
								if cSeen&2 != 0 {
									cOK = false
									break
								}
								cSeen |= 2
								if buf[q] == '0' {
									q++
									if q >= end || buf[q] != '"' {
										cOK = false
										break
									}
								} else if buf[q] >= '1' && buf[q] <= '9' {
									sv := 0
									for q < end && buf[q] >= '0' && buf[q] <= '9' {
										sv = sv*10 + int(buf[q]-'0')
										if sv > maxStyle {
											cOK = false
											break
										}
										q++
									}
									if !cOK || q >= end || buf[q] != '"' {
										cOK = false
										break
									}
								} else {
									cOK = false
									break
								}
								p = q + 1
							case 't':
								if cSeen&4 != 0 {
									cOK = false
									break
								}
								cSeen |= 4
								if q+1 < end && buf[q+1] == '"' {
									k := buf[q]
									if k != 's' && k != 'n' && k != 'b' {
										cOK = false
										break
									}
									cKind = k
									p = q + 2
								} else if q+9 < end &&
									buf[q] == 'i' && buf[q+1] == 'n' && buf[q+2] == 'l' && buf[q+3] == 'i' && buf[q+4] == 'n' &&
									buf[q+5] == 'e' && buf[q+6] == 'S' && buf[q+7] == 't' && buf[q+8] == 'r' && buf[q+9] == '"' {
									cKind = 'i'
									p = q + 10
								} else {
									cOK = false
									break
								}
							default:
								cOK = false
							}
							if !cOK {
								break
							}
							if p < end && buf[p] == ' ' {
								p++
								if p < end && isXMLSpace(buf[p]) {
									cOK = false
									break
								}
							} else if p < end && buf[p] != '>' && buf[p] != '/' {
								cOK = false
								break
							}
						}
						if !cClosed || !cOK || cSeen&1 == 0 {
							break
						}
						if cSelfClose {
							if cKind != 0 && cKind != 'n' && cKind != 'i' {
								break
							}
						} else if cKind == 'i' {
							if p+20 > end ||
								buf[p] != '<' || buf[p+1] != 'i' || buf[p+2] != 's' || buf[p+3] != '>' ||
								buf[p+4] != '<' || buf[p+5] != 't' {
								break
							}
							q := p + 6
							if buf[q] == '>' {
								q++
							} else if q+len(xmlSpacePreserveGT) <= end && bytes.Equal(buf[q:q+len(xmlSpacePreserveGT)], xmlSpacePreserveGT) {
								q += len(xmlSpacePreserveGT)
							} else {
								break
							}
							tStart := q
							firstNonASCII := -1
							for q < end {
								ch := buf[q]
								if ch == '<' {
									break
								}
								if ch < 0x20 {
									if ch != '\t' && ch != '\n' {
										cOK = false
										break
									}
								} else if ch == '&' {
									cOK = false
									break
								} else if ch == '>' {
									if q-tStart >= 2 && buf[q-1] == ']' && buf[q-2] == ']' {
										cOK = false
										break
									}
								} else if ch >= 0x80 && firstNonASCII < 0 {
									firstNonASCII = q
								}
								q++
							}
							if !cOK || q+13 > end {
								break
							}
							if firstNonASCII >= 0 {
								for u := firstNonASCII; u < q; {
									if buf[u] < 0x80 {
										u++
										continue
									}
									r, sz := utf8.DecodeRune(buf[u:q])
									if (r == utf8.RuneError && sz == 1) || !validXMLCharRune(r) {
										cOK = false
										break
									}
									u += sz
								}
								if !cOK {
									break
								}
							}
							if buf[q] != '<' || buf[q+1] != '/' || buf[q+2] != 't' || buf[q+3] != '>' ||
								buf[q+4] != '<' || buf[q+5] != '/' || buf[q+6] != 'i' || buf[q+7] != 's' || buf[q+8] != '>' ||
								buf[q+9] != '<' || buf[q+10] != '/' || buf[q+11] != 'c' || buf[q+12] != '>' {
								break
							}
							p = q + 13
						} else {
							if p+11 > end || buf[p] != '<' || buf[p+1] != 'v' || buf[p+2] != '>' {
								break
							}
							q := p + 3
							switch cKind {
							case 0, 'n':
								vStart := q
								if q < end && buf[q] != '<' {
									if buf[q] == '+' || buf[q] == '-' {
										q++
									}
									intDigits := 0
									for q < end && buf[q] >= '0' && buf[q] <= '9' {
										q++
										intDigits++
									}
									fracDigits := 0
									if q < end && buf[q] == '.' {
										q++
										for q < end && buf[q] >= '0' && buf[q] <= '9' {
											q++
											fracDigits++
										}
									}
									if intDigits == 0 && fracDigits == 0 {
										cOK = false
									} else if q < end && (buf[q] == 'e' || buf[q] == 'E') {
										q++
										if q < end && (buf[q] == '+' || buf[q] == '-') {
											q++
										}
										expDigits := 0
										for q < end && buf[q] >= '0' && buf[q] <= '9' {
											q++
											expDigits++
										}
										if expDigits == 0 {
											cOK = false
										}
									}
									if q-vStart > 128 || q >= end || buf[q] != '<' {
										cOK = false
									}
								}
							case 's':
								if q >= end {
									cOK = false
								} else if buf[q] == '0' {
									q++
									if sharedLen <= 0 || q >= end || buf[q] != '<' {
										cOK = false
									}
								} else if buf[q] >= '1' && buf[q] <= '9' {
									idx := 0
									for q < end && buf[q] >= '0' && buf[q] <= '9' {
										idx = idx*10 + int(buf[q]-'0')
										if idx >= sharedLen {
											cOK = false
											break
										}
										q++
									}
									if q >= end || buf[q] != '<' {
										cOK = false
									}
								} else {
									cOK = false
								}
							case 'b':
								if q+1 >= end || (buf[q] != '0' && buf[q] != '1') || buf[q+1] != '<' {
									cOK = false
								} else {
									q++
								}
							}
							if !cOK || q+8 > end || buf[q] != '<' || buf[q+1] != '/' || buf[q+2] != 'v' || buf[q+3] != '>' ||
								buf[q+4] != '<' || buf[q+5] != '/' || buf[q+6] != 'c' || buf[q+7] != '>' {
								break
							}
							p = q + 8
						}
						rowCol = cCol
						if rowFirstCol == 0 {
							rowFirstCol = cCol
						}
					}
					if !rowDone {
						break
					}
					row = rowNum
					col = rowCol
					if rowCol > 0 {
						if summary.FirstRow == 0 {
							summary.FirstRow = rowNum
						}
						if summary.FirstCol == 0 || rowFirstCol < summary.FirstCol {
							summary.FirstCol = rowFirstCol
						}
						summary.Rows = rowNum
						if rowCol > summary.Cols {
							summary.Cols = rowCol
						}
					}
					pos = p
					if fastSkipUntil > 0 && row >= fastSkipUntil && targets != nil && targets.next == len(targets.rows) {
						break
					}
					rowsSeen++
					if rowsSeen&4095 == 0 {
						if err := ctx.Err(); err != nil {
							sbr.r = pos
							return nil, 0, err
						}
					}
				}
				sbr.r = pos
			}
			fb, err := sbr.skipWSAndComments()
			if err != nil {
				return nil, 0, err
			}
			if fb {
				return syncTextAndFallback(0, false, false)
			}
			rTag, rFrom, rTo, ok, err := sbr.readTagSlice()
			if err != nil {
				return nil, 0, err
			}
			if !ok {
				return syncTextAndFallback(0, false, false)
			}
			if len(rTag) >= 2 && rTag[1] == '/' {
				if matchFastEndTag(rTag, closeSheetData) {
					sbr.r -= len(rTag)
					return nil, 0, nil
				}
				sbr.r -= len(rTag)
				return syncTextAndFallback(0, false, false)
			}
			rRawName, rLocal, rSelfClose, rHasXMLNS, rAttrs, rFB := parseFastOpenTag(rTag, ns, &attrBuf)
			if rFB || string(rLocal) != "row" {
				sbr.r -= len(rTag)
				return syncTextAndFallback(0, false, false)
			}
			rowsSeen++
			if rowsSeen&4095 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, 0, err
				}
			}
			rAttr, _ := attrBytes(rAttrs, "r")
			number, numOK := parseCanonicalPositiveIntBytes(rAttr, formats.ExcelRows)
			if !numOK || number <= row {
				return nil, 0, fmt.Errorf("%w：行坐标不明确", ErrXLSX)
			}
			row, col, rowStart, rowTagEnd = number, 0, rFrom, rTo
			if structure.hidden != nil {
				if hAttr, _ := attrBytes(rAttrs, "hidden"); isTrueBytes(hAttr) {
					structure.hidden[row] = true
				}
			}
			rowStyle = ""
			cfAttr, _ := attrBytes(rAttrs, "customFormat")
			sAttr, _ := attrBytes(rAttrs, "s")
			if !p.validStyleBytes(sAttr) || (len(cfAttr) > 0 && !ruleBoolBytes(cfAttr)) {
				return nil, 0, fmt.Errorf("%w：行样式无效", ErrXLSX)
			}
			if targets != nil {
				if isTrueBytes(cfAttr) && targets.isTargetRow(row) {
					rowStyle = inheritedStyle(internStyleBytes(sAttr), "")
				}
				targets.startRow(row, rFrom, rowStyle)
				if spansAttr, _ := attrBytes(rAttrs, "spans"); len(spansAttr) > 0 {
					block := (row - 1) / 16
					if _, needed := targets.spanBlocks[block]; needed {
						ps, err := removeXMLAttributesTag(rTag, rFrom, "spans")
						if err != nil {
							return nil, 0, err
						}
						targets.spanBlocks[block] = append(targets.spanBlocks[block], ps...)
					}
				}
			}
			if rSelfClose {
				if targets != nil && targets.active != nil {
					targets.endRowTag(rTag, rowTagEnd, rowTagEnd)
				}
				continue
			}
			rowOpenTag = nil
			rowName := append(rowNameBuf[:0], rRawName...)
			frames[0] = openTagFrame{name: rowName, hasMainXMLNS: rHasXMLNS}
			if rHasXMLNS {
				ns.defaultStack = append(ns.defaultStack, true)
			}
			popRowNS := func() {
				if rHasXMLNS {
					ns.defaultStack = ns.defaultStack[:len(ns.defaultStack)-1]
				}
			}

			// If fastSkip triggers right after entering a row past maxTargetRow,
			// targets.startRow already finalized all remaining missing target rows!
			if skipped, err := tryFastSkip(); err != nil {
				return nil, 0, err
			} else if skipped {
				popRowNS()
				return nil, 0, nil
			}

			// Cell loop inside <row>
			for {
				fb, err := sbr.skipWSAndComments()
				if err != nil {
					return nil, 0, err
				}
				if fb {
					return syncTextAndFallback(1, false, false)
				}
				cTag, cFrom, cTo, ok, err := sbr.readTagSlice()
				if err != nil {
					return nil, 0, err
				}
				if !ok {
					return syncTextAndFallback(1, false, false)
				}
				if len(cTag) >= 2 && cTag[1] == '/' {
					if matchFastEndTag(cTag, rowName) {
						if targets != nil && targets.active != nil {
							targets.endRowTag(nil, rowTagEnd, cFrom)
						}
						popRowNS()
						break
					}
					sbr.r -= len(cTag)
					return syncTextAndFallback(1, false, false)
				}
				cRawName, cLocal, cSelfClose, cHasXMLNS, cAttrs, cFB := parseFastOpenTag(cTag, ns, &attrBuf)
				if cFB || string(cLocal) != "c" {
					sbr.r -= len(cTag)
					return syncTextAndFallback(1, false, false)
				}
				var refBytes, styleBytes, kindBytes, cmBytes, vmBytes []byte
				var hasCM, hasVM bool
				for i := range cAttrs {
					a := cAttrs[i]
					if a.isNS {
						continue
					}
					if a.space != "" {
						return nil, 0, ErrXLSX
					}
					switch string(a.local) {
					case "r":
						refBytes = a.val
					case "s":
						styleBytes = a.val
					case "t":
						kindBytes = a.val
					case "cm":
						cmBytes = a.val
						hasCM = true
					case "vm":
						vmBytes = a.val
						hasVM = true
					default:
						return nil, 0, ErrXLSX
					}
				}
				cm, vm = "", ""
				if hasVM {
					vm = string(vmBytes)
					if p.rich == nil || p.rich.code(vm) == "" || string(kindBytes) != "e" {
						return nil, 0, fmt.Errorf("%w：单元格值元数据 %s", ErrXLSX, vm)
					}
				}
				if hasCM {
					cm = string(cmBytes)
					if cm != "1" || !p.dynamic || !p.layout.Structured {
						return nil, 0, fmt.Errorf("%w：单元格元数据", ErrXLSX)
					}
				}
				c, r, refOK := parseCanonicalCellRefBytes(refBytes)
				if !refOK || r != row || c <= col {
					return nil, 0, fmt.Errorf("%w：单元格坐标不明确", ErrXLSX)
				}
				col = c
				if !p.validStyleBytes(styleBytes) {
					return nil, 0, fmt.Errorf("%w：%s 样式不存在", ErrXLSX, string(refBytes))
				}
				kindStr := internCellKindBytes(kindBytes)
				isTarget := targets.wants(col)
				styleStr := ""
				if len(styleBytes) > 0 && (isTarget || structure.visitCell != nil || visitFormula != nil || structure.visitArrayResult != nil) {
					styleStr = internStyleBytes(styleBytes)
				}
				var openTag []byte
				if isTarget {
					openTag = bytes.Clone(cTag)
				} else if visitFormula != nil && kindStr != "" {
					cTagScratch = append(cTagScratch[:0], cTag...)
					openTag = cTagScratch
				}
				cell = sheetCell{style: styleStr, kind: kindStr, openTag: openTag, from: cFrom, tagEnd: cTo}
				rawBuf = rawBuf[:0]
				exprBuf = exprBuf[:0]
				raw.Reset()
				expression.Reset()
				stored, inline, text, formula = false, false, false, false

				if cSelfClose {
					cell.to = cTo
					if err := finishCell(nil, nil); err != nil {
						return nil, 0, err
					}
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
						return syncTextAndFallback(2, true, true)
					}
					chTag, chFrom, chTo, ok, err := sbr.readTagSlice()
					if err != nil {
						return nil, 0, err
					}
					if !ok {
						return syncTextAndFallback(2, true, true)
					}
					if len(chTag) >= 2 && chTag[1] == '/' {
						if matchFastEndTag(chTag, cName) {
							cell.to = chTo
							if err := finishCell(rawBuf, exprBuf); err != nil {
								return nil, 0, err
							}
							if cap(rawBuf) > 64<<10 {
								rawBuf = nil
							}
							if cap(exprBuf) > 64<<10 {
								exprBuf = nil
							}
							popCNS()
							break
						}
						sbr.r -= len(chTag)
						return syncTextAndFallback(2, true, true)
					}
					chRawName, chLocal, chSelfClose, chHasXMLNS, chAttrs, chFB := parseFastOpenTag(chTag, ns, &attrBuf)
					if chFB {
						sbr.r -= len(chTag)
						return syncTextAndFallback(2, true, true)
					}
					switch string(chLocal) {
					case "v":
						if stored || inline {
							return nil, 0, ErrXLSX
						}
						stored = true
						cell.cacheFrom = chFrom
						if chSelfClose {
							cell.cacheTo = chTo
						} else {
							chName := append(childNameBuf[:0], chRawName...)
							frames[2] = openTagFrame{name: chName, hasMainXMLNS: chHasXMLNS}
							var endTo int
							var textFB bool
							rawBuf, _, endTo, textFB, err = sbr.readElementText(rawBuf, 0, chName)
							if err != nil {
								return nil, 0, err
							}
							if textFB {
								return syncTextAndFallback(3, true, true)
							}
							cell.cacheTo = endTo
						}
					case "f":
						if formula || stored || inline {
							return nil, 0, ErrXLSX
						}
						formulaTag, err = p.sourceFormulaTagAttrs(chAttrs, cm, row, col)
						if err != nil {
							return nil, 0, err
						}
						formula = true
						cell.formula, cell.formulaFrom, cell.bodyFrom = formulaTag, chFrom, chTo
						if chSelfClose {
							cell.bodyTo, cell.formulaTo = chTo, chTo
						} else {
							chName := append(childNameBuf[:0], chRawName...)
							frames[2] = openTagFrame{name: chName, hasMainXMLNS: chHasXMLNS}
							var endFrom, endTo int
							var textFB bool
							exprBuf, endFrom, endTo, textFB, err = sbr.readElementText(exprBuf, formats.EditFormulaBytes, chName)
							if err != nil {
								return nil, 0, err
							}
							if textFB {
								return syncTextAndFallback(3, true, true)
							}
							cell.bodyTo, cell.formulaTo = endFrom, endTo
						}
					case "is":
						if formula || stored || inline || cell.kind != "inlineStr" {
							return nil, 0, ErrXLSX
						}
						inline = true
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
									return syncTextAndFallback(3, true, true)
								}
								tTag, _, _, ok, err := sbr.readTagSlice()
								if err != nil {
									return nil, 0, err
								}
								if !ok {
									return syncTextAndFallback(3, true, true)
								}
								if len(tTag) >= 2 && tTag[1] == '/' {
									if matchFastEndTag(tTag, chName) {
										if chHasXMLNS {
											ns.defaultStack = ns.defaultStack[:len(ns.defaultStack)-1]
										}
										break
									}
									sbr.r -= len(tTag)
									return syncTextAndFallback(3, true, true)
								}
								tRawName, tLocal, tSelfClose, tHasXMLNS, _, tFB := parseFastOpenTag(tTag, ns, &attrBuf)
								if tFB || string(tLocal) != "t" {
									sbr.r -= len(tTag)
									return syncTextAndFallback(3, true, true)
								}
								if text {
									return nil, 0, ErrXLSX
								}
								text = true
								if !tSelfClose {
									tName := append(tNameBuf[:0], tRawName...)
									frames[3] = openTagFrame{name: tName, hasMainXMLNS: tHasXMLNS}
									var textFB bool
									rawBuf, _, _, textFB, err = sbr.readElementText(rawBuf, 0, tName)
									if err != nil {
										return nil, 0, err
									}
									if textFB {
										return syncTextAndFallback(4, true, true)
									}
								}
							}
						}
					default:
						sbr.r -= len(chTag)
						return syncTextAndFallback(2, true, true)
					}
				}
			}
		}
	}

	err := walkWorksheetStream(ctx, sbr, func(e xmlEvent) error {
		local := e.local()
		if p.layout.Native {
			if handled, err := p.officeSheetElement(e, shape, structure); handled {
				return err
			}
		}
		if handled, err := p.preservedWorksheetElement(e, shape, structure, seen); handled {
			return err
		}
		switch token := e.token.(type) {
		case xml.StartElement:
			if !p.layout.Native && token.Name == (xml.Name{Space: mainNS, Local: "dataValidation"}) && len(strings.Fields(attribute(token, "", "sqref"))) > 1 {
				return errOfficeWorksheet
			}
			if !p.layout.Native && len(e.stack) == 2 && token.Name.Space == mainNS && slices.Contains([]string{"extLst", "hyperlinks", "phoneticPr", "conditionalFormatting", "dataConsolidate", "cellWatches", "rowBreaks", "colBreaks", "ignoredErrors"}, local) {
				return errOfficeWorksheet
			}
			if token.Name.Space != mainNS || !mainAttributes(token) || !slices.Contains(sheetElements[e.parent()], local) {
				return fmt.Errorf("%w：工作表元素 %s", ErrXLSX, local)
			}
			if e.parent() == "worksheet" {
				if seen[local] {
					return ErrXLSX
				}
				seen[local] = true
			}
			switch local {
			case "sheetPr":
				if isTrue(attribute(token, "", "filterMode")) {
					if !p.layout.Structured {
						if !structure.allowPromote {
							return errStructuredXLSX
						}
						structure.promoted = true
					}
					// Stored filter settings and row visibility are preserved during edits.
				}
			case "dataValidations":
				if !seen["sheetData"] || rules.insert != 0 {
					return errRule
				}
				if rawTag := tagSlice(e); len(rawTag) > 0 {
					rules.openTag = bytes.Clone(rawTag)
				}
			case "col":
				style := inheritedStyle(attribute(token, "", "style"), "")
				start, firstOK := positiveInt(attribute(token, "", "min"), formats.ExcelColumns)
				end, lastOK := positiveInt(attribute(token, "", "max"), formats.ExcelColumns)
				if seen["sheetData"] || !firstOK || !lastOK || end < start || !p.validStyle(style) {
					return fmt.Errorf("%w：列样式范围无效", ErrXLSX)
				}
				for c := start; c <= end; c++ {
					if columnStyles[c] != "" {
						return fmt.Errorf("%w：列样式范围重叠", ErrXLSX)
					}
					columnStyles[c] = style
				}
			case "dimension":
				ref := attribute(token, "", "ref")
				first, last, interval := strings.Cut(ref, ":")
				if !interval {
					last = first
				}
				var err error
				declaredFirstCol, declaredFirstRow, err = workbook.ParseCellRef(first)
				if err != nil {
					return ErrXLSX
				}
				declaredLastCol, declaredLastRow, err = workbook.ParseCellRef(last)
				if err != nil || declaredFirstRow > declaredLastRow || declaredFirstCol > declaredLastCol || declaredLastRow > formats.ExcelRows || declaredLastCol > formats.ExcelColumns {
					return ErrXLSX
				}
				if targets != nil {
					targets.dimension = cellRect{declaredFirstRow, declaredFirstCol, declaredLastRow, declaredLastCol}
					targets.dimensionStart, targets.dimensionEnd = e.from, e.to
					if rawTag := tagSlice(e); len(rawTag) > 0 {
						targets.dimensionTag = bytes.Clone(rawTag)
					}
				}
			case "sheetData":
				sheetDataStart = e.from
				if rawTag := tagSlice(e); len(rawTag) > 0 {
					sheetDataOpenTag = bytes.Clone(rawTag)
				}
			case "row":
				number, ok := positiveInt(attribute(token, "", "r"), formats.ExcelRows)
				if !ok || number <= row {
					return fmt.Errorf("%w：行坐标不明确", ErrXLSX)
				}
				row, col, rowStart, rowTagEnd = number, 0, e.from, e.to
				if rawTag := tagSlice(e); len(rawTag) > 0 && bytes.HasSuffix(rawTag, []byte("/>")) {
					rowOpenTag = bytes.Clone(rawTag)
				} else {
					rowOpenTag = nil
				}
				if structure.hidden != nil && isTrue(attribute(token, "", "hidden")) {
					structure.hidden[row] = true
				}
				rowStyle = ""
				customFormat, style := attribute(token, "", "customFormat"), attribute(token, "", "s")
				if !p.validStyle(style) || !slices.Contains([]string{"", "0", "1", "false", "true"}, customFormat) {
					return fmt.Errorf("%w：行样式无效", ErrXLSX)
				}
				if customFormat == "1" || customFormat == "true" {
					rowStyle = inheritedStyle(style, "")
				}
				targets.startRow(row, e.from, rowStyle)
				if targets != nil && attribute(token, "", "spans") != "" {
					block := (row - 1) / 16
					if _, needed := targets.spanBlocks[block]; needed {
						ps, err := removeXMLAttributesTag(tagSlice(e), e.from, "spans")
						if err != nil {
							return err
						}
						targets.spanBlocks[block] = append(targets.spanBlocks[block], ps...)
					}
				}
			case "c":
				cm = attribute(token, "", "cm")
				vm = attribute(token, "", "vm")
				for _, a := range token.Attr {
					if !nsDeclaration(a) && (a.Name.Space != "" || !slices.Contains([]string{"r", "s", "t", "cm", "vm"}, a.Name.Local)) {
						return ErrXLSX
					}
					if a.Name == (xml.Name{Local: "vm"}) && (p.rich == nil || p.rich.code(vm) == "" || attribute(token, "", "t") != "e") {
						return fmt.Errorf("%w：单元格值元数据 %s", ErrXLSX, vm)
					}
					if a.Name == (xml.Name{Local: "cm"}) && (cm != "1" || !p.dynamic || !p.layout.Structured) {
						return fmt.Errorf("%w：单元格元数据", ErrXLSX)
					}
				}
				ref := attribute(token, "", "r")
				c, r, err := workbook.ParseCellRef(ref)
				if err != nil || r != row || c <= col || c > formats.ExcelColumns || ref != workbook.ColumnName(c)+strconv.Itoa(r) {
					return fmt.Errorf("%w：单元格坐标不明确", ErrXLSX)
				}
				col = c
				kindStr := attribute(token, "", "t")
				var openTag []byte
				if targets.wants(col) || (visitFormula != nil && kindStr != "") {
					if rawTag := tagSlice(e); len(rawTag) > 0 {
						openTag = bytes.Clone(rawTag)
					}
				}
				cell = sheetCell{style: attribute(token, "", "s"), kind: kindStr, openTag: openTag, from: e.from, tagEnd: e.to}
				if !p.validStyle(cell.style) {
					return fmt.Errorf("%w：%s 样式不存在", ErrXLSX, ref)
				}
				raw.Reset()
				expression.Reset()
				stored, inline, text, formula = false, false, false, false
			case "f":
				if formula || stored || inline {
					return ErrXLSX
				}
				var err error
				formulaTag, err = p.sourceFormulaTag(token, cm, row, col)
				if err != nil {
					return err
				}
				formula = true
				cell.formula, cell.formulaFrom, cell.bodyFrom = formulaTag, e.from, e.to
			case "v":
				if stored || inline {
					return ErrXLSX
				}
				stored = true
				cell.cacheFrom = e.from
			case "is":
				if formula || stored || inline || cell.kind != "inlineStr" {
					return ErrXLSX
				}
				inline = true
			case "t":
				if text {
					return ErrXLSX
				}
				text = true
			}
		case xml.CharData:
			if local == "f" {
				if expression.Len()+len(token) >= formats.EditFormulaBytes {
					return fmt.Errorf("%w：公式原文超出编辑容量", ErrXLSX)
				}
				expression.Write(token)
			} else if local == "v" || local == "t" {
				raw.Write(token)
			} else if local != "formula1" && local != "formula2" && e.parent() != "headerFooter" && len(bytes.TrimSpace(token)) > 0 {
				return ErrXLSX
			}
		case xml.EndElement:
			switch local {
			case "f":
				cell.bodyTo, cell.formulaTo = e.from, e.to
			case "v":
				cell.cacheTo = e.to
			case "c":
				cell.to = e.to
				if err := finishCell([]byte(raw.String()), []byte(expression.String())); err != nil {
					return err
				}
			case "row":
				tag := rowOpenTag
				if len(tag) == 0 && data != nil && rowStart >= 0 && rowTagEnd <= len(data) {
					tag = data[rowStart:rowTagEnd]
				}
				targets.endRowTag(tag, rowTagEnd, e.from)
			case "sheetData":
				pos := e.from
				sdTag := sheetDataOpenTag
				if len(sdTag) == 0 && data != nil && sheetDataStart >= 0 && e.to <= len(data) {
					sdTag = data[sheetDataStart:e.to]
				}
				if targets != nil && e.from == e.to && bytes.HasSuffix(sdTag, []byte("/>")) {
					pos = e.to - 2
					targets.emptyDataStart = pos
					targets.emptyDataClose = closingTag(sdTag)
				}
				targets.startRow(formats.ExcelRows+1, pos, "")
			}
		}
		if err := rules.visit(e); err != nil {
			return fmt.Errorf("%w：%w", ErrXLSX, err)
		}
		return nil
	}, onSheetData)
	earlyStopped := errors.Is(err, errEarlyStop)
	if err != nil && !earlyStopped {
		return summary, err
	}
	if earlyStopped {
		structure.protected = cachedTail.protected
		structure.merges = cachedTail.merges
		structure.filter = cachedTail.filter
		structure.filtered = cachedTail.filtered
	} else {
		if !seen["sheetData"] || seen["dimension"] && summary.Rows > 0 && (summary.FirstRow < declaredFirstRow || summary.FirstCol < declaredFirstCol || summary.Rows > declaredLastRow || summary.Cols > declaredLastCol) {
			return summary, fmt.Errorf("%w：工作表范围不一致", ErrXLSX)
		}
		if err := p.finishWorksheetStructure(shape, structure, seen, cellRect{declaredFirstRow, declaredFirstCol, declaredLastRow, declaredLastCol}); err != nil {
			return summary, err
		}
	}
	if targets != nil {
		if structure.hasRules {
			if data == nil {
				var readErr error
				data, readErr = p.readPart(ctx, shape.Part)
				if readErr != nil {
					return summary, readErr
				}
			}
			if err := p.readOfficeRules(ctx, data, shape.Name, structure); err != nil {
				return summary, err
			}
		}
		for _, r := range targets.rows {
			for i := range r.cells {
				c := &r.cells[i]
				if c.original.value.Kind == "missing" {
					c.original.value.Style = inheritedStyle(r.style, columnStyles[c.address.Col])
				}
				if p.layout.Structured {
					c.original.protected = structure.protected
					for _, rect := range structure.arrayRanges {
						if rect.contains(c.address.Row, c.address.Col) {
							c.original.array = &ArrayOwner{Range: pivotRectRef(rect), Dynamic: structure.arrayDynamic[rect]}
							break
						}
					}
					c.original.readOnly = structure.readOnly(shape, *c, p.unlockedStyles[c.original.value.Style])
					if reason := p.layout.tableLock(c.address); reason != "" {
						c.original.readOnly = reason
					}
					for _, rule := range structure.nativeRules {
						if rule.Contains(c.address) {
							c.original.rules = append(c.original.rules, rule)
						}
					}
					for _, owner := range p.pivotRanges[shape.Name] {
						if owner.area.contains(c.address.Row, c.address.Col) {
							c.original.readOnly = owner.reason
							break
						}
					}
				} else {
					c.original.readOnly = ""
				}
			}
		}
	}
	summary.Rules = len(rules.nodes)
	return summary, nil
}
