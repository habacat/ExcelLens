package workbook

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestViewportOrderReadsGapsReverseAndDuplicatesInDisplayOrder(t *testing.T) {
	idx := syntheticIndex(t, `<row r="1"><c r="A1"><v>001</v></c></row>`, `<row r="2"><c r="B2"><v>42</v></c></row>`, `<row r="3"><c r="A3" t="inlineStr"><is><r><rPr><b/></rPr><t>甲😀</t></r></is></c></row>`, `<row r="4"><c r="A4"><f>1+1</f></c></row>`)
	w := &Workbook{}
	opt := RowReadOptions{RichText: true, IncludeFormula: true}
	every, err := w.ReadRowsWithOptionsContext(t.Context(), idx, 0, 4, 1, 2, opt)
	if err != nil || len(every) != 4 {
		t.Fatal(err, every)
	}
	pos := []int{3, 1, 0, 2, 2, 1, 3}
	got, err := w.ReadRowsByIndicesWithOptionsContext(t.Context(), idx, pos, 1, 2, opt)
	if err != nil || len(got) != len(pos) {
		t.Fatal(err, got)
	}
	for i, p := range pos {
		if !reflect.DeepEqual(got[i], every[p]) {
			t.Fatalf("row %d: %+v want %+v", i, got[i], every[p])
		}
	}
	got[3].Cells[0].Raw = "changed"
	if got[4].Cells[0].Raw != "甲😀" {
		t.Fatal("duplicate row aliases cell storage")
	}
	last, err := w.ReadRowsContext(t.Context(), idx, 2, math.MaxInt, 1, 2)
	if err != nil || len(last) != 2 || last[1].Number != 4 {
		t.Fatal("range overflow", err, last)
	}
	for _, invalid := range [][]int{{3, 2, -1}, {1, 4}} {
		if _, err := w.ReadRowsByIndices(idx, invalid, 1, 2); err == nil {
			t.Fatal(invalid)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := w.ReadRowsByIndicesContext(ctx, idx, pos, 1, 2); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	idx.RowIndex = NewRowIndex([]RowOffset{{Number: 1, Start: 0, End: 5}, {Number: 2, Start: 8, End: 7}})
	if _, err := w.ReadRowsByIndices(idx, []int{0, 1}, 1, 2); err == nil {
		t.Fatal("invalid offset admitted inside block")
	}
}

func TestViewportOrderBoundsSparseReadAmplification(t *testing.T) {
	var offsets []RowOffset
	for i := range 200 {
		start := int64(i * 4000)
		offsets = append(offsets, RowOffset{Number: i + 1, Start: start, End: start + 10})
	}
	idx := &SheetIndex{RowIndex: NewRowIndex(offsets), XMLSize: 800000}
	order := viewportOrder{count: len(offsets)}
	stop, lo, hi, err := order.block(t.Context(), idx, 0, len(offsets))
	if err != nil || stop < 2 || hi-lo > indexedRandomBlock {
		t.Fatal(stop, lo, hi, err)
	}
}

func TestViewportStringsAndBorrowedRowsKeepOwnedText(t *testing.T) {
	var rows []string
	var refs []SourceRowReference
	for i := 1; i <= 96; i++ {
		rows = append(rows, fmt.Sprintf(`<row r="%d"><c r="A%d"><v>%d</v></c><c r="B%d" t="inlineStr"><is><t>%s</t></is></c></row>`, i, i, 10000+i, i, strings.Repeat("x", i*4)))
		refs = append(refs, SourceRowReference{Number: i, Position: i - 1})
	}
	w := &Workbook{}
	idx := syntheticIndex(t, rows...)
	owned, err := w.ReadRowsContext(t.Context(), idx, 0, len(rows), 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	var saved []RowData
	err = w.VisitBorrowedRowsByReferencesContext(t.Context(), idx, slices.Values(refs), 1, 2, RowReadOptions{}, func(row RowData) error {
		row.Cells = slices.Clone(row.Cells)
		saved = append(saved, row)
		return nil
	})
	if err != nil || !reflect.DeepEqual(owned, saved) {
		t.Fatal("borrowed read differs", err)
	}
	slices.Reverse(refs)
	var retained []RowData
	err = w.VisitRowsByReferencesWithOptionsContext(t.Context(), idx, slices.Values(refs), 1, 2, RowReadOptions{}, func(row RowData) error { retained = append(retained, row); return nil })
	slices.Reverse(retained)
	if err != nil || !reflect.DeepEqual(owned, retained) {
		t.Fatal("original visit API reused retained data", err)
	}
	for i, row := range owned {
		if len(row.Cells) != 2 || row.Cells[0].Ref != fmt.Sprintf("A%d", i+1) || row.Cells[0].Raw != fmt.Sprint(10001+i) || row.Cells[1].Raw != strings.Repeat("x", (i+1)*4) {
			t.Fatal(i, row)
		}
	}
	refs[0].Position = -1
	if err := w.VisitBorrowedRowsByReferencesContext(t.Context(), idx, slices.Values(refs), 1, 2, RowReadOptions{}, func(RowData) error { return nil }); err == nil {
		t.Fatal("accepted false blank")
	}
}
