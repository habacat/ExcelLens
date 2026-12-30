package styles

import (
	"encoding/xml"
	"math"
	"math/big"
	"strconv"
	"strings"
	"testing"

	"excellens/internal/excelformula"
	"excellens/internal/formats"
)

func TestDifferentialStyleByteLimitKeepsOnlyCompleteSourcePrefix(t *testing.T) {
	// The second record starts inside the budget and ends outside it.
	data := `<styleSheet><dxfs count="3"><dxf><font><b/></font></dxf><dxf>` +
		strings.Repeat(" ", formats.ConditionalMetadataBytes) + `</dxf><dxf/></dxfs></styleSheet>`
	var sx StyleSheetXML
	if err := xml.NewDecoder(strings.NewReader(data)).Decode(&sx); err != nil {
		t.Fatal(err)
	}
	table := BuildTable(sx, nil)
	if table.DifferentialCount != 3 || len(table.DifferentialStyles) != 1 || table.DifferentialNotice != "" {
		t.Fatal(table.DifferentialCount, len(table.DifferentialStyles), table.DifferentialNotice)
	}
	if bold := table.DifferentialStyles[0].Font.Bold; bold == nil || !*bold {
		t.Fatal("first complete DXF was lost")
	}
}

func TestNumberFormatFontColor(t *testing.T) {
	values := SectionTextColors(165, `#,##0.00;[Red](#,##0.00);[Blue]"-"`)
	if values[0] != "" || values[1] != "#FF0000" || values[2] != "#0000FF" {
		t.Fatalf("format color directives: %#v", values)
	}
	table := []StyleInfo{{SectionColors: values}}
	for _, tc := range []struct{ raw, want string }{{"-19.5", "#FF0000"}, {"0", "#0000FF"}, {"10", ""}} {
		if got := NumericTextColor(tc.raw, 0, table); got != tc.want {
			t.Errorf("%s color = %s, want %s", tc.raw, got, tc.want)
		}
	}
	if got := SectionTextColors(40, "")[1]; got != "#FF0000" {
		t.Errorf("builtin red negative: %s", got)
	}
}

func TestVisualColorTolerance(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"FF112233", "#112233"}, {"00AABBCC", "#AABBCC"}, {"#aAbBcC", "#AABBCC"}, {"broken", ""}, {"12345", ""},
	} {
		if got := ParseHexColor(tc.in); got != tc.want {
			t.Errorf("%s => %s, want %s", tc.in, got, tc.want)
		}
	}
	if got := TintHex("#000000", 1); got != "#FFFFFF" {
		t.Errorf("positive tint: %s", got)
	}
	if got := TintHex("#FFFFFF", -1); got != "#000000" {
		t.Errorf("negative tint: %s", got)
	}
	if got := TintHex("#112233", 0); got != "#112233" {
		t.Errorf("zero tint: %s", got)
	}
}

func TestFormatCustomNumberSignedZeroAndDates(t *testing.T) {
	if got := FormatCustomNumber(math.Copysign(0, -1), `0.00;[Red](0.00);"-"`, false); got != "-" {
		t.Fatalf("negative signed zero custom = %q", got)
	}
	if got := FormatCustomDate(45930.5, `m/d/yy h:mm:ss AM/PM`, false); got != "9/30/25 12:00:00 PM" {
		t.Fatalf("custom date = %q", got)
	}
	if got := FormatCustomDate(1.5, `[h]:mm:ss`, false); got != "36:00:00" {
		t.Fatalf("elapsed hours = %q", got)
	}
	if !CalendarDateNumberFormat(14, "") || CalendarDateNumberFormat(20, "") {
		t.Fatal("calendar date number format classification regressed")
	}
	for _, format := range []string{
		`0;-0;"-"??"元"`, `0;-0;"-"??"万"`, `0;-0;"-"??)`,
		`0;-0;"-"??%`, `0;-0;"-"??\元`,
	} {
		if dash, ok := formatZeroSectionDash(SplitFormatSections(format)[2]); ok {
			t.Fatalf("incorrectly dropped literal from %q to %q", format, dash)
		}
	}
}

func FuzzDecimalFixedDisplayRoundsOriginalDecimal(f *testing.F) {
	f.Add(int64(2675), int8(-3), uint8(2))
	f.Add(int64(900719925474099331), int8(-2), uint8(2))
	f.Add(int64(-9995), int8(-3), uint8(2))
	f.Fuzz(func(t *testing.T, coefficient int64, exponent int8, places uint8) {
		exp, decimals := int(exponent)%10, int(places)%11
		raw := strconv.FormatInt(coefficient, 10) + "e" + strconv.Itoa(exp)
		n, ok := excelformula.ParseDecimal(raw)
		if !ok {
			t.Fatal("valid decimal rejected", raw)
		}
		got, ok := decimalFixedAbs(n, decimals, 0, 1, false)
		if !ok {
			t.Fatal("bounded decimal refused", raw)
		}
		r, ok := new(big.Rat).SetString(raw)
		if !ok {
			t.Fatal(raw)
		}
		r.Abs(r)
		scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals)), nil)
		r.Mul(r, new(big.Rat).SetInt(scale))
		q, remainder := new(big.Int), new(big.Int)
		q.QuoRem(r.Num(), r.Denom(), remainder)
		if new(big.Int).Lsh(remainder, 1).Cmp(r.Denom()) >= 0 {
			q.Add(q, big.NewInt(1))
		}
		want := q.String()
		if len(want) <= decimals {
			want = strings.Repeat("0", decimals+1-len(want)) + want
		}
		if decimals > 0 {
			at := len(want) - decimals
			want = want[:at] + "." + want[at:]
		}
		if got != want {
			t.Fatal(raw, decimals, got, want)
		}
	})
}

func TestAuditDateAndCurrencyFormattingRegressions(t *testing.T) {
	if got := FormatCustomDate(45930, `YYYY-MM-DD`, false); got != "2025-09-30" {
		t.Errorf("YYYY-MM-DD = %q, want 2025-09-30", got)
	}
	if got := FormatCustomDate(45930, `yyyy年m月d日`, false); got != "2025年9月30日" {
		t.Errorf("yyyy年m月d日 = %q, want 2025年9月30日", got)
	}
	if got := FormatCustomDate(45930.25, `h:mm A/P`, false); got != "6:00 A" {
		t.Errorf("AM A/P = %q, want 6:00 A", got)
	}
	if got := FormatCustomDate(45930.75, `h:mm A/P`, false); got != "6:00 P" {
		t.Errorf("PM A/P = %q, want 6:00 P", got)
	}
	if got := FormatCustomDate(45930.5, `h:mm AM/PM "UTC"`, false); got != "12:00 PM UTC" {
		t.Errorf("mid-string AM/PM = %q, want 12:00 PM UTC", got)
	}
	if got := FormatCustomNumber(-123.45, `[$¥-804]#,##0.00;([$¥-804]#,##0.00)`, false); got != "(¥123.45)" {
		t.Errorf("negative parenthesized currency = %q, want (¥123.45)", got)
	}
	if got := FormatCustomNumber(-123.45, `[$¥-804]#,##0.00;-[$¥-804]#,##0.00`, false); got != "-¥123.45" {
		t.Errorf("negative signed currency = %q, want -¥123.45", got)
	}
	if got, ok := FormatDecimalDisplay("-123.45", `[$¥-804]#,##0.00;([$¥-804]#,##0.00)`, 164); !ok || got != "(¥123.45)" {
		t.Errorf("decimal negative parenthesized currency = %q ok=%v, want (¥123.45)", got, ok)
	}
	if got := FormatCustomNumber(12.34, `0.00 "Item #1"`, false); got != "12.34 Item #1" {
		t.Errorf("quoted placeholder literal = %q, want 12.34 Item #1", got)
	}
	if got := TintHex("#112233", math.NaN()); got != "#112233" {
		t.Errorf("TintHex(NaN) = %q, want #112233", got)
	}
	if got := TintHex("#112233", math.Inf(1)); got != "#112233" {
		t.Errorf("TintHex(+Inf) = %q, want #112233", got)
	}
}
