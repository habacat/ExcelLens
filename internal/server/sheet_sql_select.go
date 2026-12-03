package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"excellens/internal/analysis"
	"excellens/internal/formats"
	"excellens/internal/sheetsql"
)

var errSQLPageDone = errors.New("SQL page complete")

type sqlSortValue struct {
	text string
	num  analysis.ExactNum
	kind int // 0=NULL, 1=number, 2=boolean, 3=text/other
}

// Write into reusable probe storage. The discriminator selects the live field.
func (v *sqlSortValue) setCell(c *sqlCell, exists, textAmounts bool) {
	v.text = ""
	v.num = analysis.ExactNum{}
	if !exists {
		v.kind = 0
		return
	}
	if c.typ == "b" {
		v.kind = 2
		if c.raw == "1" || strings.EqualFold(c.raw, "true") {
			v.text = "1"
		} else {
			v.text = "0"
		}
		return
	}
	if n, ok := sqlCellExactPtr(textAmounts, c); ok {
		v.kind = 1
		v.num = n
		return
	}
	v.kind = 3
	v.text = c.raw
}

func (a *sqlSortValue) cmp(b *sqlSortValue) int {
	if a.kind != b.kind {
		return cmp.Compare(a.kind, b.kind)
	}
	if a.kind == 1 {
		return a.num.Cmp(b.num)
	}
	return strings.Compare(a.text, b.text)
}

type sqlOrderedRow struct {
	row   sqlResultRow
	vals  []string
	keys  []sqlSortValue
	bytes int
}

// sqlHeap is a typed binary max-heap (ordered by compare descending so rows[0]
// is the worst element in a Top-K window), avoiding container/heap interface
// boxing and supporting single-pass in-place eviction.
type sqlHeap struct {
	rows  []sqlOrderedRow
	order []sheetsql.Sort
}

func (h *sqlHeap) compareKeys(keys []sqlSortValue, rowNum int, b *sqlOrderedRow) int {
	for i := range keys {
		v := keys[i].cmp(&b.keys[i])
		if v != 0 {
			if h.order[i].Desc {
				return -v
			}
			return v
		}
	}
	return cmp.Compare(rowNum, b.row.Number)
}
func (h *sqlHeap) compare(a, b sqlOrderedRow) int {
	return h.compareKeys(a.keys, a.row.Number, &b)
}
func (h *sqlHeap) pushRow(row sqlOrderedRow) {
	h.rows = append(h.rows, row)
	h.siftUp(len(h.rows) - 1)
}
func (h *sqlHeap) siftUp(i int) {
	row := h.rows[i]
	for i > 0 {
		parent := (i - 1) / 2
		if h.compareKeys(row.keys, row.row.Number, &h.rows[parent]) <= 0 {
			break
		}
		h.rows[i] = h.rows[parent]
		i = parent
	}
	h.rows[i] = row
}
func (h *sqlHeap) siftDown(i int) {
	row := h.rows[i]
	for {
		left := 2*i + 1
		if left >= len(h.rows) {
			break
		}
		best := left
		if right := left + 1; right < len(h.rows) && h.compareKeys(h.rows[right].keys, h.rows[right].row.Number, &h.rows[left]) > 0 {
			best = right
		}
		if h.compareKeys(h.rows[best].keys, h.rows[best].row.Number, &row) <= 0 {
			break
		}
		h.rows[i] = h.rows[best]
		i = best
	}
	h.rows[i] = row
}

func (s *sqlSheet) selectSQL(ctx context.Context, st sheetsql.Statement, cols []int, tests []sqlTest, off, n int, out *sheetSQLResult) error {
	var keys []int
	for _, o := range st.Order {
		name := o.Field
		alias, err := sqlOrderAlias(st.Fields, o.Field)
		if err != nil {
			return err
		}
		if alias >= 0 {
			name = st.Fields[alias].Identifier
		}
		c, e := s.resolve(name)
		if e != nil {
			return e
		}
		if st.Distinct && !slices.Contains(cols, c) {
			return errors.New("ORDER BY expression must appear in SELECT DISTINCT list")
		}
		s.columns = append(s.columns, c)
		keys = append(keys, c)
	}
	s.scanColumns()
	if n == 0 {
		return nil
	}
	if s.sink != nil && len(keys) == 0 && !st.Distinct && len(tests) == 0 && s.unionPassThrough != nil {
		return s.unionPassThrough(ctx, off, n, func(row sqlResultRow) error {
			out.Missing += len(row.Uncached)
			return s.sink(row)
		})
	}
	if st.Distinct {
		s.operator("distinct")
		s.hideCoordinates = true
	}
	if len(keys) > 0 {
		s.operator("sort-top")
	}
	s.orderInsensitive = len(keys) > 0 || st.Distinct

	topK := off + n
	h := sqlHeap{order: st.Order}
	var slabVals []string
	var slabPtrs []*string
	var slabKeys []sqlSortValue
	slabUsed := 0
	slabCap := 0
	var streamRow sqlOrderedRow
	if s.sink != nil && len(keys) == 0 {
		streamRow.vals = make([]string, len(cols))
		streamRow.row.Values = make([]*string, len(cols))
	}
	if len(keys) > 0 {
		slabCap = min(topK, 256)
		h.rows = make([]sqlOrderedRow, 0, slabCap)
		if slabCap > 0 {
			if len(cols) > 0 {
				slabVals = make([]string, slabCap*len(cols))
				slabPtrs = make([]*string, slabCap*len(cols))
			}
			slabKeys = make([]sqlSortValue, slabCap*len(keys))
		}
	} else if s.sink == nil {
		preCap := min(n, s.rowLimit(), 256)
		slabCap = preCap
		slabVals = make([]string, slabCap*len(cols))
		slabPtrs = make([]*string, slabCap*len(cols))
		if cap(out.Rows) < preCap {
			out.Rows = make([]sqlResultRow, 0, preCap)
		}
	}
	skip := 0
	if s.idx != nil && len(keys) == 0 && len(tests) == 0 && len(s.overlayRows) == 0 && !st.Distinct {
		skip, off = off, 0
	}

	var seenOne sqlDistinctSet
	var seenMulti map[string]struct{}
	var distinctScratch []byte
	var distinctBytes int64
	if st.Distinct && len(cols) > 1 {
		seenMulti = make(map[string]struct{})
	}
	chargeDistinct := func(delta int64) error {
		distinctBytes += delta
		if distinctBytes > formats.QuerySortMemoryBytes {
			return errors.New("SQL DISTINCT exceeds memory limit; narrow the query")
		}
		return nil
	}

	probeKeys := make([]sqlSortValue, len(keys))
	order0Desc := len(st.Order) > 0 && st.Order[0].Desc
	kindsBuf := make([]byte, len(cols))
	lastKinds := ""
	isSQLite := s.wb.Format == "sqlite"
	size, whereMatched, emittedMatched := 0, 0, 0

	var cellScratch sqlCell
	err := s.scan(ctx, tests, skip, func(r sqlInput) error {
		whereMatched++
		if st.Distinct {
			if len(cols) == 1 {
				col := cols[0]
				var c *sqlCell
				var ok bool
				if r.buf != nil {
					c, ok = r.buf.cellPtr(col)
				}
				if c == nil {
					c, ok = r.cellPtrSlow(col, &cellScratch)
				}
				if c.cacheMissing {
					return fmt.Errorf("missing formula value in DISTINCT at %s", s.cellLocation(col, r))
				}
				if isSQLite && ambiguousSQLitePlaceholder(c.raw) {
					return errors.New("SQLite retained an ambiguous NULL/BLOB marker in SELECT DISTINCT")
				}
				added, dErr := seenOne.addCell(c, ok, s.textAmounts, chargeDistinct)
				if dErr != nil {
					return dErr
				}
				if !added {
					return nil
				}
			} else {
				distinctScratch = distinctScratch[:0]
				for _, col := range cols {
					var c *sqlCell
					var ok bool
					if r.buf != nil {
						c, ok = r.buf.cellPtr(col)
					}
					if c == nil {
						c, ok = r.cellPtrSlow(col, &cellScratch)
					}
					if c.cacheMissing {
						return fmt.Errorf("missing formula value in DISTINCT at %s", s.cellLocation(col, r))
					}
					if isSQLite && ambiguousSQLitePlaceholder(c.raw) {
						return errors.New("SQLite retained an ambiguous NULL/BLOB marker in SELECT DISTINCT")
					}
					distinctScratch = appendSQLTypedKey(distinctScratch, makeSQLTypedKeyPtr(c, ok, s.textAmounts))
				}
				if _, dup := seenMulti[string(distinctScratch)]; dup {
					return nil
				}
				distinctBytes += int64(len(distinctScratch)) + 64
				if distinctBytes > formats.QuerySortMemoryBytes {
					return errors.New("SQL DISTINCT exceeds memory limit; narrow the query")
				}
				seenMulti[string(distinctScratch)] = struct{}{}
			}
		}

		emittedMatched++
		if len(keys) == 0 {
			if emittedMatched <= off {
				return nil
			}
			if s.full(out) {
				out.More = true
				return errSQLPageDone
			}
		}

		keyBytes := 0
		if len(keys) == 1 {
			var c *sqlCell
			var ok bool
			if r.buf != nil {
				c, ok = r.buf.cellPtr(keys[0])
			}
			if c == nil {
				c, ok = r.cellPtrSlow(keys[0], &cellScratch)
			}
			if isSQLite && ambiguousSQLitePlaceholder(c.raw) {
				return errors.New("ambiguous SQLite NULL/BLOB in ORDER BY")
			}
			if c.cacheMissing {
				return fmt.Errorf("missing formula value in ORDER BY at %s", s.cellLocation(keys[0], r))
			}
			kv := &probeKeys[0]
			kv.setCell(c, ok, s.textAmounts)
			if len(h.rows) == topK {
				v := kv.cmp(&h.rows[0].keys[0])
				if order0Desc {
					v = -v
				}
				if v > 0 || (v == 0 && r.row >= h.rows[0].row.Number) {
					return nil
				}
			}
			keyBytes = len(c.raw) + 64
		} else if len(keys) > 1 {
			for i, k := range keys {
				var c *sqlCell
				var ok bool
				if r.buf != nil {
					c, ok = r.buf.cellPtr(k)
				}
				if c == nil {
					c, ok = r.cellPtrSlow(k, &cellScratch)
				}
				if isSQLite && ambiguousSQLitePlaceholder(c.raw) {
					return errors.New("ambiguous SQLite NULL/BLOB in ORDER BY")
				}
				if c.cacheMissing {
					return fmt.Errorf("missing formula value in ORDER BY at %s", s.cellLocation(k, r))
				}
				probeKeys[i].setCell(c, ok, s.textAmounts)
				keyBytes += len(c.raw) + 64
			}
			if len(h.rows) == topK && h.compareKeys(probeKeys, r.row, &h.rows[0]) >= 0 {
				return nil
			}
		}

		evicting := len(keys) > 0 && len(h.rows) == topK
		var row sqlOrderedRow
		if evicting {
			evicted := &h.rows[0]
			size -= evicted.bytes
			row = sqlOrderedRow{
				row:   sqlResultRow{Number: r.row, Values: evicted.row.Values, Uncached: evicted.row.Uncached[:0]},
				vals:  evicted.vals,
				keys:  evicted.keys,
				bytes: 64 + len(cols)*32 + keyBytes,
			}
			clear(row.row.Values)
			copy(row.keys, probeKeys)
		} else if s.sink != nil && len(keys) == 0 {
			row = streamRow
			row.row.Number = r.row
			row.bytes = 64 + len(cols)*32
			clear(row.row.Values)
		} else if slabUsed < slabCap {
			cBase := slabUsed * len(cols)
			kBase := slabUsed * len(keys)
			slabUsed++
			row = sqlOrderedRow{
				row:   sqlResultRow{Number: r.row, Values: slabPtrs[cBase : cBase+len(cols)]},
				vals:  slabVals[cBase : cBase+len(cols)],
				keys:  slabKeys[kBase : kBase+len(keys)],
				bytes: 64 + len(cols)*32 + keyBytes,
			}
			copy(row.keys, probeKeys)
		} else {
			row = sqlOrderedRow{
				row:   sqlResultRow{Number: r.row, Values: make([]*string, len(cols))},
				vals:  make([]string, len(cols)),
				bytes: 64 + len(cols)*32 + keyBytes,
			}
			if len(keys) > 0 {
				row.keys = make([]sqlSortValue, len(keys))
				copy(row.keys, probeKeys)
			}
		}
		vals := row.vals
		ptrs := row.row.Values
		for i, col := range cols {
			var c *sqlCell
			var ok bool
			if r.buf != nil {
				c, ok = r.buf.cellPtr(col)
			}
			if c == nil {
				c, ok = r.cellPtrSlow(col, &cellScratch)
			}
			if (s.limitRows > 0 || s.strictOutput) && isSQLite && ambiguousSQLitePlaceholder(c.raw) {
				return errors.New("SQLite retained an ambiguous NULL/BLOB marker in the result column")
			}
			kindsBuf[i] = sqlCellKindPtr(c, ok, s.textAmounts)
			if c.cacheMissing {
				row.row.Uncached = append(row.row.Uncached, i)
			}
			if ok {
				vals[i] = c.raw
				ptrs[i] = &vals[i]
				row.bytes += len(c.raw)
			}
		}
		if string(kindsBuf) != lastKinds {
			lastKinds = string(kindsBuf)
		}
		row.row.Kinds = lastKinds

		if evicting {
			h.rows[0] = row
			h.siftDown(0)
		} else if len(keys) > 0 {
			h.pushRow(row)
		} else {
			if err := s.emitResult(out, row.row); err != nil {
				return err
			}
			out.Missing += len(row.row.Uncached)
		}
		if s.sink == nil || len(keys) > 0 {
			size += row.bytes
		}
		if size > s.resultBytes() && len(keys) == 0 || size > max(32<<20, s.resultBytes()) {
			return errors.New("SQL result exceeds memory limit; narrow the projection or filter")
		}
		if len(keys) == 0 && emittedMatched-off == n {
			return errSQLPageDone
		}
		return nil
	})
	if err != nil && !errors.Is(err, errSQLPageDone) {
		return err
	}
	if s.plan != nil && s.sink == nil {
		s.plan.Matched = whereMatched
	}
	if len(keys) > 0 {
		slices.SortFunc(h.rows, h.compare)
		start := min(off, len(h.rows))
		if s.sink == nil {
			capRows := min(s.rowLimit(), len(h.rows)-start)
			if cap(out.Rows) < capRows {
				out.Rows = make([]sqlResultRow, 0, capRows)
			}
		}
		size = 0
		for _, r := range h.rows[start:] {
			if s.full(out) {
				out.More = true
				break
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if s.sink == nil {
				size += r.bytes
			}
			if size > s.resultBytes() {
				return fmt.Errorf("SQL result exceeds %s", formatSQLByteLimit(s.resultBytes()))
			}
			if err := s.emitResult(out, r.row); err != nil {
				return err
			}
			out.Missing += len(r.row.Uncached)
		}
	}
	return nil
}
