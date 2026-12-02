package onlinedb

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"excellens/internal/sheetsql"
)

// TableQuery binds the parsed read-only statement to one catalogue object.
type TableQuery struct {
	table     TableRef
	statement sheetsql.Statement
}

func ParseTableQuery(table TableRef, input string) (TableQuery, error) {
	s, err := sheetsql.Parse(input)
	if err != nil {
		return TableQuery{}, err
	}
	if (s.Command != "SELECT" && s.Command != "DESCRIBE") || !s.RefersTo(table.Name) {
		return TableQuery{}, errors.New("only SELECT or DESCRIBE on the selected table is available online")
	}
	return TableQuery{table: table, statement: s}, nil
}

func (q TableQuery) RequiresOrderForPaging() bool {
	return q.statement.Command == "SELECT" && len(q.statement.Order) == 0
}

// QueryTable rechecks the live catalogue and limits the result at the database.
func (c *Connection) QueryTable(ctx context.Context, query TableQuery, page int, begin func(ReadDefinition) error, emit func([]Value) error) error {
	table, s := query.table, query.statement
	catalogue, err := c.Tables(ctx)
	if err != nil {
		return err
	}
	for _, t := range catalogue.Tables {
		if t.TableRef == table {
			if s.Command == "DESCRIBE" {
				off, n, err := s.Window(page)
				if err != nil {
					return err
				}
				q := "SELECT * FROM " + c.quote(table.Schema) + "." + c.quote(table.Name) + " WHERE 1=0"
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
			q, args, err := c.pageQuery(table, s, page)
			if err != nil {
				return err
			}
			return c.streamQuery(ctx, q, args, begin, emit)
		}
	}
	return errors.New("selected table is no longer in the catalogue")
}

func (c *Connection) pageQuery(t TableRef, s sheetsql.Statement, page int) (string, []any, error) {
	off, n, err := s.Window(page)
	if err != nil {
		return "", nil, err
	}
	if n == 0 {
		off = 0
	}
	if off > 0 && len(s.Order) == 0 {
		return "", nil, errors.New("add ORDER BY with a unique key before paging")
	}
	field := func(id sheetsql.Identifier) string {
		if id.Wildcard() {
			return "*"
		}
		return c.quote(id.Text)
	}
	var cols, conditions, groups, orders []string
	for _, f := range s.Fields {
		x := field(f.Identifier)
		if f.Function != "" {
			x = f.Function + "(" + x + ")"
		}
		if f.Alias != "" {
			x += " AS " + c.quote(f.Alias)
		}
		cols = append(cols, x)
	}
	var args []any
	for _, w := range s.Where {
		x := c.quote(w.Field.Text) + " " + w.Op
		switch w.Value.Kind {
		case "number":
			x += " " + w.Value.Text // strictly tokenized numeric literal, full precision
		case "boolean":
			v := strings.ToUpper(w.Value.Text)
			if c.engine.ID == "sqlserver" || c.engine.ID == "oracle" {
				if v == "TRUE" {
					v = "1"
				} else {
					v = "0"
				}
			}
			x += " " + v
		case "text":
			args = append(args, w.Value.Text)
			param := "?"
			i := strconv.Itoa(len(args))
			switch c.engine.ID {
			case "postgres":
				param = "$" + i
			case "oracle":
				param = ":" + i
			case "sqlserver":
				param = "@p" + i
			}
			x += " " + param
		}
		conditions = append(conditions, x)
	}
	for _, g := range s.Groups {
		groups = append(groups, c.quote(g.Text))
	}
	for _, o := range s.Order {
		x := c.quote(o.Field.Text)
		if o.Desc {
			x += " DESC"
		}
		orders = append(orders, x)
	}
	prefix := "SELECT "
	if c.engine.ID == "sqlserver" && off == 0 {
		prefix += fmt.Sprintf("TOP (%d) ", n)
	}
	q := prefix + strings.Join(cols, ", ") + " FROM " + c.quote(t.Schema) + "." + c.quote(t.Name)
	if len(conditions) > 0 {
		q += " WHERE " + strings.Join(conditions, " AND ")
	}
	if len(groups) > 0 {
		q += " GROUP BY " + strings.Join(groups, ", ")
	}
	if len(orders) > 0 {
		q += " ORDER BY " + strings.Join(orders, ", ")
	}
	switch c.engine.ID {
	case "oracle":
		if off == 0 {
			q = fmt.Sprintf("SELECT * FROM (%s) WHERE ROWNUM <= %d", q, n)
		} else {
			q += fmt.Sprintf(" OFFSET %d ROWS FETCH NEXT %d ROWS ONLY", off, n)
		}
	case "sqlserver":
		if off > 0 {
			q += fmt.Sprintf(" OFFSET %d ROWS FETCH NEXT %d ROWS ONLY", off, n)
		}
	default:
		q += fmt.Sprintf(" LIMIT %d OFFSET %d", n, off)
	}
	return q, args, nil
}
