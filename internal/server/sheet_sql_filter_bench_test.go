package server

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"excellens/internal/sheetsql"
	"excellens/internal/workbook"
)

func TestSQLLikePercentInSource(t *testing.T) {
	for _, tc := range []struct {
		text, pattern string
		want          bool
	}{
		{"abc%tail", "abc%", true}, {"中%文", "%_文", true}, {"%xy", "%__y", true}, {"a%b", "a%_z", false}, {"", "%", true}, {"", "", true},
	} {
		pred, err := compileSQLTest(1, sheetsql.Condition{Op: "LIKE", Value: sheetsql.Literal{Kind: "text", Text: tc.pattern}})
		if err != nil || evalSQLTestOnCellPtr(&sqlCell{typ: "s", raw: tc.text}, true, false, &pred) != tc.want {
			t.Fatalf("%q LIKE %q: want %t, err=%v", tc.text, tc.pattern, tc.want, err)
		}
	}
}
func BenchmarkSQLLikeScan(b *testing.B) {
	input := make([]sqlCell, 8192)
	for i := range input {
		text := strings.Repeat("区域/", 5) + "普通记录"
		if i%4 == 0 {
			text += "目标"
		}
		input[i] = sqlCell{typ: "s", raw: text}
	}
	for _, pat := range []string{"%目标%", "区域%", "%目标"} {
		b.Run(pat, func(b *testing.B) {
			pred, err := compileSQLTest(1, sheetsql.Condition{Op: "LIKE", Value: sheetsql.Literal{Kind: "text", Text: pat}})
			if err != nil {
				b.Fatal(err)
			}
			want := 2048
			if pat == "区域%" {
				want = len(input)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				count := 0
				for j := range input {
					if evalSQLTestOnCellPtr(&input[j], true, false, &pred) {
						count++
					}
				}
				if count != want {
					b.Fatal(count)
				}
			}
		})
	}
}

func BenchmarkSQLTypedPage(b *testing.B) {
	values := make([]string, 200)
	for i := range values {
		values[i] = strconv.Itoa(i + 1)
	}
	src := sqlSheet{wb: &workbook.Workbook{}, sheet: "ledger", lastCol: 3, headers: map[int]string{1: "id", 2: "name", 3: "amount"}, names: map[string]int{"id": 1, "name": 2, "amount": 3}}
	src.stream = func(_ context.Context, _ []int, _ []sqlTest, visit func(sqlInput) error) error {
		buf := newSQLRowBuf(3)
		for i, v := range values {
			buf.reset()
			buf.set(1, sqlCell{typ: "n", raw: v})
			buf.set(2, sqlCell{typ: "s", raw: "ledger"})
			buf.set(3, sqlCell{typ: "n", raw: "10.25"})
			if e := visit(sqlInput{buf: buf, row: i + 2}); e != nil {
				return e
			}
		}
		return nil
	}
	stmt, err := sheetsql.Parse("SELECT id,name,amount FROM sheet")
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s := src
		r, err := s.execute(b.Context(), stmt, 0)
		if err != nil || len(r.Rows) != sheetsql.PageSize || *r.Rows[99].Values[0] != "100" {
			b.Fatal(err)
		}
	}
}
