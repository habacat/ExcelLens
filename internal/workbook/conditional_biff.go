package workbook

import (
	"context"
	"errors"
	"io"
	"strconv"
	"strings"

	"excellens/internal/formats"
)

// MS-XLS 2.4.42–44. A CondFmt may be followed much later by CFEx
// records replacing its priorities and styles or appending more CF12 rules.
// Do not compile the fallback expressions until all extensions are bound.
const (
	biffCondFmt   = 0x01b0
	biffCF        = 0x01b1
	biffCondFmt12 = 0x0879
	biffCF12      = 0x087a
	biffCFEx      = 0x087b
)

type biffCFRule struct {
	SourceConditionalRule
	group              int
	extended, disabled bool
}
type biffCFGroup struct {
	group, first, count int
	bounds              CellMerge
}

func biffCFRange(data []byte) CellMerge {
	return CellMerge{Row: int(xlsUint16(data, 0)) + 1, EndRow: int(xlsUint16(data, 2)) + 1, Col: int(xlsUint16(data, 4)) + 1, EndCol: int(xlsUint16(data, 6)) + 1}
}

func (w *Workbook) loadBIFFConditional(ctx context.Context, meta SheetMeta) (*SourceConditionalFormats, error) {
	if err := w.checkExternalUnchanged(); err != nil {
		return nil, err
	}
	sheet, err := w.openBIFFWorksheet(meta)
	if err != nil {
		return nil, err
	}
	defer sheet.cf.Close()
	sheet.ctx = ctx
	index := &SourceConditionalFormats{root: -1, sheetName: meta.Name, date1904: w.Date1904}
	var entries []conditionalRangeEntry
	var rules []biffCFRule
	originals := make(map[uint16]biffCFGroup)
	var expected uint16
	var group, remaining, size int
	for {
		id, data, err := sheet.next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if remaining > 0 && id != expected {
			return nil, errors.New("BIFF8 条件规则数量与声明不符")
		}
		switch id {
		case biffCondFmt, biffCondFmt12, biffCF, biffCF12, biffCFEx:
		default:
			continue
		}
		size += len(data)
		if size > formats.ConditionalMetadataBytes {
			return nil, errors.New("BIFF8 条件格式超过读取容量")
		}
		if id >= biffCondFmt12 && (len(data) < 12 || xlsUint16(data, 0) != id) {
			return nil, errors.New("BIFF8 条件格式扩展头损坏")
		}
		switch id {
		case biffCondFmt, biffCondFmt12:
			expected = biffCF
			if id == biffCondFmt12 {
				data = data[12:]
				expected = biffCF12
			}
			remaining = int(xlsUint16(data, 0))
			n := int(xlsUint16(data, 12))
			if remaining < 1 || len(rules)+remaining > formats.ConditionalRules || len(index.groups) >= formats.ConditionalBlocks || n < 1 || len(data) != 14+8*n || n > formats.ConditionalRanges-len(entries) {
				return nil, errors.New("BIFF8 条件规则或范围声明无效或超限")
			}
			group = len(index.groups)
			g := conditionalGroup{}
			bounds := biffCFRange(data[4:])
			g.anchorRow, g.anchorCol = bounds.Row, bounds.Col
			for i := 0; i < n; i++ {
				a := biffCFRange(data[14+8*i:])
				if a.EndRow < a.Row || a.EndCol < a.Col || a.EndCol > formats.BIFFColumns || a.Row < bounds.Row || a.Col < bounds.Col || a.EndRow > bounds.EndRow || a.EndCol > bounds.EndCol {
					return nil, errors.New("BIFF8 条件格式范围无效")
				}
				g.ranges = append(g.ranges, a)
				entries = append(entries, conditionalRangeEntry{area: a, group: group})
			}
			index.groups = append(index.groups, g)
			if id == biffCondFmt {
				key := xlsUint16(data, 2) >> 1
				owner := biffCFGroup{group, len(rules), remaining, bounds}
				// Old writers may leave every ID at zero. It matters only if CFEx
				// references that ID, in which case ambiguity must not be guessed.
				if _, exists := originals[key]; exists {
					owner.group = -1
				}
				originals[key] = owner
			}
		case biffCF, biffCF12:
			if remaining == 0 || len(rules) >= formats.ConditionalRules {
				return nil, errors.New("BIFF8 条件规则没有对应的格式块或超限")
			}
			remaining--
			r := biffCFRule{group: group}
			r.Priority = len(rules) + 1
			r.StopIfTrue = true
			if err := w.decodeBIFFConditional(&r, data, id == biffCF12, index.groups[group]); err != nil {
				return nil, err
			}
			rules = append(rules, r)
		case biffCFEx:
			owner, ok := originals[xlsUint16(data, 16)]
			if len(data) < 18 || !ok || owner.group < 0 || owner.bounds != biffCFRange(data[4:]) {
				return nil, errors.New("BIFF8 条件格式扩展与原范围不符")
			}
			if xlsUint32(data, 12) == 1 && len(data) == 18 {
				group, remaining, expected = owner.group, 1, biffCF12
				continue
			}
			pos := int(xlsUint16(data, 18))
			if xlsUint32(data, 12) != 0 || len(data) < 43 || pos >= owner.count {
				return nil, errors.New("BIFF8 条件格式扩展编号或长度无效")
			}
			r := &rules[owner.first+pos]
			if r.extended {
				return nil, errors.New("BIFF8 条件格式扩展重复")
			}
			r.extended = true
			r.Priority = int(xlsUint16(data, 22))
			r.StopIfTrue = data[24]&2 != 0
			r.disabled = data[24]&1 == 0
			if r.Type == "cellIs" {
				r.Operator = biffCFOperator(data[20])
			}
			tail := data[26:]
			if data[25] == 1 {
				style, rest, ok := biffCFStyle12(tail)
				if !ok {
					return nil, errors.New("BIFF8 条件样式扩展长度无效")
				}
				r.inlineStyle = w.biffCFStyle(style, true)
				tail = rest
			}
			if data[25] > 1 || len(tail) != 17 || tail[0] != 16 {
				return nil, errors.New("BIFF8 条件模板参数截断")
			}
			r.template(uint16(data[21]), tail[1:])
		}
	}
	if remaining != 0 {
		return nil, errors.New("BIFF8 条件规则集合未完整结束")
	}
	for _, r := range rules {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if r.disabled {
			continue
		}
		index.rules = append(index.rules, w.compileSourceConditionalRule(r.SourceConditionalRule, r.group, meta.Name))
	}
	if err := w.checkExternalUnchanged(); err != nil {
		return nil, err
	}
	return finishConditionalFormats(index, entries), nil
}

func biffCFOperator(v byte) string {
	if v == 0 || int(v) > len(xlsbCompareOperators) {
		return ""
	}
	return xlsbCompareOperators[v-1]
}

// DXFN12 has an extra two-byte reserved field only when cbDxf is zero.
func biffCFStyle12(v []byte) ([]byte, []byte, bool) {
	if len(v) < 4 {
		return nil, nil, false
	}
	n := xlsUint32(v, 0)
	if n == 0 && len(v) >= 6 {
		return nil, v[6:], true
	}
	if n < 6 || uint64(n) > uint64(len(v)-4) {
		return nil, nil, false
	}
	return v[4 : 4+n], v[4+n:], true
}

func (w *Workbook) decodeBIFFConditional(r *biffCFRule, data []byte, modern bool, g conditionalGroup) error {
	if modern {
		data = data[12:]
	}
	invalid := errors.New("BIFF8 条件规则字段或公式截断")
	if len(data) < 12 {
		return invalid
	}
	ct, op := data[0], data[1]
	n, m := int(xlsUint16(data, 2)), int(xlsUint16(data, 4))
	data = data[6:]
	var style []byte
	if modern {
		var ok bool
		style, data, ok = biffCFStyle12(data)
		if !ok {
			return invalid
		}
	} else {
		size := len(data) - n - m
		if size < 6 {
			return invalid
		}
		style, data = data[:size], data[size:]
	}
	if n+m > len(data) {
		return invalid
	}
	r.inlineStyle = w.biffCFStyle(style, modern)
	switch ct {
	case 1:
		r.Type = "cellIs"
		r.Operator = biffCFOperator(op)
	case 2:
		r.Type = "expression"
	case 3:
		r.Type = "colorScale"
	case 4:
		r.Type = "dataBar"
	case 5:
		r.Type = "top10"
	case 6:
		r.Type = "iconSet"
	default:
		r.Notice = "BIFF8 条件类型未支持"
	}
	for _, length := range []int{n, m} {
		if length != 0 {
			formula := w.biffCFFormula(data[:length], g)
			r.Formulas = append(r.Formulas, formula)
			data = data[length:]
		}
	}
	if !modern {
		return nil
	}
	active := int(xlsUint16(data, 0))
	if len(data) < 24+active {
		return invalid
	}
	data = data[2+active:]
	r.StopIfTrue = data[0]&2 != 0
	r.Priority = int(xlsUint16(data, 1))
	if data[5] != 16 {
		return invalid
	}
	template := xlsUint16(data, 3)
	r.template(template, data[6:22])
	extra := data[22:]
	if isGraphicType(r.Type) {
		r.graphic = w.biffCFGraphic(r.Type, extra, g)
		if active != 0 {
			r.Notice = "BIFF8 图形带有未支持的活动条件"
		}
	} else if ct == 5 && len(extra) == 6 {
		r.template(5, extra[3:])
	} else if len(extra) != 0 {
		r.Notice = "BIFF8 条件规则含未知参数"
	}
	return nil
}

func (w *Workbook) biffCFFormula(tokens []byte, g conditionalGroup) string {
	if len(tokens) > formats.ConditionalFormulaBytes {
		return ""
	}
	formula := decodeBIFFFormulaWithContext(tokens, g.anchorRow-1, g.anchorCol-1, w)
	if !strings.HasPrefix(formula, "=") || len(formula) > formats.ConditionalFormulaBytes {
		return ""
	}
	return formula
}

// Excel also stores a down-level approximation of native rules as a long
// compatibility formula. Use the authoritative template when present.
func (r *biffCFRule) template(id uint16, p []byte) {
	switch id {
	case 5:
		r.Type = "top10"
		r.Parameters = map[string]string{"bottom": strconv.FormatBool(p[0]&1 == 0), "percent": strconv.FormatBool(p[0]&2 != 0), "rank": strconv.Itoa(int(xlsUint16(p, 1)))}
	case 7, 9, 10, 11, 12, 27:
		r.Type = map[uint16]string{7: "uniqueValues", 9: "containsBlanks", 10: "notContainsBlanks", 11: "containsErrors", 12: "notContainsErrors", 27: "duplicateValues"}[id]
	case 15, 16, 17, 18, 19, 20, 21, 22, 23, 24:
		r.Type = "timePeriod"
		r.Parameters = map[string]string{"timePeriod": conditionalPeriods[id-15]}
	case 25, 26, 29, 30:
		r.Type = "aboveAverage"
		r.Parameters = map[string]string{"aboveAverage": strconv.FormatBool(id == 25 || id == 29), "equalAverage": strconv.FormatBool(id >= 29), "stdDev": strconv.Itoa(int(xlsUint16(p, 0)))}
	default:
		return
	}
	r.Operator = ""
	r.Formulas = nil
}
