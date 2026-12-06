package calculator

import (
	"context"
	"math/big"
	"testing"
)

func TestAuditR3DatesSearchTextsplitUniqueOffsetAndStructureRefs(t *testing.T) {
	ctx := context.Background()

	// 1. 1900 date serial 0..60 in WORKDAY, NETWORKDAYS, and TEXT.
	// Serial 59 = 1900-02-28 (Tue), 60 = 1900-02-29 (Wed), 61 = 1900-03-01 (Thu): all 3 are working days!
	cases := []struct {
		expr string
		want string
	}{
		{`=NETWORKDAYS(59, 61)`, `3`},
		{`=WORKDAY(59, 1)`, `60`},
		{`=WORKDAY(61, -1)`, `60`},
		{`=TEXT(0, "yyyy-mm-dd")`, `1900-01-00`},
		{`=TEXT(60, "yyyy-mm-dd ddd")`, `1900-02-29 Wed`},
		{`=TEXT(1, "ddd")`, `Sun`},
		// 2. SEARCH on "ß" preserves 1-to-1 rune offsets instead of expanding "ß" -> "SS".
		{`=SEARCH("b", "aßb")`, `3`},
		// 3. Case-insensitive TEXTSPLIT with multi-byte Kelvin sign 'K' matching 'k'.
		{`=COUNTA(TEXTSPLIT("aKb", "k", , FALSE, 1))`, `2`},
		// 4. Scalar formula wrapping dynamic array function (SUM(UNIQUE(A1:A3))) must NOT apply @ implicit intersection.
		{`=SUM(UNIQUE(A1:A3))`, `30`},
	}
	resolve := func(_, start, end string) (RangeValue, error) {
		if start == "A1" && end == "A3" {
			vals := []FormulaValue{
				NumberValue(big.NewRat(10, 1)),
				NumberValue(big.NewRat(10, 1)),
				NumberValue(big.NewRat(20, 1)),
			}
			return RangeValue{
				Rows: 3, Cols: 1, FirstRow: 1, FirstCol: 1,
				At: func(i int) (FormulaValue, error) { return vals[i], nil },
				Visit: func(emit func(int, FormulaValue) error) error {
					for i, v := range vals {
						if err := emit(i, v); err != nil {
							return err
						}
					}
					return nil
				},
			}, nil
		}
		return RangeValue{}, nil
	}
	for _, tc := range cases {
		res, err := Formula(ctx, tc.expr, resolve)
		if err != nil {
			t.Fatalf("%s failed: %v", tc.expr, err)
		}
		if res.Value != tc.want {
			t.Fatalf("%s = %q, want %q", tc.expr, res.Value, tc.want)
		}
	}

	// 5. WorksheetFormula bind (scalar=true at B1) preserves range argument for UNIQUE inside SUM (30, not @A1=10).
	parsedWF, err := ParseLocalFormula(ctx, "SUM(UNIQUE(A1:A3))", func(string) bool { return true }, nil)
	if err != nil {
		t.Fatal(err)
	}
	wf := parsedWF.BindWorksheet("Sheet1", 1, 2, false, func(string) WorksheetName { return WorksheetName{} })
	val, err := wf.Evaluate(ctx, resolve)
	if err != nil || val.Kind != "number" || val.Number.Cmp(big.NewRat(30, 1)) != 0 {
		t.Fatalf("WorksheetFormula =SUM(UNIQUE(A1:A3)) got %+v, err=%v", val, err)
	}

	// 6. Multi-cell OFFSET must NOT be classified as scalar (MaySpill must be true / Scalar false).
	fSpill, err := ParseLocalFormula(ctx, "OFFSET(A1,0,0,2,1)", func(string) bool { return true }, nil)
	if err != nil || fSpill.Scalar {
		t.Fatalf("OFFSET(A1,0,0,2,1) should be non-scalar (MaySpill), got Scalar=%v err=%v", fSpill.Scalar, err)
	}
	fScalar, err := ParseLocalFormula(ctx, "OFFSET(A1,1,2)", func(string) bool { return true }, nil)
	if err != nil || !fScalar.Scalar {
		t.Fatalf("OFFSET(A1,1,2) should be scalar, got Scalar=%v err=%v", fScalar.Scalar, err)
	}

	// 7. RewriteReferences must reject quoted 3D or external workbook references.
	for _, bad := range []string{`SUM('Sheet1:Sheet3'!A1:A5)`, `'[Book.xlsx]Sheet1'!A1`} {
		if _, err := RewriteReferences(bad, func(sheet, qualifier, ref string) (string, error) {
			return qualifier + ref, nil
		}); err == nil {
			t.Fatalf("expected RewriteReferences to reject 3D/external reference %q", bad)
		}
	}
}
