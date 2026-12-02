package analysis

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"math/rand"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// referenceDecimal mirrors the original pre-optimization Decimal grammar so
// differential tests verify 100% equivalence against an independent oracle.
func referenceDecimal(input string) (*big.Rat, bool) {
	s := strings.TrimSpace(input)
	if len(s) == 0 || len(s) > maxSourceNumberBytes {
		return nil, false
	}
	if strings.Count(s, "/") == 1 {
		parts := strings.SplitN(s, "/", 2)
		n, nok := new(big.Int).SetString(parts[0], 10)
		d, dok := new(big.Int).SetString(parts[1], 10)
		if nok && dok && d.Sign() != 0 {
			return new(big.Rat).SetFrac(n, d), true
		}
		return nil, false
	}
	sign := ""
	if s[0] == '-' || s[0] == '+' {
		if s[0] == '-' {
			sign = "-"
		}
		s = s[1:]
	}
	exponent := 0
	if i := strings.IndexAny(s, "eE"); i >= 0 {
		n, err := strconv.Atoi(s[i+1:])
		if err != nil || n > 308 || n < -308 {
			return nil, false
		}
		exponent = n
		s = s[:i]
	}
	dec := 0
	digits := make([]byte, 0, len(s))
	dot := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '.' && !dot {
			dot = true
			continue
		}
		if c < '0' || c > '9' {
			return nil, false
		}
		digits = append(digits, c)
		if dot {
			dec++
		}
	}
	if len(digits) == 0 {
		return nil, false
	}
	numerator, ok := new(big.Int).SetString(sign+string(digits), 10)
	if !ok {
		return nil, false
	}
	shift := dec - exponent
	if shift < 0 {
		numerator.Mul(numerator, new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(-shift)), nil))
		return new(big.Rat).SetInt(numerator), true
	}
	if shift == 0 {
		return new(big.Rat).SetInt(numerator), true
	}
	denominator := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(shift)), nil)
	return new(big.Rat).SetFrac(numerator, denominator), true
}

func referenceAccountingNumericValue(raw string) (*big.Rat, bool) {
	raw = strings.TrimSpace(raw)
	if len(raw) == 0 {
		return nil, false
	}
	normalized, ok := normalizeAccountingNumber(raw)
	if !ok {
		return nil, false
	}
	digits := normalized
	if len(digits) > 0 && (digits[0] == '-' || digits[0] == '+') {
		digits = digits[1:]
	}
	if len(digits) > 1 && digits[0] == '0' && digits[1] >= '0' && digits[1] <= '9' {
		return nil, false
	}
	return referenceDecimal(normalized)
}

func referenceAccountingDecimal(raw string) (*big.Rat, bool) {
	raw = strings.TrimSpace(raw)
	if len(raw) == 0 || len(raw) > maxSourceNumberBytes {
		return nil, false
	}
	normalized, ok := normalizeAccountingNumber(raw)
	if !ok {
		return nil, false
	}
	return referenceDecimal(normalized)
}

func TestParseExactNumDifferentialAndAllocs(t *testing.T) {
	cases := []string{
		"", "   ", "\t\r\n", "\u00a0123.45\u3000",
		"0", "-0", "+0", "(0)", "(00)", "0.0", "-0.000", "+0.", "-0.", ".0", ".000",
		"00", "0000123", "-0001", "+01", "001,234", "0,123", "00,123", "000,123",
		"0.5", "-0.5", "+0.5", "(0.5)", "( 0.50 )", "00.5", "0e5", "00e5", "0/3", "00/3",
		".5", "-.25", "+.25", "(.25)", "000001.00", "12.50", "100.00",
		"1,234", "12,345", "123,456", "1,234,567.8900", "-1,000,000.000001",
		"(1,234.56)", "( 1,234.56 )", "(123)", "(-123)", "(+123)", "((123))", "()", "( )", "(   )",
		"1,23", "1234,567", ",123", "1,234,", "1,234.5,6", "1,234e2", "1,23e2", "1,234.5e2",
		"1,234/5", "1/2,345", "1.2,3", "1e2,3", ".1,234",
		"1e0", "1e+0", "1e-0", "1e308", "1e-308", "-1e308", "-1e-308", "1e309", "1e-309",
		"1e+00005", "1e-000000000000000000000005", "0e308", "0e-308",
		"1.23e-18", "1.23e-19", "1.23e-17",
		"100000000000000000000000000000000000000e-38",
		"100000000000000000000000000000000000001e-38",
		"1e", "1e+", "1e-", "e5", ".e5", "-e2", "1.2e3.4", "1.2e 3", "1.2e3/4", "1/2e3",
		"1/7", "-1/7", "+1/7", "1/-3", "1/+3", "(1/2)", "( 1/2 )", "(1/-2)", "(-1/2)", "(+1/2)",
		"1/0", "1/-0", "0/5", "1/2/3", "/2", "1/", "1/abc", "-9223372036854775808/1",
		"123456789012345678901234567890/98765432109876543210987654321",
		"9223372036854775807", "-9223372036854775808", "9223372036854775808",
		"18446744073709551615", "9007199254740993.125", "-9007199254740993.125",
		"170141183460469231731687303715884105727",
		"-170141183460469231731687303715884105728",
		"170141183460469231731687303715884105728",
		"-170141183460469231731687303715884105729",
		"170141183460469231731.687303715884105727",
		"-170141183460469231731.687303715884105728",
		"1234567890123456789012345678901234567890.5",
		"1234567890123456789012345678901234567890abc",
		"office-42", "未过账", "NaN", "Infinity", "-Infinity", "12元", "2_0", ".", "+", "-",
		strings.Repeat("1", 512), strings.Repeat("1", 513),
		"12" + strings.Repeat(",123", 170), "123" + strings.Repeat(",123", 170),
		"(" + strings.Repeat(" ", 520) + "1,234.5)",
		" " + strings.Repeat("1", 512) + " ",
		"0." + strings.Repeat("0", 50) + "1",
		"-" + strings.Repeat("0", 50) + "1",
	}

	rng := rand.New(rand.NewSource(20261202))
	for range 2500 {
		// Random decimal/accounting/scientific strings
		kind := rng.Intn(6)
		var b strings.Builder
		switch kind {
		case 0: // standard decimal with optional sign, dot, trailing zeros, exponent
			if rng.Intn(3) == 0 {
				b.WriteByte('-')
			} else if rng.Intn(5) == 0 {
				b.WriteByte('+')
			}
			digits := 1 + rng.Intn(42)
			for i := range digits {
				if i > 0 && i == rng.Intn(digits) {
					b.WriteByte('.')
				}
				b.WriteByte(byte('0' + rng.Intn(10)))
			}
			if rng.Intn(3) == 0 {
				b.WriteString("e")
				b.WriteString(strconv.Itoa(rng.Intn(60) - 30))
			}
		case 1: // accounting grouped
			parens := rng.Intn(2) == 0
			if parens {
				b.WriteByte('(')
			} else if rng.Intn(2) == 0 {
				b.WriteByte('-')
			}
			firstLen := 1 + rng.Intn(3)
			for range firstLen {
				b.WriteByte(byte('0' + rng.Intn(10)))
			}
			groups := 1 + rng.Intn(5)
			for range groups {
				b.WriteByte(',')
				for range 3 {
					b.WriteByte(byte('0' + rng.Intn(10)))
				}
			}
			if rng.Intn(2) == 0 {
				b.WriteByte('.')
				for range 1 + rng.Intn(8) {
					b.WriteByte(byte('0' + rng.Intn(10)))
				}
			}
			if parens {
				b.WriteByte(')')
			}
		case 2: // fractions
			if rng.Intn(2) == 0 {
				b.WriteByte('-')
			}
			b.WriteString(strconv.FormatUint(rng.Uint64(), 10))
			b.WriteByte('/')
			if rng.Intn(4) == 0 {
				b.WriteByte('-')
			}
			b.WriteString(strconv.FormatUint(rng.Uint64()%100000, 10))
		case 3: // noisy invalid strings
			alphabet := "0123456789.,-+()/eEabc "
			n := 1 + rng.Intn(16)
			for range n {
				b.WriteByte(alphabet[rng.Intn(len(alphabet))])
			}
		case 4: // trailing zeros stress
			b.WriteString(strconv.FormatUint(rng.Uint64(), 10))
			b.WriteByte('.')
			b.WriteString(strconv.FormatInt(rng.Int63n(100000), 10))
			b.WriteString(strings.Repeat("0", rng.Intn(20)))
		case 5: // very small decimals
			b.WriteString("0.")
			b.WriteString(strings.Repeat("0", rng.Intn(25)))
			b.WriteString(strconv.FormatInt(1+rng.Int63n(999999), 10))
		}
		cases = append(cases, b.String())
	}

	for _, s := range cases {
		// 1. accounting=false vs referenceDecimal (+ byte-slice parity)
		wantRat, wantOK := referenceDecimal(s)
		gotNum, gotOK := ParseExactNum(s, false)
		if gotOK != wantOK {
			t.Fatalf("ParseExactNum(%q, false): ok=%v want %v", s, gotOK, wantOK)
		}
		if gotOK && gotNum.Rat().Cmp(wantRat) != 0 {
			t.Fatalf("ParseExactNum(%q, false): got=%v want=%v", s, gotNum.Rat(), wantRat)
		}
		sb := []byte(s)
		gotNumB, gotOKB := ParseExactNumBytes(sb, false)
		if gotOKB != gotOK || gotNumB.IsFixed() != gotNum.IsFixed() || (gotOK && gotNumB.Cmp(gotNum) != 0) {
			t.Fatalf("ParseExactNumBytes(%q, false) diverged from ParseExactNum: bytes=(%+v,%v) str=(%+v,%v)", s, gotNumB, gotOKB, gotNum, gotOK)
		}

		// 2. accounting=true vs referenceAccountingNumericValue (+ byte-slice parity)
		wantAccRat, wantAccOK := referenceAccountingNumericValue(s)
		gotAccNum, gotAccOK := ParseExactNum(s, true)
		if gotAccOK != wantAccOK {
			t.Fatalf("ParseExactNum(%q, true): ok=%v want %v", s, gotAccOK, wantAccOK)
		}
		if gotAccOK && gotAccNum.Rat().Cmp(wantAccRat) != 0 {
			t.Fatalf("ParseExactNum(%q, true): got=%v want=%v", s, gotAccNum.Rat(), wantAccRat)
		}
		gotAccNumB, gotAccOKB := ParseExactNumBytes(sb, true)
		if gotAccOKB != gotAccOK || gotAccNumB.IsFixed() != gotAccNum.IsFixed() || (gotAccOK && gotAccNumB.Cmp(gotAccNum) != 0) {
			t.Fatalf("ParseExactNumBytes(%q, true) diverged from ParseExactNum: bytes=(%+v,%v) str=(%+v,%v)", s, gotAccNumB, gotAccOKB, gotAccNum, gotAccOK)
		}

		// 2b. ParseExactLiteralBytes parity vs ParseExactLiteral
		gotLit, gotLitOK := ParseExactLiteral(s)
		gotLitB, gotLitOKB := ParseExactLiteralBytes(sb)
		if gotLitOKB != gotLitOK || gotLitB.IsFixed() != gotLit.IsFixed() || (gotLitOK && gotLitB.Cmp(gotLit) != 0) {
			t.Fatalf("ParseExactLiteralBytes(%q) diverged from ParseExactLiteral: bytes=(%+v,%v) str=(%+v,%v)", s, gotLitB, gotLitOKB, gotLit, gotLitOK)
		}

		// 3. AccountingDecimal vs referenceAccountingDecimal
		wantADRat, wantADOK := referenceAccountingDecimal(s)
		gotADRat, gotADOK := AccountingDecimal(s)
		if gotADOK != wantADOK {
			t.Fatalf("AccountingDecimal(%q): ok=%v want %v", s, gotADOK, wantADOK)
		}
		if gotADOK && gotADRat.Cmp(wantADRat) != 0 {
			t.Fatalf("AccountingDecimal(%q): got=%v want=%v", s, gotADRat, wantADRat)
		}
	}

	// Verify fixed128 representation and trailing-zero scale stripping
	n1, ok := ParseExactNum("12.5000", false)
	if !ok || !n1.IsFixed() || n1.scale != 1 || n1.lo != 125 || n1.hi != 0 {
		t.Fatalf("trailing zeros not stripped: %+v ok=%v", n1, ok)
	}
	n2, ok := ParseExactNum("100.00", false)
	if !ok || !n2.IsFixed() || n2.scale != 0 || n2.lo != 100 || n2.hi != 0 {
		t.Fatalf("integer trailing zeros not stripped: %+v ok=%v", n2, ok)
	}
	nMax, ok := ParseExactNum("170141183460469231731687303715884105727", false)
	if !ok || !nMax.IsFixed() {
		t.Fatalf("MaxInt128 should stay fixed128: %+v ok=%v", nMax, ok)
	}
	nMin, ok := ParseExactNum("-170141183460469231731687303715884105728", false)
	if !ok || !nMin.IsFixed() {
		t.Fatalf("MinInt128 should stay fixed128: %+v ok=%v", nMin, ok)
	}
	nOver, ok := ParseExactNum("170141183460469231731687303715884105728", false)
	if !ok || nOver.IsFixed() {
		t.Fatalf("MaxInt128+1 should fall back to rat: %+v ok=%v", nOver, ok)
	}

	// Zero-allocation verification (skip under -race where instrumentation may affect counts? Actually ParseExactNum has 0 heap allocs even under -race!)
	zeroAllocCases := []struct {
		in         string
		accounting bool
		wantOK     bool
	}{
		{"1250.75", true, true},
		{"(1,234,567.8900)", true, true},
		{"9007199254740993.125", false, true},
		{"170141183460469231731687303715884105727", false, true},
		{"-170141183460469231731687303715884105728", false, true},
		{"-0.0001", true, true},
		{"12e-12", true, true},
		{"office-42", true, false},
		{"未过账", true, false},
		{"0000123", true, false},
		{"1,23", true, false},
		{"1/abc", false, false},
		{"1/0", false, false},
		{"1234567890123456789012345678901234567890abc", false, false},
	}
	for _, tc := range zeroAllocCases {
		allocs := testing.AllocsPerRun(50, func() {
			_, ok := ParseExactNum(tc.in, tc.accounting)
			if ok != tc.wantOK {
				t.Fatalf("%q: ok=%v want %v", tc.in, ok, tc.wantOK)
			}
		})
		if allocs != 0 {
			t.Fatalf("ParseExactNum(%q, %v) allocated %.0f times, want 0", tc.in, tc.accounting, allocs)
		}
	}
}

func TestParseExactNumBytesParityAndZeroAllocs(t *testing.T) {
	minInt64Str := strconv.FormatInt(math.MinInt64, 10)
	maxInt64Str := strconv.FormatInt(math.MaxInt64, 10)
	edgeBytes := [][]byte{
		nil,
		{},
		[]byte("   \t\r\n  "),
		[]byte("\u00a0\u3000"),
		[]byte("\u00a0123.45\u3000"),
		[]byte("\u00a0(1,234.56)\u2003"),
		[]byte("( \u00a0123.45\u3000 )"),
		[]byte("(-0)"),
		[]byte("(+0)"),
		[]byte("(0)"),
		[]byte("( 0 )"),
		[]byte("00,000"),
		[]byte("0,000"),
		[]byte("000,000"),
		[]byte("1,000"),
		[]byte("1,00"),
		[]byte("1e-18"),
		[]byte("1e-19"),
		[]byte("1e308"),
		[]byte("-1e308"),
		[]byte("1e-308"),
		[]byte("1e309"),
		[]byte("1e-309"),
		[]byte(minInt64Str),
		[]byte(maxInt64Str),
		[]byte("(9223372036854775808)"),
		[]byte("(-9223372036854775808)"),
		[]byte(minInt64Str + "/1"),
		[]byte("1/" + minInt64Str),
		[]byte("1/7"),
		[]byte("-1/7"),
		[]byte("(1/2)"),
		[]byte("1/0"),
		[]byte("1/-0"),
		[]byte("1/abc"),
		[]byte("123456789012345678901234567890/98765432109876543210987654321"),
		[]byte("170141183460469231731687303715884105727"),
		[]byte("-170141183460469231731687303715884105728"),
		[]byte("170141183460469231731687303715884105728"),
		[]byte("0000123"),
		[]byte("office-42"),
		[]byte("未过账"),
		[]byte("NaN"),
		[]byte("Infinity"),
		{0xff, '1', '2', 0xfe},
		bytes.Repeat([]byte("1"), maxSourceNumberBytes),
		bytes.Repeat([]byte("1"), maxSourceNumberBytes+1),
		append(append([]byte("\u00a0"), bytes.Repeat([]byte("9"), maxSourceNumberBytes)...), []byte("\u3000")...),
		append(append([]byte("\u00a0"), bytes.Repeat([]byte("9"), maxSourceNumberBytes+1)...), []byte("\u3000")...),
	}

	assertSame := func(name string, got ExactNum, gotOK bool, want ExactNum, wantOK bool) {
		t.Helper()
		if gotOK != wantOK {
			t.Fatalf("%s: ok=%v want %v", name, gotOK, wantOK)
		}
		if !gotOK {
			return
		}
		if got.IsFixed() != want.IsFixed() {
			t.Fatalf("%s: IsFixed=%v want %v", name, got.IsFixed(), want.IsFixed())
		}
		if got.IsFixed() {
			if got.lo != want.lo || got.hi != want.hi || got.scale != want.scale {
				t.Fatalf("%s: fixed mismatch got=%+v want=%+v", name, got, want)
			}
		}
		if got.Rat().Cmp(want.Rat()) != 0 {
			t.Fatalf("%s: rat got=%v want=%v", name, got.Rat(), want.Rat())
		}
	}

	for _, b := range edgeBytes {
		s := string(b)
		for _, accounting := range []bool{false, true} {
			want, wantOK := ParseExactNum(s, accounting)
			got, gotOK := ParseExactNumBytes(b, accounting)
			assertSame(fmt.Sprintf("ParseExactNumBytes(%q, %v)", s, accounting), got, gotOK, want, wantOK)
		}
		wantLit, wantLitOK := ParseExactLiteral(s)
		gotLit, gotLitOK := ParseExactLiteralBytes(b)
		assertSame(fmt.Sprintf("ParseExactLiteralBytes(%q)", s), gotLit, gotLitOK, wantLit, wantLitOK)
	}

	// Verify specific boundary expectations explicitly.
	if _, ok := ParseExactNumBytes([]byte("(-0)"), true); ok {
		t.Fatal("(-0) must be rejected")
	}
	if _, ok := ParseExactNumBytes([]byte("00,000"), true); ok {
		t.Fatal("00,000 must be rejected when accounting=true")
	}
	if n, ok := ParseExactNumBytes([]byte("1e-19"), false); !ok || n.IsFixed() {
		t.Fatalf("1e-19 should fall back to rat: n=%+v ok=%v", n, ok)
	}
	if n, ok := ParseExactNumBytes([]byte("1e308"), false); !ok || n.IsFixed() {
		t.Fatalf("1e308 should fall back to rat: n=%+v ok=%v", n, ok)
	}
	if n, ok := ParseExactNumBytes([]byte(minInt64Str), false); !ok || !n.IsFixed() || n.Rat().Cmp(big.NewRat(math.MinInt64, 1)) != 0 {
		t.Fatalf("MinInt64 failed: n=%+v ok=%v", n, ok)
	}

	zeroAllocBytes := []struct {
		in         []byte
		accounting bool
		wantOK     bool
	}{
		{[]byte("1250.75"), true, true},
		{[]byte("(1,234,567.8900)"), true, true},
		{[]byte("\u00a0123.45\u3000"), false, true},
		{[]byte("\u00a0(1,234.56)\u2003"), true, true},
		{[]byte(minInt64Str), false, true},
		{[]byte("(9223372036854775808)"), true, true},
		{[]byte("9007199254740993.125"), false, true},
		{[]byte("170141183460469231731687303715884105727"), false, true},
		{[]byte("-170141183460469231731687303715884105728"), false, true},
		{[]byte("-0.0001"), true, true},
		{[]byte("12e-12"), true, true},
		{[]byte("(-0)"), true, false},
		{[]byte("00,000"), true, false},
		{[]byte("0000123"), true, false},
		{[]byte("office-42"), true, false},
		{[]byte("未过账"), true, false},
		{[]byte("1,23"), true, false},
		{[]byte("1/abc"), false, false},
		{[]byte("1/0"), false, false},
		{[]byte{0xff, '1', '2', 0xfe}, true, false},
		{bytes.Repeat([]byte("1"), maxSourceNumberBytes+1), false, false},
		{nil, true, false},
		{[]byte{}, false, false},
	}
	for _, tc := range zeroAllocBytes {
		allocs := testing.AllocsPerRun(50, func() {
			_, ok := ParseExactNumBytes(tc.in, tc.accounting)
			if ok != tc.wantOK {
				t.Fatalf("%q: ok=%v want %v", tc.in, ok, tc.wantOK)
			}
		})
		if allocs != 0 {
			t.Fatalf("ParseExactNumBytes(%q, %v) allocated %.0f times, want 0", tc.in, tc.accounting, allocs)
		}
	}

	litZeroAlloc := []struct {
		in     []byte
		wantOK bool
	}{
		{[]byte("9007199254740993.125"), true},
		{[]byte(minInt64Str), true},
		{[]byte("0000123"), false},
		{[]byte("1,234.56"), false},
		{[]byte("未过账"), false},
	}
	for _, tc := range litZeroAlloc {
		allocs := testing.AllocsPerRun(50, func() {
			_, ok := ParseExactLiteralBytes(tc.in)
			if ok != tc.wantOK {
				t.Fatalf("ParseExactLiteralBytes(%q): ok=%v want %v", tc.in, ok, tc.wantOK)
			}
		})
		if allocs != 0 {
			t.Fatalf("ParseExactLiteralBytes(%q) allocated %.0f times, want 0", tc.in, allocs)
		}
	}
}

func TestFixed128CmpAndOverflowPromotion(t *testing.T) {
	// Test cmpFixed128 across extreme scale differences that would overflow naive scaling.
	samples := []string{
		"-170141183460469231731687303715884105728",
		"-170141183460469231731.687303715884105728",
		"-100000000000000000000000000000000000",
		"-9007199254740993.125",
		"-1.5",
		"-0.000000000000000001",
		"0",
		"0.000000000000000001",
		"0.000000000000000002",
		"1.5",
		"1.500000000000000000",
		"9007199254740993.125",
		"100000000000000000000000000000000000",
		"170141183460469231731.687303715884105727",
		"170141183460469231731687303715884105727",
	}
	parsed := make([]ExactNum, len(samples))
	rats := make([]*big.Rat, len(samples))
	for i, s := range samples {
		n, ok := ParseExactNum(s, false)
		if !ok || !n.IsFixed() {
			t.Fatalf("expected fixed128 for %q", s)
		}
		parsed[i] = n
		rats[i] = n.Rat()
	}
	for i := range parsed {
		for j := range parsed {
			got := parsed[i].Cmp(parsed[j])
			want := rats[i].Cmp(rats[j])
			if got != want {
				t.Fatalf("Cmp(%q, %q) = %d, want %d", samples[i], samples[j], got, want)
			}
		}
	}

	// Test accumulator lossless promotion on:
	// 1. int128 sum overflow
	// 2. int128 scale-alignment overflow (1e30 + 1e-18)
	// 3. uint128 sumSq overflow (scale > 9 and |x| >= 2^64 and cumulative sumSq > 2^128)
	// 4. fixedSamples promoted mid-stream when 1/7 arrives
	// 5. mergeMetrics fixed+fixed overflow and fixed+rat / rat+fixed merges
	scenarios := [][]string{
		{"150000000000000000000000000000000000000", "150000000000000000000000000000000000000", "-50000000000000000000000000000000000000"},
		{"-150000000000000000000000000000000000000", "-150000000000000000000000000000000000000"},
		{"1000000000000000000000000000000", "0.000000000000000001", "-1000000000000000000000000000000"},
		{"0.0000000001", "0.0000000002", "0.0000000003"}, // scale=10 -> sqScale=20 > 18 promotes for stddev
		{"20000000000000000000", "30000000000000000000"}, // |x| > 2^64 -> x^2 > 2^128 promotes for stddev
		{"10.5", "20.25", "1/7", "30.75", "-5.125"},      // rational mid-stream promotes fixedSamples & sum
		{"1000000000000000000", "1000000000000000000"},   // 1e18^2 = 1e36 fits uint128
	}
	// Add cumulative uint128 sumSq overflow: 400 copies of 1e18 (sumSq = 400e36 > 2^128 ≈ 340e36)
	many1e18 := make([]string, 400)
	for i := range many1e18 {
		many1e18[i] = "1000000000000000000"
	}
	scenarios = append(scenarios, many1e18)

	needs := metricNeeds{count: true, number: true, sum: true, sumSq: true, min: true, max: true, samples: true}
	aggs := []string{"count", "sum", "average", "min", "max", "stddev", "median", "p25", "p75", "p90", "p95"}

	for si, seq := range scenarios {
		var fastAcc, refAcc accumulator
		refAcc.flags = accFlagUseRat // force pure *big.Rat oracle
		memFast, memRef := &queryMemory{}, &queryMemory{}
		for _, s := range seq {
			ex, ok := ParseExactNum(s, false)
			if !ok {
				t.Fatalf("bad scenario input %q", s)
			}
			v := Value{Text: s, Numeric: true}
			if err := fastAcc.add(metricInput{value: v, exact: ex, hasExact: true}, needs, nil, memFast); err != nil {
				t.Fatalf("scenario %d fast add(%q): %v", si, s, err)
			}
			if err := refAcc.add(metricInput{value: v, number: ex.Rat()}, needs, nil, memRef); err != nil {
				t.Fatalf("scenario %d ref add(%q): %v", si, s, err)
			}
		}
		for _, agg := range aggs {
			got, err := fastAcc.result(t.Context(), agg, 6)
			if err != nil {
				t.Fatalf("scenario %d fast %s: %v", si, agg, err)
			}
			want, err := refAcc.result(t.Context(), agg, 6)
			if err != nil {
				t.Fatalf("scenario %d ref %s: %v", si, agg, err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("scenario %d %s mismatch: got %+v want %+v", si, agg, got, want)
			}
		}

		// Also test split + mergeMetrics at midpoint
		mid := len(seq) / 2
		left := make([]accumulator, 1)
		right := make([]accumulator, 1)
		memM := &queryMemory{}
		for i, s := range seq {
			ex, _ := ParseExactNum(s, false)
			inp := metricInput{value: Value{Text: s, Numeric: true}, exact: ex, hasExact: true}
			if i < mid {
				if err := left[0].add(inp, needs, nil, memM); err != nil {
					t.Fatalf("scenario %d left: %v", si, err)
				}
			} else {
				if err := right[0].add(inp, needs, nil, memM); err != nil {
					t.Fatalf("scenario %d right: %v", si, err)
				}
			}
		}
		if err := mergeMetrics(t.Context(), left, right, []metricNeeds{needs}, nil, memM); err != nil {
			t.Fatalf("scenario %d merge: %v", si, err)
		}
		for _, agg := range aggs {
			got, err := left[0].result(t.Context(), agg, 6)
			if err != nil {
				t.Fatalf("scenario %d merged %s: %v", si, agg, err)
			}
			want, err := refAcc.result(t.Context(), agg, 6)
			if err != nil {
				t.Fatalf("scenario %d ref %s: %v", si, agg, err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("scenario %d merged %s mismatch: got %+v want %+v", si, agg, got, want)
			}
		}
	}
}

func testScanWithProvenance(rows []Record) Scan {
	return func(ctx context.Context, needed []string, visit func(Record) error) error {
		for _, r := range rows {
			if err := ctx.Err(); err != nil {
				return err
			}
			vals := make(map[string]Value, len(needed))
			for _, id := range needed {
				if v, ok := r.Values[id]; ok {
					vals[id] = v
				}
			}
			if err := visit(Record{Number: r.Number, Values: vals, Sequence: r.Sequence, Origin: r.Origin}); err != nil {
				return err
			}
		}
		return nil
	}
}

func makeTestShardScanner(rows []Record, preParse bool) ShardScanner {
	return func(ctx context.Context, shardIndex, shardCount int, neededFields []string, visit func(SlotRecord) error) error {
		n := len(rows)
		start := shardIndex * n / shardCount
		end := (shardIndex + 1) * n / shardCount
		// Reuse a single Values slice per shard to prove caller buffer reuse is safe.
		buf := make([]Value, len(neededFields))
		for i := start; i < end; i++ {
			if err := ctx.Err(); err != nil {
				return err
			}
			rec := rows[i]
			for slot, id := range neededFields {
				v := rec.Values[id]
				if preParse && v.Numeric && !v.MissingCache && v.exact == nil {
					if ex, ok := parseAccountingExact(v.Text); ok {
						v.SetExact(ex)
					}
				}
				buf[slot] = v
			}
			if err := visit(SlotRecord{
				Number:   rec.Number,
				Values:   buf,
				Sequence: rec.Sequence,
				Origin:   rec.Origin,
			}); err != nil {
				return err
			}
		}
		return nil
	}
}

func TestRunShardedDifferentialAgainstSerial(t *testing.T) {
	fields := []Field{
		{ID: "C1", Name: "地区", Column: 1},
		{ID: "C2", Name: "部门", Column: 2},
		{ID: "C3", Name: "产品", Column: 3},
		{ID: "C4", Name: "月份", Column: 4},
		{ID: "C5", Name: "金额", Column: 5, Numeric: true},
		{ID: "C6", Name: "成本", Column: 6, Numeric: true},
		{ID: "C7", Name: "日期", Column: 7},
	}

	rng := rand.New(rand.NewSource(2026120201))
	regions := []string{"华东", "华北", "华南", "西南", "西北", "东北"}
	depts := []string{"零售", "对公", "资管", "投行"}
	prods := []string{"债券", "基金", "理财", "票据", "存款"}
	months := []string{"2025-01", "2025-02", "2025-03", "2026-01", "2026-02", "2026-03"}
	amounts := []Value{
		{Text: "100.25", Numeric: true},
		{Text: "9007199254740993.125", Numeric: true},
		{Text: "-9007199254740993.125", Numeric: true},
		{Text: "(1,234.50)", Numeric: true},
		{Text: "1/7", Numeric: true},
		{Text: "12e-6", Numeric: true},
		{Text: "0", Numeric: true},
		{Text: "150000000000000000000000000000000000000", Numeric: true}, // triggers int128 overflow promotion!
		{Text: "bad_num", Numeric: true},                                 // triggers invalid number issue
		{Text: "000123", Numeric: false, Textual: true},                  // triggers non-numeric text issue
		{Text: "42", MissingCache: true},                                 // triggers missing_cache issue
		{Text: ""},
	}
	costs := []Value{
		{Text: "50.50", Numeric: true},
		{Text: "120.75", Numeric: true},
		{Text: "1/3", Numeric: true},
		{Text: "0", Numeric: true},
		{Text: "bad_cost", Numeric: true},
	}

	originA := &SourceOrigin{Input: 0, Book: "A.xlsx", File: "A.xlsx", Sheet: "S1", Columns: []int{1, 2, 3, 4, 5, 6, 7}}
	rows := make([]Record, 1200)
	for i := range rows {
		m := months[rng.Intn(len(months))]
		day := fmt.Sprintf("%s-%02d", m, 1+rng.Intn(28))
		rows[i] = Record{
			Number:   i + 2,
			Sequence: int64(i + 1),
			Origin:   originA,
			Values: map[string]Value{
				"C1": {Text: regions[rng.Intn(len(regions))], Textual: true},
				"C2": {Text: depts[rng.Intn(len(depts))], Textual: true},
				"C3": {Text: prods[rng.Intn(len(prods))], Textual: true},
				"C4": {Text: m, Textual: true},
				"C5": amounts[rng.Intn(len(amounts))],
				"C6": costs[rng.Intn(len(costs))],
				"C7": {Text: day, Display: day, Textual: true},
			},
		}
	}

	queries := []struct {
		name string
		q    Query
	}{
		{
			name: "0-row-0-col-all-aggs",
			q: Query{
				Source:    "wb:diff",
				Precision: 4,
				Metrics: []Metric{
					{Field: "C5", Aggregate: "sum"},
					{Field: "C5", Aggregate: "average"},
					{Field: "C5", Aggregate: "min"},
					{Field: "C5", Aggregate: "max"},
					{Field: "C5", Aggregate: "stddev"},
					{Field: "C5", Aggregate: "median"},
				},
			},
		},
		{
			name: "1-row-0-col-quantiles-distinct-formula-topother",
			q: Query{
				Source:    "wb:diff",
				Rows:      []string{"C1"},
				Sort:      "value_desc",
				Top:       3,
				TopOther:  true,
				Precision: 4,
				Metrics: []Metric{
					{Field: "C5", Aggregate: "sum", Comparison: "percent_grand"},
					{Field: "C5", Aggregate: "p95"},
					{Field: "C5", Aggregate: "distinct"},
					{Aggregate: "count", Comparison: "running_total"},
					{Aggregate: "formula", Formula: "SUM([C5]) / COUNT([C5])"},
					{Field: "C6", Aggregate: "stddev"},
				},
			},
		},
		{
			name: "2-row-1-col-parent-comparisons-having",
			q: Query{
				Source:     "wb:diff",
				Rows:       []string{"C1", "C2"},
				Columns:    []string{"C4"},
				Sort:       "label_asc",
				ColumnSort: "value_desc",
				Precision:  4,
				Having:     []Filter{{Field: "M0", Op: "gt", Value: "0"}},
				Metrics: []Metric{
					{Field: "C6", Aggregate: "sum", Comparison: "percent_parent"},
					{Field: "C6", Aggregate: "average", Comparison: "rank_parent"},
					{Field: "C6", Aggregate: "max", Comparison: "yoy_pct", ComparisonAxis: "columns"},
					{Field: "C6", Aggregate: "min", Comparison: "moving_avg", ComparisonAxis: "columns", ComparisonWindow: 2},
				},
			},
		},
		{
			name: "3-row-transforms-expr-filters-issues",
			q: Query{
				Source:      "wb:diff",
				Rows:        []string{"C1", "D_ym", "D_bucket"},
				Sort:        "label_desc",
				Top:         10,
				Precision:   4,
				FilterLogic: "or",
				Filters: []Filter{
					{Field: "C6", Op: "between", Value: "10..200"},
					{Field: "C7", Op: "gte", Value: "2026-01-01"},
				},
				DashboardFilters: []Filter{
					{Field: "C1", Op: "in", Value: "华东,华北,华南,西南"},
				},
				Transforms: []Transform{
					{ID: "D_ym", Name: "年月", Source: "C7", Op: "yearmonth"},
					{ID: "D_num", Name: "显式数", Source: "C5", Op: "number"},
					{ID: "D_diff", Name: "差额", Op: "expr", Arg: "[D_num] - [C6]"},
					{ID: "D_bucket", Name: "分档", Source: "C6", Op: "bucket", Arg: "<60:低;60..100:中;else:高"},
				},
				Metrics: []Metric{
					{Field: "D_diff", Aggregate: "sum"},
					{Field: "C5", Aggregate: "p25"},
					{Field: "C5", Aggregate: "p75"},
					{Field: "C5", Aggregate: "p90"},
				},
			},
		},
		{
			name: "empty-result-after-filter",
			q: Query{
				Source:  "wb:diff",
				Rows:    []string{"C1"},
				Columns: []string{"C2"},
				Filters: []Filter{{Field: "C1", Op: "eq", Value: "不存在"}},
				Metrics: []Metric{{Field: "C5", Aggregate: "sum"}, {Field: "C5", Aggregate: "average"}},
			},
		},
	}

	for _, tc := range queries {
		t.Run(tc.name, func(t *testing.T) {
			want, err := Run(t.Context(), tc.q, fields, testScanWithProvenance(rows), nil)
			if err != nil {
				t.Fatalf("serial Run failed: %v", err)
			}
			for _, preParse := range []bool{false, true} {
				for _, shardCount := range []int{1, 2, 4, 8} {
					var progressMu sync.Mutex
					var lastProg int64
					got, err := RunSharded(t.Context(), tc.q, fields, shardCount, makeTestShardScanner(rows, preParse), func(n int64) {
						progressMu.Lock()
						defer progressMu.Unlock()
						if n < lastProg {
							t.Errorf("non-monotonic progress: %d < %d", n, lastProg)
						}
						lastProg = n
					})
					if err != nil {
						t.Fatalf("RunSharded(shards=%d, preParse=%v) failed: %v", shardCount, preParse, err)
					}
					if !reflect.DeepEqual(got, want) {
						t.Fatalf("RunSharded(shards=%d, preParse=%v) mismatch vs serial:\ngot  scanned=%d included=%d issues=%d(trunc=%v) grand=%+v rows=%d\nwant scanned=%d included=%d issues=%d(trunc=%v) grand=%+v rows=%d",
							shardCount, preParse,
							got.Scanned, got.Included, len(got.Issues), got.IssuesTruncated, got.MetricGrand, len(got.Rows),
							want.Scanned, want.Included, len(want.Issues), want.IssuesTruncated, want.MetricGrand, len(want.Rows))
					}
					if lastProg != want.Scanned {
						t.Fatalf("final progress=%d want %d", lastProg, want.Scanned)
					}
				}
			}
		})
	}

	// Also verify Tree layout (root, middle, leaf) across shardCount=1,2,4,8
	treeQ := Query{
		Source:    "wb:tree",
		Layout:    "tree",
		Rows:      []string{"C1", "C2", "C3"},
		Sort:      "value_desc",
		Precision: 4,
		Metrics:   []Metric{{Field: "C6", Aggregate: "sum"}, {Field: "C6", Aggregate: "median"}, {Field: "C5", Aggregate: "distinct"}},
	}
	for _, path := range [][]string{nil, {"华东"}, {"华东", "零售"}} {
		want, err := RunTreeLevel(t.Context(), treeQ, fields, path, testScanWithProvenance(rows), nil)
		if err != nil {
			t.Fatalf("serial RunTreeLevel(%v): %v", path, err)
		}
		for _, shardCount := range []int{1, 2, 4, 8} {
			got, err := RunTreeLevelSharded(t.Context(), treeQ, fields, path, shardCount, makeTestShardScanner(rows, true), nil)
			if err != nil {
				t.Fatalf("RunTreeLevelSharded(%v, shards=%d): %v", path, shardCount, err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("tree path=%v shards=%d mismatch", path, shardCount)
			}
		}
	}
}

func TestRunShardedErrorPrecedenceAndCaps(t *testing.T) {
	fields := sampleFields()
	q := Query{Source: "wb:err", Rows: []string{"C1"}, Value: "C3", Aggregate: "sum"}

	// 1. Lowest-shard-index error precedence while sibling returns context.Canceled
	errShard1 := errors.New("shard 1 boom")
	errShard3 := errors.New("shard 3 boom")
	var shard3Started sync.WaitGroup
	shard3Started.Add(1)
	scanner := func(ctx context.Context, idx, count int, needed []string, visit func(SlotRecord) error) error {
		switch idx {
		case 0:
			<-ctx.Done()
			return ctx.Err()
		case 1:
			shard3Started.Wait()
			return errShard1
		case 2:
			<-ctx.Done()
			return ctx.Err()
		case 3:
			shard3Started.Done()
			time.Sleep(5 * time.Millisecond)
			return errShard3
		}
		return nil
	}
	_, err := RunSharded(t.Context(), q, fields, 4, scanner, nil)
	if !errors.Is(err, errShard1) {
		t.Fatalf("expected lowest non-canceled error %v, got %v", errShard1, err)
	}

	// 2. Sibling error wins over secondary context.Canceled on shard 0
	errShard2 := errors.New("shard 2 root cause")
	scanner2 := func(ctx context.Context, idx, count int, needed []string, visit func(SlotRecord) error) error {
		if idx == 2 {
			return errShard2
		}
		<-ctx.Done()
		return ctx.Err()
	}
	_, err = RunSharded(t.Context(), q, fields, 4, scanner2, nil)
	if !errors.Is(err, errShard2) {
		t.Fatalf("expected root cause %v (not shard 0 cancel), got %v", errShard2, err)
	}

	// 3. Parent context cancellation takes precedence
	pCtx, pCancel := context.WithCancel(t.Context())
	pCancel()
	_, err = RunSharded(pCtx, q, fields, 4, scanner2, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected parent context.Canceled, got %v", err)
	}

	// 4. Global MaxGroupKeys enforced across shards (4 shards * 1500 unique keys = 6000 > 5000)
	groupCapScanner := func(ctx context.Context, idx, count int, needed []string, visit func(SlotRecord) error) error {
		buf := make([]Value, len(needed))
		for i := range 1500 {
			key := fmt.Sprintf("s%d_g%d", idx, i)
			for slot, id := range needed {
				if id == "C1" {
					buf[slot] = Value{Text: key}
				} else {
					buf[slot] = ValueWithNumber("1", "1", true, ExactNum{lo: 1})
				}
			}
			if err := visit(SlotRecord{Number: idx*1500 + i + 2, Values: buf}); err != nil {
				return err
			}
		}
		return nil
	}
	if _, err := RunSharded(t.Context(), q, fields, 4, groupCapScanner, nil); err == nil {
		t.Fatal("expected MaxGroupKeys error across shards")
	}

	// 5. Global MaxColumns enforced across shards (4 shards * 10 cols = 40 > 32)
	colQ := Query{Source: "wb:col", Rows: []string{"C1"}, Columns: []string{"C2"}, Value: "C3", Aggregate: "sum"}
	colCapScanner := func(ctx context.Context, idx, count int, needed []string, visit func(SlotRecord) error) error {
		buf := make([]Value, len(needed))
		for i := range 10 {
			for slot, id := range needed {
				switch id {
				case "C1":
					buf[slot] = Value{Text: "G"}
				case "C2":
					buf[slot] = Value{Text: fmt.Sprintf("s%d_c%d", idx, i)}
				default:
					buf[slot] = ValueWithNumber("1", "1", true, ExactNum{lo: 1})
				}
			}
			if err := visit(SlotRecord{Number: idx*10 + i + 2, Values: buf}); err != nil {
				return err
			}
		}
		return nil
	}
	if _, err := RunSharded(t.Context(), colQ, fields, 4, colCapScanner, nil); err == nil {
		t.Fatal("expected MaxColumns error across shards")
	}

	// 6. Global MaxQuantileSamples enforced across shards (4 shards * 70000 = 280000 > 250000)
	quantQ := Query{Source: "wb:quant", Rows: []string{"C1"}, Value: "C3", Aggregate: "median"}
	var totalVisited atomic.Int64
	quantCapScanner := func(ctx context.Context, idx, count int, needed []string, visit func(SlotRecord) error) error {
		buf := make([]Value, len(needed))
		one, _ := ParseExactNum("1", false)
		for i := range 70000 {
			for slot, id := range needed {
				if id == "C1" {
					buf[slot] = Value{Text: "G"}
				} else {
					buf[slot] = ValueWithNumber("1", "1", true, one)
				}
			}
			totalVisited.Add(1)
			if err := visit(SlotRecord{Number: idx*70000 + i + 2, Values: buf}); err != nil {
				return err
			}
		}
		return nil
	}
	if _, err := RunSharded(t.Context(), quantQ, fields, 4, quantCapScanner, nil); !errors.Is(err, errQuantileLimit) {
		t.Fatalf("expected errQuantileLimit across shards, got %v", err)
	}
}

func TestQueryNeededFieldsAndDisplayDetection(t *testing.T) {
	fields := sampleFields()

	// Pure numeric/string query: needsDisplay == false
	q1 := Query{
		Source:    "wb:t",
		Rows:      []string{"C1"},
		Value:     "C3",
		Aggregate: "sum",
		Filters:   []Filter{{Field: "C3", Op: "gt", Value: "100"}},
	}
	need, needsDisplay, err := QueryNeededFields(q1, fields)
	if err != nil || needsDisplay || !reflect.DeepEqual(need, []string{"C1", "C3"}) {
		t.Fatalf("q1: need=%v needsDisplay=%v err=%v", need, needsDisplay, err)
	}

	// Date filter -> needsDisplay == true
	q2 := q1
	q2.Filters = []Filter{{Field: "C4", Op: "between", Value: "2026-01-01..2026-12-31"}}
	need, needsDisplay, err = QueryNeededFields(q2, fields)
	if err != nil || !needsDisplay || !reflect.DeepEqual(need, []string{"C1", "C3", "C4"}) {
		t.Fatalf("q2: need=%v needsDisplay=%v err=%v", need, needsDisplay, err)
	}

	// Date/time transform -> needsDisplay == true
	q3 := q1
	q3.Transforms = []Transform{{ID: "D_ym", Name: "月份", Source: "C4", Op: "yearmonth"}}
	q3.Rows = []string{"D_ym"}
	need, needsDisplay, err = QueryNeededFields(q3, fields)
	if err != nil || !needsDisplay || !reflect.DeepEqual(need, []string{"C3", "C4"}) {
		t.Fatalf("q3: need=%v needsDisplay=%v err=%v", need, needsDisplay, err)
	}

	// Tree layout omits unexpanded descendant row dimensions
	qTree := Query{Source: "wb:t", Layout: "tree", Rows: []string{"C1", "C2", "C4"}, Value: "C3", Aggregate: "sum"}
	need, needsDisplay, err = QueryNeededFields(qTree, fields)
	if err != nil || needsDisplay || !reflect.DeepEqual(need, []string{"C1", "C3"}) {
		t.Fatalf("qTree root: need=%v needsDisplay=%v err=%v", need, needsDisplay, err)
	}
	need, needsDisplay, err = QueryNeededFields(qTree, fields, "北京")
	if err != nil || needsDisplay || !reflect.DeepEqual(need, []string{"C1", "C2", "C3"}) {
		t.Fatalf("qTree child: need=%v needsDisplay=%v err=%v", need, needsDisplay, err)
	}
}

func BenchmarkParseExactNumLedger(b *testing.B) {
	inputs := []string{"1250.75", "-0.0001", "(1,234.56)", "9007199254740993.125", "12e-12", "1/7", "000023", "未过账"}
	b.ReportAllocs()
	for b.Loop() {
		for i, input := range inputs {
			_, ok := ParseExactNum(input, true)
			if ok != (i < 6) {
				b.Fatal(input, ok)
			}
		}
	}
}

func BenchmarkParseExactNumBytesLedger(b *testing.B) {
	inputs := [][]byte{
		[]byte("1250.75"),
		[]byte("-0.0001"),
		[]byte("(1,234.56)"),
		[]byte("9007199254740993.125"),
		[]byte("12e-12"),
		[]byte("1/7"),
		[]byte("000023"),
		[]byte("未过账"),
	}
	b.ReportAllocs()
	for b.Loop() {
		for i, input := range inputs {
			_, ok := ParseExactNumBytes(input, true)
			if ok != (i < 6) {
				b.Fatal(string(input), ok)
			}
		}
	}
}

func BenchmarkParseExactNumBytesFixedZeroAlloc(b *testing.B) {
	inputs := [][]byte{
		[]byte("1250.75"),
		[]byte("-0.0001"),
		[]byte("(1,234.56)"),
		[]byte("9007199254740993.125"),
		[]byte("12e-12"),
		[]byte("000023"),
		[]byte("未过账"),
	}
	b.ReportAllocs()
	for b.Loop() {
		for i, input := range inputs {
			_, ok := ParseExactNumBytes(input, true)
			if ok != (i < 5) {
				b.Fatal(string(input), ok)
			}
		}
	}
}

func BenchmarkPivotEngineSerialVsSharded(b *testing.B) {
	const numRows = 50000
	fields := sampleFields()

	buildDataset := func(amtFn func(i int) string) ([]Record, []Value, []Value, []Value) {
		rows := make([]Record, numRows)
		slotC1 := make([]Value, numRows)
		slotC2 := make([]Value, numRows)
		slotC3 := make([]Value, numRows)
		for i := range numRows {
			c1 := Value{Text: strconv.Itoa(i % 20)}
			c2 := Value{Text: strconv.Itoa(i % 4)}
			amtText := amtFn(i)
			ex, _ := ParseExactNum(amtText, false)
			c3Raw := Value{Text: amtText, Numeric: true}
			c3Pre := ValueWithNumber(amtText, amtText, true, ex)
			rows[i] = Record{Number: i + 2, Values: map[string]Value{"C1": c1, "C2": c2, "C3": c3Raw}}
			slotC1[i] = c1
			slotC2[i] = c2
			slotC3[i] = c3Pre
		}
		return rows, slotC1, slotC2, slotC3
	}

	runBenchSuite := func(b *testing.B, q Query, rows []Record, slotC1, slotC2, slotC3 []Value, hasCol bool) {
		b.Run("serial-Run-map", func(b *testing.B) {
			scan := testScan(rows)
			b.ReportAllocs()
			for b.Loop() {
				r, err := Run(b.Context(), q, fields, scan, nil)
				if err != nil || r.Included != numRows {
					b.Fatal(err, r.Included)
				}
			}
		})

		fastShardScanner := func(ctx context.Context, shardIndex, shardCount int, neededFields []string, visit func(SlotRecord) error) error {
			start := shardIndex * numRows / shardCount
			end := (shardIndex + 1) * numRows / shardCount
			if hasCol {
				buf := make([]Value, 3)
				for i := start; i < end; i++ {
					buf[0] = slotC1[i]
					buf[1] = slotC2[i]
					buf[2] = slotC3[i]
					if err := visit(SlotRecord{Number: i + 2, Values: buf}); err != nil {
						return err
					}
				}
			} else {
				buf := make([]Value, 2)
				for i := start; i < end; i++ {
					buf[0] = slotC1[i]
					buf[1] = slotC3[i]
					if err := visit(SlotRecord{Number: i + 2, Values: buf}); err != nil {
						return err
					}
				}
			}
			return nil
		}

		for _, shards := range []int{1, 4, 8} {
			b.Run(fmt.Sprintf("sharded-slots-%d", shards), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					r, err := RunSharded(b.Context(), q, fields, shards, fastShardScanner, nil)
					if err != nil || r.Included != numRows {
						b.Fatal(err, r.Included)
					}
				}
			})
		}
	}

	b.Run("ledger-6metrics-with-stddev", func(b *testing.B) {
		rows, s1, s2, s3 := buildDataset(func(i int) string {
			return fmt.Sprintf("%d.%02d", 10000+i%50000, i%100)
		})
		q := Query{
			Source:    "wb:bench50k",
			Rows:      []string{"C1"},
			Columns:   []string{"C2"},
			Precision: 4,
			Metrics: []Metric{
				{Field: "C3", Aggregate: "sum"},
				{Field: "C3", Aggregate: "average"},
				{Field: "C3", Aggregate: "min"},
				{Field: "C3", Aggregate: "max"},
				{Field: "C3", Aggregate: "stddev"},
				{Field: "C3", Aggregate: "count"},
			},
		}
		runBenchSuite(b, q, rows, s1, s2, s3, true)
	})

	b.Run("audit-9007T-sum-no-col", func(b *testing.B) {
		rows, s1, s2, s3 := buildDataset(func(i int) string {
			return "9007199254740993." + strconv.Itoa(1000+i%100)
		})
		q := Query{
			Source:    "wb:bench50k",
			Rows:      []string{"C1"},
			Value:     "C3",
			Aggregate: "sum",
			Precision: 4,
		}
		runBenchSuite(b, q, rows, s1, s2, s3, false)
	})
}
