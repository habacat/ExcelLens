package analysis

import (
	"bytes"
	"encoding/json"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func biSampleFields() []Field {
	return []Field{
		{ID: "C1", Name: "地区", Column: 1},
		{ID: "C2", Name: "月份", Column: 2},
		{ID: "C3", Name: "销售额", Column: 3, Numeric: true},
		{ID: "C4", Name: "成本", Column: 4, Numeric: true},
		{ID: "C5", Name: "日期", Column: 5},
		{ID: "C6", Name: "编码", Column: 6},
	}
}

func TestExtendedAggregationsQuantilesStdDevAndBudget(t *testing.T) {
	rows := []Record{
		{Number: 1, Values: map[string]Value{"C1": {Text: "华东"}, "C3": {Text: "10", Numeric: true}}},
		{Number: 2, Values: map[string]Value{"C1": {Text: "华东"}, "C3": {Text: "20", Numeric: true}}},
		{Number: 3, Values: map[string]Value{"C1": {Text: "华东"}, "C3": {Text: "30", Numeric: true}}},
		{Number: 4, Values: map[string]Value{"C1": {Text: "华东"}, "C3": {Text: "40", Numeric: true}}},
		{Number: 5, Values: map[string]Value{"C1": {Text: "华东"}, "C3": {Text: "50", Numeric: true}}},
		{Number: 6, Values: map[string]Value{"C1": {Text: "华北"}, "C3": {Text: "0", Numeric: true}}},
		{Number: 7, Values: map[string]Value{"C1": {Text: "华北"}, "C3": {Text: "2", Numeric: true}}},
		{Number: 8, Values: map[string]Value{"C1": {Text: "华北"}, "C3": {Text: "4", Numeric: true}}},
		{Number: 9, Values: map[string]Value{"C1": {Text: "单值"}, "C3": {Text: "7", Numeric: true}}},
	}
	q := Query{
		Source:    "wb:bi",
		Rows:      []string{"C1"},
		Sort:      "label_asc",
		Precision: 2,
		Metrics: []Metric{
			{Field: "C3", Aggregate: "median"},
			{Field: "C3", Aggregate: "p25"},
			{Field: "C3", Aggregate: "p75"},
			{Field: "C3", Aggregate: "p90"},
			{Field: "C3", Aggregate: "p95"},
			{Field: "C3", Aggregate: "stddev"},
		},
	}
	res, err := Run(t.Context(), q, biSampleFields(), testScan(rows), nil)
	if err != nil {
		t.Fatal(err)
	}
	byKey := map[string]ResultRow{}
	for _, r := range res.Rows {
		byKey[r.Keys[0]] = r
	}
	// 华东: [10,20,30,40,50] -> median=30, p25=20, p75=40, p90=46, p95=48
	east := byKey["华东"]
	for i, want := range []string{"30", "20", "40", "46", "48"} {
		if east.MetricTotals[i].Exact != want {
			t.Fatalf("east metric %d = %+v, want %s", i, east.MetricTotals[i], want)
		}
	}
	// 华北: [0, 2, 4] -> variance = ((0-2)^2 + 0 + (4-2)^2)/2 = 4 -> exact stddev = 2
	north := byKey["华北"]
	if north.MetricTotals[0].Exact != "2" || north.MetricTotals[5].Exact != "2" {
		t.Fatalf("north median/stddev = %+v / %+v, want 2 / 2", north.MetricTotals[0], north.MetricTotals[5])
	}
	// 单值: n=1 -> stddev must be empty (not 0)
	single := byKey["单值"]
	if single.MetricTotals[5].Exact != "" || single.MetricTotals[5].Display != "" {
		t.Fatalf("n=1 stddev should be empty, got %+v", single.MetricTotals[5])
	}
	// Grand median across [0,2,4,7,10,20,30,40,50] (9 values) = 10
	if res.MetricGrand[0].Exact != "10" {
		t.Fatalf("grand median = %+v, want 10", res.MetricGrand[0])
	}
	// Quantile sample limit protection
	mem := &queryMemory{samples: MaxQuantileSamples}
	var acc accumulator
	if err := acc.add(metricInput{value: Value{Text: "1", Numeric: true}, number: big.NewRat(1, 1)}, metricNeeds{number: true, samples: true}, nil, mem); !errors.Is(err, errQuantileLimit) {
		t.Fatalf("expected errQuantileLimit, got %v", err)
	}
}

func TestRowExpressionAndAggregateFormulaMetrics(t *testing.T) {
	rows := []Record{
		{Number: 1, Values: map[string]Value{"C1": {Text: "华东"}, "C2": {Text: "2026-01"}, "C3": {Text: "100", Numeric: true}, "C4": {Text: "60", Numeric: true}, "C6": {Text: "001"}}},
		{Number: 2, Values: map[string]Value{"C1": {Text: "华东"}, "C2": {Text: "2026-02"}, "C3": {Text: "300", Numeric: true}, "C4": {Text: "140", Numeric: true}, "C6": {Text: "002"}}},
		{Number: 3, Values: map[string]Value{"C1": {Text: "华北"}, "C2": {Text: "2026-01"}, "C3": {Text: "0", Numeric: true}, "C4": {Text: "0", Numeric: true}, "C6": {Text: "text"}}},
		{Number: 4, Values: map[string]Value{"C1": {Text: "华北"}, "C2": {Text: "2026-02"}, "C3": {Text: "200", Numeric: true}, "C4": {Text: "100", Numeric: true}, "C6": {Text: "", MissingCache: true}}},
	}
	q := Query{
		Source:    "wb:bi",
		Rows:      []string{"C1"},
		Sort:      "label_asc",
		Precision: 4,
		Transforms: []Transform{
			{ID: "D_profit", Name: "毛利", Op: "expr", Arg: "[C3] - [C4]"},
			{ID: "D_safe_ratio", Name: "单行毛利率", Op: "expr", Arg: "IF([C3] = 0, 0, ROUND([D_profit] / [C3], 2))"},
			{ID: "D_tag", Name: "标签", Op: "expr", Arg: "IF([D_profit] >= 100, UPPER(TRIM([C1])) & '-高', '常规')"},
		},
		Metrics: []Metric{
			{Field: "D_profit", Aggregate: "sum", Name: "总毛利"},
			{Aggregate: "formula", Formula: "SUM_AGG([D_profit]) / SUM_AGG([C3])", Name: "加权毛利率"},
			{Aggregate: "formula", Formula: "SUM([D_profit]) / SUM([C3])", Name: "累计加权毛利率", Comparison: "running_total"},
		},
	}
	req := RequiredFields(q)
	if !reflect.DeepEqual(req, []string{"C1", "C3", "C4"}) {
		t.Fatalf("RequiredFields = %v, want [C1 C3 C4]", req)
	}
	res, err := Run(t.Context(), q, biSampleFields(), testScan(rows), nil)
	if err != nil {
		t.Fatal(err)
	}
	// Rows sorted label_asc: 华东, 华北
	// 华东: profit = 40+160=200, sales = 100+300=400 -> weighted margin = 0.5
	// 华北: profit = 0+100=100, sales = 0+200=200 -> weighted margin = 0.5
	// Grand: profit = 300, sales = 600 -> weighted margin = 0.5
	if res.Rows[0].MetricTotals[0].Exact != "200" || res.Rows[0].MetricTotals[1].Exact != "0.5" {
		t.Fatalf("华东 totals = %+v", res.Rows[0].MetricTotals)
	}
	if res.Rows[1].MetricTotals[0].Exact != "100" || res.Rows[1].MetricTotals[1].Exact != "0.5" {
		t.Fatalf("华北 totals = %+v", res.Rows[1].MetricTotals)
	}
	if res.MetricGrand[1].Exact != "0.5" {
		t.Fatalf("grand weighted margin = %+v, want 0.5", res.MetricGrand[1])
	}
	assertComparison(t, res.Rows[1].MetricTotals[2], "0.5")
	// Native Excel text must NOT be auto-coerced to number in expr unless NUM() is called
	textExpr, err := CompileRowExpr("[C6] + 1", map[string]bool{"C6": true})
	if err != nil {
		t.Fatal(err)
	}
	if got := textExpr.EvalRow(map[string]Value{"C6": {Text: "100", Numeric: false}}); !got.ConversionFailed {
		t.Fatalf("native text silently coerced to number: %+v", got)
	}
	numExpr, err := CompileRowExpr("NUM([C6]) + 1", map[string]bool{"C6": true})
	if err != nil {
		t.Fatal(err)
	}
	if got := numExpr.EvalRow(map[string]Value{"C6": {Text: "1,000", Numeric: false}}); !got.Numeric || got.Text != "1001" {
		t.Fatalf("explicit NUM() failed: %+v", got)
	}
	// MissingCache propagation
	if got := textExpr.EvalRow(map[string]Value{"C6": {MissingCache: true}}); !got.MissingCache {
		t.Fatalf("MissingCache not propagated: %+v", got)
	}
	// Bare field inside aggregate formula must be rejected
	if _, err := CompileAggregateExpr("[C3] / SUM([C4])", map[string]bool{"C3": true, "C4": true}); err == nil {
		t.Fatal("bare field accepted in aggregate formula")
	}
}

func TestDataPrepTransformsDateSplitSubstrCoalesceBucket(t *testing.T) {
	vals := map[string]Value{
		"C3": {Text: "250", Numeric: true},
		"C5": {Text: "2026-03-15 14:30:00", Textual: true},
		"C6": {Text: "CN-SH-009", Textual: true},
		"C7": {Text: "", Textual: true},
	}
	steps := []Transform{
		{ID: "D_q", Name: "季度", Source: "C5", Op: "quarter"},
		{ID: "D_w", Name: "周", Source: "C5", Op: "week"},
		{ID: "D_d", Name: "日", Source: "C5", Op: "day"},
		{ID: "D_wd", Name: "星期", Source: "C5", Op: "weekday"},
		{ID: "D_h", Name: "小时", Source: "C5", Op: "hour"},
		{ID: "D_sp1", Name: "拆2", Source: "C6", Op: "split", Arg: "-=>2"},
		{ID: "D_spL", Name: "拆末", Source: "C6", Op: "split", Arg: "-=>-1"},
		{ID: "D_sub", Name: "截取", Source: "C6", Op: "substr", Arg: "4,2"},
		{ID: "D_co", Name: "补全", Source: "C7", Op: "coalesce", Arg: "未填写"},
		{ID: "D_bk", Name: "档位", Source: "C3", Op: "bucket", Arg: "<100:低;100..500:中;>500:高"},
	}
	ApplyTransforms(vals, steps)
	want := map[string]string{
		"D_q":   "2026-Q1",
		"D_w":   "2026-W11",
		"D_d":   "2026-03-15",
		"D_wd":  "7",
		"D_h":   "14",
		"D_sp1": "SH",
		"D_spL": "009",
		"D_sub": "SH",
		"D_co":  "未填写",
		"D_bk":  "中",
	}
	for id, exp := range want {
		if vals[id].Text != exp || vals[id].ConversionFailed {
			t.Fatalf("transform %s = %+v, want %q", id, vals[id], exp)
		}
	}
}

func TestQuickCalculationsParentRankMoMYoYMovingAvgAndSnapshot(t *testing.T) {
	rows := []Record{
		{Number: 1, Values: map[string]Value{"C1": {Text: "华东"}, "C2": {Text: "2025-01"}, "C3": {Text: "100", Numeric: true}}},
		{Number: 2, Values: map[string]Value{"C1": {Text: "华东"}, "C2": {Text: "2025-02"}, "C3": {Text: "200", Numeric: true}}},
		{Number: 3, Values: map[string]Value{"C1": {Text: "华东"}, "C2": {Text: "2026-01"}, "C3": {Text: "150", Numeric: true}}},
		{Number: 4, Values: map[string]Value{"C1": {Text: "华东"}, "C2": {Text: "2026-02"}, "C3": {Text: "150", Numeric: true}}},
		{Number: 5, Values: map[string]Value{"C1": {Text: "华北"}, "C2": {Text: "2026-01"}, "C3": {Text: "50", Numeric: true}}},
	}
	q := Query{
		Source:    "wb:bi",
		Rows:      []string{"C1", "C2"},
		Sort:      "label_asc",
		Precision: 2,
		Metrics: []Metric{
			{Field: "C3", Aggregate: "sum", Comparison: "percent_parent"},
			{Field: "C3", Aggregate: "sum", Comparison: "rank"},
			{Field: "C3", Aggregate: "sum", Comparison: "dense_rank"},
			{Field: "C3", Aggregate: "sum", Comparison: "diff_prev"},
			{Field: "C3", Aggregate: "sum", Comparison: "pct_change_prev"},
			{Field: "C3", Aggregate: "sum", Comparison: "yoy_pct"},
		},
	}
	res, err := Run(t.Context(), q, biSampleFields(), testScan(rows), nil)
	if err != nil {
		t.Fatal(err)
	}
	// Rows sorted by [C1, C2]:
	// 0: 华东 2025-01 (100)  | parent=600 -> 1/6
	// 1: 华东 2025-02 (200)  | parent=600 -> 1/3 | rank=1, dense=1 | diff=+100, mom=+100%
	// 2: 华东 2026-01 (150)  | parent=600 -> 1/4 | rank=2, dense=2 | yoy vs 2025-01(100) = +50% = 0.5
	// 3: 华东 2026-02 (150)  | parent=600 -> 1/4 | rank=2, dense=2 | yoy vs 2025-02(200) = -25% = -0.25
	// 4: 华北 2026-01 (50)   | parent=50  -> 1   | rank=5, dense=4 | yoy: no 华北 2025-01 -> no_previous!
	assertComparison(t, res.Rows[0].MetricTotals[0], "1/6")
	assertComparison(t, res.Rows[4].MetricTotals[0], "1")
	// Ties in rank vs dense_rank: values [200, 150, 150, 100, 50] -> rank [1, 2, 2, 4, 5], dense [1, 2, 2, 3, 4]
	assertComparison(t, res.Rows[1].MetricTotals[1], "1")
	assertComparison(t, res.Rows[2].MetricTotals[1], "2")
	assertComparison(t, res.Rows[3].MetricTotals[1], "2")
	assertComparison(t, res.Rows[0].MetricTotals[1], "4")
	assertComparison(t, res.Rows[4].MetricTotals[1], "5")
	assertComparison(t, res.Rows[0].MetricTotals[2], "3")
	assertComparison(t, res.Rows[4].MetricTotals[2], "4")
	// MoM
	if res.Rows[0].MetricTotals[3].Comparison.Status != "no_previous" {
		t.Fatalf("first row diff_prev status = %+v", res.Rows[0].MetricTotals[3].Comparison)
	}
	assertComparison(t, res.Rows[1].MetricTotals[3], "100")
	assertComparison(t, res.Rows[1].MetricTotals[4], "1")
	// YoY with multi-dim prefix isolation
	assertComparison(t, res.Rows[2].MetricTotals[5], "0.5")
	assertComparison(t, res.Rows[3].MetricTotals[5], "-0.25")
	if res.Rows[4].MetricTotals[5].Comparison.Status != "no_previous" {
		t.Fatalf("华北 2026-01 should not match 华东 2025-01: %+v", res.Rows[4].MetricTotals[5].Comparison)
	}
	// Snapshot compatibility for new statuses (no_previous, not_applicable)
	metric, projected, err := ProjectSnapshotMetric(q, res, 5)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	snap := ComparisonSnapshot{
		Version: 1, ID: "1234567890abcdef1234567890abcdef", Name: "同比快照",
		Created: now, AnalysisAt: now, WorkbookKey: "wbk", Book: "b", File: "f.xlsx",
		Query: q, Fields: biSampleFields(), MetricIndex: 5, Metric: metric, Result: projected,
	}
	if err := ValidateComparisonSnapshot(snap); err != nil {
		t.Fatalf("ValidateComparisonSnapshot rejected new comparison statuses: %v", err)
	}
	// Moving average (window=2)
	qMA := Query{
		Source: "wb:bi", Rows: []string{"C2"}, Sort: "label_asc", Precision: 2,
		Metrics: []Metric{{Field: "C3", Aggregate: "sum", Comparison: "moving_avg", ComparisonWindow: 2}},
	}
	maRes, err := Run(t.Context(), qMA, biSampleFields(), testScan(rows[:4]), nil)
	if err != nil {
		t.Fatal(err)
	}
	// [100, 200, 150, 150] -> trailing 2-period MA: [100, 150, 175, 150]
	for i, want := range []string{"100", "150", "175", "150"} {
		assertComparison(t, maRes.Rows[i].Total, want)
	}
}

func TestHavingFilterLogicOrSortMetricAndColumnSort(t *testing.T) {
	rows := []Record{
		{Number: 1, Values: map[string]Value{"C1": {Text: "A"}, "C2": {Text: "Q1"}, "C3": {Text: "10", Numeric: true}, "C4": {Text: "50", Numeric: true}}},
		{Number: 2, Values: map[string]Value{"C1": {Text: "A"}, "C2": {Text: "Q2"}, "C3": {Text: "20", Numeric: true}, "C4": {Text: "40", Numeric: true}}},
		{Number: 3, Values: map[string]Value{"C1": {Text: "B"}, "C2": {Text: "Q1"}, "C3": {Text: "100", Numeric: true}, "C4": {Text: "10", Numeric: true}}},
		{Number: 4, Values: map[string]Value{"C1": {Text: "B"}, "C2": {Text: "Q2"}, "C3": {Text: "50", Numeric: true}, "C4": {Text: "20", Numeric: true}}},
		{Number: 5, Values: map[string]Value{"C1": {Text: "C"}, "C2": {Text: "Q1"}, "C3": {Text: "5", Numeric: true}, "C4": {Text: "1", Numeric: true}}},
	}
	// OR filter keeping A or B (excludes C), HAVING M0 >= 50 (excludes A with sum 30, keeps B with sum 150),
	// SortMetric=1, ColumnSort=value_desc (for B on M1: Q2=20 > Q1=10)
	q := Query{
		Source:      "wb:bi",
		Rows:        []string{"C1"},
		Columns:     []string{"C2"},
		Filters:     []Filter{{Field: "C1", Op: "eq", Value: "A"}, {Field: "C1", Op: "eq", Value: "B"}},
		FilterLogic: "or",
		Metrics:     []Metric{{Field: "C3", Aggregate: "sum"}, {Field: "C4", Aggregate: "sum"}},
		Having:      []Filter{{Field: "M0", Op: "gte", Value: "50"}},
		Sort:        "value_desc",
		SortMetric:  1,
		ColumnSort:  "value_desc",
	}
	res, err := Run(t.Context(), q, biSampleFields(), testScan(rows), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rows) != 1 || res.Rows[0].Keys[0] != "B" {
		t.Fatalf("expected only row B after OR+HAVING, got %+v", res.Rows)
	}
	// Grand total must match surviving group B (150, 30), not A+B (180, 120)
	if res.MetricGrand[0].Exact != "150" || res.MetricGrand[1].Exact != "30" {
		t.Fatalf("grand after HAVING = %+v, want [150, 30]", res.MetricGrand)
	}
	// ColumnSort value_desc on SortMetric=1 (C4): Q2=20 comes before Q1=10
	if !reflect.DeepEqual(res.ColumnKeys, []string{"Q2", "Q1"}) {
		t.Fatalf("ColumnKeys = %v, want [Q2 Q1]", res.ColumnKeys)
	}
	// SortMetric=1 across A and B without HAVING: A(C4=90) should rank before B(C4=30) even though B has larger C3!
	q.Having = nil
	res2, err := Run(t.Context(), q, biSampleFields(), testScan(rows), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res2.Rows) != 2 || res2.Rows[0].Keys[0] != "A" || res2.Rows[1].Keys[0] != "B" {
		t.Fatalf("SortMetric=1 ordering wrong: %+v", res2.Rows)
	}
}

func TestWorkspaceVersionSevenPersistenceAndDowngradeRejection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "workspace.json")
	ws := EmptyWorkspace()
	ws.Reports = []Report{
		{
			ID:   "r1",
			Name: "毛利率仪表板报表",
			Query: Query{
				Source:  "wb:Sales",
				Rows:    []string{"C1"},
				Metrics: []Metric{{Aggregate: "formula", Formula: "SUM([C3])/SUM([C4])", Name: "毛利率"}},
			},
		},
	}
	ws.DashboardConfig = &DashboardConfig{
		Linkage: true,
		Widgets: []DashboardWidget{{
			ReportID:      "r1",
			ColSpan:       2,
			ViewMode:      "chart",
			ChartType:     "combo",
			ShowLabels:    true,
			ReferenceLine: &DashboardRefLine{Mode: "fixed", Value: "0.35", Label: "目标线"},
		}},
		Slicers: []DashboardSlicer{{
			ID: "s1", Label: "地区", Source: "wb:Sales", Field: "C1", Mode: "in",
		}},
	}
	if err := SaveWorkspace(path, ws); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadWorkspace(path)
	if err != nil || loaded.Version != 7 || loaded.DashboardConfig == nil || !loaded.DashboardConfig.Linkage {
		t.Fatalf("v7 workspace load failed: %+v err=%v", loaded, err)
	}
	if err := ValidateWorkspace(loaded); err != nil {
		t.Fatal(err)
	}
	for _, version := range []int{1, 2, 3, 4, 5, 6, maxWorkspaceVersion + 1} {
		bad := loaded
		bad.Version = version
		data, _ := json.Marshal(bad)
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadWorkspace(path); err == nil || ValidateWorkspace(bad) == nil {
			t.Fatalf("invalid version %d accepted v7 workspace", version)
		}
		if after, _ := os.ReadFile(path); !bytes.Equal(after, data) {
			t.Fatal("rejected v7 workspace file was overwritten")
		}
	}
}

func TestDashboardScopeIntersectsReportRulesAndDrill(t *testing.T) {
	fields := biSampleFields()
	active := []Filter{{Field: "月份", Op: "eq", Value: "Q1"}}
	filters, err := BindDashboardFilters(active, fields, nil)
	if err != nil || filters[0].Field != "C2" || active[0].Field != "月份" {
		t.Fatal(filters, active, err)
	}
	q := Query{Source: "wb:bi", Rows: []string{"C1"}, Aggregate: "count", FilterLogic: "or",
		Filters: []Filter{{Field: "C1", Op: "eq", Value: "A"}, {Field: "C1", Op: "eq", Value: "B"}}, DashboardFilters: filters}
	scan := testScan([]Record{
		{Number: 2, Values: map[string]Value{"C1": {Text: "A"}, "C2": {Text: "Q1"}}},
		{Number: 3, Values: map[string]Value{"C1": {Text: "B"}, "C2": {Text: "Q2"}}},
		{Number: 4, Values: map[string]Value{"C1": {Text: "C"}, "C2": {Text: "Q1"}}},
	})
	r, err := Run(t.Context(), q, fields, scan, nil)
	if err != nil || r.Included != 1 || r.Grand.Exact != "1" || !reflect.DeepEqual(RequiredFields(q), []string{"C1", "C2"}) {
		t.Fatal(r, err)
	}
	d, err := Drill(t.Context(), q, fields, []string{"A"}, "", 0, 20, scan)
	if err != nil || len(d.Rows) != 1 || d.Rows[0].Row != 2 {
		t.Fatal(d, err)
	}
	fields[3].Name = "月份"
	if _, err := BindDashboardFilters(active, fields, nil); err == nil {
		t.Fatal("duplicate source headers were silently bound")
	}
}

func TestExpressionIntegerArgumentsPreserveSourceStates(t *testing.T) {
	values := map[string]Value{"C1": {MissingCache: true}}
	for _, src := range []string{"ROUND(1, [C1])", "LEFT('abc', [C1])", "MID('abc', 2, [C1])"} {
		expr, err := CompileRowExpr(src, nil)
		if err != nil || !expr.EvalRow(values).MissingCache {
			t.Fatal(src, err)
		}
	}
	for _, tc := range []struct {
		src, text string
		failed    bool
	}{
		{"MID('甲乙丙', 2, 9223372036854775807)", "乙丙", false},
		{"ROUND(1, 18446744073709551616)", "", true},
	} {
		expr, err := CompileRowExpr(tc.src, nil)
		if err != nil {
			t.Fatal(err)
		}
		got := expr.EvalRow(nil)
		if got.Text != tc.text || got.ConversionFailed != tc.failed {
			t.Fatal(tc.src, got)
		}
	}
}

func TestStandardDeviationRetainsTinyNonzeroResult(t *testing.T) {
	q := Query{Source: "wb:bi", Value: "C3", Aggregate: "stddev"}
	rows := []Record{{Number: 1, Values: map[string]Value{"C3": {Text: "0", Numeric: true}}},
		{Number: 2, Values: map[string]Value{"C3": {Text: "1e-308", Numeric: true}}}}
	r, err := Run(t.Context(), q, biSampleFields(), testScan(rows), nil)
	if err != nil {
		t.Fatal(err)
	}
	v, ok := new(big.Rat).SetString(r.Grand.Exact)
	if !ok || v.Sign() <= 0 {
		t.Fatal(r.Grand)
	}
}

func TestFormulaParentShareOnSparseCrossTab(t *testing.T) {
	q := Query{Source: "wb:bi", Rows: []string{"C1", "C2"}, Columns: []string{"C5"}, Sort: "label_asc", Metrics: []Metric{{Aggregate: "formula", Formula: "SUM([C3])", Comparison: "percent_parent"}}}
	rows := []Record{
		{Values: map[string]Value{"C1": {Text: "A"}, "C2": {Text: "a"}, "C5": {Text: "X"}, "C3": {Text: "2", Numeric: true}}},
		{Values: map[string]Value{"C1": {Text: "B"}, "C2": {Text: "b"}, "C5": {Text: "Y"}, "C3": {Text: "3", Numeric: true}}},
	}
	result, err := Run(t.Context(), q, biSampleFields(), testScan(rows), nil)
	if err != nil {
		t.Fatal(err)
	}
	if cell := result.Rows[0].Values[1]; cell.Comparison == nil || cell.Comparison.Status != "empty" {
		t.Fatal(cell)
	}
	assertComparison(t, result.Rows[0].Values[0], "1")
}

func TestTopOtherExactAccumulatorRollupAndLiteralOtherCollisionSafety(t *testing.T) {
	// Include a literal source category named "其他" to verify zero collision
	// with the synthetic rolled-up Other bucket.
	rows := []Record{
		{Number: 2, Values: map[string]Value{"C1": {Text: "其他"}, "C3": {Text: "100", Numeric: true}, "C5": {Text: "Q1"}}},
		{Number: 3, Values: map[string]Value{"C1": {Text: "华东"}, "C3": {Text: "80", Numeric: true}, "C5": {Text: "Q1"}}},
		{Number: 4, Values: map[string]Value{"C1": {Text: "华北"}, "C3": {Text: "30", Numeric: true}, "C5": {Text: "Q1"}}},
		{Number: 5, Values: map[string]Value{"C1": {Text: "华南"}, "C3": {Text: "20", Numeric: true}, "C5": {Text: "Q2"}}},
		{Number: 6, Values: map[string]Value{"C1": {Text: "西南"}, "C3": {Text: "10", Numeric: true}, "C5": {Text: "Q2"}}},
	}
	q := Query{
		Source:   "wb:bi",
		Rows:     []string{"C1"},
		Columns:  []string{"C5"},
		Sort:     "value_desc",
		Top:      2,
		TopOther: true,
		Metrics: []Metric{
			{Field: "C3", Aggregate: "sum", Comparison: "percent_grand"},
			{Field: "C3", Aggregate: "average"},
			{Field: "C3", Aggregate: "sum", Comparison: "running_percent"},
			{Field: "C3", Aggregate: "sum", Comparison: "rank"},
		},
	}
	r, err := Run(t.Context(), q, biSampleFields(), testScan(rows), nil)
	if err != nil {
		t.Fatal(err)
	}
	if r.Truncated {
		t.Fatal("TopOther rollup should not mark rows truncated")
	}
	if len(r.Rows) != 3 {
		t.Fatalf("expected 2 kept rows + 1 other row, got %d", len(r.Rows))
	}
	// Row 0 is literal source category "其他" (100), Row 1 is "华东" (80), Row 2 is synthetic Other (30+20+10=60, avg=20).
	if r.Rows[0].IsOther || r.Rows[0].Keys[0] != "其他" || r.Rows[0].MetricTotals[0].Exact != "100" {
		t.Fatalf("literal source row corrupted: %+v", r.Rows[0])
	}
	other := r.Rows[2]
	if !other.IsOther || other.OtherCount != 3 || other.Count != 3 {
		t.Fatalf("other metadata wrong: %+v", other)
	}
	if other.MetricTotals[0].Exact != "60" || other.MetricTotals[1].Exact != "20" {
		t.Fatalf("other exact aggregates wrong: sum=%s avg=%s", other.MetricTotals[0].Exact, other.MetricTotals[1].Exact)
	}
	// Cross-tab buckets for Other: Q1=30, Q2=30.
	if other.MetricValues[0][0].Exact != "30" || other.MetricValues[1][0].Exact != "30" {
		t.Fatalf("other cross-tab wrong: %+v", other.MetricValues)
	}
	// percent_grand of Other = 60/240 = 0.25; running_percent reaches exact 1 (100%).
	assertComparison(t, other.MetricTotals[0], "0.25")
	assertComparison(t, other.MetricTotals[2], "1")
	// Series rank marks Other as not_applicable while kept rows are ranked 1, 2.
	assertComparison(t, r.Rows[0].MetricTotals[3], "1")
	assertComparison(t, r.Rows[1].MetricTotals[3], "2")
	if other.MetricTotals[3].Comparison == nil || other.MetricTotals[3].Comparison.Status != "not_applicable" {
		t.Fatalf("expected not_applicable rank for Other, got %+v", other.MetricTotals[3].Comparison)
	}

	// Snapshot projection, validation, and comparison preserve distinct identity between literal "其他" and IsOther.
	metric, projected, err := ProjectSnapshotMetric(q, r, 0)
	if err != nil {
		t.Fatal(err)
	}
	snap := ComparisonSnapshot{
		Version: 1, ID: "abcdef1234567890abcdef1234567890", Name: "TopOther快照",
		Created: "2026-12-02T00:00:00Z", AnalysisAt: "2026-12-02T00:00:00Z",
		WorkbookKey: "wb", Book: "test.xlsx", File: "test.xlsx",
		Query: q, Fields: biSampleFields(), MetricIndex: 0, Metric: metric, Result: projected,
	}
	if err := ValidateComparisonSnapshot(snap); err != nil {
		t.Fatalf("snapshot with literal 其他 and IsOther failed validation: %v", err)
	}
	cmp, err := CompareSnapshots(snap, snap)
	if err != nil || len(cmp.Rows) != 3 || cmp.Rows[0].IsOther || !cmp.Rows[2].IsOther {
		t.Fatalf("snapshot comparison lost IsOther distinction: %+v err=%v", cmp, err)
	}

	// Pivot export formats Other cleanly with merged count.
	tbl := BuildPivotTable(q, r, biSampleFields())
	if tbl.Rows[0][0] != "其他" || tbl.Rows[2][0] != "其他（3项）" {
		t.Fatalf("unexpected pivot export labels: %q vs %q", tbl.Rows[0][0], tbl.Rows[2][0])
	}

	// Validation rejects invalid TopOther combinations.
	badNoTop := q
	badNoTop.Top = 0
	if err := Validate(badNoTop, biSampleFields()); err == nil {
		t.Fatal("TopOther with Top=0 should fail validation")
	}
	badTree := q
	badTree.Layout = "tree"
	if err := Validate(badTree, biSampleFields()); err == nil {
		t.Fatal("TopOther with tree layout should fail validation")
	}
}

func TestWithinParentRankingAndWorkspaceVersionEight(t *testing.T) {
	rows := []Record{
		{Number: 2, Values: map[string]Value{"C1": {Text: "华东"}, "C2": {Text: "上海"}, "C3": {Text: "300", Numeric: true}}},
		{Number: 3, Values: map[string]Value{"C1": {Text: "华东"}, "C2": {Text: "杭州"}, "C3": {Text: "100", Numeric: true}}},
		{Number: 4, Values: map[string]Value{"C1": {Text: "华东"}, "C2": {Text: "苏州"}, "C3": {Text: "100", Numeric: true}}},
		{Number: 5, Values: map[string]Value{"C1": {Text: "华北"}, "C2": {Text: "北京"}, "C3": {Text: "200", Numeric: true}}},
		{Number: 6, Values: map[string]Value{"C1": {Text: "华北"}, "C2": {Text: "天津"}, "C3": {Text: "50", Numeric: true}}},
	}
	q := Query{
		Source: "wb:bi",
		Rows:   []string{"C1", "C2"},
		Sort:   "label_asc",
		Metrics: []Metric{
			{Field: "C3", Aggregate: "sum", Comparison: "rank_parent"},
			{Field: "C3", Aggregate: "sum", Comparison: "rank_parent_asc"},
		},
	}
	r, err := Run(t.Context(), q, biSampleFields(), testScan(rows), nil)
	if err != nil {
		t.Fatal(err)
	}
	// Label-sorted order: 华东/上海(300), 华东/杭州(100), 华东/苏州(100), 华北/北京(200), 华北/天津(50).
	byKey := map[string]ResultRow{}
	for _, row := range r.Rows {
		byKey[row.Keys[0]+"/"+row.Keys[1]] = row
	}
	// Descending within parent: 华东 -> 上海=1, 杭州=2, 苏州=2; 华北 -> 北京=1, 天津=2.
	assertComparison(t, byKey["华东/上海"].MetricTotals[0], "1")
	assertComparison(t, byKey["华东/杭州"].MetricTotals[0], "2")
	assertComparison(t, byKey["华东/苏州"].MetricTotals[0], "2")
	assertComparison(t, byKey["华北/北京"].MetricTotals[0], "1")
	assertComparison(t, byKey["华北/天津"].MetricTotals[0], "2")
	// Ascending within parent: 华东 -> 杭州=1, 苏州=1, 上海=3; 华北 -> 天津=1, 北京=2.
	assertComparison(t, byKey["华东/杭州"].MetricTotals[1], "1")
	assertComparison(t, byKey["华东/苏州"].MetricTotals[1], "1")
	assertComparison(t, byKey["华东/上海"].MetricTotals[1], "3")
	assertComparison(t, byKey["华北/天津"].MetricTotals[1], "1")
	assertComparison(t, byKey["华北/北京"].MetricTotals[1], "2")

	// Workspace v8 persistence and downgrade rejection.
	path := filepath.Join(t.TempDir(), "ws-v8.json")
	ws := EmptyWorkspace()
	ws.Reports = []Report{{ID: "r8", Name: "组内排名", Query: q, Updated: "2026-12-02T00:00:00Z"}}
	if err := SaveWorkspace(path, ws); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadWorkspace(path)
	if err != nil || loaded.Version != 8 {
		t.Fatalf("expected v8 workspace, got %+v err=%v", loaded, err)
	}
	for _, badVer := range []int{1, 2, 3, 4, 5, 6, 7, maxWorkspaceVersion + 1} {
		bad := loaded
		bad.Version = badVer
		if err := ValidateWorkspace(bad); err == nil {
			t.Fatalf("v8 workspace accepted invalid version %d", badVer)
		}
	}
}
