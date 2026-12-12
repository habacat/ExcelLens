package searchdsl

import "testing"

func TestOptionExpressions(t *testing.T) {
	for _, tc := range []struct{ query, hit, miss string }{
		{`(北京 OR 上海) NOT 作废`, "上海总部", "北京作废"},
		{`value:"a b" AND NOT ~"^X"`, "A B", "XA B"},
		{`~"^A[0-9]+$"`, "A123", "a123"},
		{`IN ("001", "北京")`, "001", "1"},
		{`="1"`, "1", "001"},
		{`!=2026-01-01`, "待定", "2026-01-01"},
		{`>= 9007199254740993 AND < 9007199254740994`, "9007199254740993", "9007199254740992"},
		{`BETWEEN -1 AND 10`, "0.5", "002"},
		{`value BETWEEN 2026-01-01 AND 2026-12-31`, "2026-02-28", "2026-02-29"},
		{`IS EMPTY`, "", "0"},
		{`IS NOT EMPTY`, "0", ""},
	} {
		match, err := ParseValue(tc.query)
		if err != nil || !match(tc.hit) || match(tc.miss) {
			t.Errorf("query %q, hit %q, miss %q: %v", tc.query, tc.hit, tc.miss, err)
		}
	}
	for _, bad := range []string{`[价格]>1`, `sheet:A`, `formula:SUM`, `>=bad`, `>001`, `BETWEEN 1 AND 2026-02-28`, `~"["`, `a AND`, `(`} {
		if _, err := ParseValue(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if _, err := Parse(">=10"); err == nil {
		t.Fatal("option shorthand leaked into row searches")
	}
}
