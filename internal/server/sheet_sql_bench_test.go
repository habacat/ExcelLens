package server

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"excellens/internal/sheetsql"
	"excellens/internal/workbook"
)

func buildTwoSheetXLSXBytes(smallData, bigData string) []byte {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	files := []struct{ name, body string }{
		{"[Content_Types].xml", `<?xml version="1.0" encoding="UTF-8"?><Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/><Default Extension="xml" ContentType="application/xml"/><Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/><Override PartName="/xl/worksheets/sheet1.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/><Override PartName="/xl/worksheets/sheet2.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/></Types>`},
		{"_rels/.rels", `<?xml version="1.0" encoding="UTF-8"?><Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="xl/workbook.xml"/></Relationships>`},
		{"xl/workbook.xml", `<?xml version="1.0" encoding="UTF-8"?><workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><sheets><sheet name="Small" sheetId="1" r:id="rId1"/><sheet name="Big" sheetId="2" r:id="rId2"/></sheets></workbook>`},
		{"xl/_rels/workbook.xml.rels", `<?xml version="1.0" encoding="UTF-8"?><Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet1.xml"/><Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet2.xml"/></Relationships>`},
		{"xl/worksheets/sheet1.xml", `<?xml version="1.0" encoding="UTF-8"?><worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">` + smallData + `</worksheet>`},
		{"xl/worksheets/sheet2.xml", `<?xml version="1.0" encoding="UTF-8"?><worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">` + bigData + `</worksheet>`},
	}
	for _, f := range files {
		w, _ := zw.Create(f.name)
		_, _ = w.Write([]byte(f.body))
	}
	_ = zw.Close()
	return buf.Bytes()
}

// The sources reuse decoded cells like a workbook scan. This isolates the
// join's typed key and build-side storage costs from file parsing and HTTP.
func BenchmarkSheetSQLJoin(b *testing.B) {
	const rows, keys = 30000, 2000
	wb := &workbook.Workbook{}
	values := make([]string, keys)
	for i := range values {
		values[i] = strconv.Itoa(i)
	}
	source := func(alias string, count int) *sqlSheet {
		return &sqlSheet{
			wb: wb, sheet: alias, alias: alias, lastCol: 2,
			names: map[string]int{"id": 1, "label": 2}, headers: map[int]string{1: "id", 2: "label"},
			stream: func(_ context.Context, _ []int, _ []sqlTest, visit func(sqlInput) error) error {
				cells := map[int]workbook.CellData{2: {Type: "s", Raw: "entry"}}
				for i := 0; i < count; i++ {
					cells[1] = workbook.CellData{Type: "n", Raw: values[i%keys]}
					if err := visit(sqlInput{cells: cells, row: i + 2}); err != nil {
						return err
					}
				}
				return nil
			},
		}
	}
	q, err := sheetsql.Parse("SELECT r.label FROM ledger l JOIN labels r ON l.id=r.id")
	if err != nil {
		b.Fatal(err)
	}
	s, err := bindSQLJoin(source("l", rows), source("r", keys), *q.Join)
	if err != nil {
		b.Fatal(err)
	}
	col, err := s.resolve(q.Fields[0].Identifier)
	if err != nil {
		b.Fatal(err)
	}
	ctx := b.Context()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		matches := 0
		err = s.stream(ctx, []int{col}, nil, func(row sqlInput) error {
			if c, ok := row.cell(col); !ok || c.raw != "entry" {
				b.Fatal("joined value changed")
			}
			matches++
			return nil
		})
		if err != nil || matches != rows {
			b.Fatal(matches, err)
		}
	}
}

func BenchmarkSheetSQLJoinDenseDecimalKey(b *testing.B) {
	const rows, keys = 30000, 2000
	wb := &workbook.Workbook{}
	leftVals := make([]string, keys)
	rightVals := make([]string, keys)
	for i := range leftVals {
		leftVals[i] = fmt.Sprintf("%d.50", i)
		rightVals[i] = fmt.Sprintf("%d.5", i)
	}
	source := func(alias string, count int, vals []string) *sqlSheet {
		return &sqlSheet{
			wb: wb, sheet: alias, alias: alias, lastCol: 2, lastRow: count + 1, header: 1,
			names: map[string]int{"id": 1, "label": 2}, headers: map[int]string{1: "id", 2: "label"},
			stream: func(_ context.Context, _ []int, _ []sqlTest, visit func(sqlInput) error) error {
				buf := newSQLRowBuf(2)
				for i := 0; i < count; i++ {
					buf.reset()
					buf.set(1, sqlCell{typ: "n", raw: vals[i%keys]})
					buf.set(2, sqlCell{typ: "s", raw: "entry"})
					if err := visit(sqlInput{buf: buf, row: i + 2}); err != nil {
						return err
					}
				}
				return nil
			},
		}
	}
	q, err := sheetsql.Parse("SELECT r.label FROM ledger l JOIN labels r ON l.id=r.id")
	if err != nil {
		b.Fatal(err)
	}
	s, err := bindSQLJoin(source("l", rows, leftVals), source("r", keys, rightVals), *q.Join)
	if err != nil {
		b.Fatal(err)
	}
	col, err := s.resolve(q.Fields[0].Identifier)
	if err != nil {
		b.Fatal(err)
	}
	ctx := b.Context()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		matches := 0
		err = s.stream(ctx, []int{col}, nil, func(row sqlInput) error {
			if c, ok := row.cell(col); !ok || c.raw != "entry" {
				b.Fatal("joined value changed")
			}
			matches++
			return nil
		})
		if err != nil || matches != rows {
			b.Fatal(matches, err)
		}
	}
}

func BenchmarkSheetSQLJoinCompositeKey(b *testing.B) {
	const rows, keys = 30000, 2000
	wb := &workbook.Workbook{}
	k1 := make([]string, keys)
	k2 := make([]string, keys)
	for i := range k1 {
		k1[i] = fmt.Sprintf("ORG%03d", i%50)
		k2[i] = fmt.Sprintf("%d.25", i)
	}
	source := func(alias string, count int) *sqlSheet {
		return &sqlSheet{
			wb: wb, sheet: alias, alias: alias, lastCol: 3, lastRow: count + 1, header: 1,
			names:   map[string]int{"org": 1, "amt": 2, "label": 3},
			headers: map[int]string{1: "org", 2: "amt", 3: "label"},
			stream: func(_ context.Context, _ []int, _ []sqlTest, visit func(sqlInput) error) error {
				buf := newSQLRowBuf(3)
				for i := 0; i < count; i++ {
					buf.reset()
					buf.set(1, sqlCell{typ: "s", raw: k1[i%keys]})
					buf.set(2, sqlCell{typ: "n", raw: k2[i%keys]})
					buf.set(3, sqlCell{typ: "s", raw: "entry"})
					if err := visit(sqlInput{buf: buf, row: i + 2}); err != nil {
						return err
					}
				}
				return nil
			},
		}
	}
	q, err := sheetsql.Parse("SELECT r.label FROM ledger l JOIN labels r ON l.org=r.org AND l.amt=r.amt")
	if err != nil {
		b.Fatal(err)
	}
	s, err := bindSQLJoin(source("l", rows), source("r", keys), *q.Join)
	if err != nil {
		b.Fatal(err)
	}
	col, err := s.resolve(q.Fields[0].Identifier)
	if err != nil {
		b.Fatal(err)
	}
	ctx := b.Context()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		matches := 0
		err = s.stream(ctx, []int{col}, nil, func(row sqlInput) error {
			if c, ok := row.cell(col); !ok || c.raw != "entry" {
				b.Fatal("joined value changed")
			}
			matches++
			return nil
		})
		if err != nil || matches != rows {
			b.Fatal(matches, err)
		}
	}
}

func BenchmarkSheetSQLSelectTopKAndGroupBy(b *testing.B) {
	const rows = 30000
	wb := &workbook.Workbook{}
	orgs := make([]string, 50)
	for i := range orgs {
		orgs[i] = fmt.Sprintf("ORG-%02d", i)
	}
	amts := make([]string, 1000)
	for i := range amts {
		amts[i] = fmt.Sprintf("%d.%02d", (i*73)%10000, i%100)
	}
	makeSrc := func() *sqlSheet {
		return &sqlSheet{
			wb: wb, sheet: "ledger", alias: "sheet", lastCol: 2, lastRow: rows + 1, header: 1,
			names: map[string]int{"org": 1, "amount": 2}, headers: map[int]string{1: "org", 2: "amount"},
			stream: func(_ context.Context, _ []int, _ []sqlTest, visit func(sqlInput) error) error {
				buf := newSQLRowBuf(2)
				for i := 0; i < rows; i++ {
					buf.reset()
					buf.set(1, sqlCell{typ: "s", raw: orgs[i%len(orgs)]})
					buf.set(2, sqlCell{typ: "n", raw: amts[i%len(amts)]})
					if err := visit(sqlInput{buf: buf, row: i + 2}); err != nil {
						return err
					}
				}
				return nil
			},
		}
	}

	b.Run("TopK100", func(b *testing.B) {
		q, err := sheetsql.Parse("SELECT org, amount FROM sheet ORDER BY amount DESC LIMIT 100")
		if err != nil {
			b.Fatal(err)
		}
		ctx := b.Context()
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			out, err := makeSrc().execute(ctx, q, 0)
			if err != nil || len(out.Rows) != 100 {
				b.Fatal(len(out.Rows), err)
			}
		}
	})

	b.Run("GroupBySumAvgCount", func(b *testing.B) {
		q, err := sheetsql.Parse("SELECT org, COUNT(*) AS n, SUM(amount) AS total, AVG(amount) AS avg_amt FROM sheet GROUP BY org ORDER BY total DESC")
		if err != nil {
			b.Fatal(err)
		}
		ctx := b.Context()
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			out, err := makeSrc().execute(ctx, q, 0)
			if err != nil || len(out.Rows) != len(orgs) {
				b.Fatal(len(out.Rows), err)
			}
		}
	})
}

func BenchmarkSheetSQLJoinPredicatePushdown(b *testing.B) {
	const rows, keys = 30000, 2000
	wb := &workbook.Workbook{}
	ids := make([]string, keys)
	for i := range ids {
		ids[i] = strconv.Itoa(i)
	}
	makeSide := func(alias string, count int) *sqlSheet {
		return &sqlSheet{
			wb: wb, sheet: alias, alias: alias, lastCol: 3, lastRow: count + 1, header: 1,
			names:   map[string]int{"id": 1, "flag": 2, "label": 3},
			headers: map[int]string{1: "id", 2: "flag", 3: "label"},
			stream: func(_ context.Context, _ []int, _ []sqlTest, visit func(sqlInput) error) error {
				buf := newSQLRowBuf(3)
				for i := 0; i < count; i++ {
					buf.reset()
					buf.set(1, sqlCell{typ: "n", raw: ids[i%keys]})
					if i%20 == 0 {
						buf.set(2, sqlCell{typ: "s", raw: "vip"})
					} else {
						buf.set(2, sqlCell{typ: "s", raw: "std"})
					}
					buf.set(3, sqlCell{typ: "s", raw: "entry"})
					if err := visit(sqlInput{buf: buf, row: i + 2}); err != nil {
						return err
					}
				}
				return nil
			},
		}
	}
	q, err := sheetsql.Parse("SELECT COUNT(*) AS n FROM ledger l INNER JOIN labels r ON l.id = r.id WHERE l.flag = 'vip' AND r.flag = 'vip'")
	if err != nil {
		b.Fatal(err)
	}
	ctx := b.Context()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		plan := &sqlExecutionPlan{Reads: []*sqlReadStep{}, Operators: []string{}}
		l, r := makeSide("l", rows), makeSide("r", keys)
		l.plan, r.plan = plan, plan
		s, err := bindSQLJoin(l, r, *q.Join)
		if err != nil {
			b.Fatal(err)
		}
		out, err := s.execute(ctx, q, 0)
		if err != nil || len(out.Rows) != 1 || *out.Rows[0].Values[0] != "1500" || plan.BuildRows != 100 {
			b.Fatal(out, plan, err)
		}
	}
}

func BenchmarkSheetSQLAdaptiveInnerJoin(b *testing.B) {
	dir := b.TempDir()
	// Build a real two-sheet XLSX with Small (10 rows) and Big (50,000 rows)
	// so both sides have real workbook.SheetIndex instances.
	var smallXML, bigXML strings.Builder
	smallXML.WriteString(`<sheetData><row r="1"><c r="A1" t="inlineStr"><is><t>id</t></is></c><c r="B1" t="inlineStr"><is><t>name</t></is></c></row>`)
	for i := 1; i <= 10; i++ {
		fmt.Fprintf(&smallXML, `<row r="%d"><c r="A%d"><v>%d</v></c><c r="B%d" t="inlineStr"><is><t>S%d</t></is></c></row>`, i+1, i+1, i, i+1, i)
	}
	smallXML.WriteString(`</sheetData>`)

	bigXML.WriteString(`<sheetData><row r="1"><c r="A1" t="inlineStr"><is><t>id</t></is></c><c r="B1" t="inlineStr"><is><t>val</t></is></c></row>`)
	for i := 1; i <= 50000; i++ {
		fmt.Fprintf(&bigXML, `<row r="%d"><c r="A%d"><v>%d</v></c><c r="B%d"><v>%d</v></c></row>`, i+1, i+1, (i%500)+1, i+1, i%100)
	}
	bigXML.WriteString(`</sheetData>`)

	xlsxPath := filepath.Join(dir, "adaptive.xlsx")
	if err := os.WriteFile(xlsxPath, buildTwoSheetXLSXBytes(smallXML.String(), bigXML.String()), 0600); err != nil {
		b.Fatal(err)
	}
	wb, err := workbook.OpenWorkbook(xlsxPath)
	if err != nil {
		b.Fatal(err)
	}
	defer wb.ClearIndexes()
	smallMeta, _ := wb.FindSheet("Small")
	bigMeta, _ := wb.FindSheet("Big")
	smallIdx, err := wb.BuildIndex(smallMeta, nil, nil)
	if err != nil {
		b.Fatal(err)
	}
	bigIdx, err := wb.BuildIndex(bigMeta, nil, nil)
	if err != nil {
		b.Fatal(err)
	}

	q, err := sheetsql.Parse("SELECT s.id, COUNT(*) AS n, SUM(b.val) AS total FROM Small s INNER JOIN Big b ON s.id = b.id GROUP BY s.id ORDER BY s.id")
	if err != nil {
		b.Fatal(err)
	}
	ctx := b.Context()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		plan := &sqlExecutionPlan{Reads: []*sqlReadStep{}, Operators: []string{}}
		left := &sqlSheet{
			wb: wb, idx: smallIdx, sheet: "Small", alias: "s", header: 1,
			lastRow: smallIdx.MaxRow, lastCol: smallIdx.MaxCol, plan: plan,
			names: map[string]int{"id": 1, "name": 2}, headers: map[int]string{1: "id", 2: "name"},
		}
		right := &sqlSheet{
			wb: wb, idx: bigIdx, sheet: "Big", alias: "b", header: 1,
			lastRow: bigIdx.MaxRow, lastCol: bigIdx.MaxCol, plan: plan,
			names: map[string]int{"id": 1, "val": 2}, headers: map[int]string{1: "id", 2: "val"},
		}
		joint, err := bindSQLJoin(left, right, *q.Join)
		if err != nil {
			b.Fatal(err)
		}
		out, err := joint.execute(ctx, q, 0)
		if err != nil || len(out.Rows) != 10 || plan.BuildRows != 10 {
			b.Fatal(len(out.Rows), plan.BuildRows, err)
		}
	}
}
