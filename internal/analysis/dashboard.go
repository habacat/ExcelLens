package analysis

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

const MaxDashboardSlicers = 12

// BindDashboardFilters resolves each active slicer against this report's full
// schema, including columns that are absent from its original projection.
func BindDashboardFilters(filters []Filter, fields []Field, transforms []Transform) ([]Filter, error) {
	if len(filters) == 0 {
		return nil, nil
	}
	if len(filters) > MaxDashboardSlicers+1 {
		return nil, fmt.Errorf("维度、条件或计算列超出限制")
	}
	bound := make([]Filter, len(filters))
	for i, f := range filters {
		match := ""
		ambiguous := false
		consider := func(id, name string) {
			if id == f.Field {
				match = id
			} else if match != f.Field && strings.EqualFold(name, f.Field) {
				ambiguous = match != ""
				match = id
			}
		}
		if f.Field == "" {
			return nil, fmt.Errorf("仪表板筛选缺少字段")
		}
		for _, field := range fields {
			consider(field.ID, field.Name)
		}
		for _, t := range transforms {
			consider(t.ID, t.Name)
		}
		if match == "" {
			return nil, fmt.Errorf("字段 %s 不存在", f.Field)
		}
		if ambiguous && match != f.Field {
			return nil, fmt.Errorf("筛选字段 %s 重名，请指定字段标识", f.Field)
		}
		f.Field = match
		bound[i] = f
	}
	return bound, nil
}

type DashboardRefLine struct {
	Mode  string `json:"mode"`            // "", "mean", "median", "fixed"
	Value string `json:"value,omitempty"` // exact decimal string when mode == "fixed"
	Label string `json:"label,omitempty"` // optional custom label
}

type DashboardWidget struct {
	ReportID      string            `json:"reportId"`
	ColSpan       int               `json:"colSpan,omitempty"`   // 0 (auto), 1, 2, 3
	ViewMode      string            `json:"viewMode,omitempty"`  // "", "chart", "table", "kpi"
	ChartType     string            `json:"chartType,omitempty"` // optional chart override
	ShowLabels    bool              `json:"showLabels,omitempty"`
	ReferenceLine *DashboardRefLine `json:"referenceLine,omitempty"`
}

type DashboardSlicer struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	Source string `json:"source,omitempty"` // bound source ID, or "" to match field name across sources
	Field  string `json:"field"`            // field ID or field name
	Mode   string `json:"mode,omitempty"`   // "", "in", "range", "search"
}

type DashboardConfig struct {
	Widgets []DashboardWidget `json:"widgets,omitempty"`
	Slicers []DashboardSlicer `json:"slicers,omitempty"`
	Linkage bool              `json:"linkage,omitempty"`
}

func ValidateDashboardConfig(cfg *DashboardConfig, knownReports map[string]bool) error {
	if cfg == nil {
		return nil
	}
	if len(cfg.Widgets) > MaxReports {
		return fmt.Errorf("仪表板组件数量超过上限 %d", MaxReports)
	}
	if len(cfg.Slicers) > MaxDashboardSlicers {
		return fmt.Errorf("仪表板全局筛选器数量超过上限 %d", MaxDashboardSlicers)
	}
	seenWidget := make(map[string]bool, len(cfg.Widgets))
	for _, w := range cfg.Widgets {
		if w.ReportID == "" || len(w.ReportID) > 64 || seenWidget[w.ReportID] {
			return fmt.Errorf("仪表板组件标识无效或重复")
		}
		if knownReports != nil && !knownReports[w.ReportID] {
			return fmt.Errorf("仪表板组件引用了不存在的报表")
		}
		seenWidget[w.ReportID] = true
		if w.ColSpan < 0 || w.ColSpan > 3 {
			return fmt.Errorf("仪表板组件列宽无效")
		}
		switch w.ViewMode {
		case "", "chart", "table", "kpi":
		default:
			return fmt.Errorf("仪表板组件展示模式无效")
		}
		if len(w.ChartType) > 32 {
			return fmt.Errorf("仪表板图表类型无效")
		}
		for i := 0; i < len(w.ChartType); i++ {
			c := w.ChartType[i]
			lowerOrDigit := c >= 'a' && c <= 'z' || c >= '0' && c <= '9'
			if !lowerOrDigit && c != '_' {
				return fmt.Errorf("仪表板图表类型无效")
			}
		}
		if ref := w.ReferenceLine; ref != nil {
			switch ref.Mode {
			case "", "mean", "median":
			case "fixed":
				if _, ok := Decimal(ref.Value); !ok {
					return fmt.Errorf("参考线目标值需要有效数字")
				}
			default:
				return fmt.Errorf("参考线模式无效")
			}
			if !utf8.ValidString(ref.Label) || utf8.RuneCountInString(ref.Label) > 40 {
				return fmt.Errorf("参考线标签过长")
			}
		}
	}
	seenSlicer := make(map[string]bool, len(cfg.Slicers))
	for _, s := range cfg.Slicers {
		if s.ID == "" || len(s.ID) > 64 || seenSlicer[s.ID] {
			return fmt.Errorf("全局筛选器标识无效或重复")
		}
		seenSlicer[s.ID] = true
		if !NameValid(s.Label) || strings.TrimSpace(s.Field) == "" || len(s.Field) > 80 || len(s.Source) > 512 {
			return fmt.Errorf("全局筛选器字段或名称无效")
		}
		switch s.Mode {
		case "", "in", "range", "search":
		default:
			return fmt.Errorf("全局筛选器类型无效")
		}
	}
	return nil
}

func WorkspaceUsesV7(w Workspace) bool {
	if w.DashboardConfig != nil {
		return true
	}
	for _, r := range w.Reports {
		if QueryUsesV7(r.Query) {
			return true
		}
	}
	return false
}
