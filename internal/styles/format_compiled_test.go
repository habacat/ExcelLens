package styles

import (
	"math"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestTableStyleHelpersAndASCIIMasks(t *testing.T) {
	sx := StyleSheetXML{}
	sx.NumFmts.Items = []NumFmtXML{
		{ID: 164, Code: `#,##0.00;[Red](#,##0.00);"-"`},
		{ID: 165, Code: `[$¥-804]#,##0.00;([$¥-804]#,##0.00)`},
		{ID: 166, Code: `yyyy-mm-dd`},
		{ID: 167, Code: `m/d/yy h:mm:ss AM/PM`},
		{ID: 168, Code: `0.00 "USD"`},
		{ID: 169, Code: `0.00E+00`},
		{ID: 170, Code: `dddd, mmmm d, yyyy`},
		{ID: 171, Code: `0.00 "K"`},
		{ID: 172, Code: `0.00 "ſ"`},
		{ID: 173, Code: `[$EUR-407]#,##0.00`},
		{ID: 174, Code: `h:mm A/P`},
	}
	sx.CellXfs = []XFXML{
		{NumFmtID: 0},   // 0: General
		{NumFmtID: 2},   // 1: 0.00
		{NumFmtID: 4},   // 2: #,##0.00
		{NumFmtID: 10},  // 3: 0.00%
		{NumFmtID: 11},  // 4: scientific 0.00E+00
		{NumFmtID: 14},  // 5: builtin date yyyy-mm-dd
		{NumFmtID: 15},  // 6: builtin date d-mmm-yy (Jan..Dec)
		{NumFmtID: 18},  // 7: builtin time h:mm AM/PM
		{NumFmtID: 44},  // 8: builtin accounting
		{NumFmtID: 164}, // 9: custom accounting
		{NumFmtID: 165}, // 10: custom RMB currency
		{NumFmtID: 166}, // 11: custom date yyyy-mm-dd
		{NumFmtID: 167}, // 12: custom datetime AM/PM
		{NumFmtID: 168}, // 13: custom literal "USD"
		{NumFmtID: 169}, // 14: custom scientific
		{NumFmtID: 170}, // 15: custom long weekday/month
		{NumFmtID: 171}, // 16: Kelvin sign
		{NumFmtID: 172}, // 17: long s
		{NumFmtID: 173}, // 18: bracket currency [$EUR-407]
		{NumFmtID: 174}, // 19: custom A/P
	}
	tbl := BuildTable(sx, nil)

	// IsGeneralStyle
	if !tbl.IsGeneralStyle(0) {
		t.Fatal("style 0 should be General")
	}
	if !tbl.IsGeneralStyle(-1) || !tbl.IsGeneralStyle(999) {
		t.Fatal("out-of-range style should resolve to General")
	}
	for s := 1; s < len(tbl.Styles); s++ {
		if tbl.IsGeneralStyle(s) {
			t.Fatalf("style %d (fmtID=%d) should not be General", s, tbl.Styles[s].NumFmtID)
		}
	}
	var nilTbl *Table
	if !nilTbl.IsGeneralStyle(0) {
		t.Fatal("nil table should default to General")
	}

	// NumericFormatCanEmitLetters
	canEmit := map[int]bool{
		0:  true,  // General can emit 'e'/'E'
		1:  false, // 0.00
		2:  false, // #,##0.00
		3:  false, // 0.00%
		4:  true,  // scientific E
		5:  false, // yyyy-mm-dd
		6:  true,  // d-mmm-yy (Jan..Dec)
		7:  true,  // h:mm AM/PM
		8:  false, // accounting 44
		9:  false, // custom accounting
		10: false, // custom RMB currency
		11: false, // custom yyyy-mm-dd
		12: true,  // custom AM/PM
		13: true,  // custom "USD"
		14: true,  // custom scientific
		15: true,  // custom dddd, mmmm
		16: true,  // Kelvin sign -> 'k'
		17: true,  // long s -> 's'
		18: true,  // [$EUR-407] -> 'e','u','r'
		19: true,  // A/P -> 'a','p'
	}
	for style, want := range canEmit {
		if got := tbl.NumericFormatCanEmitLetters(style); got != want {
			t.Errorf("NumericFormatCanEmitLetters(%d) = %v, want %v", style, got, want)
		}
	}

	// NumericFormatCanMatchASCII
	matchCases := []struct {
		name   string
		style  int
		needle string
		want   bool
	}{
		{"General matches numeric", 0, "1234.56", true},
		{"General matches scientific e", 0, "1.5e-10", true},
		{"General rejects audit-tail-end", 0, "audit-tail-end", false},
		{"Fixed2 matches numeric", 1, "123.45", true},
		{"Fixed2 rejects e", 1, "1e5", false},
		{"Fixed2 rejects audit", 1, "audit", false},
		{"Sci11 matches E", 4, "1.23e+05", true},
		{"Sci11 rejects usd", 4, "usd", false},
		{"Date14 matches iso date", 5, "2025-09-30", true},
		{"Date14 rejects jan", 5, "jan", false},
		{"Date15 matches jan", 6, "jan", true},
		{"Date15 matches sep", 6, "sep", true},
		{"Date15 rejects xyz", 6, "xyz", false},
		{"Date15 rejects audit-tail-end (missing i)", 6, "audit-tail-end", false},
		{"Time18 matches am", 7, "am", true},
		{"Time18 matches pm", 7, "pm", true},
		{"Time18 rejects jan", 7, "jan", false},
		{"CustomAMPM matches pm", 12, "12:00 pm", true},
		{"CustomAMPM rejects utc", 12, "utc", false},
		{"CustomUSD matches usd", 13, "usd", true},
		{"CustomUSD matches uppercase USD", 13, "USD", true},
		{"CustomUSD rejects eur", 13, "eur", false},
		{"CustomSci matches e", 14, "e", true},
		{"CustomSci rejects a", 14, "a", false},
		{"LongDate matches wednesday", 15, "wednesday", true},
		{"LongDate matches february", 15, "february", true},
		{"LongDate rejects q", 15, "q", false},
		{"Kelvin matches k", 16, "k", true},
		{"Kelvin rejects a", 16, "a", false},
		{"LongS matches s", 17, "s", true},
		{"LongS rejects a", 17, "a", false},
		{"BracketEUR matches eur", 18, "eur", true},
		{"BracketEUR rejects usd", 18, "usd", false},
		{"CustomAP matches a", 19, "a", true},
		{"CustomAP matches p", 19, "p", true},
		{"CustomAP rejects m", 19, "m", false},
		{"Non-ASCII needle always allowed", 1, "人民币", true},
	}
	for _, tc := range matchCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tbl.NumericFormatCanMatchASCII(tc.style, tc.needle); got != tc.want {
				t.Errorf("NumericFormatCanMatchASCII(%d, %q) = %v, want %v", tc.style, tc.needle, got, tc.want)
			}
		})
	}

	// NumericFormatCanMatchAnyASCII across different workbooks
	// 1) Pure reporting workbook: General + fixed + accounting + ISO date
	pureSX := StyleSheetXML{}
	pureSX.NumFmts.Items = []NumFmtXML{
		{ID: 164, Code: `#,##0.00;[Red](#,##0.00);"-"`},
		{ID: 165, Code: `yyyy-mm-dd`},
	}
	pureSX.CellXfs = []XFXML{
		{NumFmtID: 0},
		{NumFmtID: 2},
		{NumFmtID: 4},
		{NumFmtID: 14},
		{NumFmtID: 44},
		{NumFmtID: 164},
		{NumFmtID: 165},
	}
	pureTbl := BuildTable(pureSX, nil)
	if pureTbl.NumericFormatCanMatchAnyASCII("audit-tail-end") {
		t.Fatal("pure numeric+General workbook should reject 'audit-tail-end'")
	}
	if !pureTbl.NumericFormatCanMatchAnyASCII("1.5e-5") {
		t.Fatal("pure numeric+General workbook must allow 'e' for General")
	}
	if !pureTbl.NumericFormatCanMatchAnyASCII("1,234.56") {
		t.Fatal("pure numeric+General workbook must allow numeric needle")
	}

	// 2) Fixed-only workbook (no General)
	fixedSX := StyleSheetXML{}
	fixedSX.CellXfs = []XFXML{{NumFmtID: 2}, {NumFmtID: 4}}
	fixedTbl := BuildTable(fixedSX, nil)
	if fixedTbl.NumericFormatCanMatchAnyASCII("e") {
		t.Fatal("fixed-only workbook should reject 'e'")
	}
	if !fixedTbl.NumericFormatCanMatchAnyASCII("99.95") {
		t.Fatal("fixed-only workbook must allow numeric needle")
	}

	// 3) Workbook containing custom "USD"
	usdSX := StyleSheetXML{}
	usdSX.NumFmts.Items = []NumFmtXML{{ID: 164, Code: `0.00 "USD"`}}
	usdSX.CellXfs = []XFXML{{NumFmtID: 0}, {NumFmtID: 164}}
	usdTbl := BuildTable(usdSX, nil)
	if !usdTbl.NumericFormatCanMatchAnyASCII("usd") {
		t.Fatal("workbook with USD style must allow 'usd'")
	}
	if usdTbl.NumericFormatCanMatchAnyASCII("eur") {
		t.Fatal("workbook with General+USD should reject 'eur'")
	}

	// 4) Manual literal Table (not built via BuildTable) works identically
	manualTbl := &Table{
		Styles:  []StyleInfo{{NumFmtID: 0}, {NumFmtID: 164}},
		NumFmts: map[int]string{164: `0.00 "USD"`},
	}
	if !manualTbl.NumericFormatCanMatchASCII(1, "usd") || manualTbl.NumericFormatCanMatchASCII(1, "eur") {
		t.Fatal("manual uncompiled Table did not compute exact style ASCII mask")
	}
	if !manualTbl.NumericFormatCanMatchAnyASCII("usd") || manualTbl.NumericFormatCanMatchAnyASCII("audit") {
		t.Fatal("manual uncompiled Table did not compute exact union ASCII mask")
	}
	if !nilTbl.NumericFormatCanMatchAnyASCII("1e5") || nilTbl.NumericFormatCanMatchAnyASCII("audit") {
		t.Fatal("nil Table should use General mask")
	}
}

func TestTurkishDottedIASCIIMask(t *testing.T) {
	sx := StyleSheetXML{}
	sx.NumFmts.Items = []NumFmtXML{
		{ID: 164, Code: `"İstanbul "0`},
	}
	sx.CellXfs = []XFXML{
		{NumFmtID: 164},
	}
	tbl := BuildTable(sx, nil)
	manualTbl := &Table{
		Styles:  []StyleInfo{{NumFmtID: 164}},
		NumFmts: map[int]string{164: `"İstanbul "0`},
	}
	for _, cur := range []*Table{&tbl, manualTbl} {
		formatted := cur.FormatNumeric("42", 0, false)
		if formatted != "İstanbul 42" {
			t.Fatalf("FormatNumeric = %q, want %q", formatted, "İstanbul 42")
		}
		if !strings.Contains(strings.ToLower(formatted), "istanbul") {
			t.Fatalf("expected strings.ToLower(%q) to contain %q", formatted, "istanbul")
		}
		if !cur.NumericFormatCanEmitLetters(0) {
			t.Fatal("NumericFormatCanEmitLetters(0) = false, want true")
		}
		if !cur.NumericFormatCanMatchASCII(0, "istanbul") {
			t.Fatal(`NumericFormatCanMatchASCII(0, "istanbul") = false, want true`)
		}
		if !cur.NumericFormatCanMatchASCII(0, "i") {
			t.Fatal(`NumericFormatCanMatchASCII(0, "i") = false, want true`)
		}
		if cur.NumericFormatCanMatchASCII(0, "z") {
			t.Fatal(`NumericFormatCanMatchASCII(0, "z") = true, want false`)
		}
		if !cur.NumericFormatCanMatchAnyASCII("istanbul") || !cur.NumericFormatCanMatchAnyASCII("i") {
			t.Fatal("NumericFormatCanMatchAnyASCII rejected istanbul/i")
		}
		if cur.NumericFormatCanMatchAnyASCII("z") {
			t.Fatal(`NumericFormatCanMatchAnyASCII("z") = true, want false`)
		}
	}
}

func TestCompiledFormatParityAndEdgeCases(t *testing.T) {
	sx := StyleSheetXML{}
	sx.NumFmts.Items = []NumFmtXML{
		{ID: 164, Code: `#,##0.00;[Red](#,##0.00);"-"`},
		{ID: 165, Code: `[$¥-804]#,##0.00;([$¥-804]#,##0.00)`},
		{ID: 166, Code: `[$¥-804]#,##0.00;-[$¥-804]#,##0.00`},
		{ID: 167, Code: `%0.00`},
		{ID: 168, Code: `[Red]General`},
		{ID: 169, Code: `"General"`},
		{ID: 170, Code: `0.00 "Item #1"`},
		{ID: 171, Code: `General`},
		{ID: 172, Code: `0000`},
		{ID: 173, Code: `#,##0.00;(#,##0.00);_(* "-"??_)`},
		{ID: 174, Code: `yyyy/m/d h:mm AM/PM`},
		{ID: 175, Code: `0.000E+00`},
	}
	sx.CellXfs = []XFXML{
		{NumFmtID: 0},   // 0
		{NumFmtID: 1},   // 1
		{NumFmtID: 2},   // 2
		{NumFmtID: 3},   // 3
		{NumFmtID: 4},   // 4
		{NumFmtID: 5},   // 5
		{NumFmtID: 7},   // 6
		{NumFmtID: 9},   // 7
		{NumFmtID: 10},  // 8
		{NumFmtID: 11},  // 9
		{NumFmtID: 14},  // 10
		{NumFmtID: 15},  // 11
		{NumFmtID: 16},  // 12
		{NumFmtID: 17},  // 13
		{NumFmtID: 18},  // 14
		{NumFmtID: 19},  // 15
		{NumFmtID: 20},  // 16
		{NumFmtID: 21},  // 17
		{NumFmtID: 22},  // 18
		{NumFmtID: 37},  // 19
		{NumFmtID: 39},  // 20
		{NumFmtID: 44},  // 21
		{NumFmtID: 45},  // 22
		{NumFmtID: 46},  // 23
		{NumFmtID: 47},  // 24
		{NumFmtID: 164}, // 25
		{NumFmtID: 165}, // 26
		{NumFmtID: 166}, // 27
		{NumFmtID: 167}, // 28
		{NumFmtID: 168}, // 29
		{NumFmtID: 169}, // 30
		{NumFmtID: 170}, // 31
		{NumFmtID: 171}, // 32
		{NumFmtID: 172}, // 33
		{NumFmtID: 173}, // 34
		{NumFmtID: 174}, // 35
		{NumFmtID: 175}, // 36
	}
	tbl := BuildTable(sx, nil)

	cases := []struct {
		style int
		raw   string
		want  string
	}{
		{0, "-0", "0"},
		{0, "-0.000", "0"},
		{0, "12345.678", "12345.678"},
		{0, "-1e-999", "-1e-999"},
		{0, "NaN", "NaN"},
		{1, "12.5", "13"},
		{2, "-0.0", "0.00"},
		{2, "0.005", "0.01"},
		{2, "0.004", "0.00"},
		{2, "-1e-999", "-1e-999"},
		{3, "1234567.6", "1,234,568"},
		{4, "-1234567.895", "-1,234,567.90"},
		{4, "9007199254740993.31", "9,007,199,254,740,993.31"},
		{5, "-1234", "($1,234)"},
		{6, "1234.5", "$1,234.50"},
		{6, "-0.0", "$0.00"},
		{7, "0.126", "13%"},
		{8, "0.12345", "12.35%"},
		{9, "1234.5", "1.23E+03"},
		{10, "45930", "2025-09-30"},
		{10, "60", "1900-02-29"},
		{11, "45930", "30-Sep-25"},
		{11, "60", "29-Feb-00"},
		{12, "45930", "30-Sep"},
		{13, "45930", "Sep-25"},
		{14, "45930.5", "12:00 PM"},
		{14, "45930.0", "12:00 AM"},
		{15, "45930.75", "6:00:00 PM"},
		{16, "45930.75", "18:00"},
		{17, "45930.75", "18:00:00"},
		{18, "45930.75", "2025-09-30 18:00"},
		{18, "60.5", "1900-02-29 12:00"},
		{19, "0", "-"},
		{19, "-1234.5", "(1,235)"},
		{20, "-1234.5", "(1,234.50)"},
		{21, "-0.0001", "(0.00)"},
		{21, "-0", "-"},
		{22, "0.045", "04:48"},
		{23, "1.5", "36:00:00"},
		{24, "0.0007", "01:00.5"},
		{25, "-1234.50", "(1,234.50)"},
		{25, "-0", "-"},
		{26, "-123.45", "(¥123.45)"},
		{27, "-123.45", "-¥123.45"},
		{28, "0.125", "%12.50"},
		{29, "12.50", "12.5"},
		{30, "12.50", "General"},
		{31, "12.34", "12.34 Item #1"},
		{32, "1e-5", "0.00001"},
		{32, "-0", "0"},
		{33, "42", "0042"},
		{34, "0", "-"},
		{35, "45930.5", "2025/9/30 12:00 PM"},
		{36, "1234.5", "1.234E+03"},
	}

	for _, tc := range cases {
		got1 := tbl.FormatNumeric(tc.raw, tc.style, false)
		got2 := FormatNumeric(tc.raw, tc.style, tbl.Styles, tbl.NumFmts, false)
		got3 := tbl.FormatNumericID(tc.raw, tbl.Styles[tc.style].NumFmtID, false)
		got4 := FormatNumericID(tc.raw, tbl.Styles[tc.style].NumFmtID, tbl.NumFmts, false)
		if got1 != tc.want {
			t.Errorf("Table.FormatNumeric(style=%d, raw=%q) = %q, want %q", tc.style, tc.raw, got1, tc.want)
		}
		if got2 != tc.want {
			t.Errorf("FormatNumeric(style=%d, raw=%q) = %q, want %q", tc.style, tc.raw, got2, tc.want)
		}
		if got3 != tc.want {
			t.Errorf("Table.FormatNumericID(id=%d, raw=%q) = %q, want %q", tbl.Styles[tc.style].NumFmtID, tc.raw, got3, tc.want)
		}
		if got4 != tc.want {
			t.Errorf("FormatNumericID(id=%d, raw=%q) = %q, want %q", tbl.Styles[tc.style].NumFmtID, tc.raw, got4, tc.want)
		}
		// Verify ASCII mask soundness: if output contains ASCII letters,
		// NumericFormatCanMatchASCII MUST return true for the formatted display!
		if tc.raw != "NaN" && tc.raw != "-1e-999" {
			if !tbl.NumericFormatCanMatchASCII(tc.style, got1) {
				t.Errorf("SOUNDNESS VIOLATION: style=%d raw=%q formatted=%q rejected by NumericFormatCanMatchASCII", tc.style, tc.raw, got1)
			}
			if !tbl.NumericFormatCanMatchAnyASCII(got1) {
				t.Errorf("SOUNDNESS VIOLATION: style=%d raw=%q formatted=%q rejected by NumericFormatCanMatchAnyASCII", tc.style, tc.raw, got1)
			}
		}
	}
}

func TestExcelSerialTimeExactReferenceParity(t *testing.T) {
	refSerial := func(serial float64, date1904 bool) time.Time {
		whole := int64(math.Floor(serial))
		fraction := serial - float64(whole)
		var base time.Time
		if date1904 {
			base = time.Date(1904, 1, 1, 0, 0, 0, 0, time.UTC)
		} else if whole < 60 {
			base = time.Date(1899, 12, 31, 0, 0, 0, 0, time.UTC)
		} else {
			base = time.Date(1899, 12, 30, 0, 0, 0, 0, time.UTC)
		}
		if !date1904 && whole == 60 {
			return time.Date(1900, 2, 28, 0, 0, 0, 0, time.UTC).Add(time.Duration(math.Round(fraction*86400)) * time.Second)
		}
		tm := base.AddDate(0, 0, int(whole))
		seconds := int64(math.Round(fraction * 86400))
		if seconds >= 86400 {
			tm = tm.AddDate(0, 0, 1)
			seconds = 0
		}
		return tm.Add(time.Duration(seconds) * time.Second)
	}

	serials := []float64{0, 0.5, 0.999999, 1, 59, 59.999999, 60, 60.5, 60.999999, 61, 365, 366, 36525, 36526, 45930.25, 45930.75, 2958465}
	for _, date1904 := range []bool{false, true} {
		for _, s := range serials {
			got := ExcelSerialTime(s, date1904)
			want := refSerial(s, date1904)
			if !got.Equal(want) {
				t.Fatalf("ExcelSerialTime(%v, %v) = %v, want %v", s, date1904, got, want)
			}
		}
	}
}

func TestCompiledFormatConcurrentReadsRaceFree(t *testing.T) {
	tbl := benchStyleTable()
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 2000; i++ {
				style := (id + i) % len(tbl.Styles)
				raw := strconv.FormatFloat(float64(i-1000)*1.2345, 'f', 4, 64)
				_ = tbl.FormatNumeric(raw, style, false)
				_ = FormatNumeric(raw, style, tbl.Styles, tbl.NumFmts, false)
				_ = FormatNumericID(raw, tbl.Styles[style].NumFmtID, tbl.NumFmts, false)
				_ = tbl.IsGeneralStyle(style)
				_ = tbl.NumericFormatCanEmitLetters(style)
				_ = tbl.NumericFormatCanMatchASCII(style, "audit-tail-end")
				_ = tbl.NumericFormatCanMatchAnyASCII("audit-tail-end")
				_ = tbl.NumericFormatCanMatchNonASCII()
			}
		}(g)
	}
	wg.Wait()
}

func TestNumericFormatCanMatchNonASCII(t *testing.T) {
	var nilTbl *Table
	if nilTbl.NumericFormatCanMatchNonASCII() {
		t.Fatal("nil Table must return false")
	}
	emptyTbl := &Table{}
	if emptyTbl.NumericFormatCanMatchNonASCII() {
		t.Fatal("empty Table must return false")
	}

	// Standard built-in ASCII formats + custom ASCII currency/date/scientific.
	asciiSX := StyleSheetXML{}
	asciiSX.NumFmts.Items = []NumFmtXML{
		{ID: 164, Code: `#,##0.00;[Red](#,##0.00);"-"`},
		{ID: 165, Code: `0.00 "USD"`},
		{ID: 166, Code: `dddd, mmmm d, yyyy h:mm AM/PM`},
		{ID: 167, Code: `0.00E+00`},
	}
	asciiSX.CellXfs = []XFXML{
		{NumFmtID: 0}, {NumFmtID: 1}, {NumFmtID: 2}, {NumFmtID: 4},
		{NumFmtID: 10}, {NumFmtID: 11}, {NumFmtID: 14}, {NumFmtID: 15},
		{NumFmtID: 18}, {NumFmtID: 22}, {NumFmtID: 44}, {NumFmtID: 48},
		{NumFmtID: 164}, {NumFmtID: 165}, {NumFmtID: 166}, {NumFmtID: 167},
	}
	asciiTbl := BuildTable(asciiSX, nil)
	if asciiTbl.NumericFormatCanMatchNonASCII() {
		t.Fatal("ASCII-only stylesheet falsely reported NumericFormatCanMatchNonASCII=true")
	}
	manualASCII := &Table{Styles: asciiTbl.Styles, NumFmts: asciiTbl.NumFmts}
	if manualASCII.NumericFormatCanMatchNonASCII() {
		t.Fatal("manual ASCII-only Table falsely reported NumericFormatCanMatchNonASCII=true")
	}

	// Each non-ASCII case (compiled + manual uncompiled) must return true.
	nonASCIICases := []struct {
		name    string
		numFmts []NumFmtXML
		xfs     []XFXML
	}{
		{
			name:    "custom CJK suffix",
			numFmts: []NumFmtXML{{ID: 164, Code: `0"审计"`}},
			xfs:     []XFXML{{NumFmtID: 0}, {NumFmtID: 164}},
		},
		{
			name:    "custom RMB currency",
			numFmts: []NumFmtXML{{ID: 164, Code: `[$¥-804]#,##0.00`}},
			xfs:     []XFXML{{NumFmtID: 0}, {NumFmtID: 164}},
		},
		{
			name:    "custom CJK date",
			numFmts: []NumFmtXML{{ID: 164, Code: `yyyy"年"mm"月"dd"日"`}},
			xfs:     []XFXML{{NumFmtID: 0}, {NumFmtID: 164}},
		},
		{
			name:    "custom CJK literal",
			numFmts: []NumFmtXML{{ID: 164, Code: `"合格"`}},
			xfs:     []XFXML{{NumFmtID: 0}, {NumFmtID: 164}},
		},
		{
			name: "builtin CJK date 27",
			xfs:  []XFXML{{NumFmtID: 0}, {NumFmtID: 27}},
		},
		{
			name: "builtin CJK date 55",
			xfs:  []XFXML{{NumFmtID: 0}, {NumFmtID: 55}},
		},
	}
	for _, tc := range nonASCIICases {
		t.Run(tc.name, func(t *testing.T) {
			sx := StyleSheetXML{CellXfs: tc.xfs}
			sx.NumFmts.Items = tc.numFmts
			compiled := BuildTable(sx, nil)
			if !compiled.NumericFormatCanMatchNonASCII() {
				t.Fatalf("BuildTable: NumericFormatCanMatchNonASCII = false, want true")
			}
			manual := &Table{
				Styles:  make([]StyleInfo, len(tc.xfs)),
				NumFmts: compiled.NumFmts,
			}
			for i, xf := range tc.xfs {
				manual.Styles[i] = StyleInfo{NumFmtID: xf.NumFmtID}
			}
			if !manual.NumericFormatCanMatchNonASCII() {
				t.Fatalf("manual Table: NumericFormatCanMatchNonASCII = false, want true")
			}
		})
	}
}
