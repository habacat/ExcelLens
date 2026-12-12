// Package export provides streaming, read-only exports for indexed workbooks.
// All heavy formats are produced with bounded row batches, not a workbook-wide RAM copy.
package export

import (
	"context"
	"errors"
	"io"
	"iter"
	"math"

	"excellens/internal/formats"
	"excellens/internal/workbook"
)

type Options struct {
	Format     string `json:"format"` // xlsx, csv, tsv, jsonl, html, zipcsv
	Mode       string `json:"mode"`   // values, display, formula
	BOM        bool   `json:"bom"`
	ProtectCSV bool   `json:"protectCSV"`
	Styles     bool   `json:"styles"`
}

type Selection struct {
	Sheet    workbook.SheetMeta
	Index    *workbook.SheetIndex
	FirstRow int
	LastRow  int
	FirstCol int
	LastCol  int
	// Order borrows a retained immutable source-position sequence from the job.
	Order *workbook.RowOrder
	// RowNumbers is an explicit source-row order for a visual selection,
	// including blank frozen headers that have no physical index record.
	RowNumbers []int
	// Rows borrows a repeatable source-coordinate stream from a retained job
	// snapshot, including proven blanks and already known index positions.
	Rows     RowSequence
	Filtered bool
	// Compact writes range/filtered results from A1, rather than preserving source coordinates.
	Compact bool
}

// RowSequence is an immutable borrowed selection, never a source-sized vector.
// Its owner retains every underlying index/order/view lease until Write ends.
type RowSequence interface {
	Index() *workbook.SheetIndex
	Len() int
	Rows() iter.Seq[workbook.SourceRowReference]
}

type Progress func(done, total int64, stage string)
type Tick func(n int64, stage string)

func (s Selection) RowCount() int64 {
	if s.Rows != nil {
		return int64(s.Rows.Len())
	}
	if s.RowNumbers != nil {
		return int64(len(s.RowNumbers))
	}
	if s.Filtered {
		return int64(s.Order.Len())
	}
	if s.LastRow < s.FirstRow {
		return 0
	}
	return int64(s.LastRow - s.FirstRow + 1)
}

func ValidateOptions(opts Options) error {
	switch opts.Format {
	case "xlsx", "csv", "tsv", "jsonl", "html", "zipcsv":
	default:
		return errors.New("不支持的导出格式")
	}
	if opts.Mode != "values" && opts.Mode != "display" && opts.Mode != "formula" {
		return errors.New("无效的导出内容模式")
	}
	return nil
}

func Validate(opts Options, selections []Selection) error {
	if err := ValidateOptions(opts); err != nil {
		return err
	}
	if len(selections) == 0 || len(selections) > 256 {
		return errors.New("没有可导出的工作表")
	}
	if len(selections) > 1 && opts.Format != "xlsx" && opts.Format != "zipcsv" {
		return errors.New("多工作表请使用 XLSX 或 ZIP（分 Sheet CSV）格式")
	}
	var cells int64
	for _, s := range selections {
		if s.Index != nil && s.Index.SourceFormat == "ods" && opts.Format == "xlsx" && opts.Mode == "formula" {
			return errors.New("OpenFormula 无法直接写为 Excel 公式，请导出缓存值或显示文字")
		}
		if s.Index == nil || s.FirstCol < 1 || s.LastCol > formats.ExcelColumns || s.LastCol < s.FirstCol || s.FirstRow < 1 || s.LastRow > workbook.MaxRowsForIndex(s.Index) || s.LastRow < s.FirstRow {
			return errors.New("导出区域超出 Excel 允许范围")
		}
		if s.Order != nil && s.Order.SourceRows() != s.Index.RowCount() {
			return errors.New("导出行序与来源索引不匹配")
		}
		if s.Rows != nil {
			if s.RowNumbers != nil || s.Order != nil || !s.Filtered || !s.Compact || s.Rows.Index() != s.Index || s.Rows.Len() < 0 || s.Rows.Len() > workbook.MaxRowsForIndex(s.Index) {
				return errors.New("导出行流的来源、数量或坐标模式无效")
			}
		}
		if s.RowNumbers != nil {
			if !s.Filtered || !s.Compact {
				return errors.New("可视选区必须从 A1 紧凑导出")
			}
			for _, row := range s.RowNumbers {
				if row < 1 || row > workbook.MaxRowsForIndex(s.Index) {
					return errors.New("导出选区行号无效")
				}
			}
		}
		// Only XLSX has the OOXML row ceiling; streaming text/ZIP can
		// preserve millions of source rows without silent truncation.
		if opts.Format == "xlsx" && s.RowCount() > formats.ExcelRows {
			return errors.New("XLSX 单个工作表最多 1,048,576 行；请改用 CSV、TSV、JSONL 或 ZIP CSV 导出完整数据")
		}
		if opts.Format == "xlsx" && !s.Compact && !s.Filtered && s.LastRow > formats.ExcelRows {
			return errors.New("XLSX 无法保留超过 1,048,576 的原始行号；请选择从 A1 紧凑导出，或改用 CSV、TSV、JSONL")
		}
		if s.RowCount() > math.MaxInt64/int64(s.LastCol-s.FirstCol+1) {
			return errors.New("导出区域过大")
		}
		selectedCells := s.RowCount() * int64(s.LastCol-s.FirstCol+1)
		if cells > math.MaxInt64-selectedCells {
			return errors.New("导出区域过大")
		}
		cells += selectedCells
		if opts.Format == "xlsx" && cells > 800_000_000 {
			return errors.New("所选范围超过8亿个单元格，请缩小范围后导出")
		}
	}
	// HTML tables with millions of TD nodes are practically unusable in browsers.
	if opts.Format == "html" && cells > 150_000 {
		return errors.New("带格式 HTML 最多导出15万个单元格，请缩小范围或改用 XLSX")
	}
	return nil
}

// Write writes one complete output into dst. Its caller is responsible for an
// atomic temporary file and cancellation/cleanup on failure.
func Write(ctx context.Context, dst io.Writer, wb *workbook.Workbook, selections []Selection, opts Options, progress Progress) error {
	if err := Validate(opts, selections); err != nil {
		return err
	}
	var total int64
	for _, s := range selections {
		total += s.RowCount()
	}
	var done int64
	report := func(n int64, stage string) {
		done += n
		if progress != nil {
			progress(done, total, stage)
		}
	}
	if progress != nil {
		progress(0, total, "准备导出")
	}
	switch opts.Format {
	case "xlsx":
		return writeXLSX(ctx, dst, wb, selections, opts, report)
	case "zipcsv":
		return writeCSVArchive(ctx, dst, wb, selections, opts, report)
	case "csv", "tsv", "jsonl", "html":
		return writeText(ctx, dst, wb, selections[0], opts, report)
	}
	return errors.New("unknown format")
}
