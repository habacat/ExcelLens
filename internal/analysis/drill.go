package analysis

import (
	"context"
	"errors"
	"sort"

	"excellens/internal/formats"
)

type DrillRow struct {
	Row      int           `json:"row"`
	Cells    []string      `json:"cells"`
	Sequence int64         `json:"sequence,omitempty"`
	Origin   *SourceOrigin `json:"origin,omitempty"`
}

type DrillResult struct {
	Fields  []Field    `json:"fields"`
	Rows    []DrillRow `json:"rows"`
	HasMore bool       `json:"hasMore"`
	Scanned int64      `json:"scanned"`
}

// Drill repeats the *same filters and transforms* as the pivot, returning
// physical Excel row identifiers. It never reconstructs detail from rounded
// aggregates (which would be lossy).
func Drill(ctx context.Context, q Query, fields []Field, keys []string, colKey string, offset, limit int, scan Scan) (DrillResult, error) {
	var column *string
	if len(q.Columns) > 0 {
		column = &colKey
	}
	return DrillScope(ctx, q, fields, keys, column, offset, limit, scan)
}

// A nil column means the row subtotal across every column; a pointer to ""
// selects the actual blank column category. Legacy Drill keeps its old rule.
func DrillScope(ctx context.Context, q Query, fields []Field, keys []string, column *string, offset, limit int, scan Scan) (DrillResult, error) {
	var res DrillResult
	if err := Validate(q, fields); err != nil {
		return res, err
	}
	if validateDetailKeys(q, keys) != nil || column != nil && len(q.Columns) == 0 || offset < 0 || offset > formats.ExcelRows || limit < 1 || limit > 200 {
		return res, errors.New("下钻范围无效")
	}
	// The UI displays a bounded number of columns, but filters and pivot
	// dimensions may reference any of the 256 available source columns.
	// Validating only the displayed prefix rejects valid drill-through on
	// wide investment ledgers. Load every required predicate column while
	// transferring at most 40 detail columns to the browser.
	prepared, err := compileQueryFilters(q)
	if err != nil {
		return res, err
	}
	compiledSteps := compileTransforms(q.Transforms)
	res.Fields = fields[:min(40, len(fields))]
	need := required(q)
	for _, f := range res.Fields {
		need = append(need, f.ID)
	}
	sort.Strings(need)
	need = unique(need)
	matched := 0
	err = scan(ctx, need, func(rec Record) error {
		res.Scanned++
		vals, err := withCompiledTransforms(ctx, rec, compiledSteps)
		if err != nil {
			return err
		}
		if !prepared.matches(vals) {
			return nil
		}
		for i, id := range q.Rows[:len(keys)] {
			if vals[id].Text != keys[i] {
				return nil
			}
		}
		if column != nil && vals[q.Columns[0]].Text != *column {
			return nil
		}
		matched++
		if matched <= offset {
			return nil
		}
		if len(res.Rows) >= limit {
			res.HasMore = true
			return errDrillStop
		}
		cells := make([]string, len(res.Fields))
		for i, f := range res.Fields {
			cells[i] = vals[f.ID].Text
		}
		res.Rows = append(res.Rows, DrillRow{Row: rec.Number, Cells: cells, Sequence: rec.Sequence, Origin: rec.Origin})
		return nil
	})
	if err != nil && !errors.Is(err, errDrillStop) {
		return res, err
	}
	return res, nil
}

var errDrillStop = errors.New("drill page complete")

func unique(in []string) []string {
	if len(in) == 0 {
		return in
	}
	out := in[:1]
	for _, s := range in[1:] {
		if s != out[len(out)-1] {
			out = append(out, s)
		}
	}
	return out
}

// CollectDetails materializes a *bounded*, explicitly requested set of source
// rows into an editable snapshot. It does not mutate source data. Unlike paged
// Drill, it makes just one pass, preserving physical source-row provenance and
// the output of non-destructive calculated columns. A nil keys slice means
// "all records passing the filters"; non-nil keys select a particular group.
//
// Returned columns are: source row number, the selected original fields, then
// computed columns. It stops after the first additional matching row so the
// caller can explain truncation without ever claiming a complete extract.
func CollectDetails(ctx context.Context, q Query, fields []Field, keys []string, colKey string, limit int, scan Scan) ([]string, [][]string, bool, error) {
	var column *string
	if keys != nil && len(q.Columns) > 0 {
		column = &colKey
	}
	return CollectDetailsScope(ctx, q, fields, keys, column, limit, scan)
}

func CollectDetailsScope(ctx context.Context, q Query, fields []Field, keys []string, column *string, limit int, scan Scan) ([]string, [][]string, bool, error) {
	if err := Validate(q, fields); err != nil {
		return nil, nil, false, err
	}
	if keys != nil && validateDetailKeys(q, keys) != nil || column != nil && len(q.Columns) == 0 {
		return nil, nil, false, errors.New("明细分组条件与透视维度不匹配")
	}
	if limit < 1 || limit > 10000 {
		return nil, nil, false, errors.New("明细提取行数超出限制")
	}
	prepared, err := compileQueryFilters(q)
	if err != nil {
		return nil, nil, false, err
	}
	compiledSteps := compileTransforms(q.Transforms)
	// Reserve one column for the immutable original row number and up to
	// twelve additional transform fields. This respects the edit-sheet width.
	provenance := detailOriginColumns(q)
	maxOriginal := min(len(fields), MaxSheetCols-len(provenance)-len(q.Transforms))
	maxOriginal = min(maxOriginal, 80-len(required(q)))
	if maxOriginal < 0 {
		maxOriginal = 0
	}
	if maxOriginal > 60 {
		maxOriginal = 60
	}
	outputFields := fields[:maxOriginal]
	columns := make([]string, 0, 1+len(outputFields)+len(q.Transforms))
	columns = append(columns, provenance...)
	need := required(q)
	for _, f := range outputFields {
		columns = append(columns, f.Name)
		need = append(need, f.ID)
	}
	for _, step := range q.Transforms {
		columns = append(columns, step.Name)
	}
	sort.Strings(need)
	need = unique(need)
	rows := make([][]string, 0, min(limit, 256))
	truncated := false
	err = scan(ctx, need, func(rec Record) error {
		vals, err := withCompiledTransforms(ctx, rec, compiledSteps)
		if err != nil {
			return err
		}
		if !prepared.matches(vals) {
			return nil
		}
		if keys != nil {
			for i, field := range q.Rows[:len(keys)] {
				if vals[field].Text != keys[i] {
					return nil
				}
			}
		}
		if column != nil && vals[q.Columns[0]].Text != *column {
			return nil
		}
		if len(rows) >= limit {
			truncated = true
			return errDrillStop
		}
		row := make([]string, 0, len(columns))
		row = append(row, detailOriginCells(rec, outputFields)...)
		for _, f := range outputFields {
			row = append(row, vals[f.ID].Text)
		}
		for _, step := range q.Transforms {
			row = append(row, vals[step.ID].Text)
		}
		rows = append(rows, row)
		return nil
	})
	if err != nil && !errors.Is(err, errDrillStop) {
		return nil, nil, false, err
	}
	return columns, rows, truncated, nil
}
