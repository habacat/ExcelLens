package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"testing"
	"time"

	"excellens/internal/analysis"
)

func fileSHA256(t *testing.T, path string) string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

func TestRealWorkbookAnalysisPeakMemoryStress(t *testing.T) {
	path := os.Getenv("EXCELLENS_REAL_MEM_WORKBOOK")
	if path == "" {
		t.Skip("optional real-workbook peak memory stress probe; set EXCELLENS_REAL_MEM_WORKBOOK")
	}
	isolateTestStorage(t)
	beforeHash := fileSHA256(t, path)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	a := openTreeTestApp(t, path)
	wb := a.currentWorkbook()
	if wb == nil || len(wb.Sheets) == 0 {
		t.Fatal("opened workbook has no sheets")
	}
	// Pick the sheet with the most rows via the real /api/analysis/fields endpoint.
	headerRow := 1
	if raw := os.Getenv("EXCELLENS_REAL_MEM_HEADER_ROW"); raw != "" {
		if parsed, convErr := strconv.Atoi(raw); convErr == nil && parsed >= 1 {
			headerRow = parsed
		}
	}
	target := wb.Sheets[0]
	var fields []analysis.Field
	bestRows := -1
	for _, s := range wb.Sheets {
		qURL := "/api/analysis/fields?source=" + url.QueryEscape("wb:"+s.Name) + "&headerRow=" + strconv.Itoa(headerRow)
		rec := analysisRequest(t, a, "GET", qURL, "")
		if rec.Code != 200 {
			continue
		}
		var resp struct {
			Fields    []analysis.Field `json:"fields"`
			TotalRows int              `json:"totalRows"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err == nil && len(resp.Fields) > 0 && resp.TotalRows > bestRows {
			bestRows = resp.TotalRows
			target = s
			fields = resp.Fields
		}
	}
	if len(fields) == 0 {
		t.Fatal("no analysis fields found")
	}
	var dimFields []string
	var numField string
	for _, f := range fields {
		if f.Numeric && numField == "" {
			numField = f.ID
		} else if !f.Numeric && len(dimFields) < 2 {
			dimFields = append(dimFields, f.ID)
		}
	}
	if len(dimFields) == 0 {
		dimFields = []string{fields[0].ID}
	}
	if numField == "" {
		numField = fields[len(fields)-1].ID
	}
	q := analysis.Query{
		Source:    "wb:" + target.Name,
		HeaderRow: headerRow,
		Rows:      dimFields,
		Sort:      "value_desc",
		Top:       20,
		TopOther:  true,
		Precision: 4,
		Metrics: []analysis.Metric{
			{Field: numField, Aggregate: "sum", Comparison: "percent_grand"},
			{Field: numField, Aggregate: "average"},
			{Field: numField, Aggregate: "median"},
			{Field: numField, Aggregate: "stddev"},
			{Field: dimFields[0], Aggregate: "distinct"},
			{Field: numField, Aggregate: "sum", Comparison: "rank_parent"},
		},
	}
	job, err := a.startAnalysisTask(wb, q, nil)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-job.done:
	case <-time.After(180 * time.Second):
		job.cancel()
		t.Fatal("real workbook analysis task timed out")
	}
	if job.Status != "done" {
		t.Fatalf("analysis task failed: status=%s err=%s", job.Status, job.Error)
	}
	encoded, err := json.Marshal(job.Result)
	if err != nil {
		t.Fatal(err)
	}
	afterHash := fileSHA256(t, path)
	if beforeHash != afterHash {
		t.Fatalf("source workbook modified: before=%s after=%s", beforeHash, afterHash)
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	peakWS := processPeakWorkingSetBytes()
	elapsed := time.Since(started)
	summary := map[string]any{
		"fileBytes":           info.Size(),
		"sheet":               target.Name,
		"scanned":             job.Result.Scanned,
		"included":            job.Result.Included,
		"resultRows":          len(job.Result.Rows),
		"jsonBytes":           len(encoded),
		"elapsedMs":           elapsed.Milliseconds(),
		"peakWorkingSetBytes": peakWS,
		"heapAllocBytes":      ms.HeapAlloc,
		"heapInuseBytes":      ms.HeapInuse,
		"sysBytes":            ms.Sys,
		"totalAllocBytes":     ms.TotalAlloc,
		"numGC":               ms.NumGC,
		"sourceUnchanged":     true,
	}
	raw, _ := json.Marshal(summary)
	t.Logf("PEAK_MEM_JSON=%s", raw)
}

func TestSyntheticHighCardinalityAnalysisPeakMemoryStress(t *testing.T) {
	if os.Getenv("EXCELLENS_SYNTH_MEM_STRESS") != "1" {
		t.Skip("optional high-cardinality peak memory stress probe; set EXCELLENS_SYNTH_MEM_STRESS=1")
	}
	const totalRows = 150_000
	fields := []analysis.Field{
		{ID: "C1", Name: "大区", Column: 1},
		{ID: "C2", Name: "门店", Column: 2},
		{ID: "C3", Name: "金额", Column: 3, Numeric: true},
		{ID: "C4", Name: "成本", Column: 4, Numeric: true},
		{ID: "C5", Name: "客户号", Column: 5},
	}
	q := analysis.Query{
		Source:    "wb:Stress",
		Rows:      []string{"C1", "C2"},
		Sort:      "value_desc",
		Top:       25,
		TopOther:  true,
		Precision: 4,
		Metrics: []analysis.Metric{
			{Field: "C3", Aggregate: "sum", Comparison: "percent_grand"},
			{Field: "C3", Aggregate: "median"},
			{Field: "C3", Aggregate: "p95"},
			{Field: "C3", Aggregate: "stddev"},
			{Field: "C5", Aggregate: "distinct"},
			{Aggregate: "formula", Formula: "(SUM([C3]) - SUM([C4])) / SUM([C3])", Comparison: "rank_parent"},
		},
	}
	started := time.Now()
	scan := func(_ context.Context, _ []string, visit func(analysis.Record) error) error {
		for i := 0; i < totalRows; i++ {
			region := fmt.Sprintf("R%02d", i%20)
			store := fmt.Sprintf("S%04d", (i/20)%100)
			amt := fmt.Sprintf("%d.%02d", (i*37)%10000+10, i%100)
			cost := fmt.Sprintf("%d.%02d", (i*19)%7000+5, i%100)
			cust := fmt.Sprintf("U%06d", i%40000)
			if err := visit(analysis.Record{
				Number: i + 2,
				Values: map[string]analysis.Value{
					"C1": {Text: region},
					"C2": {Text: store},
					"C3": {Text: amt, Numeric: true},
					"C4": {Text: cost, Numeric: true},
					"C5": {Text: cust},
				},
			}); err != nil {
				return err
			}
		}
		return nil
	}
	res, err := analysis.Run(t.Context(), q, fields, scan, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rows) != 26 || !res.Rows[25].IsOther || res.Rows[25].OtherCount != 1975 {
		t.Fatalf("unexpected TopOther rollup result: rows=%d last=%+v", len(res.Rows), res.Rows[len(res.Rows)-1])
	}
	encoded, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	peakWS := processPeakWorkingSetBytes()
	elapsed := time.Since(started)
	summary := map[string]any{
		"scanned":             res.Scanned,
		"included":            res.Included,
		"groupsTotal":         2000,
		"resultRows":          len(res.Rows),
		"otherMergedGroups":   res.Rows[25].OtherCount,
		"jsonBytes":           len(encoded),
		"elapsedMs":           elapsed.Milliseconds(),
		"peakWorkingSetBytes": peakWS,
		"heapAllocBytes":      ms.HeapAlloc,
		"heapInuseBytes":      ms.HeapInuse,
		"sysBytes":            ms.Sys,
		"totalAllocBytes":     ms.TotalAlloc,
		"numGC":               ms.NumGC,
	}
	raw, _ := json.Marshal(summary)
	t.Logf("PEAK_MEM_JSON=%s", raw)
}
