package export

import (
	"bufio"
	"fmt"
	"strconv"
	"strings"

	"excellens/internal/formats"
	"excellens/internal/workbook"
)

// One encoder per worksheet. Only the row buffer and array ranges spanning
// subsequent rows survive a call. Rich text is streamed directly to out.
type xlsxRowWriter struct {
	out        *bufio.Writer
	selection  Selection
	opts       Options
	palette    *xlsxStylePalette
	styleCount int
	arrays     []workbook.CellMerge
	buf        []byte
}

func (w *xlsxRowWriter) writeRow(source, target int, row workbook.RowData) error {
	if row.PresentationNotice != "" {
		return fmt.Errorf("%s!%d：%s；可关闭原始格式后导出", w.selection.Sheet.Name, source, row.PresentationNotice)
	}
	if len(row.Cells) == 0 {
		return nil
	}
	kept := w.arrays[:0]
	for _, a := range w.arrays {
		if a.EndRow >= source {
			kept = append(kept, a)
		}
	}
	w.arrays = kept
	var scratch [24]byte
	number := strconv.AppendInt(scratch[:0], int64(target), 10)
	w.buf = append(w.buf[:0], `<row r="`...)
	w.buf = append(w.buf, number...)
	w.buf = append(w.buf, `">`...)
	for i := range row.Cells {
		c := &row.Cells[i]
		col := c.Col
		if w.selection.Compact {
			col -= w.selection.FirstCol - 1
		}
		if col < 1 || col > formats.ExcelColumns {
			continue
		}
		if err := w.writeCell(c, source, col, number); err != nil {
			return err
		}
		if len(w.buf) >= 64<<10 {
			if err := w.flush(); err != nil {
				return err
			}
		}
	}
	w.buf = append(w.buf, `</row>`...)
	return w.flush()
}

func (w *xlsxRowWriter) flush() error {
	_, err := w.out.Write(w.buf)
	w.buf = w.buf[:0]
	return err
}

func (w *xlsxRowWriter) writeCell(c *workbook.CellData, source, col int, number []byte) error {
	sheet := w.selection.Sheet.Name
	resultErr := checkFormulaResult(c, w.opts.Mode, sheet, source)
	styleID := c.Style
	derived := false
	if w.opts.Styles && c.Conditional != nil {
		var err error
		styleID, err = w.palette.styleID(*c)
		if err != nil {
			if resultErr != nil {
				return fmt.Errorf("%w。%w", resultErr, err)
			}
			return fmt.Errorf("%s!%s：%w；可关闭原始格式后导出", sheet, cellRef(*c, source), err)
		}
		derived = c.Conditional.Visual != nil
	}
	if resultErr != nil {
		return resultErr
	}
	value := c.Raw
	if w.opts.Mode == "display" {
		value = c.Display
		if w.opts.Styles && c.Conditional != nil && c.Conditional.Display != nil {
			value = *c.Conditional.Display
		}
	}
	if len(value) > formats.ExcelCellTextUnits && len(truncateUTF16(value, formats.ExcelCellTextUnits)) != len(value) {
		return fmt.Errorf("%s!%s 的内容超过 XLSX 单元格上限（%d 个 UTF-16 单元），请改用 CSV 或 JSONL 导出", sheet, cellRef(*c, source), formats.ExcelCellTextUnits)
	}

	styled := w.opts.Styles && styleID > 0 && (derived || styleID < w.styleCount)
	rich := w.opts.Styles && c.RichText != nil
	if w.opts.Mode == "formula" && c.ArrayFormulaMember && !w.covered(source, col) {
		return fmt.Errorf("%s!%s 的数组范围超出导出区域，请改用缓存值导出", sheet, cellRef(*c, source))
	}
	if !rich && value == "" && !c.HasFormula && c.SourceType != "string" {
		if styled {
			w.buf = appendXLSXCellOpen(w.buf, col, number, true, styleID)
			w.buf = append(w.buf, `/>`...)
		}
		return nil
	}

	w.buf = appendXLSXCellOpen(w.buf, col, number, styled, styleID)
	switch {
	case rich:
		if err := validateRichSnapshot(*c, value); err != nil {
			return fmt.Errorf("%s!%s：%w；可关闭原始格式后导出", sheet, cellRef(*c, source), err)
		}
		w.buf = append(w.buf, ` t="inlineStr"><is>`...)
		if err := w.flush(); err != nil {
			return err
		}
		var font workbook.RichFont
		if c.Conditional != nil {
			font = c.Conditional.Style.Font
		}
		if err := writeRichXLSX(w.out, value, c.RichText, font); err != nil {
			return err
		}
		w.buf = append(w.buf, `</is></c>`...)
	case w.opts.Mode == "formula" && c.HasFormula && !c.ArrayFormulaMember:
		return w.writeFormula(c, source, number)
	default:
		w.buf = appendXLSXValue(w.buf, c.Type, value, w.opts.Mode == "display")
	}
	return nil
}

func xlsxBool(value string) string {
	if value == "1" || strings.EqualFold(value, "TRUE") {
		return "1"
	}
	return "0"
}

func appendXLSXValue(dst []byte, typ, value string, display bool) []byte {
	if !display {
		switch typ {
		case "b":
			return append(dst, ` t="b"><v>`+xlsxBool(value)+`</v></c>`...)
		case "d", "e":
			dst = append(dst, ` t="`...)
			dst = append(dst, typ...)
			dst = append(dst, `"><v>`...)
			dst = appendXMLText(dst, value)
			return append(dst, `</v></c>`...)
		case "", "n":
			if isNumeric(value) {
				dst = append(dst, `><v>`...)
				dst = appendXMLText(dst, value)
				return append(dst, `</v></c>`...)
			}
		}
	}
	dst = append(dst, ` t="inlineStr"><is><t xml:space="preserve">`...)
	dst = appendXMLText(dst, value)
	return append(dst, `</t></is></c>`...)
}

// Formula mode has already rejected compacted and filtered selections.
func (w *xlsxRowWriter) covered(row, col int) bool {
	for _, a := range w.arrays {
		if row >= a.Row && row <= a.EndRow && col >= a.Col && col <= a.EndCol {
			return true
		}
	}
	return false
}

func (w *xlsxRowWriter) writeFormula(c *workbook.CellData, row int, number []byte) error {
	formula, ok := strings.CutPrefix(c.Formula, "=")
	if !ok || strings.TrimSpace(formula) == "" {
		return fmt.Errorf("%s!%s 的公式原文无法可靠还原，请改用缓存值导出", w.selection.Sheet.Name, cellRef(*c, row))
	}
	cache := c.Raw
	switch c.Type {
	case "e":
		w.buf = append(w.buf, ` t="e"`...)
	case "b":
		w.buf = append(w.buf, ` t="b"`...)
		cache = xlsxBool(cache)
	case "str", "s", "inlineStr":
		w.buf = append(w.buf, ` t="str"`...)
	}
	w.buf = append(w.buf, `><f`...)
	if a := c.ArrayFormula; a != nil {
		if a.EndRow > w.selection.LastRow || a.EndRow > formats.ExcelRows || a.EndCol > w.selection.LastCol {
			return fmt.Errorf("%s!%s 的数组范围超出导出区域，请改用缓存值导出", w.selection.Sheet.Name, cellRef(*c, row))
		}
		w.arrays = append(w.arrays, workbook.CellMerge{Row: row, Col: c.Col, EndRow: a.EndRow, EndCol: a.EndCol})
		w.buf = append(w.buf, ` t="array" ref="`...)
		w.buf = appendColumnName(w.buf, c.Col)
		w.buf = append(w.buf, number...)
		w.buf = append(w.buf, ':')
		w.buf = appendColumnName(w.buf, a.EndCol)
		w.buf = strconv.AppendInt(w.buf, int64(a.EndRow), 10)
		w.buf = append(w.buf, '"')
	}
	w.buf = append(w.buf, '>')
	w.buf = appendXMLText(w.buf, formula)
	w.buf = append(w.buf, `</f>`...)
	if !c.CacheMissing {
		w.buf = append(w.buf, `<v>`...)
		w.buf = appendXMLText(w.buf, cache)
		w.buf = append(w.buf, `</v>`...)
	}
	w.buf = append(w.buf, `</c>`...)
	return nil
}
