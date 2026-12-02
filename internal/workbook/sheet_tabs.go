package workbook

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"io"
	"strconv"

	"excellens/internal/styles"
)

// readSheetTabColor reads only the XML prefix of one worksheet, stopping at
// sheetData. Worksheet tab colors are optional presentation metadata: malformed
// color attributes do not block opening the workbook or change cell values.
func (w *Workbook) readSheetTabColor(f *zip.File) string {
	r, err := f.Open()
	if err != nil {
		return ""
	}
	defer r.Close()
	var prefixBuf [4096]byte
	n, readErr := io.ReadFull(r, prefixBuf[:])
	if readErr != nil && readErr != io.EOF && readErr != io.ErrUnexpectedEOF {
		return ""
	}
	reachedEOF := readErr == io.EOF || readErr == io.ErrUnexpectedEOF
	prefix := prefixBuf[:n]
	if color, found, decided := fastScanSheetTabColor(prefix, reachedEOF); decided {
		if !found {
			return ""
		}
		return w.resolveColor(&color, nil)
	}
	return w.readSheetTabColorStrict(io.MultiReader(bytes.NewReader(prefix), r))
}

func fastScanSheetTabColor(prefix []byte, reachedEOF bool) (styles.ColorXML, bool, bool) {
	pos := 0
	depth := 0
	sheetPrDepth := 0
	for pos < len(prefix) {
		rel := bytes.IndexByte(prefix[pos:], '<')
		if rel < 0 {
			break
		}
		pos += rel
		if pos+1 >= len(prefix) {
			return styles.ColorXML{}, false, false
		}
		next := prefix[pos+1]
		if next == '?' {
			k := bytes.Index(prefix[pos+2:], xmlPIEnd)
			if k < 0 {
				return styles.ColorXML{}, false, false
			}
			pos = pos + 2 + k + len(xmlPIEnd)
			continue
		}
		if next == '!' {
			return styles.ColorXML{}, false, false
		}
		end := fastTagEnd(prefix, pos)
		if end < 0 {
			return styles.ColorXML{}, false, false
		}
		tag := prefix[pos : end+1]
		pos = end + 1

		closing := next == '/'
		i := 1
		if closing {
			i = 2
		}
		for i < len(tag) && isXMLSpace(tag[i]) {
			i++
		}
		nameStart := i
		for i < len(tag) && !isXMLSpace(tag[i]) && tag[i] != '/' && tag[i] != '>' {
			if tag[i] == ':' {
				return styles.ColorXML{}, false, false
			}
			i++
		}
		name := tag[nameStart:i]
		if len(name) == 0 {
			return styles.ColorXML{}, false, false
		}
		if closing {
			if sheetPrDepth > 0 && depth == sheetPrDepth {
				return styles.ColorXML{}, false, true
			}
			if depth > 0 {
				depth--
			}
			continue
		}
		selfClosing := isSelfClosingTag(tag)
		depth++
		elemDepth := depth
		if selfClosing {
			depth--
		}
		if elemDepth == 2 {
			switch string(name) {
			case "sheetPr":
				if selfClosing {
					return styles.ColorXML{}, false, true
				}
				sheetPrDepth = elemDepth
			case "dimension", "sheetViews", "sheetData":
				return styles.ColorXML{}, false, true
			}
			continue
		}
		if sheetPrDepth > 0 && elemDepth == sheetPrDepth+1 && string(name) == "tabColor" {
			color, ok := parseFastTabColorTag(tag)
			if !ok {
				return styles.ColorXML{}, false, false
			}
			return color, true, true
		}
	}
	if reachedEOF {
		return styles.ColorXML{}, false, true
	}
	return styles.ColorXML{}, false, false
}

func parseFastTabColorTag(tag []byte) (styles.ColorXML, bool) {
	var c styles.ColorXML
	i := 1
	for i < len(tag) && !isXMLSpace(tag[i]) && tag[i] != '>' && tag[i] != '/' {
		i++
	}
	for i < len(tag) {
		for i < len(tag) && (isXMLSpace(tag[i]) || tag[i] == '/') {
			i++
		}
		if i >= len(tag) || tag[i] == '>' || tag[i] == '?' {
			break
		}
		nameStart := i
		for i < len(tag) && !isXMLSpace(tag[i]) && tag[i] != '=' && tag[i] != '/' && tag[i] != '>' {
			if tag[i] == ':' {
				return styles.ColorXML{}, false
			}
			i++
		}
		name := tag[nameStart:i]
		for i < len(tag) && isXMLSpace(tag[i]) {
			i++
		}
		if i >= len(tag) || tag[i] != '=' {
			continue
		}
		i++
		for i < len(tag) && isXMLSpace(tag[i]) {
			i++
		}
		if i >= len(tag) {
			break
		}
		quote := tag[i]
		if quote != '\'' && quote != '"' {
			return styles.ColorXML{}, false
		}
		i++
		valueStart := i
		for i < len(tag) && tag[i] != quote {
			if tag[i] == '&' {
				return styles.ColorXML{}, false
			}
			i++
		}
		if i >= len(tag) {
			return styles.ColorXML{}, false
		}
		value := tag[valueStart:i]
		i++
		switch string(name) {
		case "rgb":
			c.RGB = string(value)
		case "theme":
			if n, ok := parseNonNegativeIntBytes(value); ok {
				c.Theme = &n
			}
		case "indexed":
			if n, ok := parseNonNegativeIntBytes(value); ok {
				c.Indexed = &n
			}
		case "tint":
			c.Tint = parseColorTint(string(value))
		}
	}
	return c, true
}

func (w *Workbook) readSheetTabColorStrict(r io.Reader) string {
	d := xml.NewDecoder(io.LimitReader(r, 2<<20))
	sheetPrDepth, depth := 0, 0
	for {
		tok, err := d.Token()
		if err != nil {
			return ""
		}
		switch t := tok.(type) {
		case xml.StartElement:
			depth++
			if t.Name.Local == "sheetData" {
				return ""
			}
			if t.Name.Local == "sheetPr" {
				sheetPrDepth = depth
			}
			if t.Name.Local != "tabColor" || sheetPrDepth == 0 || depth != sheetPrDepth+1 {
				continue
			}
			var c styles.ColorXML
			for _, a := range t.Attr {
				switch a.Name.Local {
				case "rgb":
					c.RGB = a.Value
				case "theme":
					if n, e := parseUnsignedColorAttr(a.Value); e {
						c.Theme = &n
					}
				case "indexed":
					if n, e := parseUnsignedColorAttr(a.Value); e {
						c.Indexed = &n
					}
				case "tint":
					c.Tint = parseColorTint(a.Value)
				}
			}
			return w.resolveColor(&c, nil)
		case xml.EndElement:
			if depth == sheetPrDepth {
				sheetPrDepth = 0
			}
			if depth > 0 {
				depth--
			}
		}
	}
}

func parseUnsignedColorAttr(v string) (int, bool) {
	n, err := strconv.Atoi(v)
	return n, err == nil && n >= 0
}
func parseColorTint(v string) float64 {
	n, err := strconv.ParseFloat(v, 64)
	if err != nil || n < -1 || n > 1 {
		return 0
	}
	return n
}
