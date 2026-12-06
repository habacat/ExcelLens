package conditional

import (
	"testing"
)

func TestAuditR3CollectDiskPlansEnumeratesMultiColumnRelativeRule(t *testing.T) {
	expr, _, notice := CompileExpression("COUNTIF(A$1:A$50000, A1)>1", "Sheet1", func(string) (Reference, string) {
		return Reference{}, "unknown"
	})
	if notice != "" || expr == nil {
		t.Fatalf("CompileExpression failed: %s", notice)
	}
	plans := CollectDiskPlans([]RulePlanInput{{
		AnchorRow: 1,
		AnchorCol: 1,
		Ranges:    []Area{{Row: 1, Col: 1, EndRow: 50000, EndCol: 3}},
		Exprs:     []*Expression[EvalValue]{expr},
	}})
	if len(plans) != 3 {
		t.Fatalf("expected 3 column disk plans for A1:C50000 relative COUNTIF, got %d: %+v", len(plans), plans)
	}

	// Absolute column reference ($A$1:$A$50000) across full 16,384-column row range must short-circuit to 1 plan.
	absExpr, _, notice := CompileExpression("COUNTIF($A$1:$A$50000, A1)>1", "Sheet1", func(string) (Reference, string) {
		return Reference{}, "unknown"
	})
	if notice != "" || absExpr == nil {
		t.Fatalf("CompileExpression abs failed: %s", notice)
	}
	absPlans := CollectDiskPlans([]RulePlanInput{{
		AnchorRow: 1,
		AnchorCol: 1,
		Ranges:    []Area{{Row: 1, Col: 1, EndRow: 50000, EndCol: 16384}},
		Exprs:     []*Expression[EvalValue]{absExpr},
	}})
	if len(absPlans) != 1 {
		t.Fatalf("expected 1 deduplicated disk plan for absolute column rule, got %d", len(absPlans))
	}
}
