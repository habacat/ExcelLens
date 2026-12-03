package server

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strconv"

	"excellens/internal/analysis"
	"excellens/internal/sheetsql"
	"excellens/internal/workbook"
)

type sqlReadStep struct {
	Sheet        string   `json:"sheet"`
	Access       string   `json:"access"`
	Columns      []int    `json:"columns"`
	ColumnNames  []string `json:"columnNames,omitempty"`
	TotalColumns int      `json:"totalColumns,omitempty"`
	TotalRows    int      `json:"totalRows,omitempty"`
	Scanned      int      `json:"scanned"`
}
type sqlPlanBranch struct {
	Sources   []string       `json:"sources"`
	Reads     []*sqlReadStep `json:"reads"`
	Operators []string       `json:"operators"`
	Executed  bool           `json:"executed"`
	Returned  int            `json:"returned"`
	ElapsedMs float64        `json:"elapsedMs"`
}
type sqlExecutionPlan struct {
	Branches   []sqlPlanBranch `json:"branches,omitempty"`
	CanExplain bool            `json:"canExplain,omitempty"`
	Native     string          `json:"native,omitempty"`
	Reads      []*sqlReadStep  `json:"reads"`
	Operators  []string        `json:"operators"`
	Matched    int             `json:"matched,omitempty"`
	Returned   int             `json:"returned,omitempty"`
	BuildRows  int             `json:"buildRows,omitempty"`
	ElapsedMs  float64         `json:"elapsedMs,omitempty"`
}

type sqlJoinMeta struct {
	leftSheet  string
	rightSheet string
	leftCols   int
	rightCols  int
}

func (s *sqlSheet) operator(code string) {
	if s.plan != nil && !slices.Contains(s.plan.Operators, code) {
		s.plan.Operators = append(s.plan.Operators, code)
	}
}
func (s *sqlSheet) readStep(method string, cols []int) *sqlReadStep {
	var names []string
	if len(cols) > 0 {
		names = make([]string, len(cols))
		for i, col := range cols {
			if h := s.headers[col]; h != "" {
				names[i] = h
			} else {
				names[i] = "C" + strconv.Itoa(col)
			}
		}
	}
	step := &sqlReadStep{
		Sheet:        s.sheet,
		Access:       method,
		Columns:      append([]int{}, cols...),
		ColumnNames:  names,
		TotalColumns: s.lastCol,
		TotalRows:    max(0, s.lastRow-s.header),
	}
	if s.plan != nil {
		s.plan.Reads = append(s.plan.Reads, step)
	}
	return step
}
func (s *sqlSheet) cellLocation(col int, input sqlInput) string {
	if s.sheet != "" {
		if col > 0 {
			return fmt.Sprintf("%s!%s%d", s.sheet, workbook.ColumnName(col), input.row)
		}
		return fmt.Sprintf("%s row %d", s.sheet, input.row)
	}
	if s.joinMeta != nil {
		if col > 0 && col <= s.joinMeta.leftCols {
			return fmt.Sprintf("%s!%s%d", s.joinMeta.leftSheet, workbook.ColumnName(col), input.leftRow)
		}
		if col > s.joinMeta.leftCols && col <= s.joinMeta.leftCols+s.joinMeta.rightCols {
			return fmt.Sprintf("%s!%s%d", s.joinMeta.rightSheet, workbook.ColumnName(col-s.joinMeta.leftCols), input.rightRow)
		}
	}
	if name := s.headers[col]; name != "" {
		return fmt.Sprintf("column %q at result row %d", name, input.row)
	}
	if col > 0 {
		return fmt.Sprintf("column C%d at result row %d", col, input.row)
	}
	return fmt.Sprintf("result row %d", input.row)
}
func (s *sqlSheet) evalSQLTests(input sqlInput, tests []sqlTest) (bool, error) {
	isSQLite := s.wb.Format == "sqlite"
	matched := true
	var scratch sqlCell
	for i := range tests {
		t := &tests[i]
		var c *sqlCell
		var ok bool
		if input.buf != nil {
			c, ok = input.buf.cellPtr(t.col)
		}
		if c == nil {
			c, ok = input.cellPtrSlow(t.col, &scratch)
		}
		if isSQLite && ambiguousSQLitePlaceholder(c.raw) {
			return false, errors.New("SQLite retained an ambiguous NULL/BLOB marker in the filter column")
		}
		if c.cacheMissing {
			return false, fmt.Errorf("formula at %s has no saved value for WHERE", s.cellLocation(t.col, input))
		}
		if matched && !evalSQLTestOnCellPtr(c, ok, s.textAmounts, t) {
			matched = false
		}
	}
	return matched, nil
}

func (s *sqlSheet) checkInput(input sqlInput, tests []sqlTest, visit func(sqlInput) error) error {
	ok, err := s.evalSQLTests(input, tests)
	if err != nil {
		return err
	}
	if ok {
		return visit(input)
	}
	return nil
}

type sqlStream func(context.Context, []int, []sqlTest, func(sqlInput) error) error

// keep source coordinates only when the result really belongs to the displayed worksheet.
func (s *sqlSheet) emitResult(out *sheetSQLResult, row sqlResultRow) error {
	if s.sink != nil {
		return s.sink(row)
	}
	if s.hideCoordinates {
		row.Number = 0
	}
	out.Rows = append(out.Rows, row)
	return nil
}
func (s *sqlSheet) full(out *sheetSQLResult) bool {
	return s.sink == nil && len(out.Rows) >= s.rowLimit()
}
func (s *sqlSheet) rowLimit() int {
	if s.limitRows > 0 {
		return s.limitRows
	}
	return sheetsql.PageSize
}
func (s *sqlSheet) resultBytes() int {
	if s.limitBytes > 0 {
		return s.limitBytes
	}
	return sqlResultBytes
}
func formatSQLByteLimit(limit int) string {
	if limit >= 1<<20 && limit%(1<<20) == 0 {
		return fmt.Sprintf("%d MiB", limit>>20)
	}
	if limit >= 1<<10 && limit%(1<<10) == 0 {
		return fmt.Sprintf("%d KiB", limit>>10)
	}
	return fmt.Sprintf("%d bytes", limit)
}

func isRowBoundOp(t sqlTest) bool {
	switch t.op {
	case "=", "<", "<=", ">", ">=":
		return t.v.kind == "number"
	case "BETWEEN":
		return len(t.list) == 2 && t.list[0].kind == "number" && t.list[1].kind == "number"
	default:
		return false
	}
}

func onlySQLRowBounds(tests []sqlTest) bool {
	for _, t := range tests {
		if t.col != 0 || !isRowBoundOp(t) {
			return false
		}
	}
	return true
}

func sqlRowBoundFloorCeil(n analysis.ExactNum, last int) (int, int) {
	r := n.Rat()
	floor := 0
	whole := r.IsInt()
	switch {
	case r.Sign() < 0:
		floor = -2
	case r.Cmp(big.NewRat(int64(last+1), 1)) > 0:
		floor = last + 1
	default:
		floor = int(new(big.Int).Quo(r.Num(), r.Denom()).Int64())
	}
	ceil := floor
	if !whole {
		ceil++
	}
	return floor, ceil
}

// Clamp exact row predicates to the indexed source coordinates before decoding.
// Bounds outside the supported row range never pass through an int conversion.
func sqlRowBounds(header, last int, tests []sqlTest) (int, int, bool) {
	lo, hi, scoped := header+1, last, false
	for _, t := range tests {
		if t.col != 0 || !isRowBoundOp(t) {
			continue
		}
		scoped = true
		if t.op == "BETWEEN" {
			_, loCeil := sqlRowBoundFloorCeil(t.list[0].num, last)
			hiFloor, _ := sqlRowBoundFloorCeil(t.list[1].num, last)
			lo = max(lo, loCeil)
			hi = min(hi, hiFloor)
			continue
		}
		floor, ceil := sqlRowBoundFloorCeil(t.v.num, last)
		switch t.op {
		case "=":
			lo = max(lo, ceil)
			hi = min(hi, floor)
		case "<":
			hi = min(hi, ceil-1)
		case "<=":
			hi = min(hi, floor)
		case ">":
			lo = max(lo, floor+1)
		case ">=":
			lo = max(lo, ceil)
		}
	}
	return lo, hi, scoped
}
