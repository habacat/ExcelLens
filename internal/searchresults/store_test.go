package searchresults

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"testing"

	"excellens/internal/formats"
)

type memBacking struct {
	buf bytes.Buffer
}

func (m *memBacking) Write(p []byte) (int, error) {
	return m.buf.Write(p)
}

func (m *memBacking) ReadAt(p []byte, off int64) (int, error) {
	b := m.buf.Bytes()
	if off < 0 || off > int64(len(b)) {
		return 0, io.EOF
	}
	n := copy(p, b[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func newMemStore() (*Store, *memBacking) {
	mb := &memBacking{}
	return New(mb, mb, func() error { return nil }), mb
}

func TestAppendFramingByteParityWithJSON(t *testing.T) {
	var allCtrl strings.Builder
	for b := 0; b < 0x20; b++ {
		allCtrl.WriteByte(byte(b))
	}
	hits := []Hit{
		{Ref: "A1", Row: 1, Col: 1},
		{Sheet: "Sheet1", Ref: "B2", Row: 2, Col: 2, Value: "123.45"},
		{Sheet: "汇总表", Ref: "AA1000", Row: 1000, Col: 27, Formula: `=IF(A1="ok",A1<10&B1>0,"a\b")`, Value: "上海💰\t\n\r\b\f"},
		{Sheet: "Special<>&\"'\\", Ref: "C3", Row: 0, Col: -1, Formula: "\u2028\u2029\ufffd", Value: allCtrl.String() + "\x7f"},
		{Sheet: "BadUTF8", Ref: "D4", Row: 4, Col: 4, Value: string([]byte{'a', 0xff, 'b', 0xfe, 0x80})},
	}

	s, mb := newMemStore()
	defer s.Close()
	for _, h := range hits {
		if err := s.Append(h); err != nil {
			t.Fatalf("Append(%+v): %v", h, err)
		}
	}
	if err := s.Seal(); err != nil {
		t.Fatal(err)
	}
	if s.Count() != int64(len(hits)) {
		t.Fatalf("Count() = %d, want %d", s.Count(), len(hits))
	}

	raw := mb.buf.Bytes()
	if int64(len(raw)) != s.Size() {
		t.Fatalf("Size() = %d, backing len = %d", s.Size(), len(raw))
	}

	pos := 0
	for i, h := range hits {
		wantJSON, err := json.Marshal(h)
		if err != nil {
			t.Fatal(err)
		}
		if pos+4 > len(raw) {
			t.Fatalf("hit %d: truncated header", i)
		}
		n := int(binary.LittleEndian.Uint32(raw[pos : pos+4]))
		pos += 4
		if pos+n > len(raw) {
			t.Fatalf("hit %d: truncated payload", i)
		}
		gotJSON := raw[pos : pos+n]
		pos += n
		if !bytes.Equal(gotJSON, wantJSON) {
			t.Fatalf("hit %d framing mismatch:\ngot:  %q\nwant: %q", i, gotJSON, wantJSON)
		}
	}
	if pos != len(raw) {
		t.Fatalf("trailing bytes: pos=%d len=%d", pos, len(raw))
	}

	var decoded []Hit
	if err := Walk(context.Background(), bytes.NewReader(raw), int64(len(raw)), func(_ int64, h Hit) error {
		decoded = append(decoded, h)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(decoded) != len(hits) {
		t.Fatalf("Walk decoded %d hits, want %d", len(decoded), len(hits))
	}
	for i, h := range hits {
		var want Hit
		b, _ := json.Marshal(h)
		if err := json.Unmarshal(b, &want); err != nil {
			t.Fatal(err)
		}
		if decoded[i] != want {
			t.Fatalf("Walk hit %d:\ngot:  %+v\nwant: %+v", i, decoded[i], want)
		}
	}
}

func TestWalkFallbackCompatibility(t *testing.T) {
	payloads := []string{
		`{"ref":"A1","row":1,"col":1}`,
		`{ "value" : "hello world" , "row" : 5 , "col" : 2 , "ref" : "B5" , "sheet" : "S1" }`,
		`{"ref":"C3","row":3,"col":3,"extra":true,"nested":[1,{"k":"v"}],"formula":"=SUM(A1:A3)"}`,
		`{"sheet":"S2","ref":"D4","row":4,"col":4,"value":"\u4e0a\u6d77\ud83d\ude00\u003c\u003e\u0026"}`,
		`{"sheet":"Esc","ref":"E5","row":5,"col":5,"formula":"=IF(A1=\"yes\",1,0)","value":"a\\b\/c\bd\fe\nf\rg\th"}`,
		`{"ref":"F6","row":6,"col":6,"value":"plain"}`,
	}
	var framed bytes.Buffer
	var want []Hit
	for _, p := range payloads {
		var h Hit
		if err := json.Unmarshal([]byte(p), &h); err != nil {
			t.Fatalf("reference unmarshal %q: %v", p, err)
		}
		want = append(want, h)
		var hdr [4]byte
		binary.LittleEndian.PutUint32(hdr[:], uint32(len(p)))
		framed.Write(hdr[:])
		framed.WriteString(p)
	}
	var got []Hit
	if err := Walk(context.Background(), bytes.NewReader(framed.Bytes()), int64(framed.Len()), func(_ int64, h Hit) error {
		got = append(got, h)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Fatalf("got %d hits, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("payload %d:\ngot:  %+v\nwant: %+v", i, got[i], want[i])
		}
	}

	// Malformed JSON records must still fail cleanly.
	for _, bad := range []string{`{"row":01}`, `{"ref":"A1",}`, `{"ref":"a` + "\x00" + `b"}`, `not-json`} {
		var buf bytes.Buffer
		var hdr [4]byte
		binary.LittleEndian.PutUint32(hdr[:], uint32(len(bad)))
		buf.Write(hdr[:])
		buf.WriteString(bad)
		if err := Walk(context.Background(), bytes.NewReader(buf.Bytes()), int64(buf.Len()), func(_ int64, _ Hit) error { return nil }); err == nil {
			t.Fatalf("expected error for malformed JSON %q", bad)
		}
	}
}

func TestSheetSpanSeekingAndPaginationParity(t *testing.T) {
	s, _ := newMemStore()
	defer s.Close()

	var all []Hit
	appendHit := func(h Hit) {
		all = append(all, h)
		if err := s.Append(h); err != nil {
			t.Fatal(err)
		}
	}
	// Interleaved sheets + >1 page on Sheet2 + Unicode Kelvin sign case-fold test.
	for i := 1; i <= 30; i++ {
		appendHit(Hit{Sheet: "Sheet1", Ref: fmt.Sprintf("A%d", i), Row: i, Col: 1, Value: fmt.Sprintf("val-%d", i)})
	}
	for i := 1; i <= formats.SearchPageRows+25; i++ {
		appendHit(Hit{Sheet: "Sheet2", Ref: fmt.Sprintf("B%d", i), Row: i, Col: 2, Formula: "=A1+1", Value: fmt.Sprintf("华东-%d", i)})
	}
	appendHit(Hit{Sheet: "Sheet1", Ref: "Z99", Row: 99, Col: 26, Value: "tail-sheet1"})
	appendHit(Hit{Sheet: "Sheet3", Ref: "C1", Row: 1, Col: 3, Value: "Temp \u212a"}) // U+212A Kelvin sign -> 'k'
	if err := s.Seal(); err != nil {
		t.Fatal(err)
	}

	collectPages := func(f Filter) []Hit {
		var out []Hit
		var cursor int64
		for {
			page, err := s.Page(context.Background(), cursor, f)
			if err != nil {
				t.Fatalf("Page(%+v, cursor=%d): %v", f, cursor, err)
			}
			out = append(out, page.Matches...)
			if !page.More {
				break
			}
			if page.Next <= cursor {
				t.Fatalf("non-advancing cursor: next=%d cursor=%d", page.Next, cursor)
			}
			cursor = page.Next
		}
		return out
	}

	filterRef := func(f Filter) []Hit {
		needle := strings.ToLower(strings.TrimSpace(f.Text))
		var out []Hit
		for _, h := range all {
			if f.Sheet != "" && h.Sheet != f.Sheet {
				continue
			}
			if needle != "" {
				matched := false
				for _, v := range []string{h.Sheet, h.Ref, h.Formula, h.Value} {
					if strings.Contains(strings.ToLower(v), needle) {
						matched = true
						break
					}
				}
				if !matched {
					continue
				}
			}
			out = append(out, h)
		}
		return out
	}

	filters := []Filter{
		{},
		{Sheet: "Sheet1"},
		{Sheet: "Sheet2"},
		{Sheet: "Sheet3"},
		{Sheet: "DoesNotExist"},
		{Sheet: "Sheet2", Text: "a1+1"},
		{Sheet: "Sheet2", Text: "华东-10"},
		{Text: "TAIL-SHEET1"},
		{Text: "k"},
	}
	for _, f := range filters {
		got := collectPages(f)
		want := filterRef(f)
		if len(got) != len(want) {
			t.Fatalf("filter %+v: got %d hits, want %d", f, len(got), len(want))
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("filter %+v hit %d:\ngot:  %+v\nwant: %+v", f, i, got[i], want[i])
			}
		}
	}

	// Verify CSV export with sheet filter matches expected row count.
	var csvOut bytes.Buffer
	if err := s.CSV(context.Background(), &csvOut, Filter{Sheet: "Sheet1"}); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(csvOut.String(), "\r\n"), "\r\n")
	if len(lines) != 32 { // 1 header + 31 Sheet1 rows
		t.Fatalf("CSV Sheet1 lines = %d, want 32", len(lines))
	}

	// Verify span index cap (>256 distinct sheets) falls back cleanly to full scan.
	sMany, _ := newMemStore()
	defer sMany.Close()
	for i := 1; i <= 300; i++ {
		if err := sMany.Append(Hit{Sheet: fmt.Sprintf("S%03d", i), Ref: "A1", Row: 1, Col: 1, Value: strconv.Itoa(i)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := sMany.Seal(); err != nil {
		t.Fatal(err)
	}
	page, err := sMany.Page(context.Background(), 0, Filter{Sheet: "S299"})
	if err != nil || len(page.Matches) != 1 || page.Matches[0].Value != "299" {
		t.Fatalf("overflow sheet lookup failed: page=%+v err=%v", page, err)
	}
}

func TestInvalidUTF8SheetSpanFallbackAndSealCleanup(t *testing.T) {
	// Verify Seal clears scratch fields even when sheet span index stays active.
	sValid, _ := newMemStore()
	defer sValid.Close()
	if err := sValid.Append(Hit{Sheet: "Sheet1", Ref: "A1", Row: 1, Col: 1, Value: "ok"}); err != nil {
		t.Fatal(err)
	}
	if err := sValid.Seal(); err != nil {
		t.Fatal(err)
	}
	if sValid.buf != nil || sValid.lastSheet != "" || sValid.lastSpanSlice != nil {
		t.Fatalf("Seal did not clear transient state: buf=%v lastSheet=%q lastSpanSlice=%v", sValid.buf, sValid.lastSheet, sValid.lastSpanSlice)
	}

	// Invalid UTF-8 in hit.Sheet is replaced with U+FFFD during JSON framing;
	// the sheet span index must drop so filtered paging never misses decoded hits.
	s, _ := newMemStore()
	defer s.Close()
	badSheet := string([]byte{'B', 'a', 'd', 0xff, 'S'})
	decodedSheet := "Bad\uFFFDS"
	hits := []Hit{
		{Sheet: "Sheet1", Ref: "A1", Row: 1, Col: 1, Value: "before"},
		{Sheet: badSheet, Ref: "B2", Row: 2, Col: 2, Value: "invalid-utf8-sheet"},
		{Sheet: "Sheet2", Ref: "C3", Row: 3, Col: 3, Value: "after"},
	}
	for _, h := range hits {
		if err := s.Append(h); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Seal(); err != nil {
		t.Fatal(err)
	}
	if !s.sheetSpanLost || s.sheetSpans != nil {
		t.Fatalf("expected sheet span index to drop on invalid UTF-8 sheet: lost=%v spans=%v", s.sheetSpanLost, s.sheetSpans)
	}

	page, err := s.Page(context.Background(), 0, Filter{Sheet: decodedSheet})
	if err != nil {
		t.Fatalf("Page(%q) error: %v", decodedSheet, err)
	}
	if len(page.Matches) != 1 || page.Matches[0].Sheet != decodedSheet || page.Matches[0].Value != "invalid-utf8-sheet" {
		t.Fatalf("Page(%q) = %+v, want 1 match with decoded sheet", decodedSheet, page)
	}

	// Neighboring valid sheets must still filter cleanly via full-scan fallback.
	for _, want := range []struct {
		sheet, val string
	}{
		{"Sheet1", "before"},
		{"Sheet2", "after"},
	} {
		p, err := s.Page(context.Background(), 0, Filter{Sheet: want.sheet})
		if err != nil || len(p.Matches) != 1 || p.Matches[0].Value != want.val {
			t.Fatalf("Page(%q) = (%+v, %v), want value %q", want.sheet, p, err, want.val)
		}
	}
}

func TestWalkAndWalkFilteredSubBatchCancellation(t *testing.T) {
	s, mb := newMemStore()
	defer s.Close()
	for i := 1; i <= 10; i++ {
		sheet := "Sheet1"
		if i > 5 {
			sheet = "Sheet2"
		}
		if err := s.Append(Hit{
			Sheet: sheet,
			Ref:   fmt.Sprintf("A%d", i),
			Row:   i,
			Col:   1,
			Value: fmt.Sprintf("val-%d", i),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Seal(); err != nil {
		t.Fatal(err)
	}
	raw := mb.buf.Bytes()

	t.Run("Walk", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		seen := 0
		err := Walk(ctx, bytes.NewReader(raw), int64(len(raw)), func(_ int64, _ Hit) error {
			seen++
			if seen == 2 {
				cancel()
			}
			return nil
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Walk err = %v, want context.Canceled", err)
		}
	})

	t.Run("walkFiltered", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		seen := 0
		err := walkFiltered(ctx, bytes.NewReader(raw), int64(len(raw)), "Sheet1", "", true, func(_ int64, _ Hit) error {
			seen++
			if seen == 2 {
				cancel()
			}
			return nil
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("walkFiltered err = %v, want context.Canceled", err)
		}
	})

	t.Run("StoreVisitSheetSpan", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		seen := 0
		err := s.visit(ctx, 0, Filter{Sheet: "Sheet1"}, func(_ int64, _ Hit) error {
			seen++
			if seen == 2 {
				cancel()
			}
			return nil
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Store.visit(Sheet1) err = %v, want context.Canceled", err)
		}
	})

	t.Run("StoreVisitUnfiltered", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		seen := 0
		err := s.visit(ctx, 0, Filter{}, func(_ int64, _ Hit) error {
			seen++
			if seen == 2 {
				cancel()
			}
			return nil
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Store.visit({}) err = %v, want context.Canceled", err)
		}
	})
}

func BenchmarkStoreAppend(b *testing.B) {
	const n = 5000
	hits := make([]Hit, n)
	for i := range hits {
		hits[i] = Hit{
			Sheet:   fmt.Sprintf("Sheet%d", i/500+1),
			Ref:     fmt.Sprintf("C%d", i+2),
			Row:     i + 2,
			Col:     3,
			Formula: fmt.Sprintf("=SUM(A%d:B%d)", i+2, i+2),
			Value:   fmt.Sprintf("%d.%02d", 10000+i, i%100),
		}
	}
	b.ReportAllocs()
	for b.Loop() {
		s := New(io.Discard, bytes.NewReader(nil), func() error { return nil })
		for _, h := range hits {
			if err := s.Append(h); err != nil {
				b.Fatal(err)
			}
		}
		if err := s.Seal(); err != nil {
			b.Fatal(err)
		}
	}
}

func buildBenchStore(b *testing.B, sheets, perSheet int) (*Store, []byte) {
	b.Helper()
	s, mb := newMemStore()
	for sh := 1; sh <= sheets; sh++ {
		name := fmt.Sprintf("Sheet%d", sh)
		for i := 1; i <= perSheet; i++ {
			if err := s.Append(Hit{
				Sheet:   name,
				Ref:     fmt.Sprintf("C%d", i+1),
				Row:     i + 1,
				Col:     3,
				Formula: fmt.Sprintf("=SUM(A%d:B%d)", i+1, i+1),
				Value:   fmt.Sprintf("ITEM-%05d", i),
			}); err != nil {
				b.Fatal(err)
			}
		}
	}
	if err := s.Seal(); err != nil {
		b.Fatal(err)
	}
	return s, mb.buf.Bytes()
}

func BenchmarkStoreWalk(b *testing.B) {
	_, raw := buildBenchStore(b, 5, 1000)
	b.ReportAllocs()
	for b.Loop() {
		count := 0
		if err := Walk(context.Background(), bytes.NewReader(raw), int64(len(raw)), func(_ int64, _ Hit) error {
			count++
			return nil
		}); err != nil || count != 5000 {
			b.Fatal(count, err)
		}
	}
}

func BenchmarkStorePageSheetLast(b *testing.B) {
	s, _ := buildBenchStore(b, 10, 1000)
	defer s.Close()
	f := Filter{Sheet: "Sheet10"}
	b.ReportAllocs()
	for b.Loop() {
		page, err := s.Page(context.Background(), 0, f)
		if err != nil || len(page.Matches) != formats.SearchPageRows {
			b.Fatal(len(page.Matches), err)
		}
	}
}

func BenchmarkStorePageTextFilter(b *testing.B) {
	s, _ := buildBenchStore(b, 10, 1000)
	defer s.Close()
	f := Filter{Text: "item-00999"}
	b.ReportAllocs()
	for b.Loop() {
		page, err := s.Page(context.Background(), 0, f)
		if err != nil || len(page.Matches) != 10 {
			b.Fatal(len(page.Matches), err)
		}
	}
}
