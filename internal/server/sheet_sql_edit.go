package server

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"excellens/internal/editdoc"
	"excellens/internal/formats"
	"excellens/internal/sheetsql"
)

// Plan edits against one source and revision. The UI confirms the preview
// through the ordinary undoable editing transaction.
func (s *sqlSheet) planEdit(ctx context.Context, st sheetsql.Statement, tests []sqlTest, out *sheetSQLResult) error {
	if s.overlay == nil {
		return errors.New("an editing copy is required")
	}
	isText := !formats.EditOOXML(s.wb.Format)
	var changes []editdoc.Change
	seen := map[int]bool{}
	out.Columns = []string{"_row"}
	for _, set := range st.Set {
		col, err := s.resolve(set.Field)
		if err != nil {
			return err
		}
		if col == 0 || seen[col] {
			return errors.New("invalid or duplicate assignment column")
		}
		seen[col] = true
		v := editdoc.Value{Kind: set.Value.Kind, Raw: set.Value.Text}
		if v.Kind == "null" {
			if isText {
				return errors.New("CSV/TSV cannot store SQL NULL; use an empty string instead")
			}
			v = editdoc.Value{Kind: "blank"}
		} else if isText {
			if v.Raw == "" {
				v = editdoc.Value{Kind: "blank"}
			} else {
				v.Kind = "text"
			}
		} else if v.Kind == "boolean" {
			v.Raw = strings.ToUpper(v.Raw)
		}
		if !v.Valid() {
			return fmt.Errorf("invalid value for %s", set.Field.Text)
		}
		changes = append(changes, editdoc.Change{Address: editdoc.Address{Sheet: s.sheet, Col: col}, Value: v})
		s.columns = append(s.columns, col)
		out.Columns = append(out.Columns, set.Field.Text)
	}
	s.scanColumns()
	var rowIDs []int
	size := 0
	visit := func(r sqlInput) error {
		out.Matched++
		if out.Matched*max(1, len(changes)) > formats.EditBatchCells {
			return fmt.Errorf("edit exceeds %d cells or rows", formats.EditBatchCells)
		}
		rowIDs = append(rowIDs, r.row)
		display := []*string{}
		if len(out.Rows) < sheetsql.PageSize {
			v := strconv.Itoa(r.row)
			display = append(display, &v)
		}
		for _, change := range changes {
			change.Row = r.row
			size += 64 + len(change.Sheet) + len(change.Value.Raw)
			if size > sqlResultBytes {
				return errors.New("edit preview exceeds 4 MiB")
			}
			out.Changes = append(out.Changes, change)
			if len(display) > 0 {
				if change.Value.Kind == "blank" {
					display = append(display, nil)
				} else {
					display = append(display, &change.Value.Raw)
				}
			}
		}
		if len(display) > 0 {
			out.Rows = append(out.Rows, sqlResultRow{Number: r.row, Values: display})
		}
		return nil
	}
	if st.Command == "INSERT" {
		if err := visit(sqlInput{row: s.lastRow + 1}); err != nil {
			return err
		}
		if isText {
			if s.lastRow >= formats.EditTextRows {
				return errors.New("text row limit reached")
			}
			fields := make([]string, s.lastCol)
			for _, c := range out.Changes {
				fields[c.Col-1] = c.Value.Raw
			}
			out.Structure = &editdoc.Structure{Kind: "appendRecord", Sheet: s.sheet, Record: fields}
			out.Changes = nil
		} else if s.lastRow >= formats.ExcelRows {
			return errors.New("worksheet row limit reached")
		}
		return nil
	}
	if err := s.scan(ctx, tests, 0, visit); err != nil {
		return err
	}
	if st.Command == "DELETE" && len(rowIDs) > 0 {
		if !isText && rowIDs[len(rowIDs)-1]-rowIDs[0]+1 == len(rowIDs) {
			out.Structure = &editdoc.Structure{Kind: "deleteRows", Sheet: s.sheet, At: rowIDs[0], Count: len(rowIDs)}
		} else {
			out.Structure = &editdoc.Structure{Kind: "deleteRecords", Sheet: s.sheet, TargetRows: rowIDs}
		}
	}
	return nil
}
