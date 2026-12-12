package export

import (
	"bufio"
	"context"
	"encoding/json"
	"io"

	"excellens/internal/separated"
	"excellens/internal/workbook"
)

// Text outputs use the same record encoders for a full export and a resumed
// window. Only the caller knows whether to add the HTML document envelope.
func textRowWriter(out *bufio.Writer, wb *workbook.Workbook, s Selection, opts Options, notices *int64) (func(int, int, workbook.RowData) error, error) {
	switch opts.Format {
	case "csv", "tsv":
		if err := writeSeparatedHead(out, opts); err != nil {
			return nil, err
		}
		return separatedRowWriter(out, s, opts), nil
	case "jsonl":
		enc := json.NewEncoder(out)
		enc.SetEscapeHTML(false)
		return jsonlRowWriter(enc, s, opts), nil
	case "html":
		return func(_ int, output int, row workbook.RowData) error {
			n, err := writeHTMLRow(out, wb, s, opts, output, row)
			*notices += int64(n)
			return err
		}, nil
	}
	return nil, ErrResumeState
}

func writeText(ctx context.Context, dst io.Writer, wb *workbook.Workbook, s Selection, opts Options, report Tick) error {
	out := bufio.NewWriterSize(dst, 256<<10)
	if opts.Format == "html" {
		if err := writeHTMLHead(out, wb, s, opts); err != nil {
			return err
		}
	}
	var notices int64
	emit, err := textRowWriter(out, wb, s, opts, &notices)
	if err != nil {
		return err
	}
	if err := forEachRowWithOptions(ctx, wb, s, exportReadOptions(opts), emit, report); err != nil {
		return err
	}
	if opts.Format == "html" {
		if err := writeHTMLTail(out, notices); err != nil {
			return err
		}
	}
	return out.Flush()
}

// ProtectCSVText prefixes formula-like text when the caller explicitly enables
// CSV text protection. Numeric source cells and requested formulas bypass it.
func ProtectCSVText(value string) string {
	return separated.ProtectText(value)
}
func safeTabularValue(c workbook.CellData, opts Options) string {
	value := textOf(c, opts.Mode)
	// Keep actual numeric values and explicitly requested formulas intact.
	numeric := (c.Type == "n" || c.Type == "") && isNumeric(value)
	if opts.ProtectCSV && (opts.Mode != "formula" || !c.HasFormula) && !numeric {
		return ProtectCSVText(value)
	}
	return value
}
func writeSeparatedRecord(out *bufio.Writer, fields []string, comma byte) error {
	for i, field := range fields {
		if i > 0 {
			if err := out.WriteByte(comma); err != nil {
				return err
			}
		}
		if err := separated.WriteField(out, field, comma, false); err != nil {
			return err
		}
	}
	_, err := out.WriteString("\r\n")
	return err
}

type cellRecord struct {
	SourceType   string `json:"sourceType,omitempty"`
	Currency     string `json:"currency,omitempty"`
	Ref          string `json:"ref"`
	Value        string `json:"value"`
	Raw          string `json:"raw,omitempty"`
	Formula      string `json:"formula,omitempty"`
	Style        int    `json:"style,omitempty"`
	Type         string `json:"type,omitempty"`
	MissingCache bool   `json:"cacheMissing,omitempty"`
}

func writeSeparatedHead(out *bufio.Writer, opts Options) error {
	if opts.BOM && opts.Format == "csv" {
		_, err := out.Write([]byte{0xef, 0xbb, 0xbf})
		return err
	}
	return nil
}

func separatedRowWriter(out *bufio.Writer, s Selection, opts Options) func(int, int, workbook.RowData) error {
	fields := make([]string, s.LastCol-s.FirstCol+1)
	comma := byte(',')
	if opts.Format == "tsv" {
		comma = '\t'
	}
	return func(_, _ int, row workbook.RowData) error {
		clear(fields)
		for _, cell := range row.Cells {
			if cell.Col >= s.FirstCol && cell.Col <= s.LastCol {
				if err := checkFormulaResult(&cell, opts.Mode, s.Sheet.Name, row.Number); err != nil {
					return err
				}
				fields[cell.Col-s.FirstCol] = safeTabularValue(cell, opts)
			}
		}
		return writeSeparatedRecord(out, fields, comma)
	}
}

type jsonlRow struct {
	Cells     []cellRecord `json:"cells"`
	OutputRow int          `json:"outputRow"`
	Sheet     string       `json:"sheet"`
	SourceRow int          `json:"sourceRow"`
}

func jsonlRowWriter(enc *json.Encoder, s Selection, opts Options) func(int, int, workbook.RowData) error {
	var cells []cellRecord
	record := jsonlRow{Sheet: s.Sheet.Name}
	return func(original, output int, row workbook.RowData) error {
		cells = cells[:0]
		for _, c := range row.Cells {
			if c.Raw == "" && !c.HasFormula && c.SourceType == "" {
				continue
			}
			cells = append(cells, cellRecord{Ref: c.Ref, SourceType: c.SourceType, Currency: c.Currency, Value: textOf(c, opts.Mode), Raw: c.Raw, Formula: c.Formula, Style: c.Style, Type: c.Type, MissingCache: c.CacheMissing})
		}
		if len(cells) == 0 {
			return nil
		}
		record.Cells = cells
		record.OutputRow = output
		record.SourceRow = original
		return enc.Encode(&record)
	}
}
