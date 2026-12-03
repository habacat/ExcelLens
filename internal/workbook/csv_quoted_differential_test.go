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
