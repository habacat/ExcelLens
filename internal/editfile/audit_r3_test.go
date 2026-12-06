package editfile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"excellens/internal/editdoc"
	"excellens/internal/workbook"
)

func TestAuditR3InsertBeyondDimensionAndTableShrinkClipsSortState(t *testing.T) {
	isolateEditFileStorage(t)

	// 1. Inserting rows right after declared <dimension ref="A1:B2"/> copies row 2 style to row 3
	// and expands <dimension> to A1:B3 so InspectXLSX passes without range mismatch.
	path := writeEditBook(t, func(parts map[string]string) {
		parts["xl/worksheets/sheet1.xml"] = `<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><dimension ref="A1:B2"/><sheetData><row r="1"><c r="A1"><v>1</v></c><c r="B1"><v>2</v></c></row><row r="2" s="1" customFormat="1"><c r="A2" s="1"><v>3</v></c><c r="B2" s="1"><v>4</v></c></row></sheetData></worksheet>`
	})
	src, err := workbook.OpenEditSource(path)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	wb, err := workbook.OpenWorkbook(path)
	if err != nil {
		t.Fatal(err)
	}
	layout, proof, err := Inspect(t.Context(), wb, "xlsx")
	if err != nil {
		t.Fatal(err)
	}
	_ = layout
	_ = proof

	dir := t.TempDir()
	insertedPath := filepath.Join(dir, "inserted.xlsx")
	outF, err := os.Create(insertedPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = RewriteStructure(t.Context(), outF, src, editdoc.Structure{
		Kind:  "insertRows",
		Sheet: "数据",
		At:    3,
		Count: 2,
	})
	_ = outF.Close()
	if err != nil {
		t.Fatalf("insertRows at bottom failed: %v", err)
	}
	reopenedWB, err := workbook.OpenWorkbook(insertedPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := Inspect(t.Context(), reopenedWB, "xlsx"); err != nil {
		t.Fatalf("Inspect after bottom row insert failed (dimension not expanded): %v", err)
	}

	// 2. Shrinking a table that has <sortState ref="A2:B4"><sortCondition ref="B2:B4"/></sortState>
	// by dropping column B removes the out-of-bounds <sortState>.
	tblPath := writeEditBook(t, func(parts map[string]string) {
		addTableFixture(parts)
		xml := parts["xl/tables/table1.xml"]
		// Remove calculated formula from Cost so column B can be dropped cleanly, and add sortState on B2:B4.
		xml = strings.Replace(xml, `<calculatedColumnFormula>Sales[[#This Row],[Qty]]*2</calculatedColumnFormula>`, "", 1)
		parts["xl/tables/table1.xml"] = strings.Replace(xml, "<tableColumns", `<autoFilter ref="A1:B4"/><sortState ref="A2:B4"><sortCondition ref="B2:B4"/></sortState><tableColumns`, 1)
	})
	tblSrc, err := workbook.OpenEditSource(tblPath)
	if err != nil {
		t.Fatal(err)
	}
	defer tblSrc.Close()
	tp, err := openStructurePackage(t.Context(), tblSrc)
	if err != nil {
		t.Fatal(err)
	}
	shrunkPath := filepath.Join(dir, "shrunk.xlsx")
	sOut, err := os.Create(shrunkPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = tp.resizeTable(t.Context(), sOut, tblSrc, editdoc.Structure{
		Kind:  "resizeTable",
		Name:  "Sales",
		Sheet: "数据",
		Range: "A1:A5",
	}, nil)
	_ = sOut.Close()
	if err != nil {
		t.Fatalf("resizeTable A1:A5 failed: %v", err)
	}
	sFile, err := workbook.OpenEditSource(shrunkPath)
	if err != nil {
		t.Fatal(err)
	}
	defer sFile.Close()
	afterPkg, err := openStructurePackage(t.Context(), sFile)
	if err != nil {
		t.Fatal(err)
	}
	defBytes, err := afterPkg.readPart(t.Context(), afterPkg.layout.Tables[0].Part)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(defBytes), "B2:B4") || strings.Contains(string(defBytes), "sortState") {
		t.Fatalf("shrunk table retained out-of-bounds sortState: %s", string(defBytes))
	}
}
