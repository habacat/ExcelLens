package export

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"math"
	"reflect"
	"strconv"
	"testing"

	"excellens/internal/formats"
	"excellens/internal/workbook"
)

func TestStyleVariantKeyParityAndResumePalette(t *testing.T) {
	// Guard against struct schema drift so styleVariantKey always stays complete.
	if n := reflect.TypeFor[workbook.DifferentialStyle]().NumField(); n != 9 {
		t.Fatalf("DifferentialStyle field count = %d, want 9; update styleVariantKey", n)
	}
	if n := reflect.TypeFor[workbook.RichFont]().NumField(); n != 9 {
		t.Fatalf("RichFont field count = %d, want 9; update styleVariantKey", n)
	}
	if n := reflect.TypeFor[workbook.DifferentialBorders]().NumField(); n != 4 {
		t.Fatalf("DifferentialBorders field count = %d, want 4; update styleVariantKey", n)
	}
	if n := reflect.TypeFor[workbook.DifferentialBorderSide]().NumField(); n != 3 {
		t.Fatalf("DifferentialBorderSide field count = %d, want 3; update styleVariantKey", n)
	}
	if n := reflect.TypeFor[workbook.DifferentialNumberFormat]().NumField(); n != 2 {
		t.Fatalf("DifferentialNumberFormat field count = %d, want 2; update styleVariantKey", n)
	}

	strPtr := func(s string) *string { return &s }
	boolPtr := func(b bool) *bool { return &b }
	intPtr := func(n int) *int { return &n }

	variants := []struct {
		base int
		diff workbook.DifferentialStyle
	}{
		{0, workbook.DifferentialStyle{}},
		{1, workbook.DifferentialStyle{}},
		{0, workbook.DifferentialStyle{Font: workbook.RichFont{Name: "Arial"}}},
		{0, workbook.DifferentialStyle{Font: workbook.RichFont{Size: 12}}},
		{0, workbook.DifferentialStyle{Font: workbook.RichFont{Color: "#112233"}}},
		{0, workbook.DifferentialStyle{Font: workbook.RichFont{AutoColor: true}}},
		{0, workbook.DifferentialStyle{Font: workbook.RichFont{Bold: boolPtr(false)}}},
		{0, workbook.DifferentialStyle{Font: workbook.RichFont{Bold: boolPtr(true)}}},
		{0, workbook.DifferentialStyle{Font: workbook.RichFont{Italic: boolPtr(false)}}},
		{0, workbook.DifferentialStyle{Font: workbook.RichFont{Italic: boolPtr(true)}}},
		{0, workbook.DifferentialStyle{Font: workbook.RichFont{Strike: boolPtr(false)}}},
		{0, workbook.DifferentialStyle{Font: workbook.RichFont{Strike: boolPtr(true)}}},
		{0, workbook.DifferentialStyle{Font: workbook.RichFont{Underline: "single"}}},
		{0, workbook.DifferentialStyle{Font: workbook.RichFont{Vertical: "superscript"}}},
		{0, workbook.DifferentialStyle{Background: strPtr("")}},
		{0, workbook.DifferentialStyle{Background: strPtr("#FFEE00")}},
		{0, workbook.DifferentialStyle{Border: &workbook.DifferentialBorders{}}},
		{0, workbook.DifferentialStyle{Border: &workbook.DifferentialBorders{Top: &workbook.DifferentialBorderSide{}}}},
		{0, workbook.DifferentialStyle{Border: &workbook.DifferentialBorders{Top: &workbook.DifferentialBorderSide{Style: strPtr("")}}}},
		{0, workbook.DifferentialStyle{Border: &workbook.DifferentialBorders{Top: &workbook.DifferentialBorderSide{Style: strPtr("thin")}}}},
		{0, workbook.DifferentialStyle{Border: &workbook.DifferentialBorders{Top: &workbook.DifferentialBorderSide{Color: strPtr("")}}}},
		{0, workbook.DifferentialStyle{Border: &workbook.DifferentialBorders{Top: &workbook.DifferentialBorderSide{Color: strPtr("#0000FF")}}}},
		{0, workbook.DifferentialStyle{Border: &workbook.DifferentialBorders{Top: &workbook.DifferentialBorderSide{AutoColor: true}}}},
		{0, workbook.DifferentialStyle{Border: &workbook.DifferentialBorders{Bottom: &workbook.DifferentialBorderSide{Style: strPtr("double")}}}},
		{0, workbook.DifferentialStyle{Border: &workbook.DifferentialBorders{Left: &workbook.DifferentialBorderSide{Style: strPtr("dashed")}}}},
		{0, workbook.DifferentialStyle{Border: &workbook.DifferentialBorders{Right: &workbook.DifferentialBorderSide{Style: strPtr("dotted")}}}},
		{0, workbook.DifferentialStyle{NumberFormat: &workbook.DifferentialNumberFormat{}}},
		{0, workbook.DifferentialStyle{NumberFormat: &workbook.DifferentialNumberFormat{ID: 164}}},
		{0, workbook.DifferentialStyle{NumberFormat: &workbook.DifferentialNumberFormat{Code: "0.00"}}},
		{0, workbook.DifferentialStyle{Horizontal: strPtr("")}},
		{0, workbook.DifferentialStyle{Horizontal: strPtr("center")}},
		{0, workbook.DifferentialStyle{Vertical: strPtr("")}},
		{0, workbook.DifferentialStyle{Vertical: strPtr("top")}},
		{0, workbook.DifferentialStyle{Wrap: boolPtr(false)}},
		{0, workbook.DifferentialStyle{Wrap: boolPtr(true)}},
		{0, workbook.DifferentialStyle{Rotation: intPtr(0)}},
		{0, workbook.DifferentialStyle{Rotation: intPtr(45)}},
		{0, workbook.DifferentialStyle{Notice: "notice"}},
	}

	seenJSON := make(map[string]int, len(variants))
	seenFast := make(map[styleVariantKey]int, len(variants))
	for i, tc := range variants {
		raw, err := json.Marshal(tc.diff)
		if err != nil {
			t.Fatalf("case %d marshal failed: %v", i, err)
		}
		jk := strconv.Itoa(tc.base) + ":" + string(raw)
		fk, ok := makeStyleVariantKey(tc.base, tc.diff)
		if !ok {
			t.Fatalf("case %d makeStyleVariantKey returned false", i)
		}
		if prev, dup := seenJSON[jk]; dup {
			t.Fatalf("test fixture cases %d and %d share JSON key %s", prev, i, jk)
		}
		if prev, dup := seenFast[fk]; dup {
			t.Fatalf("cases %d and %d collided on styleVariantKey despite distinct JSON %s", prev, i, jk)
		}
		seenJSON[jk] = i
		seenFast[fk] = i
	}

	// Negative zero and positive zero font size must map identically (both omit size in JSON).
	negZero := math.Copysign(0, -1)
	kPos, ok1 := makeStyleVariantKey(0, workbook.DifferentialStyle{Font: workbook.RichFont{Size: 0}})
	kNeg, ok2 := makeStyleVariantKey(0, workbook.DifferentialStyle{Font: workbook.RichFont{Size: negZero}})
	if !ok1 || !ok2 || kPos != kNeg {
		t.Fatalf("zero/neg-zero size mismatch: %v %v", kPos, kNeg)
	}
	if _, ok := makeStyleVariantKey(0, workbook.DifferentialStyle{Font: workbook.RichFont{Size: math.NaN()}}); ok {
		t.Fatal("NaN font size should bypass fast key")
	}
	if _, ok := makeStyleVariantKey(0, workbook.DifferentialStyle{Font: workbook.RichFont{Size: math.Inf(1)}}); ok {
		t.Fatal("Inf font size should bypass fast key")
	}

	// Verify resumePalette round-trip backfills fastVariants and hits with 0 allocs.
	styleXML := `<styleSheet><fonts count="1"><font><name val="Arial"/></font></fonts><fills count="2"><fill><patternFill patternType="none"/></fill><fill><patternFill patternType="gray125"/></fill></fills><borders count="1"><border/></borders><cellStyleXfs count="1"><xf/></cellStyleXfs><cellXfs count="1"><xf fontId="0" fillId="0" borderId="0"/></cellXfs></styleSheet>`
	ctx := context.Background()
	p := newXLSXStylePalette(ctx, styleXML)
	cell := workbook.CellData{
		Style: 0,
		Conditional: &workbook.ConditionalPresentation{
			Visual: &workbook.VisualStyle{Color: "#1255AA", Background: "#FFEE00"},
			Style: workbook.DifferentialStyle{
				Font:       workbook.RichFont{Color: "#1255AA", Bold: boolPtr(false)},
				Background: strPtr("#FFEE00"),
			},
		},
	}
	id1, err := p.styleID(cell)
	if err != nil || id1 != 1 {
		t.Fatalf("first styleID = (%d, %v), want (1, nil)", id1, err)
	}

	var part bytes.Buffer
	sheetPart := NewPartWriter(&part)
	_ = sheetPart.Close()
	stylesPart := NewPartWriter(&part)
	if err := p.write(stylesPart); err != nil {
		t.Fatal(err)
	}
	if err := stylesPart.Close(); err != nil {
		t.Fatal(err)
	}
	metaPart := NewPartWriter(&part)
	state := resumePalette{Version: 1, Initialized: true, BaseStyles: p.baseStyles, Variants: p.variants, Components: p.components}
	if err := json.NewEncoder(metaPart).Encode(state); err != nil {
		t.Fatal(err)
	}
	if err := metaPart.Close(); err != nil {
		t.Fatal(err)
	}

	resumed, err := readResumePalette(ctx, bytes.NewReader(part.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	if len(resumed.fastVariants) != 0 {
		t.Fatalf("expected empty fastVariants immediately after resume, got %d", len(resumed.fastVariants))
	}
	id2, err := resumed.styleID(cell)
	if err != nil || id2 != id1 {
		t.Fatalf("resumed styleID = (%d, %v), want (%d, nil)", id2, err, id1)
	}
	if len(resumed.fastVariants) != 1 {
		t.Fatalf("expected fastVariants backfilled on hit, got %d", len(resumed.fastVariants))
	}
	allocs := testing.AllocsPerRun(100, func() {
		id, err := resumed.styleID(cell)
		if err != nil || id != id1 {
			t.Fatalf("cached styleID = (%d, %v)", id, err)
		}
	})
	if allocs != 0 {
		t.Fatalf("resumed fastVariants hit allocated %.0f times, want 0", allocs)
	}
}

func TestAppendXMLTextParityWithStdlib(t *testing.T) {
	check := func(s string) {
		t.Helper()
		var ref bytes.Buffer
		if err := xml.EscapeText(&ref, []byte(s)); err != nil {
			t.Fatalf("xml.EscapeText(%q) error: %v", s, err)
		}
		got := appendXMLText(nil, s)
		if !bytes.Equal(got, ref.Bytes()) {
			t.Fatalf("appendXMLText(%q) = %q, want %q", s, got, ref.Bytes())
		}
	}

	// Every single byte 0x00..0xFF standalone and surrounded by ASCII.
	for b := 0; b <= 0xFF; b++ {
		s := string([]byte{byte(b)})
		check(s)
		check("a" + s + "z")
	}

	// Boundary runes around XML 1.0 valid character ranges.
	runes := []rune{
		0x0000, 0x0008, 0x0009, 0x000A, 0x000B, 0x000C, 0x000D, 0x000E, 0x001F, 0x0020,
		0x007E, 0x007F, 0x0080, 0x00A0, 0x4E2D, 0xD7FF, 0xE000, 0xFFFD, 0xFFFE, 0xFFFF,
		0x10000, 0x1F600, 0x10FFFF,
	}
	for _, r := range runes {
		check(string(r))
		check("pre" + string(r) + "post")
	}

	// Invalid UTF-8 sequences and mixed strings.
	samples := []string{
		"",
		"9007199254740993.31",
		"000000000000000001",
		`a&b<c>d"e'f` + "\t\n\r",
		"北京市朝阳区<财务>&\"测试\"'2026'\x00\x0b\x1f",
		"\xed\xa0\x80",       // UTF-8 encoded high surrogate
		"\xed\xbf\xbf",       // UTF-8 encoded low surrogate
		"\xc0\xaf",           // overlong '/'
		"\xe0\x80\xaf",       // overlong '/'
		"\xf0\x80\x80\xaf",   // overlong '/'
		"\xf4\x90\x80\x80",   // > U+10FFFF
		"abc\xef\xbf\xbe123", // U+FFFE
		"abc\xef\xbf\xbf123", // U+FFFF
		"abc\xef\xbf\xbd123", // valid U+FFFD
		"abc\xff\xfe\x80def", // raw invalid bytes
	}
	for _, s := range samples {
		check(s)
	}

	buf := make([]byte, 0, 128)
	clean := "9007199254740993.31"
	allocs := testing.AllocsPerRun(100, func() {
		buf = appendXMLText(buf[:0], clean)
	})
	if allocs != 0 {
		t.Fatalf("appendXMLText allocated %.0f times on clean ASCII, want 0", allocs)
	}
}

func TestAppendColumnNameParity(t *testing.T) {
	var buf [8]byte
	for col := -1; col <= formats.ExcelColumns; col++ {
		got := string(appendColumnName(buf[:0], col))
		want := workbook.ColumnName(col)
		if got != want {
			t.Fatalf("appendColumnName(%d) = %q, want %q", col, got, want)
		}
	}
}

func TestJSONLRowFormatParity(t *testing.T) {
	cells := []cellRecord{{Ref: "A1", SourceType: "string", Value: "hello", Raw: "hello", Style: 1, Type: "inlineStr"}}
	got, err := json.Marshal(&jsonlRow{Cells: cells, OutputRow: 2, Sheet: "Data", SourceRow: 5})
	if err != nil {
		t.Fatal(err)
	}
	want, err := json.Marshal(map[string]any{"sheet": "Data", "sourceRow": 5, "outputRow": 2, "cells": cells})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("jsonlRow JSON mismatch:\ngot:  %s\nwant: %s", got, want)
	}
}
