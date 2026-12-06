package server

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"excellens/internal/analysis"
	"excellens/internal/formats"
	"excellens/internal/sheetsql"
)

const sqlMaxGroups = 50000

// sqlTypedKey is a comparable canonical key for GROUP BY, SELECT DISTINCT, and
// COUNT(DISTINCT ...). Fixed-point numbers avoid heap allocations per row.
type sqlTypedKey struct {
	kind  byte
	fixed bool
	numLo uint64
	numHi uint64
	scale uint8
	text  string
}

func makeSQLTypedKeyPtr(c *sqlCell, exists, textAmounts bool) sqlTypedKey {
	if !exists {
		return sqlTypedKey{kind: '0'}
	}
	if c.sourceType == "binary" {
		return sqlTypedKey{kind: 'x', text: c.raw}
	}
	switch c.typ {
	case "n", "":
		if ex, ok := sqlCellExactPtr(false, c); ok {
			if lo, hi, sc, ok := ex.CanonicalFixed(); ok {
				return sqlTypedKey{kind: 'n', fixed: true, numLo: lo, numHi: hi, scale: sc}
			}
			return sqlTypedKey{kind: 'n', text: ex.ExactString()}
		}
		return sqlTypedKey{kind: 't', text: c.raw}
	case "b":
		if c.raw == "1" || strings.EqualFold(c.raw, "true") {
			return sqlTypedKey{kind: 'b', text: "TRUE"}
		}
		return sqlTypedKey{kind: 'b', text: "FALSE"}
	case "d":
		return sqlTypedKey{kind: 'd', text: c.raw}
	case "e":
		return sqlTypedKey{kind: 'e', text: c.raw}
	}
	if textAmounts {
		if ex, ok := sqlCellExactPtr(true, c); ok {
			if lo, hi, sc, ok := ex.CanonicalFixed(); ok {
				return sqlTypedKey{kind: 'a', fixed: true, numLo: lo, numHi: hi, scale: sc}
			}
			return sqlTypedKey{kind: 'a', text: ex.ExactString()}
		}
	}
	return sqlTypedKey{kind: 't', text: c.raw}
}

func appendSQLTypedKey(dst []byte, k sqlTypedKey) []byte {
	dst = append(dst, k.kind)
	if k.fixed {
		dst = append(dst, 1)
		dst = binary.LittleEndian.AppendUint64(dst, k.numLo)
		dst = binary.LittleEndian.AppendUint64(dst, k.numHi)
		dst = append(dst, k.scale)
		return dst
	}
	dst = append(dst, 0)
	dst = binary.AppendUvarint(dst, uint64(len(k.text)))
	return append(dst, k.text...)
}

func (k sqlTypedKey) outputString() (string, bool) {
	if k.kind == '0' {
		return "", false
	}
	if k.fixed {
		return analysis.ExactNumFromFixed(k.numLo, k.numHi, k.scale).ExactString(), true
	}
	return k.text, true
}

func (k sqlTypedKey) sortValue() sqlSortValue {
	switch k.kind {
	case '0':
		return sqlSortValue{}
	case 'n', 'a':
		if k.fixed {
			return sqlSortValue{kind: 1, num: analysis.ExactNumFromFixed(k.numLo, k.numHi, k.scale)}
		}
		if x, ok := analysis.ParseResultNumber(k.text); ok {
			return sqlSortValue{kind: 1, num: x, text: k.text}
		}
		return sqlSortValue{kind: 3, text: k.text}
	case 'b':
		return sqlSortValue{kind: 2, text: k.text}
	default:
		return sqlSortValue{kind: 3, text: k.text}
	}
}

func (k sqlTypedKey) evalHaving(t sqlTest, textAmounts bool) bool {
	switch k.kind {
	case '0':
		return evalSQLTestOnCell(sqlCell{}, false, textAmounts, t)
	case 'n':
		if k.fixed {
			return evalSQLTestOnExactNum(analysis.ExactNumFromFixed(k.numLo, k.numHi, k.scale), true, t)
		}
		if x, ok := analysis.ParseResultNumber(k.text); ok {
			return evalSQLTestOnExactNum(x, true, t)
		}
		return evalSQLTestOnCell(sqlCell{typ: "s", raw: k.text}, true, false, t)
	case 'a':
		raw, _ := k.outputString()
		return evalSQLTestOnCell(sqlCell{typ: "inlineStr", raw: raw}, true, true, t)
	case 'b':
		return evalSQLTestOnCell(sqlCell{typ: "b", raw: k.text}, true, textAmounts, t)
	case 'd':
		return evalSQLTestOnCell(sqlCell{typ: "d", raw: k.text}, true, textAmounts, t)
	case 'e':
		return evalSQLTestOnCell(sqlCell{typ: "e", raw: k.text}, true, textAmounts, t)
	case 'x':
		return evalSQLTestOnCell(sqlCell{typ: "s", sourceType: "binary", raw: k.text}, true, textAmounts, t)
	default:
		return evalSQLTestOnCell(sqlCell{typ: "s", raw: k.text}, true, textAmounts, t)
	}
}

type sqlDistinctSet struct {
	text  map[string]struct{}
	num   map[uint64]struct{}
	amt   map[uint64]struct{}
	other map[sqlTypedKey]struct{}
	count int64
}

func (d *sqlDistinctSet) addCell(c *sqlCell, exists, textAmounts bool, charge func(int64) error) (bool, error) {
	if exists && !textAmounts && c.sourceType != "binary" && (c.typ == "s" || c.typ == "str" || c.typ == "inlineStr") {
		if _, seen := d.text[c.raw]; seen {
			return false, nil
		}
		if err := charge(int64(len(c.raw)) + 80); err != nil {
			return false, err
		}
		if d.text == nil {
			d.text = make(map[string]struct{})
		}
		d.text[c.raw] = struct{}{}
		d.count++
		return true, nil
	}
	return d.addKey(makeSQLTypedKeyPtr(c, exists, textAmounts), charge)
}

func (d *sqlDistinctSet) addKey(tk sqlTypedKey, charge func(int64) error) (bool, error) {
	if tk.kind == 't' {
		if _, seen := d.text[tk.text]; seen {
			return false, nil
		}
		if err := charge(int64(len(tk.text)) + 80); err != nil {
			return false, err
		}
		if d.text == nil {
			d.text = make(map[string]struct{})
		}
		d.text[tk.text] = struct{}{}
		d.count++
		return true, nil
	}
	if tk.fixed {
		if pk, ok := packSQLFixedKey(tk.numLo, tk.numHi, tk.scale); ok {
			if tk.kind == 'n' {
				if _, seen := d.num[pk]; seen {
					return false, nil
				}
				if err := charge(80); err != nil {
					return false, err
				}
				if d.num == nil {
					d.num = make(map[uint64]struct{})
				}
				d.num[pk] = struct{}{}
				d.count++
				return true, nil
			}
			if tk.kind == 'a' {
				if _, seen := d.amt[pk]; seen {
					return false, nil
				}
				if err := charge(80); err != nil {
					return false, err
				}
				if d.amt == nil {
					d.amt = make(map[uint64]struct{})
				}
				d.amt[pk] = struct{}{}
				d.count++
				return true, nil
			}
		}
	}
	if _, seen := d.other[tk]; seen {
		return false, nil
	}
	if err := charge(int64(len(tk.text)) + 80); err != nil {
		return false, err
	}
	if d.other == nil {
		d.other = make(map[sqlTypedKey]struct{})
	}
	d.other[tk] = struct{}{}
	d.count++
	return true, nil
}

type sqlAggSpec struct {
	fn       string
	col      int
	distinct bool
}

type sqlAggState struct {
	count     int64
	numCount  int64
	sum       analysis.ExactNum
	min       analysis.ExactNum
	max       analysis.ExactNum
	hasMinMax bool
	distinct  *sqlDistinctSet
	ratBytes  int64
}

type sqlColAggPlan struct {
	col          int
	countSlot    int
	distinctSlot int
	sumSlot      int
	minSlot      int
	maxSlot      int
	needNum      bool
}

type sqlAggResult struct {
	ok     bool
	isInt  bool
	intVal int64
	num    analysis.ExactNum
	text   string
}

type sqlArenaSpan struct {
	slot  int
	start int32
	end   int32
}

type sqlGroupEntry struct {
	key0 sqlTypedKey
	keys []sqlTypedKey
}

func (e sqlGroupEntry) keyAt(groupCount, pos int) sqlTypedKey {
	if groupCount == 1 {
		return e.key0
	}
	return e.keys[pos]
}

type sqlHavingPlan struct {
	isAgg    bool
	aggIdx   int
	groupIdx int
	test     sqlTest
}

type sqlKeptGroup struct {
	entryIdx  int
	aggOffset int
	keyOffset int
}

func growAggPool(pool []sqlAggState, n int) []sqlAggState {
	if n == 0 {
		return pool
	}
	pool = slices.Grow(pool, n)
	return pool[:len(pool)+n]
}

func (s *sqlSheet) aggregateSQL(ctx context.Context, st sheetsql.Statement, cols []int, tests []sqlTest, off, n int, out *sheetSQLResult) error {
	if s.idx != nil && len(st.Fields) == 1 && st.Fields[0].Function == "COUNT" && st.Fields[0].Wildcard() &&
		!st.Fields[0].Distinct && !st.Distinct && len(st.Groups) == 0 && len(st.Having) == 0 && len(st.Order) == 0 && onlySQLRowBounds(tests) {
		s.readStep("index-count", nil)
		first, last, _ := sqlRowBounds(s.header, s.lastRow, tests)
		count := max(0, s.idx.FindRowOffset(last+1)-s.idx.FindRowOffset(first))
		for _, r := range s.overlayRows {
			if r < first || r > last {
				continue
			}
			pos := s.idx.FindRowOffset(r)
			if pos == s.idx.RowCount() || s.idx.RowAt(pos).Number != r {
				count++
			}
		}
		if s.plan != nil && s.sink == nil {
			s.plan.Matched = count
		}
		if off == 0 && n > 0 {
			value := strconv.Itoa(count)
			return s.emitResult(out, sqlResultRow{Values: []*string{&value}, Kinds: "n"})
		}
		return nil
	}

	s.operator("aggregate")
	if len(st.Having) > 0 {
		s.operator("having")
	}
	if st.Distinct {
		s.operator("distinct")
	}
	if len(st.Order) > 0 {
		s.operator("sort-groups")
	}
	s.orderInsensitive = true

	var groupCols []int
	groupPos := make(map[int]int, len(st.Groups))
	for _, g := range st.Groups {
		col, e := s.resolve(g)
		if e != nil {
			return e
		}
		if _, ok := groupPos[col]; ok {
			return fmt.Errorf("duplicate GROUP BY field %s", g.Text)
		}
		groupPos[col] = len(groupCols)
		groupCols = append(groupCols, col)
		s.columns = append(s.columns, col)
	}

	var aggs []sqlAggSpec
	aggIndex := make(map[sqlAggSpec]int)
	addAgg := func(fn string, col int, distinct bool) int {
		spec := sqlAggSpec{fn: fn, col: col, distinct: distinct}
		if idx, ok := aggIndex[spec]; ok {
			return idx
		}
		idx := len(aggs)
		aggIndex[spec] = idx
		aggs = append(aggs, spec)
		return idx
	}

	fieldAgg := make([]int, len(st.Fields))
	for i, f := range st.Fields {
		if f.Function == "" {
			if _, ok := groupPos[cols[i]]; !ok {
				return fmt.Errorf("add %s to GROUP BY", f.Text)
			}
			fieldAgg[i] = -1
			continue
		}
		fieldAgg[i] = addAgg(f.Function, cols[i], f.Distinct)
	}

	var havingPlans []sqlHavingPlan
	for _, h := range st.Having {
		if h.Function != "" {
			col := -1
			if !h.Field.Wildcard() {
				c, e := s.resolve(h.Field)
				if e != nil {
					return e
				}
				col = c
				s.columns = append(s.columns, c)
			}
			idx := addAgg(h.Function, col, h.Distinct)
			test, e := compileSQLTest(0, h)
			if e != nil {
				return e
			}
			havingPlans = append(havingPlans, sqlHavingPlan{isAgg: true, aggIdx: idx, test: test})
			continue
		}
		matched := -1
		if h.Field.Qualifier == "" {
			for i, f := range st.Fields {
				if f.Alias != "" && !f.ImplicitAlias && h.Field.Matches(f.Alias) {
					if matched >= 0 {
						return fmt.Errorf("ambiguous HAVING %s", h.Field.Text)
					}
					matched = i
				}
			}
		}
		test, e := compileSQLTest(0, h)
		if e != nil {
			return e
		}
		if matched >= 0 {
			if st.Fields[matched].Function != "" {
				havingPlans = append(havingPlans, sqlHavingPlan{isAgg: true, aggIdx: fieldAgg[matched], test: test})
			} else {
				havingPlans = append(havingPlans, sqlHavingPlan{isAgg: false, groupIdx: groupPos[cols[matched]], test: test})
			}
			continue
		}
		col, e := s.resolve(h.Field)
		if e != nil {
			return e
		}
		gIdx, ok := groupPos[col]
		if !ok {
			return fmt.Errorf("HAVING requires a grouped column, aggregate or alias: %s", h.Field.Text)
		}
		havingPlans = append(havingPlans, sqlHavingPlan{isAgg: false, groupIdx: gIdx, test: test})
	}

	var orderIdx []int
	for _, o := range st.Order {
		idx, err := sqlOrderAlias(st.Fields, o.Field)
		if err != nil {
			return err
		}
		positionalOrRow := !o.Field.Quoted && (strings.EqualFold(o.Field.Text, "_row") || isPositionalColName(o.Field.Text))
		if idx < 0 && !positionalOrRow && o.Field.Qualifier == "" {
			for i, f := range st.Fields {
				if o.Field.Matches(f.Label()) {
					if idx >= 0 {
						return fmt.Errorf("ambiguous ORDER BY %s", o.Field.Text)
					}
					idx = i
				}
			}
		}
		if idx < 0 {
			col, err := s.resolve(o.Field)
			if err != nil {
				return err
			}
			for i, f := range st.Fields {
				if f.Function == "" && cols[i] == col {
					idx = i
					break
				}
			}
		}
		if idx < 0 {
			return fmt.Errorf("ORDER BY requires a selected field or aggregate alias: %s", o.Field.Text)
		}
		orderIdx = append(orderIdx, idx)
	}

	s.scanColumns()
	if n == 0 {
		return nil
	}

	// Build a column-grouped aggregate plan so each source column is fetched,
	// validated, and decimal-parsed at most once per row, and SUM/AVG on the
	// same column share a single (sum, numCount) accumulator slot.
	countStarSlot := -1
	nStates := 0
	aggStateSlot := make([]int, len(aggs))
	var colPlans []sqlColAggPlan
	colPlanIdx := make(map[int]int, len(aggs))
	for i, spec := range aggs {
		if spec.fn == "COUNT" && spec.col < 0 {
			if countStarSlot < 0 {
				countStarSlot = nStates
				nStates++
			}
			aggStateSlot[i] = countStarSlot
			continue
		}
		pIdx, ok := colPlanIdx[spec.col]
		if !ok {
			pIdx = len(colPlans)
			colPlanIdx[spec.col] = pIdx
			colPlans = append(colPlans, sqlColAggPlan{
				col:          spec.col,
				countSlot:    -1,
				distinctSlot: -1,
				sumSlot:      -1,
				minSlot:      -1,
				maxSlot:      -1,
			})
		}
		cp := &colPlans[pIdx]
		switch spec.fn {
		case "COUNT":
			if spec.distinct {
				if cp.distinctSlot < 0 {
					cp.distinctSlot = nStates
					nStates++
				}
				aggStateSlot[i] = cp.distinctSlot
			} else {
				if cp.countSlot < 0 {
					cp.countSlot = nStates
					nStates++
				}
				aggStateSlot[i] = cp.countSlot
			}
		case "SUM", "AVG":
			if cp.sumSlot < 0 {
				cp.sumSlot = nStates
				nStates++
			}
			cp.needNum = true
			aggStateSlot[i] = cp.sumSlot
		case "MIN":
			if cp.minSlot < 0 {
				cp.minSlot = nStates
				nStates++
			}
			cp.needNum = true
			aggStateSlot[i] = cp.minSlot
		case "MAX":
			if cp.maxSlot < 0 {
				cp.maxSlot = nStates
				nStates++
			}
			cp.needNum = true
			aggStateSlot[i] = cp.maxSlot
		}
	}

	var entries []sqlGroupEntry
	var aggPool []sqlAggState
	var groupMapText map[string]int
	var groupMapNum map[uint64]int
	var groupMapAmt map[uint64]int
	var groupMapOne map[sqlTypedKey]int
	var groupMapMulti map[string]int
	if len(groupCols) == 0 {
		entries = []sqlGroupEntry{{}}
		aggPool = make([]sqlAggState, nStates)
	} else if len(groupCols) == 1 {
		entries = make([]sqlGroupEntry, 0, 64)
		if nStates > 0 {
			aggPool = make([]sqlAggState, 0, 64*nStates)
		}
	} else {
		groupMapMulti = make(map[string]int, 64)
		entries = make([]sqlGroupEntry, 0, 64)
		if nStates > 0 {
			aggPool = make([]sqlAggState, 0, 64*nStates)
		}
	}

	var keyScratch []byte
	var keyRow []sqlTypedKey
	if len(groupCols) > 1 {
		keyRow = make([]sqlTypedKey, len(groupCols))
	}
	var usedBytes int64
	matchedRows := 0
	isSQLite := s.wb.Format == "sqlite"
	groupCount := len(groupCols)
	groupCol0 := 0
	if groupCount == 1 {
		groupCol0 = groupCols[0]
	}

	chargeBytes := func(delta int64) error {
		usedBytes += delta
		if usedBytes > formats.QuerySortMemoryBytes {
			return errors.New("SQL GROUP BY exceeds group or memory limit; narrow the query")
		}
		return nil
	}

	var cellScratch sqlCell
	err := s.scan(ctx, tests, 0, func(row sqlInput) error {
		matchedRows++
		var gIdx int
		switch groupCount {
		case 0:
			gIdx = 0
		case 1:
			var c *sqlCell
			var ok bool
			if row.buf != nil {
				c, ok = row.buf.cellPtr(groupCol0)
			}
			if c == nil {
				c, ok = row.cellPtrSlow(groupCol0, &cellScratch)
			}
			if c.cacheMissing {
				return fmt.Errorf("missing formula value in GROUP BY at %s", s.cellLocation(groupCol0, row))
			}
			if isSQLite && ambiguousSQLitePlaceholder(c.raw) {
				return errors.New("SQLite retained an ambiguous NULL/BLOB marker in the grouping column")
			}
			if ok && !s.textAmounts && c.sourceType != "binary" && (c.typ == "s" || c.typ == "str" || c.typ == "inlineStr") {
				idx, exists := groupMapText[c.raw]
				if !exists {
					if len(entries) >= sqlMaxGroups {
						return errors.New("SQL GROUP BY exceeds group or memory limit; narrow the query")
					}
					if err := chargeBytes(int64(len(c.raw)) + 128 + int64(nStates)*112); err != nil {
						return err
					}
					if groupMapText == nil {
						groupMapText = make(map[string]int, 64)
					}
					idx = len(entries)
					groupMapText[c.raw] = idx
					entries = append(entries, sqlGroupEntry{key0: sqlTypedKey{kind: 't', text: c.raw}})
					aggPool = growAggPool(aggPool, nStates)
				}
				gIdx = idx
				break
			}
			k := makeSQLTypedKeyPtr(c, ok, s.textAmounts)
			if k.kind == 't' {
				idx, exists := groupMapText[k.text]
				if !exists {
					if len(entries) >= sqlMaxGroups {
						return errors.New("SQL GROUP BY exceeds group or memory limit; narrow the query")
					}
					if err := chargeBytes(int64(len(k.text)) + 128 + int64(nStates)*112); err != nil {
						return err
					}
					if groupMapText == nil {
						groupMapText = make(map[string]int, 64)
					}
					idx = len(entries)
					groupMapText[k.text] = idx
					entries = append(entries, sqlGroupEntry{key0: k})
					aggPool = growAggPool(aggPool, nStates)
				}
				gIdx = idx
				break
			}
			if k.fixed {
				if pk, packed := packSQLFixedKey(k.numLo, k.numHi, k.scale); packed {
					if k.kind == 'n' {
						idx, exists := groupMapNum[pk]
						if !exists {
							if len(entries) >= sqlMaxGroups {
								return errors.New("SQL GROUP BY exceeds group or memory limit; narrow the query")
							}
							if err := chargeBytes(128 + int64(nStates)*112); err != nil {
								return err
							}
							if groupMapNum == nil {
								groupMapNum = make(map[uint64]int, 64)
							}
							idx = len(entries)
							groupMapNum[pk] = idx
							entries = append(entries, sqlGroupEntry{key0: k})
							aggPool = growAggPool(aggPool, nStates)
						}
						gIdx = idx
						break
					}
					if k.kind == 'a' {
						idx, exists := groupMapAmt[pk]
						if !exists {
							if len(entries) >= sqlMaxGroups {
								return errors.New("SQL GROUP BY exceeds group or memory limit; narrow the query")
							}
							if err := chargeBytes(128 + int64(nStates)*112); err != nil {
								return err
							}
							if groupMapAmt == nil {
								groupMapAmt = make(map[uint64]int, 64)
							}
							idx = len(entries)
							groupMapAmt[pk] = idx
							entries = append(entries, sqlGroupEntry{key0: k})
							aggPool = growAggPool(aggPool, nStates)
						}
						gIdx = idx
						break
					}
				}
			}
			idx, exists := groupMapOne[k]
			if !exists {
				if len(entries) >= sqlMaxGroups {
					return errors.New("SQL GROUP BY exceeds group or memory limit; narrow the query")
				}
				if err := chargeBytes(int64(len(k.text)) + 128 + int64(nStates)*112); err != nil {
					return err
				}
				if groupMapOne == nil {
					groupMapOne = make(map[sqlTypedKey]int, 64)
				}
				idx = len(entries)
				groupMapOne[k] = idx
				entries = append(entries, sqlGroupEntry{key0: k})
				aggPool = growAggPool(aggPool, nStates)
			}
			gIdx = idx
		default:
			keyScratch = keyScratch[:0]
			for i, col := range groupCols {
				var c *sqlCell
				var ok bool
				if row.buf != nil {
					c, ok = row.buf.cellPtr(col)
				}
				if c == nil {
					c, ok = row.cellPtrSlow(col, &cellScratch)
				}
				if c.cacheMissing {
					return fmt.Errorf("missing formula value in GROUP BY at %s", s.cellLocation(col, row))
				}
				if isSQLite && ambiguousSQLitePlaceholder(c.raw) {
					return errors.New("SQLite retained an ambiguous NULL/BLOB marker in the grouping column")
				}
				tk := makeSQLTypedKeyPtr(c, ok, s.textAmounts)
				keyRow[i] = tk
				keyScratch = appendSQLTypedKey(keyScratch, tk)
			}
			idx, exists := groupMapMulti[string(keyScratch)]
			if !exists {
				if len(entries) >= sqlMaxGroups {
					return errors.New("SQL GROUP BY exceeds group or memory limit; narrow the query")
				}
				cost := int64(len(keyScratch)) + 128 + int64(groupCount)*48 + int64(nStates)*112
				for _, tk := range keyRow {
					cost += int64(len(tk.text))
				}
				if err := chargeBytes(cost); err != nil {
					return err
				}
				idx = len(entries)
				groupMapMulti[string(keyScratch)] = idx
				keysCopy := make([]sqlTypedKey, groupCount)
				copy(keysCopy, keyRow)
				entries = append(entries, sqlGroupEntry{keys: keysCopy})
				aggPool = growAggPool(aggPool, nStates)
			}
			gIdx = idx
		}

		if nStates == 0 {
			return nil
		}
		states := aggPool[gIdx*nStates : (gIdx+1)*nStates]
		if countStarSlot >= 0 {
			states[countStarSlot].count++
		}
		for i := range colPlans {
			cp := &colPlans[i]
			var c *sqlCell
			var ok bool
			if row.buf != nil {
				c, ok = row.buf.cellPtr(cp.col)
			}
			if c == nil {
				c, ok = row.cellPtrSlow(cp.col, &cellScratch)
			}
			if c.cacheMissing {
				return fmt.Errorf("missing formula value in aggregate at %s", s.cellLocation(cp.col, row))
			}
			if isSQLite && ambiguousSQLitePlaceholder(c.raw) {
				return errors.New("SQLite retained an ambiguous NULL/BLOB marker in the aggregate column")
			}
			if !ok {
				continue
			}
			if cp.countSlot >= 0 {
				states[cp.countSlot].count++
			}
			if cp.distinctSlot >= 0 {
				stAgg := &states[cp.distinctSlot]
				if stAgg.distinct == nil {
					stAgg.distinct = &sqlDistinctSet{}
				}
				if _, err := stAgg.distinct.addCell(c, true, s.textAmounts, chargeBytes); err != nil {
					return err
				}
			}
			if !cp.needNum {
				continue
			}
			ex, isNum := sqlCellExactPtr(s.textAmounts, c)
			if !isNum {
				continue
			}
			if cp.sumSlot >= 0 {
				stAgg := &states[cp.sumSlot]
				if stAgg.numCount == 0 {
					stAgg.sum = ex
				} else {
					sum, addErr := stAgg.sum.Add(ex)
					if addErr != nil {
						return addErr
					}
					stAgg.sum = sum
				}
				stAgg.numCount++
				if rb := analysis.ExactNumBytes(stAgg.sum); rb > stAgg.ratBytes {
					if err := chargeBytes(rb - stAgg.ratBytes); err != nil {
						return err
					}
					stAgg.ratBytes = rb
				}
			}
			if cp.minSlot >= 0 {
				stAgg := &states[cp.minSlot]
				if !stAgg.hasMinMax || ex.Cmp(stAgg.min) < 0 {
					stAgg.min = ex
					stAgg.hasMinMax = true
				}
				stAgg.numCount++
			}
			if cp.maxSlot >= 0 {
				stAgg := &states[cp.maxSlot]
				if !stAgg.hasMinMax || ex.Cmp(stAgg.max) > 0 {
					stAgg.max = ex
					stAgg.hasMinMax = true
				}
				stAgg.numCount++
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if s.plan != nil && s.sink == nil {
		s.plan.Matched = matchedRows
	}

	aggVals := make([]sqlAggResult, len(aggs))
	var seenDistinct map[string]struct{}
	var distinctScratch []byte
	var distinctBytes int64
	if st.Distinct {
		seenDistinct = make(map[string]struct{})
	}

	kept := make([]sqlKeptGroup, 0, len(entries))
	finalAggs := make([]sqlAggResult, 0, len(entries)*len(aggs))
	var sortKeyPool []sqlSortValue
	if len(orderIdx) > 0 {
		sortKeyPool = make([]sqlSortValue, 0, len(entries)*len(orderIdx))
	}

	for entryIdx, entry := range entries {
		if entryIdx&63 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		var states []sqlAggState
		if nStates > 0 {
			states = aggPool[entryIdx*nStates : (entryIdx+1)*nStates]
		}
		for i, spec := range aggs {
			stAgg := &states[aggStateSlot[i]]
			switch spec.fn {
			case "COUNT":
				cnt := stAgg.count
				if spec.distinct {
					if stAgg.distinct != nil {
						cnt = stAgg.distinct.count
					} else {
						cnt = 0
					}
				}
				aggVals[i] = sqlAggResult{
					ok:     true,
					isInt:  true,
					intVal: cnt,
					num:    analysis.ExactNumFromInt64(cnt),
				}
			case "SUM":
				if stAgg.numCount > 0 {
					aggVals[i] = sqlAggResult{ok: true, num: stAgg.sum}
				} else {
					aggVals[i] = sqlAggResult{}
				}
			case "AVG":
				if stAgg.numCount > 0 {
					avgNum, avgText, avgErr := analysis.ExactAverage(stAgg.sum, stAgg.numCount)
					if avgErr != nil {
						return avgErr
					}
					aggVals[i] = sqlAggResult{ok: true, num: avgNum, text: avgText}
				} else {
					aggVals[i] = sqlAggResult{}
				}
			case "MIN":
				if stAgg.hasMinMax {
					aggVals[i] = sqlAggResult{ok: true, num: stAgg.min}
				} else {
					aggVals[i] = sqlAggResult{}
				}
			case "MAX":
				if stAgg.hasMinMax {
					aggVals[i] = sqlAggResult{ok: true, num: stAgg.max}
				} else {
					aggVals[i] = sqlAggResult{}
				}
			}
		}

		pass := true
		for _, hp := range havingPlans {
			if hp.isAgg {
				av := aggVals[hp.aggIdx]
				if !evalSQLTestOnExactNum(av.num, av.ok, hp.test) {
					pass = false
					break
				}
			} else {
				if !entry.keyAt(groupCount, hp.groupIdx).evalHaving(hp.test, s.textAmounts) {
					pass = false
					break
				}
			}
		}
		if !pass {
			continue
		}

		if st.Distinct {
			distinctScratch = distinctScratch[:0]
			for i, f := range st.Fields {
				if f.Function == "" {
					distinctScratch = appendSQLTypedKey(distinctScratch, entry.keyAt(groupCount, groupPos[cols[i]]))
				} else {
					av := aggVals[fieldAgg[i]]
					if !av.ok {
						distinctScratch = appendSQLTypedKey(distinctScratch, sqlTypedKey{kind: '0'})
					} else if lo, hi, sc, ok := av.num.CanonicalFixed(); ok {
						distinctScratch = appendSQLTypedKey(distinctScratch, sqlTypedKey{kind: 'n', fixed: true, numLo: lo, numHi: hi, scale: sc})
					} else {
						text := av.text
						if text == "" {
							text = av.num.ExactString()
						}
						distinctScratch = appendSQLTypedKey(distinctScratch, sqlTypedKey{kind: 'n', text: text})
					}
				}
			}
			if _, dup := seenDistinct[string(distinctScratch)]; dup {
				continue
			}
			distinctBytes += int64(len(distinctScratch)) + 64
			if distinctBytes > formats.QuerySortMemoryBytes {
				return errors.New("SQL DISTINCT exceeds memory limit; narrow the query")
			}
			seenDistinct[string(distinctScratch)] = struct{}{}
		}

		aggOff := len(finalAggs)
		finalAggs = append(finalAggs, aggVals...)
		keyOff := len(sortKeyPool)
		for _, idx := range orderIdx {
			f := st.Fields[idx]
			if f.Function == "" {
				sortKeyPool = append(sortKeyPool, entry.keyAt(groupCount, groupPos[cols[idx]]).sortValue())
			} else {
				av := aggVals[fieldAgg[idx]]
				if av.ok {
					sortKeyPool = append(sortKeyPool, sqlSortValue{kind: 1, num: av.num})
				} else {
					sortKeyPool = append(sortKeyPool, sqlSortValue{})
				}
			}
		}
		kept = append(kept, sqlKeptGroup{entryIdx: entryIdx, aggOffset: aggOff, keyOffset: keyOff})
	}

	if len(st.Order) > 0 {
		nOrder := len(orderIdx)
		cmpKept := func(a, b sqlKeptGroup) int {
			ak := sortKeyPool[a.keyOffset : a.keyOffset+nOrder]
			bk := sortKeyPool[b.keyOffset : b.keyOffset+nOrder]
			for i := 0; i < nOrder; i++ {
				v := ak[i].cmp(&bk[i])
				if v != 0 {
					if st.Order[i].Desc {
						return -v
					}
					return v
				}
			}
			return cmp.Compare(a.entryIdx, b.entryIdx)
		}
		topK := len(kept)
		if off < len(kept) && n < len(kept)-off {
			topK = off + n
		}
		if topK > 0 && topK < len(kept)/4 {
			heap := kept[:topK]
			siftDown := func(i int) {
				item := heap[i]
				for {
					left := 2*i + 1
					if left >= topK {
						break
					}
					worst := left
					if right := left + 1; right < topK && cmpKept(heap[right], heap[left]) > 0 {
						worst = right
					}
					if cmpKept(heap[worst], item) <= 0 {
						break
					}
					heap[i] = heap[worst]
					i = worst
				}
				heap[i] = item
			}
			for i := topK/2 - 1; i >= 0; i-- {
				siftDown(i)
			}
			for i := topK; i < len(kept); i++ {
				if cmpKept(kept[i], heap[0]) < 0 {
					heap[0] = kept[i]
					siftDown(0)
				}
			}
			slices.SortFunc(heap, cmpKept)
			kept = heap
		} else {
			slices.SortStableFunc(kept, cmpKept)
		}
	}

	emitStart := min(off, len(kept))
	emitEnd := min(off+n, len(kept))
	window := kept[emitStart:emitEnd]
	nCols := len(cols)

	formatChunk := func(chunk []sqlKeptGroup, valPool []string, ptrPool []*string, numArena []byte, spans []sqlArenaSpan, kindsArena []byte, checkBudget bool, budget int) ([]byte, []sqlArenaSpan, []byte, int, error) {
		for wi, kg := range chunk {
			entry := entries[kg.entryIdx]
			rowAggs := finalAggs[kg.aggOffset : kg.aggOffset+len(aggs)]
			base := wi * nCols
			for i, f := range st.Fields {
				slot := base + i
				if f.Function == "" {
					tk := entry.keyAt(groupCount, groupPos[cols[i]])
					kindsArena = append(kindsArena, tk.kind)
					if tk.kind == '0' {
						continue
					}
					if tk.fixed {
						start := int32(len(numArena))
						numArena = analysis.ExactNumFromFixed(tk.numLo, tk.numHi, tk.scale).AppendExact(numArena)
						end := int32(len(numArena))
						spans = append(spans, sqlArenaSpan{slot: slot, start: start, end: end})
						ptrPool[slot] = &valPool[slot]
						budget -= int(end-start) + 32
					} else {
						valPool[slot] = tk.text
						ptrPool[slot] = &valPool[slot]
						budget -= len(tk.text) + 32
					}
				} else {
					av := rowAggs[fieldAgg[i]]
					if av.ok {
						kindsArena = append(kindsArena, 'n')
						if av.text != "" {
							valPool[slot] = av.text
							ptrPool[slot] = &valPool[slot]
							budget -= len(av.text) + 32
						} else {
							start := int32(len(numArena))
							if av.isInt {
								numArena = strconv.AppendInt(numArena, av.intVal, 10)
							} else {
								numArena = av.num.AppendExact(numArena)
							}
							end := int32(len(numArena))
							spans = append(spans, sqlArenaSpan{slot: slot, start: start, end: end})
							ptrPool[slot] = &valPool[slot]
							budget -= int(end-start) + 32
						}
					} else {
						kindsArena = append(kindsArena, '0')
					}
				}
			}
			if checkBudget && budget < 0 {
				return numArena, spans, kindsArena, budget, fmt.Errorf("SQL result exceeds %s", formatSQLByteLimit(s.resultBytes()))
			}
		}
		return numArena, spans, kindsArena, budget, nil
	}

	if s.sink != nil {
		// Streaming into a UNION ALL consumer: skip the per-branch 4 MiB output
		// budget (GROUP BY already enforces sqlMaxGroups / QuerySortMemoryBytes,
		// and the outer UNION ALL enforces resultBytes() on actual output).
		const chunkSize = 64
		allocRows := min(len(window), chunkSize)
		valPool := make([]string, allocRows*nCols)
		ptrPool := make([]*string, allocRows*nCols)
		numArena := make([]byte, 0, allocRows*max(1, nCols)*12)
		spans := make([]sqlArenaSpan, 0, allocRows*nCols)
		kindsArena := make([]byte, 0, allocRows*nCols)
		for start := 0; start < len(window); start += chunkSize {
			chunk := window[start:min(start+chunkSize, len(window))]
			clear(ptrPool[:len(chunk)*nCols])
			numArena = numArena[:0]
			spans = spans[:0]
			kindsArena = kindsArena[:0]
			var fmtErr error
			numArena, spans, kindsArena, _, fmtErr = formatChunk(chunk, valPool, ptrPool, numArena, spans, kindsArena, false, 0)
			if fmtErr != nil {
				return fmtErr
			}
			if len(spans) > 0 {
				arenaStr := string(numArena)
				for _, sp := range spans {
					valPool[sp.slot] = arenaStr[sp.start:sp.end]
				}
			}
			kindsStr := string(kindsArena)
			for wi := range chunk {
				base := wi * nCols
				row := sqlResultRow{Values: ptrPool[base : base+nCols]}
				row.Kinds = kindsStr[base : base+nCols]
				if err := s.sink(row); err != nil {
					return err
				}
			}
		}
		return nil
	}

	emitCount := min(len(window), s.rowLimit())
	if emitCount == 0 {
		if len(window) > 0 {
			out.More = true
		}
		return nil
	}
	valPool := make([]string, emitCount*nCols)
	ptrPool := make([]*string, emitCount*nCols)
	numArena := make([]byte, 0, emitCount*max(1, nCols)*12)
	spans := make([]sqlArenaSpan, 0, emitCount*nCols)
	kindsArena := make([]byte, 0, emitCount*nCols)
	var fmtErr error
	numArena, spans, kindsArena, _, fmtErr = formatChunk(window[:emitCount], valPool, ptrPool, numArena, spans, kindsArena, true, s.resultBytes())
	if fmtErr != nil {
		return fmtErr
	}
	if len(spans) > 0 {
		arenaStr := string(numArena)
		for _, sp := range spans {
			valPool[sp.slot] = arenaStr[sp.start:sp.end]
		}
	}
	kindsStr := string(kindsArena)
	if cap(out.Rows) < emitCount {
		out.Rows = make([]sqlResultRow, 0, emitCount)
	}
	for wi := 0; wi < emitCount; wi++ {
		base := wi * nCols
		row := sqlResultRow{Values: ptrPool[base : base+nCols]}
		row.Kinds = kindsStr[base : base+nCols]
		if err := s.emitResult(out, row); err != nil {
			return err
		}
	}
	if len(window) > emitCount {
		out.More = true
	}
	return nil
}
