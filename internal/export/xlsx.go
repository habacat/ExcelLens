package export

import (
	"archive/zip"
	"bufio"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"unicode/utf16"
	"unicode/utf8"

	"excellens/internal/formats"
	"excellens/internal/workbook"

	"github.com/klauspost/compress/flate"
)

var xlsxFlatePool = sync.Pool{
	New: func() any {
		fw, err := flate.NewWriter(io.Discard, flate.BestSpeed)
		if err != nil {
			panic(err)
		}
		return fw
	},
}

type pooledFlateWriter struct {
	fw *flate.Writer
}

func (p *pooledFlateWriter) Write(b []byte) (int, error) {
	return p.fw.Write(b)
}

func (p *pooledFlateWriter) Close() error {
	fw := p.fw
	if fw == nil {
		return nil
	}
	p.fw = nil
	err := fw.Close()
	fw.Reset(io.Discard)
	xlsxFlatePool.Put(fw)
	return err
}

func registerFastDeflate(zw *zip.Writer) {
	zw.RegisterCompressor(zip.Deflate, func(out io.Writer) (io.WriteCloser, error) {
		fw := xlsxFlatePool.Get().(*flate.Writer)
		fw.Reset(out)
		return &pooledFlateWriter{fw: fw}, nil
	})
}

// XLSX output is a new, macro-free, read-only snapshot assembled with the Go
// standard library. Original style records and theme retain their source IDs;
// proven conditional differences append deduplicated ordinary style records.
func writeXLSX(ctx context.Context, dst io.Writer, wb *workbook.Workbook, selections []Selection, opts Options, report Tick) error {
	prepared, err := prepareXLSX(ctx, wb, selections, opts)
	if err != nil {
		return err
	}
	zw := zip.NewWriter(dst)
	registerFastDeflate(zw)
	if err := writeXLSXMetadata(zw, wb, selections, prepared.theme); err != nil {
		return err
	}
	for i, s := range selections {
		if err := ctx.Err(); err != nil {
			return err
		}
		f, err := zw.Create(fmt.Sprintf("xl/worksheets/sheet%d.xml", i+1))
		if err != nil {
			return err
		}
		if err := writeXLSXSheet(ctx, f, wb, s, opts, report, prepared.palette); err != nil {
			return err
		}
	}
	styles, err := zw.Create("xl/styles.xml")
	if err != nil {
		return err
	}
	if err := prepared.palette.write(styles); err != nil {
		return err
	}
	if err := writeXLSXTheme(zw, prepared.theme); err != nil {
		return err
	}
	return zw.Close()
}

type xlsxWriteContext struct {
	palette *xlsxStylePalette
	theme   []byte
}

func prepareXLSX(ctx context.Context, wb *workbook.Workbook, selections []Selection, opts Options) (*xlsxWriteContext, error) {
	if opts.Styles && wb.RichTextNotice() != "" {
		return nil, fmt.Errorf("富文本样式不可用，未生成带格式快照：%s；可关闭原始格式后导出", wb.RichTextNotice())
	}
	for _, s := range selections {
		if opts.Mode == "formula" && (s.Compact || s.Filtered) {
			return nil, errors.New("筛选或选区抽取会改变单元格位置，不能安全原样保留公式；请选择缓存值导出")
		}
	}
	styleRaw := ""
	var theme []byte
	if capability, ok := formats.Lookup(wb.Format); opts.Styles && ok && capability.ID == "xlsx" {
		var err error
		styleRaw, theme, err = loadXLSXStyleSource(ctx, wb)
		if err != nil {
			return nil, fmt.Errorf("读取原始格式失败：%w", err)
		}
	}
	if styleRaw == "" {
		styleRaw = nativeStylesXML(wb, opts.Styles)
	}

	return &xlsxWriteContext{palette: newXLSXStylePalette(ctx, styleRaw), theme: theme}, nil
}
func writeXLSXMetadata(zw *zip.Writer, wb *workbook.Workbook, selections []Selection, theme []byte) error {
	hasTheme := len(theme) > 0
	var types strings.Builder
	types.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?><Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="xml" ContentType="application/xml"/><Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/><Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/><Override PartName="/xl/styles.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.styles+xml"/>`)
	if hasTheme {
		types.WriteString(`<Override PartName="/xl/theme/theme1.xml" ContentType="application/vnd.openxmlformats-officedocument.theme+xml"/>`)
	}
	for i := range selections {
		fmt.Fprintf(&types, `<Override PartName="/xl/worksheets/sheet%d.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/>`, i+1)
	}
	types.WriteString(`</Types>`)
	if err := zipString(zw, "[Content_Types].xml", types.String()); err != nil {
		return err
	}
	if err := zipString(zw, "_rels/.rels", `<?xml version="1.0" encoding="UTF-8"?><Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="xl/workbook.xml"/></Relationships>`); err != nil {
		return err
	}
	var book strings.Builder
	book.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?><workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">`)
	if wb.Date1904 {
		book.WriteString(`<workbookPr date1904="1"/>`)
	}
	book.WriteString(`<sheets>`)
	sheetNames := uniqueXLSXSheetNames(selections)
	for i, name := range sheetNames {
		fmt.Fprintf(&book, `<sheet name="%s" sheetId="%d" r:id="rId%d"/>`, xmlAttr(name), i+1, i+1)
	}
	book.WriteString(`</sheets><calcPr calcMode="manual" fullCalcOnLoad="0"/></workbook>`)
	if err := zipString(zw, "xl/workbook.xml", book.String()); err != nil {
		return err
	}
	var rels strings.Builder
	rels.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?><Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">`)
	for i := range selections {
		fmt.Fprintf(&rels, `<Relationship Id="rId%d" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet%d.xml"/>`, i+1, i+1)
	}
	fmt.Fprintf(&rels, `<Relationship Id="rId%d" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/styles" Target="styles.xml"/>`, len(selections)+1)
	if hasTheme {
		fmt.Fprintf(&rels, `<Relationship Id="rId%d" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/theme" Target="theme/theme1.xml"/>`, len(selections)+2)
	}
	rels.WriteString(`</Relationships>`)
	if err := zipString(zw, "xl/_rels/workbook.xml.rels", rels.String()); err != nil {
		return err
	}

	return nil
}
func writeXLSXTheme(zw *zip.Writer, theme []byte) error {
	if len(theme) == 0 {
		return nil
	}
	f, err := zw.Create("xl/theme/theme1.xml")
	if err != nil {
		return err
	}
	_, err = f.Write(theme)
	return err
}
func uniqueXLSXSheetNames(selections []Selection) []string {
	used := make(map[string]struct{}, len(selections))
	out := make([]string, len(selections))
	for i, s := range selections {
		base := sanitizeXLSXSheetName(s.Sheet.Name, i+1)
		name := base
		for suffix := 2; ; suffix++ {
			key := strings.ToLower(name)
			if _, exists := used[key]; !exists {
				used[key] = struct{}{}
				out[i] = name
				break
			}
			tag := fmt.Sprintf("_%d", suffix)
			name = truncateUTF16(base, 31-len(tag)) + tag
			name = strings.Trim(name, "'")
			if name == "" {
				name = fmt.Sprintf("Sheet%d%s", i+1, tag)
			}
		}
	}
	return out
}

func sanitizeXLSXSheetName(raw string, index int) string {
	var b strings.Builder
	for _, r := range raw {
		switch r {
		case '\\', '/', '?', '*', '[', ']', ':':
			b.WriteByte('_')
		default:
			if r >= 0x20 && r != 0x7f {
				b.WriteRune(r)
			}
		}
	}
	name := strings.Trim(strings.TrimSpace(b.String()), "'")
	name = truncateUTF16(name, 31)
	name = strings.Trim(name, "'")
	if name == "" {
		return fmt.Sprintf("Sheet%d", index)
	}
	return name
}

func truncateUTF16(s string, maxUnits int) string {
	if maxUnits <= 0 {
		return ""
	}
	units := 0
	for i, r := range s {
		n := utf16.RuneLen(r)
		if n < 0 {
			n = 1
		}
		if units+n > maxUnits {
			return s[:i]
		}
		units += n
	}
	return s
}

func zipString(zw *zip.Writer, name, content string) error {
	f, err := zw.Create(name)
	if err != nil {
		return err
	}
	_, err = io.WriteString(f, content)
	return err
}
func xmlAttr(s string) string {
	var b strings.Builder
	xml.EscapeText(&b, []byte(s))
	return strings.ReplaceAll(strings.ReplaceAll(b.String(), `"`, `&quot;`), `'`, `&apos;`)
}
func isValidXMLChar(r rune) bool {
	return r == 0x09 || r == 0x0A || r == 0x0D ||
		(r >= 0x20 && r <= 0xD7FF) ||
		(r >= 0xE000 && r <= 0xFFFD) ||
		(r >= 0x10000 && r <= 0x10FFFF)
}

func appendXMLText(dst []byte, s string) []byte {
	last := 0
	for i := 0; i < len(s); {
		c := s[i]
		if c >= 0x20 && c < 0x80 {
			var esc string
			switch c {
			case '"':
				esc = "&#34;"
			case '\'':
				esc = "&#39;"
			case '&':
				esc = "&amp;"
			case '<':
				esc = "&lt;"
			case '>':
				esc = "&gt;"
			default:
				i++
				continue
			}
			dst = append(dst, s[last:i]...)
			dst = append(dst, esc...)
			i++
			last = i
			continue
		}
		if c < 0x20 {
			var esc string
			switch c {
			case '\t':
				esc = "&#x9;"
			case '\n':
				esc = "&#xA;"
			case '\r':
				esc = "&#xD;"
			default:
				esc = "\uFFFD"
			}
			dst = append(dst, s[last:i]...)
			dst = append(dst, esc...)
			i++
			last = i
			continue
		}
		r, width := utf8.DecodeRuneInString(s[i:])
		if (r == utf8.RuneError && width == 1) || !isValidXMLChar(r) {
			dst = append(dst, s[last:i]...)
			dst = append(dst, "\uFFFD"...)
			i += width
			last = i
			continue
		}
		i += width
	}
	return append(dst, s[last:]...)
}

func xmlText(s string) string {
	return string(appendXMLText(make([]byte, 0, len(s)), s))
}

func appendColumnName(dst []byte, col int) []byte {
	if col <= 0 {
		return dst
	}
	if col <= 26 {
		return append(dst, byte('A'+col-1))
	}
	var tmp [8]byte
	i := len(tmp)
	for col > 0 {
		col--
		i--
		tmp[i] = byte('A' + col%26)
		col /= 26
	}
	return append(dst, tmp[i:]...)
}

func appendXLSXCellOpen(dst []byte, col int, rowNum []byte, hasStyle bool, styleID int) []byte {
	dst = append(dst, `<c r="`...)
	dst = appendColumnName(dst, col)
	dst = append(dst, rowNum...)
	dst = append(dst, '"')
	if hasStyle {
		dst = append(dst, ` s="`...)
		dst = strconv.AppendInt(dst, int64(styleID), 10)
		dst = append(dst, '"')
	}
	return dst
}

func cellRef(c workbook.CellData, rowNum int) string {
	if c.Ref != "" {
		return c.Ref
	}
	return workbook.ColumnName(c.Col) + strconv.Itoa(rowNum)
}

func writeXLSXSheet(ctx context.Context, dst io.Writer, wb *workbook.Workbook, s Selection, opts Options, report Tick, palette *xlsxStylePalette) error {
	out := bufio.NewWriterSize(dst, 256<<10)
	if _, err := io.WriteString(out, `<?xml version="1.0" encoding="UTF-8" standalone="yes"?><worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData>`); err != nil {
		return err
	}
	type activeArrayRange struct {
		startRow, startCol, endRow, endCol int
	}
	var activeArrays []activeArrayRange
	maxStyleCount := max(len(wb.Styles), len(wb.VisualStyles))
	rowBuf := make([]byte, 0, 4096)
	var rowNumScratch [24]byte
	err := forEachRowWithOptions(ctx, wb, s, exportReadOptions(opts), func(_ int, outRow int, row workbook.RowData) error {
		if row.PresentationNotice != "" {
			return fmt.Errorf("%s!%d：%s；可关闭原始格式后导出", s.Sheet.Name, row.Number, row.PresentationNotice)
		}
		if len(activeArrays) > 0 {
			kept := activeArrays[:0]
			for _, a := range activeArrays {
				if a.endRow >= row.Number {
					kept = append(kept, a)
				}
			}
			activeArrays = kept
		}
		if len(row.Cells) == 0 {
			return nil
		} // sparse rows in XLSX do not need explicit blanks
		rowNumBytes := strconv.AppendInt(rowNumScratch[:0], int64(outRow), 10)
		rowBuf = append(rowBuf[:0], `<row r="`...)
		rowBuf = append(rowBuf, rowNumBytes...)
		rowBuf = append(rowBuf, `">`...)
		for _, c := range row.Cells {
			col := c.Col
			if s.Compact {
				col -= s.FirstCol - 1
			}
			if col < 1 || col > formats.ExcelColumns {
				continue
			}
			styleID := c.Style
			derived := false
			if opts.Styles && c.Conditional != nil {
				var err error
				styleID, err = palette.styleID(c)
				if err != nil {
					return fmt.Errorf("%s!%s：%w；可关闭原始格式后导出", s.Sheet.Name, cellRef(c, row.Number), err)
				}
				derived = c.Conditional.Visual != nil
			}
			hasStyle := opts.Styles && styleID > 0 && (derived || styleID < maxStyleCount)
			value := c.Raw
			if opts.Mode == "display" {
				value = c.Display
				if opts.Styles && c.Conditional != nil && c.Conditional.Display != nil {
					value = *c.Conditional.Display
				}
			}
			if opts.Styles && c.RichText != nil {
				if err := validateRichSnapshot(c, value); err != nil {
					return fmt.Errorf("%s!%s：%w；可关闭原始格式后导出", s.Sheet.Name, cellRef(c, row.Number), err)
				}
				rowBuf = appendXLSXCellOpen(rowBuf, col, rowNumBytes, hasStyle, styleID)
				rowBuf = append(rowBuf, ` t="inlineStr"><is>`...)
				if _, err := out.Write(rowBuf); err != nil {
					return err
				}
				rowBuf = rowBuf[:0]
				font := workbook.RichFont{}
				if c.Conditional != nil {
					font = c.Conditional.Style.Font
				}
				if err := writeRichXLSX(out, value, c.RichText, font); err != nil {
					return err
				}
				rowBuf = append(rowBuf, `</is></c>`...)
				continue
			}
			if opts.Mode == "formula" && c.ArrayFormulaMember {
				covered := false
				if !s.Filtered && row.Number == outRow && col == c.Col {
					for _, a := range activeArrays {
						if row.Number >= a.startRow && row.Number <= a.endRow && c.Col >= a.startCol && c.Col <= a.endCol {
							covered = true
							break
						}
					}
				}
				if !covered {
					return fmt.Errorf("%s!%s 的数组范围超出导出区域，请改用缓存值导出", s.Sheet.Name, cellRef(c, row.Number))
				}
			}
			if opts.Mode == "formula" && c.HasFormula && !c.ArrayFormulaMember {
				if !strings.HasPrefix(c.Formula, "=") || strings.TrimSpace(strings.TrimPrefix(c.Formula, "=")) == "" {
					return fmt.Errorf("%s!%s 的公式原文无法可靠还原，请改用缓存值导出", s.Sheet.Name, cellRef(c, row.Number))
				}
				f := strings.TrimPrefix(c.Formula, "=")
				array := c.ArrayFormula
				if array != nil {
					if row.Number != outRow || col != c.Col || array.EndRow > s.LastRow || array.EndRow > formats.ExcelRows || array.EndCol > s.LastCol || s.Filtered {
						return fmt.Errorf("%s!%s 的数组范围超出导出区域，请改用缓存值导出", s.Sheet.Name, cellRef(c, row.Number))
					}
					activeArrays = append(activeArrays, activeArrayRange{
						startRow: row.Number,
						startCol: c.Col,
						endRow:   array.EndRow,
						endCol:   array.EndCol,
					})
				}
				kind := ""
				cache := c.Raw
				switch c.Type {
				case "e":
					kind = ` t="e"`
				case "b":
					kind = ` t="b"`
					cache = "0"
					if strings.EqualFold(c.Raw, "TRUE") || c.Raw == "1" {
						cache = "1"
					}
				case "str", "s", "inlineStr":
					kind = ` t="str"`
				}
				rowBuf = appendXLSXCellOpen(rowBuf, col, rowNumBytes, hasStyle, styleID)
				rowBuf = append(rowBuf, kind...)
				rowBuf = append(rowBuf, `><f`...)
				if array != nil {
					rowBuf = append(rowBuf, ` t="array" ref="`...)
					rowBuf = appendColumnName(rowBuf, col)
					rowBuf = append(rowBuf, rowNumBytes...)
					rowBuf = append(rowBuf, ':')
					rowBuf = appendColumnName(rowBuf, array.EndCol)
					rowBuf = strconv.AppendInt(rowBuf, int64(array.EndRow), 10)
					rowBuf = append(rowBuf, '"')
				}
				rowBuf = append(rowBuf, '>')
				rowBuf = appendXMLText(rowBuf, f)
				rowBuf = append(rowBuf, `</f>`...)
				if !c.CacheMissing {
					rowBuf = append(rowBuf, `<v>`...)
					rowBuf = appendXMLText(rowBuf, cache)
					rowBuf = append(rowBuf, `</v>`...)
				}
				rowBuf = append(rowBuf, `</c>`...)
				if len(rowBuf) >= 64<<10 {
					if _, err := out.Write(rowBuf); err != nil {
						return err
					}
					rowBuf = rowBuf[:0]
				}
				continue
			}
			if s.Index.SourceFormat == "ods" && c.HasFormula && c.CacheMissing && opts.Mode == "values" {
				return fmt.Errorf("%s!%s 缺少 ODS 公式缓存，无法导出数值。可用 JSONL 保留缺缓存状态", s.Sheet.Name, cellRef(c, row.Number))
			}
			if value == "" && !c.HasFormula && c.SourceType != "string" { // preserve intentionally styled blank cells
				if hasStyle {
					rowBuf = appendXLSXCellOpen(rowBuf, col, rowNumBytes, true, styleID)
					rowBuf = append(rowBuf, `/>`...)
					if len(rowBuf) >= 64<<10 {
						if _, err := out.Write(rowBuf); err != nil {
							return err
						}
						rowBuf = rowBuf[:0]
					}
				}
				continue
			}
			if opts.Mode != "display" {
				if c.Type == "d" {
					rowBuf = appendXLSXCellOpen(rowBuf, col, rowNumBytes, hasStyle, styleID)
					rowBuf = append(rowBuf, ` t="d"><v>`...)
					rowBuf = appendXMLText(rowBuf, value)
					rowBuf = append(rowBuf, `</v></c>`...)
					if len(rowBuf) >= 64<<10 {
						if _, err := out.Write(rowBuf); err != nil {
							return err
						}
						rowBuf = rowBuf[:0]
					}
					continue
				}
				if c.Type == "b" {
					v := byte('0')
					if strings.EqualFold(value, "TRUE") || value == "1" {
						v = '1'
					}
					rowBuf = appendXLSXCellOpen(rowBuf, col, rowNumBytes, hasStyle, styleID)
					rowBuf = append(rowBuf, ` t="b"><v>`...)
					rowBuf = append(rowBuf, v)
					rowBuf = append(rowBuf, `</v></c>`...)
					if len(rowBuf) >= 64<<10 {
						if _, err := out.Write(rowBuf); err != nil {
							return err
						}
						rowBuf = rowBuf[:0]
					}
					continue
				}
				if c.Type == "e" {
					rowBuf = appendXLSXCellOpen(rowBuf, col, rowNumBytes, hasStyle, styleID)
					rowBuf = append(rowBuf, ` t="e"><v>`...)
					rowBuf = appendXMLText(rowBuf, value)
					rowBuf = append(rowBuf, `</v></c>`...)
					if len(rowBuf) >= 64<<10 {
						if _, err := out.Write(rowBuf); err != nil {
							return err
						}
						rowBuf = rowBuf[:0]
					}
					continue
				}
				if (c.Type == "" || c.Type == "n") && isNumeric(value) {
					rowBuf = appendXLSXCellOpen(rowBuf, col, rowNumBytes, hasStyle, styleID)
					rowBuf = append(rowBuf, `><v>`...)
					rowBuf = appendXMLText(rowBuf, value)
					rowBuf = append(rowBuf, `</v></c>`...)
					if len(rowBuf) >= 64<<10 {
						if _, err := out.Write(rowBuf); err != nil {
							return err
						}
						rowBuf = rowBuf[:0]
					}
					continue
				}
			}
			rowBuf = appendXLSXCellOpen(rowBuf, col, rowNumBytes, hasStyle, styleID)
			rowBuf = append(rowBuf, ` t="inlineStr"><is><t xml:space="preserve">`...)
			rowBuf = appendXMLText(rowBuf, value)
			rowBuf = append(rowBuf, `</t></is></c>`...)
			if len(rowBuf) >= 64<<10 {
				if _, err := out.Write(rowBuf); err != nil {
					return err
				}
				rowBuf = rowBuf[:0]
			}
		}
		rowBuf = append(rowBuf, `</row>`...)
		_, err := out.Write(rowBuf)
		return err
	}, report)
	if err != nil {
		return err
	}
	if _, err := io.WriteString(out, `</sheetData>`); err != nil {
		return err
	}
	if opts.Styles && !s.Filtered {
		var refs []string
		layout, err := wb.SourceLayoutContext(ctx, s.Sheet, s.Index)
		if err != nil {
			return err
		}
		for _, m := range layout.Merges {
			if m.Row < s.FirstRow || m.EndRow > s.LastRow || m.Col < s.FirstCol || m.EndCol > s.LastCol {
				continue
			}
			r1, r2, c1, c2 := m.Row, m.EndRow, m.Col, m.EndCol
			if s.Compact {
				r1 -= s.FirstRow - 1
				r2 -= s.FirstRow - 1
				c1 -= s.FirstCol - 1
				c2 -= s.FirstCol - 1
			}
			refs = append(refs, workbook.ColumnName(c1)+strconv.Itoa(r1)+":"+workbook.ColumnName(c2)+strconv.Itoa(r2))
		}
		if len(refs) > 0 {
			if _, err := fmt.Fprintf(out, `<mergeCells count="%d">`, len(refs)); err != nil {
				return err
			}
			for _, ref := range refs {
				if _, err := fmt.Fprintf(out, `<mergeCell ref="%s"/>`, ref); err != nil {
					return err
				}
			}
			if _, err := io.WriteString(out, `</mergeCells>`); err != nil {
				return err
			}
		}
	}
	if _, err := io.WriteString(out, `</worksheet>`); err != nil {
		return err
	}
	return out.Flush()
}
