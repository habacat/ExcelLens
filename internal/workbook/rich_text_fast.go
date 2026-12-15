package workbook

import (
	"bytes"
	"encoding/xml"
	"strings"

	"excellens/internal/styles"
)

// Value-only path for ordinary Excel-generated inline runs. It deliberately
// understands no font semantics: a flat rPr may contain only well-formed
// empty tags and simple XML attributes. Nested metadata, entities, namespaces,
// comments, CDATA or mixed text return false for the shared XML reference.
// The opt-in presentation reader always decodes the real font properties.
func fastSimpleRichContent(part []byte) (string, bool) {
	return scanFlatRichContent(part, nil)
}

// Only fully validated runs are observable. Rejecting a later run discards
// the partial result and lets the reference decoder handle the entire cell.
func scanFlatRichContent(part []byte, observe func(string, []byte) bool) (string, bool) {
	part = bytes.TrimSpace(part)
	var value strings.Builder
	found := false
	for len(part) > 0 {
		if !bytes.HasPrefix(part, []byte("<r>")) {
			return "", false
		}
		end := bytes.Index(part[len("<r>"):], []byte("</r>"))
		if end < 0 {
			return "", false
		}
		end += len("<r>")
		body := bytes.TrimSpace(part[len("<r>"):end])
		var properties []byte
		if bytes.HasPrefix(body, []byte("<rPr>")) {
			close := bytes.Index(body, []byte("</rPr>"))
			if close < 0 || !fastFlatRichProperties(body[len("<rPr>"):close]) {
				return "", false
			}
			properties = body[:close+len("</rPr>")]
			body = bytes.TrimSpace(body[len(properties):])
		}
		text, ok := fastSimpleTextBytes(body)
		if !ok {
			return "", false
		}
		start := value.Len()
		value.Write(text)
		if observe != nil && len(text) > 0 && !observe(value.String()[start:], properties) {
			return "", false
		}
		found = true
		part = bytes.TrimSpace(part[end+len("</r>"):])
	}
	return value.String(), found
}

func fastFlatRichProperties(part []byte) bool {
	for part = bytes.TrimSpace(part); len(part) > 0; part = bytes.TrimSpace(part) {
		end := fastTagEnd(part, 0)
		if end < 0 || !fastEmptyRichProperty(part[:end+1]) {
			return false
		}
		part = part[end+1:]
	}
	return true
}

func fastXMLNameByte(c byte, first bool) bool {
	return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c == '_' || !first && (c >= '0' && c <= '9' || c == '-' || c == '.')
}

func fastEmptyRichProperty(tag []byte) bool {
	if len(tag) < 4 || tag[0] != '<' || !bytes.HasSuffix(tag, []byte("/>")) || !fastXMLNameByte(tag[1], true) {
		return false
	}
	last, pos := len(tag)-2, 2
	for pos < last && fastXMLNameByte(tag[pos], false) {
		pos++
	}
	for pos < last {
		if !isXMLSpace(tag[pos]) {
			return false
		}
		for pos < last && isXMLSpace(tag[pos]) {
			pos++
		}
		if pos == last {
			return true
		}
		if !fastXMLNameByte(tag[pos], true) {
			return false
		}
		pos++
		for pos < last && fastXMLNameByte(tag[pos], false) {
			pos++
		}
		for pos < last && isXMLSpace(tag[pos]) {
			pos++
		}
		if pos == last || tag[pos] != '=' {
			return false
		}
		pos++
		for pos < last && isXMLSpace(tag[pos]) {
			pos++
		}
		if pos == last || tag[pos] != '\'' && tag[pos] != '"' {
			return false
		}
		quote := tag[pos]
		pos++
		start := pos
		for pos < last && tag[pos] != quote {
			pos++
		}
		if pos == last || !fastXMLTextBytes(tag[start:pos]) {
			return false
		}
		pos++
	}
	return true
}

// This dictionary lives for one read, so theme resolution never crosses
// workbooks. Its keys are owned copies of the complete properties XML.
type inlineFont struct {
	font     RichFont
	complete bool
}

func (w *Workbook) flatRichText(part []byte, budget *richReadBudget) (string, *RichText, bool) {
	var out richRunBuilder
	text, ok := scanFlatRichContent(part, func(text string, properties []byte) bool {
		if properties == nil {
			out.add(text, RichFont{}, true, true)
			return true
		}
		if len(properties) > 1024 {
			return false
		}
		entry, found := budget.fonts[string(properties)]
		if !found {
			if len(budget.fonts) >= 64 {
				return false
			}
			var source styles.RichFontXML
			if err := xml.Unmarshal(properties, &source); err != nil {
				return false
			}
			entry.font, entry.complete = w.resolveRichFont(&source)
			if budget.fonts == nil {
				budget.fonts = make(map[string]inlineFont)
			}
			budget.fonts[string(properties)] = entry
		}
		before := len(out.runs)
		out.add(text, entry.font, entry.complete, true)
		if len(out.runs) > before {
			// Exposed cells own their optional flags even when they share a font.
			f := &out.runs[before].Font
			if f.Bold != nil {
				f.Bold = new(*f.Bold)
			}
			if f.Italic != nil {
				f.Italic = new(*f.Italic)
			}
			if f.Strike != nil {
				f.Strike = new(*f.Strike)
			}
		}
		return true
	})
	if !ok {
		return "", nil, false
	}
	return text, out.finish(), true
}
