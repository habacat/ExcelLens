package analysis

import (
	"strings"
	"testing"
)

func TestReplaceTransformRejectsUnboundedExpansion(t *testing.T) {
	vals := map[string]Value{
		"C1": {Text: strings.Repeat("a", 4096), Textual: true},
	}
	step := Transform{
		ID:     "D_big",
		Source: "C1",
		Op:     "replace",
		Arg:    "a=>" + strings.Repeat("x", 1024),
	}
	ApplyTransforms(vals, []Transform{step})
	got := vals["D_big"]
	if !got.ConversionFailed {
		t.Fatalf("unbounded replace expansion did not fail cleanly: len=%d", len(got.Text))
	}
	if got.Text != vals["C1"].Text {
		t.Fatalf("failed replace did not preserve original text")
	}
}
