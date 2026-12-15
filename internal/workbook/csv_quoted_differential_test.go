package workbook

import (
	"encoding/csv"
	"io"
	"math/rand"
	"reflect"
	"strings"
	"testing"
)

func TestQuotedPhysicalCSVParity(t *testing.T) {
	g := rand.New(rand.NewSource(4052))
	samples := []string{"", "001", "普通", "a,b", "x\"q", "line\nnext", "leading space", "9007199254740993.125", "two\"\"quotes", "a;b"}
	for _, sep := range []rune{',', ';', '\t'} {
		var text strings.Builder
		enc := csv.NewWriter(&text)
		enc.Comma = sep
		enc.UseCRLF = true
		for range 1400 {
			row := make([]string, 2+g.Intn(8))
			for i := range row {
				row[i] = samples[g.Intn(len(samples))]
			}
			if err := enc.Write(row); err != nil {
				t.Fatal(err)
			}
		}
		enc.Flush()
		if err := enc.Error(); err != nil {
			t.Fatal(err)
		}
		ref := csv.NewReader(strings.NewReader(text.String()))
		ref.Comma = sep
		ref.FieldsPerRecord = -1
		wb := &Workbook{Format: "csv", source: &externalSource{delimiter: sep}}
		n := 0
		compare := func(fields []string) error {
			want, err := ref.Read()
			if err != nil {
				return err
			}
			if !reflect.DeepEqual(want, fields) {
				t.Fatalf("sep %q row %d: got %q want %q", sep, n, fields, want)
			}
			n++
			return nil
		}
		err := wb.streamDelimitedRecordsCore(strings.NewReader(text.String()), maxTextLine, true, compare, func(row [][]byte) error {
			values := make([]string, len(row))
			for i := range row {
				values[i] = string(row[i])
			}
			return compare(values)
		}, nil)
		if err != nil || n != 1400 {
			t.Fatal(n, err)
		}
		if _, err := ref.Read(); err != io.EOF {
			t.Fatal(err)
		}
	}
}

func TestPipeReportFastAndFallbackRowsMatchLazyCSV(t *testing.T) {
	// Cross the read buffer and alternate complete records with multiline,
	// embedded quotes, Unicode padding, blank lines and an unterminated last row.
	input := strings.Repeat("  00017 |\u3000金额\u00a0|\" A|B \"|\"内\"\"引号\"|   |\r\n\r\n"+
		"\"多行\r\n  原文 \"| x\"y |  01.20  \r\n", 15000) + "  尾行 |  09  "
	w := &Workbook{Format: "txt", source: &externalSource{delimiter: '|'}}
	for _, asBytes := range []bool{true, false} {
		ref := csv.NewReader(strings.NewReader(input))
		ref.Comma = '|'
		ref.LazyQuotes = true
		ref.FieldsPerRecord = -1
		n := 0
		compare := func(got []string) error {
			want, err := ref.Read()
			if err != nil {
				return err
			}
			for i, v := range want {
				want[i] = strings.TrimSpace(v)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("row %d got %q want %q", n, got, want)
			}
			n++
			return nil
		}
		var emit func([][]byte) error
		if asBytes {
			emit = func(row [][]byte) error {
				v := make([]string, len(row))
				for i, f := range row {
					v[i] = string(f)
				}
				return compare(v)
			}
		}
		if err := w.streamDelimitedRecordsCore(strings.NewReader(input), maxTextLine, true, compare, emit, nil); err != nil || n != 30001 {
			t.Fatal(n, err)
		}
	}
	for _, bad := range []string{" a |\xff\n", "123456|abc\n", "\"a\nbcdefg\"|1\n"} {
		if err := w.streamDelimitedRecordsCore(strings.NewReader(bad), 9, true, func([]string) error { return nil }, func([][]byte) error { return nil }, nil); err == nil {
			t.Fatal("accepted invalid report", bad)
		}
	}
}
