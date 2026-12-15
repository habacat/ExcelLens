package workbook

import (
	"encoding/xml"

	"excellens/internal/formats"
	"excellens/internal/styles"
)

// readRichTextStyled is opt-in. Ordinary values, indexes, scans and numeric
// interpretation keep using decodeRichText without allocating run metadata.
func (w *Workbook) readRichTextStyled(d *xml.Decoder, start xml.StartElement) (string, *RichText, error) {
	var out richRunBuilder
	text, hasRuns, err := decodeRichTextContent(d, start, func(text string, font *styles.RichFontXML, inRun bool) {
		resolved, complete := w.resolveRichFont(font)
		out.add(text, resolved, complete, inRun)
	})
	if err != nil {
		return "", nil, err
	}
	if !hasRuns {
		return text, nil, nil
	}
	return text, out.finish(), nil
}

// Both the XML decoder and the flat-run reader use the same UTF-16 offsets,
// inheritance rules, adjacent-run folding and truncation notice.
type richRunBuilder struct {
	runs      []RichTextRun
	notice    string
	truncated bool
	offset    int
}

func (b *richRunBuilder) add(text string, resolved RichFont, complete, inRun bool) {
	before := b.offset
	b.offset += styles.UTF16TextLength(text)
	if b.truncated || !inRun && len(b.runs) == 0 {
		return
	}
	if len(b.runs) == 0 && before > 0 {
		b.runs = append(b.runs, RichTextRun{End: before})
	}
	if !complete && b.notice == "" {
		b.notice = "部分富文本字体属性尚未还原，原文保留"
	}
	if len(b.runs) > 0 && styles.SameRichFont(b.runs[len(b.runs)-1].Font, resolved) {
		b.runs[len(b.runs)-1].End = b.offset
		return
	}
	if len(b.runs) >= formats.MaxCellRichRuns {
		b.truncated = true
		b.notice = "富文本样式片段超过显示容量，剩余原文保留"
		return
	}
	b.runs = append(b.runs, RichTextRun{End: b.offset, Font: resolved})
}

func (b *richRunBuilder) finish() *RichText {
	if b.notice == "" && (len(b.runs) == 0 || len(b.runs) == 1 && styles.SameRichFont(b.runs[0].Font, RichFont{})) {
		return nil
	}
	return &RichText{Runs: b.runs, Notice: b.notice}
}
