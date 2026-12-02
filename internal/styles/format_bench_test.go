package styles

import (
	"testing"
)

func benchStyleTable() Table {
	sx := StyleSheetXML{}
	sx.NumFmts.Items = []NumFmtXML{
		{ID: 164, Code: `#,##0.00;[Red](#,##0.00);"-"`},
		{ID: 165, Code: `[$¥-804]#,##0.00;([$¥-804]#,##0.00)`},
		{ID: 166, Code: `yyyy-mm-dd`},
		{ID: 167, Code: `m/d/yy h:mm:ss AM/PM`},
		{ID: 168, Code: `0.00 "USD"`},
		{ID: 169, Code: `0.00E+00`},
	}
	sx.CellXfs = []XFXML{
		{NumFmtID: 0},   // 0: General
		{NumFmtID: 2},   // 1: 0.00
		{NumFmtID: 4},   // 2: #,##0.00
		{NumFmtID: 10},  // 3: 0.00%
		{NumFmtID: 14},  // 4: builtin date yyyy-mm-dd
		{NumFmtID: 44},  // 5: builtin accounting
		{NumFmtID: 164}, // 6: custom accounting
		{NumFmtID: 165}, // 7: custom currency
		{NumFmtID: 166}, // 8: custom date yyyy-mm-dd
		{NumFmtID: 167}, // 9: custom datetime AM/PM
		{NumFmtID: 168}, // 10: custom literal USD
		{NumFmtID: 169}, // 11: custom scientific
	}
	return BuildTable(sx, nil)
}

func BenchmarkFormatNumeric(b *testing.B) {
	table := benchStyleTable()
	cases := []struct {
		name  string
		style int
		raw   string
	}{
		{"General", 0, "123456.789"},
		{"GeneralNegZero", 0, "-0.00"},
		{"BuiltinFixed2", 1, "12345.678"},
		{"BuiltinComma2", 2, "-1234567.895"},
		{"BuiltinPercent2", 3, "0.12345"},
		{"BuiltinDate14", 4, "45930"},
		{"BuiltinAccounting44", 5, "-987654.321"},
		{"CustomAccountingPos", 6, "1234567.89"},
		{"CustomAccountingNeg", 6, "-1234567.89"},
		{"CustomAccountingZero", 6, "0"},
		{"CustomCurrencyNeg", 7, "-12345.67"},
		{"CustomDateYMD", 8, "45930"},
		{"CustomDateAMPM", 9, "45930.5"},
		{"CustomLiteralUSD", 10, "42.5"},
		{"CustomScientific", 11, "123456.789"},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			var sink string
			for b.Loop() {
				sink = FormatNumeric(tc.raw, tc.style, table.Styles, table.NumFmts, false)
			}
			_ = sink
		})
	}
}

func BenchmarkFormatNumericID(b *testing.B) {
	numFmts := map[int]string{
		164: `#,##0.00;[Red](#,##0.00);"-"`,
	}
	b.Run("BuiltinComma2", func(b *testing.B) {
		b.ReportAllocs()
		var sink string
		for b.Loop() {
			sink = FormatNumericID("-1234567.895", 4, numFmts, false)
		}
		_ = sink
	})
	b.Run("CustomAccounting", func(b *testing.B) {
		b.ReportAllocs()
		var sink string
		for b.Loop() {
			sink = FormatNumericID("-1234567.895", 164, numFmts, false)
		}
		_ = sink
	})
}

func BenchmarkTableASCIIMask(b *testing.B) {
	table := benchStyleTable()
	b.Run("CanMatchASCII_GeneralReject", func(b *testing.B) {
		b.ReportAllocs()
		var sink bool
		for b.Loop() {
			sink = table.NumericFormatCanMatchASCII(0, "audit-tail-end")
		}
		_ = sink
	})
	b.Run("CanMatchASCII_FixedReject", func(b *testing.B) {
		b.ReportAllocs()
		var sink bool
		for b.Loop() {
			sink = table.NumericFormatCanMatchASCII(2, "audit-tail-end")
		}
		_ = sink
	})
	b.Run("CanMatchAnyASCII_Reject", func(b *testing.B) {
		b.ReportAllocs()
		var sink bool
		for b.Loop() {
			sink = table.NumericFormatCanMatchAnyASCII("audit-tail-end")
		}
		_ = sink
	})
}
