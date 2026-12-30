package workbook

import (
	"bytes"
	"context"
	"encoding/binary"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func biffConditionalFixtureHeader(id, count uint16) []byte {
	// B2:B3, zero-based, both bounding box and SqRefU.
	var v []byte
	for _, n := range []uint16{count, id << 1, 1, 2, 1, 1, 1, 1, 2, 1, 1} {
		v = binary.LittleEndian.AppendUint16(v, n)
	}
	return v
}

func TestConditionalBIFFRuleExtensionOrderColorAndSource(t *testing.T) {
	isolateTestStorage(t)
	file := filepath.Join(t.TempDir(), "conditional.xls")
	// The first fallback is a relative reference to the numeric source cell.
	// Its extension changes the priority and replaces a palette approximation.
	fill := []byte{0xff, 0xff, 0x3b, 0xa0, 2, 0x80, 0, 0, 0x40, 5}
	formula := []byte{0x4c, 0, 0, 0, 0xc0, 0x1e, 1, 0, 0x0d}
	first := append(append([]byte{2, 0, byte(len(formula)), 0, 0, 0}, fill...), formula...)
	second := append(append([]byte{1, 5, 3, 0, 0, 0}, fill...), 0x1e, 2, 0)
	head := biffConditionalFixtureHeader(1, 2)
	extension := func(at, priority, op, template byte, color []byte) []byte {
		b := append([]byte{0x7b, 8, 1, 0}, head[4:12]...)
		b = append(b, 0, 0, 0, 0, 1, 0, at, 0, op, template, priority, 0, 3, 1, 38, 0, 0, 0)
		b = append(b, fill...)
		b = append(b, 0, 0, 255, 255, 0, 0, 1, 0, 5, 0, 20, 0, 2, 0, 0, 0)
		b = append(b, color...)
		b = append(b, 255, 0, 0, 0, 0, 0, 0, 0, 0, 16)
		return xlsRecord(biffCFEx, append(b, make([]byte, 16)...))
	}
	writeBIFF8Fixture(t, file, xlsRecord(biffCondFmt, head), xlsRecord(biffCF, first), xlsRecord(biffCF, second), extension(0, 2, 0, 1, []byte{1, 2, 3}), extension(1, 1, 5, 0, []byte{120, 86, 52}))
	before, _ := os.ReadFile(file)
	for pass := 0; pass < 2; pass++ {
		w, err := OpenWorkbook(file)
		if err != nil {
			t.Fatal(err)
		}
		meta := w.Sheets[0]
		idx, err := w.BuildIndex(meta, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := w.ReadRowsByNumbersWithOptionsContext(context.Background(), idx, []int{3, 2, 1}, 1, 2, RowReadOptions{ConditionalFormats: true, IncludeFormula: true})
		if err != nil {
			t.Fatal(err)
		}
		cells := xlsbTestCells(rows)
		if cells["A2"].Conditional != nil || cells["B1"].Conditional != nil || cells["A2"].Raw != "000000123456789" || !cells["B3"].HasFormula {
			t.Fatal("source changed or unrelated cells highlighted", cells)
		}
		for _, ref := range []string{"B2", "B3"} {
			c := cells[ref]
			v := c.Conditional
			if c.Raw != "1234.5" || v == nil || v.Notice != "" || v.Matched != 1 || v.Priorities[0] != 1 || v.Style.Background == nil || *v.Style.Background != "#785634" {
				t.Fatalf("%s: %+v %+v", ref, c, v)
			}
		}
		r := conditionalRead{ctx: context.Background(), w: w, dependencyBytes: 4096}
		c, err := r.readForeignPrefix(meta, 3, 2)
		if err != nil || c.Raw != "1234.5" {
			t.Fatalf("prefix %+v %v", c, err)
		}
		r.dependencyBytes = 3
		if _, err := r.readForeignPrefix(meta, 3, 2); err == nil {
			t.Fatal("short source treated as a blank")
		}
	}
	if after, _ := os.ReadFile(file); !bytes.Equal(before, after) {
		t.Fatal("source bytes modified")
	}
}

func TestConditionalBIFF12GraphicOnLegacyWorksheet(t *testing.T) {
	head := biffConditionalFixtureHeader(1, 1)
	hdr := append([]byte{0x79, 8, 1, 0}, head[4:12]...)
	hdr = append(hdr, head...)
	data := make([]byte, 48)
	data[0], data[1], data[12], data[26], data[27], data[29], data[31] = 0x7a, 8, 6, 1, 1, 4, 16
	data = append(data, 52, 0, 0, 3, 2, 5) // reversed flags, icon only
	for i, x := range []float64{0, 1234.5, 2000} {
		data = append(data, 1, 0, 0)
		data = binary.LittleEndian.AppendUint64(data, math.Float64bits(x))
		gte := byte(1)
		if i == 1 {
			gte = 0
		}
		data = append(data, gte, 0, 0, 0, 0)
	}
	w, meta, idx, _ := biffCatalogueFixture(t, xlsRecord(biffCondFmt12, hdr), xlsRecord(biffCF12, data))
	f, err := w.SourceConditionalFormats(context.Background(), meta, idx)
	if err != nil {
		t.Fatal(err)
	}
	v := evaluateConditional(t, f, 2, 2, CellData{Raw: "1234.5"}, nil)
	if v == nil || v.Notice != "" || !v.HideValue || v.Icon == nil || v.Icon.Set != "3Flags" || v.Icon.Index != 2 {
		t.Fatal("strict/reversed icon", v)
	}
	for i := 0; i < len(data)-48; i++ {
		g := w.biffCFGraphic("iconSet", data[48:48+i], conditionalGroup{})
		if !g.invalid {
			t.Fatalf("accepted truncated icon at %d", i)
		}
	}
}

func TestConditionalBIFFMalformedRulesDoNotChangeValueReads(t *testing.T) {
	w, m, idx, _ := biffCatalogueFixture(t, xlsRecord(biffCondFmt, biffConditionalFixtureHeader(1, 1)), xlsRecord(biffCF, []byte{1, 5, 255, 255, 0, 0, 0, 0, 0, 0, 0, 0}))
	if _, err := w.SourceConditionalFormats(context.Background(), m, idx); err == nil {
		t.Fatal("truncated rule accepted")
	}
	for _, enabled := range []bool{false, true} {
		rows, err := w.ReadRowsByNumbersWithOptionsContext(context.Background(), idx, []int{2}, 2, 2, RowReadOptions{ConditionalFormats: enabled})
		if err != nil {
			t.Fatal(err)
		}
		c := xlsbTestCells(rows)["B2"]
		if c.Raw != "1234.5" || !enabled && c.Conditional != nil || enabled && (c.Conditional == nil || !strings.Contains(c.Conditional.Notice, "截断")) {
			t.Fatal(c)
		}
	}
}
