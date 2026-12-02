package conditional

import (
	"bytes"
	"context"
	"errors"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"excellens/internal/excelformula"
	bolt "go.etcd.io/bbolt"
)

func TestParseExcelFloat64MatchesParseDecimalAndRat(t *testing.T) {
	cases := []string{
		// Valid integers and decimals
		"0", "-0", "+0", "0.0", "-0.000", "+0.0",
		"1", "-1", "+1", "2", "42", "-123.45", "+123.45",
		".5", "-.5", "+.5", "5.", "-5.", "+5.",
		"0.1", "0.2", "0.3", "0.000123000", "100.00", "100000000000000000000",
		"9007199254740991", "9007199254740992", "9007199254740993",
		"9007199254740994", "9007199254740995", "-9007199254740993",
		"100000000000000000001", "123456789012345678901234567890",
		// Exact tie-to-even rounding cases
		"9007199254740992.5", "9007199254740993.5", "9007199254740994.5",
		"1.00000000000000011102230246251565404236316680908203125",
		"1.00000000000000033306690738754696212708950042724609375",
		// Scientific notation and boundary exponents
		"1e0", "1E0", "1e+0", "1e-0", "1e22", "1e-22", "1e23", "1e-23",
		"1.5e308", "1e308", "-1e308", "1.7976931348623157e308",
		"1.7976931348623159e308", "2e308", "-2e308", "1e309", "-1e309",
		"1e-308", "-1e-308", "2.2250738585072014e-308", "1e-309", "-1e-309",
		"0e999999", "0e-999999", "-0.0e2147483647", "0e-2147483648",
		"0e99999999999", "1e-400", "1e400",
		"0.00000000001e310",
		"0." + strings.Repeat("0", 200) + "1",
		"1" + strings.Repeat("0", 200),
		"1" + strings.Repeat("0", 200) + "e-500",
		strings.Repeat("9", 128),
		strings.Repeat("9", 129),
		"0." + strings.Repeat("1", 128),
		"0." + strings.Repeat("1", 129),
		"1e00000000005", "1e+0000000000308",
		// Invalid inputs (must be rejected as excelNumInvalid)
		"", " ", " 1", "1 ", "\t1", "1\n", "+", "-", ".", "+.", "-.",
		".e1", "e1", "E1", "1e", "1e+", "1e-", "1e 2", "1e2 ", "1e1.5",
		"1e2e3", "1.2.3", "1_000", "1,000", "NaN", "nan", "Inf", "+Inf",
		"-Inf", "Infinity", "0x1p2", "0x10", "abc", "K000123", "1a", "١٢٣",
	}

	for _, raw := range cases {
		d, decOK := excelformula.ParseDecimal(raw)
		var (
			wantStatus excelNumStatus
			wantFloat  float64
		)
		if !decOK {
			wantStatus = excelNumInvalid
		} else if r, ratOK := DecimalToRat(d); !ratOK {
			wantStatus = excelNumOverflow
		} else {
			f, _ := r.Float64()
			if math.IsInf(f, 0) || math.IsNaN(f) {
				wantStatus = excelNumOverflow
			} else {
				wantStatus = excelNumOK
				wantFloat = f
			}
		}

		gotFloat, gotStatus := parseExcelFloat64Status(raw)
		if gotStatus != wantStatus {
			t.Errorf("parseExcelFloat64Status(%q): status=%v, want %v (gotFloat=%g wantFloat=%g)", raw, gotStatus, wantStatus, gotFloat, wantFloat)
			continue
		}
		if wantStatus == excelNumOK && math.Float64bits(gotFloat) != math.Float64bits(wantFloat) {
			t.Errorf("parseExcelFloat64Status(%q): bits=%x (%g), want %x (%g)", raw, math.Float64bits(gotFloat), gotFloat, math.Float64bits(wantFloat), wantFloat)
		}
		gotOKVal, gotOK := parseExcelFloat64(raw)
		if gotOK != (wantStatus == excelNumOK) || (gotOK && math.Float64bits(gotOKVal) != math.Float64bits(wantFloat)) {
			t.Errorf("parseExcelFloat64(%q): (%g,%v), want (%g,%v)", raw, gotOKVal, gotOK, wantFloat, wantStatus == excelNumOK)
		}
	}

	// Verify zero heap allocations on common numeric strings.
	for _, raw := range []string{"0", "2", "-123.45", "999999999999999", "0.000123", "1e10"} {
		allocs := testing.AllocsPerRun(200, func() {
			if _, ok := parseExcelFloat64(raw); !ok {
				t.Fatalf("unexpected reject for %q", raw)
			}
		})
		if allocs != 0 {
			t.Errorf("parseExcelFloat64(%q) allocated %.1f times, want 0", raw, allocs)
		}
	}
}

func TestCoalescedCountIfSumIfFaultIsolationAndV2Safety(t *testing.T) {
	ranges := []Area{{Row: 2, Col: 6, EndRow: 1000, EndCol: 7}}
	exprCount := compileTestExpr(t, "COUNTIF($A:$A,$A2)>0")
	exprSum := compileTestExpr(t, "SUMIF($A:$A,$A2,$C:$C)>0")
	exprCountLit := compileTestExpr(t, `COUNTIF($B:$B,">0")>0`)
	exprSumLit := compileTestExpr(t, `SUMIF($B:$B,">0",$C:$C)>0`)
	plans := CollectDiskPlans([]RulePlanInput{
		{AnchorRow: 2, AnchorCol: 6, Ranges: ranges, Exprs: []*Expression[EvalValue]{exprCount}},
		{AnchorRow: 2, AnchorCol: 7, Ranges: ranges, Exprs: []*Expression[EvalValue]{exprSum}},
		{AnchorRow: 2, AnchorCol: 8, Ranges: ranges, Exprs: []*Expression[EvalValue]{exprCountLit}},
		{AnchorRow: 2, AnchorCol: 9, Ranges: ranges, Exprs: []*Expression[EvalValue]{exprSumLit}},
	})
	if len(plans) != 4 {
		t.Fatalf("expected 4 plans, got %d", len(plans))
	}

	for _, tc := range []struct {
		name  string
		limit int
	}{{"buffered", 1 << 20}, {"spill", 220}} {
		t.Run(tc.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "coalesced.db")
			ctx := context.Background()
			idx, built, err := Build(ctx, file, "coalesce-sig", len(plans), func(w *Writer) error {
				w.groupLimit = tc.limit
				agg := NewRowAggregator(ctx, w, plans, false)
				rows := []struct {
					row int
					a   CellOperand
					b   CellOperand
					c   CellOperand
				}{
					// K1: normal sum = 10, count = 2
					{2, CellOperand{Raw: "K1", Type: "s"}, CellOperand{Raw: "1", Type: "n"}, CellOperand{Raw: "4", Type: "n"}},
					{3, CellOperand{Raw: "k1", Type: "s"}, CellOperand{Raw: "2", Type: "n"}, CellOperand{Raw: "6", Type: "n"}},
					// K2: Col C has #DIV/0! -> COUNTIF must still be 2 with no fault; SUMIF must report #DIV/0!
					{4, CellOperand{Raw: "K2", Type: "s"}, CellOperand{Raw: "-1", Type: "n"}, CellOperand{Raw: "5", Type: "n"}},
					{5, CellOperand{Raw: "K2", Type: "s"}, CellOperand{Raw: "0", Type: "n"}, CellOperand{Raw: "#DIV/0!", Type: "e"}},
					// K3: Col C has CacheMissing -> COUNTIF must still be 2 with no fault; SUMIF must report Unknown!
					{6, CellOperand{Raw: "K3", Type: "s"}, CellOperand{Raw: "-2", Type: "n"}, CellOperand{Raw: "1", Type: "n"}},
					{7, CellOperand{Raw: "K3", Type: "s"}, CellOperand{Raw: "-3", Type: "n"}, CellOperand{CacheMissing: true}},
					// K4: Col C overflows (#NUM!) -> COUNTIF must still be 2 with no fault; SUMIF must report #NUM!
					{8, CellOperand{Raw: "K4", Type: "s"}, CellOperand{Raw: "-4", Type: "n"}, CellOperand{Raw: "1e308", Type: "n"}},
					{9, CellOperand{Raw: "K4", Type: "s"}, CellOperand{Raw: "-5", Type: "n"}, CellOperand{Raw: "1e308", Type: "n"}},
					// K5: Col C has invalid numeric raw -> COUNTIF must still be 1 with no fault; SUMIF must report Unknown!
					{10, CellOperand{Raw: "K5", Type: "s"}, CellOperand{Raw: "-6", Type: "n"}, CellOperand{Raw: "bad-num", Type: "n"}},
				}
				for _, r := range rows {
					if err := agg.Next(r.row); err != nil {
						return err
					}
					agg.Set(1, r.a)
					agg.Set(2, r.b)
					agg.Set(3, r.c)
				}
				return agg.Finish()
			}, nil)
			if err != nil || !built {
				t.Fatalf("Build failed: built=%v err=%v", built, err)
			}
			defer func() { _ = idx.Close() }()

			// Verify v2 marker and aliasing on disk.
			if idx.tx.Bucket(meta).Get([]byte("complete-v2")) == nil {
				t.Fatal("expected complete-v2 marker when aliases are present")
			}
			if idx.tx.Bucket(meta).Get([]byte("complete")) != nil {
				t.Fatal("complete v1 marker must not be set alongside aliases")
			}
			if idx.tx.Bucket(bucketID(0)).Bucket([]byte("values")).Stats().KeyN != 0 {
				t.Fatal("aliased COUNTIF bucket should not duplicate keys")
			}

			keyOf := func(s string) []byte {
				lk, ok := LookupKey(TextValue(s), false)
				if !ok {
					t.Fatalf("LookupKey(%q) failed", s)
				}
				return Tuple([]string{lk})
			}

			// K1: normal
			c1, err := idx.Lookup(0, keyOf("K1"), false)
			if err != nil || c1.Count != 2 || c1.Fault != "" || c1.Unknown {
				t.Fatalf("COUNTIF(K1): %+v, %v", c1, err)
			}
			s1, err := idx.Lookup(1, keyOf("K1"), false)
			if err != nil || s1.Count != 2 || s1.Fault != "" || s1.Number == nil || s1.Number.Cmp(big.NewRat(10, 1)) != 0 {
				t.Fatalf("SUMIF(K1): %+v, %v", s1, err)
			}
			sf1, err := idx.LookupFloat(1, keyOf("K1"), false)
			if err != nil || sf1.Count != 2 || sf1.Sum != 10 || sf1.Fault != "" || sf1.Unknown {
				t.Fatalf("LookupFloat SUMIF(K1): %+v, %v", sf1, err)
			}

			// K2: #DIV/0! in Col C must NOT taint COUNTIF!
			c2, err := idx.Lookup(0, keyOf("K2"), false)
			if err != nil || c2.Count != 2 || c2.Fault != "" || c2.Unknown {
				t.Fatalf("COUNTIF(K2) tainted by Col C error: %+v, %v", c2, err)
			}
			cf2, err := idx.LookupFloat(0, keyOf("K2"), false)
			if err != nil || cf2.Count != 2 || cf2.Fault != "" || cf2.Unknown {
				t.Fatalf("LookupFloat COUNTIF(K2) tainted: %+v, %v", cf2, err)
			}
			s2, err := idx.Lookup(1, keyOf("K2"), false)
			if err != nil || s2.Fault != "#DIV/0!" || s2.Unknown {
				t.Fatalf("SUMIF(K2) expected #DIV/0!: %+v, %v", s2, err)
			}

			// K3: CacheMissing in Col C must NOT taint COUNTIF!
			c3, err := idx.Lookup(0, keyOf("K3"), false)
			if err != nil || c3.Count != 2 || c3.Fault != "" || c3.Unknown {
				t.Fatalf("COUNTIF(K3) tainted by Col C CacheMissing: %+v, %v", c3, err)
			}
			s3, err := idx.Lookup(1, keyOf("K3"), false)
			if err != nil || !s3.Unknown || s3.Fault == "" {
				t.Fatalf("SUMIF(K3) expected Unknown: %+v, %v", s3, err)
			}

			// K4: #NUM! overflow in Col C must NOT taint COUNTIF!
			c4, err := idx.Lookup(0, keyOf("K4"), false)
			if err != nil || c4.Count != 2 || c4.Fault != "" || c4.Unknown {
				t.Fatalf("COUNTIF(K4) tainted by Col C overflow: %+v, %v", c4, err)
			}
			s4, err := idx.Lookup(1, keyOf("K4"), false)
			if err != nil || s4.Fault != "#NUM!" || s4.Unknown {
				t.Fatalf("SUMIF(K4) expected #NUM!: %+v, %v", s4, err)
			}

			// K5: invalid numeric raw in Col C must NOT taint COUNTIF!
			c5, err := idx.Lookup(0, keyOf("K5"), false)
			if err != nil || c5.Count != 1 || c5.Fault != "" || c5.Unknown {
				t.Fatalf("COUNTIF(K5) tainted by Col C invalid numeric: %+v, %v", c5, err)
			}
			s5, err := idx.Lookup(1, keyOf("K5"), false)
			if err != nil || !s5.Unknown || s5.Fault == "" {
				t.Fatalf("SUMIF(K5) expected Unknown: %+v, %v", s5, err)
			}

			// Literal-filtered COUNTIF/SUMIF on Col B > 0 (rows 2 & 3 -> count 2, sum 10)
			cl, err := idx.Lookup(2, Tuple(nil), false)
			if err != nil || cl.Count != 2 || cl.Fault != "" || cl.Unknown {
				t.Fatalf("COUNTIF(>0): %+v, %v", cl, err)
			}
			sl, err := idx.Lookup(3, Tuple(nil), false)
			if err != nil || sl.Count != 2 || sl.Number == nil || sl.Number.Cmp(big.NewRat(10, 1)) != 0 {
				t.Fatalf("SUMIF(>0): %+v, %v", sl, err)
			}
		})
	}

	// Criteria-column CacheMissing MUST still propagate to BOTH COUNTIF and SUMIF.
	t.Run("criteria issue propagates to both", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "crit-issue.db")
		ctx := context.Background()
		idx, _, err := Build(ctx, file, "crit-sig", 2, func(w *Writer) error {
			agg := NewRowAggregator(ctx, w, plans[:2], false)
			if err := agg.Next(2); err != nil {
				return err
			}
			agg.Set(1, CellOperand{Raw: "K1", Type: "s"})
			agg.Set(3, CellOperand{Raw: "5", Type: "n"})
			if err := agg.Next(3); err != nil {
				return err
			}
			agg.Set(1, CellOperand{CacheMissing: true})
			agg.Set(3, CellOperand{Raw: "5", Type: "n"})
			return agg.Finish()
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = idx.Close() }()
		lk, _ := LookupKey(TextValue("K1"), false)
		k := Tuple([]string{lk})
		for id := 0; id < 2; id++ {
			res, err := idx.Lookup(id, k, false)
			if err != nil || !res.Unknown || res.Fault == "" {
				t.Fatalf("plan %d missed criteria issue: %+v, %v", id, res, err)
			}
			fres, err := idx.LookupFloat(id, k, false)
			if err != nil || !fres.Unknown || fres.Fault == "" {
				t.Fatalf("LookupFloat plan %d missed criteria issue: %+v, %v", id, fres, err)
			}
		}
	})

	// Tampered alias metadata must be detected as ErrDamaged.
	t.Run("corrupt alias rejected as damaged", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "bad-alias.db")
		db, err := bolt.Open(file, 0600, nil)
		if err != nil {
			t.Fatal(err)
		}
		err = db.Update(func(tx *bolt.Tx) error {
			m, err := tx.CreateBucket(meta)
			if err != nil {
				return err
			}
			if err := m.Put([]byte("complete-v2"), []byte("sig")); err != nil {
				return err
			}
			b0, err := tx.CreateBucket(bucketID(0))
			if err != nil {
				return err
			}
			if _, err := b0.CreateBucket([]byte("values")); err != nil {
				return err
			}
			if _, err := b0.CreateBucket([]byte("issues")); err != nil {
				return err
			}
			// Self-alias must be rejected as damaged.
			return b0.Put([]byte("alias"), bucketID(0))
		})
		_ = db.Close()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := OpenExisting(file, "sig", 1); !errors.Is(err, ErrDamaged) {
			t.Fatalf("expected ErrDamaged for self-alias, got %v", err)
		}
	})
}

func TestBuildToFilePublishesWithoutHoldingOpenHandle(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "book-v1-0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef.db")
	key := Tuple([]string{"tK1"})
	var builds atomic.Int32
	buildFn := func(w *Writer) error {
		builds.Add(1)
		return w.addGroup(0, key, 2, 3, Value{Number: big.NewRat(12, 1)})
	}
	built, err := BuildToFile(context.Background(), file, "sig", 1, buildFn, nil)
	if err != nil || !built {
		t.Fatalf("BuildToFile failed: built=%v err=%v", built, err)
	}
	if IsFileInUse(file) {
		t.Fatal("BuildToFile must not leave reader pinned in use")
	}
	// Second call must reuse verified file without rebuilding.
	built2, err := BuildToFile(context.Background(), file, "sig", 1, buildFn, nil)
	if err != nil || built2 || builds.Load() != 1 {
		t.Fatalf("second BuildToFile rebuilt: built=%v builds=%d err=%v", built2, builds.Load(), err)
	}
	if IsFileInUse(file) {
		t.Fatal("BuildToFile reuse must not leave reader pinned in use")
	}
	// OpenExisting verifies and reads published data cleanly.
	idx, err := OpenExisting(file, "sig", 1)
	if err != nil {
		t.Fatal(err)
	}
	res, err := idx.Lookup(0, key, false)
	_ = idx.Close()
	if err != nil || res.Count != 3 || res.First != 2 || res.Number == nil || res.Number.Cmp(big.NewRat(12, 1)) != 0 {
		t.Fatalf("unexpected lookup after BuildToFile: %+v, %v", res, err)
	}
	// Zero-byte damaged file must be repaired by BuildToFile.
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	built3, err := BuildToFile(context.Background(), file, "sig", 1, buildFn, nil)
	if err != nil || !built3 || builds.Load() != 2 {
		t.Fatalf("BuildToFile did not repair damaged file: built=%v builds=%d err=%v", built3, builds.Load(), err)
	}
}

func TestCompareValuesCalculatedFloatExactSemantics(t *testing.T) {
	refCompare := func(a, b EvalValue) (int, bool) {
		if a.CalculatedFloat || b.CalculatedFloat {
			ar, ok1 := ValueToRat(a)
			br, ok2 := ValueToRat(b)
			if ok1 && ok2 {
				af, _ := ar.Float64()
				bf, _ := br.Float64()
				da, oka := excelformula.ParseDecimal(strconv.FormatFloat(af, 'g', 15, 64))
				db, okb := excelformula.ParseDecimal(strconv.FormatFloat(bf, 'g', 15, 64))
				if oka && okb {
					return CompareDecimal(da, db), true
				}
			}
		}
		return compareNumbersExact(a, b), true
	}

	d := func(s string) EvalValue {
		dec, ok := ParseDecimal(s)
		if !ok {
			t.Fatalf("ParseDecimal(%q) failed", s)
		}
		return NumberValue(dec)
	}

	pairs := [][2]EvalValue{
		{FloatResult(0.1 + 0.2), d("0.3")},
		{FloatResult(-(0.1 + 0.2)), d("-0.3")},
		{FloatResult(40), IntValue(40)},
		{FloatResult(40), IntValue(39)},
		{FloatResult(40), IntValue(41)},
		{FloatResult(math.Copysign(0, -1)), IntValue(0)},
		{FloatResult(0), d("-0")},
		{FloatResult(1.0 + 1e-16), d("1")},
		{FloatResult(1.0 + 1e-15), d("1")},
		{FloatResult(1.0 + 4e-15), d("1")},
		{FloatResult(1.0 + 6e-15), d("1")},
		{FloatResult(1.0 + 1e-14), d("1")},
		{FloatResult(1.0 - 1e-15), d("1")},
		{FloatResult(1.0 - 1e-14), d("1")},
		{FloatResult(1e-308), d("1e-308")},
		{FloatResult(1e-308), d("0")},
		{FloatResult(-1e-308), d("0")},
		{FloatResult(1e308), d("1e308")},
		{FloatResult(40), d("2e308")},
		{FloatResult(40), d("1e400")},
		{FloatResult(-40), d("-1e400")},
		{d("0.3"), FloatResult(0.1 + 0.2)},
		{FloatResult(0.1 + 0.2), FloatResult(0.3)},
		{SumResult(big.NewRat(40, 1)), IntValue(40)},
		{SumResult(big.NewRat(7, 2)), d("3.5")},
		{SumResult(nil), IntValue(0)},
	}
	for _, pair := range pairs {
		got, gotOK := CompareValues(pair[0], pair[1])
		want, wantOK := refCompare(pair[0], pair[1])
		if got != want || gotOK != wantOK {
			t.Errorf("CompareValues(%+v, %+v) = (%d,%v), want (%d,%v)", pair[0], pair[1], got, gotOK, want, wantOK)
		}
	}

	// Verify zero heap allocations for FloatResult and CompareValues hot path.
	lit40 := IntValue(40)
	lit03 := d("0.3")
	if allocs := testing.AllocsPerRun(200, func() {
		v := FloatResult(40)
		cmp, ok := CompareValues(v, lit40)
		if !ok || cmp != 0 {
			t.Fatal(cmp, ok)
		}
	}); allocs != 0 {
		t.Errorf("FloatResult(40)+CompareValues allocated %.1f times, want 0", allocs)
	}
	if allocs := testing.AllocsPerRun(200, func() {
		v := FloatResult(0.1 + 0.2)
		cmp, ok := CompareValues(v, lit03)
		if !ok || cmp != 0 {
			t.Fatal(cmp, ok)
		}
	}); allocs != 0 {
		t.Errorf("FloatResult(0.1+0.2)+CompareValues allocated %.1f times, want 0", allocs)
	}
}

func TestFastKeyEncodingAndFoldStringMatchReference(t *testing.T) {
	texts := []string{
		"", "K000123", "k000123", "AbCdEf", "hello world",
		"123", " 123 ", "-45.6", "\u300042", "中文AbC", "straße", "STRASSE", "éÉ",
		strings.Repeat("A", 140), strings.Repeat("a", 140),
	}
	for _, s := range texts {
		if got, want := foldStringFast(s), excelformula.FoldString(s); got != want {
			t.Errorf("foldStringFast(%q) = %q, want %q", s, got, want)
		}
		v := TextValue(s)
		wantTyped := appendKeyPart(nil, typedKey(v))
		gotTyped := appendTypedKeyPart(nil, v)
		if !bytes.Equal(gotTyped, wantTyped) {
			t.Errorf("appendTypedKeyPart(%q) = %x, want %x", s, gotTyped, wantTyped)
		}
		c := aggregateCell{value: v}
		wantGroup := appendKeyPart(nil, groupKey(v))
		gotGroup := c.appendGroupKeyPart(nil)
		if !bytes.Equal(gotGroup, wantGroup) {
			t.Errorf("appendGroupKeyPart(%q) = %x, want %x", s, gotGroup, wantGroup)
		}
		// Second call hits cached groupNumState and must remain identical.
		gotGroup2 := c.appendGroupKeyPart(nil)
		if !bytes.Equal(gotGroup2, wantGroup) {
			t.Errorf("cached appendGroupKeyPart(%q) = %x, want %x", s, gotGroup2, wantGroup)
		}
	}

	otherVals := []EvalValue{
		BlankValue(),
		BoolValue(true),
		BoolValue(false),
		ErrorValue("#DIV/0!"),
		IntValue(0),
		IntValue(42),
		IntValue(-1000),
		FloatResult(12.5),
	}
	for _, v := range otherVals {
		wantTyped := appendKeyPart(nil, typedKey(v))
		gotTyped := appendTypedKeyPart(nil, v)
		if !bytes.Equal(gotTyped, wantTyped) {
			t.Errorf("appendTypedKeyPart(%+v) = %x, want %x", v, gotTyped, wantTyped)
		}
	}
}

func TestParseExcelFloat64StatusBytesParityAndZeroAlloc(t *testing.T) {
	cases := []string{
		"0", "-0", "+0", "0.0", "-0.000", "1", "-1", "+1", "42", "-123.45",
		".5", "-.5", "5.", "0.1", "0.2", "9007199254740992.5", "9007199254740993.5",
		"1e0", "1E+10", "1e-22", "1e22", "1e23", "1e-23", "1.7976931348623157e308",
		"2e308", "1e-309", "0e999999", "0e-2147483648", "0e2147483648", "0e-2147483649",
		strings.Repeat("9", 128), strings.Repeat("9", 129),
		"", " ", "+", "-", ".", "1e", "1e+", "1e-", "1e1.5", "1,000", "NaN", "Inf", "abc",
	}
	for _, raw := range cases {
		wf, wst := parseExcelFloat64Status(raw)
		gf, gst := parseExcelFloat64StatusBytes([]byte(raw))
		if gst != wst {
			t.Fatalf("parseExcelFloat64StatusBytes(%q) status=%v want=%v", raw, gst, wst)
		}
		if wst == excelNumOK && math.Float64bits(gf) != math.Float64bits(wf) {
			t.Fatalf("parseExcelFloat64StatusBytes(%q) bits=%x want=%x", raw, math.Float64bits(gf), math.Float64bits(wf))
		}
	}
	for _, raw := range []string{"0", "2.5", "-123.45", "1e10", "999999999999999"} {
		b := []byte(raw)
		if allocs := testing.AllocsPerRun(200, func() {
			if _, st := parseExcelFloat64StatusBytes(b); st != excelNumOK {
				t.Fatalf("unexpected reject for %q", raw)
			}
		}); allocs != 0 {
			t.Errorf("parseExcelFloat64StatusBytes(%q) allocated %.1f times, want 0", raw, allocs)
		}
	}
}

func TestRowChunkEncoderConsumeChunkBitExactParity(t *testing.T) {
	ranges := []Area{{Row: 2, Col: 6, EndRow: 100, EndCol: 10}}
	plans := CollectDiskPlans([]RulePlanInput{
		{AnchorRow: 2, AnchorCol: 6, Ranges: ranges, Exprs: []*Expression[EvalValue]{compileTestExpr(t, "COUNTIF($A:$A,$A2)>0")}},
		{AnchorRow: 2, AnchorCol: 7, Ranges: ranges, Exprs: []*Expression[EvalValue]{compileTestExpr(t, "SUMIF($A:$A,$A2,$C:$C)>0")}},
		{AnchorRow: 2, AnchorCol: 8, Ranges: ranges, Exprs: []*Expression[EvalValue]{compileTestExpr(t, "COUNTIFS($A:$A,$A2,$B:$B,$B2)>0")}},
		{AnchorRow: 2, AnchorCol: 9, Ranges: ranges, Exprs: []*Expression[EvalValue]{compileTestExpr(t, "SUMIFS($C:$C,$A:$A,$A2,$B:$B,$B2)>0")}},
		{AnchorRow: 2, AnchorCol: 10, Ranges: ranges, Exprs: []*Expression[EvalValue]{compileTestExpr(t, "MATCH($A2,$A:$A,0)>0")}},
		{AnchorRow: 2, AnchorCol: 11, Ranges: ranges, Exprs: []*Expression[EvalValue]{compileTestExpr(t, `SUMIF($B:$B,">0",$C:$C)>0`)}},
	})

	type testRow struct {
		row     int
		a, b, c CellOperand
		omitA   bool
		omitB   bool
		omitC   bool
	}
	rows := []testRow{
		// Normal ASCII & integer keys + float sum (with fractional rounding order sensitivity)
		{2, CellOperand{Raw: "K1", Type: "inlineStr"}, CellOperand{Raw: "0", Type: ""}, CellOperand{Raw: "0.1", Type: ""}, false, false, false},
		{3, CellOperand{Raw: "k1", Type: "s"}, CellOperand{Raw: "0", Type: "n"}, CellOperand{Raw: "0.2", Type: "n"}, false, false, false},
		// Gap at row 4 (missing physical row)
		{5, CellOperand{Raw: "K1", Type: "inlineStr"}, CellOperand{Raw: "1", Type: ""}, CellOperand{Raw: "2.5", Type: ""}, false, false, false},
		// Numeric text and whitespace-padded numeric text
		{6, CellOperand{Raw: " 42 ", Type: "inlineStr"}, CellOperand{Raw: "1", Type: ""}, CellOperand{Raw: "10", Type: ""}, false, false, false},
		{7, CellOperand{Raw: "42", Type: "n"}, CellOperand{Raw: "1", Type: ""}, CellOperand{Raw: "5", Type: ""}, false, false, false},
		// Empty text vs absent blank
		{8, CellOperand{Raw: "", Type: "inlineStr"}, CellOperand{Raw: "0", Type: ""}, CellOperand{Raw: "3", Type: ""}, false, false, false},
		{9, CellOperand{}, CellOperand{Raw: "0", Type: ""}, CellOperand{Raw: "4", Type: ""}, true, false, false},
		// Non-ASCII Unicode folding
		{10, CellOperand{Raw: "straße", Type: "inlineStr"}, CellOperand{Raw: "2", Type: ""}, CellOperand{Raw: "7.25", Type: ""}, false, false, false},
		{11, CellOperand{Raw: "中文AbC", Type: "inlineStr"}, CellOperand{Raw: "2", Type: ""}, CellOperand{Raw: "8.75", Type: ""}, false, false, false},
		// Booleans and negative integers
		{12, CellOperand{Raw: "TRUE", Type: "b"}, CellOperand{Raw: "-10", Type: ""}, CellOperand{Raw: "1.5", Type: ""}, false, false, false},
		{13, CellOperand{Raw: "0", Type: "b"}, CellOperand{Raw: "-0", Type: ""}, CellOperand{Raw: "2.5", Type: ""}, false, false, false},
		// Sum-column fault isolation (#DIV/0!, CacheMissing, #NUM!, invalid numeric)
		{14, CellOperand{Raw: "ERR1", Type: "inlineStr"}, CellOperand{Raw: "1", Type: ""}, CellOperand{Raw: "#DIV/0!", Type: "e"}, false, false, false},
		{15, CellOperand{Raw: "ERR2", Type: "inlineStr"}, CellOperand{Raw: "1", Type: ""}, CellOperand{CacheMissing: true}, false, false, false},
		{16, CellOperand{Raw: "ERR3", Type: "inlineStr"}, CellOperand{Raw: "1", Type: ""}, CellOperand{Raw: "1e308", Type: ""}, false, false, false},
		{17, CellOperand{Raw: "ERR3", Type: "inlineStr"}, CellOperand{Raw: "1", Type: ""}, CellOperand{Raw: "1e308", Type: ""}, false, false, false},
		{18, CellOperand{Raw: "ERR4", Type: "inlineStr"}, CellOperand{Raw: "1", Type: ""}, CellOperand{Raw: "not-a-num", Type: "n"}, false, false, false},
		// Multi-chunk gap before final row
		{25, CellOperand{Raw: "K1", Type: "inlineStr"}, CellOperand{Raw: "0", Type: ""}, CellOperand{Raw: "0.3", Type: ""}, false, false, false},
	}

	buildSerial := func(t *testing.T, groupLimit int) *Index {
		t.Helper()
		file := filepath.Join(t.TempDir(), "serial.db")
		ctx := context.Background()
		idx, _, err := Build(ctx, file, "sig", len(plans), func(w *Writer) error {
			w.groupLimit = groupLimit
			agg := NewRowAggregator(ctx, w, plans, false)
			for _, r := range rows {
				if err := agg.Next(r.row); err != nil {
					return err
				}
				if !r.omitA {
					agg.Set(1, r.a)
				}
				if !r.omitB {
					agg.Set(2, r.b)
				}
				if !r.omitC {
					agg.Set(3, r.c)
				}
			}
			return agg.Finish()
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = idx.Close() })
		return idx
	}

	buildChunked := func(t *testing.T, groupLimit int) *Index {
		t.Helper()
		file := filepath.Join(t.TempDir(), "chunked.db")
		ctx := context.Background()
		idx, _, err := Build(ctx, file, "sig", len(plans), func(w *Writer) error {
			w.groupLimit = groupLimit
			agg := NewRowAggregator(ctx, w, plans, false)
			if !agg.SupportsChunkEncoding() {
				t.Fatal("expected SupportsChunkEncoding=true for group/match plans")
			}
			enc := agg.NewChunkEncoder()
			chunk := NewEncodedChunk(4, agg.ActivePlanCount())
			for i := 0; i < len(rows); i += 4 {
				chunk.Reset()
				end := min(i+4, len(rows))
				for _, r := range rows[i:end] {
					enc.BeginRow(r.row)
					if !r.omitA {
						enc.SetBytes(1, []byte(r.a.Raw), r.a.Type, r.a.CacheMissing)
					}
					if !r.omitB {
						enc.SetBytes(2, []byte(r.b.Raw), r.b.Type, r.b.CacheMissing)
					}
					if !r.omitC {
						enc.SetBytes(3, []byte(r.c.Raw), r.c.Type, r.c.CacheMissing)
					}
					enc.EndRow(chunk)
				}
				if err := agg.ConsumeChunk(chunk); err != nil {
					return err
				}
			}
			return agg.Finish()
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = idx.Close() })
		return idx
	}

	key1 := func(v EvalValue, match bool) []byte {
		lk, ok := LookupKey(v, match)
		if !ok {
			t.Fatalf("LookupKey(%+v, %v) failed", v, match)
		}
		return Tuple([]string{lk})
	}
	key2 := func(a, b EvalValue) []byte {
		lk1, _ := LookupKey(a, false)
		lk2, _ := LookupKey(b, false)
		return Tuple([]string{lk1, lk2})
	}

	probeKeys := []struct {
		planID int
		match  bool
		key    []byte
	}{
		{0, false, key1(TextValue("K1"), false)},
		{1, false, key1(TextValue("K1"), false)},
		{0, false, key1(IntValue(42), false)},
		{1, false, key1(IntValue(42), false)},
		{0, false, key1(TextValue(""), false)},
		{1, false, key1(TextValue(""), false)},
		{1, false, key1(TextValue("STRASSE"), false)},
		{1, false, key1(TextValue("中文abc"), false)},
		{1, false, key1(BoolValue(true), false)},
		{1, false, key1(BoolValue(false), false)},
		{0, false, key1(TextValue("ERR1"), false)},
		{1, false, key1(TextValue("ERR1"), false)},
		{0, false, key1(TextValue("ERR2"), false)},
		{1, false, key1(TextValue("ERR2"), false)},
		{0, false, key1(TextValue("ERR3"), false)},
		{1, false, key1(TextValue("ERR3"), false)},
		{0, false, key1(TextValue("ERR4"), false)},
		{1, false, key1(TextValue("ERR4"), false)},
		{2, false, key2(TextValue("K1"), IntValue(0))},
		{3, false, key2(TextValue("K1"), IntValue(0))},
		{3, false, key2(TextValue("K1"), IntValue(1))},
		{4, true, key1(TextValue("K1"), true)},
		{4, true, key1(TextValue(""), true)},
		{4, true, key1(IntValue(42), true)},
		{4, true, key1(TextValue(" 42 "), true)},
		{5, false, Tuple(nil)},
	}

	for _, tc := range []struct {
		name  string
		limit int
	}{{"buffered", 1 << 20}, {"spill", 240}} {
		t.Run(tc.name, func(t *testing.T) {
			serialIdx := buildSerial(t, tc.limit)
			chunkIdx := buildChunked(t, tc.limit)
			for i, pk := range probeKeys {
				sRes, sErr := serialIdx.LookupFloat(pk.planID, pk.key, pk.match)
				cRes, cErr := chunkIdx.LookupFloat(pk.planID, pk.key, pk.match)
				if (sErr != nil) != (cErr != nil) || sRes.Count != cRes.Count || sRes.First != cRes.First ||
					sRes.Fault != cRes.Fault || sRes.Unknown != cRes.Unknown ||
					math.Float64bits(sRes.Sum) != math.Float64bits(cRes.Sum) {
					t.Fatalf("probe %d (plan=%d match=%v): chunked=%+v (err=%v) != serial=%+v (err=%v)",
						i, pk.planID, pk.match, cRes, cErr, sRes, sErr)
				}
			}
		})
	}

	// Verify 0 heap allocations per row in RowChunkEncoder.SetBytes + EndRow hot path.
	t.Run("zero-alloc-hot-path", func(t *testing.T) {
		ctx := context.Background()
		agg := NewRowAggregator(ctx, nil, plans[:5], false)
		enc := agg.NewChunkEncoder()
		chunk := NewEncodedChunk(16, agg.ActivePlanCount())
		kBytes := []byte("K123")
		bBytes := []byte("0")
		cBytes := []byte("2.5")
		if allocs := testing.AllocsPerRun(200, func() {
			chunk.Reset()
			enc.BeginRow(2)
			enc.SetBytes(1, kBytes, "inlineStr", false)
			enc.SetBytes(2, bBytes, "", false)
			enc.SetBytes(3, cBytes, "", false)
			enc.EndRow(chunk)
		}); allocs != 0 {
			t.Errorf("RowChunkEncoder hot path allocated %.1f times, want 0", allocs)
		}
	})
}
