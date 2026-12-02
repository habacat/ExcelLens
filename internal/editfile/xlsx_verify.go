package editfile

import (
	"archive/zip"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"excellens/internal/editdoc"
	"excellens/internal/formats"
	"excellens/internal/workbook"
)

// Combine cache removals and sparse edits for this sheet only. A replacement
// cell already has no cache, so its original XML must never be patched twice.
func (p *xlsxPackage) formulaCachePatches(ctx context.Context, shape XLSXSheet, edits map[editdoc.Address]editdoc.Value, dirty bool, groups map[int]bool, changes []xmlPatch) ([]xmlPatch, error) {
	structure := worksheetStructure{}
	materializedBytes := 0
	if dirty {
		structure.visitArrayResult = func(row, col int, c sheetCell) error {
			var blank strings.Builder
			cellXML(&blank, editdoc.Address{Sheet: shape.Name, Row: row, Col: col}, c.style, editdoc.Value{Kind: "blank"})
			changes = append(changes, xmlPatch{c.from, c.to, blank.String()})
			return nil
		}
	}
	actual, err := p.scanSheetPart(ctx, shape, nil, nil, func(row, col int, cell sheetCell) error {
		if edit := edits[editdoc.Address{Sheet: shape.Name, Row: row, Col: col}]; edit.Kind != "" || !dirty && cell.cache != nil {
			return nil
		}
		if cell.formula.kind == "shared" && groups[cell.formula.group] {
			group := structure.groups[cell.formula.group]
			raw, err := group.formula.Shift(row-group.area.firstRow, col-group.area.firstCol)
			if err != nil {
				return err
			}
			var body strings.Builder
			body.WriteString(`<f xmlns="` + mainNS + `">`)
			_ = xml.EscapeText(&body, []byte(raw[1:]))
			body.WriteString("</f>")
			materializedBytes += body.Len()
			if materializedBytes > formats.EditXLSXPartBytes {
				return fmt.Errorf("%w：展开共享公式超出工作表容量", ErrXLSX)
			}
			changes = append(changes, xmlPatch{cell.formulaFrom, cell.formulaTo, body.String()})
		}
		ps, err := clearFormulaResult(nil, cell)
		changes = append(changes, ps...)
		return err
	}, &structure, 0)
	if err == nil && !sameSheetShape(actual, shape, p.layout.ArraysReady) {
		err = ErrBinding
	}
	return changes, err
}

func clearFormulaResult(data []byte, cell sheetCell) ([]xmlPatch, error) {
	var patches []xmlPatch
	if cell.kind != "" {
		tag := cell.openTag
		if len(tag) == 0 && data != nil {
			tag = data[cell.from:cell.tagEnd]
		}
		var err error
		patches, err = removeXMLAttributesTag(tag, cell.from, "t", "vm")
		if err != nil {
			return nil, err
		}
	}
	if cell.cacheTo > cell.cacheFrom {
		patches = append(patches, xmlPatch{from: cell.cacheFrom, to: cell.cacheTo})
	}
	return patches, nil
}

func VerifyXLSX(ctx context.Context, file *os.File, result XLSXResult) error {
	st, err := file.Stat()
	if err != nil {
		return err
	}
	p, err := openXLSXPackage(file, st.Size())
	if err == nil {
		if result.Layout.Native {
			p.layout.Native, p.layout.Structured = true, true
		}
		err = p.inspect(ctx)
	}
	if err != nil {
		return err
	}
	if len(p.zip.File) != len(result.Parts) || len(p.layout.Sheets) != len(result.Layout.Sheets) {
		return ErrXLSX
	}
	if result.Layout.Native || p.layout.Native {
		if err := result.Verify(ctx, p.zip); err != nil {
			return err
		}
		if !equalTables(p.layout.Tables, result.Layout.Tables) {
			return fmt.Errorf("%w：表格列定义在生成后不一致", ErrBinding)
		}
		return p.verifyOffice(ctx, result)
	}
	if !equalTables(p.layout.Tables, result.Layout.Tables) {
		return fmt.Errorf("%w：表格列定义在生成后不一致", ErrBinding)
	}
	if p.layout.Structured && !result.Layout.Structured {
		return ErrBinding
	}
	if !result.Layout.Valid() {
		return ErrBinding
	}
	if result.Layout.Structured {
		p.layout.Structured = true
		p.layout.GridEditing = result.Layout.GridEditing
	}
	if result.FormulasPending > 0 && !p.fullRecalc || result.removedCalcChain && p.files[calcChainPart] != nil {
		return fmt.Errorf("%w：副本重算属性或计算链不正确", ErrXLSX)
	}
	sheetByPart := make(map[string]int, len(result.Layout.Sheets))
	for i, shape := range result.Layout.Sheets {
		checked := p.layout.Sheets[i]
		if checked.Name != shape.Name || checked.Part != shape.Part {
			return ErrXLSX
		}
		sheetByPart[shape.Part] = i
	}
	bySheet := map[string][]editdoc.Address{}
	requested := make([]editdoc.Address, 0, len(result.cells))
	for a := range result.cells {
		requested = append(requested, a)
	}
	bound := Layout{XLSX: &result.Layout}
	refs, err := bound.referenceRules(result.Layout.Rules)
	if err != nil {
		return err
	}
	requested, err = appendReferences(requested, refs)
	if err != nil {
		return err
	}
	for _, a := range requested {
		bySheet[a.Sheet] = append(bySheet[a.Sheet], a)
	}
	expectedRules := map[string][]editdoc.Rule{}
	for _, rule := range result.Layout.Rules {
		expectedRules[rule.Start.Sheet] = append(expectedRules[rule.Start.Sheet], rule)
	}
	readValues := map[editdoc.Address]editdoc.Value{}

	verifySheetStream := func(shape XLSXSheet, stream io.Reader, expectedSize int64) error {
		targets, err := newSheetTargets(shape, bySheet[shape.Name])
		if err != nil {
			return err
		}
		var ruleScan xlsxRuleScan
		structure := worksheetStructure{}
		if result.Layout.Structured {
			structure.dependencies = map[string]bool{}
		}
		actual, err := p.scanSheetReader(ctx, stream, formats.EditXLSXPartBytes, expectedSize, shape, targets, &ruleScan, nil, &structure, 0)
		if err != nil {
			return err
		}
		if result.Layout.Structured {
			if reason := p.locks[shape.Name]; reason != "" && actual.ReadOnly != reason {
				return ErrBinding
			}
		}
		if !sameSheetShape(actual, shape, result.Layout.ArraysReady) {
			return ErrBinding
		}
		wantRules := expectedRules[shape.Name]
		if len(ruleScan.nodes) != len(wantRules) {
			return fmt.Errorf("%w：数据规则重读不匹配", ErrXLSX)
		}
		for index, node := range ruleScan.nodes {
			if wantRules[index] != node.rule {
				return fmt.Errorf("%w：数据规则重读不匹配", ErrXLSX)
			}
		}
		for _, row := range targets.rows {
			for _, c := range row.cells {
				if expected, changed := result.cells[c.address]; changed && (savedCell{c.original.value, c.original.style}) != expected {
					return fmt.Errorf("XLSX 单元格重读不匹配：%s!%s%s", shape.Name, workbook.ColumnName(c.address.Col), strconv.Itoa(c.address.Row))
				}
				if len(refs) != 0 {
					readValues[c.address] = c.original.value
				}
			}
		}
		return nil
	}

	// Single-pass ZIP CRC32 + SHA-256 + fused worksheet verification on all changed sheets.
	if err := result.VerifyWith(ctx, p.zip, func(part *zip.File, stream io.Reader) error {
		idx, isSheet := sheetByPart[part.Name]
		if !isSheet {
			return nil
		}
		if part.UncompressedSize64 > formats.EditXLSXPartBytes {
			return fmt.Errorf("%w：%s 超过单个内存部件的大小上限", ErrXLSX, part.Name)
		}
		return verifySheetStream(result.Layout.Sheets[idx], stream, int64(part.UncompressedSize64))
	}); err != nil {
		return err
	}

	// Untouched formula-free worksheets are already proven bit-for-bit identical
	// to the preflighted source by VerifyWith when the layout was produced by
	// InspectXLSX/UpgradeGridLayout (ArraysReady). Unsealed direct-caller plain
	// workbooks and untouched formula sheets keep full XML verification.
	for _, shape := range result.Layout.Sheets {
		if result.Changed[shape.Part] {
			continue
		}
		if result.Layout.ArraysReady && shape.Formulas == 0 && len(bySheet[shape.Name]) == 0 {
			continue
		}
		f := p.files[shape.Part]
		if f == nil {
			return ErrXLSX
		}
		if f.UncompressedSize64 > formats.EditXLSXPartBytes {
			return fmt.Errorf("%w：%s 超过单个内存部件的大小上限", ErrXLSX, shape.Part)
		}
		r, err := f.Open()
		if err != nil {
			return err
		}
		err = verifySheetStream(shape, r, int64(f.UncompressedSize64))
		_ = r.Close()
		if err != nil {
			return err
		}
	}

	for _, ref := range refs {
		if _, err := ref.referencedChoices(func(a editdoc.Address) editdoc.Value { return readValues[a] }); err != nil {
			return fmt.Errorf("XLSX 列表来源重读失败：%w", err)
		}
	}
	return nil
}
