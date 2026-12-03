package analysis

import (
	"archive/zip"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"excellens/internal/formats"
)

// PivotTable describes user-facing report output. NumericValues identifies
// exact aggregate cells, avoiding CSV formula injection and XLSX precision loss.
type PivotTable struct {
	SQLKinds []string // optional strict cell types for a SQL worksheet

	Headers       []string
	Rows          [][]string
	NumericValues [][]bool
	PercentValues [][]bool
	Precision     int
}

func BuildPivotTable(q Query, result Result, fields []Field) PivotTable {
	if result.Tree != nil {
		q.Rows = result.RowFields
	}
	labels := make(map[string]string, len(fields)+len(q.Transforms))
	for _, f := range fields {
		labels[f.ID] = f.Name
	}
	for _, t := range q.Transforms {
		labels[t.ID] = t.Name
	}
	name := func(id string) string {
		if id == "" {
			return "记录数"
		}
		if labels[id] != "" {
			return labels[id]
		}
		return id
	}
	metrics := queryMetrics(q)
	metricLabel := func(m Metric) string {
		suffix := ComparisonLabel(m)
		if suffix != "" {
			suffix = " · " + suffix
		}
		if m.Name != "" {
			return m.Name + suffix
		}
		if m.Aggregate == "formula" {
			label := strings.TrimSpace(m.Formula)
			if label == "" {
				label = "计算指标"
			}
			return label + suffix
		}
		aggregate := map[string]string{
			"sum":      "求和",
			"count":    "计数",
			"average":  "平均",
			"min":      "最小",
			"max":      "最大",
			"distinct": "去重数",
			"median":   "中位数",
			"p25":      "P25",
			"p75":      "P75",
			"p90":      "P90",
			"p95":      "P95",
			"stddev":   "标准差",
		}[m.Aggregate]
		if m.Aggregate == "count" && m.Field == "" {
			return "记录数" + suffix
		}
		return name(m.Field) + " · " + aggregate + suffix
	}
	dims := len(q.Rows)
	if dims == 0 {
		dims = 1
	}
	headers := make([]string, 0, dims+(len(result.ColumnKeys)+1)*len(metrics))
	if len(q.Rows) == 0 {
		headers = append(headers, "分类")
	} else {
		for _, f := range q.Rows {
			headers = append(headers, name(f))
		}
	}
	hasColumns := len(q.Columns) > 0
	if hasColumns {
		for _, column := range result.ColumnKeys {
			if column == "" {
				column = "（空白）"
			}
			for _, metric := range metrics {
				headers = append(headers, column+" · "+metricLabel(metric))
			}
		}
		for _, metric := range metrics {
			headers = append(headers, "合计 · "+metricLabel(metric))
		}
	} else {
		for _, metric := range metrics {
			headers = append(headers, metricLabel(metric))
		}
	}
	rows := make([][]string, 0, len(result.Rows)+1)
	nums := make([][]bool, 0, len(result.Rows)+1)
	percentages := make([][]bool, 0, len(result.Rows)+1)
	for _, r := range result.Rows {
		line := make([]string, 0, len(headers))
		numeric := make([]bool, 0, len(headers))
		percent := make([]bool, dims)
		appendCell := func(cell Cell) {
			text, number, percentage := outputCell(cell)
			line, numeric, percent = append(line, text), append(numeric, number), append(percent, percentage)
		}
		if len(q.Rows) == 0 {
			line = append(line, "全部")
			numeric = append(numeric, false)
		} else if r.IsOther {
			otherLabel := "其他"
			if r.OtherCount > 0 {
				otherLabel = fmt.Sprintf("其他（%d项）", r.OtherCount)
			}
			line = append(line, otherLabel)
			numeric = append(numeric, false)
			for i := 1; i < len(q.Rows); i++ {
				line = append(line, "")
				numeric = append(numeric, false)
			}
		} else {
			line = append(line, r.Keys...)
			for range r.Keys {
				numeric = append(numeric, false)
			}
		}
		if hasColumns {
			for j := range result.ColumnKeys {
				for k := range metrics {
					cell := Cell{}
					if j < len(r.MetricValues) && k < len(r.MetricValues[j]) {
						cell = r.MetricValues[j][k]
					} else if k == 0 && j < len(r.Values) {
						cell = r.Values[j]
					}
					appendCell(cell)
				}
			}
		}
		for k := range metrics {
			cell := Cell{}
			if k < len(r.MetricTotals) {
				cell = r.MetricTotals[k]
			} else if k == 0 {
				cell = r.Total
			}
			appendCell(cell)
		}
		rows = append(rows, line)
		nums = append(nums, numeric)
		percentages = append(percentages, percent)
	}
	footer := make([]string, dims)
	footerNums := make([]bool, dims)
	footerPercent := make([]bool, dims)
	appendFooter := func(cell Cell) {
		text, number, percentage := outputCell(cell)
		footer, footerNums, footerPercent = append(footer, text), append(footerNums, number), append(footerPercent, percentage)
	}
	footer[0] = "总计"
	if result.Truncated {
		footer[0] = "全量总计（含未显示项）"
	}
	if hasColumns {
		for j := range result.ColumnKeys {
			for k := range metrics {
				cell := Cell{}
				if j < len(result.MetricColumnTotals) && k < len(result.MetricColumnTotals[j]) {
					cell = result.MetricColumnTotals[j][k]
				} else if k == 0 && j < len(result.Totals) {
					cell = result.Totals[j]
				}
				appendFooter(cell)
			}
		}
	}
	for k := range metrics {
		cell := Cell{}
		if k < len(result.MetricGrand) {
			cell = result.MetricGrand[k]
		} else if k == 0 {
			cell = result.Grand
		}
		appendFooter(cell)
	}
	rows = append(rows, footer)
	nums = append(nums, footerNums)
	percentages = append(percentages, footerPercent)
	return PivotTable{Headers: headers, Rows: rows, NumericValues: nums, PercentValues: percentages, Precision: q.Precision}
}

// numericSafe guards Excel's 15-significant-digit numeric precision limit.
// Longer decimals are stored as inline strings, never silently rounded.
var decimalString = regexp.MustCompile(`^[+-]?(?:\d+(?:\.\d*)?|\.\d+)(?:[Ee][+-]?\d+)?$`)

var excelNumericMin, _ = Decimal("2.2250738585072014e-308")
var excelNumericMax, _ = Decimal("9.99999999999999e307")

func numericSafe(s string) bool {
	n := len(s)
	if n == 0 {
		return false
	}
	if n <= 300 {
		i := 0
		if s[0] == '-' || s[0] == '+' {
			i = 1
		}
		if i == n {
			return false
		}
		hasDigit := false
		dot := false
		started := false
		significant := 0
		for ; i < n; i++ {
			c := s[i]
			if c >= '0' && c <= '9' {
				hasDigit = true
				if c != '0' {
					started = true
				}
				if started {
					significant++
					if significant > 15 {
						return false
					}
				}
				continue
			}
			if c == '.' {
				if dot {
					return false
				}
				dot = true
				continue
			}
			if c == 'e' || c == 'E' {
				return numericSafeSlow(s)
			}
			return false
		}
		return hasDigit
	}
	return numericSafeSlow(s)
}

func numericSafeSlow(s string) bool {
	if !decimalString.MatchString(s) {
		return false
	}
	significant := 0
	started := false
	mantissa := s
	if exponent := strings.IndexAny(s, "eE"); exponent >= 0 {
		mantissa = s[:exponent]
	}
	for _, r := range mantissa {
		if r >= '1' && r <= '9' {
			started = true
		}
		if r >= '0' && r <= '9' && started {
			significant++
		}
	}
	if significant > 15 {
		return false
	}
	value, ok := Decimal(s)
	if !ok {
		return false
	}
	value.Abs(value)
	// A ratio can have few significant digits and still underflow/overflow
	// Excel. Keep it as exact text rather than writing a numeric zero/infinity.
	return value.Sign() == 0 || value.Cmp(excelNumericMin) >= 0 && value.Cmp(excelNumericMax) <= 0
}

var excelISODatePattern = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}(?:T\d{2}:\d{2}:\d{2}(?:\.\d{1,9})?)?$`)

// excelISODateSafe accepts only timezone-free ISO-8601 calendar dates and
// timestamps from 1900 onward that Excel opens cleanly in OOXML <c t="d"> cells.
func excelISODateSafe(s string) bool {
	if len(s) < 10 || !excelISODatePattern.MatchString(s) {
		return false
	}
	layout := "2006-01-02"
	if len(s) > 10 {
		layout = "2006-01-02T15:04:05.999999999"
	}
	t, err := time.Parse(layout, s)
	return err == nil && t.Year() >= 1900 && t.Year() <= 9999
}

func appendXMLValue(dst []byte, s string) []byte {
	// XML 1.0 disallows most control characters, but allows tabs/newlines.
	start := 0
	for i := 0; i < len(s); {
		b := s[i]
		if b < 0x80 {
			if b >= 0x20 && b != '&' && b != '<' && b != '>' && b != '"' && b != '\'' {
				i++
				continue
			}
			if i > start {
				dst = append(dst, s[start:i]...)
			}
			switch b {
			case '"':
				dst = append(dst, "&#34;"...)
			case '\'':
				dst = append(dst, "&#39;"...)
			case '&':
				dst = append(dst, "&amp;"...)
			case '<':
				dst = append(dst, "&lt;"...)
			case '>':
				dst = append(dst, "&gt;"...)
			case '\t':
				dst = append(dst, "&#x9;"...)
			case '\n':
				dst = append(dst, "&#xA;"...)
			case '\r':
				dst = append(dst, "&#xD;"...)
			}
			i++
			start = i
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			if i > start {
				dst = append(dst, s[start:i]...)
			}
			dst = utf8.AppendRune(dst, utf8.RuneError)
			i++
			start = i
			continue
		}
		if (r >= 0x80 && r <= 0xD7FF) || (r >= 0xE000 && r <= 0xFFFD) || (r >= 0x10000 && r <= 0x10FFFF) {
			i += size
			continue
		}
		if i > start {
			dst = append(dst, s[start:i]...)
		}
		i += size
		start = i
	}
	if start < len(s) {
		dst = append(dst, s[start:]...)
	}
	return dst
}
func xlsxCol(col int) string {
	var out string
	for col > 0 {
		col--
		out = string(rune('A'+col%26)) + out
		col /= 26
	}
	return out
}
func zipWrite(z *zip.Writer, name, data string) error {
	f, err := z.Create(name)
	if err != nil {
		return err
	}
	_, err = io.WriteString(f, data)
	return err
}
func ExportPivotXLSX(w io.Writer, grid PivotTable) error {
	if len(grid.Headers) == 0 || len(grid.Headers) > formats.ExcelColumns || len(grid.Rows) > formats.ExcelRows-1 {
		return fmt.Errorf("报表尺寸超过Excel限制")
	}
	precision := grid.Precision
	if precision < 0 || precision > 10 {
		return fmt.Errorf("导出显示精度无效")
	}
	if grid.SQLKinds != nil {
		if len(grid.SQLKinds) != len(grid.Rows) {
			return fmt.Errorf("invalid SQL result types")
		}
		if len(grid.NumericValues) != 0 && len(grid.NumericValues) != len(grid.Rows) {
			return fmt.Errorf("导出数值类型或百分比行数不匹配")
		}
	} else if len(grid.NumericValues) != len(grid.Rows) {
		return fmt.Errorf("导出数值类型或百分比行数不匹配")
	}
	if len(grid.PercentValues) != 0 && len(grid.PercentValues) != len(grid.Rows) {
		return fmt.Errorf("导出数值类型或百分比行数不匹配")
	}
	x, err := newTableXLSXWriter(w, grid.Headers, precision, grid.SQLKinds != nil)
	if err != nil {
		return err
	}
	for i, row := range grid.Rows {
		if grid.SQLKinds != nil && len(grid.SQLKinds[i]) != len(row) {
			return fmt.Errorf("invalid SQL result row types")
		}
		if len(row) != len(grid.Headers) {
			return fmt.Errorf("导出第%d行的列数不匹配", i+2)
		}
		for _, v := range row {
			if !utf8.ValidString(v) {
				return fmt.Errorf("导出含有无效UTF-8")
			}
		}
		var numeric []bool
		if len(grid.NumericValues) > 0 {
			numeric = grid.NumericValues[i]
		}
		var percentages []bool
		if len(grid.PercentValues) > 0 {
			percentages = grid.PercentValues[i]
		}
		kinds := ""
		if grid.SQLKinds != nil {
			kinds = grid.SQLKinds[i]
		}
		if err := x.writeRow(row, kinds, numeric, percentages, false); err != nil {
			return err
		}
	}
	return x.Close()
}

// SQLXLSXWriter holds the current XML buffer and ZIP compressor. Rows can be
// supplied directly by a query without building an analysis worksheet.
type SQLXLSXWriter struct {
	zip       *zip.Writer
	sheet     io.Writer
	cols      []string
	rows      int
	rowDigits [20]byte
	buf       []byte
}

func NewSQLXLSXWriter(w io.Writer, headers []string) (*SQLXLSXWriter, error) {
	if len(headers) == 0 || len(headers) > formats.ExcelColumns {
		return nil, fmt.Errorf("invalid XLSX column count")
	}
	for i, h := range headers {
		if !validSQLXLSXText(h) {
			return nil, fmt.Errorf("header %d cannot be represented in XLSX", i+1)
		}
	}
	return newTableXLSXWriter(w, headers, 0, true)
}

func validSQLXLSXText(s string) bool {
	units := 0
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 || r < 32 && r != 9 && r != 10 && r != 13 || r == 0xfffe || r == 0xffff {
			return false
		}
		units++
		if r > 0xffff {
			units++
		}
		if units > formats.ExcelCellTextUnits {
			return false
		}
		i += size
	}
	return !strings.Contains(s, "_") || !xlsxEscapedCode.MatchString(s)
}

var xlsxEscapedCode = regexp.MustCompile(`(?i)_x[[:xdigit:]]{4}_`)

func (x *SQLXLSXWriter) WriteRow(values []string, kinds string) error {
	if x.rows >= formats.ExcelRows {
		return fmt.Errorf("SQL result exceeds %d data rows in one XLSX sheet", formats.ExcelRows-1)
	}
	if len(values) != len(x.cols) || len(kinds) != len(values) {
		return fmt.Errorf("inconsistent SQL result schema")
	}
	for i, v := range values {
		if !validSQLXLSXText(v) {
			return fmt.Errorf("cell at result row %d, column %d cannot be represented in XLSX", x.rows, i+1)
		}
	}
	return x.writeRow(values, kinds, nil, nil, false)
}

func newTableXLSXWriter(w io.Writer, headers []string, precision int, sqlTypes bool) (*SQLXLSXWriter, error) {
	zw := zip.NewWriter(w)
	const contentType = `<?xml version="1.0" encoding="UTF-8"?><Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/><Default Extension="xml" ContentType="application/xml"/><Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/><Override PartName="/xl/worksheets/sheet1.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/><Override PartName="/xl/styles.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.styles+xml"/></Types>`
	if err := zipWrite(zw, "[Content_Types].xml", contentType); err != nil {
		return nil, err
	}
	if err := zipWrite(zw, "_rels/.rels", `<?xml version="1.0" encoding="UTF-8"?><Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="xl/workbook.xml"/></Relationships>`); err != nil {
		return nil, err
	}
	if err := zipWrite(zw, "xl/_rels/workbook.xml.rels", `<?xml version="1.0" encoding="UTF-8"?><Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet1.xml"/><Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/styles" Target="styles.xml"/></Relationships>`); err != nil {
		return nil, err
	}
	sheetName := "透视结果"
	if sqlTypes {
		sheetName = "SQL"
	}
	if err := zipWrite(zw, "xl/workbook.xml", `<?xml version="1.0" encoding="UTF-8"?><workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><sheets><sheet name="`+sheetName+`" sheetId="1" r:id="rId1"/></sheets><calcPr calcMode="manual"/></workbook>`); err != nil {
		return nil, err
	}
	percentFormat := "0"
	if precision > 0 {
		percentFormat += "." + strings.Repeat("0", precision)
	}
	styles := `<?xml version="1.0" encoding="UTF-8"?><styleSheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><numFmts count="1"><numFmt numFmtId="164" formatCode="` + percentFormat + `%"/></numFmts><fonts count="2"><font><sz val="11"/><name val="Aptos"/></font><font><b/><sz val="11"/><color rgb="FFFFFFFF"/><name val="Aptos"/></font></fonts><fills count="3"><fill><patternFill patternType="none"/></fill><fill><patternFill patternType="gray125"/></fill><fill><patternFill patternType="solid"><fgColor rgb="FF294C61"/><bgColor indexed="64"/></patternFill></fill></fills><borders count="1"><border><left/><right/><top/><bottom/><diagonal/></border></borders><cellStyleXfs count="1"><xf numFmtId="0" fontId="0" fillId="0" borderId="0"/></cellStyleXfs><cellXfs count="3"><xf numFmtId="0" fontId="0" fillId="0" borderId="0" xfId="0"/><xf numFmtId="0" fontId="1" fillId="2" borderId="0" xfId="0" applyFont="1" applyFill="1"/><xf numFmtId="164" fontId="0" fillId="0" borderId="0" xfId="0" applyNumberFormat="1"/></cellXfs></styleSheet>`
	if err := zipWrite(zw, "xl/styles.xml", styles); err != nil {
		return nil, err
	}
	sheet, err := zw.Create("xl/worksheets/sheet1.xml")
	if err != nil {
		return nil, err
	}
	x := &SQLXLSXWriter{zip: zw, sheet: sheet, cols: make([]string, len(headers)), buf: make([]byte, 0, 256<<10)}
	for i := range x.cols {
		x.cols[i] = xlsxCol(i + 1)
	}
	x.buf = append(x.buf, `<?xml version="1.0" encoding="UTF-8"?><worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetViews><sheetView workbookViewId="0"><pane ySplit="1" topLeftCell="A2" activePane="bottomLeft" state="frozen"/></sheetView></sheetViews><sheetFormatPr defaultRowHeight="16"/><sheetData>`...)
	if err := x.writeRow(headers, "", nil, nil, true); err != nil {
		return nil, err
	}
	return x, nil
}
func (x *SQLXLSXWriter) writeRow(values []string, kinds string, numeric, percentages []bool, header bool) error {
	buf := x.buf
	rowStr := strconv.AppendInt(x.rowDigits[:0], int64(x.rows+1), 10)
	buf = append(buf, `<row r="`...)
	buf = append(buf, rowStr...)
	buf = append(buf, `">`...)
	for i, v := range values {
		kind := byte(0)
		if !header && kinds != "" {
			kind = kinds[i]
		}
		if kind == '0' || v == "" && kind != 't' {
			continue
		}
		col := x.cols[i]
		if kind == 'b' {
			buf = append(buf, `<c r="`...)
			buf = append(buf, col...)
			buf = append(buf, rowStr...)
			if v == "1" || strings.EqualFold(v, "true") {
				buf = append(buf, `" t="b"><v>1</v></c>`...)
			} else {
				buf = append(buf, `" t="b"><v>0</v></c>`...)
			}
		} else if kind == 'd' && excelISODateSafe(v) {
			buf = append(buf, `<c r="`...)
			buf = append(buf, col...)
			buf = append(buf, rowStr...)
			buf = append(buf, `" t="d"><v>`...)
			buf = appendXMLValue(buf, v)
			buf = append(buf, `</v></c>`...)
		} else if kind == 'e' {
			buf = append(buf, `<c r="`...)
			buf = append(buf, col...)
			buf = append(buf, rowStr...)
			buf = append(buf, `" t="e"><v>`...)
			buf = appendXMLValue(buf, v)
			buf = append(buf, `</v></c>`...)
		} else if !header && ((len(numeric) == 0 && kind == 'n') || (i < len(numeric) && numeric[i])) && numericSafe(v) {
			buf = append(buf, `<c r="`...)
			buf = append(buf, col...)
			buf = append(buf, rowStr...)
			if i < len(percentages) && percentages[i] {
				buf = append(buf, `" s="2"><v>`...)
			} else {
				buf = append(buf, `"><v>`...)
			}
			buf = append(buf, v...)
			buf = append(buf, `</v></c>`...)
		} else {
			buf = append(buf, `<c r="`...)
			buf = append(buf, col...)
			buf = append(buf, rowStr...)
			if header {
				buf = append(buf, `" s="1" t="inlineStr"><is><t xml:space="preserve">`...)
			} else {
				buf = append(buf, `" t="inlineStr"><is><t xml:space="preserve">`...)
			}
			buf = appendXMLValue(buf, v)
			buf = append(buf, `</t></is></c>`...)
		}
	}
	buf = append(buf, `</row>`...)
	x.rows++
	if len(buf) >= 256<<10 {
		if _, err := x.sheet.Write(buf); err != nil {
			return err
		}
		buf = buf[:0]
	}
	x.buf = buf
	return nil
}
func (x *SQLXLSXWriter) Close() error {
	buf := x.buf
	buf = append(buf, `</sheetData>`...)
	if x.rows > 1 {
		buf = append(buf, `<autoFilter ref="A1:`...)
		buf = append(buf, x.cols[len(x.cols)-1]...)
		buf = strconv.AppendInt(buf, int64(x.rows), 10)
		buf = append(buf, `"/>`...)
	}
	buf = append(buf, `</worksheet>`...)
	if _, err := x.sheet.Write(buf); err != nil {
		return err
	}
	return x.zip.Close()
}
