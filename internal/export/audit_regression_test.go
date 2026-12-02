package export

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"excellens/internal/workbook"
)

func TestExportAuditRegressions(t *testing.T) {
	// 1. Filtered selection cannot export raw formulas.
	wb := &workbook.Workbook{Format: "xlsx"}
	sel := Selection{
		Sheet:    workbook.SheetMeta{Name: "Data"},
		Filtered: true,
		FirstRow: 1, LastRow: 2, FirstCol: 1, LastCol: 1,
	}
	var out bytes.Buffer
	if err := Write(context.Background(), &out, wb, []Selection{sel}, Options{Format: "xlsx", Mode: "formula"}, nil); err == nil {
		t.Fatal("filtered formula export unexpectedly succeeded")
	}

	// 2. isNumeric rejects non-finite and non-decimal Go strconv.ParseFloat forms while keeping -1e-400.
	for _, bad := range []string{"NaN", "nan", "+Inf", "-Inf", "Infinity", "0x1p2", "1_000", "=1+1", ""} {
		if isNumeric(bad) {
			t.Errorf("isNumeric(%q) = true, want false", bad)
		}
	}
	for _, good := range []string{"0", "-1234.50", "-1e-400", ".5", "5.", "+1.2E+3"} {
		if !isNumeric(good) {
			t.Errorf("isNumeric(%q) = false, want true", good)
		}
	}

	// 3. Sheet name sanitization and case-insensitive deduplication.
	names := uniqueXLSXSheetNames([]Selection{
		{Sheet: workbook.SheetMeta{Name: "'bad:name[1]/\\?*'"}},
		{Sheet: workbook.SheetMeta{Name: "BAD_NAME_1_____"}},
		{Sheet: workbook.SheetMeta{Name: strings.Repeat("表", 40)}},
		{Sheet: workbook.SheetMeta{Name: ""}},
	})
	if names[0] != "bad_name_1_____" {
		t.Fatalf("sanitized name[0] = %q", names[0])
	}
	if names[1] != "BAD_NAME_1______2" {
		t.Fatalf("deduplicated name[1] = %q", names[1])
	}
	if len([]rune(names[2])) > 31 {
		t.Fatalf("name[2] exceeded 31 units: %q", names[2])
	}
	if names[3] != "Sheet4" {
		t.Fatalf("blank fallback name[3] = %q", names[3])
	}
}
