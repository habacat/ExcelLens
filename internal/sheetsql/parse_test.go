package sheetsql

import (
	"fmt"
	"strings"
	"testing"
)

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

func TestCommentsDistinctRightJoinWhereAndHaving(t *testing.T) {
	q := `
	-- leading single-line comment
	SELECT DISTINCT /* inline block comment */
		l."org" AS org,
		COUNT(DISTINCT l.id) AS uniq_ids,
		SUM(l.amount) AS total
	FROM First AS "a"
	RIGHT OUTER JOIN Second "A" ON "a".id = "A".id
	WHERE l.org IN ('A -- not comment', 'B /* not comment */', NULL)
		AND l.status NOT IN ('void')
		AND l.amount BETWEEN 10 AND 100.5
		AND l.code NOT BETWEEN '000' AND '009'
		AND l.name LIKE '北_%'
		AND l.note NOT LIKE '%skip%'
	GROUP BY l."org"
	HAVING COUNT(DISTINCT l.id) >= 2 AND total > 50 AND org LIKE 'A%'
	ORDER BY total DESC
	LIMIT 25 -- trailing comment without newline`
	s, err := Parse(q)
	if err != nil {
		t.Fatal(err)
	}
	if !s.Distinct || !s.AliasQuoted || s.Alias != "a" {
		t.Fatalf("statement header/alias: %+v", s)
	}
	if s.Join == nil || !s.Join.Right || s.Join.Left || !s.Join.AliasQuoted || s.Join.Alias != "A" {
		t.Fatalf("join: %+v", s.Join)
	}
	if len(s.Fields) != 3 || !s.Fields[1].Distinct || s.Fields[1].Function != "COUNT" || s.Fields[1].Label() != "uniq_ids" {
		t.Fatalf("fields: %+v", s.Fields)
	}
	if len(s.Where) != 6 || s.Where[0].Op != "IN" || len(s.Where[0].Values) != 3 || s.Where[0].Values[0].Text != "A -- not comment" || s.Where[0].Values[1].Text != "B /* not comment */" || s.Where[0].Values[2].Kind != "null" {
		t.Fatalf("where IN: %+v", s.Where)
	}
	if s.Where[1].Op != "NOT IN" || s.Where[2].Op != "BETWEEN" || s.Where[3].Op != "NOT BETWEEN" || s.Where[4].Op != "LIKE" || s.Where[5].Op != "NOT LIKE" {
		t.Fatalf("where ops: %+v", s.Where)
	}
	if len(s.Having) != 3 || s.Having[0].Function != "COUNT" || !s.Having[0].Distinct || s.Having[1].Field.Text != "total" || s.Having[2].Op != "LIKE" {
		t.Fatalf("having: %+v", s.Having)
	}

	// Ensure HAVING keyword is never parsed as a table alias.
	s2, err := Parse(`SELECT COUNT(*) FROM sheet HAVING COUNT(*) > 0`)
	if err != nil || s2.Alias != "" || len(s2.Having) != 1 || s2.Having[0].Function != "COUNT" {
		t.Fatalf("unaliased HAVING: %+v, err=%v", s2, err)
	}
	// Label without alias includes DISTINCT.
	s3, err := Parse(`SELECT COUNT(DISTINCT id) FROM sheet`)
	if err != nil || s3.Fields[0].Label() != "COUNT(DISTINCT id)" {
		t.Fatalf("COUNT DISTINCT label: %+v, err=%v", s3, err)
	}
	// UPDATE and DELETE accept IN/BETWEEN/LIKE in WHERE.
	if _, err := Parse(`UPDATE sheet SET status = 'ok' WHERE id IN ('1', '2') AND amount BETWEEN 1 AND 5 AND name LIKE 'A%'`); err != nil {
		t.Fatal(err)
	}
	if _, err := Parse(`DELETE FROM sheet WHERE code NOT LIKE '00%'`); err != nil {
		t.Fatal(err)
	}

	// Build an IN list with 65 items (must fail > MaxInValues).
	var items []string
	for i := 0; i < MaxInValues+1; i++ {
		items = append(items, fmt.Sprint(i))
	}
	badQueries := []string{
		`SELECT * FROM sheet /* unclosed comment`,
		`SELECT SUM(DISTINCT amount) FROM sheet`,
		`SELECT COUNT(DISTINCT *) FROM sheet`,
		`SELECT * FROM sheet WHERE SUM(amount) > 10`,
		`SELECT * FROM sheet WHERE id IN (` + strings.Join(items, ",") + `)`,
		`SELECT * FROM sheet WHERE id IN ()`,
		`SELECT * FROM sheet WHERE amount BETWEEN 1 AND NULL`,
		`SELECT * FROM sheet WHERE amount BETWEEN 1 AND '10'`,
		`SELECT * FROM sheet WHERE name LIKE 123`,
		`SELECT * FROM sheet WHERE name NOT = 'a'`,
	}
	for _, bad := range badQueries {
		if _, err := Parse(bad); err == nil {
			t.Errorf("invalid SQL accepted: %s", bad)
		}
	}
}

func TestSchemaQualifiedTableNamesAndDottedQuotedSheets(t *testing.T) {
	s, err := Parse(`SELECT l.id FROM public.orders l JOIN audit.orders r ON l.id = r.id`)
	if err != nil {
		t.Fatal(err)
	}
	if s.Table.Qualifier != "public" || s.Table.QualifierQuoted || s.Table.Text != "orders" || s.Table.Quoted {
		t.Fatalf("unexpected left table: %+v", s.Table)
	}
	if s.RefersTo("orders") {
		t.Fatal("schema-qualified table must not match unqualified workbook sheet name")
	}
	if s.Join == nil || s.Join.Table.Qualifier != "audit" || s.Join.Table.Text != "orders" {
		t.Fatalf("unexpected join table: %+v", s.Join)
	}

	qs, err := Parse(`SELECT * FROM "public"."orders"`)
	if err != nil || qs.Table.Qualifier != "public" || !qs.Table.QualifierQuoted || qs.Table.Text != "orders" || !qs.Table.Quoted {
		t.Fatalf("quoted schema.table parse failed: %+v err=%v", qs.Table, err)
	}

	desc, err := Parse(`DESCRIBE public.orders`)
	if err != nil || desc.Command != "DESCRIBE" || desc.Table.Qualifier != "public" || desc.Table.Text != "orders" {
		t.Fatalf("DESCRIBE schema.table failed: %+v err=%v", desc, err)
	}

	dottedSheet, err := Parse(`SELECT * FROM "2024.01"`)
	if err != nil {
		t.Fatal(err)
	}
	if dottedSheet.Table.Qualifier != "" || dottedSheet.Table.Text != "2024.01" || !dottedSheet.Table.Quoted || !dottedSheet.RefersTo("2024.01") {
		t.Fatalf("quoted dotted sheet broken: %+v", dottedSheet.Table)
	}
}
