package server

import (
	"math/big"

	"excellens/internal/analysis"
	"excellens/internal/formats"
	"excellens/internal/workbook"
)

// workbookTextAmounts reports whether the workbook's source format treats
// accounting-formatted text strings (e.g. CSV/TSV/TXT/HTML/SQLite) as numeric.
func workbookTextAmounts(wb *workbook.Workbook) bool {
	if wb == nil {
		return false
	}
	source, ok := formats.Lookup(wb.Format)
	return ok && source.TextAmounts
}

// sourceCellExact parses a cell's exact numeric value in a single pass using a
// pre-resolved textAmounts flag, avoiding per-cell format lookups and *big.Rat
// allocations on fixed-point numbers and rejected text.
func sourceCellExact(textAmounts bool, c workbook.CellData) (analysis.ExactNum, bool) {
	if c.CacheMissing || c.Raw == "" {
		return analysis.ExactNum{}, false
	}
	if c.Type == "n" || c.Type == "" {
		return analysis.ParseExactNum(c.Raw, false)
	}
	if textAmounts && (c.Type == "s" || c.Type == "str" || c.Type == "inlineStr") {
		return analysis.ParseExactNum(c.Raw, true)
	}
	return analysis.ExactNum{}, false
}

// sourceCellNumeric keeps original Excel typed values unchanged, while giving
// imported CSV/TXT/SQLite accounting amounts precise numeric semantics in
// statistics, field detection and pivot aggregation. Source text itself is
// always retained, including thousands grouping and leading-zero identifiers.
func sourceCellNumeric(wb *workbook.Workbook, c workbook.CellData) bool {
	_, ok := sourceCellExact(workbookTextAmounts(wb), c)
	return ok
}

// Eligibility and value share one exact parse. The returned rational belongs
// to the caller; source text and source types are never modified.
func sourceCellNumber(wb *workbook.Workbook, c workbook.CellData) *big.Rat {
	ex, ok := sourceCellExact(workbookTextAmounts(wb), c)
	if !ok {
		return nil
	}
	return ex.Rat()
}
