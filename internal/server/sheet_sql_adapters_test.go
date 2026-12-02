package server

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"excellens/internal/sheetsql"
)

func TestSheetSQLCoordinatesAndPageAcrossAdapters(t *testing.T) {
	const body = "id,amount\r\n0001,9007199254740993.125\r\n0002,2"
	for _, name := range []string{"ledger.csv", "ledger.tsv", "ledger.txt", "native.xls", "html.xls", "ledger.ods", "fidelity2.xlsb", "fidelity2.xlsx", "ledger.xlsm", "ledger.db"} {
		t.Run(name, func(t *testing.T) {
			if name == "ledger.db" && runtime.GOOS != "windows" {
				t.Skip("Windows SQLite reader")
			}
			isolateTestStorage(t)
			file := filepath.Join(t.TempDir(), name)
			var data []byte
			switch name {
			case "native.xls":
				printBIFFSource(t, file, 5)
			case "html.xls":
				data = []byte("<table><tr><th>id</th><th>amount</th></tr><tr><td>0001</td><td>1.25</td></tr></table>")
			case "ledger.ods":
				data = sqlODSFixture(t)
			case "ledger.xlsm":
				writeClipboardTestWorkbook(t, file)
			case "fidelity2.xlsb", "fidelity2.xlsx", "ledger.db":
				fixture := filepath.Join("..", "workbook", "testdata", name)
				if name != "ledger.db" {
					fixture = filepath.Join("..", "workbook", "testdata", "xlsb-excel", name)
				}
				var err error
				data, err = os.ReadFile(fixture)
				if err != nil {
					t.Fatal(err)
				}
			default:
				text := body
				if name != "ledger.csv" {
					text = strings.ReplaceAll(text, ",", "\t")
				}
				data = []byte(text)
			}
			if data != nil {
				if err := os.WriteFile(file, data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			original := printScaleHash(t, file)
			a, meta := recordOpen(t, file)
			wb := a.currentWorkbook()
			if name == "ledger.db" {
				for _, m := range wb.Sheets {
					if strings.HasPrefix(m.Name, "财务") {
						meta = m
						break
					}
				}
				if _, err := wb.BuildIndex(meta, nil, nil); err != nil {
					t.Fatal(err)
				}
			}
			idx := wb.GetCachedIndex(meta.Path)
			start := idx.FindRowOffset(2)
			query := func(statement string) sheetSQLResult {
				t.Helper()
				b, err := json.Marshal(sheetSQLRequest{SQL: statement, Book: sourceBookID(wb), Sheet: meta.Name, Header: 1})
				if err != nil {
					t.Fatal(err)
				}
				return decodeResponse[sheetSQLResult](t, featureCall(t, a, "POST", "/api/sheet/sql", string(b)))
			}
			count := query("SELECT COUNT(*) FROM sheet")
			if len(count.Rows) != 1 || count.Rows[0].Values[0] == nil || *count.Rows[0].Values[0] != fmt.Sprint(idx.RowCount()-start) {
				t.Fatal("row count", count)
			}
			result := query("SELECT C1, _row FROM sheet LIMIT 5")
			if len(result.Rows) != min(5, idx.RowCount()-start) {
				t.Fatal("wrong number of rows", result)
			}
			for i, row := range result.Rows {
				source, err := wb.ReadRow(idx, start+i, 1, 1)
				if err != nil {
					t.Fatal(err)
				}
				if source.Number != row.Number || row.Values[1] == nil || *row.Values[1] != fmt.Sprint(source.Number) {
					t.Fatal("source coordinate", row, source)
				}
				if len(source.Cells) > 0 {
					c := source.Cells[0]
					if !c.CacheMissing && c.Raw != "" && (row.Values[0] == nil || *row.Values[0] != c.Raw) {
						t.Fatal("source value", c, row)
					}
				}
			}
			if printScaleHash(t, file) != original {
				t.Fatal("input changed")
			}
		})
	}
}

func sqlODSFixture(t *testing.T) []byte {
	t.Helper()
	var data bytes.Buffer
	z := zip.NewWriter(&data)
	for _, entry := range []struct{ name, text string }{
		{"mimetype", "application/vnd.oasis.opendocument.spreadsheet"},
		{"content.xml", `<office:document-content xmlns:office="urn:oasis:names:tc:opendocument:xmlns:office:1.0" xmlns:table="urn:oasis:names:tc:opendocument:xmlns:table:1.0" xmlns:text="urn:oasis:names:tc:opendocument:xmlns:text:1.0"><office:body><office:spreadsheet><table:table table:name="Ledger"><table:table-row><table:table-cell office:value-type="string"><text:p>id</text:p></table:table-cell></table:table-row><table:table-row table:number-rows-repeated="105"><table:table-cell office:value-type="string"><text:p>001</text:p></table:table-cell></table:table-row></table:table></office:spreadsheet></office:body></office:document-content>`},
	} {
		w, err := z.Create(entry.name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = w.Write([]byte(entry.text)); err != nil {
			t.Fatal(err)
		}
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return data.Bytes()
}

func TestSheetSQLQuotedHeadersAndIndexPages(t *testing.T) {
	isolateTestStorage(t)
	p := filepath.Join(t.TempDir(), "values.csv")
	var b strings.Builder
	b.WriteString("key,C1,*,_row,dup,DUP\n")
	for i := 0; i < 215; i++ {
		fmt.Fprintf(&b, "%d,%d,x,y,a,b\n", i, i*2)
	}
	if err := os.WriteFile(p, []byte(b.String()), 0600); err != nil {
		t.Fatal(err)
	}
	a, meta := recordOpen(t, p)
	wb := a.currentWorkbook()
	idx := wb.GetCachedIndex(meta.Path)
	source := sqlSheet{wb: wb, idx: idx, sheet: meta.Name, header: 1, lastRow: idx.MaxRow, lastCol: idx.MaxCol, textAmounts: true}
	if err := source.bindHeaders(t.Context()); err != nil {
		t.Fatal(err)
	}
	run := func(sql string, page int) (sheetSQLResult, error) {
		t.Helper()
		st, err := sheetsql.Parse(sql)
		if err != nil {
			t.Fatal(err)
		}
		src := source
		return src.execute(t.Context(), st, page)
	}
	r, err := run(`SELECT C1,"C1","*","_row","dup","DUP" FROM sheet LIMIT 104 OFFSET 3`, 1)
	if err != nil || r.More || len(r.Rows) != 4 {
		t.Fatal(r, err)
	}
	cells := []string{}
	for _, v := range r.Rows[0].Values {
		if v == nil {
			t.Fatal("missing cell")
		}
		cells = append(cells, *v)
	}
	if !reflect.DeepEqual(cells, []string{"103", "206", "x", "y", "a", "b"}) || r.Rows[0].Number != 105 {
		t.Fatal(cells, r.Rows[0].Number)
	}
	if _, err := run("SELECT dup FROM sheet", 0); err == nil {
		t.Fatal("ambiguous column accepted")
	}
	if _, err := run("SELECT C1 AS a, C2 AS a FROM sheet ORDER BY a", 0); err == nil {
		t.Fatal("ambiguous sort accepted")
	}
	d, err := run("DESCRIBE sheet", 0)
	if err != nil || len(d.Rows) != 6 || *d.Rows[1].Values[1] != "C1" {
		t.Fatal(d, err)
	}
}
