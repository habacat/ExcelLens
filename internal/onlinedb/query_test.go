package onlinedb

import (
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
