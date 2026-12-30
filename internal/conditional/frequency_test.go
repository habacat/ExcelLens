package conditional

import (
	"context"
	"strings"
	"testing"

	"excellens/internal/formats"
)

// Expected matches from Excel DisplayFormat on paired duplicate/unique rules.
// A zero match (escaped wildcard) qualifies for neither rule.
func TestFrequencyNativeComparisons(t *testing.T) {
	text := func(s string) CellOperand { return CellOperand{Type: "s", Raw: s} }
	num := func(s string) CellOperand { return CellOperand{Raw: s} }
	b := CellOperand{Type: "b", Raw: "1"}
	na := CellOperand{Type: "e", Raw: "#N/A"}
	for _, tc := range []struct {
		name string
		data []CellOperand
		want string // D duplicate, U unique, - neither
	}{
		{"blanks", []CellOperand{{}, {}, text(""), num("0"), text(" ")}, "--DUU"},
		{"number", []CellOperand{num("1"), text("001"), text("2.00"), text("2"), text("3E0"), num("3")}, "DDDDDD"},
		{"percent and groups", []CellOperand{text("50%"), text("0.5"), text("1,000"), num("1000")}, "DDDD"},
		{"types", []CellOperand{b, num("1"), text("TRUE"), na, text("#N/A")}, "UUUUU"},
		{"errors", []CellOperand{na, na, b, b}, "DDDD"},
		{"text", []CellOperand{text(">2"), num("3"), num("4"), text("ABC"), text("abc"), text("abc ")}, "UUUDDU"},
		{"wildcards", []CellOperand{text("a*"), text("abcd"), text("a?"), text("ab"), text("?"), text("*"), text("hello"), text("~*")}, "DUDUDDUU"},
		{"escaped", []CellOperand{text("~*"), text("~*"), text("hi")}, "--U"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := NewEngine(context.Background(), false)
			var cache FrequencyCache
			reads := 0
			e.RangeResolver = func(r1, c1, r2, c2 int) (RangeData, string, error) {
				reads++
				var data RangeData
				for i, cell := range tc.data {
					if cell == (CellOperand{}) {
						data.BlankCount++
					} else {
						data.Cells = append(data.Cells, RangeCell{Row: 1, Col: i + 1, Cell: cell})
					}
				}
				return data, "", nil
			}
			areas := []Area{{Row: 1, Col: 1, EndRow: 1, EndCol: len(tc.data)}}
			for i, cell := range tc.data {
				e.ResetCell(1, i+1, cell, nil)
				for _, kind := range []byte{'D', 'U'} {
					got, notice, err := cache.Match(e, 0, areas, kind == 'U')
					if err != nil || notice != "" || got != (tc.want[i] == kind) {
						t.Errorf("cell %d %c: got %t, want %c, notice %q, err %v", i+1, kind, got, tc.want[i], notice, err)
					}
				}
			}
			if reads != 1 {
				t.Fatalf("same range read %d times", reads)
			}
		})
	}
}

func TestFrequencyNeverCachesIncompleteCounts(t *testing.T) {
	e := NewEngine(context.Background(), false)
	var cache FrequencyCache
	cell := CellOperand{Raw: "1"}
	e.ResetCell(1, 1, cell, nil)
	areas := []Area{{Row: 1, Col: 1, EndRow: 1, EndCol: 2}}
	other := CellOperand{CacheMissing: true}
	e.RangeResolver = func(int, int, int, int) (RangeData, string, error) {
		return RangeData{Cells: []RangeCell{{1, 1, cell}, {1, 2, other}}}, "", nil
	}
	if hit, notice, err := cache.Match(e, 0, areas, true); err != nil || hit || !strings.Contains(notice, "计算结果") {
		t.Fatal("missing cache reported unique", hit, notice, err)
	}
	other = cell
	if hit, notice, err := cache.Match(e, 0, areas, false); err != nil || !hit || notice != "" {
		t.Fatal("incomplete counts survived retry", hit, notice, err)
	}
	areas[0].EndRow = formats.ExcelRows
	e.RangeResolver = nil
	if hit, notice, err := cache.Match(e, 1, areas, true); err != nil || hit || !strings.Contains(notice, "容量") {
		t.Fatal("unread rows reported unique", hit, notice, err)
	}
}
