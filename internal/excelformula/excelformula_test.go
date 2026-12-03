package excelformula

import (
	"strconv"
	"strings"
	"testing"
	"unicode"
)

func referenceFoldRune(r rune) rune {
	if r < 0x80 {
		if r >= 'a' && r <= 'z' {
			return r - ('a' - 'A')
		}
		return r
	}
	minimum := r
	for folded := unicode.SimpleFold(r); folded != r; folded = unicode.SimpleFold(folded) {
		if folded < minimum {
			minimum = folded
		}
	}
	return minimum
}

func referenceFoldString(s string) string {
	ascii := true
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			ascii = false
			break
		}
	}
	if ascii {
		return strings.ToUpper(s)
	}
	var out strings.Builder
	out.Grow(len(s))
	for _, r := range s {
		out.WriteRune(referenceFoldRune(r))
	}
	return out.String()
}

func referenceParseDecimal(raw string) (Decimal, bool) {
	s := raw
	negative := false
	if len(s) > 0 && (s[0] == '+' || s[0] == '-') {
		if s[0] == '-' {
			negative = true
		}
		s = s[1:]
	}
	var exponent int64
	if at := strings.IndexAny(s, "eE"); at >= 0 {
		var err error
		exponent, err = strconv.ParseInt(s[at+1:], 10, 32)
		if err != nil {
			return Decimal{}, false
		}
		s = s[:at]
	}
	point, digits := false, 0
	for _, ch := range s {
		if ch == '.' && !point {
			point = true
			continue
		}
		if ch < '0' || ch > '9' {
			return Decimal{}, false
		}
		digits++
		if point {
			exponent--
		}
	}
	if digits == 0 {
		return Decimal{}, false
	}
	s = strings.TrimLeft(strings.ReplaceAll(s, ".", ""), "0")
	if s == "" {
		return Decimal{Digits: "0"}, true
	}
	tail := len(s) - len(strings.TrimRight(s, "0"))
	exponent += int64(tail)
	s = s[:len(s)-tail]
	return Decimal{Digits: s, Exponent: exponent, Negative: negative}, true
}

func TestFoldRuneCJKFastPathExhaustive(t *testing.T) {
	ranges := [][2]rune{
		{0x3000, 0x30FF},
		{0x3400, 0x4DBF},
		{0x4E00, 0x9FFF},
		{0xAC00, 0xD7AF},
	}
	for _, rng := range ranges {
		for r := rng[0]; r <= rng[1]; r++ {
			if got := unicode.SimpleFold(r); got != r {
				t.Fatalf("rune U+%04X has SimpleFold U+%04X, not caseless", r, got)
			}
			if got, want := FoldRune(r), referenceFoldRune(r); got != want {
				t.Fatalf("FoldRune(U+%04X) = U+%04X, want U+%04X", r, got, want)
			}
		}
	}
}

func TestFoldStringParityAndZeroAlloc(t *testing.T) {
	cases := []string{
		"",
		"ABC123-_",
		"hello world",
		"MixedCase123",
		"北京市朝阳区订单编号2026",
		"ひらがなカタカナ漢字한글",
		"北京市abc订单",
		"北京市ABC订单",
		"straße",
		"Äpfel und Öl",
		"Ωω\u2126",
		"\u212A",
		"\u017F",
		"ＡａＺｚ",
		"\xff",
		"中文\x80abc",
		"中文\x80",
		"\xed\xa0\x80",
		"\uFFFD",
		"中文\uFFFD123",
	}
	for _, s := range cases {
		if got, want := FoldString(s), referenceFoldString(s); got != want {
			t.Fatalf("FoldString(%q) = %q, want %q", s, got, want)
		}
	}
	zeroAllocCases := []string{
		"",
		"ORDER-2026-000123",
		"北京市朝阳区订单编号2026",
		"ひらがなカタカナ한글123",
		"Ω",
		"中文\uFFFD123",
	}
	for _, s := range zeroAllocCases {
		allocs := testing.AllocsPerRun(100, func() {
			if got := FoldString(s); got != s {
				t.Fatalf("expected identity fold for %q, got %q", s, got)
			}
		})
		if allocs != 0 {
			t.Fatalf("FoldString(%q) allocated %.0f times, want 0", s, allocs)
		}
	}
}

func TestParseDecimalParityAndZeroAlloc(t *testing.T) {
	cases := []string{
		"", "+", "-", ".", "+.", "-.", "e5", ".e5", "1e", "1e+", "1e-", "1e2e3",
		"1.2.3", "1.2.3e4", "1a2", "1a2e3", " 123", "123 ", "1e_2",
		"1e999999999999", "1e-999999999999",
		"0", "+0", "-0", "000", "0.0", "-0.00", "+00.000", "-0.0e-100",
		"1", "+1", "-1", "123", "12300", "-000450", "+00450",
		"5.", "1200.00", "120.00e3", "-001200.000e-2",
		".5", ".0050", "0.0012300", "-0.050e2", "00.050E+4",
		"12.34", "001.0200", "-1.5e-3", "1.23E+10", "9007199254740993.31",
		"1e2147483647", "1e-2147483648", "1e2147483648",
	}
	for _, s := range cases {
		got, gotOK := ParseDecimal(s)
		want, wantOK := referenceParseDecimal(s)
		if gotOK != wantOK || got != want {
			t.Fatalf("ParseDecimal(%q) = (%+v, %v), want (%+v, %v)", s, got, gotOK, want, wantOK)
		}
	}
	zeroAllocCases := []string{
		"12300", "-000450", "1200.00", "5.", "0.0012300", ".5", "0.050e2", "0.000",
	}
	for _, s := range zeroAllocCases {
		allocs := testing.AllocsPerRun(100, func() {
			if _, ok := ParseDecimal(s); !ok {
				t.Fatalf("ParseDecimal(%q) failed", s)
			}
		})
		if allocs != 0 {
			t.Fatalf("ParseDecimal(%q) allocated %.0f times, want 0", s, allocs)
		}
	}
}

var benchFoldSink string
var benchDecimalSink Decimal

func BenchmarkFoldStringASCIIUpper(b *testing.B) {
	s := "ORDER-2026-000123-ABCDEF"
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		benchFoldSink = FoldString(s)
	}
}

func BenchmarkFoldStringASCIIMixed(b *testing.B) {
	s := "Order-2026-000123-AbcDef"
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		benchFoldSink = FoldString(s)
	}
}

func BenchmarkFoldStringCJK(b *testing.B) {
	s := "北京市朝阳区建国门外大街财务明细表2026"
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		benchFoldSink = FoldString(s)
	}
}

func BenchmarkFoldStringCJKMixedASCII(b *testing.B) {
	s := "北京市朝阳区Order-2026-Abc"
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		benchFoldSink = FoldString(s)
	}
}

func BenchmarkParseDecimalInteger(b *testing.B) {
	s := "123456789000"
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		benchDecimalSink, _ = ParseDecimal(s)
	}
}

func BenchmarkParseDecimalSmallFraction(b *testing.B) {
	s := "0.001234500"
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		benchDecimalSink, _ = ParseDecimal(s)
	}
}

func BenchmarkParseDecimalStraddleDot(b *testing.B) {
	s := "9007199254740993.31"
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		benchDecimalSink, _ = ParseDecimal(s)
	}
}
