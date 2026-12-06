package printing

import (
	"context"
	"testing"
)

func TestAuditR3FitToPageNeverMagnifiesAbove100Percent(t *testing.T) {
	source, _, _, _ := fixture(t, table(2, 2, ""), `<definedName name="_xlnm.Print_Area" localSheetId="0">'Data'!$A$1:$B$2</definedName>`)
	o := options("600pt", "800pt")
	o.ScalePercent = ""
	o.Fit = &Fit{Width: 1, Height: 1}
	plan, err := New(context.Background(), source, o)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Summary().Scale.Percent != "100.000000" {
		t.Fatalf("Fit-to-page magnified narrow sheet above 100%%: got %s", plan.Summary().Scale.Percent)
	}
}
