package server

import (
	"cmp"
	"container/heap"
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strconv"
	"strings"

	"excellens/internal/analysis"
	"excellens/internal/sheetsql"
	"excellens/internal/workbook"
)

var errSQLPageDone = errors.New("SQL page complete")

type sqlSortValue struct {
	text string
	num  analysis.ExactNum
	kind int
}

func sqlSortCell(c workbook.CellData, exists, textAmounts bool) sqlSortValue {
	if !exists {
		return sqlSortValue{}
	}
	if x, ok := sourceCellExact(textAmounts, c); ok {
		return sqlSortValue{num: x, kind: 1, text: c.Raw}
	}
	return sqlSortValue{text: c.Raw, kind: 2}
}
func (a sqlSortValue) cmp(b sqlSortValue) int {
	if a.kind != b.kind {
		return cmp.Compare(a.kind, b.kind)
	}
	if a.kind == 1 {
		return a.num.Cmp(b.num)
	}
	return strings.Compare(a.text, b.text)
}

type sqlOrderedRow struct {
	row   sqlResultRow
	keys  []sqlSortValue
	bytes int
}
type sqlHeap struct {
	rows  []sqlOrderedRow
	order []sheetsql.Sort
}

func (h sqlHeap) compare(a, b sqlOrderedRow) int {
	for i, k := range a.keys {
		v := k.cmp(b.keys[i])
		if v != 0 {
			if h.order[i].Desc {
				return -v
			}
			return v
		}
	}
	return cmp.Compare(a.row.Number, b.row.Number)
}
func (h sqlHeap) Len() int           { return len(h.rows) }
func (h sqlHeap) Less(i, j int) bool { return h.compare(h.rows[i], h.rows[j]) > 0 }
func (h sqlHeap) Swap(i, j int)      { h.rows[i], h.rows[j] = h.rows[j], h.rows[i] }
func (h *sqlHeap) Push(x any)        { h.rows = append(h.rows, x.(sqlOrderedRow)) }
func (h *sqlHeap) Pop() any {
	i := len(h.rows) - 1
	x := h.rows[i]
	h.rows[i] = sqlOrderedRow{}
	h.rows = h.rows[:i]
	return x
}

func (s *sqlSheet) selectSQL(ctx context.Context, st sheetsql.Statement, cols []int, tests []sqlTest, off, n int, out *sheetSQLResult) error {
	var keys []int
	for _, o := range st.Order {
		name := o.Field
		foundAlias := false
		for _, f := range st.Fields {
			if f.Alias != "" && o.Field.Matches(f.Alias) {
				if foundAlias {
					return fmt.Errorf("ambiguous ORDER BY %s", o.Field.Text)
				}
				name = f.Identifier
				foundAlias = true
			}
		}
		c, e := s.resolve(name)
		if e != nil {
			return e
		}
		s.columns = append(s.columns, c)
		keys = append(keys, c)
	}
	s.scanColumns()
	if n == 0 {
		return nil
	}
	h := sqlHeap{order: st.Order}
	skip := 0
	if len(keys) == 0 && len(tests) == 0 && len(s.overlayRows) == 0 {
		skip, off = off, 0
	}
	size, matched := 0, 0
	err := s.scan(ctx, tests, skip, func(r sqlInput) error {
		matched++
		if len(keys) == 0 {
			if matched <= off {
				return nil
			}
			if len(out.Rows) == sheetsql.PageSize {
				out.More = true
				return errSQLPageDone
			}
		}
		row := sqlOrderedRow{row: sqlResultRow{Number: r.row}, bytes: 64 + len(cols)*32}
		for _, k := range keys {
			c, ok := r.cell(k)
			if c.CacheMissing {
				return fmt.Errorf("missing formula value in ORDER BY at row %d", r.row)
			}
			row.keys = append(row.keys, sqlSortCell(c, ok, s.textAmounts))
			row.bytes += len(c.Raw) + 64
		}
		if len(keys) > 0 && h.Len() == off+n && h.compare(row, h.rows[0]) >= 0 {
			return nil
		}
		row.row.Values = make([]*string, len(cols))
		for i, col := range cols {
			c, ok := r.cell(col)
			if c.CacheMissing {
				row.row.Uncached = append(row.row.Uncached, i)
			}
			if ok {
				raw := c.Raw
				row.row.Values[i] = &raw
				row.bytes += len(c.Raw)
			}
		}
		if len(keys) > 0 {
			if h.Len() == off+n {
				size -= heap.Pop(&h).(sqlOrderedRow).bytes
			}
			heap.Push(&h, row)
		} else {
			out.Rows = append(out.Rows, row.row)
			out.Missing += len(row.row.Uncached)
		}
		size += row.bytes
		if size > sqlResultBytes && len(keys) == 0 || size > 32<<20 {
			return errors.New("SQL result exceeds memory limit; narrow the projection or filter")
		}
		if len(keys) == 0 && matched-off == n {
			return errSQLPageDone
		}
		return nil
	})
	if err != nil && !errors.Is(err, errSQLPageDone) {
		return err
	}
	if len(keys) > 0 {
		slices.SortFunc(h.rows, h.compare)
		size = 0
		for _, r := range h.rows[min(off, h.Len()):] {
			if len(out.Rows) == sheetsql.PageSize {
				out.More = true
				break
			}
			size += r.bytes
			if size > sqlResultBytes {
				return errors.New("SQL result page exceeds 4 MiB")
			}
			out.Rows = append(out.Rows, r.row)
			out.Missing += len(r.row.Uncached)
		}
	}
	return nil
}

func sqlGroupKey(c workbook.CellData) string {
	switch c.Type {
	case "n", "":
		if x, ok := analysis.Decimal(c.Raw); ok {
			return "n" + analysis.ExactDecimalString(x)
		}
		return "n" + c.Raw
	case "b":
		return "b" + c.Raw
	case "d":
		return "d" + c.Raw
	case "e":
		return "e" + c.Raw
	}
	return "t" + c.Raw
}

func (s *sqlSheet) aggregateSQL(ctx context.Context, st sheetsql.Statement, cols []int, tests []sqlTest, off, n int, out *sheetSQLResult) error {
	if len(st.Fields) == 1 && st.Fields[0].Function == "COUNT" && st.Fields[0].Wildcard() && len(st.Groups) == 0 && len(st.Order) == 0 && len(tests) == 0 {
		count := s.idx.RowCount() - s.idx.FindRowOffset(s.header+1)
		for _, r := range s.overlayRows {
			if r <= s.header {
				continue
			}
			pos := s.idx.FindRowOffset(r)
			if pos == s.idx.RowCount() || s.idx.RowAt(pos).Number != r {
				count++
			}
		}
		if off == 0 && n > 0 {
			value := strconv.Itoa(count)
			out.Rows = append(out.Rows, sqlResultRow{Values: []*string{&value}})
		}
		return nil
	}
	q := analysis.Query{Source: "wb:" + s.sheet, HeaderRow: s.header, Precision: 10}
	var fields []analysis.Field
	var groupCols []int
	var valueCols []int
	var valueIDs []string
	metricFields := map[int]string{}
	groups := map[int]int{}
	metrics := make([]int, len(cols))
	addField := func() string {
		id := "C" + strconv.Itoa(len(fields)+1)
		fields = append(fields, analysis.Field{ID: id, Name: id, Column: len(fields) + 1})
		return id
	}
	for _, g := range st.Groups {
		col, e := s.resolve(g)
		if e != nil {
			return e
		}
		if _, ok := groups[col]; ok {
			return fmt.Errorf("duplicate GROUP BY field %s", g.Text)
		}
		groups[col] = len(groupCols)
		groupCols = append(groupCols, col)
		s.columns = append(s.columns, col)
		q.Rows = append(q.Rows, addField())
	}
	for i, f := range st.Fields {
		if f.Function == "" {
			if _, ok := groups[cols[i]]; !ok {
				return fmt.Errorf("add %s to GROUP BY", f.Text)
			}
			continue
		}
		id := ""
		if cols[i] >= 0 {
			id = metricFields[cols[i]]
			if id == "" {
				id = addField()
				metricFields[cols[i]] = id
				valueIDs = append(valueIDs, id)
				valueCols = append(valueCols, cols[i])
			}
		}
		op := strings.ToLower(f.Function)
		if op == "avg" {
			op = "average"
		}
		metrics[i] = len(q.Metrics)
		q.Metrics = append(q.Metrics, analysis.Metric{Field: id, Aggregate: op})
	}
	if len(q.Metrics) == 0 {
		q.Metrics = []analysis.Metric{{Aggregate: "count"}}
	}
	if len(fields) == 0 {
		addField()
	}
	var orderIdx []int
	for _, o := range st.Order {
		idx := -1
		for i, f := range st.Fields {
			if o.Field.Matches(f.Label()) || (f.Function == "" && o.Field.Matches(f.Text)) {
				if idx != -1 {
					return fmt.Errorf("ambiguous ORDER BY %s", o.Field.Text)
				}
				idx = i
			}
		}
		if idx < 0 {
			return fmt.Errorf("ORDER BY requires a selected field or aggregate alias: %s", o.Field.Text)
		}
		orderIdx = append(orderIdx, idx)
	}
	if n == 0 {
		return nil
	}
	s.scanColumns()
	// Group keys are encoded separately from measure values so that an empty text
	// and a missing cell cannot merge, and the same column can also be summed.
	result, err := analysis.Run(ctx, q, fields, func(ctx context.Context, _ []string, visit func(analysis.Record) error) error {
		values := make(map[string]analysis.Value, len(fields))
		return s.scan(ctx, tests, 0, func(row sqlInput) error {
			for i, col := range groupCols {
				c, ok := row.cell(col)
				if c.CacheMissing {
					return fmt.Errorf("missing formula value in GROUP BY at row %d", row.row)
				}
				if s.wb.Format == "sqlite" && ambiguousSQLitePlaceholder(c.Raw) {
					return errors.New("SQLite retained an ambiguous NULL/BLOB marker in the grouping column")
				}
				text := ""
				if ok {
					text = sqlGroupKey(c)

				}
				values[q.Rows[i]] = analysis.Value{Text: text}
			}
			for i, col := range valueCols {
				c, ok := row.cell(col)
				if s.wb.Format == "sqlite" && ambiguousSQLitePlaceholder(c.Raw) {
					return errors.New("SQLite retained an ambiguous NULL/BLOB marker in the aggregate column")
				}
				if !ok {
					values[valueIDs[i]] = analysis.Value{MissingCache: c.CacheMissing}
					continue
				}
				v := makeAnalysisValue(s.textAmounts, false, c)
				if v.Text == "" {
					v.Text = " "
				}
				values[valueIDs[i]] = v
			}
			return visit(analysis.Record{Number: row.row, Values: values})
		})
	}, nil)
	if err != nil {
		return err
	}
	out.Missing = int(result.MissingFormulaCaches)

	ordered := sqlHeap{order: st.Order}
	add := func(keys []string, ms []analysis.Cell) {
		r := sqlOrderedRow{row: sqlResultRow{Values: make([]*string, len(cols)), Number: len(ordered.rows) + 1}}
		for i, f := range st.Fields {
			if f.Function == "" {
				text := keys[groups[cols[i]]]
				if text != "" {
					v := text[1:]
					r.row.Values[i] = &v
				}
			} else {
				v := ms[metrics[i]]
				if v.Count > 0 || f.Function == "COUNT" {
					text := v.Exact
					r.row.Values[i] = &text
				}
			}
		}
		for _, i := range orderIdx {
			k := sqlSortValue{}
			if v := r.row.Values[i]; v != nil {
				k = sqlSortValue{kind: 2, text: *v}
				if st.Fields[i].Function != "" || strings.HasPrefix(keys[groups[cols[i]]], "n") {
					if x, ok := new(big.Rat).SetString(*v); ok {
						k.kind = 1
						k.num = analysis.ExactNumFromRat(x)
					}
				}
			}
			r.keys = append(r.keys, k)
		}
		ordered.rows = append(ordered.rows, r)
	}
	if len(groupCols) == 0 {
		add(nil, result.MetricGrand)
	} else {
		for _, r := range result.Rows {
			add(r.Keys, r.MetricTotals)
		}
	}
	if result.Truncated {
		return errors.New("group limit reached; narrow the query")
	}
	if len(st.Order) > 0 {
		slices.SortStableFunc(ordered.rows, ordered.compare)
	}
	budget := sqlResultBytes
	for _, r := range ordered.rows[min(off, ordered.Len()):min(off+n, ordered.Len())] {
		if len(out.Rows) == sheetsql.PageSize {
			out.More = true
			break
		}
		r.row.Number = 0
		for _, v := range r.row.Values {
			if v != nil {
				budget -= len(*v) + 32
			}
		}
		if budget < 0 {
			return errors.New("SQL result page exceeds 4 MiB")
		}
		out.Rows = append(out.Rows, r.row)
	}
	return nil
}
