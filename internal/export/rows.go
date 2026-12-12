package export

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"time"

	"excellens/internal/workbook"
)

func exportReadOptions(opts Options) workbook.RowReadOptions {
	ro := workbook.RowReadOptions{
		FormatValue:    opts.Mode == "display" || (opts.Format == "html" && opts.Styles),
		IncludeFormula: true,
		OmitRef:        opts.Format != "jsonl",
	}
	if opts.Format == "xlsx" || opts.Format == "html" {
		ro.RichText = opts.Styles
		ro.ConditionalFormats = opts.Styles
	}
	return ro
}

// forEachRowWithOptions streams with one source descriptor. Sparse gaps remain
// blank output rows; filtered/sorted records retain their exact supplied order.
func forEachRowWithOptions(ctx context.Context, wb *workbook.Workbook, s Selection, options workbook.RowReadOptions, emit func(original, output int, row workbook.RowData) error, report Tick) error {
	total := s.RowCount()
	var done, pending int64
	lastReport := time.Now()
	reportProgress := func(force bool) {
		if report != nil && pending > 0 && (force || (done&4095 == 0 && time.Since(lastReport) >= 250*time.Millisecond)) {
			report(pending, fmt.Sprintf("%s · %d/%d 行", s.Sheet.Name, done, total))
			pending = 0
			lastReport = time.Now()
		}
	}
	output := func(number int, row workbook.RowData) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		position := number
		if s.Filtered {
			position = int(done) + 1
		} else if s.Compact {
			position = number - s.FirstRow + 1
		}
		if err := emit(number, position, row); err != nil {
			return err
		}
		done++
		pending++
		reportProgress(false)
		return nil
	}
	if s.Rows != nil {
		seen := 0
		var sequenceErr error
		references := func(yield func(workbook.SourceRowReference) bool) {
			for ref := range s.Rows.Rows() {
				if ctx.Err() != nil {
					return
				}
				if seen >= s.Rows.Len() {
					sequenceErr = errors.New("导出行流超出已确认数量")
					return
				}
				seen++
				if !yield(ref) {
					return
				}
			}
		}
		err := wb.VisitRowsByReferencesWithOptionsContext(ctx, s.Index, references, s.FirstCol, s.LastCol, options, func(row workbook.RowData) error { return output(row.Number, row) })
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if sequenceErr != nil {
			return sequenceErr
		}
		if seen != s.Rows.Len() || done != total {
			return errors.New("导出行流未完整读取，未生成完整结果")
		}
		reportProgress(true)
		return nil
	}
	if options.ConditionalFormats {
		numbers := func(yield func(int) bool) {
			if s.RowNumbers != nil {
				for _, number := range s.RowNumbers {
					if !yield(number) {
						return
					}
				}
				return
			}
			if s.Filtered {
				for position := range s.Order.Iter() {
					if !yield(s.Index.RowAt(position).Number) {
						return
					}
				}
				return
			}
			for number := s.FirstRow; number <= s.LastRow; number++ {
				if !yield(number) {
					return
				}
			}
		}
		err := wb.VisitRowsByNumbersWithOptionsContext(ctx, s.Index, numbers, s.FirstCol, s.LastCol, options, func(row workbook.RowData) error { return output(row.Number, row) })
		if err != nil {
			return err
		}
		reportProgress(true)
		return nil
	}
	var positions iter.Seq[int]
	if s.RowNumbers != nil {
		positions = func(yield func(int) bool) {
			for _, number := range s.RowNumbers {
				i := s.Index.FindRowOffset(number)
				if i < s.Index.RowCount() && s.Index.RowAt(i).Number == number && !yield(i) {
					return
				}
			}
		}
	} else if s.Filtered {
		positions = s.Order.Iter()
	} else {
		lo, hi := s.Index.FindRowOffset(s.FirstRow), s.Index.FindRowOffset(s.LastRow+1)
		positions = func(yield func(int) bool) {
			for i := lo; i < hi; i++ {
				if !yield(i) {
					return
				}
			}
		}
	}
	next := s.FirstRow
	selected := 0
	err := wb.VisitRowsWithOptionsContext(ctx, s.Index, positions, s.FirstCol, s.LastCol, options, func(row workbook.RowData) error {
		if s.RowNumbers != nil {
			for selected < len(s.RowNumbers) && s.RowNumbers[selected] != row.Number {
				if err := output(s.RowNumbers[selected], workbook.RowData{Number: s.RowNumbers[selected]}); err != nil {
					return err
				}
				selected++
			}
			selected++
		}
		if !s.Filtered {
			for next < row.Number {
				if err := output(next, workbook.RowData{Number: next}); err != nil {
					return err
				}
				next++
			}
			next = row.Number + 1
		}
		return output(row.Number, row)
	})
	if err != nil {
		return err
	}
	for s.RowNumbers != nil && selected < len(s.RowNumbers) {
		number := s.RowNumbers[selected]
		if err := output(number, workbook.RowData{Number: number}); err != nil {
			return err
		}
		selected++
	}
	if !s.Filtered {
		for next <= s.LastRow {
			if err := output(next, workbook.RowData{Number: next}); err != nil {
				return err
			}
			next++
		}
	}
	reportProgress(true)
	return nil
}
