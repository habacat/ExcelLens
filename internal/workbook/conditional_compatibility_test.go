package workbook

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"excellens/internal/conditional"
	"excellens/internal/excelformula"
)

func TestConditionalNativeStatisticsColdReadyAndReopened(t *testing.T) {
	isolateTestStorage(t)
	n := 5000
	if os.Getenv("EXCELLENS_NATIVE_CF_LARGE") == "1" {
		n = 100000
	}
	var sheet strings.Builder
	sheet.WriteString(`<worksheet><sheetData>`)
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&sheet, `<row r="%[1]d"><c r="A%[1]d"><v>%[1]d</v></c><c r="B%[1]d"><v>%[2]d</v></c><c r="C%[1]d"><v>%[1]d</v></c>`, i, i%7)
		if i == n {
			fmt.Fprintf(&sheet, `<c r="D%d"><f>missing()</f></c>`, i)
		}
		if i == 1 {
			sheet.WriteString(`<c r="D1"><v>1</v></c>`)
		}
		sheet.WriteString(`</row>`)
	}
	sheet.WriteString(`</sheetData>
	<conditionalFormatting sqref="A:A">
	  <cfRule type="top10" rank="2" priority="1" dxfId="0"/>
	  <cfRule type="colorScale" priority="2"><colorScale><cfvo type="min"/><cfvo type="percentile" val="50"/><cfvo type="max"/><color rgb="FFFF0000"/><color rgb="FFFFFF00"/><color rgb="FF00FF00"/></colorScale></cfRule>
	</conditionalFormatting>
	<conditionalFormatting sqref="B:B"><cfRule type="duplicateValues" priority="3" dxfId="1"/></conditionalFormatting>
	<conditionalFormatting sqref="C:C"><cfRule type="aboveAverage" priority="4" dxfId="1"/><cfRule type="dataBar" priority="5"><dataBar minLength="0" maxLength="100"><cfvo type="min"/><cfvo type="max"/><color rgb="FF123456"/></dataBar></cfRule></conditionalFormatting>
	<conditionalFormatting sqref="D:D"><cfRule type="top10" rank="1" priority="6" dxfId="0"/></conditionalFormatting>
	</worksheet>`)
	file := sourceMetadataWorkbook(t, sheet.String(), conditionalStylesFixture)
	ctx := context.Background()
	for pass := 0; pass < 2; pass++ {
		w, err := OpenWorkbook(file)
		if err != nil {
			t.Fatal(err)
		}
		meta := w.Sheets[0]
		idx, err := w.BuildIndex(meta, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		read := func(status string) map[string]CellData {
			rows, err := w.ReadRowsByNumbersWithOptionsContext(ctx, idx, []int{n, n - 2, 1}, 1, 4, RowReadOptions{ConditionalFormats: true, ConditionalStatsReadOnly: true, ConditionalStatsStatus: status})
			if err != nil {
				t.Fatal(err)
			}
			return xlsbTestCells(rows)
		}
		if pass == 0 {
			if v := read("")["A1"].Conditional; v == nil || !v.Pending || v.Matched != 0 {
				t.Fatal("cold read must schedule without coloring", v)
			}
			if v := read("cancelled")["C1"].Conditional; v == nil || v.Pending || !strings.Contains(v.Notice, "取消") {
				t.Fatal("cancelled read", v)
			}
			cancelled, cancel := context.WithCancel(ctx)
			cancel()
			if err := w.PrepareConditionalStatistics(cancelled, meta, idx, nil); !errors.Is(err, context.Canceled) {
				t.Fatal("unexpected cancellation", err)
			}
			if err := w.PrepareConditionalStatistics(ctx, meta, idx, nil); err != nil {
				t.Fatal(err)
			}
		}
		state, err := w.ConditionalStatisticsState(ctx, meta, idx)
		if err != nil || state.State != ConditionalStatsReady || state.Plans != 4 {
			t.Fatal(state, err)
		}
		cells := read("")
		for _, ref := range []string{"A1", "B1", "C1", fmt.Sprintf("A%d", n), fmt.Sprintf("C%d", n), fmt.Sprintf("A%d", n-2)} {
			v := cells[ref].Conditional
			if v == nil || v.Pending || v.Notice != "" {
				t.Fatalf("%s %+v", ref, v)
			}
		}
		first, last := cells["A1"].Conditional, cells[fmt.Sprintf("A%d", n)].Conditional
		if first.Visual.Background != "#FF0000" || last.Visual.Background != "#00FF00" || last.Matched != 2 || cells[fmt.Sprintf("A%d", n-2)].Conditional.Matched != 1 {
			t.Fatal(first, last)
		}
		if cells["B1"].Conditional.Visual.Background != "#FFFF00" || cells["C1"].Conditional.Bar.End != 0 || cells[fmt.Sprintf("C%d", n)].Conditional.Bar.End != 1 || cells[fmt.Sprintf("C%d", n)].Conditional.Matched != 2 {
			t.Fatal("unexpected frequency, mean or bar")
		}
		if v := cells["D1"].Conditional; v == nil || !strings.Contains(v.Notice, "没有保存") || v.Matched != 0 {
			t.Fatal("missing formula result was counted as zero", v)
		}
		t.Logf("%d rows, pass %d, %d ready plans", n, pass, state.Plans)
	}
}

func TestConditionalTimeAndTextRulesUseOriginalTypes(t *testing.T) {
	_, _, index := conditionalFixture(t, `<conditionalFormatting sqref="A1"><cfRule type="timePeriod" timePeriod="last7Days" priority="1" dxfId="1"/></conditionalFormatting>
	<conditionalFormatting sqref="B1"><cfRule type="timePeriod" timePeriod="today" priority="2" dxfId="1"><formula>FLOOR(B1,1)=TODAY()</formula></cfRule></conditionalFormatting>
	<conditionalFormatting sqref="C1"><cfRule type="containsText" text="2?" priority="3" dxfId="1"><formula>NOT(ISERROR(SEARCH("2?",C1)))</formula></cfRule></conditionalFormatting>
	<conditionalFormatting sqref="D1"><cfRule type="beginsWith" text="TR" priority="4" dxfId="1"/></conditionalFormatting>
	<conditionalFormatting sqref="E1"><cfRule type="notContainsBlanks" priority="5" dxfId="1"/></conditionalFormatting>`)
	for _, epoch := range []bool{false, true} {
		index.date1904 = epoch
		e := index.NewEvaluator(context.Background())
		e.engine.Now = time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
		today := excelformula.Serial(e.engine.Now, epoch)
		for _, tc := range []struct {
			col  int
			cell CellData
			hit  bool
		}{
			{1, CellData{Raw: fmt.Sprint(today - 6)}, true}, {1, CellData{Raw: fmt.Sprint(today - 7)}, false},
			{2, CellData{Raw: fmt.Sprint(today) + ".9"}, true}, {2, CellData{Raw: fmt.Sprint(today + 1)}, false},
			{3, CellData{Raw: "123", Type: "n"}, true}, {3, CellData{Raw: "12", Type: "n"}, false},
			{4, CellData{Raw: "1", Type: "b"}, true}, {5, CellData{Raw: "#N/A", Type: "e"}, true},
		} {
			got, err := e.Evaluate(1, tc.col, tc.cell, nil)
			if err != nil || (got != nil && got.Matched == 1) != tc.hit || got != nil && got.Notice != "" {
				t.Fatalf("%+v epoch=%v got %+v %v", tc, epoch, got, err)
			}
		}
	}
}

func TestConditionalExtensionPairingAndGraphicPriority(t *testing.T) {
	isolateTestStorage(t)
	const root = `<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData><row r="1"><c r="A1"><v>-2</v></c><c r="B1"><v>3</v></c><c r="C1"><v>7</v></c></row><row r="2"><c r="A2"><v>3</v></c><c r="C2"><v>8</v></c></row></sheetData>`
	const rules = `<conditionalFormatting sqref="A1:A2"><cfRule type="dataBar" priority="1"><dataBar showValue="0"><cfvo type="min"/><cfvo type="max"/><color rgb="FF638EC6"/></dataBar><extLst><ext xmlns:q="http://schemas.microsoft.com/office/spreadsheetml/2009/9/main" uri="{B025F937-C7B1-47D3-B67F-A62EFF666E3E}"><q:id>{12345678-1234-1234-1234-1234567890AB}</q:id></ext></extLst></cfRule></conditionalFormatting>
	<conditionalFormatting sqref="B1"><cfRule type="cellIs" operator="equal" dxfId="1" priority="2"><formula>3</formula></cfRule></conditionalFormatting>`
	const ext = `<extLst><ext uri="{78C0D931-6437-407d-A8EE-F0AAD7539E65}" xmlns:q="http://schemas.microsoft.com/office/spreadsheetml/2009/9/main"><q:conditionalFormattings xmlns:m="http://schemas.microsoft.com/office/excel/2006/main">
	<q:conditionalFormatting><q:cfRule type="dataBar" id="{12345678-1234-1234-1234-1234567890AB}"><q:dataBar gradient="0"><q:cfvo type="autoMin"/><q:cfvo type="autoMax"/><q:negativeFillColor rgb="FFFF0000"/><q:axisColor rgb="FF000000"/></q:dataBar></q:cfRule><m:sqref>A1:A2</m:sqref></q:conditionalFormatting>
	<q:conditionalFormatting><q:cfRule type="iconSet" priority="3"><q:iconSet iconSet="3Stars" reverse="1"><q:cfvo type="percent"><m:f>0</m:f></q:cfvo><q:cfvo type="num"><m:f>3</m:f></q:cfvo><q:cfvo type="num" gte="0"><m:f>7</m:f></q:cfvo></q:iconSet></q:cfRule><m:sqref>C1:C2</m:sqref></q:conditionalFormatting>
	</q:conditionalFormattings></ext></extLst>`
	for _, bad := range []bool{false, true} {
		extension := ext
		if bad {
			extension = strings.Replace(ext, "A1:A2", "A1:A3", 1)
		}
		w, err := OpenWorkbook(sourceMetadataWorkbook(t, root+rules+extension+`</worksheet>`, conditionalStylesFixture))
		if err != nil {
			t.Fatal(err)
		}
		idx, err := w.BuildIndex(w.Sheets[0], nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := w.ReadRowsWithOptionsContext(context.Background(), idx, 0, 2, 1, 8, RowReadOptions{ConditionalFormats: true})
		if err != nil {
			t.Fatal(err)
		}
		cells := xlsbTestCells(rows)
		if len(cells) != 5 || cells["B1"].Conditional.Visual.Background != "#FFFF00" || cells["C1"].Conditional.Icon.Index != 1 || cells["C2"].Conditional.Icon.Index != 0 {
			t.Fatal("paired extension damaged ordinary cells or reversed strict icons", cells)
		}
		v := cells["A1"].Conditional
		if bad {
			if v == nil || v.Notice == "" || v.Bar != nil {
				t.Fatal("misbound extension", v)
			}
		} else if v == nil || v.Notice != "" || v.Bar == nil || v.Bar.Color != "#FF0000" || v.Bar.Axis != .4 || v.Bar.Start != .4 || v.Bar.End != 0 || v.Bar.Gradient || !v.HideValue || cells["A1"].Raw != "-2" {
			t.Fatal("bar and source", v)
		}
	}
}

func TestConditionalCrossSheetFormulaAndMissingCache(t *testing.T) {
	w := &Workbook{Sheets: []SheetMeta{{Name: "Main"}, {Name: "Other's Data"}}}
	expr, _, why := w.compileConditionalExpr(`IFERROR(VLOOKUP(A1,'Other''s Data'!$A$1:$B$3,2,FALSE),0)=20`, "Main")
	if why != "" {
		t.Fatal(why)
	}
	for _, missing := range []bool{true, false} {
		e := conditional.NewEngine(context.Background(), false)
		e.ResetCell(1, 1, conditional.CellOperand{Raw: "2"}, nil)
		e.ForeignCell = func(sheet string, r, c int) (conditional.CellOperand, string, error) {
			if sheet != "Other's Data" {
				t.Fatal(sheet)
			}
			return conditional.CellOperand{Raw: fmt.Sprint(r * (1 + (c-1)*9)), CacheMissing: missing && r == 2 && c == 2}, "", nil
		}
		v, notice, err := e.Eval(expr, 1, 1, nil)
		if err != nil || missing && !strings.Contains(notice, "没有保存") || !missing && (notice != "" || !v.Boolean) {
			t.Fatal(v, notice, err)
		}
	}
	if _, _, why := w.compileConditionalExpr(`'[outside.xlsx]Other'!A1>0`, "Main"); why == "" {
		t.Fatal("external reference was allowed")
	}
}

func TestConditionalPriorityConflictIsLocalToOverlap(t *testing.T) {
	_, _, idx := conditionalFixture(t, `<conditionalFormatting sqref="A1:C1"><cfRule type="expression" priority="2" dxfId="1"><formula>TRUE()</formula></cfRule></conditionalFormatting>
 <conditionalFormatting sqref="B1:D1"><cfRule type="expression" priority="2" dxfId="0"><formula>TRUE()</formula></cfRule></conditionalFormatting>
 <conditionalFormatting sqref="C1"><cfRule type="expression" priority="1" dxfId="0" stopIfTrue="1"><formula>TRUE()</formula></cfRule></conditionalFormatting>
 <conditionalFormatting sqref="E1"><cfRule type="expression" dxfId="0"><formula>TRUE()</formula></cfRule></conditionalFormatting>`)
	for col := 1; col <= 6; col++ {
		v := evaluateConditional(t, idx, 1, col, CellData{Raw: "1"}, nil)
		switch col {
		case 2, 5:
			if v == nil || v.Notice == "" || v.Matched != 0 {
				t.Fatal("ambiguous order", col, v)
			}
		case 6:
			if v != nil {
				t.Fatal("outside all rules", v)
			}
		default:
			if v == nil || v.Notice != "" || v.Matched != 1 || col == 1 && v.Style.Background == nil || col > 1 && v.Style.Font.Color != "#FF0033" {
				t.Fatal("unambiguous order", col, v)
			}
		}
	}
}
