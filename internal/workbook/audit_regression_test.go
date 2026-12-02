package workbook

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestDetectSafeImageTypeBlocksActiveSVGAndAllowsStaticSVG(t *testing.T) {
	safe := `<svg xmlns="http://www.w3.org/2000/svg" width="16" height="16"><rect width="16" height="16" fill="#112233"/></svg>`
	if got := detectSafeImageType([]byte(safe)); got != "image/svg+xml" {
		t.Fatalf("valid static SVG rejected: %q", got)
	}
	blocked := []struct {
		name string
		svg  string
	}{
		{"style", `<svg xmlns="http://www.w3.org/2000/svg"><style>rect{fill:url(http://evil/x)}</style><rect/></svg>`},
		{"xml-stylesheet", `<?xml version="1.0"?><?xml-stylesheet type="text/xsl" href="http://evil/x.xsl"?><svg xmlns="http://www.w3.org/2000/svg"><rect/></svg>`},
		{"foreignObject", `<svg xmlns="http://www.w3.org/2000/svg"><foreignObject><div>x</div></foreignObject></svg>`},
		{"animate", `<svg xmlns="http://www.w3.org/2000/svg"><rect><animate attributeName="x" from="0" to="1"/></rect></svg>`},
		{"use", `<svg xmlns="http://www.w3.org/2000/svg"><use href="#a"/></svg>`},
	}
	for _, tc := range blocked {
		if got := detectSafeImageType([]byte(tc.svg)); got != "" {
			t.Errorf("unsafe SVG %s accepted as %q", tc.name, got)
		}
	}
}

func TestFastRowReaderFallsBackOnXMLCommentsAndPI(t *testing.T) {
	rowXML := `<row r="1"><!-- <c r="A1" t="inlineStr"><is><t>SPOOF</t></is></c> --><c r="A1" t="inlineStr"><is><t>REAL</t></is></c><?app pi?></row>`
	path := filepath.Join(t.TempDir(), "sheet.xml")
	if err := os.WriteFile(path, []byte(rowXML), 0600); err != nil {
		t.Fatal(err)
	}
	idx := &SheetIndex{
		XMLPath:  path,
		XMLSize:  int64(len(rowXML)),
		MaxRow:   1,
		MaxCol:   1,
		RowIndex: NewRowIndex([]RowOffset{{Number: 1, Start: 0, End: int64(len(rowXML))}}),
	}
	wb := &Workbook{Format: "xlsx"}
	got, err := wb.ReadRowAll(idx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Cells) != 1 || got.Cells[0].Raw != "REAL" {
		t.Fatalf("XML comment corrupted fast row parse: %+v", got.Cells)
	}
}

func TestCSVRecordLimitSeparatesBlankLinesFromQuotedNewlines(t *testing.T) {
	w := Workbook{Format: "csv", source: &externalSource{delimiter: ','}}
	var got []string
	track := func(fields []string) error { got = append(got, fields[0]); return nil }
	input := strings.Repeat("\r\n", 5000) + "\"a\n\nb\"\r\nend\n"
	if err := w.streamDelimitedRecords(strings.NewReader(input), 8, track); err != nil || !slices.Equal(got, []string{"a\n\nb", "end"}) {
		t.Fatal(got, err)
	}
	if err := w.streamDelimitedRecords(strings.NewReader("\"a\n\n\n\n\nb\"\n"), 8, track); err == nil {
		t.Fatal("oversized multiline record accepted")
	}
}
