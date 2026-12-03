package conditional

import (
	"bytes"
	"context"
	"fmt"
	"math/big"
	"path/filepath"
	"testing"

	"excellens/internal/excelformula"
)

func TestGroupBufferAndDiskUseSourceOrderedV1Records(t *testing.T) {
	for _, tc := range []struct {
		name  string
		limit int
	}{{"buffered", 1 << 20}, {"spill", 220}} {
		t.Run(tc.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "groups.db")
			key := Tuple([]string{"source"})
			want := new(big.Rat)
			terms := []*big.Rat{big.NewRat(10000000000000000, 1), big.NewRat(1, 1), big.NewRat(-10000000000000000, 1), big.NewRat(1, 10), big.NewRat(1, 8)}
			idx, _, err := Open(context.Background(), file, "source-ordered", 3, func(w *Writer) error {
				w.groupLimit = tc.limit
				for i, term := range terms {
					if err := w.nextRow(); err != nil {
						return err
					}
					if !excelformula.AddFloat(want, term) {
						t.Fatal("invalid fixture")
					}
					if err := w.addGroup(0, key, i+1, 1, Value{Number: term}); err != nil {
						return err
					}
					if err := w.putFirstMatch(1, key, i+1); err != nil {
						return err
					}
					if err := w.addGroup(2, key, i+1, 1, Value{Number: term}); err != nil {
						return err
					}
				}
				if err := w.addGroup(2, key, 6, 1, Value{Fault: "#N/A"}); err != nil {
					return err
				}
				return w.addGroup(2, key, 7, 1, Value{Fault: "uncached formula", Unknown: true})
			})
			if err != nil {
				t.Fatal(err)
			}
			defer idx.Close()
			got, err := idx.Lookup(0, key, false)
			if err != nil || got.First != 1 || got.Count != len(terms) || got.Number == nil || got.Number.Cmp(want) != 0 {
				t.Fatal(got, err)
			}
			raw := idx.tx.Bucket(bucketID(0)).Bucket([]byte("values")).Get(key)
			if !bytes.Equal(raw, encode(Result{Count: len(terms), First: 1, Value: Value{Number: want}})) {
				t.Fatal("v1 representation changed")
			}
			match, err := idx.Lookup(1, key, true)
			if err != nil || match.First != 1 {
				t.Fatal(match, err)
			}
			missing, err := idx.Lookup(2, key, false)
			if err != nil || !missing.Unknown || missing.Fault != "uncached formula" || missing.Count != 7 {
				t.Fatal(missing, err)
			}
		})
	}
}

func TestAppendLookupKeyPartParityAndZeroAlloc(t *testing.T) {
	dec := func(raw string) EvalValue {
		d, ok := ParseDecimal(raw)
		if !ok {
			t.Fatalf("ParseDecimal(%q) failed", raw)
		}
		return NumberValue(d)
	}
	values := []EvalValue{
		BlankValue(),
		IntValue(0),
		IntValue(42),
		IntValue(-9007199254740993),
		dec("12.3400"),
		dec("-0.005e2"),
		dec("9007199254740993.31"),
		BoolValue(true),
		BoolValue(false),
		ErrorValue("#DIV/0!"),
		ErrorValue("#N/A"),
		TextValue(""),
		TextValue("K000123"),
		TextValue("abcXYZ"),
		TextValue("北京市朝阳区"),
		TextValue("=abc"),
		TextValue("=北京市"),
		TextValue("="),
		TextValue("=123.45"),
		TextValue("= 0042 "),
		TextValue("123.45"),
		TextValue("TRUE"),
		TextValue("false"),
		TextValue("=true"),
		TextValue("=FALSE"),
		TextValue("FAL\u017FE"),
		TextValue("=FAL\u017FE"),
		TextValue("<10"),
		TextValue(">5"),
		TextValue("<>0"),
		TextValue("=#N/A"),
		TextValue("#REF!"),
		TextValue("a*b"),
		TextValue("a?b"),
		TextValue("a~b"),
		TextValue("=a*b"),
		FloatResult(12.5),
		{Kind: "number", Rat: big.NewRat(1, 3)},
	}
	for _, match := range []bool{false, true} {
		for i, v := range values {
			lk, wantOK := LookupKey(v, match)
			var want []byte
			if wantOK {
				want = AppendTuple(nil, []string{lk})
			}
			got, gotOK := AppendLookupKeyPart(nil, v, match)
			if gotOK != wantOK {
				t.Fatalf("case %d match=%v (%+v): ok=%v, want %v", i, match, v, gotOK, wantOK)
			}
			if gotOK && !bytes.Equal(got, want) {
				t.Fatalf("case %d match=%v (%+v): got %q, want %q", i, match, v, got, want)
			}
		}
	}

	// Explicitly verify Unicode long-s folding ("FAL\u017FE" and "=FAL\u017FE")
	// maps to boolean FALSE in both LookupKey+AppendTuple and AppendLookupKeyPart.
	wantFalse := AppendTuple(nil, []string{"b0"})
	for _, raw := range []string{"FAL\u017FE", "=FAL\u017FE"} {
		v := TextValue(raw)
		lk, ok1 := LookupKey(v, false)
		got1 := AppendTuple(nil, []string{lk})
		got2, ok2 := AppendLookupKeyPart(nil, v, false)
		if !ok1 || !ok2 || !bytes.Equal(got1, wantFalse) || !bytes.Equal(got2, wantFalse) {
			t.Fatalf("long-s false parity for %q: LookupKey=(%q,%v) AppendLookupKeyPart=(%q,%v), want %q", raw, got1, ok1, got2, ok2, wantFalse)
		}
	}

	// Verify 0 allocs on pre-allocated buffer for common lookup types.
	scratch := make([]byte, 0, 64)
	for _, v := range []EvalValue{TextValue("K000123"), TextValue("=ABC"), IntValue(42), BoolValue(true), BlankValue()} {
		allocs := testing.AllocsPerRun(100, func() {
			var ok bool
			scratch, ok = AppendLookupKeyPart(scratch[:0], v, false)
			if !ok {
				t.Fatalf("unexpected !ok for %+v", v)
			}
		})
		if allocs != 0 {
			t.Fatalf("AppendLookupKeyPart(%+v) allocated %.0f times, want 0", v, allocs)
		}
	}
}

func TestGroupTableResizeAndSpillParity(t *testing.T) {
	ctx := context.Background()
	const distinct = 600
	buildWithLimit := func(limit int) *Index {
		file := filepath.Join(t.TempDir(), fmt.Sprintf("gt-%d.db", limit))
		idx, _, err := Open(ctx, file, "gt-parity", 2, func(w *Writer) error {
			w.groupLimit = limit
			for rep := 0; rep < 3; rep++ {
				for i := 0; i < distinct; i++ {
					if err := w.nextRow(); err != nil {
						return err
					}
					row := rep*distinct + i + 1
					key := Tuple([]string{fmt.Sprintf("tK%04d", i)})
					term := float64(i%17) + 0.125*float64(rep+1)
					fault := ""
					unknown := false
					if i == 7 && rep == 1 {
						fault = "#DIV/0!"
					}
					if i == 7 && rep == 2 {
						fault = "uncached"
						unknown = true
					}
					if err := w.addGroupFloat(0, key, row, 1, term, true, fault, unknown); err != nil {
						return err
					}
					if err := w.putFirstMatch(1, key, row); err != nil {
						return err
					}
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return idx
	}

	buffered := buildWithLimit(8 << 20)
	defer buffered.Close()
	spilled := buildWithLimit(8 << 10)
	defer spilled.Close()

	for i := 0; i < distinct; i++ {
		key := Tuple([]string{fmt.Sprintf("tK%04d", i)})
		a, err := buffered.LookupFloat(0, key, false)
		if err != nil {
			t.Fatal(err)
		}
		b, err := spilled.LookupFloat(0, key, false)
		if err != nil {
			t.Fatal(err)
		}
		if a != b {
			t.Fatalf("group %d mismatch: buffered=%+v spilled=%+v", i, a, b)
		}
		ma, err := buffered.LookupFloat(1, key, true)
		if err != nil {
			t.Fatal(err)
		}
		mb, err := spilled.LookupFloat(1, key, true)
		if err != nil {
			t.Fatal(err)
		}
		if ma != mb || ma.First != i+1 {
			t.Fatalf("match %d mismatch: buffered=%+v spilled=%+v", i, ma, mb)
		}
	}
	// Missing key & empty key cursor safety checks.
	if res, err := buffered.LookupFloat(0, Tuple([]string{"tMISSING"}), false); err != nil || res.Count != 0 || res.First != 0 {
		t.Fatalf("missing key lookup = (%+v, %v)", res, err)
	}
	if res, err := buffered.LookupFloat(0, []byte{}, false); err != nil || res.Count != 0 {
		t.Fatalf("empty key lookup = (%+v, %v)", res, err)
	}
}
