package searchtext

import (
	"bytes"
	"strings"
	"testing"
	"unicode"
)

func TestSearchTextQueryMatchesUnicodeToLowerExhaustive(t *testing.T) {
	needles := []string{"", "a", "i", "k", "s", "z", "-", "0", "ik", "audit-tail-end", "needle-xyz", "σ", "审计", "000123"}
	queries := make([]Query, len(needles))
	for i, n := range needles {
		queries[i] = CompileLower(n)
	}
	// Verify every Unicode code point r in [0, MaxRune] embedded in ASCII padding.
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if r >= 0xD800 && r <= 0xDFFF {
			continue
		}
		s := "x" + string(r) + "y"
		b := []byte(s)
		lowerS := strings.ToLower(s)
		for idx, q := range queries {
			if idx > 8 {
				continue
			}
			want := strings.Contains(lowerS, q.needle)
			if got := q.Contains(s); got != want {
				t.Fatalf("U+%04X needle=%q contains=%v want=%v", r, q.needle, got, want)
			}
			if got := q.ContainsBytes(b); got != want {
				t.Fatalf("U+%04X needle=%q containsBytes=%v want=%v", r, q.needle, got, want)
			}
		}
	}
	// Verify rich mixed Chinese/ASCII/Unicode/invalid UTF-8 haystacks.
	haystacks := []string{
		"费用报销 Ledger entry with mixed CASE and a quoted field",
		"审计 AuDiT-TaIl-EnD 完成",
		"温度 Kelvin 和 İstanbul 测试",
		"İK",
		"Kİ",
		"Greek ΑΣΣς",
		"\xff\xfeInvalid\x80UTF8-Needle-XYZ",
		"short",
		"",
	}
	for _, h := range haystacks {
		b := []byte(h)
		lowerH := strings.ToLower(h)
		for _, q := range queries {
			want := strings.Contains(lowerH, q.needle)
			if got := q.Contains(h); got != want {
				t.Fatalf("haystack=%q needle=%q contains=%v want=%v", h, q.needle, got, want)
			}
			if got := q.ContainsBytes(b); got != want {
				t.Fatalf("haystack=%q needle=%q containsBytes=%v want=%v", h, q.needle, got, want)
			}
		}
	}
}

func TestLiteralSearchAgreesWithUnicodeLower(t *testing.T) {
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if lower := unicode.ToLower(r); r != lower && (literalSearchRune(lower) || literalSearchRune(r)) {
			t.Fatalf("case mapping %U -> %U crosses a literal search rune", r, lower)
		}
	}
	for _, value := range []string{"审计 00012.30 Kİ", "审核编號２０５", "ΑΣΣς", "\xff原文\xfe", "AZ[\\]az"} {
		for _, input := range []string{"", "审计", "00012.30", " 0", "K", "i", "ς", "原文", "�", "[\\]", "２０５"} {
			needle := strings.ToLower(input)
			q := CompileLower(needle)
			if q.Contains(value) != strings.Contains(strings.ToLower(value), needle) {
				t.Fatalf("query %q value %q", input, value)
			}
		}
	}
}

func TestSearchAnchorScoring(t *testing.T) {
	// Anchor scoring demotes common tabular delimiters ('-', '_', '/', ':', '.', ',').
	q1 := CompileLower("audit-tail-end-marker")
	if q1.anchorLower == '-' {
		t.Fatalf("expected rare letter anchor instead of '-', got %q", q1.anchorLower)
	}
	q2 := CompileLower("audit-tail-end")
	if q2.anchorLower != 'u' {
		t.Fatalf("expected anchor 'u' for audit-tail-end, got %q", q2.anchorLower)
	}
	// Exercise both storage forms with repeated upper-case anchors.
	bigUpper := bytes.Repeat([]byte("UUUUUUUUUU"), 1000)
	if q2.ContainsBytes(bigUpper) || q2.Contains(string(bigUpper)) {
		t.Fatal("unexpected match in repeated U buffer")
	}
	bigHit := append(append([]byte(nil), bigUpper...), []byte("AUDIT-TAIL-END")...)
	if !q2.ContainsBytes(bigHit) || !q2.Contains(string(bigHit)) {
		t.Fatal("missed match at tail of repeated U buffer")
	}
}

func TestAdjacentCaseAnchorsAdvance(t *testing.T) {
	// The first uppercase candidate fails. The lowercase candidate starts
	// immediately afterwards, so there is no gap to scan between the two.
	for _, tail := range []string{"", strings.Repeat(".", 31), strings.Repeat(".", 256)} {
		for _, prefix := range []string{"Zza", "Zzx", "ZZza", "ZzZzZa", "Zzx..Za", "aZza"} {
			value := prefix + tail
			for _, needle := range []string{"za", "aza"} {
				q := CompileLower(needle)
				want := strings.Contains(strings.ToLower(value), needle)
				if q.Contains(value) != want || q.ContainsBytes([]byte(value)) != want {
					t.Fatalf("query %q, prefix %q, padding %d: want %v", needle, prefix, len(tail), want)
				}
			}
		}
	}
}

func TestRawIndexUsesSourceOffsetsAcrossCaseChanges(t *testing.T) {
	for _, tail := range []string{"", strings.Repeat("x", 128)} {
		for _, tc := range []struct{ prefix, hit, query string }{
			{"İK费用", "NoRTh", "north"}, {"Z", "za", "za"},
			{"中K", "费用", "费用"}, {"\xffX", "456", "456"},
		} {
			q := CompileLower(tc.query)
			data := []byte(tc.prefix + tc.hit + tail + tc.hit)
			if i, known := q.RawIndex(data); !known || i != len(tc.prefix) || q.UnmatchedPrefix(data) != i {
				t.Fatal(tc, i, known)
			}
		}
	}
	for _, needle := range []string{"ik", "k", "i", "σ", "a123i"} {
		q := CompileLower(needle)
		if _, known := q.RawIndex([]byte("İKΣ")); known {
			t.Fatal("unsafe source offset", needle)
		}
	}
}

func TestSearchMixedCJKASCII(t *testing.T) {
	queries := []string{
		"北京abc",
		"订单a001",
		"i北京",
		"北京i",
		"ii北京",
		"k北京",
		"北京k",
		"a北京kkk",
		"北京a上海",
		"item-00999",
		"i000k",
		"café",
	}
	haystacks := []string{
		"",
		"北京",
		"北京ABC",
		"prefix-北京aBc-suffix",
		"订单A001",
		"订单a001",
		"订单B001",
		"\u0130北京", // İ北京
		"北京\u0130", // 北京İ
		"\u0130i北京",
		"i\u0130北京",
		"\u212a北京", // K北京
		"北京\u212a", // 北京K
		"a北京\u212a\u212a\u212a",
		"A北京\u212akK",
		"北京A上海",
		"北京b上海",
		"İTEM-00999",
		"ITEM-00998",
		"İ000K",
		"prefix-i000K",
		"CAFÉ",
		"café",
	}

	for _, rawQ := range queries {
		q := CompileLower(rawQ)
		if rawQ == "café" {
			if q.mixedASCII || q.asciiNeedle || q.literal {
				t.Fatalf("query %q unexpectedly enabled fast flags: %+v", rawQ, q)
			}
		} else if !q.mixedASCII || q.litAnchor == "" {
			t.Fatalf("query %q expected mixedASCII with litAnchor, got %+v", rawQ, q)
		}
		for _, h := range haystacks {
			want := strings.Contains(strings.ToLower(h), rawQ)
			if got := q.Contains(h); got != want {
				t.Errorf("contains(%q, %q) = %v, want %v", rawQ, h, got, want)
			}
			if got := q.ContainsBytes([]byte(h)); got != want {
				t.Errorf("containsBytes(%q, %q) = %v, want %v", rawQ, h, got, want)
			}
		}
	}
}
