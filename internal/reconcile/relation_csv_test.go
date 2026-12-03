package reconcile

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"strconv"
	"strings"
	"testing"

	"excellens/internal/analysis"
)

func TestRelationUnmatchedAndInvalidRowsHaveZeroRightMatchesInPreviewStreamAndCSV(t *testing.T) {
	left := relationFixture([]Value{text("same"), text("L1")}, []Value{text("same"), text("L2")}, []Value{text("left only"), text("L3")}, []Value{text(""), text("L4")})
	right := relationFixture([]Value{text("same"), text("R1")}, []Value{text("right only"), text("R2")}, []Value{text("same"), text("R3")}, []Value{text("right only"), text("R4")}, []Value{text("same"), text("R5")}, []Value{text(""), text("R6")})
	p, err := PrepareRelation(context.Background(), t.TempDir(), relationQuery(), left, right, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	for _, mode := range relationModes {
		t.Run(mode, func(t *testing.T) {
			preview, err := p.Preview(context.Background(), mode)
			if err != nil {
				t.Fatal(err)
			}
			check := func(row RelationRow) error {
				expected := int64(0)
				if row.Status == "matched" {
					expected = 3
				}
				if row.RightMatches != expected {
					return fmt.Errorf("%s row reports %d right matches; want %d", row.Status, row.RightMatches, expected)
				}
				return nil
			}
			for _, row := range preview.Rows {
				if err := check(row); err != nil {
					t.Fatal("preview:", err)
				}
			}
			var dst bytes.Buffer
			writer, err := NewRelationCSVWriter(&dst, p, nil)
			if err != nil {
				t.Fatal(err)
			}
			_, err = p.Stream(context.Background(), mode, 100, func(row RelationRow) error {
				if err := check(row); err != nil {
					return err
				}
				return writer.Write(row)
			})
			if err != nil || writer.Flush() != nil {
				t.Fatal("stream:", err)
			}
			rows, err := csv.NewReader(&dst).ReadAll()
			if err != nil || len(rows) != len(preview.Rows)+1 {
				t.Fatal(rows, err)
			}
			for _, row := range rows[1:] {
				expected := 0
				if row[1] == "已匹配" {
					expected = 3
				}
				if row[3] != strconv.Itoa(expected) {
					t.Fatal("CSV has a false right-side match count", row)
				}
			}
		})
	}
}

func TestRelationCSVIndependentReopenPreservesExactValuesProvenanceAndAbsentSide(t *testing.T) {
	left := relationFixture([]Value{text("001"), text("=SUM(1,2)\n原文")}, []Value{text("left"), number("9007199254740993.31")}, []Value{text("cache"), {Type: "n", Exists: true, MissingCache: true}})
	right := relationFixture([]Value{text("001"), text("带,引号\"值")}, []Value{text("001"), text("第二条")})
	left.Info.ID, left.Info.Name, left.Info.Sheet, left.Info.Stamp = "left-id", "left.csv", "数据", "snapshot-left"
	right.Info.ID, right.Info.Name, right.Info.Sheet, right.Info.Stamp = "right-id", "right.csv", "数据", "snapshot-right"
	p, err := PrepareRelation(context.Background(), t.TempDir(), relationQuery(), left, right, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	for _, protect := range []bool{false, true} {
		var dst bytes.Buffer
		var transform func(string) string
		if protect {
			transform = func(value string) string {
				if strings.HasPrefix(value, "=") {
					return "'" + value
				}
				return value
			}
		}
		w, err := NewRelationCSVWriter(&dst, p, transform)
		if err != nil {
			t.Fatal(err)
		}
		n, err := p.Stream(context.Background(), "left", 4, w.Write)
		if err != nil || n != 4 || w.Flush() != nil || w.Rows != 4 {
			t.Fatal(n, err, w.Rows)
		}
		rows, err := csv.NewReader(&dst).ReadAll()
		if err != nil || len(rows) != 5 {
			t.Fatal(rows, err)
		}
		columns := map[string]int{}
		for i, header := range rows[0] {
			columns[header] = i
		}
		valueName := "左 A 1"
		amountName := "左 B 2"
		if protect {
			valueName += "（文本保护）"
			amountName += "（文本保护）"
		}
		var firstCopies, missing, cache int
		for _, row := range rows[1:] {
			if row[columns["左来源身份"]] != "left-id" || row[columns["左快照"]] != "snapshot-left" || row[columns["左源列(JSON)"]] != "[1,2]" {
				t.Fatal("CSV provenance changed", row)
			}
			switch row[columns[valueName]] {
			case "001":
				firstCopies++
				expected := "=SUM(1,2)\n原文"
				if protect {
					expected = "'" + expected
				}
				if row[columns[amountName]] != expected || row[columns["右记录存在"]] != "true" || row[columns["左源行"]] != "2" {
					t.Fatal("quoted/formula-like source or source row changed", row)
				}
			case "left":
				missing++
				if row[columns[amountName]] != "9007199254740993.31" || row[columns["右记录存在"]] != "false" || row[columns["右单元格存在(JSON)"]] != "" || row[columns["左读取类型(JSON)"]] != `["s","n"]` {
					t.Fatal("absent source was confused with an empty source value", row)
				}
			case "cache":
				cache++
				var flags []bool
				if json.Unmarshal([]byte(row[columns["左缺少缓存(JSON)"]]), &flags) != nil || len(flags) != 2 || !flags[1] {
					t.Fatal("missing cache lost", row)
				}
			}
		}
		if firstCopies != 2 || missing != 1 || cache != 1 {
			t.Fatal(firstCopies, missing, cache)
		}
	}
}

type relationFailWriter struct{}

func TestRelationCSVColumnOrderAndIncompleteNonKeyStateRemainAligned(t *testing.T) {
	left := relationFixture([]Value{text("key"), {Raw: "prefix", Type: "s", Exists: true, Truncated: true}, {Raw: "", Type: "s", Exists: true}})
	right := relationFixture([]Value{text("key"), text("right")})
	q := relationQuery()
	q.LeftColumns = []int{2, 3, 1}
	p, err := PrepareRelation(context.Background(), t.TempDir(), q, left, right, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	var dst bytes.Buffer
	w, err := NewRelationCSVWriter(&dst, p, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Stream(context.Background(), "inner", 1, w.Write); err != nil || w.Flush() != nil {
		t.Fatal(err)
	}
	rows, err := csv.NewReader(&dst).ReadAll()
	if err != nil || len(rows) != 2 {
		t.Fatal(rows, err)
	}
	lookup := map[string]string{}
	for i, name := range rows[0] {
		lookup[name] = rows[1][i]
	}
	if lookup["左源列(JSON)"] != "[2,3,1]" || lookup["左原文截断(JSON)"] != "[true,false,false]" || lookup["左单元格存在(JSON)"] != "[true,true,true]" || lookup["左 B 2"] != "prefix" || lookup["左 C 3"] != "" || lookup["左 A 1"] != "key" {
		t.Fatal(lookup)
	}
}

func (relationFailWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestRelationCSVReportsWriteFailuresAndRejectsInventedRecords(t *testing.T) {
	source := relationFixture([]Value{text("one"), text("text")})
	p, err := PrepareRelation(context.Background(), t.TempDir(), relationQuery(), source, source, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	w, err := NewRelationCSVWriter(relationFailWriter{}, p, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Flush(); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatal(err)
	}
	if _, err := NewRelationCSVWriter(io.Discard, nil, nil); err == nil {
		t.Fatal("CSV without preflight accepted")
	}
	w, err = NewRelationCSVWriter(io.Discard, p, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range []RelationRow{{Sequence: 1, Status: "matched"}, {Sequence: 2, Status: "matched", Left: &Record{Number: 2}}, {Sequence: 1, Status: "unknown", Left: &Record{Number: 2}}, {Sequence: 1, Status: "matched", Left: &Record{Number: 0}}} {
		if err := w.Write(row); err == nil {
			t.Fatal("invented CSV record accepted", row)
		}
	}
}

func TestFastCSVWriterAndJSONEncoderByteParity(t *testing.T) {
	fields := []string{
		"",
		"plain",
		"12345.6789",
		`\.`,
		" leading space",
		"\tleading tab",
		"\u00a0nbsp-leading",
		"\u3000ideographic-space",
		"trailing space ",
		"has,comma",
		`has"quote`,
		`""double""`,
		"line1\nline2",
		"cr\rinside",
		"crlf\r\ninside",
		"mix,\"\r\n,end",
		"中文😀<>&",
	}
	records := [][]string{
		fields,
		{"", "", ""},
		{`\.`, `a"b`, "x\ry\nz"},
	}
	var want, got bytes.Buffer
	ref := csv.NewWriter(&want)
	fast := newFastCSVWriter(&got)
	for _, rec := range records {
		if err := ref.Write(rec); err != nil {
			t.Fatal(err)
		}
		if err := fast.Write(rec); err != nil {
			t.Fatal(err)
		}
	}
	ref.Flush()
	if err := ref.Error(); err != nil {
		t.Fatal(err)
	}
	if err := fast.Flush(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Bytes(), want.Bytes()) {
		t.Fatalf("fastCSVWriter mismatch:\ngot:  %q\nwant: %q", got.String(), want.String())
	}

	// Verify appendJSONString matches encoding/json.Marshal byte-for-byte across
	// all 256 byte values, HTML specials, line/paragraph separators, and UTF-8.
	var allBytes bytes.Buffer
	for b := 0; b < 256; b++ {
		allBytes.WriteByte(byte(b))
	}
	jsonSamples := []string{
		"",
		"plain",
		`a"b\c<d>e&f`,
		"\x00\x01\x08\x09\x0a\x0c\x0d\x1f\x7f",
		"\u2028\u2029\ufffd",
		"上海💰状态",
		string([]byte{0xff, 0xfe, 'a', 0x80, 0xc0, 0xaf}),
		allBytes.String(),
	}
	for _, s := range jsonSamples {
		wantJSON, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		gotJSON := appendJSONString(nil, s)
		if !bytes.Equal(gotJSON, wantJSON) {
			t.Fatalf("appendJSONString(%q):\ngot:  %q\nwant: %q", s, gotJSON, wantJSON)
		}
	}
}

func TestRelationCSVDirectVsProtectByteParity(t *testing.T) {
	left := relationFixture(
		[]Value{text("001"), text("has,comma\"quote\nline2")},
		[]Value{text("left_only"), number("9007199254740993.31")},
		[]Value{text(""), text(" leading")},
	)
	right := relationFixture(
		[]Value{text("001"), text(`\.`)},
		[]Value{text("right_only"), text("normal")},
	)
	left.Info.Name, right.Info.Name = "left,file.xlsx", "right\"file.xlsx"
	p, err := PrepareRelation(context.Background(), t.TempDir(), relationQuery(), left, right, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	for _, mode := range relationModes {
		var directBuf, identityBuf bytes.Buffer
		wDirect, err := NewRelationCSVWriter(&directBuf, p, nil)
		if err != nil {
			t.Fatal(err)
		}
		wIdent, err := NewRelationCSVWriter(&identityBuf, p, func(s string) string { return s })
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.Stream(context.Background(), mode, 100, func(row RelationRow) error {
			if err := wDirect.Write(row); err != nil {
				return err
			}
			return wIdent.Write(row)
		}); err != nil {
			t.Fatal(err)
		}
		if err := wDirect.Flush(); err != nil {
			t.Fatal(err)
		}
		if err := wIdent.Flush(); err != nil {
			t.Fatal(err)
		}
		// Headers differ only by "（文本保护）" when protect != nil; compare every data line byte-for-byte.
		_, directBody, _ := strings.Cut(directBuf.String(), "\n")
		_, identBody, _ := strings.Cut(identityBuf.String(), "\n")
		if directBody != identBody {
			t.Fatalf("mode %s direct vs identity protect mismatch:\ndirect: %q\nident:  %q", mode, directBody, identBody)
		}
	}
}

func TestCompareValuesFastPathParityAndZeroAlloc(t *testing.T) {
	refCompare := func(left, right Value, pair Pair, pos, rules int) Comparison {
		leftKind, a, an, ae := normalize(left, pair, rules)
		rightKind, b, bn, be := normalize(right, pair, rules)
		c := Comparison{Pair: pos}
		if ae != "" || be != "" {
			var reasons []string
			if ae != "" {
				reasons = append(reasons, "左侧："+ae)
			}
			if be != "" {
				reasons = append(reasons, "右侧："+be)
			}
			c.Reason = strings.Join(reasons, "；")
			return c
		}
		c.Equal = leftKind == rightKind && a == b
		if an != nil && bn != nil {
			delta := new(big.Rat).Sub(an, bn)
			c.Delta = analysis.ExactDecimalString(delta)
		}
		return c
	}
	vals := []Value{
		number("0"),
		number("-0.00"),
		number("123.45"),
		number("123.4500"),
		number("-999999999999.125"),
		number("9007199254740993.125"),
		number("1/3"),
		number("1e-5"),
		text("00123"),
		text("(1,234.50)"),
		text("12.5%"),
		text("abc"),
		{Type: "b", Raw: "true", Exists: true},
		{Type: "b", Raw: "1", Exists: true},
		{Type: "n", Raw: "", Exists: true},
		{Type: "n", Raw: "10", Exists: true, MissingCache: true},
	}
	for _, mode := range []string{"", "number", "text"} {
		pair := Pair{Left: 1, Right: 1, Mode: mode}
		for _, lv := range vals {
			for _, rv := range vals {
				got := compareValues(lv, rv, pair, 0, CurrentRuleVersion, nil)
				want := refCompare(lv, rv, pair, 0, CurrentRuleVersion)
				if got != want {
					t.Fatalf("mode=%q left=%+v right=%+v:\ngot:  %+v\nwant: %+v", mode, lv, rv, got, want)
				}
			}
		}
	}
	allocs := testing.AllocsPerRun(50, func() {
		c := compareValues(number("12345.670"), number("12345.67"), Pair{Left: 1, Right: 1}, 0, CurrentRuleVersion, nil)
		if !c.Equal || c.Delta != "0" {
			t.Fatal(c)
		}
	})
	if allocs != 0 {
		t.Fatalf("equal fixed128 compareValues allocated %.0f times, want 0", allocs)
	}
}
