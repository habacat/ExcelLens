package calculator

import (
	"context"
	"errors"
	"math"
	"math/big"
	"strings"
	"testing"
	"time"
)

func TestAuditCalculatorPanicsAndSemantics(t *testing.T) {
	// 1. TEXTBEFORE / TEXTAFTER case-insensitive with multi-byte fold expansion ('İ', 'K') must not panic.
	for _, tc := range []struct{ expr, want string }{
		{`=TEXTBEFORE("İfoo", "foo", 1, 1)`, "İ"},
		{`=TEXTAFTER("İfoo", "FOO", 1, 1)`, ""},
		{`=TEXTAFTER("aKb", "k", 1, 1)`, "b"},
		{`=TEXTBEFORE("aKb", "K", 1, 1)`, "a"},
		{`=TEXT(45000, "yyyy-mm-ddK")`, "2023-03-15K"},
		{`=DROP({1,2;3,4}, , 1)`, "2\n4"},
		{`=TAKE({1,2;3,4}, -9223372036854775808)`, "1\t2\n3\t4"},
	} {
		got, err := Formula(context.Background(), tc.expr, nil)
		if err != nil {
			t.Fatalf("%s failed: %v", tc.expr, err)
		}
		if got.Exact != tc.want {
			t.Errorf("%s = %q, want %q", tc.expr, got.Exact, tc.want)
		}
	}

	// 2. WorksheetFormula TODAY() returns current year rather than zero-time year 1.
	parsed, err := ParseEditableFormula(context.Background(), "=TODAY()", nil)
	if err != nil {
		t.Fatal(err)
	}
	wf := parsed.BindWorksheet("Sheet1", 1, 1, false, nil)
	val, err := wf.Evaluate(context.Background(), nil)
	if err != nil {
		t.Fatalf("WorksheetFormula TODAY() failed: %v", err)
	}
	yearExpr, err := ParseEditableFormula(context.Background(), "=YEAR(TODAY())", nil)
	if err != nil {
		t.Fatal(err)
	}
	yearVal, err := yearExpr.BindWorksheet("Sheet1", 1, 1, false, nil).Evaluate(context.Background(), nil)
	if err != nil || yearVal.Number == nil || yearVal.Number.Num().Int64() != int64(time.Now().Year()) {
		t.Fatalf("WorksheetFormula YEAR(TODAY()) got %+v (TODAY=%+v) err=%v, want %d", yearVal, val, err, time.Now().Year())
	}

	// 3. IFERROR / ISERROR / ISNA must never swallow ErrWorksheetPending or context cancellation.
	pendingResolve := func(string, string, string) (RangeValue, error) {
		return RangeValue{}, ErrWorksheetPending
	}
	for _, expr := range []string{`=IFERROR(A1, "fallback")`, `=IFNA(A1, "fallback")`, `=ISERROR(A1)`, `=ISNA(A1)`, `=ISNUMBER(A1)`} {
		p, err := ParseEditableFormula(context.Background(), expr, nil)
		if err != nil {
			t.Fatal(err)
		}
		_, err = p.BindWorksheet("Sheet1", 1, 1, false, nil).Evaluate(context.Background(), pendingResolve)
		if !errors.Is(err, ErrWorksheetPending) {
			t.Errorf("%s swallowed ErrWorksheetPending: got %v", expr, err)
		}
	}

	// 4. COUNTIF with numeric or text inequalities must not count blank cells.
	blankRange := func(string, string, string) (RangeValue, error) {
		vals := []FormulaValue{BlankValue(), NumberValue(big.NewRat(3, 1)), TextValue("abc")}
		return RangeValue{
			Rows: 3, Cols: 1, Ordered: true,
			Load: func() ([]FormulaValue, error) { return vals, nil },
		}, nil
	}
	for _, tc := range []struct{ expr, want string }{
		{`=COUNTIF(A1:A3, "<5")`, "1"},
		{`=COUNTIF(A1:A3, "<z")`, "1"},
		{`=COUNTIF(A1:A3, "")`, "1"},
	} {
		got, err := Formula(context.Background(), tc.expr, blankRange)
		if err != nil || got.Exact != tc.want {
			t.Errorf("%s got=%q err=%v, want %q", tc.expr, got.Exact, err, tc.want)
		}
	}

	// 5. DOLLARDE rejects non-finite denominator (exact rational > float64 max) instead of returning 0.
	if _, err := Formula(context.Background(), `=DOLLARDE(1.02, 1e200*1e200)`, nil); err == nil || !strings.Contains(err.Error(), "#NUM!") {
		t.Fatalf("DOLLARDE with non-finite denominator returned err=%v, want #NUM!", err)
	}

	// 6. EDATE in 1904 mode rejects dates before 1904-01-01.
	e := &formulaEval{ctx: context.Background(), date1904: true, now: time.Now()}
	if _, _, err := e.serialTime(NumberValue(big.NewRat(-1, 1))); err == nil {
		t.Fatal("negative serial accepted")
	}
	if _, _, err := e.serialTime(NumberValue(big.NewRat(math.MaxInt32, 1))); err == nil {
		t.Fatal("out-of-range serial accepted")
	}
}
