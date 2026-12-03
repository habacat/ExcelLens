package server

import (
	"bufio"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"excellens/internal/analysis"
	"excellens/internal/formats"
	"excellens/internal/workbook"
)

// runAnalysisViaVisitRowRangeAllNumeric is Reference Path 2: it decodes via
// ordinary CellData rows and forces full makeAnalysisValue() numeric/textual
// parsing on EVERY column, completely bypassing analysisSlotNeedsNumeric and
// denseTextMemo so any dependency-classification bug is caught immediately.
func runAnalysisViaVisitRowRangeAllNumeric(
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
		return wb.VisitRowRangeWithOptionsContext(shardCtx, idx, start, end, opts, func(row workbook.RowData) error {
			clear(slotValues)
			for i := range row.Cells {
				cell := &row.Cells[i]
				slot := lookupAnalysisSlot(cell.Col, &colToSlot, colToSlotHigh)
				if slot < 0 {
					continue
				}
				// Always parse every column with makeAnalysisValue directly (no memo, no analysisSlotNeedsNumeric).
				slotValues[slot] = makeAnalysisValue(textAmounts, textClustering, *cell)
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

// oracleParseTextAmount is a completely standalone exact decimal parser using
// only Go stdlib (strings + math/big.Rat) with ZERO dependency on
// internal/analysis, parseFastExactFixed, or internal/valueconv.
// Rules: trim whitespace; accept optional accounting parens "(...)" as negative;
// accept valid 3-digit comma grouping; reject leading-zero integer identifiers
// (e.g. "00123", "000", "00.5"); reject currency/percent/text.
func oracleParseTextAmount(raw string) (*big.Rat, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, false
	}
	neg := false
	if len(s) >= 2 && s[0] == '(' && s[len(s)-1] == ')' {
		neg = true
		s = strings.TrimSpace(s[1 : len(s)-1])
		if s == "" || s[0] == '+' || s[0] == '-' {
			return nil, false
		}
	} else if s[0] == '-' {
		neg = true
		s = s[1:]
	} else if s[0] == '+' {
		s = s[1:]
	}
	if s == "" {
		return nil, false
	}
	// Reject exponent or non-decimal characters; validate optional comma grouping.
	intPart, fracPart, hasDot := strings.Cut(s, ".")
	if strings.Contains(fracPart, ".") || strings.Contains(fracPart, ",") {
		return nil, false
	}
	if strings.Contains(intPart, ",") {
		groups := strings.Split(intPart, ",")
		if len(groups[0]) < 1 || len(groups[0]) > 3 {
			return nil, false
		}
		for idx, g := range groups {
			if idx > 0 && len(g) != 3 {
				return nil, false
			}
			for i := range len(g) {
				if g[i] < '0' || g[i] > '9' {
					return nil, false
				}
			}
		}
		intPart = strings.Join(groups, "")
	} else {
		for i := range len(intPart) {
			if intPart[i] < '0' || intPart[i] > '9' {
				return nil, false
			}
		}
	}
	for i := range len(fracPart) {
		if fracPart[i] < '0' || fracPart[i] > '9' {
			return nil, false
		}
	}
	if intPart == "" && fracPart == "" {
		return nil, false
	}
	// Leading-zero identifiers ("00123", "000", "00.5") MUST stay non-numeric text.
	if len(intPart) > 1 && intPart[0] == '0' {
		return nil, false
	}
	norm := intPart
	if hasDot {
		norm += "." + fracPart
	}
	if neg {
		norm = "-" + norm
	}
	r, ok := new(big.Rat).SetString(norm)
	if !ok {
		return nil, false
	}
	return r, true
}

type oracleSixMetrics struct {
	sum       *big.Rat
	min       *big.Rat
	max       *big.Rat
	totalRows int64
	numCount  int64
	nonEmpty  int64
	distinct  map[string]struct{}
}

func newOracleSixMetrics() *oracleSixMetrics {
	return &oracleSixMetrics{
		sum:      new(big.Rat),
		distinct: make(map[string]struct{}),
	}
}

func (m *oracleSixMetrics) add(raw string) (invalidNum bool) {
	m.totalRows++
	if raw != "" {
		m.nonEmpty++
		m.distinct[raw] = struct{}{}
	}
	r, ok := oracleParseTextAmount(raw)
	if !ok {
		return raw != ""
	}
	m.sum.Add(m.sum, r)
	if m.numCount == 0 || r.Cmp(m.min) < 0 {
		m.min = new(big.Rat).Set(r)
	}
	if m.numCount == 0 || r.Cmp(m.max) > 0 {
		m.max = new(big.Rat).Set(r)
	}
	m.numCount++
	return false
}

func assertRatCellMatches(t *testing.T, label string, got analysis.Cell, want *big.Rat, wantCount int64) {
	t.Helper()
	if got.Count != wantCount {
		t.Fatalf("%s count = %d, want %d", label, got.Count, wantCount)
	}
	if want == nil {
		if got.Exact != "" {
			t.Fatalf("%s exact = %q, want empty", label, got.Exact)
		}
		return
	}
	gotRat, ok := new(big.Rat).SetString(got.Exact)
	if !ok {
		t.Fatalf("%s exact %q is not a valid rational", label, got.Exact)
	}
	if gotRat.Cmp(want) != 0 {
		t.Fatalf("%s exact = %s (%s), want %s", label, got.Exact, gotRat.RatString(), want.RatString())
	}
}

func assertSixMetricsMatchOracle(t *testing.T, label string, cells []analysis.Cell, m *oracleSixMetrics) {
	t.Helper()
	if len(cells) != 6 {
		t.Fatalf("%s expected 6 metrics, got %d", label, len(cells))
	}
	if m.totalRows == 0 {
		// Unpopulated cross-tab intersection: all 6 cells are zero-value empty Cells.
		for idx, name := range []string{"sum", "avg", "min", "max", "count", "distinct"} {
			assertRatCellMatches(t, fmt.Sprintf("%s[%s]", label, name), cells[idx], nil, 0)
		}
		return
	}
	if m.numCount == 0 {
		// Populated group with zero valid numeric cells: sum is exact "0" with Count=0;
		// average/min/max are empty with Count=0.
		assertRatCellMatches(t, label+"[sum]", cells[0], new(big.Rat), 0)
		assertRatCellMatches(t, label+"[avg]", cells[1], nil, 0)
		assertRatCellMatches(t, label+"[min]", cells[2], nil, 0)
		assertRatCellMatches(t, label+"[max]", cells[3], nil, 0)
	} else {
		avg := new(big.Rat).Quo(new(big.Rat).Set(m.sum), big.NewRat(m.numCount, 1))
		assertRatCellMatches(t, label+"[sum]", cells[0], m.sum, m.numCount)
		assertRatCellMatches(t, label+"[avg]", cells[1], avg, m.numCount)
		assertRatCellMatches(t, label+"[min]", cells[2], m.min, m.numCount)
		assertRatCellMatches(t, label+"[max]", cells[3], m.max, m.numCount)
	}
	assertRatCellMatches(t, label+"[count]", cells[4], big.NewRat(m.nonEmpty, 1), m.nonEmpty)
	assertRatCellMatches(t, label+"[distinct]", cells[5], big.NewRat(int64(len(m.distinct)), 1), m.nonEmpty)
}

type oracleCrossTab struct {
	included       int64
	invalidNumbers int64
	grand          *oracleSixMetrics
	rowTotals      map[string]*oracleSixMetrics
	cells          map[[2]string]*oracleSixMetrics
}

// runIndependentCSVOracle is Reference Path 1: parses csvPath directly with
// stdlib encoding/csv and math/big.Rat, sharing ZERO parsing, filtering, or
// aggregation code with internal/analysis or internal/server.
func runIndependentCSVOracle(t *testing.T, csvPath string, headerRow, rowCol, colCol, valCol int, filterGteZero bool) oracleCrossTab {
	t.Helper()
	f, err := os.Open(csvPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	cr := csv.NewReader(f)
	cr.FieldsPerRecord = -1
	out := oracleCrossTab{
		grand:     newOracleSixMetrics(),
		rowTotals: make(map[string]*oracleSixMetrics),
		cells:     make(map[[2]string]*oracleSixMetrics),
	}
	zero := new(big.Rat)
	cellAt := func(rec []string, idx int) string {
		if idx < 0 || idx >= len(rec) {
			return ""
		}
		return rec[idx]
	}
	rowNum := 0
	for {
		rec, err := cr.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("oracle csv read row %d: %v", rowNum+1, err)
		}
		rowNum++
		if rowNum <= headerRow {
			continue
		}
		valRaw := cellAt(rec, valCol)
		if filterGteZero {
			r, ok := oracleParseTextAmount(valRaw)
			if !ok || r.Cmp(zero) < 0 {
				continue
			}
		}
		out.included++
		rk := cellAt(rec, rowCol)
		ck := cellAt(rec, colCol)
		if out.grand.add(valRaw) {
			out.invalidNumbers++
		}
		rt := out.rowTotals[rk]
		if rt == nil {
			rt = newOracleSixMetrics()
			out.rowTotals[rk] = rt
		}
		rt.add(valRaw)
		pair := [2]string{rk, ck}
		cm := out.cells[pair]
		if cm == nil {
			cm = newOracleSixMetrics()
			out.cells[pair] = cm
		}
		cm.add(valRaw)
	}
	return out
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

	a := &App{}
	src, err := a.source(wb, "wb:"+meta.Name, 2)
	if err != nil {
		t.Fatal(err)
	}

	assertResultMatchesOracle := func(t *testing.T, name string, got analysis.Result, oracle oracleCrossTab) {
		t.Helper()
		if got.Included != oracle.included {
			t.Fatalf("%s Included = %d, oracle = %d", name, got.Included, oracle.included)
		}
		if got.InvalidNumbers != oracle.invalidNumbers {
			t.Fatalf("%s InvalidNumbers = %d, oracle = %d", name, got.InvalidNumbers, oracle.invalidNumbers)
		}
		assertSixMetricsMatchOracle(t, name+" grand", got.MetricGrand, oracle.grand)
		if len(got.Rows) != len(oracle.rowTotals) {
			t.Fatalf("%s group rows = %d, oracle = %d", name, len(got.Rows), len(oracle.rowTotals))
		}
		for _, row := range got.Rows {
			rk := row.Keys[0]
			wantRow, ok := oracle.rowTotals[rk]
			if !ok {
				t.Fatalf("%s unexpected row group %q", name, rk)
			}
			assertSixMetricsMatchOracle(t, fmt.Sprintf("%s row[%q] total", name, rk), row.MetricTotals, wantRow)
			for colIdx, colKey := range got.ColumnKeys {
				wantCell := oracle.cells[[2]string{rk, colKey}]
				if wantCell == nil {
					wantCell = newOracleSixMetrics()
				}
				assertSixMetricsMatchOracle(t, fmt.Sprintf("%s cell[%q,%q]", name, rk, colKey), row.MetricValues[colIdx], wantCell)
			}
		}
	}

	// 1. Three-way parity on 6-metric cross-tab:
	//    (1) Independent encoding/csv + math/big.Rat oracle
	//    (2) Full-parse CellData reference path (all columns makeAnalysisValue, no analysisSlotNeedsNumeric)
	//    (3) Production dense external row fast path (VisitDenseExternalRowsContext + analysisSlotNeedsNumeric)
	t.Run("three-way 6-metric cross-tab parity", func(t *testing.T) {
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
		oracle := runIndependentCSVOracle(t, csvPath, 2, 1, 2, 3, false)
		wantFullParse := runAnalysisViaVisitRowRangeAllNumeric(t, wb, idx, src.fields, q.HeaderRow, q)
		gotDense, err := src.runSharded(t.Context(), q, nil, false, nil)
		if err != nil {
			t.Fatalf("dense sharded analysis failed: %v", err)
		}
		if oracle.included != dataRows || oracle.invalidNumbers == 0 {
			t.Fatalf("oracle sanity failed: included=%d invalidNumbers=%d", oracle.included, oracle.invalidNumbers)
		}
		assertResultMatchesOracle(t, "full-parse CellData", wantFullParse, oracle)
		assertResultMatchesOracle(t, "dense fast path", gotDense, oracle)

		gotJSON, _ := json.Marshal(gotDense)
		wantJSON, _ := json.Marshal(wantFullParse)
		if string(gotJSON) != string(wantJSON) {
			t.Fatalf("dense fast path diverged from full-parse CellData path:\ngot:  %s\nwant: %s", gotJSON, wantJSON)
		}
	})

	// 2. Three-way parity with numeric filter (C4 >= 0) across 6 metrics.
	t.Run("three-way filtered 6-metric parity", func(t *testing.T) {
		q := analysis.Query{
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
				{Field: "C4", Aggregate: "average"},
				{Field: "C4", Aggregate: "min"},
				{Field: "C4", Aggregate: "max"},
				{Field: "C4", Aggregate: "count"},
				{Field: "C4", Aggregate: "distinct"},
			},
		}
		oracle := runIndependentCSVOracle(t, csvPath, 2, 1, 4, 3, true)
		wantFullParse := runAnalysisViaVisitRowRangeAllNumeric(t, wb, idx, src.fields, q.HeaderRow, q)
		gotDense, err := src.runSharded(t.Context(), q, nil, false, nil)
		if err != nil {
			t.Fatalf("dense filtered analysis failed: %v", err)
		}
		assertResultMatchesOracle(t, "filtered full-parse CellData", wantFullParse, oracle)
		assertResultMatchesOracle(t, "filtered dense fast path", gotDense, oracle)

		gotJSON, _ := json.Marshal(gotDense)
		wantJSON, _ := json.Marshal(wantFullParse)
		if string(gotJSON) != string(wantJSON) {
			t.Fatalf("filtered dense path diverged from full-parse CellData path:\ngot:  %s\nwant: %s", gotJSON, wantJSON)
		}
	})

	// 3. Transforms (map_text clustering + multiply + expr), aggregate formula metric, and HAVING:
	//    proves analysisSlotNeedsNumeric matches full-parse CellData across derived dependencies.
	t.Run("transforms formula and having vs full-parse CellData", func(t *testing.T) {
		q := analysis.Query{
			Source:    "wb:" + meta.Name,
			HeaderRow: 2,
			Rows:      []string{"D_grp"},
			Precision: 4,
			Transforms: []analysis.Transform{
				{
					ID:     "D_grp",
					Name:   "MappedGroup",
					Source: "C2",
					Op:     "map_text",
					Mapping: []analysis.TextMapping{
						{From: "Group00", To: "Core"},
						{From: "Group01", To: "Core"},
					},
				},
				{
					ID:     "D_scaled",
					Name:   "DoubleAmount",
					Source: "C4",
					Op:     "multiply",
					Arg:    "2",
				},
				{
					ID:     "D_expr",
					Name:   "AdjAmount",
					Source: "C4",
					Op:     "expr",
					Arg:    "[C4] + 10",
				},
			},
			Metrics: []analysis.Metric{
				{Field: "D_scaled", Aggregate: "sum"},
				{Field: "D_expr", Aggregate: "average"},
				{Aggregate: "formula", Formula: "SUM([C4]) / COUNT([C4])", Name: "Ratio"},
				{Field: "C3", Aggregate: "distinct"},
			},
			Having: []analysis.Filter{
				{Field: "M1", Op: "gt", Value: "0"},
			},
		}
		wantFullParse := runAnalysisViaVisitRowRangeAllNumeric(t, wb, idx, src.fields, q.HeaderRow, q)
		gotDense, err := src.runSharded(t.Context(), q, nil, false, nil)
		if err != nil {
			t.Fatalf("dense transform/formula analysis failed: %v", err)
		}
		if gotDense.Included != dataRows || len(gotDense.Rows) == 0 {
			t.Fatalf("unexpected transform/formula result: included=%d rows=%d", gotDense.Included, len(gotDense.Rows))
		}
		gotJSON, _ := json.Marshal(gotDense)
		wantJSON, _ := json.Marshal(wantFullParse)
		if string(gotJSON) != string(wantJSON) {
			t.Fatalf("transform/formula dense path diverged from full-parse CellData path:\ngot:  %s\nwant: %s", gotJSON, wantJSON)
		}
	})
}
