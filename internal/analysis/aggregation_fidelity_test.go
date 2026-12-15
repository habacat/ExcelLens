package analysis

import (
	"context"
	"math/big"
	"math/rand"
	"reflect"
	"testing"
)

func TestRationalPivotFormattingKeepsOperandsAndExactFractions(t *testing.T) {
	for _, tc := range []struct{ input, exact string }{
		{"-30/42", "-5/7"}, {"123/40", "3.075"}, {"-1/200", "-0.005"},
		{"1/9223372036854775808", new(big.Rat).SetFrac(big.NewInt(1), new(big.Int).Lsh(big.NewInt(1), 63)).FloatString(63)},
		{"1/18446744073709551615", "1/18446744073709551615"},
		{"1/18446744073709551616", new(big.Rat).SetFrac(big.NewInt(1), new(big.Int).Lsh(big.NewInt(1), 64)).FloatString(64)},
	} {
		v, ok := new(big.Rat).SetString(tc.input)
		if !ok {
			t.Fatal(tc.input)
		}
		original := v.RatString()
		a := accumulator{sum: v, min: v, max: v, numericCount: 2}
		for _, metric := range []string{"sum", "average", "min", "max", "sum"} {
			got, err := a.result(t.Context(), metric, 4)
			if err != nil || got.Count != 2 || v.RatString() != original {
				t.Fatal(tc.input, metric, got, err)
			}
			if metric == "average" {
				avg, ok := new(big.Rat).SetString(got.Exact)
				if !ok || avg.Mul(avg, big.NewRat(2, 1)).Cmp(v) != 0 {
					t.Fatal(tc.input, got)
				}
			} else if got.Exact != tc.exact {
				t.Fatal(tc.input, metric, got)
			}
		}
	}
}

func TestPivotLabelsCompareValuesRatherThanEncodedKeyLengths(t *testing.T) {
	fields := []Field{{ID: "C1"}, {ID: "C2"}}
	rows := []Record{
		{Values: map[string]Value{"C1": {Text: "b"}, "C2": {Text: "x"}}},
		{Values: map[string]Value{"C1": {Text: "aa"}, "C2": {Text: "long"}}},
		{Values: map[string]Value{"C1": {Text: "aa"}, "C2": {Text: "z"}}},
		{Values: map[string]Value{"C1": {Text: ""}, "C2": {Text: "a"}}},
	}
	for _, order := range []string{"label_asc", "label_desc", "value_asc"} {
		q := Query{Source: "wb:s", Rows: []string{"C1", "C2"}, Aggregate: "count", Sort: order}
		got, err := Run(context.Background(), q, fields, testScan(rows), nil)
		if err != nil {
			t.Fatal(err)
		}
		want := [][]string{{"", "a"}, {"aa", "long"}, {"aa", "z"}, {"b", "x"}}
		if order == "label_desc" {
			for i, j := 0, len(want)-1; i < j; i, j = i+1, j-1 {
				want[i], want[j] = want[j], want[i]
			}
		}
		for i, row := range got.Rows {
			if !reflect.DeepEqual(row.Keys, want[i]) {
				t.Fatalf("%s: row %d got %v want %v", order, i, row.Keys, want[i])
			}
		}
	}
}

func TestMissingFormulaCacheCannotBecomeZeroOrDisappearInTransforms(t *testing.T) {
	fields := []Field{{ID: "C1"}}
	for _, op := range []string{"length", "abs", "multiply", "divide", "year", "number", "prefix"} {
		t.Run(op, func(t *testing.T) {
			rows := []Record{
				{Values: map[string]Value{"C1": {MissingCache: true}}},
				{Values: map[string]Value{"C1": {Text: "123", Numeric: true}}},
			}
			q := Query{Source: "wb:s", Aggregate: "count", Value: "D_one", Transforms: []Transform{{ID: "D_one", Source: "C1", Op: op, Arg: "2"}}}
			if op == "length" {
				q.Aggregate = "average"
			}
			if op == "year" {
				q.Transforms[0].Arg = ""
			}
			got, err := Run(context.Background(), q, fields, testScan(rows), nil)
			if err != nil {
				t.Fatal(err)
			}
			if got.MissingFormulaCaches != 1 {
				t.Fatalf("missing-cache evidence lost: %+v", got)
			}
			if op == "length" && got.Grand.Exact != "3" {
				t.Fatalf("unknown cache entered average: %+v", got.Grand)
			}
			values := map[string]Value{"C1": {MissingCache: true}}
			ApplyTransforms(values, q.Transforms)
			if !values["D_one"].MissingCache || values["D_one"].Text != "" {
				t.Fatal("manufactured a source value", values)
			}
		})
	}
}

func TestFailedNumericAndDatePartsTransformsRetainSourceEvidence(t *testing.T) {
	for _, tc := range []struct {
		op, arg, raw string
		numeric      bool
	}{
		{"multiply", "2", "not-a-number", false},
		{"divide", "0", "12.5", true},
		{"abs", "", "invalid", false},
		{"year", "", "2026-02-30", false},
	} {
		values := map[string]Value{"C1": {Text: tc.raw, Numeric: tc.numeric}}
		ApplyTransforms(values, []Transform{{ID: "D_one", Source: "C1", Op: tc.op, Arg: tc.arg}})
		out := values["D_one"]
		if out.Text != tc.raw || out.Numeric || !out.ConversionFailed {
			t.Fatalf("failure erased evidence: %+v -> %+v", tc, out)
		}
	}
}

func TestMissingCacheDiagnosticsCountSourceFieldsOnceAcrossMetrics(t *testing.T) {
	q := Query{Source: "wb:s", Metrics: []Metric{{Field: "C1", Aggregate: "count"}, {Field: "C1", Aggregate: "sum"}, {Field: "C1", Aggregate: "max"}}}
	got, err := Run(context.Background(), q, []Field{{ID: "C1"}}, testScan([]Record{{Values: map[string]Value{"C1": {MissingCache: true}}}}), nil)
	if err != nil || got.MissingFormulaCaches != 1 {
		t.Fatal(got, err)
	}
}

func TestFixedPivotDisplayMatchesIndependentRational(t *testing.T) {
	check := func(n ExactNum, precision int) {
		t.Helper()
		got := fixedCell(n, 17, precision)
		want, err := rationalCell(n.Rat(), 17, precision)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("%s precision %d: %+v want %+v, %v", n.ExactString(), precision, got, want, err)
		}
	}
	for _, raw := range []string{"0", "-0.0049", "-0.005", "-0.5", "0.005", "9.999999999999999999", "9999999999999.995", "170141183460469231731687303715884105727", "-170141183460469231731687303715884105728"} {
		n, ok := ParseExactNum(raw, false)
		if !ok || !n.IsFixed() {
			t.Fatal(raw)
		}
		for digits := -1; digits <= 11; digits++ {
			check(n, digits)
		}
	}
	rng := rand.New(rand.NewSource(20261215))
	for i := range 5000 {
		check(ExactNumFromFixed(rng.Uint64(), rng.Uint64(), uint8(i%19)), rng.Intn(13)-1)
	}
}
