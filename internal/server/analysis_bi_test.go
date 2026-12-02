package server

import (
	"encoding/json"
	"strconv"
	"testing"

	"excellens/internal/analysis"
)

func TestAnalysisDashboardConfigAndBIQueryHTTP(t *testing.T) {
	app, _ := setupProApp(t)
	sheet := app.currentWorkbook().Sheets[0].Name

	// 1. Save a v7 report using formula + median + yoy_pct
	saveBody, _ := json.Marshal(map[string]any{
		"name": "毛利与同比",
		"query": analysis.Query{
			Source:    "wb:" + sheet,
			HeaderRow: 1,
			Rows:      []string{"C1"},
			Sort:      "label_asc",
			Precision: 2,
			Metrics: []analysis.Metric{
				{Field: "C3", Aggregate: "sum", Comparison: "yoy_pct"},
				{Aggregate: "formula", Formula: "SUM([C3]) / COUNT()", Name: "均值公式"},
				{Field: "C3", Aggregate: "median", Name: "中位数"},
			},
		},
	})
	rec := analysisRequest(t, app, "POST", "/api/analysis/report", string(saveBody))
	if rec.Code != 200 {
		t.Fatalf("save report status=%d body=%s", rec.Code, rec.Body.String())
	}
	var saved struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &saved); err != nil || saved.ID == "" {
		t.Fatalf("save report response invalid: %s", rec.Body.String())
	}

	// 2. Save DashboardConfig via /api/analysis/dashboard/config
	cfgBody, _ := json.Marshal(map[string]any{
		"config": analysis.DashboardConfig{
			Linkage: true,
			Widgets: []analysis.DashboardWidget{{
				ReportID:      saved.ID,
				ColSpan:       2,
				ViewMode:      "chart",
				ChartType:     "combo",
				ShowLabels:    true,
				ReferenceLine: &analysis.DashboardRefLine{Mode: "mean", Label: "均值"},
			}},
			Slicers: []analysis.DashboardSlicer{{
				ID: "slicer-region", Label: "地区", Source: "wb:" + sheet, Field: "C1", Mode: "in",
			}},
		},
	})
	rec = analysisRequest(t, app, "POST", "/api/analysis/dashboard/config", string(cfgBody))
	if rec.Code != 200 {
		t.Fatalf("save dashboard config status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 3. Verify GET /api/analysis/workspace returns dashboardConfig
	rec = analysisRequest(t, app, "GET", "/api/analysis/workspace", "")
	if rec.Code != 200 {
		t.Fatalf("get workspace status=%d body=%s", rec.Code, rec.Body.String())
	}
	var wsResp struct {
		DashboardConfig *analysis.DashboardConfig `json:"dashboardConfig"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &wsResp); err != nil || wsResp.DashboardConfig == nil || !wsResp.DashboardConfig.Linkage || len(wsResp.DashboardConfig.Widgets) != 1 {
		t.Fatalf("workspace missing dashboardConfig: %s", rec.Body.String())
	}

	// 4. Reject unknown reportId in dashboardConfig
	badCfg, _ := json.Marshal(map[string]any{
		"config": analysis.DashboardConfig{
			Widgets: []analysis.DashboardWidget{{ReportID: "nonexistent"}},
		},
	})
	rec = analysisRequest(t, app, "POST", "/api/analysis/dashboard/config", string(badCfg))
	if rec.Code != 400 {
		t.Fatalf("expected 400 for unknown report widget, got %d", rec.Code)
	}

	// 5. Deleting report removes its widget from dashboardConfig
	delBody, _ := json.Marshal(map[string]string{"id": saved.ID, "kind": "report"})
	rec = analysisRequest(t, app, "POST", "/api/analysis/delete", string(delBody))
	if rec.Code != 200 {
		t.Fatalf("delete report status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = analysisRequest(t, app, "GET", "/api/analysis/workspace", "")
	wsResp.DashboardConfig = nil
	if err := json.Unmarshal(rec.Body.Bytes(), &wsResp); err != nil || wsResp.DashboardConfig == nil || len(wsResp.DashboardConfig.Widgets) != 0 {
		t.Fatalf("deleted report widget not cleaned up: %s", rec.Body.String())
	}
}

func TestAnalysisStartsTwelveTransformQueryViaHTTP(t *testing.T) {
	app, _ := setupProApp(t)
	q := analysis.Query{Source: "wb:" + app.currentWorkbook().Sheets[0].Name, HeaderRow: 1, Aggregate: "count"}
	for i := 0; i < 12; i++ {
		q.Transforms = append(q.Transforms, analysis.Transform{ID: "D_" + strconv.Itoa(i), Name: "副本", Op: "text", Source: "C1"})
	}
	body, _ := json.Marshal(q)
	job := decodeResponse[struct{ JobID string }](t, analysisRequest(t, app, "POST", "/api/analysis/query/start", string(body)))
	result := waitCompositionAnalysis(t, app.getAnalysisJob(job.JobID), "done")
	if result.Included == 0 {
		t.Fatal("no rows analyzed")
	}
	q.Transforms = append(q.Transforms, analysis.Transform{ID: "D_extra", Name: "额外", Op: "text", Source: "C1"})
	body, _ = json.Marshal(q)
	if rec := analysisRequest(t, app, "POST", "/api/analysis/query/start", string(body)); rec.Code != 400 {
		t.Fatalf("extra transform: %d", rec.Code)
	}
}
