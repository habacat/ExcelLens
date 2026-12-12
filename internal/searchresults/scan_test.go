package searchresults

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"strings"
	"testing"
)

func TestFilteredPageRejectsMalformedMiss(t *testing.T) {
	s, mb := newMemStore(t)
	if err := s.Append(Hit{Sheet: "S", Ref: "A1", Row: 1, Col: 1, Value: "abc"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Seal(); err != nil {
		t.Fatal(err)
	}
	data := mb.buf.Bytes()
	const prefix = `"row":`
	at := bytes.Index(data, []byte(prefix))
	if at < 0 {
		t.Fatal("missing row field")
	}
	data[at+len(prefix)] = '!'
	if _, err := s.Page(t.Context(), 0, Filter{Text: "absent"}); err == nil {
		t.Fatal("filter hid a malformed record")
	}
}

func TestFilteredPageMatchesDecodedFields(t *testing.T) {
	s, _ := newMemStore(t)
	hits := []Hit{
		{Sheet: "明细", Ref: "B2", Row: 2, Col: 2, Value: "上海Kİ-订单", Formula: `=IF(B3<5,"A","B")`},
		{Sheet: "明细", Ref: "B3", Row: 3, Col: 2, Value: "ΑΒΓ\n📌\t项目"},
		{Sheet: "Esc", Ref: "B4", Row: 4, Col: 2, Value: strings.Repeat("x", 70<<10) + "北京Abc"},
		{Sheet: "明细", Ref: "B5", Row: 5, Col: 2, Value: `a\b"c`},
	}
	for _, hit := range hits {
		if err := s.Append(hit); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Seal(); err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"明细", "上海ki", "i-订单", "北京abc", "αβγ\n📌", "b3<5", `"a"`, `a\b"c`, "row", "sheet", "B3", `B3","row`} {
		var want []string
		for _, h := range hits {
			for _, field := range []string{h.Sheet, h.Ref, h.Formula, h.Value} {
				if strings.Contains(strings.ToLower(field), strings.ToLower(text)) {
					want = append(want, h.Ref)
					break
				}
			}
		}
		p, err := s.Page(t.Context(), 0, Filter{Text: text})
		if err != nil || len(p.Matches) != len(want) {
			t.Fatalf("%q: %d hits, err=%v, want %v", text, len(p.Matches), err, want)
		}
		for i, ref := range want {
			if p.Matches[i].Ref != ref {
				t.Fatalf("%q: hit %d = %s, want %s", text, i, p.Matches[i].Ref, ref)
			}
		}
	}
}

func TestWalkRejectsTruncatedFrameAtSpanBoundary(t *testing.T) {
	data := binary.LittleEndian.AppendUint32(nil, 2)
	data = append(data, "{}"...)
	for n := 1; n < len(data); n++ {
		if err := Walk(t.Context(), bytes.NewReader(data), int64(n), func(int64, Hit) error {
			t.Fatal("read past the span")
			return nil
		}); err == nil {
			t.Fatalf("accepted truncated frame: %d bytes", n)
		}
	}
}

func BenchmarkStorePageMixed(b *testing.B) {
	for _, fragmented := range []bool{false, true} {
		name, rows, f := "Chinese", 10000, Filter{Text: "审计K"}
		if fragmented {
			name, rows, f.Sheet = "Interleaved", 2000, "明细"
		}
		b.Run(name, func(b *testing.B) {
			s, _ := newMemStore(b)
			for i := 1; i <= rows; i++ {
				sheet, text := "明细", "费用报销 Ledger"
				if fragmented && i%2 != 0 {
					sheet = "汇总"
				}
				if i == rows {
					text = "审计K"
				}
				if err := s.Append(Hit{Sheet: sheet, Ref: fmt.Sprintf("A%d", i), Row: i, Col: 1, Value: text}); err != nil {
					b.Fatal(err)
				}
			}
			if err := s.Seal(); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				page, err := s.Page(b.Context(), 0, f)
				if err != nil || len(page.Matches) != 1 || page.Matches[0].Row != rows {
					b.Fatal(page, err)
				}
			}
		})
	}
}
