package workbook

import (
	"context"
	"errors"
	"strings"

	"excellens/internal/formats"
	"excellens/internal/searchtext"
	"excellens/internal/sourceview"
)

type FilterRule = sourceview.FilterRule
type SortKey = sourceview.SortKey

type FilterOptions struct {
	// HeaderRow is a real Excel row number, not an index into the compact
	// row-offset list. Header rows are retained and never tested as data.
	HeaderRow  int
	SortColumn int
	Descending bool
	SortKeys   []SortKey
	// Phase reports sorting/merging after the source scan, without exposing
	// partial row orders. Optional; not part of the saved view description.
	Phase func(stage string, done, total int) `json:"-"`
}

type DistinctValue struct {
	ValueID string `json:"valueId,omitempty"`
	Value   string `json:"value"`
	Count   int    `json:"count"`
}

// FilterSheet evaluates every indexed row while decoding only the columns used
// by the active predicates. The returned values are positions in idx.Rows and
// remain sorted, allowing fast paging and row-address lookup.
func (w *Workbook) FilterSheet(idx *SheetIndex, rules []FilterRule, cancel <-chan struct{}, progress func(done, total int)) ([]int, error) {
	return w.FilterSheetWithOptions(idx, rules, FilterOptions{}, cancel, progress)
}

// compiledFilterRule avoids repeated string folding and O(2500) linear scans
// of the same permitted-values list for every physical worksheet row.
type compiledFilterRule struct {
	FilterRule
	slot              int
	query             searchtext.Query
	keys              map[filterKey]struct{}
	allowed           map[string]struct{}
	allowedExact      map[string]struct{} // frequent case-sensitive hit avoids folding allocation
	numericValue      float64
	hasNumeric        bool
	sharedMatch       []bool // pre-evaluated on w.Shared for XLSX value rules
	sharedAlwaysFalse bool   // gt/gte/lt/lte always false on text SST cells
	invalidSSTMatch   bool   // match result for "[共享字符串索引无效]"
}

func compileFilterRule(rule FilterRule, slot int) compiledFilterRule {
	trimmed := strings.TrimSpace(rule.Value)
	compiled := compiledFilterRule{
		FilterRule: rule,
		slot:       slot,
		query:      searchtext.CompileLower(strings.ToLower(trimmed)),
	}
	if rule.Operator == "in" || rule.Operator == "inExact" {
		if len(rule.ValueIDs) != 0 {
			compiled.keys = make(map[filterKey]struct{}, len(rule.ValueIDs))
			for _, id := range rule.ValueIDs {
				if key, ok := parseFilterKey(id, rule.Operator == "inExact"); ok {
					compiled.keys[key] = struct{}{}
				}
			}
		}
		if rule.Operator == "in" {
			compiled.allowed = make(map[string]struct{}, len(rule.Values))
		}
		compiled.allowedExact = make(map[string]struct{}, len(rule.Values))
		for _, value := range rule.Values {
			compiled.allowedExact[value] = struct{}{}
			if compiled.allowed != nil {
				compiled.allowed[filterFoldKey(value)] = struct{}{}
			}
		}
	}
	if compiled.Operator == "equals" || compiled.Operator == "notEquals" || compiled.Operator == "gt" || compiled.Operator == "gte" || compiled.Operator == "lt" || compiled.Operator == "lte" {
		compiled.numericValue, compiled.hasNumeric = parseFilterNumber(trimmed)
	}
	return compiled
}

func (w *Workbook) FilterSheetWithOptions(idx *SheetIndex, rules []FilterRule, opts FilterOptions, cancel <-chan struct{}, progress func(done, total int)) ([]int, error) {
	ctx := filterCancelContext{Context: context.Background(), cancel: cancel}
	rows, err := w.FilterRowOrder(ctx, idx, rules, opts, progress)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	// Compatibility for existing in-process callers requesting a materialized
	// slice. Production view/export routes retain RowOrder directly.
	positions := make([]int, 0, rows.Len())
	for position := range rows.Iter() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		positions = append(positions, position)
	}
	return positions, nil
}

type filterCancelContext struct {
	context.Context
	cancel <-chan struct{}
}

func (c filterCancelContext) Done() <-chan struct{} { return c.cancel }
func (c filterCancelContext) Err() error {
	select {
	case <-c.cancel:
		return context.Canceled
	default:
		return nil
	}
}

// ValidateFilterSpec checks saved/replayed rules without scanning source rows.
// Execution uses the same validation, so a saved view has no separate DSL.
func ValidateFilterSpec(idx *SheetIndex, rules []FilterRule, opts FilterOptions) error {
	_, err := validatedFilterKeys(idx, rules, opts)
	return err
}

func validatedFilterKeys(idx *SheetIndex, rules []FilterRule, opts FilterOptions) ([]SortKey, error) {
	if len(rules) == 0 && opts.SortColumn == 0 && len(opts.SortKeys) == 0 {
		return nil, errors.New("至少需要一个筛选条件")
	}
	if idx == nil || len(rules) > formats.FilterRuleCount {
		return nil, errors.New("筛选来源无效或超过32个条件")
	}
	if opts.HeaderRow < 0 || opts.HeaderRow > MaxRowsForIndex(idx) || opts.SortColumn < 0 || opts.SortColumn > formats.ExcelColumns {
		return nil, errors.New("筛选表头或排序列无效")
	}
	keys := opts.SortKeys
	if len(keys) == 0 && opts.SortColumn > 0 {
		keys = []SortKey{{Column: opts.SortColumn, Descending: opts.Descending}}
	}
	if len(keys) > formats.SortKeyCount {
		return nil, errors.New("最多允许5个排序条件")
	}
	seenSort := map[int]bool{}
	for _, key := range keys {
		if key.Column < 1 || key.Column > formats.ExcelColumns || seenSort[key.Column] {
			return nil, errors.New("排序列无效或重复")
		}
		if key.Mode != "" && key.Mode != "number" && key.Mode != "text" && key.Mode != "natural" {
			return nil, errors.New("排序方式无效")
		}
		seenSort[key.Column] = true
	}
	for _, rule := range rules {
		if rule.Column < 1 || rule.Column > formats.ExcelColumns {
			return nil, errors.New("筛选列超出范围")
		}
		if !validFilterOperator(rule.Operator) {
			return nil, errors.New("不支持的筛选条件")
		}
		set := rule.Operator == "in" || rule.Operator == "inExact"
		count := len(rule.Values) + len(rule.ValueIDs)
		if set && (count == 0 || count > formats.FilterSetValues) {
			return nil, errors.New("筛选值清单为空或过长")
		}
		for _, id := range rule.ValueIDs {
			if _, ok := parseFilterKey(id, false); !set || !ok {
				return nil, errors.New("筛选选项标识无效")
			}
		}
		if !set && rule.Operator != "blank" && rule.Operator != "notBlank" && strings.TrimSpace(rule.Value) == "" {
			return nil, errors.New("筛选值不能为空")
		}
	}
	return keys, nil
}

func (w *Workbook) FilterRowOrder(ctx context.Context, idx *SheetIndex, rules []FilterRule, opts FilterOptions, progress func(done, total int)) (*RowOrder, error) {
	return w.filterRowOrder(ctx, idx, rules, opts, progress)
}

func hasPercentSuffixFast(s string) bool {
	n := len(s)
	if n == 0 {
		return false
	}
	last := s[n-1]
	if last == '%' {
		return true
	}
	if last > ' ' && last < 0x80 && last != ')' {
		return false
	}
	t := strings.TrimSpace(s)
	if len(t) >= 2 && t[0] == '(' && t[len(t)-1] == ')' {
		t = strings.TrimSpace(t[1 : len(t)-1])
	}
	return strings.HasSuffix(t, "%")
}

func makeSortValue(cell CellData, mode string) sortValue {
	value := filterValue(cell)
	// Compare saved numeric values, not rounded currency strings or date
	// labels. Explicit text mode sorts exactly what the viewer displays.
	if mode != "text" && mode != "natural" && (cell.Type == "" || cell.Type == "n") && cell.Raw != "" {
		value = cell.Raw
	}
	var n float64
	var numeric bool
	var isPercent bool
	if mode != "text" && mode != "natural" && (mode != "" || !isTextCell(cell)) {
		n, numeric = parseFilterNumber(value)
		if numeric && hasPercentSuffixFast(value) {
			n /= 100
			isPercent = true
		}
	}
	key := sortValue{Text: value, Number: n, IsNumber: numeric, IsPercent: isPercent}
	if !numeric && value != "" {
		key.Folded = strings.ToLower(value)
	}
	return key
}

func validFilterOperator(operator string) bool {
	switch operator {
	case "contains", "notContains", "equals", "notEquals", "startsWith", "endsWith", "gt", "gte", "lt", "lte", "blank", "notBlank", "in", "inExact":
		return true
	default:
		return false
	}
}
