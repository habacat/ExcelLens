package server

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"excellens/internal/formats"
	"excellens/internal/workbook"
)

func TestDistinctQueryBeyondLimitAndCompleteCache(t *testing.T) {
	var csv strings.Builder
	csv.WriteString("code,group\n")
	for i := range formats.FilterSetValues + 1 {
		fmt.Fprintf(&csv, "code%04d,普通\n", i)
	}
	csv.WriteString("ABC,北京\nabc,北京作废\nABC,上海\n")
	file := filepath.Join(t.TempDir(), "distinct.csv")
	if err := os.WriteFile(file, []byte(csv.String()), 0600); err != nil {
		t.Fatal(err)
	}
	app := openTreeTestApp(t, file)
	wb := app.currentWorkbook()
	base := "/api/filter/distinct?headerRow=1&sheet=" + url.QueryEscape(wb.Sheets[0].Name)
	type response struct {
		Values            []workbook.DistinctValue
		Cached, Truncated bool
	}
	get := func(col int, query string, advanced bool) response {
		path := fmt.Sprintf("%s&column=%d&q=%s", base, col, url.QueryEscape(query))
		if advanced {
			path += "&advanced=1"
		}
		return decodeResponse[response](t, analysisRequest(t, app, "GET", path, ""))
	}
	if all := get(1, "", false); !all.Truncated || len(all.Values) != formats.FilterSetValues {
		t.Fatalf("expected a bounded initial list, got %d items", len(all.Values))
	}
	if hits := get(1, "abC", false); hits.Truncated || len(hits.Values) != 2 {
		t.Fatalf("missing late plain matches: %+v", hits)
	}
	if hits := get(1, `~"^ABC$"`, true); hits.Truncated || len(hits.Values) != 1 || hits.Values[0] != (workbook.DistinctValue{Value: "ABC", Count: 2}) {
		t.Fatalf("wrong late matches or counts: %+v", hits)
	}
	if all := get(1, "", false); !all.Cached || !all.Truncated || len(all.Values) != formats.FilterSetValues {
		t.Fatal("search replaced the bounded unfiltered list")
	}
	get(2, "", false)
	if hits := get(2, "(北京 OR 上海) NOT 作废", true); !hits.Cached || hits.Truncated || len(hits.Values) != 2 {
		t.Fatalf("complete cache: %+v", hits)
	}
	if all := get(2, "", false); !all.Cached || len(all.Values) != 4 {
		t.Fatal("query mutated shared options")
	}
	for suffix, status := range map[string]int{"&advanced=1&q=%28": 400, "&workbookKey=other": 409} {
		if out := analysisRequest(t, app, "GET", base+"&column=2"+suffix, ""); out.Code != status {
			t.Errorf("query %s: %d, want %d", suffix, out.Code, status)
		}
	}
}
