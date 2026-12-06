package onlinedb

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"excellens/internal/formats"
	"excellens/internal/sheetsql"
)

// TableQuery binds the read-only statement to the user's catalogue selection.
type TableQuery struct {
	table     TableRef
	sources   []TableRef
	selected  []TableRef
	statement sheetsql.Statement
}

func ParseTableQuery(table TableRef, input string) (TableQuery, error) {
	return ParseSelectedQuery(table, nil, input)
}

func ParseSelectedQuery(table TableRef, selected []TableRef, input string) (TableQuery, error) {
	s, err := sheetsql.Parse(input)
	if err != nil {
		return TableQuery{}, err
	}
	if !s.ReadOnly() {
		return TableQuery{}, errors.New("online queries are read-only")
	}
	if len(selected) == 0 {
		selected = []TableRef{table}
	}
	if len(selected) > formats.DatabaseSelectedTables || !slices.Contains(selected, table) {
		return TableQuery{}, errors.New("invalid table selection")
	}
	q := TableQuery{table: table, selected: slices.Clone(selected), statement: s}
	add := func(id sheetsql.Identifier) error {
		ref, err := q.resolve(id)
		if err == nil && !slices.Contains(q.sources, ref) {
			q.sources = append(q.sources, ref)
		}
		return err
	}
	for _, arm := range append([]sheetsql.Statement{s}, s.Union...) {
		if err := add(arm.Table); err != nil {
			return TableQuery{}, err
		}
		if arm.Join != nil {
			if err := add(arm.Join.Table); err != nil {
				return TableQuery{}, err
			}
		}
	}
	return q, nil
}
func (q TableQuery) resolve(id sheetsql.Identifier) (TableRef, error) {
	if id.Qualifier == "" && !id.Quoted && id.Matches("sheet") {
		return q.table, nil
	}
	if id.Qualifier != "" {
		schemaID := sheetsql.Identifier{Text: id.Qualifier, Quoted: id.QualifierQuoted}
		var found TableRef
		for _, ref := range q.selected {
			if ref.Schema != "" && schemaID.Matches(ref.Schema) && id.Matches(ref.Name) {
				if found.Name != "" {
					return TableRef{}, fmt.Errorf("ambiguous selected table %q", id.Qualifier+"."+id.Text)
				}
				found = ref
			}
		}
		if found.Name == "" {
			return TableRef{}, fmt.Errorf("select the table %q in the catalogue first", id.Qualifier+"."+id.Text)
		}
		return found, nil
	}
	var found TableRef
	for _, ref := range q.selected {
		if id.Matches(ref.Name) || (ref.Schema != "" && id.Matches(ref.Schema+"."+ref.Name)) {
			if found.Name != "" {
				return TableRef{}, fmt.Errorf("ambiguous selected table %q", id.Text)
			}
			found = ref
		}
	}
	if found.Name == "" {
		return TableRef{}, fmt.Errorf("select the table %q in the catalogue first", id.Text)
	}
	return found, nil
}
func (q TableQuery) Sources() []TableRef { return slices.Clone(q.sources) }
func (q TableQuery) Command() string     { return q.statement.Command }
func (q TableQuery) RequiresOrderForPaging() bool {
	return q.statement.Command == "SELECT" && len(q.statement.Order) == 0
}

// QueryTable rechecks the live catalogue and limits the result at the database.
func (c *Connection) QueryTable(ctx context.Context, query TableQuery, page int, begin func(ReadDefinition) error, emit func([]Value) error) error {
	return c.queryWindow(ctx, query, page, 0, begin, emit)
}

// QueryResult reads a bounded complete result in one database statement.
func (c *Connection) QueryResult(ctx context.Context, q TableQuery, maxRows int, begin func(ReadDefinition) error, emit func([]Value) error) error {
	if q.Command() != "SELECT" || maxRows < 1 || maxRows > sheetsql.MaxOffset {
		return errors.New("invalid result window")
	}
	return c.queryWindow(ctx, q, 0, maxRows, begin, emit)
}
func (c *Connection) checkSelection(ctx context.Context, query TableQuery) error {
	catalogue, err := c.Tables(ctx)
	if err != nil {
		return err
	}
	for _, selected := range query.selected {
		if !slices.ContainsFunc(catalogue.Tables, func(t Table) bool { return t.TableRef == selected }) {
			return errors.New("selected table is no longer in the catalogue")
		}
	}
	return nil
}

// TableSchema rechecks the live catalogue and reads column definitions for one
// selected table without fetching any data rows.
func (c *Connection) TableSchema(ctx context.Context, table TableRef, selected []TableRef) (ReadDefinition, error) {
	if len(selected) == 0 {
		selected = []TableRef{table}
	}
	if len(selected) > formats.DatabaseSelectedTables || !slices.Contains(selected, table) {
		return ReadDefinition{}, errors.New("invalid table selection")
	}
	if err := c.checkSelection(ctx, TableQuery{table: table, selected: selected}); err != nil {
		return ReadDefinition{}, err
	}
	q := "SELECT * FROM " + c.quoteTable(table) + " WHERE 1=0"
	var out ReadDefinition
	err := c.streamQuery(ctx, q, nil, func(def ReadDefinition) error {
		out = def
		return nil
	}, func([]Value) error { return nil })
	return out, err
}

func (c *Connection) queryWindow(ctx context.Context, query TableQuery, page, capacity int, begin func(ReadDefinition) error, emit func([]Value) error) error {
	s := query.statement
	off, n, err := s.Window(page)
	if err != nil {
		return err
	}
	if err := c.checkSelection(ctx, query); err != nil {
		return err
	}
	if s.Command == "DESCRIBE" {
		table, err := query.resolve(s.Table)
		if err != nil {
			return err
		}
		q := "SELECT * FROM " + c.quoteTable(table) + " WHERE 1=0"
		return c.streamQuery(ctx, q, nil, func(def ReadDefinition) error {
			if err := begin(ReadDefinition{Columns: []Column{{Name: "Name"}, {Name: "Type"}}}); err != nil {
				return err
			}
			for _, col := range def.Columns[min(off, len(def.Columns)):min(off+n, len(def.Columns))] {
				if err := emit([]Value{{Kind: Text, Raw: col.Name}, {Kind: Text, Raw: col.Type}}); err != nil {
					return err
				}
			}
			return nil
		}, emit)
	}
	if capacity > 0 {
		n = capacity + 1
		if s.Limit >= 0 {
			n = min(n, s.Limit)
		}
	}
	q, args, err := c.compileQuery(query, off, n)
	if err != nil {
		return err
	}
	return c.streamQuery(ctx, q, args, begin, emit)
}

// CanExplain reports engines with a read-only planner that returns its output
// as a result set on an ordinary connection.
func (c *Connection) CanExplain() bool {
	return c.engine.ID == "postgres" || c.engine.ID == "mysql"
}

func (c *Connection) ExplainTable(ctx context.Context, query TableQuery, page int) (string, error) {
	if !c.CanExplain() || query.Command() != "SELECT" {
		return "", errors.New("a database plan is unavailable for this query")
	}
	off, n, err := query.statement.Window(page)
	if err != nil {
		return "", err
	}
	if err := c.checkSelection(ctx, query); err != nil {
		return "", err
	}
	statement, args, err := c.compileQuery(query, off, n)
	if err != nil {
		return "", err
	}
	prefix := "EXPLAIN "
	if c.engine.ID == "mysql" {
		prefix = "EXPLAIN FORMAT=JSON "
	}
	rows, err := c.db.QueryContext(c.readContext(ctx), prefix+statement, args...)
	if err != nil {
		return "", databaseError(err, "无法读取执行计划，请核对数据库权限")
	}
	defer func() { _ = rows.Close() }()
	var plan strings.Builder
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return "", err
		}
		if plan.Len()+len(line)+1 > 256<<10 {
			return "", errors.New("database plan exceeds 256 KiB")
		}
		if plan.Len() > 0 {
			plan.WriteByte('\n')
		}
		plan.WriteString(line)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	return plan.String(), nil
}

func (c *Connection) pageQuery(t TableRef, s sheetsql.Statement, page int) (string, []any, error) {
	off, n, err := s.Window(page)
	if err != nil {
		return "", nil, err
	}
	return c.compileQuery(TableQuery{table: t, selected: []TableRef{t}, statement: s}, off, n)
}
func (c *Connection) compileQuery(query TableQuery, off, n int) (string, []any, error) {
	s := query.statement
	if n == 0 {
		off = 0
	}
	if off > 0 && len(s.Order) == 0 {
		return "", nil, errors.New("add ORDER BY with a unique key before paging")
	}
	var args []any
	var parts []string
	var firstSources []compiledTableSource
	for i, arm := range append([]sheetsql.Statement{s}, s.Union...) {
		prefix := "SELECT "
		if arm.Distinct {
			prefix += "DISTINCT "
		}
		if c.engine.ID == "sqlserver" && off == 0 && (len(s.Union) == 0 || n == 0 || len(s.Order) == 0) {
			prefix += fmt.Sprintf("TOP (%d) ", n)
		}
		part, sources, err := c.compileArm(query, arm, prefix, &args)
		if err != nil {
			return "", nil, err
		}
		if i == 0 {
			firstSources = sources
		}
		parts = append(parts, part)
	}
	q := strings.Join(parts, " UNION ALL ")
	var orders []string
	for _, o := range s.Order {
		field, err := normalizeOrderField(o.Field, s.Fields, firstSources, len(s.Union) > 0)
		if err != nil {
			return "", nil, err
		}
		x := c.queryField(field)
		if o.Desc {
			x += " DESC"
		}
		orders = append(orders, x)
	}
	if len(orders) > 0 {
		q += " ORDER BY " + strings.Join(orders, ", ")
	}
	switch c.engine.ID {
	case "oracle":
		if off == 0 {
			q += fmt.Sprintf(" FETCH FIRST %d ROWS ONLY", n)
		} else {
			q += fmt.Sprintf(" OFFSET %d ROWS FETCH NEXT %d ROWS ONLY", off, n)
		}
	case "sqlserver":
		if off > 0 || (len(parts) > 1 && n > 0 && len(orders) > 0) {
			q += fmt.Sprintf(" OFFSET %d ROWS FETCH NEXT %d ROWS ONLY", off, n)
		} else if len(parts) > 1 && off == 0 && n > 0 && len(orders) == 0 {
			if len(s.Fields) == 1 && s.Fields[0].Wildcard() && s.Fields[0].Function == "" {
				q = fmt.Sprintf("SELECT TOP (%d) * FROM (%s) AS %s", n, q, c.quote("_excellens_union"))
			} else {
				cteCols := make([]string, len(s.Fields))
				outerCols := make([]string, len(s.Fields))
				for i, f := range s.Fields {
					col := c.quote(fmt.Sprintf("c%d", i))
					cteCols[i] = col
					outerCols[i] = col + " AS " + c.quote(f.Label())
				}
				cteName := c.quote("_excellens_union")
				q = fmt.Sprintf("WITH %s(%s) AS (%s) SELECT TOP (%d) %s FROM %s", cteName, strings.Join(cteCols, ", "), q, n, strings.Join(outerCols, ", "), cteName)
			}
		}
	default:
		q += fmt.Sprintf(" LIMIT %d OFFSET %d", n, off)
	}
	return q, args, nil
}
func (c *Connection) quoteTable(t TableRef) string {
	if t.Schema == "" {
		return c.quote(t.Name)
	}
	return c.quote(t.Schema) + "." + c.quote(t.Name)
}
func (c *Connection) queryField(id sheetsql.Identifier) string {
	if id.Wildcard() {
		return "*"
	}
	if id.Qualifier != "" {
		return c.quote(id.Qualifier) + "." + c.quote(id.Text)
	}
	return c.quote(id.Text)
}
func validNumericLiteral(s string) bool {
	return len(s) > 0 && len(s) <= 128 && decimalLiteral.MatchString(s)
}

func (c *Connection) compileLiteral(lit sheetsql.Literal, args *[]any) (string, error) {
	switch lit.Kind {
	case "null":
		return "NULL", nil
	case "number":
		if !validNumericLiteral(lit.Text) {
			return "", errors.New("invalid numeric literal")
		}
		return lit.Text, nil // strictly validated numeric literal, full precision
	case "boolean":
		switch strings.ToUpper(lit.Text) {
		case "TRUE":
			if c.engine.ID == "sqlserver" || c.engine.ID == "oracle" {
				return "1", nil
			}
			return "TRUE", nil
		case "FALSE":
			if c.engine.ID == "sqlserver" || c.engine.ID == "oracle" {
				return "0", nil
			}
			return "FALSE", nil
		default:
			return "", errors.New("invalid boolean literal")
		}
	case "text":
		*args = append(*args, lit.Text)
		i := strconv.Itoa(len(*args))
		switch c.engine.ID {
		case "postgres":
			return "$" + i, nil
		case "oracle":
			return ":" + i, nil
		case "sqlserver":
			return "@p" + i, nil
		default:
			return "?", nil
		}
	default:
		return "", errors.New("unsupported SQL literal")
	}
}

func (c *Connection) compileFieldExpr(function string, distinct bool, id sheetsql.Identifier) (string, error) {
	x := c.queryField(id)
	if function == "" {
		return x, nil
	}
	switch function {
	case "COUNT", "SUM", "AVG", "MIN", "MAX":
	default:
		return "", fmt.Errorf("unsupported aggregate function %q", function)
	}
	if distinct {
		return function + "(DISTINCT " + x + ")", nil
	}
	return function + "(" + x + ")", nil
}

type compiledTableSource struct {
	alias  string
	quoted bool
}

func normalizeQualifier(id sheetsql.Identifier, sources []compiledTableSource) (sheetsql.Identifier, error) {
	if id.Qualifier == "" || id.QualifierQuoted {
		return id, nil
	}
	matched := ""
	for _, src := range sources {
		if strings.EqualFold(id.Qualifier, src.alias) {
			if matched != "" {
				return sheetsql.Identifier{}, fmt.Errorf("ambiguous table qualifier %q", id.Qualifier)
			}
			matched = src.alias
		}
	}
	if matched != "" {
		id.Qualifier = matched
	}
	return id, nil
}

func normalizeOrderField(id sheetsql.Identifier, fields []sheetsql.Field, sources []compiledTableSource, isUnion bool) (sheetsql.Identifier, error) {
	if id.Qualifier != "" {
		if isUnion {
			return sheetsql.Identifier{}, errors.New("UNION ALL ordering must use output columns")
		}
		return normalizeQualifier(id, sources)
	}
	if id.Quoted {
		return id, nil
	}
	matched := ""
	count := 0
	for _, f := range fields {
		if f.Alias != "" && id.Matches(f.Alias) {
			count++
			matched = f.Alias
		} else if f.Alias == "" && f.Function == "" && !f.Wildcard() && id.Matches(f.Text) {
			count++
			matched = f.Text
		}
	}
	if count > 1 {
		return sheetsql.Identifier{}, fmt.Errorf("ambiguous ORDER BY %q", id.Text)
	}
	if count == 1 {
		id.Text = matched
	}
	return id, nil
}

func (c *Connection) compileCondition(w sheetsql.Condition, fields []sheetsql.Field, groups []sheetsql.Identifier, sources []compiledTableSource, args *[]any) (string, error) {
	fn, distinct, id := w.Function, w.Distinct, w.Field
	if fn == "" && len(fields) > 0 && id.Qualifier == "" {
		matched := -1
		for i, f := range fields {
			if f.Alias != "" && id.Matches(f.Alias) {
				if matched >= 0 {
					return "", fmt.Errorf("ambiguous HAVING field %q", id.Text)
				}
				matched = i
			}
		}
		if matched >= 0 {
			f := fields[matched]
			fn, distinct, id = f.Function, f.Distinct, f.Identifier
		} else if !id.Quoted && len(groups) > 0 {
			groupMatch := ""
			groupCount := 0
			for _, g := range groups {
				if g.Qualifier == "" && id.Matches(g.Text) {
					groupCount++
					groupMatch = g.Text
				}
			}
			if groupCount == 1 {
				id.Text = groupMatch
			}
		}
	}
	var err error
	id, err = normalizeQualifier(id, sources)
	if err != nil {
		return "", err
	}
	lhs, err := c.compileFieldExpr(fn, distinct, id)
	if err != nil {
		return "", err
	}
	switch w.Op {
	case "IS NULL", "IS NOT NULL":
		return lhs + " " + w.Op, nil
	case "IN", "NOT IN":
		if len(w.Values) == 0 {
			return "", errors.New("IN requires at least one value")
		}
		items := make([]string, len(w.Values))
		for i, v := range w.Values {
			lit, err := c.compileLiteral(v, args)
			if err != nil {
				return "", err
			}
			items[i] = lit
		}
		return lhs + " " + w.Op + " (" + strings.Join(items, ", ") + ")", nil
	case "BETWEEN", "NOT BETWEEN":
		if len(w.Values) != 2 {
			return "", errors.New("BETWEEN requires two bounds")
		}
		lo, err := c.compileLiteral(w.Values[0], args)
		if err != nil {
			return "", err
		}
		hi, err := c.compileLiteral(w.Values[1], args)
		if err != nil {
			return "", err
		}
		return lhs + " " + w.Op + " " + lo + " AND " + hi, nil
	case "LIKE", "NOT LIKE", "=", "<>", "!=", "<", "<=", ">", ">=":
		rhs, err := c.compileLiteral(w.Value, args)
		if err != nil {
			return "", err
		}
		return lhs + " " + w.Op + " " + rhs, nil
	default:
		return "", fmt.Errorf("unsupported SQL operator %q", w.Op)
	}
}

func (c *Connection) compileArm(query TableQuery, s sheetsql.Statement, prefix string, args *[]any) (string, []compiledTableSource, error) {
	source := func(name sheetsql.Identifier, alias string, aliasQuoted bool) (string, compiledTableSource, error) {
		t, err := query.resolve(name)
		if err != nil {
			return "", compiledTableSource{}, err
		}
		x := c.quoteTable(t)
		if alias != "" {
			return x + " " + c.quote(alias), compiledTableSource{alias: alias, quoted: aliasQuoted}, nil
		}
		if name.Qualifier != "" || name.Matches(t.Name) {
			return x, compiledTableSource{alias: t.Name, quoted: name.Quoted}, nil
		}
		return x + " " + c.quote(name.Text), compiledTableSource{alias: name.Text, quoted: name.Quoted}, nil
	}
	from, leftSrc, err := source(s.Table, s.Alias, s.AliasQuoted)
	if err != nil {
		return "", nil, err
	}
	sources := []compiledTableSource{leftSrc}
	var rightSQL string
	if j := s.Join; j != nil {
		var rightSrc compiledTableSource
		rightSQL, rightSrc, err = source(j.Table, j.Alias, j.AliasQuoted)
		if err != nil {
			return "", nil, err
		}
		sources = append(sources, rightSrc)
	}
	var cols, conditions, groups, havings []string
	for _, f := range s.Fields {
		id, err := normalizeQualifier(f.Identifier, sources)
		if err != nil {
			return "", nil, err
		}
		x, err := c.compileFieldExpr(f.Function, f.Distinct, id)
		if err != nil {
			return "", nil, err
		}
		if f.Alias != "" {
			x += " AS " + c.quote(f.Alias)
		}
		cols = append(cols, x)
	}
	for _, w := range s.Where {
		x, err := c.compileCondition(w, nil, nil, sources, args)
		if err != nil {
			return "", nil, err
		}
		conditions = append(conditions, x)
	}
	for _, g := range s.Groups {
		gid, err := normalizeQualifier(g, sources)
		if err != nil {
			return "", nil, err
		}
		groups = append(groups, c.queryField(gid))
	}
	for _, h := range s.Having {
		x, err := c.compileCondition(h, s.Fields, s.Groups, sources, args)
		if err != nil {
			return "", nil, err
		}
		havings = append(havings, x)
	}
	q := prefix + strings.Join(cols, ", ") + " FROM " + from
	if j := s.Join; j != nil {
		kind := " INNER JOIN "
		if j.Left {
			kind = " LEFT JOIN "
		} else if j.Right {
			kind = " RIGHT JOIN "
		}
		var keys []string
		for _, k := range j.Keys {
			lk, err := normalizeQualifier(k.Left, sources)
			if err != nil {
				return "", nil, err
			}
			rk, err := normalizeQualifier(k.Right, sources)
			if err != nil {
				return "", nil, err
			}
			keys = append(keys, c.queryField(lk)+" = "+c.queryField(rk))
		}
		q += kind + rightSQL + " ON " + strings.Join(keys, " AND ")
	}
	if len(conditions) > 0 {
		q += " WHERE " + strings.Join(conditions, " AND ")
	}
	if len(groups) > 0 {
		q += " GROUP BY " + strings.Join(groups, ", ")
	}
	if len(havings) > 0 {
		q += " HAVING " + strings.Join(havings, " AND ")
	}
	return q, sources, nil
}
