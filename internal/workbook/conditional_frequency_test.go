package workbook

import (
	"context"
	"strings"
	"testing"
)

func TestConditionalFrequencyUsesSourceUnionOutsideViewport(t *testing.T) {
	isolateTestStorage(t)
	const sheet = `<worksheet><sheetData>
		<row r="1"><c r="A1" t="inlineStr"><is><t>001</t></is></c><c r="B1"><v>2</v></c><c r="C1"><v>2</v></c></row>
		<row r="3"><c r="D3"><f>2-1</f><v>1</v></c><c r="E3" t="inlineStr"><is><t>XY</t></is></c></row>
		<row r="4"><c r="D4" t="inlineStr"><is><t>xy</t></is></c></row>
		</sheetData><conditionalFormatting sqref="A1:B2 B1 D3:E4">
			<cfRule type="duplicateValues" priority="1" dxfId="1" stopIfTrue="1"/>
			<cfRule type="uniqueValues" priority="2" dxfId="0"/>
		</conditionalFormatting></worksheet>`
	w, err := OpenWorkbook(sourceMetadataWorkbook(t, sheet, conditionalStylesFixture))
	if err != nil {
		t.Fatal(err)
	}
	idx, err := w.BuildIndex(w.Sheets[0], nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, columns := range [][]int{nil, {1, 2}} {
		rows, err := w.ReadRowsByNumbersWithOptionsContext(context.Background(), idx, []int{2, 1}, 1, 3,
			RowReadOptions{ConditionalFormats: true, Columns: columns})
		if err != nil || len(rows) != 2 || len(rows[0].Cells) != 0 || len(rows[1].Cells) < 2 {
			t.Fatal("blank or reordered rows changed", rows, err)
		}
		a, b := rows[1].Cells[0], rows[1].Cells[1]
		if a.Ref != "A1" || a.Raw != "001" || a.Type != "inlineStr" || a.Conditional == nil ||
			a.Conditional.Notice != "" || a.Conditional.Visual == nil || a.Conditional.Visual.Background != "#FFFF00" {
			t.Fatal("offscreen formula result or source text lost", a)
		}
		if b.Conditional == nil || b.Conditional.Notice != "" || b.Conditional.Matched != 1 || b.Conditional.Style.Font.Color != "#FF0033" {
			t.Fatal("overlap or out-of-range cell counted twice", b)
		}
		if columns == nil && (len(rows[1].Cells) != 3 || rows[1].Cells[2].Conditional != nil) {
			t.Fatal("unrelated cell received a rule", rows[1])
		}
	}
}

func TestConditionalFrequencyCannotBypassMissingResultsOrExtraPredicates(t *testing.T) {
	_, _, index := conditionalFixture(t, `<conditionalFormatting sqref="A1:A2">
		<cfRule type="duplicateValues" priority="1" dxfId="0"/>
		<cfRule type="expression" priority="2" dxfId="1"><formula>TRUE()</formula></cfRule>
	</conditionalFormatting><conditionalFormatting sqref="B1">
		<cfRule type="uniqueValues" priority="3" dxfId="0"><formula>FALSE()</formula></cfRule>
	</conditionalFormatting>`)
	v := evaluateConditional(t, index, 1, 1, CellData{Raw: "1"}, func(int, int) (CellData, bool, error) {
		return CellData{CacheMissing: true}, true, nil
	})
	if v == nil || !strings.Contains(v.Notice, "计算结果") || v.Matched != 0 || !v.Style.Empty() {
		t.Fatal("missing result allowed a lower-priority fill", v)
	}
	if v := evaluateConditional(t, index, 1, 2, CellData{Raw: "1"}, nil); v == nil || v.Notice == "" || v.Matched != 0 {
		t.Fatal("ignored an extra predicate", v)
	}
}
