package server

import (
	"strconv"
	"strings"

	"excellens/internal/analysis"
	"excellens/internal/workbook"
)

const sqlDenseColLimit = 4096

type sqlCell struct {
	raw          string
	typ          string
	sourceType   string
	cacheMissing bool
}

func sqlCellFromWorkbook(c workbook.CellData) sqlCell {
	raw := c.Raw
	if c.Type == "b" {
		if raw == "1" || strings.EqualFold(raw, "true") {
			raw = "TRUE"
		} else if raw == "0" || strings.EqualFold(raw, "false") {
			raw = "FALSE"
		}
	}
	return sqlCell{raw: raw, typ: c.Type, sourceType: c.SourceType, cacheMissing: c.CacheMissing}
}

var emptySQLCell sqlCell

// packSQLFixedKey packs a canonical non-negative fixed128 value with hi == 0,
// lo < 2^59, and scale < 32 into a single collision-free uint64 so hash maps
// hit runtime.mapaccess2_fast64 for both integers and dense decimals.
func packSQLFixedKey(lo, hi uint64, scale uint8) (uint64, bool) {
	if hi == 0 && lo < (uint64(1)<<59) && scale < 32 {
		return (lo << 5) | uint64(scale), true
	}
	return 0, false
}

func parseFastExactFixed(s string, rejectLeadingZero bool) (analysis.ExactNum, bool) {
	n := len(s)
	if n == 0 || n > 20 {
		return analysis.ExactNum{}, false
	}
	i := 0
	neg := false
	switch s[0] {
	case '-':
		neg = true
		i = 1
	case '+':
		i = 1
	}
	if i >= n {
		return analysis.ExactNum{}, false
	}
	if rejectLeadingZero && n-i > 1 && s[i] == '0' && s[i+1] >= '0' && s[i+1] <= '9' {
		return analysis.ExactNum{}, false
	}
	var val uint64
	intStart := i
	for i < n {
		d := s[i] - '0'
		if d > 9 {
			break
		}
		val = val*10 + uint64(d)
		i++
	}
	intDigits := i - intStart
	if intDigits > 18 {
		return analysis.ExactNum{}, false
	}
	if i == n {
		if intDigits == 0 {
			return analysis.ExactNum{}, false
		}
		if val == 0 {
			return analysis.ExactNum{}, true
		}
		if neg {
			return analysis.ExactNumFromFixed(uint64(-int64(val)), ^uint64(0), 0), true
		}
		return analysis.ExactNumFromFixed(val, 0, 0), true
	}
	if s[i] != '.' {
		return analysis.ExactNum{}, false
	}
	i++
	if intDigits == 0 && i == n {
		return analysis.ExactNum{}, false
	}
	end := n
	for end > i && s[end-1] == '0' {
		end--
	}
	fracDigits := end - i
	if intDigits+fracDigits > 18 {
		return analysis.ExactNum{}, false
	}
	for ; i < end; i++ {
		d := s[i] - '0'
		if d > 9 {
			return analysis.ExactNum{}, false
		}
		val = val*10 + uint64(d)
	}
	if val == 0 {
		return analysis.ExactNum{}, true
	}
	if neg {
		return analysis.ExactNumFromFixed(uint64(-int64(val)), ^uint64(0), uint8(fracDigits)), true
	}
	return analysis.ExactNumFromFixed(val, 0, uint8(fracDigits)), true
}

func sqlCellExactPtr(textAmounts bool, c *sqlCell) (analysis.ExactNum, bool) {
	if c.cacheMissing || c.raw == "" {
		return analysis.ExactNum{}, false
	}
	if c.sourceType == "sql-number" {
		if ex, ok := parseFastExactFixed(c.raw, false); ok {
			return ex, true
		}
		return analysis.ParseResultNumber(c.raw)
	}
	if c.typ == "n" || c.typ == "" {
		if ex, ok := parseFastExactFixed(c.raw, false); ok {
			return ex, true
		}
		return analysis.ParseExactNum(c.raw, false)
	}
	if textAmounts && (c.typ == "s" || c.typ == "str" || c.typ == "inlineStr") {
		if ex, ok := parseFastExactFixed(c.raw, true); ok {
			return ex, true
		}
		return analysis.ParseExactNum(c.raw, true)
	}
	return analysis.ExactNum{}, false
}

type sqlRowBuf struct {
	dense    []sqlCell
	gen      []uint32
	curGen   uint32
	overflow map[int]sqlCell
}

func newSQLRowBuf(maxCol int) *sqlRowBuf {
	denseCap := min(max(0, maxCol), sqlDenseColLimit)
	return &sqlRowBuf{
		dense:  make([]sqlCell, denseCap+1),
		gen:    make([]uint32, denseCap+1),
		curGen: 2,
	}
}

func (b *sqlRowBuf) reset() {
	b.curGen += 2
	if b.curGen == 0 {
		clear(b.gen)
		b.curGen = 2
	}
	if len(b.overflow) > 0 {
		clear(b.overflow)
	}
}

func (b *sqlRowBuf) set(col int, c sqlCell) {
	if col > 0 && col < len(b.dense) {
		b.dense[col] = c
		g := b.curGen
		if !c.cacheMissing && c.sourceType != "null" && (c.raw != "" || (c.typ != "" && c.typ != "n")) {
			g |= 1
		}
		b.gen[col] = g
		return
	}
	if b.overflow == nil {
		b.overflow = make(map[int]sqlCell)
	}
	b.overflow[col] = c
}

func (b *sqlRowBuf) get(col int) (sqlCell, bool) {
	if col > 0 && col < len(b.dense) {
		if b.gen[col]&^1 == b.curGen {
			return b.dense[col], true
		}
		return sqlCell{}, false
	}
	if b.overflow == nil {
		return sqlCell{}, false
	}
	c, ok := b.overflow[col]
	return c, ok
}

func (b *sqlRowBuf) cellPtr(col int) (*sqlCell, bool) {
	if uint(col-1) < uint(len(b.dense)-1) {
		if g := b.gen[col]; g&^1 == b.curGen {
			return &b.dense[col], g&1 != 0
		}
		return &emptySQLCell, false
	}
	return nil, false
}

func (b *sqlRowBuf) getPtr(col int, scratch *sqlCell) (*sqlCell, bool) {
	if uint(col-1) < uint(len(b.dense)-1) {
		if b.gen[col]&^1 == b.curGen {
			return &b.dense[col], true
		}
		return &emptySQLCell, false
	}
	if b.overflow == nil {
		return &emptySQLCell, false
	}
	c, ok := b.overflow[col]
	if !ok {
		return &emptySQLCell, false
	}
	*scratch = c
	return scratch, true
}

type sqlInput struct {
	buf      *sqlRowBuf
	cells    map[int]workbook.CellData // legacy fallback for direct test/bench callers
	row      int
	leftRow  int
	rightRow int
}

func (v sqlInput) cell(col int) (sqlCell, bool) {
	var scratch sqlCell
	c, ok := v.cellPtr(col, &scratch)
	return *c, ok
}

func (v sqlInput) cellPtr(col int, scratch *sqlCell) (*sqlCell, bool) {
	if v.buf != nil {
		if c, ok := v.buf.cellPtr(col); c != nil {
			return c, ok
		}
	}
	return v.cellPtrSlow(col, scratch)
}

func (v sqlInput) cellPtrSlow(col int, scratch *sqlCell) (*sqlCell, bool) {
	c, ok := v.cellSlow(col)
	*scratch = c
	return scratch, ok
}

func (v sqlInput) cellSlow(col int) (sqlCell, bool) {
	if col == 0 {
		return sqlCell{typ: "n", raw: strconv.Itoa(v.row)}, true
	}
	var c sqlCell
	var ok bool
	if v.buf != nil {
		c, ok = v.buf.get(col)
	} else if v.cells != nil {
		wc, found := v.cells[col]
		if found {
			c, ok = sqlCellFromWorkbook(wc), true
		}
	}
	return c, ok && !c.cacheMissing && c.sourceType != "null" && (c.raw != "" || (c.typ != "" && c.typ != "n"))
}
