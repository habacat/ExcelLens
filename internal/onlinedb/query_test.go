package onlinedb

import (
	"excellens/internal/formats"
	"excellens/internal/sheetsql"
	"reflect"
	"strings"
	"testing"
)

func TestLiveSQLUsesCatalogueTableAndBoundValuesAcrossDialects(t *testing.T) {
	ref := TableRef{Schema: "qa", Name: "bank ledger"}
	stmt, err := sheetsql.Parse(`SELECT "C1",SUM(amount) AS total FROM sheet WHERE "client name" = 'O''Brien' GROUP BY "C1" ORDER BY total DESC LIMIT 103`)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ engine, parameter, window string }{
		{"mysql", "?", "LIMIT 3 OFFSET 100"}, {"postgres", "$1", "LIMIT 3 OFFSET 100"}, {"clickhouse", "?", "LIMIT 3 OFFSET 100"},
		{"oracle", ":1", "OFFSET 100 ROWS FETCH NEXT 3 ROWS ONLY"}, {"sqlserver", "@p1", "OFFSET 100 ROWS FETCH NEXT 3 ROWS ONLY"},
	} {
		t.Run(tc.engine, func(t *testing.T) {
			c := Connection{engine: Engine{ID: tc.engine}}
			q, args, err := c.pageQuery(ref, stmt, 1)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(q, "FROM "+c.quote(ref.Schema)+"."+c.quote(ref.Name)) || !strings.Contains(q, c.quote("client name")+" = "+tc.parameter) || !strings.HasSuffix(q, tc.window) || !reflect.DeepEqual(args, []any{"O'Brien"}) {
				t.Fatal(q, args)
			}
			empty := stmt
			empty.Limit = 0
			q, _, err = c.pageQuery(ref, empty, 1)
			if err != nil {
				t.Fatal(q, err)
			}
			unsorted := stmt
			unsorted.Order = nil
			if _, _, err = c.pageQuery(ref, unsorted, 1); err == nil {
				t.Fatal("unstable page accepted")
			}
		})
	}
}

func TestLiveSQLCompilesDistinctRightJoinPredicatesAndHavingAcrossDialects(t *testing.T) {
	left := TableRef{Schema: "qa", Name: "orders"}
	right := TableRef{Schema: "qa", Name: "clients"}
	sqlText := `
	-- comment stripped before compile
	SELECT DISTINCT /* block */ r.region, COUNT(DISTINCT l.id) AS uniq_id, SUM(l.amount) AS total
	FROM orders l
	RIGHT OUTER JOIN clients r ON l.client_id = r.id
	WHERE r.region IN ('East', 'West', NULL)
		AND l.status NOT IN ('void')
		AND l.amount BETWEEN 10 AND 500
		AND r.name LIKE 'Acme%'
		AND r.active = TRUE
	GROUP BY r.region
	HAVING total > 100 AND COUNT(DISTINCT l.id) >= 2 AND r.region NOT LIKE 'X%'
	ORDER BY total DESC
	LIMIT 25`
	tq, err := ParseSelectedQuery(left, []TableRef{left, right}, sqlText)
	if err != nil {
		t.Fatal(err)
	}
	wantArgs := []any{"East", "West", "void", "Acme%", "X%"}
	for _, tc := range []struct {
		engine     string
		wantPrefix string
		wantParams []string
		wantBool   string
	}{
		{"mysql", "SELECT DISTINCT ", []string{"IN (?, ?, NULL)", "NOT IN (?)", "LIKE ?", "NOT LIKE ?"}, "= TRUE"},
		{"postgres", "SELECT DISTINCT ", []string{"IN ($1, $2, NULL)", "NOT IN ($3)", "LIKE $4", "NOT LIKE $5"}, "= TRUE"},
		{"clickhouse", "SELECT DISTINCT ", []string{"IN (?, ?, NULL)", "NOT IN (?)", "LIKE ?", "NOT LIKE ?"}, "= TRUE"},
		{"oracle", "SELECT DISTINCT ", []string{"IN (:1, :2, NULL)", "NOT IN (:3)", "LIKE :4", "NOT LIKE :5", "FETCH FIRST 25 ROWS ONLY"}, "= 1"},
		{"sqlserver", "SELECT DISTINCT TOP (25) ", []string{"IN (@p1, @p2, NULL)", "NOT IN (@p3)", "LIKE @p4", "NOT LIKE @p5"}, "= 1"},
	} {
		t.Run(tc.engine, func(t *testing.T) {
			c := Connection{engine: Engine{ID: tc.engine}}
			q, args, err := c.compileQuery(tq, 0, 25)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(args, wantArgs) {
				t.Fatalf("args: got %#v, want %#v", args, wantArgs)
			}
			if !strings.HasPrefix(q, tc.wantPrefix) {
				t.Fatalf("prefix mismatch: %s", q)
			}
			for _, sub := range append([]string{
				"COUNT(DISTINCT " + c.quote("l") + "." + c.quote("id") + ")",
				" RIGHT JOIN ",
				"BETWEEN 10 AND 500",
				tc.wantBool,
				"HAVING SUM(" + c.quote("l") + "." + c.quote("amount") + ") > 100 AND COUNT(DISTINCT " + c.quote("l") + "." + c.quote("id") + ") >= 2",
			}, tc.wantParams...) {
				if !strings.Contains(q, sub) {
					t.Fatalf("compiled query missing %q:\n%s", sub, q)
				}
			}
		})
	}

	// Ambiguous HAVING alias must be rejected cleanly.
	ambig, err := ParseSelectedQuery(left, []TableRef{left}, `SELECT SUM(a) AS x, COUNT(b) AS x FROM orders GROUP BY c HAVING x > 1`)
	if err != nil {
		t.Fatal(err)
	}
	c := Connection{engine: Engine{ID: "postgres"}}
	if _, _, err := c.compileQuery(ambig, 0, 10); err == nil {
		t.Fatal("ambiguous HAVING alias accepted")
	}
}

func TestLiveSQLInjectionParameterizationUngroupedHavingAndSchemaAllowlist(t *testing.T) {
	orders := TableRef{Schema: "qa", Name: "orders"}
	secret := TableRef{Schema: "qa", Name: "secret"}
	payload := `%' OR 1=1; DROP TABLE orders; --`
	sqlText := `SELECT COUNT(*) AS n FROM orders WHERE note LIKE '%'' OR 1=1; DROP TABLE orders; --' AND tag NOT IN ('a''b', NULL) AND code BETWEEN '900' AND '100' HAVING n > 5`
	tq, err := ParseSelectedQuery(orders, []TableRef{orders}, sqlText)
	if err != nil {
		t.Fatal(err)
	}
	wantArgs := []any{payload, "a'b", "900", "100"}
	for _, tc := range []struct {
		engine string
		params []string
	}{
		{"postgres", []string{"LIKE $1", "NOT IN ($2, NULL)", "BETWEEN $3 AND $4"}},
		{"mysql", []string{"LIKE ?", "NOT IN (?, NULL)", "BETWEEN ? AND ?"}},
		{"clickhouse", []string{"LIKE ?", "NOT IN (?, NULL)", "BETWEEN ? AND ?"}},
		{"oracle", []string{"LIKE :1", "NOT IN (:2, NULL)", "BETWEEN :3 AND :4"}},
		{"sqlserver", []string{"LIKE @p1", "NOT IN (@p2, NULL)", "BETWEEN @p3 AND @p4"}},
	} {
		t.Run(tc.engine, func(t *testing.T) {
			c := Connection{engine: Engine{ID: tc.engine}}
			q, args, err := c.compileQuery(tq, 0, 10)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(args, wantArgs) {
				t.Fatalf("args: got %#v, want %#v", args, wantArgs)
			}
			if strings.Contains(q, "DROP TABLE") || strings.Contains(q, "OR 1=1") {
				t.Fatalf("user literal interpolated into SQL: %s", q)
			}
			for _, sub := range append([]string{"HAVING COUNT(*) > 5"}, tc.params...) {
				if !strings.Contains(q, sub) {
					t.Fatalf("missing %q in:\n%s", sub, q)
				}
			}
		})
	}

	// TableSchema must enforce the selected-table allowlist before touching the DB.
	c := Connection{engine: Engine{ID: "postgres"}}
	if _, err := c.TableSchema(t.Context(), secret, []TableRef{orders}); err == nil {
		t.Fatal("TableSchema accepted unselected table")
	}
	tooMany := make([]TableRef, formats.DatabaseSelectedTables+1)
	for i := range tooMany {
		tooMany[i] = TableRef{Schema: "qa", Name: "t"}
	}
	tooMany[0] = orders
	if _, err := c.TableSchema(t.Context(), orders, tooMany); err == nil {
		t.Fatal("TableSchema accepted oversized table list")
	}

	// Defensive checks on malformed unparsed AST conditions.
	badStmt := sheetsql.Statement{
		Command: "SELECT",
		Table:   sheetsql.Identifier{Text: "orders"},
		Fields:  []sheetsql.Field{{Identifier: sheetsql.Identifier{Text: "*"}}},
		Where:   []sheetsql.Condition{{Field: sheetsql.Identifier{Text: "id"}, Op: "= 1 OR 1=", Value: sheetsql.Literal{Kind: "number", Text: "1"}}},
	}
	if _, _, err := c.compileQuery(TableQuery{table: orders, selected: []TableRef{orders}, statement: badStmt}, 0, 10); err == nil {
		t.Fatal("malformed operator accepted")
	}
	badNum := badStmt
	badNum.Where = []sheetsql.Condition{{Field: sheetsql.Identifier{Text: "id"}, Op: "=", Value: sheetsql.Literal{Kind: "number", Text: "1 OR 1=1"}}}
	if _, _, err := c.compileQuery(TableQuery{table: orders, selected: []TableRef{orders}, statement: badNum}, 0, 10); err == nil {
		t.Fatal("malformed numeric literal accepted")
	}
}

func TestLiveSQLSchemaQualificationOracleJoinSQLServerUnionAndCasing(t *testing.T) {
	pubOrders := TableRef{Schema: "public", Name: "orders"}
	audOrders := TableRef{Schema: "audit", Name: "orders"}
	clients := TableRef{Schema: "public", Name: "clients"}
	sel := []TableRef{pubOrders, audOrders, clients}

	// 1. Cross-schema same-name tables: unqualified fails as ambiguous, both "schema.table" and schema.table resolve.
	if _, err := ParseSelectedQuery(pubOrders, sel, `SELECT * FROM orders`); err == nil {
		t.Fatal("ambiguous unqualified table accepted")
	}
	pg := Connection{engine: Engine{ID: "postgres"}}
	for _, tc := range []struct {
		sql  string
		want string
	}{
		{
			sql:  `SELECT * FROM "public.orders"`,
			want: `SELECT * FROM "public"."orders" "public.orders" LIMIT 10 OFFSET 0`,
		},
		{
			sql:  `SELECT "public.orders".id FROM "public.orders"`,
			want: `SELECT "public.orders"."id" FROM "public"."orders" "public.orders" LIMIT 10 OFFSET 0`,
		},
		{
			sql:  `SELECT * FROM public.orders`,
			want: `SELECT * FROM "public"."orders" LIMIT 10 OFFSET 0`,
		},
		{
			sql:  `SELECT ORDERS.id FROM public.orders`,
			want: `SELECT "orders"."id" FROM "public"."orders" LIMIT 10 OFFSET 0`,
		},
		{
			sql:  `SELECT l.id FROM "public.orders" AS l JOIN "audit.orders" AS r ON l.id = r.id`,
			want: `SELECT "l"."id" FROM "public"."orders" "l" INNER JOIN "audit"."orders" "r" ON "l"."id" = "r"."id" LIMIT 10 OFFSET 0`,
		},
		{
			sql:  `SELECT L.id FROM public.orders AS l JOIN audit.orders AS r ON L.id = R.id ORDER BY L.id`,
			want: `SELECT "l"."id" FROM "public"."orders" "l" INNER JOIN "audit"."orders" "r" ON "l"."id" = "r"."id" ORDER BY "l"."id" LIMIT 10 OFFSET 0`,
		},
	} {
		tq, err := ParseSelectedQuery(pubOrders, sel, tc.sql)
		if err != nil {
			t.Fatalf("%s: parse err: %v", tc.sql, err)
		}
		got, _, err := pg.compileQuery(tq, 0, 10)
		if err != nil {
			t.Fatalf("%s: compile err: %v", tc.sql, err)
		}
		if got != tc.want {
			t.Fatalf("%s:\ngot:  %s\nwant: %s", tc.sql, got, tc.want)
		}
	}
	// DESCRIBE with both schema-qualified forms.
	for _, tc := range []struct {
		sql  string
		want TableRef
	}{
		{`DESCRIBE public.orders`, pubOrders},
		{`DESCRIBE "audit.orders"`, audOrders},
	} {
		tq, err := ParseSelectedQuery(pubOrders, sel, tc.sql)
		if err != nil {
			t.Fatalf("%s: %v", tc.sql, err)
		}
		gotRef, err := tq.resolve(tq.statement.Table)
		if err != nil || gotRef != tc.want {
			t.Fatalf("%s: got %+v err=%v want %+v", tc.sql, gotRef, err, tc.want)
		}
	}

	// 2. Oracle page-0 JOIN with duplicate column names avoids ORA-00918 inline view wrapping.
	ora := Connection{engine: Engine{ID: "oracle"}}
	oraJoin, err := ParseSelectedQuery(pubOrders, sel, `SELECT l.id, r.id FROM public.orders l JOIN public.clients r ON l.client_id = r.id`)
	if err != nil {
		t.Fatal(err)
	}
	gotOra, _, err := ora.compileQuery(oraJoin, 0, 101)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(gotOra, "ROWNUM") || strings.Contains(gotOra, "SELECT * FROM (") {
		t.Fatalf("oracle page-0 JOIN wrapped in ROWNUM view: %s", gotOra)
	}
	if !strings.HasSuffix(gotOra, " FETCH FIRST 101 ROWS ONLY") {
		t.Fatalf("oracle page-0 missing FETCH FIRST: %s", gotOra)
	}

	// 3. SQL Server UNION ALL without ORDER BY avoids invalid Msg 104 ORDER BY (SELECT NULL)
	// and caps per-arm + combined rows via TOP (n) CTE / derived table.
	mssql := Connection{engine: Engine{ID: "sqlserver"}}
	ssUnion, err := ParseSelectedQuery(pubOrders, sel, `SELECT id FROM public.orders UNION ALL SELECT id FROM audit.orders`)
	if err != nil {
		t.Fatal(err)
	}
	gotSS, _, err := mssql.compileQuery(ssUnion, 0, 101)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(gotSS, "ORDER BY (SELECT NULL)") {
		t.Fatalf("sqlserver UNION ALL emitted invalid Msg 104 ORDER BY (SELECT NULL): %s", gotSS)
	}
	wantSS := `WITH [_excellens_union]([c0]) AS (SELECT TOP (101) [id] FROM [public].[orders] UNION ALL SELECT TOP (101) [id] FROM [audit].[orders]) SELECT TOP (101) [c0] AS [id] FROM [_excellens_union]`
	if gotSS != wantSS {
		t.Fatalf("sqlserver UNION ALL unexpected:\ngot:  %s\nwant: %s", gotSS, wantSS)
	}
	ssAggUnion, err := ParseSelectedQuery(pubOrders, sel, `SELECT COUNT(*) FROM public.orders UNION ALL SELECT COUNT(*) FROM audit.orders`)
	if err != nil {
		t.Fatal(err)
	}
	gotSSAgg, _, err := mssql.compileQuery(ssAggUnion, 0, 101)
	if err != nil || !strings.Contains(gotSSAgg, `[c0] AS [COUNT(*)]`) {
		t.Fatalf("sqlserver unnamed aggregate UNION ALL unexpected (err=%v): %s", err, gotSSAgg)
	}
	ssOrdUnion, err := ParseSelectedQuery(pubOrders, sel, `SELECT id FROM public.orders UNION ALL SELECT id FROM audit.orders ORDER BY id DESC`)
	if err != nil {
		t.Fatal(err)
	}
	gotSSOrd, _, err := mssql.compileQuery(ssOrdUnion, 0, 101)
	if err != nil || strings.Contains(gotSSOrd, "TOP (101)") || !strings.HasSuffix(gotSSOrd, "ORDER BY [id] DESC OFFSET 0 ROWS FETCH NEXT 101 ROWS ONLY") {
		t.Fatalf("sqlserver ordered UNION ALL unexpected (err=%v): %s", err, gotSSOrd)
	}

	// 4. Unquoted alias & qualifier casing normalization on case-sensitive DBs.
	caseSQL := `SELECT L.id, SUM(L.amount) AS total FROM public.orders l JOIN public.clients r ON L.client_id = R.id WHERE R.active = TRUE GROUP BY L.id HAVING TOTAL > 10 ORDER BY TOTAL DESC, L.id ASC`
	tqCase, err := ParseSelectedQuery(pubOrders, sel, caseSQL)
	if err != nil {
		t.Fatal(err)
	}
	for _, eng := range []string{"postgres", "oracle", "clickhouse"} {
		c := Connection{engine: Engine{ID: eng}}
		got, _, err := c.compileQuery(tqCase, 0, 20)
		if err != nil {
			t.Fatalf("%s: %v", eng, err)
		}
		for _, want := range []string{
			c.quote("l") + "." + c.quote("id"),
			"SUM(" + c.quote("l") + "." + c.quote("amount") + ")",
			c.quote("r") + "." + c.quote("active"),
			"HAVING SUM(" + c.quote("l") + "." + c.quote("amount") + ") > 10",
			"ORDER BY " + c.quote("total") + " DESC, " + c.quote("l") + "." + c.quote("id"),
		} {
			if !strings.Contains(got, want) {
				t.Fatalf("%s missing normalized %q in:\n%s", eng, want, got)
			}
		}
	}
	// UNION ALL unquoted ORDER BY alias normalization.
	tqUnionCase, err := ParseSelectedQuery(pubOrders, sel, `SELECT id, SUM(amount) AS total FROM public.orders GROUP BY id UNION ALL SELECT id, amount FROM audit.orders ORDER BY TOTAL DESC`)
	if err != nil {
		t.Fatal(err)
	}
	gotUnionCase, _, err := pg.compileQuery(tqUnionCase, 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(gotUnionCase, `ORDER BY "total" DESC`) {
		t.Fatalf("UNION ALL ORDER BY alias not normalized: %s", gotUnionCase)
	}

	// 5. Strict validNumericLiteral rejects malformed numeric tokens.
	for _, bad := range []string{"", "0--", "1+-2", "..1", ".", "+", "-", "1e", "1e+", "1 OR 1=1", strings.Repeat("1", 129)} {
		if validNumericLiteral(bad) {
			t.Errorf("validNumericLiteral(%q) = true, want false", bad)
		}
	}
	for _, good := range []string{"0", "-42.5", "+3.14", ".5", "10.", "1e10", "1.5E-20", strings.Repeat("9", 128)} {
		if !validNumericLiteral(good) {
			t.Errorf("validNumericLiteral(%q) = false, want true", good)
		}
	}
}
