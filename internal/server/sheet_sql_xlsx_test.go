package server

import (
	"archive/zip"
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"excellens/internal/analysis"
)

func TestSQLXLSXTwoHundredThousandRows(t *testing.T) {
	if os.Getenv("EXCELLENS_QA_LARGE_SQL") != "1" {
		t.Skip("set EXCELLENS_QA_LARGE_SQL=1 for the 200,000-row XLSX readback")
	}
	isolateTestStorage(t)
	const rows = 200000
	file := filepath.Join(t.TempDir(), "ledger.csv")
	src, err := os.Create(file)
	if err != nil {
		t.Fatal(err)
	}
	buf := bufio.NewWriter(src)
	if _, err = fmt.Fprintln(buf, "code,amount"); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= rows; i++ {
		if _, err = fmt.Fprintf(buf, "%08d,9007199254740993.125\n", i); err != nil {
			t.Fatal(err)
		}
	}
	if err := buf.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := src.Close(); err != nil {
		t.Fatal(err)
	}
	hash := func() [32]byte {
		b, e := os.ReadFile(file)
		if e != nil {
			t.Fatal(e)
		}
		return sha256.Sum256(b)
	}
	before := hash()
	a, meta := recordOpen(t, file)
	w := sqlHTTP(t, a, sheetSQLRequest{Book: sourceBookID(a.currentWorkbook()), Sheet: meta.Name, SQL: "SELECT code,amount FROM sheet", Output: "xlsx"})
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	z, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	sheet, err := z.Open("xl/worksheets/sheet1.xml")
	if err != nil {
		t.Fatal(err)
	}
	defer sheet.Close()
	d := xml.NewDecoder(sheet)
	count := 0
	for {
		token, e := d.Token()
		if e == io.EOF {
			break
		}
		if e != nil {
			t.Fatal(e)
		}
		start, ok := token.(xml.StartElement)
		if !ok || start.Name.Local != "row" {
			continue
		}
		var r struct {
			Index int `xml:"r,attr"`
			Cells []struct {
				Ref  string `xml:"r,attr"`
				Type string `xml:"t,attr"`
				Raw  string `xml:"is>t"`
			} `xml:"c"`
		}
		if err := d.DecodeElement(&r, &start); err != nil {
			t.Fatal(err)
		}
		count++
		if r.Index != count || len(r.Cells) != 2 {
			t.Fatal("unexpected shape", count, r)
		}
		if count == 1 {
			if r.Cells[0].Raw != "code" || r.Cells[1].Raw != "amount" {
				t.Fatal(r)
			}
			continue
		}
		if r.Cells[0].Ref != fmt.Sprintf("A%d", count) || r.Cells[1].Ref != fmt.Sprintf("B%d", count) || r.Cells[0].Type != "inlineStr" || r.Cells[1].Type != "inlineStr" || r.Cells[0].Raw != fmt.Sprintf("%08d", count-1) || r.Cells[1].Raw != "9007199254740993.125" {
			t.Fatal(count, r)
		}
	}
	if count != rows+1 || hash() != before {
		t.Fatal("incomplete export or changed source", count)
	}
}

func sqlXLSX(sheet analysis.Sheet) ([]byte, error) {
	var buf bytes.Buffer
	x, err := analysis.NewSQLXLSXWriter(&buf, sheet.Columns)
	if err != nil {
		return nil, err
	}
	if len(sheet.Kinds) != len(sheet.Rows) {
		return nil, errors.New("inconsistent SQL result types")
	}
	for i, row := range sheet.Rows {
		if err := x.WriteRow(row, sheet.Kinds[i]); err != nil {
			return nil, err
		}
	}
	if err := x.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
