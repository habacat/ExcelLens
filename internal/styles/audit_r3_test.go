package styles

import (
	"reflect"
	"testing"
)

func TestAuditR3FormatFixes(t *testing.T) {
	// 1. Negative section with currency before parentheses or trailing minus must not double-wrap.
	cases := []struct {
		code string
		raw  string
		want string
	}{
		{`#,##0.00;$(#,##0.00)`, "-12.34", "$(12.34)"},
		{`#,##0.00;¥-#,##0.00`, "-12.34", "¥-12.34"},
		{`#,##0.00;#,##0.00-`, "-12.34", "12.34-"},
		{`[Red]General`, "1234.5", "1234.5"},
		{`[Red]General;[Blue]-General`, "-42.5", "-42.5"},
		{`_(* General_)`, "99", "99"},
		{`0;0;\¥"-"`, "0", "¥-"},
		{`#,##0;(#,##0);_(* "-"_)`, "0", "-"},
	}
	for _, tc := range cases {
		var sx StyleSheetXML
		sx.NumFmts.Items = []NumFmtXML{{ID: 164, Code: tc.code}}
		sx.CellXfs = []XFXML{{NumFmtID: 164}}
		tbl := BuildTable(sx, nil)
		if got := FormatNumeric(tc.raw, 0, tbl.Styles, tbl.NumFmts, false); got != tc.want {
			t.Fatalf("FormatNumeric(%q, %q) = %q, want %q", tc.raw, tc.code, got, tc.want)
		}
	}

	// 2. SplitFormatSections must not invert quote state on backslash/underscore/asterisk inside quotes.
	secs := SplitFormatSections(`"a\";0;1`)
	wantSecs := []string{`"a\"`, `0`, `1`}
	if !reflect.DeepEqual(secs, wantSecs) {
		t.Fatalf("SplitFormatSections quote/backslash: got %#v, want %#v", secs, wantSecs)
	}

	// 3. FormatDecimalDisplay handles multi-byte escaped/spacer runes without corrupting UTF-8.
	if got, ok := FormatDecimalDisplay("1234.5", `\¥#,##0.00`, 164); !ok || got != "¥1,234.50" {
		t.Fatalf("FormatDecimalDisplay(\\¥#,##0.00) = (%q, %v), want (\"¥1,234.50\", true)", got, ok)
	}
}
