package searchdsl

import "testing"

func TestNumericParserRejectsNonDecimalAndExtremeExponents(t *testing.T) {
	for _, bad := range []string{
		"1p10000000",
		"1P10000000",
		"1e1000000",
		"1E-999",
		"0X10",
		"0x10",
		"0b1010",
		"0o77",
		"1_000",
		"1/3",
	} {
		if r, ok := numeric(bad); ok {
			t.Errorf("numeric(%q) unexpectedly accepted %v", bad, r)
		}
	}
	for _, good := range []string{"0", "-42.5", "+1.5e2", ".25E-2", "1e308", "-1e-308"} {
		if _, ok := numeric(good); !ok {
			t.Errorf("numeric(%q) unexpectedly rejected", good)
		}
	}
	q, err := Parse(`A >= 1.5e2 AND B >= 2025-01-01`)
	if err != nil {
		t.Fatal(err)
	}
	s := NewSchema(map[int]string{1: "A", 2: "B"}, 2)
	row := Row{
		Sheet: "S1",
		Cells: map[int]Cell{
			1: {Column: 1, Raw: "150", Display: "150", Numeric: true},
			2: {Column: 2, Raw: "2025-06-01", Display: "2025-06-01"},
		},
	}
	if !q.Matches(row, s) {
		t.Fatal("pre-parsed numeric/date query did not match valid row")
	}
}
