package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"excellens/internal/analysis"
	"excellens/internal/sheetsql"
	"excellens/internal/workbook"
)

type sqlBinder struct {
	app      *App
	wb       *workbook.Workbook
	req      sheetSQLRequest
	plan     *sqlExecutionPlan
	editProj *editGridProjection
}

func (b *sqlBinder) physical(ctx context.Context, table sheetsql.Identifier, alias string, aliasQuoted, writable bool) (*sqlSheet, error) {
	current, ok := b.wb.FindSheet(b.req.Sheet)
	if !ok {
		return nil, errors.New("unknown current worksheet")
	}
	meta := current
	if table.Qualifier != "" {
		return nil, fmt.Errorf("unknown worksheet %q", table.Qualifier+"."+table.Text)
	}
	if table.Quoted || !table.Matches("sheet") {
		found := false
		for _, candidate := range b.wb.Sheets {
			if table.Matches(candidate.Name) {
				if found {
					return nil, fmt.Errorf("ambiguous worksheet %q", table.Text)
				}
				meta = candidate
				found = true
			}
		}
		if !found {
			return nil, fmt.Errorf("unknown worksheet %q", table.Text)
		}
	}
	if writable && meta.Path != current.Path {
		return nil, errors.New("edit the currently selected worksheet")
	}
	idx, err := b.wb.BuildIndex(meta, nil, ctx.Done())
	if err != nil {
		return nil, err
	}
	header := b.req.Header
	if header == 0 {
		header = 1
	}
	if header < 1 {
		return nil, fmt.Errorf("invalid header row for %s", meta.Name)
	}
	if alias == "" {
		alias = table.Text
		aliasQuoted = table.Quoted
	}
	s := &sqlSheet{
		wb:              b.wb,
		idx:             idx,
		sheet:           meta.Name,
		alias:           alias,
		aliasQuoted:     aliasQuoted,
		header:          header,
		lastRow:         idx.MaxRow,
		lastCol:         idx.MaxCol,
		textAmounts:     workbookTextAmounts(b.wb),
		plan:            b.plan,
		hideCoordinates: meta.Path != current.Path,
	}
	if b.req.Document != nil {
		if b.editProj == nil {
			proj, err := b.app.loadSQLRevisionProjection(ctx, b.req.Book, *b.req.Document, b.req.Revision)
			if err != nil {
				return nil, err
			}
			b.editProj = proj
		}
		if err := applySQLProjection(s, b.editProj); err != nil {
			return nil, err
		}
	}
	if header > max(1, s.lastRow) {
		return nil, fmt.Errorf("invalid header row for %s", meta.Name)
	}
	if err := s.bindHeaders(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

func (b *sqlBinder) bind(ctx context.Context, st sheetsql.Statement) (*sqlSheet, sheetsql.Statement, error) {
	if len(st.Union) > 0 {
		return b.bindUnion(ctx, st)
	}
	s, err := b.physical(ctx, st.Table, st.Alias, st.AliasQuoted, !st.ReadOnly())
	if err != nil {
		return nil, st, err
	}
	if st.Join != nil {
		right, err := b.physical(ctx, st.Join.Table, st.Join.Alias, st.Join.AliasQuoted, false)
		if err != nil {
			return nil, st, err
		}
		s, err = bindSQLJoin(s, right, *st.Join)
		if err != nil {
			return nil, st, err
		}
	}
	return s, st, nil
}

func sqlCellKindPtr(c *sqlCell, exists, textAmounts bool) byte {
	if !exists {
		return '0'
	}
	if c.sourceType == "binary" {
		return 'x'
	}
	switch c.typ {
	case "", "n":
		if _, ok := analysis.ParseResultNumber(c.raw); ok {
			return 'n'
		}
		return 't'
	case "b":
		return 'b'
	case "d":
		return 'd'
	case "e":
		return 'e'
	}
	if textAmounts {
		if _, ok := sqlCellExactPtr(true, c); ok {
			return 'a'
		}
	}
	return 't'
}

func sqlOutputCell(row sqlResultRow, i int) (sqlCell, bool) {
	if slices.Contains(row.Uncached, i) {
		return sqlCell{cacheMissing: true}, true
	}
	v := row.Values[i]
	if v == nil {
		return sqlCell{}, false
	}
	kind := row.kinds[i]
	typ := "s"
	switch kind {
	case 'n':
		typ = "n"
	case 'b':
		typ = "b"
	case 'e':
		typ = "e"
	case 'd':
		typ = "d"
	}
	cell := sqlCell{raw: *v, typ: typ}
	switch kind {
	case 'n':
		cell.sourceType = "sql-number"
	case 'x':
		cell.sourceType = "binary"
	}
	return cell, true
}

type sqlBranch struct {
	src  *sqlSheet
	stmt sheetsql.Statement
}

func resolveUnionOrder(u *sqlSheet, firstFields []sheetsql.Field, id sheetsql.Identifier) (int, error) {
	if id.Quoted {
		found := 0
		for col := 1; col <= u.lastCol; col++ {
			if u.headers[col] == id.Text {
				if found != 0 {
					return 0, fmt.Errorf("unknown or ambiguous UNION ALL output %q", id.Text)
				}
				found = col
			}
		}
		if found > 0 {
			return found, nil
		}
		return 0, fmt.Errorf("unknown or ambiguous UNION ALL output %q", id.Text)
	}
	if len(firstFields) == u.lastCol {
		found := 0
		for j, f := range firstFields {
			if f.Alias != "" && !f.ImplicitAlias && id.Matches(f.Alias) {
				if found != 0 {
					return 0, fmt.Errorf("unknown or ambiguous UNION ALL output %q", id.Text)
				}
				found = j + 1
			}
		}
		if found > 0 {
			if n, ok := u.names[strings.ToLower(id.Text)]; !ok || n != found {
				return 0, fmt.Errorf("unknown or ambiguous UNION ALL output %q", id.Text)
			}
			return found, nil
		}
	}
	if strings.EqualFold(id.Text, "_row") {
		if n, ok := u.names["_row"]; ok && n >= 1 {
			return n, nil
		}
		return 0, fmt.Errorf("unknown or ambiguous UNION ALL output %q", id.Text)
	}
	col, err := u.resolve(id)
	if err != nil || col == 0 {
		return 0, fmt.Errorf("unknown or ambiguous UNION ALL output %q", id.Text)
	}
	return col, nil
}

func (b *sqlBinder) bindUnion(ctx context.Context, st sheetsql.Statement) (*sqlSheet, sheetsql.Statement, error) {
	arms := append([]sheetsql.Statement{st}, st.Union...)
	arms[0].Union = nil
	arms[0].Order = nil
	arms[0].Limit = -1
	arms[0].Offset = 0
	var branches []sqlBranch
	u := &sqlSheet{wb: b.wb, plan: b.plan, hideCoordinates: true, textAmounts: workbookTextAmounts(b.wb), headers: map[int]string{}, names: map[string]int{}}
	for i, arm := range arms {
		src, bound, err := b.bind(ctx, arm)
		if err != nil {
			return nil, st, err
		}
		schema := *src
		schema.plan = nil
		zero := bound
		zero.Limit = 0
		result, err := schema.execute(ctx, zero, 0)
		if err != nil {
			return nil, st, err
		}
		if i == 0 {
			u.lastCol = len(result.Columns)
			for j, name := range result.Columns {
				u.headers[j+1] = name
				k := strings.ToLower(name)
				if _, ok := u.names[k]; ok {
					u.names[k] = -1
				} else {
					u.names[k] = j + 1
				}
			}
		} else if len(result.Columns) != u.lastCol {
			return nil, st, errors.New("UNION ALL inputs must project the same number of columns")
		}
		branches = append(branches, sqlBranch{src, bound})
	}
	u.stream = func(ctx context.Context, columns []int, _ []sqlTest, visit func(sqlInput) error) error {
		u.operator("union-all")
		rowBuf := newSQLRowBuf(u.lastCol)
		seq := 0
		// Distinguish the consumer's early stop from a branch's own LIMIT.
		stopped := errors.New("union consumer stopped")
		var consumerErr error
		for _, arm := range branches {
			src := *arm.src
			src.limitBytes = u.limitBytes
			src.limitRows = u.limitRows
			src.sink = func(row sqlResultRow) error {
				rowBuf.reset()
				seq++
				for _, c := range columns {
					if c > 0 {
						if cell, ok := sqlOutputCell(row, c-1); ok {
							rowBuf.set(c, cell)
						}
					}
				}
				consumerErr = visit(sqlInput{buf: rowBuf, row: seq})
				if consumerErr != nil {
					return stopped
				}
				return nil
			}
			_, err := src.execute(ctx, arm.stmt, 0)
			if errors.Is(err, stopped) {
				return consumerErr
			}
			if err != nil {
				return err
			}
		}
		return nil
	}
	out := sheetsql.Statement{Command: "SELECT", Limit: st.Limit, Offset: st.Offset, Fields: []sheetsql.Field{{Identifier: sheetsql.Identifier{Text: "*"}}}}
	for _, order := range st.Order {
		if order.Field.Qualifier != "" {
			return nil, st, errors.New("UNION ALL ORDER BY uses an output column")
		}
		col, err := resolveUnionOrder(u, arms[0].Fields, order.Field)
		if err != nil {
			return nil, st, err
		}
		// Keep the internal position independent of aliases named C1, C2, etc.
		out.Order = append(out.Order, sheetsql.Sort{Field: sheetsql.Identifier{Text: "C" + strconv.Itoa(col), Position: col}, Desc: order.Desc})
	}
	return u, out, nil
}
