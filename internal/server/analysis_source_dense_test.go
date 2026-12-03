package server

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"excellens/internal/analysis"
	"excellens/internal/formats"
	"excellens/internal/workbook"
)

func runAnalysisViaVisitRowRange(
	t *testing.T,
	wb *workbook.Workbook,
	idx *workbook.SheetIndex,
	fields []analysis.Field,
	header int,
	q analysis.Query,
) analysis.Result {
	t.Helper()
	capability, _ := formats.Lookup(wb.Format)
	textAmounts := capability.TextAmounts
	textClustering := capability.TextClustering
	firstPos := idx.FindRowOffset(header + 1)
	totalRows := max(0, idx.RowCount()-firstPos)
	_, needsDisplay, err := analysis.QueryNeededFields(q, fields)
	if err != nil {
		t.Fatal(err)
	}
	scanShard := func(shardCtx context.Context, shardIndex, shards int, neededFields []string, visit func(analysis.SlotRecord) error) error {
		columns, colToSlot, colToSlotHigh, err := compileAnalysisSlots(neededFields, nil)
		if err != nil {
			return err
		}
		start := firstPos + int(int64(totalRows)*int64(shardIndex)/int64(shards))
		end := firstPos + int(int64(totalRows)*int64(shardIndex+1)/int64(shards))
		if start >= end {
			return shardCtx.Err()
		}
		opts := workbook.RowReadOptions{
			FormatValue:    needsDisplay,
			IncludeFormula: false,
			OmitRef:        true,
			Columns:        columns,
		}
		slotValues := make([]analysis.Value, len(neededFields))
		memo := make([]analysisCellMemo, len(neededFields))
		needsNumeric := analysisSlotNeedsNumeric(q, neededFields)
		return wb.VisitRowRangeWithOptionsContext(shardCtx, idx, start, end, opts, func(row workbook.RowData) error {
			clear(slotValues)
			for i := range row.Cells {
				cell := &row.Cells[i]
				slot := lookupAnalysisSlot(cell.Col, &colToSlot, colToSlotHigh)
				if slot < 0 {
					continue
				}
				slotValues[slot] = memo[slot].read(cell, textAmounts, textClustering, needsNumeric[slot])
			}
			return visit(analysis.SlotRecord{Number: row.Number, Values: slotValues})
		})
	}
	res, err := analysis.RunSharded(t.Context(), q, fields, 1, scanShard, nil)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestDenseExternalRowsAnalysisParity(t *testing.T) {
	isolateTestStorage(t)

	csvPath := filepath.Join(t.TempDir(), "dense_parity.csv")
	f, err := os.Create(csvPath)
	if err != nil {
		t.Fatal(err)
	}
	bw := bufio.NewWriter(f)
	// Row 1 is a banner title row; Row 2 is the actual headerRow (tests headerRow > 1 skipping).
	if _, err := fmt.Fprintln(bw, "Quarterly Ledger Export,,,,"); err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintln(bw, "id,group,batch,amount,note,extra1,extra2,extra3,extra4,extra5"); err != nil {
		t.Fatal(err)
	}

	// Edge-case amounts: exact fixed, accounting parens, thousands commas, high-precision 128-bit,
	// >128-bit big.Rat, whitespace-padded, zero/-0.00, leading-zero identifiers (MUST remain non-numeric),
	// currency/percent/text invalid numbers, whitespace-only, and empty cells.
	amounts := []string{
		"123.45",
		"\"1,234.50\"",
		"\"(500.25)\"",
		"9007199254740993.125",
		"1234567890123456789012345678901234567890.5",
		"  42.5  ",
		"0",
		"-0.00",
		"00123",
		"000",
		"00.5",
		"$100",
		"12%",
		"N/A",
		"   ",
		"",
		"-99.995",
		"0.0001",
		"1000000",
		"100.00",
	}
	longNote := "long-note-" + strings.Repeat("0123456789", 30)

	// Write 17000 rows so the sharded path activates multi-shard parallel scanning (>= 16384 rows).
	const dataRows = 17000
	for i := range dataRows {
		if i%500 == 13 {
			// Very sparse row (>75% empty columns) to exercise non-dense row encoding fallback too.
			if _, err := fmt.Fprintf(bw, ",GroupSparse,,,,,,,,\n"); err != nil {
				t.Fatal(err)
			}
			continue
		}
		group := fmt.Sprintf("Group%02d", i%20) // >16 distinct values to test denseTextMemo misses & hits
		batch := fmt.Sprintf("Batch%d", i%3)
		if i%37 == 0 {
			batch = "" // empty dimension cell
		}
		amt := amounts[i%len(amounts)]
		note := "ok"
		if i%97 == 0 {
			note = longNote // >256 bytes uncached value
		}
		if _, err := fmt.Fprintf(bw, "%08d,%s,%s,%s,%s,,,,,\n", i+1, group, batch, amt, note); err != nil {
			t.Fatal(err)
		}
	}
	if err := bw.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	wb, err := workbook.OpenWorkbook(csvPath)
	if err != nil {
		t.Fatal(err)
	}
	meta := wb.Sheets[0]
	idx, err := wb.BuildIndex(meta, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(idx.ReleaseMapping)

	if !wb.CanVisitDenseExternalRows(idx) {
		t.Fatal("expected CSV SheetIndex to support CanVisitDenseExternalRows")
	}

	q := analysis.Query{
		Source:    "wb:" + meta.Name,
		HeaderRow: 2,
		Rows:      []string{"C2"},
		Columns:   []string{"C3"},
		Precision: 4,
		Metrics: []analysis.Metric{
			{Field: "C4", Aggregate: "sum"},
			{Field: "C4", Aggregate: "average"},
			{Field: "C4", Aggregate: "min"},
			{Field: "C4", Aggregate: "max"},
			{Field: "C4", Aggregate: "count"},
			{Field: "C4", Aggregate: "distinct"},
		},
	}

	a := &App{}
	src, err := a.source(wb, q.Source, q.HeaderRow)
	if err != nil {
		t.Fatal(err)
	}

	gotDense, err := src.runSharded(t.Context(), q, nil, false, nil)
	if err != nil {
		t.Fatalf("dense sharded analysis failed: %v", err)
	}
	wantRange := runAnalysisViaVisitRowRange(t, wb, idx, src.fields, q.HeaderRow, q)

	if gotDense.Included != dataRows {
		t.Fatalf("Included = %d, want %d (headerRow=2 skip check)", gotDense.Included, dataRows)
	}
	if gotDense.InvalidNumbers == 0 {
		t.Fatal("expected non-zero InvalidNumbers from leading-zero IDs and non-numeric text")
	}

	gotJSON, err := json.Marshal(gotDense)
	if err != nil {
		t.Fatal(err)
	}
	wantJSON, err := json.Marshal(wantRange)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotJSON) != string(wantJSON) {
		t.Fatalf("dense external row analysis diverged from VisitRowRangeWithOptionsContext:\ngot:  %s\nwant: %s", gotJSON, wantJSON)
	}

	// Also test with text clustering transform (needsNumeric=true on C2 + C5) and numeric filter.
	qTransform := analysis.Query{
		Source:    "wb:" + meta.Name,
		HeaderRow: 2,
		Rows:      []string{"C2"},
		Columns:   []string{"C5"},
		Precision: 3,
		Filters: []analysis.Filter{
			{Field: "C4", Op: "gte", Value: "0"},
		},
		Metrics: []analysis.Metric{
			{Field: "C4", Aggregate: "sum"},
			{Field: "C4", Aggregate: "count"},
		},
	}
	gotFiltered, err := src.runSharded(t.Context(), qTransform, nil, false, nil)
	if err != nil {
		t.Fatalf("dense filtered analysis failed: %v", err)
	}
	wantFiltered := runAnalysisViaVisitRowRange(t, wb, idx, src.fields, qTransform.HeaderRow, qTransform)
	gotFilteredJSON, _ := json.Marshal(gotFiltered)
	wantFilteredJSON, _ := json.Marshal(wantFiltered)
	if string(gotFilteredJSON) != string(wantFilteredJSON) {
		t.Fatalf("dense filtered analysis diverged from VisitRowRangeWithOptionsContext:\ngot:  %s\nwant: %s", gotFilteredJSON, wantFilteredJSON)
	}
}
