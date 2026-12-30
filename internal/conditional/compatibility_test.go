package conditional

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestRuleFormulasRespectRangeShapeTypesAndMissingCache(t *testing.T) {
	e := NewEngine(context.Background(), false)
	e.Now = time.Date(2026, 12, 30, 12, 30, 0, 0, time.UTC)
	missing := false
	e.ResetCell(8, 3, CellOperand{Raw: "6"}, func(r, c int) (CellOperand, bool, error) {
		if r == 11 {
			return CellOperand{Type: "s", Raw: "001"}, true, nil
		}
		if r > 11 {
			return CellOperand{}, true, nil
		}
		value := r
		if c == 2 {
			value = 11 - r
		}
		return CellOperand{Raw: fmt.Sprint(value), CacheMissing: missing && r == 8}, true, nil
	})
	for _, formula := range []string{
		`RANK(8,$A$1:$A$10)=3`, `RANK.EQ(8,$A$1:$A$10,1)=8`, `RANK.AVG(5,$A$1:$B$10)=11.5`,
		`MEDIAN($A$1:$A$12)=5.5`, `LARGE($A$1:$A$11,3)=8`, `SMALL($A$1:$A$11,3)=3`,
		`PERCENTILE($A$1:$A$10,0.75)=7.75`, `QUARTILE.INC($A$1:$A$10,2)=5.5`,
		`PERCENTILE.EXC($A$1:$A$10,0.25)=2.75`, `STDEV($A$1:$A$10)>3`, `STDEV.P($A$1:$A$10)<3`,
		`INDEX($A$1:$B$10,3,2)=8`, `VLOOKUP(3,$A$1:$B$10,2,FALSE)=8`, `HLOOKUP(10,$A$1:$B$10,3,FALSE)=8`,
		`SUMPRODUCT(--($A$1:$A$10=6))=1`, `SUMPRODUCT(($A$1:$A$10>8)*$B$1:$B$10)=3`,
		`SUMPRODUCT($A$1:$A$10,$B$1:$B$10)=220`, `IFERROR(SUMPRODUCT($A$1:$A$10,$B$1:$B$9),99)=99`,
		`FLOOR(-1.2,1)=-2`, `INT(NOW())=TODAY()`, `EDATE(DATE(2024,1,31),1)=DATE(2024,2,29)`,
		`EOMONTH(DATE(2026,12,1),2)=DATE(2027,2,28)`,
	} {
		expr, _, why := CompileExpression(formula, "Cases", nil)
		if why != "" {
			t.Errorf("%s: %s", formula, why)
			continue
		}
		got, notice, err := e.Eval(expr, 8, 3, nil)
		if err != nil || notice != "" || got.Kind != "boolean" || !got.Boolean {
			t.Errorf("%s: %+v %q %v", formula, got, notice, err)
		}
	}
	missing = true
	for _, formula := range []string{`MEDIAN($A$1:$A$10)`, `SUMPRODUCT(--($A$1:$A$10=8))`, `INDEX($A$1:$B$10,8,2)`, `VLOOKUP(9,$A$1:$B$10,2,0)`} {
		expr, _, why := CompileExpression("IFERROR("+formula+",0)", "Cases", nil)
		if why != "" {
			t.Fatal(why)
		}
		if _, notice, err := e.Eval(expr, 8, 3, nil); err != nil || !strings.Contains(notice, "没有保存") {
			t.Errorf("%s: unverified operand was swallowed: %q %v", formula, notice, err)
		}
	}
}

func TestBusinessRuleFormulasUseOriginalTypesAndDoNotMaskUnreadCells(t *testing.T) {
	e := NewEngine(context.Background(), false)
	e.ResetCell(1, 5, CellOperand{HasFormula: true, CacheMissing: true}, func(row, col int) (CellOperand, bool, error) {
		if row > 6 {
			return CellOperand{}, false, nil
		}
		if row == 6 {
			return CellOperand{HasFormula: true, CacheMissing: true}, true, nil
		}
		if row == 5 {
			return CellOperand{}, true, nil
		}
		if col == 3 {
			return CellOperand{Type: "s", Raw: []string{"x?", "xy", "green", "X?"}[row-1]}, true, nil
		}
		raw := []string{"-3", "-1", "-1", "-5"}[row-1]
		if col == 2 {
			raw = fmt.Sprint(row)
		}
		return CellOperand{Raw: raw}, true, nil
	})
	for _, formula := range []string{
		`AVERAGEIF(A1:A5,"<0")=-2.5`, `AVERAGEIFS(A1:A5,B1:B5,">1",B1:B5,"<4")=-1`,
		`MAXIFS(A1:A5,B1:B5,">0")=-1`, `MINIFS(A1:A5,B1:B5,"<=2")=-3`, `MAXIFS(A1:A5,B1:B5,">4")=0`,
		`IFERROR(AVERAGEIF(A1:A5,">0"),8)=8`, `ISERROR(MINIFS(A1:A4,B1:B3,1))`,
		`CHOOSE(2,1/0,6)=6`, `SWITCH(3,1,10,2,20,30)=30`, `ISNA(SWITCH(5,1,1))`,
		`CEILING(-1.3,1)=-1`, `CEILING(5,0)=0`, `HOUR(TIME(26,5,1))=2`, `MINUTE(TIME(1,13,2))=13`, `SECOND(10/86400)=10`,
		`WEEKNUM(DATE(2026,1,5),2)=2`, `ISOWEEKNUM(DATE(2021,1,1))=53`, `ISERROR(WEEKNUM(1,4))`,
		`AND(ISFORMULA(E1),ISFORMULA(A6),NOT(ISFORMULA(B1)))`,
		`_xlfn.XLOOKUP(-1,A1:A4,B1:B4)=2`, `XLOOKUP(-1,A1:A4,B1:B4,,0,-1)=3`,
		`XLOOKUP(3.1,B1:B4,A1:A4,,-1)=-1`, `XLOOKUP("gr*",C1:C4,B1:B4,0,2)=3`,
		`XMATCH("x?",C1:C4,0,-1)=4`, `XMATCH(2.2,B1:B4,1)=3`, `XLOOKUP(0,B1:B4,A1:A4,"没找到")="没找到"`,
	} {
		expr, _, why := CompileExpression(formula, "Rules", nil)
		if why != "" {
			t.Errorf("%s: %s", formula, why)
			continue
		}
		v, notice, err := e.Eval(expr, 1, 5, nil)
		if err != nil || notice != "" || v.Kind != "boolean" || !v.Boolean {
			t.Errorf("%s: %v %q %v", formula, v, notice, err)
		}
	}
	for _, formula := range []string{`ISFORMULA(A7)`, `XMATCH(7,B1:B6)`, `XLOOKUP(4,B1:B4,A3:A6)`, `AVERAGEIF(A1:A6,"<0")`, `MAXIFS(A1:A6,B1:B6,">0")`} {
		expr, _, why := CompileExpression("IFERROR("+formula+",0)", "Rules", nil)
		if why != "" {
			t.Fatal(why)
		}
		if _, notice, err := e.Eval(expr, 1, 5, nil); err != nil || notice == "" {
			t.Errorf("unknown reference silently defaulted in %s: %q %v", formula, notice, err)
		}
	}
}
