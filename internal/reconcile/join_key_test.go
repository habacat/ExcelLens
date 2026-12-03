package reconcile

import (
	"bytes"
	"strings"
	"testing"

	"excellens/internal/workbook"
)

func TestNativeJoinKeyMatchesReconciliation(t *testing.T) {
	type sample struct {
		typ, raw string
		kind     string
		text     string
		part     JoinKeyPart
		encoded  []byte
	}
	var valid []sample
	raws := []string{
		"", "0", "-0", "+0.00", "001", "10", "10.00", "1e1", "10.50", "10.5", "21/2",
		"12.3400", "12.34", "1e2", "+42", "42", "1/3", "2/6", "-123", "+123", "1e300",
		"10e299", "true", "TRUE", "1", "false", "FALSE", "0", "2026-01-01",
		"9223372036854775808", "9223372036854775808.00", "-170141183460469231731687303715884105728",
	}
	for _, typ := range []string{"n", "", "b", "inlineStr", "s", "d", "e"} {
		for _, raw := range raws {
			kind, text, _, reason := normalize(Value{Type: typ, Raw: raw, Exists: true}, Pair{}, 2)
			part, err := NativeJoinKey(workbook.CellData{Type: typ, Raw: raw})
			if (err != nil) != (reason != "") {
				t.Fatalf("%s %q: err=%v, want reason=%q", typ, raw, err, reason)
			}
			if err != nil {
				continue
			}
			if part.Kind != kind {
				t.Fatalf("%s %q: kind=%q, want %q", typ, raw, part.Kind, kind)
			}
			enc, ok := part.AppendBytes(nil)
			if !ok {
				t.Fatalf("%s %q: AppendBytes failed", typ, raw)
			}
			var sb strings.Builder
			if !part.AppendTo(&sb) || sb.String() != string(enc) {
				t.Fatalf("%s %q: AppendTo mismatch with AppendBytes", typ, raw)
			}
			valid = append(valid, sample{typ: typ, raw: raw, kind: kind, text: text, part: part, encoded: enc})
		}
	}
	for i := range valid {
		for j := i; j < len(valid); j++ {
			wantEq := valid[i].kind == valid[j].kind && valid[i].text == valid[j].text
			gotEq := valid[i].part == valid[j].part
			gotEncEq := bytes.Equal(valid[i].encoded, valid[j].encoded)
			if gotEq != wantEq || gotEncEq != wantEq {
				t.Fatalf("pair (%s %q, %s %q): partEq=%v encEq=%v want=%v",
					valid[i].typ, valid[i].raw, valid[j].typ, valid[j].raw, gotEq, gotEncEq, wantEq)
			}
		}
	}
	bin, _ := NativeJoinKey(workbook.CellData{Type: "s", Raw: "0xff", SourceType: "binary"})
	txt, _ := NativeJoinKey(workbook.CellData{Type: "s", Raw: "0xff"})
	if bin == txt {
		t.Fatal("binary and text keys collided")
	}
}

func TestNativeJoinKeyFixed128ZeroAllocs(t *testing.T) {
	cases := []workbook.CellData{
		{Type: "n", Raw: "0"},
		{Type: "n", Raw: "-0"},
		{Type: "n", Raw: "-0.00"},
		{Type: "n", Raw: "+42"},
		{Type: "n", Raw: "-42.50"},
		{Type: "n", Raw: "10.00"},
		{Type: "n", Raw: "10.50"},
		{Type: "n", Raw: ".50"},
		{Type: "n", Raw: "12.3400"},
		{Type: "n", Raw: "0.0050"},
		{Type: "n", Raw: "1e2"},
		{Type: "n", Raw: "9223372036854775808"},
		{Type: "s", Raw: "001"},
		{Type: "b", Raw: "TRUE"},
		{Type: "d", Raw: "2026-01-01"},
	}
	for _, tc := range cases {
		allocs := testing.AllocsPerRun(100, func() {
			p, err := NativeJoinKey(tc)
			if err != nil || p.Kind == "" {
				t.Fatal(tc, p, err)
			}
		})
		if allocs != 0 {
			t.Fatalf("NativeJoinKey(%+v) allocated %v times, want 0", tc, allocs)
		}
	}
}
