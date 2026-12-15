package searchdsl

import (
	"math/big"
	"strings"
	"testing"
)

func TestValidDecimalAndFastNumericParity(t *testing.T) {
	samples := []string{
		"0", "-0", "+0", "0.0", "-0.00", ".5", "5.", "123456.789",
		"9007199254740992", "9007199254740993", "9007199254740994",
		"9007199254740993.125", "9007199254740993.126",
		"1e10", "1E-10", "-2.5e+308", "2.5e-308", "1.7976931348623157e308",
		"1.8e308", "1e309", "1e-309", "1e1000",
		"", "+", "-", ".", "e5", "1e", "1e+", "abc", "NaN", "Inf", "+Inf", "1_000", "0x1p2",
		strings.Repeat("9", 129),
	}
	for _, s := range samples {
		gotRat, gotOK := numeric(s)
		wantRat, wantOK := refNumeric(s)
		if gotOK != wantOK {
			t.Fatalf("numeric(%q) ok=%v want=%v", s, gotOK, wantOK)
		}
		if gotOK && gotRat.Cmp(wantRat) != 0 {
			t.Fatalf("numeric(%q) rat=%v want=%v", s, gotRat, wantRat)
		}
	}

	// Verify fast float64 pre-check matches exact rational comparison on ties and extremes.
	schema := NewSchema(map[int]string{1: "Amount"}, 1)
	queries := []string{
		"A=9007199254740993",
		"A!=9007199254740993",
		"A>9007199254740992",
		"A>=9007199254740993",
		"A<9007199254740993",
		"A<=9007199254740992",
		"A BETWEEN 9007199254740992 AND 9007199254740993",
		"A=0",
		"A>1.7976931348623157e308",
		"A=1.8e308",
		"A IN (9007199254740993, -0, 1.8e308)",
	}
	cellRaws := []string{"9007199254740992", "9007199254740993", "9007199254740994", "0", "-0.0", "1.7976931348623157e308", "1.8e308", "1e309", "notnum"}
	for _, qStr := range queries {
		q, err := Parse(qStr)
		if err != nil {
			t.Fatalf("Parse(%q): %v", qStr, err)
		}
		for _, raw := range cellRaws {
			row := Row{Sheet: "S", Cells: map[int]Cell{1: {Column: 1, Raw: raw, Display: raw, Numeric: true}}}
			got := q.Matches(row, schema)
			want := evalExactNumericQuery(t, qStr, raw)
			if got != want {
				t.Fatalf("query=%q raw=%q got=%v want=%v", qStr, raw, got, want)
			}
		}
	}
}

func refNumeric(s string) (*big.Rat, bool) {
	s = strings.TrimSpace(s)
	if len(s) == 0 || len(s) > 128 {
		return nil, false
	}
	if !validDecimalString(s) {
		return nil, false
	}
	r, ok := new(big.Rat).SetString(s)
	return r, ok
}

func evalExactNumericQuery(t *testing.T, qStr, raw string) bool {
	t.Helper()
	val, ok := numeric(raw)
	if !ok {
		return false
	}
	mustRat := func(s string) *big.Rat {
		r, ok := numeric(s)
		if !ok {
			t.Fatal(s)
		}
		return r
	}
	switch qStr {
	case "A=9007199254740993":
		return val.Cmp(mustRat("9007199254740993")) == 0
	case "A!=9007199254740993":
		return val.Cmp(mustRat("9007199254740993")) != 0
	case "A>9007199254740992":
		return val.Cmp(mustRat("9007199254740992")) > 0
	case "A>=9007199254740993":
		return val.Cmp(mustRat("9007199254740993")) >= 0
	case "A<9007199254740993":
		return val.Cmp(mustRat("9007199254740993")) < 0
	case "A<=9007199254740992":
		return val.Cmp(mustRat("9007199254740992")) <= 0
	case "A BETWEEN 9007199254740992 AND 9007199254740993":
		return val.Cmp(mustRat("9007199254740992")) >= 0 && val.Cmp(mustRat("9007199254740993")) <= 0
	case "A=0":
		return val.Cmp(mustRat("0")) == 0
	case "A>1.7976931348623157e308":
		return val.Cmp(mustRat("1.7976931348623157e308")) > 0
	case "A=1.8e308":
		return val.Cmp(mustRat("1.8e308")) == 0
	case "A IN (9007199254740993, -0, 1.8e308)":
		return val.Cmp(mustRat("9007199254740993")) == 0 || val.Cmp(mustRat("0")) == 0 || val.Cmp(mustRat("1.8e308")) == 0
	}
	t.Fatalf("unhandled query %q", qStr)
	return false
}

func TestSearchDSLContainsFoldUnicode(t *testing.T) {
	schema := NewSchema(map[int]string{1: "Note"}, 1)
	cases := []struct {
		query string
		val   string
		want  bool
	}{
		{`A:needle`, "费用报销 NeEdLe-XYZ", true},
		{`A:kelvin`, "温度 KELVIN 测试", true},
		{`A:istanbul`, "城市 İstanbul", true},
		{`kelvin`, "温度 Kelvin", true},
		{`-作废`, "正常单据", true},
		{`-作废`, "已作废单据", false},
		{`A:sigma`, "Greek Σ", false},
		{`A:σ`, "Greek Σ", true},
	}
	for _, tc := range cases {
		q, err := Parse(tc.query)
		if err != nil {
			t.Fatalf("Parse(%q): %v", tc.query, err)
		}
		row := Row{Sheet: "S", Cells: map[int]Cell{1: {Column: 1, Display: tc.val, Raw: tc.val}}}
		if got := q.Matches(row, schema); got != tc.want {
			t.Fatalf("query=%q val=%q got=%v want=%v", tc.query, tc.val, got, tc.want)
		}
	}
}

func TestBoundQueryUsesItsOwnSheetAndPreservesComparisonKinds(t *testing.T) {
	first := NewSchema(map[int]string{1: "单位", 2: "编号"}, 2)
	second := NewSchema(map[int]string{2: "单位", 1: "编号"}, 2)
	q, err := Parse(`[单位] IN ("K","σ","ſ","ABC","",01,1.2,9007199254740993) AND NOT [编号] IS EMPTY`)
	if err != nil {
		t.Fatal(err)
	}
	a, err := q.Bind(first)
	if err != nil {
		t.Fatal(err)
	}
	b, err := q.Bind(second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.Bind(NewSchema(nil, 2)); err == nil {
		t.Fatal("missing header accepted")
	}
	for _, v := range []struct {
		cell  Cell
		match bool
	}{
		{Cell{Display: "K", Raw: "K"}, true}, {Cell{Display: "ς", Raw: "ς"}, true}, {Cell{Display: "S", Raw: "S"}, true},
		{Cell{Display: "different", Raw: "aBc"}, true}, {Cell{}, true}, {Cell{Display: "1", Raw: "1"}, false},
		{Cell{Numeric: true, Display: "1", Raw: "1"}, true}, {Cell{Numeric: true, Display: "1", Raw: "9007199254740992"}, false},
		{Cell{Numeric: true, Display: "1", Raw: "9007199254740993.0"}, true},
	} {
		row := Row{Cells: map[int]Cell{1: v.cell, 2: {Display: "ZZ", Raw: "ZZ"}}}
		if a(row) != v.match || b(row) || q.Matches(row, first) != v.match {
			t.Fatalf("wrong comparison %+v", v)
		}
	}
	dateQuery, err := Parse(`A IN (a,b,c,d,e,f,g,2024-09-01)`)
	if err != nil {
		t.Fatal(err)
	}
	if !dateQuery.Matches(Row{Cells: map[int]Cell{1: {Display: " 2024-09-01 ", Raw: "45536"}}}, first) {
		t.Fatal("date comparison was treated as label equality")
	}
}
