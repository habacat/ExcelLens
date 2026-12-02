package sheetsql

import "testing"

func TestQuotedStatementsAndPageBounds(t *testing.T) {
	s, err := Parse(`SELECT "机构", SUM("金额") AS total FROM sheet WHERE "客户" = 'O''Neil; Co' GROUP BY "机构" ORDER BY total DESC LIMIT 103 OFFSET 2;`)
	if err != nil || s.Where[0].Value.Text != "O'Neil; Co" || s.Fields[1].Function != "SUM" || !s.Order[0].Desc {
		t.Fatal(s, err)
	}
	off, n, err := s.Window(1)
	if off != 102 || n != 3 || err != nil {
		t.Fatal(off, n, err)
	}
	for _, q := range []string{"DELETE FROM sheet", "UPDATE sheet SET C1=0", "SELECT * FROM sheet; SELECT * FROM sheet", "SELECT * FROM sheet LIMIT -3", "SELECT * FROM sheet WHERE C1 = NULL", "SELECT do_something(C2) FROM sheet", "SELECT * FROM sheet WHERE C1 = 'x"} {
		if _, err := Parse(q); err == nil {
			t.Error(q)
		}
	}
}
