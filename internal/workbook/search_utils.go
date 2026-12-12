package workbook

import (
	"bytes"
	"strings"

	"excellens/internal/formats"
	"excellens/internal/searchtext"
	"excellens/internal/styles"
)

// stripFormulaStringLiterals removes double-quoted string constants before
// reference matching so text such as "A1" is not treated as a cell reference.
func stripFormulaStringLiterals(formula string) string {
	var out strings.Builder
	out.Grow(len(formula))
	inString := false
	for i := 0; i < len(formula); i++ {
		c := formula[i]
		if c == '"' {
			if inString && i+1 < len(formula) && formula[i+1] == '"' {
				out.WriteString("  ")
				i++
				continue
			}
			inString = !inString
			out.WriteByte(' ')
			continue
		}
		if inString {
			out.WriteByte(' ')
		} else {
			out.WriteByte(c)
		}
	}
	return out.String()
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func (m *searchMatcher) canMatchNumericFormat(table styles.Table) bool {
	return (m.query.ASCII() || table.NumericFormatCanMatchNonASCII()) &&
		table.NumericFormatCanMatchAnyASCII(m.query.Needle())
}

func matchesCell(q *searchtext.Query, c CellData) bool {
	return q.Contains(c.Raw) || (c.Display != c.Raw && q.Contains(c.Display))
}

func containsFold(value, lowerNeedle string) bool {
	if lowerNeedle == "" {
		return true
	}
	q := searchtext.CompileLower(lowerNeedle)
	return q.Contains(value)
}

// parseStrictCellRefColBytes validates a canonical A1-style OOXML cell
// reference (1-3 ASCII letters + positive row digits <= maxExternalRows,
// column <= formats.ExcelColumns) without heap allocations. Returns 0 for
// invalid or non-canonical refs (e.g. "A0", "Afoo", "A1foo", "$A$1") so
// callers fall back to strict XML / ParseCellRef validation.
func parseStrictCellRefColBytes(ref []byte) int {
	n := len(ref)
	if n < 2 {
		return 0
	}
	i := 0
	col := 0
	for i < n && i < 3 {
		c := ref[i]
		if c >= 'A' && c <= 'Z' {
			col = col*26 + int(c-'A'+1)
			i++
		} else if c >= 'a' && c <= 'z' {
			col = col*26 + int(c-'a'+1)
			i++
		} else {
			break
		}
	}
	if i == 0 || i == n || col > formats.ExcelColumns {
		return 0
	}
	row := 0
	for ; i < n; i++ {
		c := ref[i]
		if c < '0' || c > '9' {
			return 0
		}
		row = row*10 + int(c-'0')
		if row > maxExternalRows {
			return 0
		}
	}
	if row <= 0 {
		return 0
	}
	return col
}

// resolveRowStyle decodes <row s="N"> matching readRowFromFile (bounded by numStyles).
func resolveRowStyle(styleAttr []byte, numStyles int) int {
	if len(styleAttr) == 0 || numStyles <= 0 {
		return 0
	}
	if n, ok := parseNonNegativeIntBytes(styleAttr); ok {
		if n < numStyles {
			return n
		}
		return 0
	}
	if bytes.IndexByte(styleAttr, '&') >= 0 {
		if n, err := parseNonNegativeInt(xmlUnescape(styleAttr)); err == nil && n < numStyles {
			return n
		}
	}
	return 0
}

// resolveCellStyle decodes <c s="..."> matching readRowFromFile + xmlCell.UnmarshalXML:
// when s attribute is absent (styleRaw == nil), inherit rowStyle; when s="" is
// explicitly present (styleRaw != nil && len == 0), StyleDefined is true so style is 0.
func resolveCellStyle(styleRaw []byte, rowStyle int) int {
	if styleRaw == nil {
		return rowStyle
	}
	if len(styleRaw) == 0 {
		return 0
	}
	if n, ok := parseNonNegativeIntBytes(styleRaw); ok {
		return n
	}
	if bytes.IndexByte(styleRaw, '&') >= 0 {
		return parseBoundedAttrInt(xmlUnescape(styleRaw))
	}
	return parseBoundedAttrInt(string(styleRaw))
}
