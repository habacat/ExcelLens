package analysis

import (
	"context"
	"errors"
	"math/big"
	"strconv"
	"strings"
	"testing"
	"time"
)

func primeFractionRows(count int) ([]Record, *big.Rat) {
	primes := make([]int64, 0, count)
	rows := make([]Record, 0, count)
	product := big.NewInt(1)
	for p := int64(2); len(rows) < count; p++ {
		if !big.NewInt(p).ProbablyPrime(0) {
			continue
		}
		primes = append(primes, p)
		product.Mul(product, big.NewInt(p))
		rows = append(rows, Record{Number: len(rows) + 2, Values: map[string]Value{"C3": {Text: "1/" + strconv.FormatInt(p, 10), Numeric: true}}})
	}
	// Independent oracle: use the product of coprime denominators directly.
	sum := new(big.Int)
	for _, p := range primes {
		sum.Add(sum, new(big.Int).Quo(product, big.NewInt(p)))
	}
	return rows, new(big.Rat).SetFrac(sum, product)
}

func TestRationalDistinctDenominators(t *testing.T) {
	rows, want := primeFractionRows(900)
	q := Query{Source: "wb:test", Value: "C3", Aggregate: "sum"}
	got, err := Run(t.Context(), q, sampleFields(), testScan(rows), nil)
	if err != nil || got.Grand.Exact != want.RatString() || got.Grand.Count != int64(len(rows)) {
		t.Fatalf("sum differs, bytes=%d, count=%d, err=%v", len(got.Grand.Exact), got.Grand.Count, err)
	}
	t.Logf("exact bytes=%d denominator bits=%d", len(got.Grand.Exact), want.Denom().BitLen())
}

func TestRationalCalculatedColumnChain(t *testing.T) {
	rows := []Record{{Number: 2, Values: map[string]Value{"C3": {Text: "1e300", Numeric: true}}}}
	q := Query{Source: "wb:test", Transforms: []Transform{
		{ID: "D_square", Name: "square", Op: "expr", Arg: "[C3]*[C3]"},
		{ID: "D_third", Name: "third", Op: "divide", Source: "D_square", Arg: "3"},
		{ID: "D_restore", Name: "restore", Op: "multiply", Source: "D_third", Arg: "3"},
		{ID: "D_unit", Name: "unit", Op: "expr", Arg: "[D_restore]/[D_square]"},
	}, Metrics: []Metric{{Field: "D_square", Aggregate: "sum"}, {Field: "D_third", Aggregate: "sum"}, {Field: "D_restore", Aggregate: "sum"}, {Field: "D_unit", Aggregate: "sum"}}}
	check := func() {
		t.Helper()
		got, err := Run(t.Context(), q, sampleFields(), testScan(rows), nil)
		if err != nil {
			t.Fatal(err)
		}
		n := "1" + strings.Repeat("0", 600)
		if len(got.MetricGrand) != 4 {
			t.Fatalf("metrics=%d", len(got.MetricGrand))
		}
		for i, want := range []string{n, n + "/3", n, "1"} {
			cell := got.MetricGrand[i]
			if cell.Exact != want || cell.Count != 1 {
				t.Fatalf("metric %d: exact bytes=%d want=%d count=%d conversionFailures=%d invalidNumbers=%d", i, len(cell.Exact), len(want), cell.Count, got.InvalidConversions, got.InvalidNumbers)
			}
		}
	}
	check()
	q.Filters = []Filter{{Field: "D_third", Op: "gt", Value: "1e300"}}
	q.Having = []Filter{{Field: "M0", Op: "gt", Value: "1e300"}}
	check()
	if _, ok := AccountingDecimal("1" + strings.Repeat("0", 512)); ok {
		t.Fatal("source input bound changed")
	}
}

func TestRationalCancelDuringAggregation(t *testing.T) {
	rows, _ := primeFractionRows(1000)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var at time.Time
	visited := 0
	scan := func(_ context.Context, _ []string, visit func(Record) error) error {
		for _, rec := range rows {
			if visited == 513 {
				at = time.Now()
				cancel()
			}
			visited++
			if err := visit(rec); err != nil {
				return err
			}
		}
		return nil
	}
	got, err := Run(ctx, Query{Source: "wb:test", Value: "C3", Aggregate: "sum"}, sampleFields(), scan, nil)
	t.Logf("callbacks after cancel=%d observed latency=%s", visited-513, time.Since(at))
	if !errors.Is(err, context.Canceled) || got.Grand.Exact != "" || visited > 514 {
		t.Fatalf("callbacks=%d error=%v", visited, err)
	}
}

func TestRationalLimitAcrossBucketsAndCalculatedColumns(t *testing.T) {
	rows, want := primeFractionRows(1200)
	if want.Denom().BitLen() <= maxRationalBits {
		t.Fatal("fixture does not cross the rational limit")
	}
	for i, row := range rows {
		row.Values["C1"] = Value{Text: strconv.Itoa(i % 2)}
	}
	for _, dims := range [][]string{nil, {"C1"}} {
		q := Query{Source: "wb:test", Rows: dims, Value: "C3", Aggregate: "sum"}
		got, err := Run(t.Context(), q, sampleFields(), testScan(rows), nil)
		if !errors.Is(err, errRationalLimit) || got.Grand.Exact != "" {
			t.Fatalf("dims=%v, grand=%q, error=%v", dims, got.Grand.Exact, err)
		}
	}
	// Both components are measured after reduction. The exact boundary can
	// still be multiplied and divided without changing the originating cell.
	limit := new(big.Int).Lsh(big.NewInt(1), maxRationalBits-1)
	for _, n := range []*big.Rat{new(big.Rat).SetInt(limit), new(big.Rat).SetFrac(big.NewInt(1), limit)} {
		v, err := calculatedNumber(n)
		if err != nil {
			t.Fatal(err)
		}
		op := "multiply"
		if !n.IsInt() {
			op = "divide"
		}
		row := Record{Values: map[string]Value{"C3": v}}
		q := Query{Source: "wb:test", Transforms: []Transform{{ID: "D_big", Name: "double", Op: op, Source: "C3", Arg: "2"}}, Value: "D_big", Aggregate: "sum"}
		if _, err := Run(t.Context(), q, sampleFields(), testScan([]Record{row}), nil); !errors.Is(err, errRationalLimit) {
			t.Fatalf("%s: %v", op, err)
		}
		if v.exact.Num().BitLen() > maxRationalBits || v.exact.Denom().BitLen() > maxRationalBits {
			t.Fatal("transform modified the input")
		}
		q.Transforms = nil
		q.Value, q.Aggregate = "", ""
		q.Metrics = []Metric{{Aggregate: "formula", Formula: "SUM([C3])*SUM([C3])"}}
		if _, err := Run(t.Context(), q, sampleFields(), testScan([]Record{row}), nil); !errors.Is(err, errRationalLimit) {
			t.Fatalf("aggregate formula: %v", err)
		}
	}
}

func TestRationalStorageBudget(t *testing.T) {
	value := new(big.Rat).SetInt(new(big.Int).Lsh(big.NewInt(1), maxRationalBits-1))
	memory := &queryMemory{used: queryMemoryLimit - 100}
	var samples accumulator
	if err := samples.addSample(value, memory); !errors.Is(err, errQueryMemory) || len(samples.samples) != 0 || memory.samples != 0 {
		t.Fatalf("sample admitted without budget: %v", err)
	}
	target := make([]accumulator, 1)
	needs := []metricNeeds{{number: true, sum: true}}
	used := 0
	err := mergeMetrics(t.Context(), target, []accumulator{{sum: value}}, needs, &used, memory)
	if !errors.Is(err, errQueryMemory) || memory.used != queryMemoryLimit-100 {
		t.Fatalf("subtotal budget: %d, %v", memory.used, err)
	}
}

func BenchmarkRationalDistinctDenominators(b *testing.B) {
	for _, n := range []int{128, 900} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			rows, want := primeFractionRows(n)
			scan := testScan(rows)
			q := Query{Source: "wb:test", Value: "C3", Aggregate: "sum"}
			exact := want.RatString()
			b.ReportAllocs()
			for b.Loop() {
				r, err := Run(b.Context(), q, sampleFields(), scan, nil)
				if err != nil || r.Grand.Exact != exact {
					b.Fatal(err)
				}
			}
		})
	}
}
