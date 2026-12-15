package workbook

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestDelimitedPreviewReadsPrefixAndKeepsLongQuotedRecord(t *testing.T) {
	for _, tc := range []struct{ format, sep string }{{"csv", ","}, {"txt", "|"}} {
		w := &Workbook{Format: tc.format, source: &externalSource{delimiter: rune(tc.sep[0])}}
		head := "00001" + tc.sep + "费用\n"
		long := strings.Repeat("备注", 10000) + "\n下一行"
		input := head + "00002" + tc.sep + `"` + long + "\"\r\n" + strings.Repeat(head, 100000)
		r := strings.NewReader(input)
		preview := func(n int) error {
			seen := 0
			return w.streamDelimitedRecordsCore(r, maxTextLine, true, func(fields []string) error {
				seen++
				if len(fields) != 2 || (seen == 1 && fields[1] != "费用") || (seen == 2 && (fields[0] != "00002" || fields[1] != long)) {
					t.Fatalf("%s row %d had incorrect fields", tc.format, seen)
				}
				if seen == n {
					return errPreviewDone
				}
				return nil
			}, nil, nil)
		}
		if err := preview(1); !errors.Is(err, errPreviewDone) || len(input)-r.Len() >= len(long) {
			t.Fatal("read past requested prefix", tc.format, len(input)-r.Len(), err)
		}
		r.Reset(input)
		if err := preview(2); !errors.Is(err, errPreviewDone) {
			t.Fatal(tc.format, err)
		}
	}
}

func TestInitialPreviewPreservesNativeValuesWithoutCreatingIndex(t *testing.T) {
	isolateTestStorage(t)
	header, records := oracleJournalFixture()
	for _, tc := range []struct{ name, body string }{{"oracle.txt", header + strings.Join(records, "\n") + "\n"}, {"wps.xls", officeHTMLFixture}, {"ledger.csv", "ID,amount,credit\n00001234567890123456,1234567890.123456,\n"}} {
		path := filepath.Join(t.TempDir(), tc.name)
		if err := os.WriteFile(path, []byte(tc.body), 0600); err != nil {
			t.Fatal(err)
		}
		wb, err := OpenWorkbook(path)
		if err != nil {
			t.Fatal(err)
		}
		preview, err := wb.PreviewRows(context.Background(), wb.Sheets[0], 3, 40)
		if err != nil {
			t.Fatal(err)
		}
		if wb.GetCachedIndex(wb.Sheets[0].Path) != nil {
			t.Fatal("preview built a full index")
		}
		idx, err := wb.BuildIndex(wb.Sheets[0], nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		full, err := wb.ReadRows(idx, 0, min(3, idx.RowCount()), 1, 40)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(preview, full) {
			t.Fatalf("%s preview changed fields/coordinates: %+v / %+v", tc.name, preview, full)
		}
	}
}

func TestXLSXPreviewValuesStylesAndFormulasMatchIndexedRead(t *testing.T) {
	isolateTestStorage(t)
	path := filepath.Join(t.TempDir(), "mini.xlsx")
	writeTinyWorkbook(t, path)
	wb, err := OpenWorkbook(path)
	if err != nil {
		t.Fatal(err)
	}
	preview, err := wb.PreviewRows(context.Background(), wb.Sheets[0], 80, 40)
	if err != nil {
		t.Fatal(err)
	}
	if wb.GetCachedIndex(wb.Sheets[0].Path) != nil {
		t.Fatal("preview wrote an index")
	}
	idx, err := wb.BuildIndex(wb.Sheets[0], nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range preview {
		at := idx.FindRowOffset(row.Number)
		if at >= idx.RowCount() || idx.RowAt(at).Number != row.Number {
			continue
		}
		full, err := wb.ReadRows(idx, at, 1, 1, 40)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(row, full[0]) {
			t.Fatalf("row %d: preview %+v full %+v", row.Number, row, full[0])
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := wb.PreviewRows(ctx, wb.Sheets[0], 80, 40); !errors.Is(err, context.Canceled) {
		t.Fatal("preview ignored cancellation", err)
	}
}

func TestPreviewDoesNotHideLaterSourceErrors(t *testing.T) {
	isolateTestStorage(t)
	path := filepath.Join(t.TempDir(), "broken.csv")
	if err := os.WriteFile(path, []byte("ID,amount\n"+strings.Repeat("0001,1.23\n", 100)+"\"unterminated,2"), 0600); err != nil {
		t.Fatal(err)
	}
	wb, err := OpenWorkbook(path)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := wb.PreviewRows(context.Background(), wb.Sheets[0], 80, 40)
	if err != nil || len(rows) != 80 {
		t.Fatal(len(rows), err)
	}
	if _, err := wb.BuildIndex(wb.Sheets[0], nil, nil); err == nil {
		t.Fatal("preview was mistaken for complete validated data")
	}
}
