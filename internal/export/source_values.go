package export

import (
	"fmt"
	"strconv"
	"strings"

	"excellens/internal/workbook"
)

func cellRef(c workbook.CellData, rowNum int) string {
	if c.Ref != "" {
		return c.Ref
	}
	return workbook.ColumnName(c.Col) + strconv.Itoa(rowNum)
}

// A missing result cannot be represented by an empty field or FALSE. JSONL
// carries the missing flag separately and formula mode keeps the expression.
func checkFormulaResult(c *workbook.CellData, mode, sheet string, row int) error {
	if c.CacheMissing && c.HasFormula && mode != "formula" {
		return fmt.Errorf("%s!%s 的公式没有保存计算结果。可导出 JSONL 保留缺失状态，或在表格软件中重新计算后另存副本", sheet, cellRef(*c, row))
	}
	return nil
}

func textOf(c workbook.CellData, mode string) string {
	if mode == "formula" && c.HasFormula {
		return c.Formula
	}
	if mode == "display" {
		return c.Display
	}
	return c.Raw
}

func isNumeric(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return false
	}
	i := 0
	if s[i] == '+' || s[i] == '-' {
		i++
	}
	digits := 0
	dot := false
	for i < len(s) {
		c := s[i]
		if c >= '0' && c <= '9' {
			digits++
			i++
			continue
		}
		if c == '.' && !dot {
			dot = true
			i++
			continue
		}
		break
	}
	if digits == 0 {
		return false
	}
	if i == len(s) {
		return true
	}
	if s[i] != 'e' && s[i] != 'E' {
		return false
	}
	i++
	if i < len(s) && (s[i] == '+' || s[i] == '-') {
		i++
	}
	expDigits := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		expDigits++
		i++
	}
	return expDigits > 0 && i == len(s)
}
