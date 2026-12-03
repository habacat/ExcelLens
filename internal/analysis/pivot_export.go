package analysis

import (
	"archive/zip"
	"bufio"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/klauspost/compress/flate"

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

var (
	daysInMonthTable = [13]int{0, 31, 28, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31}

	// xmlByteClass classifies each byte for single-pass XML validation/escaping:
	//   0: safe printable ASCII (0x20..0x7F except XML specials and '_')
	//   1: '_' (safe in plain XML; triggers _xXXXX_ check in strict SQL XLSX)
	//   2: XML-escapable ('"', '\'', '&', '<', '>', '\t', '\n', '\r')
	//   3: disallowed ASCII control byte (0x00..0x1F other than \t, \n, \r)
	//   4: non-ASCII UTF-8 byte (>= 0x80)
	xmlByteClass [256]uint8
	isHexByte    [256]bool
)

func init() {
	for i := 0; i < 0x20; i++ {
		xmlByteClass[i] = 3
	}
	xmlByteClass['\t'] = 2
	xmlByteClass['\n'] = 2
	xmlByteClass['\r'] = 2
	xmlByteClass['"'] = 2
	xmlByteClass['\''] = 2
	xmlByteClass['&'] = 2
	xmlByteClass['<'] = 2
	xmlByteClass['>'] = 2
	xmlByteClass['_'] = 1
	for i := 0x80; i < 256; i++ {
		xmlByteClass[i] = 4
	}
	for c := byte('0'); c <= '9'; c++ {
		isHexByte[c] = true
	}
	for c := byte('a'); c <= 'f'; c++ {
		isHexByte[c] = true
	}
	for c := byte('A'); c <= 'F'; c++ {
		isHexByte[c] = true
	}
}

func parse2Digits(a, b byte) (int, bool) {
	d0, d1 := a-'0', b-'0'
	if d0 > 9 || d1 > 9 {
		return 0, false
	}
	return int(d0)*10 + int(d1), true
}

// excelISODateSafe accepts only timezone-free ISO-8601 calendar dates and
// timestamps from 1900 onward that Excel opens cleanly in OOXML <c t="d"> cells.
func excelISODateSafe(s string) bool {
	n := len(s)
	if n != 10 && n != 19 && (n < 21 || n > 29) {
		return false
	}
	if s[4] != '-' || s[7] != '-' {
		return false
	}
	yHi, ok := parse2Digits(s[0], s[1])
	if !ok {
		return false
	}
	yLo, ok := parse2Digits(s[2], s[3])
	if !ok {
		return false
	}
	year := yHi*100 + yLo
	if year < 1900 || year > 9999 {
		return false
	}
	month, ok := parse2Digits(s[5], s[6])
	if !ok || month < 1 || month > 12 {
		return false
	}
	day, ok := parse2Digits(s[8], s[9])
	if !ok || day < 1 {
		return false
	}
	maxDay := daysInMonthTable[month]
	if month == 2 && ((year%4 == 0 && year%100 != 0) || year%400 == 0) {
		maxDay = 29
	}
	if day > maxDay {
		return false
	}
	if n == 10 {
		return true
	}
	if s[10] != 'T' || s[13] != ':' || s[16] != ':' {
		return false
	}
	hour, ok := parse2Digits(s[11], s[12])
	if !ok || hour > 23 {
		return false
	}
	minute, ok := parse2Digits(s[14], s[15])
	if !ok || minute > 59 {
		return false
	}
	second, ok := parse2Digits(s[17], s[18])
	if !ok || second > 59 {
		return false
	}
	if n == 19 {
		return true
	}
	if s[19] != '.' {
		return false
	}
	for i := 20; i < n; i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func appendXMLEscapeByte(dst []byte, b byte) []byte {
	switch b {
	case '"':
		return append(dst, "&#34;"...)
	case '\'':
		return append(dst, "&#39;"...)
	case '&':
		return append(dst, "&amp;"...)
	case '<':
		return append(dst, "&lt;"...)
	case '>':
		return append(dst, "&gt;"...)
	case '\t':
		return append(dst, "&#x9;"...)
	case '\n':
		return append(dst, "&#xA;"...)
	case '\r':
		return append(dst, "&#xD;"...)
	}
	return dst
}

func hasXLSXEscapedCodeAt(s string, i int) bool {
	return i+6 < len(s) &&
		(s[i+1] == 'x' || s[i+1] == 'X') &&
		s[i+6] == '_' &&
		isHexByte[s[i+2]] && isHexByte[s[i+3]] && isHexByte[s[i+4]] && isHexByte[s[i+5]]
}

func appendXMLValue(dst []byte, s string) []byte {
	// XML 1.0 disallows most control characters, but allows tabs/newlines.
	start := 0
	for i := 0; i < len(s); {
		c := xmlByteClass[s[i]]
		if c <= 1 {
			i++
			continue
		}
		if c == 2 {
			if i > start {
				dst = append(dst, s[start:i]...)
			}
			dst = appendXMLEscapeByte(dst, s[i])
			i++
			start = i
			continue
		}
		if c == 3 {
			if i > start {
				dst = append(dst, s[start:i]...)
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
		if r == 0xFFFE || r == 0xFFFF {
			if i > start {
				dst = append(dst, s[start:i]...)
			}
			i += size
			start = i
			continue
		}
		i += size
	}
	if start < len(s) {
		dst = append(dst, s[start:]...)
	}
	return dst
}

// appendXMLValueChecked validates UTF-8 and XML-escapes s in a single pass,
// stripping XML-disallowed control characters identically to appendXMLValue.
func appendXMLValueChecked(dst []byte, s string) ([]byte, bool) {
	start := 0
	for i := 0; i < len(s); {
		c := xmlByteClass[s[i]]
		if c <= 1 {
			i++
			continue
		}
		if c == 2 {
			if i > start {
				dst = append(dst, s[start:i]...)
			}
			dst = appendXMLEscapeByte(dst, s[i])
			i++
			start = i
			continue
		}
		if c == 3 {
			if i > start {
				dst = append(dst, s[start:i]...)
			}
			i++
			start = i
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			return nil, false
		}
		if r == 0xFFFE || r == 0xFFFF {
			if i > start {
				dst = append(dst, s[start:i]...)
			}
			i += size
			start = i
			continue
		}
		i += size
	}
	if start < len(s) {
		dst = append(dst, s[start:]...)
	}
	return dst, true
}

// appendValidatedSQLXML performs strict SQL XLSX validation (UTF-8, XML 1.0
// control/non-character rejection, UTF-16 code-unit ceiling, and OOXML
// _xXXXX_ escape guard) and XML escaping in one fused pass.
func appendValidatedSQLXML(dst []byte, s string) ([]byte, bool) {
	n := len(s)
	if n > formats.ExcelCellTextUnits*3 {
		return nil, false
	}
	start := 0
	saved := 0 // utf8Bytes - utf16Units across multibyte runes
	for i := 0; i < n; {
		c := xmlByteClass[s[i]]
		if c == 0 {
			i++
			continue
		}
		if c == 1 {
			if hasXLSXEscapedCodeAt(s, i) {
				return nil, false
			}
			i++
			continue
		}
		if c == 2 {
			if i > start {
				dst = append(dst, s[start:i]...)
			}
			dst = appendXMLEscapeByte(dst, s[i])
			i++
			start = i
			continue
		}
		if c == 3 {
			return nil, false
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if (r == utf8.RuneError && size == 1) || r == 0xFFFE || r == 0xFFFF {
			return nil, false
		}
		if size == 2 {
			saved++
		} else {
			saved += 2
		}
		i += size
	}
	if n-saved > formats.ExcelCellTextUnits {
		return nil, false
	}
	if start < n {
		dst = append(dst, s[start:]...)
	}
	return dst, true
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
	defer x.releaseBuffers()
	for i, row := range grid.Rows {
		if grid.SQLKinds != nil && len(grid.SQLKinds[i]) != len(row) {
			return fmt.Errorf("invalid SQL result row types")
		}
		if len(row) != len(grid.Headers) {
			return fmt.Errorf("导出第%d行的列数不匹配", i+2)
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
		if err := x.writeRow(row, kinds, numeric, percentages, false, rowValidateUTF8); err != nil {
			return err
		}
	}
	return x.Close()
}

const (
	xlsxFlushThreshold = 256 << 10
	xlsxBufInitCap     = 320 << 10
	xlsxBufMaxPoolCap  = 1 << 20
)

var (
	xlsxFlatePool = sync.Pool{
		New: func() any {
			w, _ := flate.NewWriter(io.Discard, flate.BestSpeed)
			return w
		},
	}
	xlsxBufioPool = sync.Pool{
		New: func() any {
			return bufio.NewWriterSize(io.Discard, 256<<10)
		},
	}
	xlsxBufPool = sync.Pool{
		New: func() any {
			b := make([]byte, 0, xlsxBufInitCap)
			return &b
		},
	}
)

type pooledFlateWriter struct {
	w *flate.Writer
}

func (p *pooledFlateWriter) Write(b []byte) (int, error) {
	return p.w.Write(b)
}

func (p *pooledFlateWriter) Close() error {
	w := p.w
	if w == nil {
		return nil
	}
	p.w = nil
	err := w.Close()
	w.Reset(io.Discard)
	xlsxFlatePool.Put(w)
	return err
}

// SQLXLSXWriter holds the current XML buffer and ZIP compressor. Rows can be
// supplied directly by a query without building an analysis worksheet.
type SQLXLSXWriter struct {
	bw        *bufio.Writer
	zip       *zip.Writer
	sheet     io.Writer
	cols      []string
	rows      int
	rowDigits [20]byte
	buf       []byte
	bufPtr    *[]byte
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
	n := len(s)
	if n > formats.ExcelCellTextUnits*3 {
		return false
	}
	saved := 0
	for i := 0; i < n; {
		c := xmlByteClass[s[i]]
		if c == 0 || c == 2 {
			i++
			continue
		}
		if c == 1 {
			if hasXLSXEscapedCodeAt(s, i) {
				return false
			}
			i++
			continue
		}
		if c == 3 {
			return false
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if (r == utf8.RuneError && size == 1) || r == 0xFFFE || r == 0xFFFF {
			return false
		}
		if size == 2 {
			saved++
		} else {
			saved += 2
		}
		i += size
	}
	return n-saved <= formats.ExcelCellTextUnits
}

type rowValidateMode uint8

const (
	rowValidateNone rowValidateMode = iota
	rowValidateUTF8
	rowValidateSQLStrict
)

func (x *SQLXLSXWriter) WriteRow(values []string, kinds string) error {
	if x.rows >= formats.ExcelRows {
		return fmt.Errorf("SQL result exceeds %d data rows in one XLSX sheet", formats.ExcelRows-1)
	}
	if len(values) != len(x.cols) || len(kinds) != len(values) {
		return fmt.Errorf("inconsistent SQL result schema")
	}
	return x.writeRow(values, kinds, nil, nil, false, rowValidateSQLStrict)
}

func newTableXLSXWriter(w io.Writer, headers []string, precision int, sqlTypes bool) (*SQLXLSXWriter, error) {
	var bw *bufio.Writer
	dst := w
	if _, ok := w.(*bufio.Writer); !ok {
		bw = xlsxBufioPool.Get().(*bufio.Writer)
		bw.Reset(w)
		dst = bw
	}
	releaseBW := func() {
		if bw != nil {
			bw.Reset(io.Discard)
			xlsxBufioPool.Put(bw)
			bw = nil
		}
	}
	zw := zip.NewWriter(dst)
	zw.RegisterCompressor(zip.Deflate, func(out io.Writer) (io.WriteCloser, error) {
		fw := xlsxFlatePool.Get().(*flate.Writer)
		fw.Reset(out)
		return &pooledFlateWriter{w: fw}, nil
	})
	const contentType = `<?xml version="1.0" encoding="UTF-8"?><Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/><Default Extension="xml" ContentType="application/xml"/><Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/><Override PartName="/xl/worksheets/sheet1.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/><Override PartName="/xl/styles.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.styles+xml"/></Types>`
	if err := zipWrite(zw, "[Content_Types].xml", contentType); err != nil {
		releaseBW()
		return nil, err
	}
	if err := zipWrite(zw, "_rels/.rels", `<?xml version="1.0" encoding="UTF-8"?><Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="xl/workbook.xml"/></Relationships>`); err != nil {
		releaseBW()
		return nil, err
	}
	if err := zipWrite(zw, "xl/_rels/workbook.xml.rels", `<?xml version="1.0" encoding="UTF-8"?><Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet1.xml"/><Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/styles" Target="styles.xml"/></Relationships>`); err != nil {
		releaseBW()
		return nil, err
	}
	sheetName := "透视结果"
	if sqlTypes {
		sheetName = "SQL"
	}
	if err := zipWrite(zw, "xl/workbook.xml", `<?xml version="1.0" encoding="UTF-8"?><workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><sheets><sheet name="`+sheetName+`" sheetId="1" r:id="rId1"/></sheets><calcPr calcMode="manual"/></workbook>`); err != nil {
		releaseBW()
		return nil, err
	}
	percentFormat := "0"
	if precision > 0 {
		percentFormat += "." + strings.Repeat("0", precision)
	}
	styles := `<?xml version="1.0" encoding="UTF-8"?><styleSheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><numFmts count="1"><numFmt numFmtId="164" formatCode="` + percentFormat + `%"/></numFmts><fonts count="2"><font><sz val="11"/><name val="Aptos"/></font><font><b/><sz val="11"/><color rgb="FFFFFFFF"/><name val="Aptos"/></font></fonts><fills count="3"><fill><patternFill patternType="none"/></fill><fill><patternFill patternType="gray125"/></fill><fill><patternFill patternType="solid"><fgColor rgb="FF294C61"/><bgColor indexed="64"/></patternFill></fill></fills><borders count="1"><border><left/><right/><top/><bottom/><diagonal/></border></borders><cellStyleXfs count="1"><xf numFmtId="0" fontId="0" fillId="0" borderId="0"/></cellStyleXfs><cellXfs count="3"><xf numFmtId="0" fontId="0" fillId="0" borderId="0" xfId="0"/><xf numFmtId="0" fontId="1" fillId="2" borderId="0" xfId="0" applyFont="1" applyFill="1"/><xf numFmtId="164" fontId="0" fillId="0" borderId="0" xfId="0" applyNumberFormat="1"/></cellXfs></styleSheet>`
	if err := zipWrite(zw, "xl/styles.xml", styles); err != nil {
		releaseBW()
		return nil, err
	}
	sheet, err := zw.Create("xl/worksheets/sheet1.xml")
	if err != nil {
		releaseBW()
		return nil, err
	}
	bp := xlsxBufPool.Get().(*[]byte)
	buf := (*bp)[:0]
	x := &SQLXLSXWriter{bw: bw, zip: zw, sheet: sheet, cols: make([]string, len(headers)), buf: buf, bufPtr: bp}
	for i := range x.cols {
		x.cols[i] = xlsxCol(i + 1)
	}
	x.buf = append(x.buf, `<?xml version="1.0" encoding="UTF-8"?><worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetViews><sheetView workbookViewId="0"><pane ySplit="1" topLeftCell="A2" activePane="bottomLeft" state="frozen"/></sheetView></sheetViews><sheetFormatPr defaultRowHeight="16"/><sheetData>`...)
	if err := x.writeRow(headers, "", nil, nil, true, rowValidateNone); err != nil {
		x.releaseBuffers()
		return nil, err
	}
	return x, nil
}

func (x *SQLXLSXWriter) writeRow(values []string, kinds string, numeric, percentages []bool, header bool, mode rowValidateMode) error {
	origLen := len(x.buf)
	buf := x.buf
	rowStr := strconv.AppendInt(x.rowDigits[:0], int64(x.rows+1), 10)
	buf = append(buf, `<row r="`...)
	buf = append(buf, rowStr...)
	buf = append(buf, `">`...)
	failCell := func(colIdx int) error {
		x.buf = x.buf[:origLen]
		if mode == rowValidateSQLStrict {
			return fmt.Errorf("cell at result row %d, column %d cannot be represented in XLSX", x.rows, colIdx+1)
		}
		return fmt.Errorf("导出含有无效UTF-8")
	}
	for i, v := range values {
		kind := byte(0)
		if !header && kinds != "" {
			kind = kinds[i]
		}
		if kind == '0' || v == "" && kind != 't' {
			if v != "" {
				if mode == rowValidateSQLStrict && !validSQLXLSXText(v) {
					return failCell(i)
				}
				if mode == rowValidateUTF8 && !utf8.ValidString(v) {
					return failCell(i)
				}
			}
			continue
		}
		col := x.cols[i]
		if kind == 'b' {
			isTrue := v == "1" || v == "true"
			if !isTrue && v != "0" && v != "false" {
				if mode == rowValidateSQLStrict && !validSQLXLSXText(v) {
					return failCell(i)
				}
				if mode == rowValidateUTF8 && !utf8.ValidString(v) {
					return failCell(i)
				}
				isTrue = strings.EqualFold(v, "true")
			}
			buf = append(buf, `<c r="`...)
			buf = append(buf, col...)
			buf = append(buf, rowStr...)
			if isTrue {
				buf = append(buf, `" t="b"><v>1</v></c>`...)
			} else {
				buf = append(buf, `" t="b"><v>0</v></c>`...)
			}
		} else if kind == 'd' && excelISODateSafe(v) {
			buf = append(buf, `<c r="`...)
			buf = append(buf, col...)
			buf = append(buf, rowStr...)
			buf = append(buf, `" t="d"><v>`...)
			buf = append(buf, v...)
			buf = append(buf, `</v></c>`...)
		} else if kind == 'e' {
			buf = append(buf, `<c r="`...)
			buf = append(buf, col...)
			buf = append(buf, rowStr...)
			buf = append(buf, `" t="e"><v>`...)
			var ok bool
			switch mode {
			case rowValidateSQLStrict:
				buf, ok = appendValidatedSQLXML(buf, v)
				if !ok {
					return failCell(i)
				}
			case rowValidateUTF8:
				buf, ok = appendXMLValueChecked(buf, v)
				if !ok {
					return failCell(i)
				}
			default:
				buf = appendXMLValue(buf, v)
			}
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
			var ok bool
			switch mode {
			case rowValidateSQLStrict:
				buf, ok = appendValidatedSQLXML(buf, v)
				if !ok {
					return failCell(i)
				}
			case rowValidateUTF8:
				buf, ok = appendXMLValueChecked(buf, v)
				if !ok {
					return failCell(i)
				}
			default:
				buf = appendXMLValue(buf, v)
			}
			buf = append(buf, `</t></is></c>`...)
		}
	}
	buf = append(buf, `</row>`...)
	x.rows++
	if len(buf) >= xlsxFlushThreshold {
		if _, err := x.sheet.Write(buf); err != nil {
			x.buf = buf[:0]
			return err
		}
		buf = buf[:0]
	}
	x.buf = buf
	return nil
}

func (x *SQLXLSXWriter) releaseBuffers() {
	if x.bufPtr != nil {
		if cap(x.buf) >= xlsxBufInitCap && cap(x.buf) <= xlsxBufMaxPoolCap {
			*x.bufPtr = x.buf[:0]
			xlsxBufPool.Put(x.bufPtr)
		}
		x.bufPtr = nil
		x.buf = nil
	}
	if x.bw != nil {
		x.bw.Reset(io.Discard)
		xlsxBufioPool.Put(x.bw)
		x.bw = nil
	}
}

func (x *SQLXLSXWriter) Close() error {
	defer x.releaseBuffers()
	buf := x.buf
	buf = append(buf, `</sheetData>`...)
	if x.rows > 1 {
		buf = append(buf, `<autoFilter ref="A1:`...)
		buf = append(buf, x.cols[len(x.cols)-1]...)
		buf = strconv.AppendInt(buf, int64(x.rows), 10)
		buf = append(buf, `"/>`...)
	}
	buf = append(buf, `</worksheet>`...)
	x.buf = buf
	if _, err := x.sheet.Write(buf); err != nil {
		_ = x.zip.Close()
		return err
	}
	if err := x.zip.Close(); err != nil {
		return err
	}
	if x.bw != nil {
		return x.bw.Flush()
	}
	return nil
}
