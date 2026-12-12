package workbook

import (
	"bytes"
	"encoding/binary"
	"strings"
	"testing"

	"excellens/internal/formats"
)

func TestDenseRowConsumersValidatePastSelectedColumn(t *testing.T) {
	prefix := append(appendDenseRowHeader(nil, 3), 1, 'x', 0)
	long := strings.Repeat("中", 80)
	valid := append(binary.AppendUvarint(bytes.Clone(prefix), uint64(len(long))), long...)
	w := &Workbook{}
	match, err := newSearchMatcher("Sheet1", "x", "value")
	if err != nil {
		t.Fatal(err)
	}
	plan := newExternalSearchPlan(w, "Sheet1", "value", match)
	var buf externalSearchBuffer
	if err := plan.scanExternalRow(valid, 1000000000, &buf); err != nil || len(buf.hits) != 1 || buf.hits[0].Ref != "A1000000000" {
		t.Fatalf("valid row: %v, %v", buf.hits, err)
	}
	if v, exists, dense, err := extractDenseSingleCol(valid, 3); err != nil || !dense || !exists || string(v) != long {
		t.Fatalf("long field: %q, %v, %v, %v", v, exists, dense, err)
	}
	for _, data := range [][]byte{
		valid[:len(valid)-1], append(bytes.Clone(valid), 1), append(bytes.Clone(prefix), 0x80),
		binary.AppendUvarint(bytes.Clone(prefix), maxExternalCell+1),
		binary.AppendUvarint(nil, denseTextRowFlag), binary.AppendUvarint(nil, denseTextRowFlag|(formats.ExcelColumns+1)),
	} {
		if _, _, _, err := extractDenseSingleCol(data, 1); err == nil {
			t.Fatal("distinct accepted damaged row", data)
		}
		if _, err := w.decodeExternalRow(data, 1, 1, 1, nil, RowReadOptions{}); err == nil {
			t.Fatal("read accepted damaged row", data)
		}
		if err := plan.scanExternalRow(data, 1, &buf); err == nil {
			t.Fatal("search accepted damaged row", data)
		}
	}
}
