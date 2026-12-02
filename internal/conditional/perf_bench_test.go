package conditional

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
)

func compileTestExpr(tb testing.TB, formula string) *Expression[EvalValue] {
	tb.Helper()
	expr, _, notice := CompileExpression(formula, "Sheet1", func(string) (Reference, string) {
		return Reference{}, "unknown"
	})
	if notice != "" || expr == nil {
		tb.Fatalf("compile %q failed: %s", formula, notice)
	}
	return expr
}

func BenchmarkBuildConditionalStats200K(b *testing.B) {
	const (
		numRows  = 200_000
		distinct = 10_000
	)
	ranges := []Area{{Row: 2, Col: 6, EndRow: numRows + 1, EndCol: 7}}
	exprCount := compileTestExpr(b, "COUNTIF($A:$A,$A2)=20")
	exprSum := compileTestExpr(b, "SUMIF($A:$A,$A2,$C:$C)=40")
	plans := CollectDiskPlans([]RulePlanInput{
		{AnchorRow: 2, AnchorCol: 6, Ranges: ranges, Exprs: []*Expression[EvalValue]{exprCount}},
		{AnchorRow: 2, AnchorCol: 7, Ranges: ranges, Exprs: []*Expression[EvalValue]{exprSum}},
	})
	if len(plans) != 2 {
		b.Fatalf("expected 2 disk plans, got %d", len(plans))
	}
	keys := make([]string, distinct)
	for i := range keys {
		keys[i] = fmt.Sprintf("K%06d", i)
	}
	dir := b.TempDir()
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()
	for iter := 0; iter < b.N; iter++ {
		file := filepath.Join(dir, fmt.Sprintf("g3-%d.db", iter))
		idx, built, err := Build(ctx, file, "bench-g3", len(plans), func(w *Writer) error {
			agg := NewRowAggregator(ctx, w, plans, false)
			for i := 0; i < numRows; i++ {
				if err := agg.Next(i + 2); err != nil {
					return err
				}
				agg.Set(1, CellOperand{Raw: keys[i%distinct], Type: "inlineStr"})
				agg.Set(3, CellOperand{Raw: "2", Type: "n"})
			}
			return agg.Finish()
		}, nil)
		if err != nil || !built {
			b.Fatalf("Build failed: built=%v err=%v", built, err)
		}
		if err := idx.Close(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkBuildToFileConditionalStats200K(b *testing.B) {
	const (
		numRows  = 200_000
		distinct = 10_000
	)
	ranges := []Area{{Row: 2, Col: 6, EndRow: numRows + 1, EndCol: 7}}
	exprCount := compileTestExpr(b, "COUNTIF($A:$A,$A2)=20")
	exprSum := compileTestExpr(b, "SUMIF($A:$A,$A2,$C:$C)=40")
	plans := CollectDiskPlans([]RulePlanInput{
		{AnchorRow: 2, AnchorCol: 6, Ranges: ranges, Exprs: []*Expression[EvalValue]{exprCount}},
		{AnchorRow: 2, AnchorCol: 7, Ranges: ranges, Exprs: []*Expression[EvalValue]{exprSum}},
	})
	keys := make([]string, distinct)
	for i := range keys {
		keys[i] = fmt.Sprintf("K%06d", i)
	}
	dir := b.TempDir()
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()
	for iter := 0; iter < b.N; iter++ {
		file := filepath.Join(dir, fmt.Sprintf("g3-tofile-%d.db", iter))
		built, err := BuildToFile(ctx, file, "bench-g3", len(plans), func(w *Writer) error {
			agg := NewRowAggregator(ctx, w, plans, false)
			for i := 0; i < numRows; i++ {
				if err := agg.Next(i + 2); err != nil {
					return err
				}
				agg.Set(1, CellOperand{Raw: keys[i%distinct], Type: "inlineStr"})
				agg.Set(3, CellOperand{Raw: "2", Type: "n"})
			}
			return agg.Finish()
		}, nil)
		if err != nil || !built {
			b.Fatalf("BuildToFile failed: built=%v err=%v", built, err)
		}
	}
}

func BenchmarkBuildConditionalStats200KFull5Plans(b *testing.B) {
	const (
		numRows  = 200_000
		distinct = 10_000
	)
	ranges := []Area{{Row: 2, Col: 6, EndRow: numRows + 1, EndCol: 10}}
	formulas := []string{
		"COUNTIF($A:$A,$A2)=20",
		"SUMIF($A:$A,$A2,$C:$C)=40",
		"COUNTIFS($A:$A,$A2,$B:$B,$B2)=10",
		"SUMIFS($C:$C,$A:$A,$A2,$B:$B,$B2)=20",
		"MATCH($A2,$A:$A,0)=MOD(ROW()-2,10000)+2",
	}
	inputs := make([]RulePlanInput, len(formulas))
	for i, f := range formulas {
		inputs[i] = RulePlanInput{
			AnchorRow: 2,
			AnchorCol: 6 + i,
			Ranges:    ranges,
			Exprs:     []*Expression[EvalValue]{compileTestExpr(b, f)},
		}
	}
	plans := CollectDiskPlans(inputs)
	if len(plans) != 5 {
		b.Fatalf("expected 5 disk plans, got %d", len(plans))
	}
	keys := make([]string, distinct)
	for i := range keys {
		keys[i] = fmt.Sprintf("K%06d", i)
	}
	bVals := [2]string{"0", "1"}
	dir := b.TempDir()
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()
	for iter := 0; iter < b.N; iter++ {
		file := filepath.Join(dir, fmt.Sprintf("full5-%d.db", iter))
		idx, built, err := Build(ctx, file, "bench-full5", len(plans), func(w *Writer) error {
			agg := NewRowAggregator(ctx, w, plans, false)
			for i := 0; i < numRows; i++ {
				if err := agg.Next(i + 2); err != nil {
					return err
				}
				agg.Set(1, CellOperand{Raw: keys[i%distinct], Type: "inlineStr"})
				agg.Set(2, CellOperand{Raw: bVals[(i/distinct)%2], Type: "n"})
				agg.Set(3, CellOperand{Raw: "2", Type: "n"})
			}
			return agg.Finish()
		}, nil)
		if err != nil || !built {
			b.Fatalf("Build failed: built=%v err=%v", built, err)
		}
		if err := idx.Close(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkViewportEvalSumIfCountIf(b *testing.B) {
	const (
		numRows  = 20_000
		distinct = 1_000
	)
	ranges := []Area{{Row: 2, Col: 6, EndRow: numRows + 1, EndCol: 7}}
	exprCount := compileTestExpr(b, "COUNTIF($A:$A,$A2)=20")
	exprSum := compileTestExpr(b, "SUMIF($A:$A,$A2,$C:$C)=40")
	plans := CollectDiskPlans([]RulePlanInput{
		{AnchorRow: 2, AnchorCol: 6, Ranges: ranges, Exprs: []*Expression[EvalValue]{exprCount}},
		{AnchorRow: 2, AnchorCol: 7, Ranges: ranges, Exprs: []*Expression[EvalValue]{exprSum}},
	})
	keys := make([]string, distinct)
	for i := range keys {
		keys[i] = fmt.Sprintf("K%06d", i)
	}
	ctx := context.Background()
	file := filepath.Join(b.TempDir(), "viewport.db")
	idx, _, err := Build(ctx, file, "bench-vp", len(plans), func(w *Writer) error {
		agg := NewRowAggregator(ctx, w, plans, false)
		for i := 0; i < numRows; i++ {
			if err := agg.Next(i + 2); err != nil {
				return err
			}
			agg.Set(1, CellOperand{Raw: keys[i%distinct], Type: "inlineStr"})
			agg.Set(3, CellOperand{Raw: "2", Type: "n"})
		}
		return agg.Finish()
	}, nil)
	if err != nil {
		b.Fatal(err)
	}
	defer idx.Close()

	eng := NewEngine(ctx, false)
	qCount, _ := AnalyzeStatQuery(exprCount.Args[0], 2, 6, ranges, 2, 6)
	qSum, _ := AnalyzeStatQuery(exprSum.Args[0], 2, 7, ranges, 2, 7)
	eng.StatHandler = func(node *Expression[EvalValue], anchorRow, anchorCol int, r []Area) (EvalValue, string, bool, error, bool) {
		var id int
		var q StatQuery
		if node == exprCount.Args[0] {
			id, q = 0, qCount
		} else {
			id, q = 1, qSum
		}
		v, notice, err := eng.Eval(q.Terms[0], anchorRow, anchorCol, r)
		if notice != "" || err != nil {
			return EvalValue{}, notice, false, err, true
		}
		lk, ok := LookupKey(v, false)
		if !ok {
			return EvalValue{}, "", false, nil, false
		}
		res, err := idx.Lookup(id, Tuple([]string{lk}), false)
		if err != nil {
			return EvalValue{}, err.Error(), false, nil, false
		}
		if id == 0 {
			return IntValue(int64(res.Count)), "", false, nil, true
		}
		return SumResult(res.Number), "", false, nil, true
	}
	resolver := func(row, col int) (CellOperand, bool, error) {
		if col == 1 {
			return CellOperand{Raw: keys[(row-2)%distinct], Type: "inlineStr"}, true, nil
		}
		return CellOperand{Raw: "2", Type: "n"}, true, nil
	}

	b.ReportAllocs()
	b.ResetTimer()
	for iter := 0; iter < b.N; iter++ {
		for row := 2; row < 102; row++ {
			eng.ResetBudget()
			eng.ResetCell(row, 6, CellOperand{}, resolver)
			v1, notice, err := eng.Eval(exprCount, 2, 6, ranges)
			if err != nil || notice != "" || !v1.Boolean {
				b.Fatalf("count row %d: v=%+v notice=%q err=%v", row, v1, notice, err)
			}
			eng.ResetCell(row, 7, CellOperand{}, resolver)
			v2, notice, err := eng.Eval(exprSum, 2, 7, ranges)
			if err != nil || notice != "" || !v2.Boolean {
				b.Fatalf("sum row %d: v=%+v notice=%q err=%v", row, v2, notice, err)
			}
		}
	}
}

func BenchmarkViewportEvalLookupFloat(b *testing.B) {
	const (
		numRows  = 20_000
		distinct = 1_000
	)
	ranges := []Area{{Row: 2, Col: 6, EndRow: numRows + 1, EndCol: 7}}
	exprCount := compileTestExpr(b, "COUNTIF($A:$A,$A2)=20")
	exprSum := compileTestExpr(b, "SUMIF($A:$A,$A2,$C:$C)=40")
	plans := CollectDiskPlans([]RulePlanInput{
		{AnchorRow: 2, AnchorCol: 6, Ranges: ranges, Exprs: []*Expression[EvalValue]{exprCount}},
		{AnchorRow: 2, AnchorCol: 7, Ranges: ranges, Exprs: []*Expression[EvalValue]{exprSum}},
	})
	keys := make([]string, distinct)
	for i := range keys {
		keys[i] = fmt.Sprintf("K%06d", i)
	}
	ctx := context.Background()
	file := filepath.Join(b.TempDir(), "viewport-float.db")
	idx, _, err := Build(ctx, file, "bench-vp", len(plans), func(w *Writer) error {
		agg := NewRowAggregator(ctx, w, plans, false)
		for i := 0; i < numRows; i++ {
			if err := agg.Next(i + 2); err != nil {
				return err
			}
			agg.Set(1, CellOperand{Raw: keys[i%distinct], Type: "inlineStr"})
			agg.Set(3, CellOperand{Raw: "2", Type: "n"})
		}
		return agg.Finish()
	}, nil)
	if err != nil {
		b.Fatal(err)
	}
	defer idx.Close()

	eng := NewEngine(ctx, false)
	qCount, _ := AnalyzeStatQuery(exprCount.Args[0], 2, 6, ranges, 2, 6)
	qSum, _ := AnalyzeStatQuery(exprSum.Args[0], 2, 7, ranges, 2, 7)
	var keyScratch []byte
	var partsScratch [1]string
	eng.StatHandler = func(node *Expression[EvalValue], anchorRow, anchorCol int, r []Area) (EvalValue, string, bool, error, bool) {
		var id int
		var q StatQuery
		if node == exprCount.Args[0] {
			id, q = 0, qCount
		} else {
			id, q = 1, qSum
		}
		v, notice, err := eng.Eval(q.Terms[0], anchorRow, anchorCol, r)
		if notice != "" || err != nil {
			return EvalValue{}, notice, false, err, true
		}
		lk, ok := LookupKey(v, false)
		if !ok {
			return EvalValue{}, "", false, nil, false
		}
		partsScratch[0] = lk
		keyScratch = AppendTuple(keyScratch[:0], partsScratch[:])
		res, err := idx.LookupFloat(id, keyScratch, false)
		if err != nil {
			return EvalValue{}, err.Error(), false, nil, false
		}
		if id == 0 {
			return IntValue(int64(res.Count)), "", false, nil, true
		}
		return FloatResult(res.Sum), "", false, nil, true
	}
	resolver := func(row, col int) (CellOperand, bool, error) {
		if col == 1 {
			return CellOperand{Raw: keys[(row-2)%distinct], Type: "inlineStr"}, true, nil
		}
		return CellOperand{Raw: "2", Type: "n"}, true, nil
	}

	b.ReportAllocs()
	b.ResetTimer()
	for iter := 0; iter < b.N; iter++ {
		for row := 2; row < 102; row++ {
			eng.ResetBudget()
			eng.ResetCell(row, 6, CellOperand{}, resolver)
			v1, notice, err := eng.Eval(exprCount, 2, 6, ranges)
			if err != nil || notice != "" || !v1.Boolean {
				b.Fatalf("count row %d: v=%+v notice=%q err=%v", row, v1, notice, err)
			}
			eng.ResetCell(row, 7, CellOperand{}, resolver)
			v2, notice, err := eng.Eval(exprSum, 2, 7, ranges)
			if err != nil || notice != "" || !v2.Boolean {
				b.Fatalf("sum row %d: v=%+v notice=%q err=%v", row, v2, notice, err)
			}
		}
	}
}
