package server

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/bits"
	"slices"
	"sort"
	"strconv"
	"strings"

	"excellens/internal/formats"
	"excellens/internal/reconcile"
	"excellens/internal/sheetsql"
)

type sqlJoinMode uint8

const (
	joinInner sqlJoinMode = iota
	joinLeft
	joinRight
)

type sqlJoinSide struct {
	src           *sqlSheet
	offset, rowID int
	keys          []int
}

func (side sqlJoinSide) slot(col int) int {
	if col == 0 {
		return side.rowID
	}
	return side.offset + col
}
func (side sqlJoinSide) has(id sheetsql.Identifier) bool {
	if id.Qualifier != "" {
		return (sheetsql.Identifier{Text: id.Qualifier, Quoted: id.QualifierQuoted}).Matches(side.src.alias)
	}
	if id.Quoted {
		for _, n := range side.src.headers {
			if n == id.Text {
				return true
			}
		}
		return false
	}
	if _, ok := side.src.names[strings.ToLower(id.Text)]; ok {
		return true
	}
	_, err := side.src.resolve(id)
	return err == nil
}
func (side sqlJoinSide) singleKey(row sqlInput, scratch *sqlCell, isSQLite bool) (reconcile.JoinKeyPart, bool, error) {
	var c *sqlCell
	var present bool
	if row.buf != nil {
		c, present = row.buf.cellPtr(side.keys[0])
	}
	if c == nil {
		c, present = row.cellPtrSlow(side.keys[0], scratch)
	}
	if c.cacheMissing || isSQLite && ambiguousSQLitePlaceholder(c.raw) {
		return reconcile.JoinKeyPart{}, false, fmt.Errorf("unknown JOIN key at %s row %d", side.src.sheet, row.row)
	}
	if !present {
		return reconcile.JoinKeyPart{}, false, nil
	}
	part, err := reconcile.NativeJoinKeyRaw(c.typ, c.raw, c.sourceType)
	if err != nil {
		return reconcile.JoinKeyPart{}, false, err
	}
	return part, true, nil
}

type sqlCompositeEntry struct {
	off      int
	length   int
	hashNext int32
	bucket   sqlJoinBucket
}

func hashJoinBytes(b []byte) uint64 {
	const (
		prime1 = uint64(0x9e3779b185ebca87)
		prime2 = uint64(0xc2b2ae3d27d4eb4f)
	)
	h := uint64(len(b)) * prime1
	for len(b) >= 8 {
		k := binary.LittleEndian.Uint64(b)
		k *= prime2
		k = bits.RotateLeft64(k, 31)
		k *= prime1
		h ^= k
		h = bits.RotateLeft64(h, 27)*prime1 + 0x52dce729
		b = b[8:]
	}
	for _, c := range b {
		h ^= uint64(c) * prime2
		h = bits.RotateLeft64(h, 11) * prime1
	}
	h ^= h >> 33
	h *= prime2
	h ^= h >> 29
	return h
}

func (side sqlJoinSide) compositeKey(row sqlInput, cellScratch *sqlCell, scratch []byte, isSQLite bool) ([]byte, bool, error) {
	scratch = scratch[:0]
	for _, col := range side.keys {
		var c *sqlCell
		var present bool
		if row.buf != nil {
			c, present = row.buf.cellPtr(col)
		}
		if c == nil {
			c, present = row.cellPtrSlow(col, cellScratch)
		}
		if c.cacheMissing || isSQLite && ambiguousSQLitePlaceholder(c.raw) {
			return scratch, false, fmt.Errorf("unknown JOIN key at %s row %d", side.src.sheet, row.row)
		}
		if !present {
			return scratch, false, nil
		}
		part, err := reconcile.NativeJoinKeyRaw(c.typ, c.raw, c.sourceType)
		if err != nil {
			return scratch, false, err
		}
		var ok bool
		scratch, ok = part.AppendBytes(scratch)
		if !ok {
			return scratch, false, errors.New("JOIN key exceeds 1 MiB")
		}
	}
	return scratch, true, nil
}
func bindSQLJoin(left, right *sqlSheet, j sheetsql.Join) (*sqlSheet, error) {
	leftID := sheetsql.Identifier{Text: left.alias, Quoted: left.aliasQuoted}
	rightID := sheetsql.Identifier{Text: right.alias, Quoted: right.aliasQuoted}
	if leftID.Matches(right.alias) || rightID.Matches(left.alias) {
		return nil, errors.New("JOIN sources need distinct aliases")
	}
	width := left.lastCol + right.lastCol
	sides := [2]sqlJoinSide{{src: left, rowID: width + 1}, {src: right, offset: left.lastCol, rowID: width + 2}}
	locate := func(id sheetsql.Identifier) (int, int, error) {
		found := -1
		col := 0
		for i, side := range sides {
			if !side.has(id) {
				continue
			}
			if found != -1 {
				return 0, 0, fmt.Errorf("ambiguous field %q; qualify it with a table alias", id.Text)
			}
			n, err := side.src.resolve(id)
			if err != nil {
				return 0, 0, err
			}
			found = i
			col = n
		}
		if found < 0 {
			return 0, 0, fmt.Errorf("unknown field %q", id.Text)
		}
		return found, col, nil
	}
	for _, key := range j.Keys {
		a, x, err := locate(key.Left)
		if err != nil {
			return nil, err
		}
		b, y, err := locate(key.Right)
		if err != nil {
			return nil, err
		}
		if a == b {
			return nil, errors.New("each JOIN equality must reference both tables")
		}
		sides[a].keys = append(sides[a].keys, x)
		sides[b].keys = append(sides[b].keys, y)
	}
	mode := joinInner
	if j.Left {
		mode = joinLeft
	} else if j.Right {
		mode = joinRight
	}
	joint := &sqlSheet{
		wb:              left.wb,
		lastCol:         width,
		textAmounts:     left.textAmounts,
		plan:            left.plan,
		joinMeta:        &sqlJoinMeta{leftSheet: left.sheet, rightSheet: right.sheet, leftCols: left.lastCol, rightCols: right.lastCol},
		hideCoordinates: true,
		headers:         map[int]string{},
	}
	for _, side := range sides {
		for c := 1; c <= side.src.lastCol; c++ {
			label := side.src.headers[c]
			if label == "" {
				label = "C" + strconv.Itoa(c)
			}
			joint.headers[side.slot(c)] = side.src.alias + "." + label
		}
	}
	joint.bindColumn = func(id sheetsql.Identifier) (int, error) {
		side, col, err := locate(id)
		if err != nil {
			return 0, err
		}
		return sides[side].slot(col), nil
	}
	joint.joinStream = func(ctx context.Context, target *sqlSheet, cols []int, tests []sqlTest, visit func(sqlInput) error) error {
		return streamSQLJoin(ctx, target, sides, mode, width, cols, tests, visit)
	}
	joint.stream = func(ctx context.Context, cols []int, tests []sqlTest, visit func(sqlInput) error) error {
		return streamSQLJoin(ctx, joint, sides, mode, width, cols, tests, visit)
	}
	return joint, nil
}

// sqlJoinCell compacts typ, sourceType, cacheMissing, and precomputed presence
// into two tag bytes inside the string-aligned 24-byte struct, falling back to
// an overflow table only for uncommon custom type strings.
type sqlJoinCell struct {
	raw     string
	tag     uint8
	present uint8
}

const (
	joinTagMissing  uint8 = 1 << 7
	joinTagTypeMask uint8 = 0x07
	joinTagSrcShift uint8 = 3
	joinTagSrcMask  uint8 = 0x0f
	joinTagExtra    uint8 = 0x7f
)

var joinTypeStrings = [...]string{"", "n", "s", "str", "inlineStr", "b", "d", "e"}
var joinSrcStrings = [...]string{"", "null", "binary", "sql-number", "string", "date", "float", "currency", "percentage", "time", "boolean"}

func packJoinCellPtr(c *sqlCell, extras *[]sqlCell) (sqlJoinCell, bool) {
	var tCode uint8 = 0xff
	switch c.typ {
	case "":
		tCode = 0
	case "n":
		tCode = 1
	case "s":
		tCode = 2
	case "str":
		tCode = 3
	case "inlineStr":
		tCode = 4
	case "b":
		tCode = 5
	case "d":
		tCode = 6
	case "e":
		tCode = 7
	}
	var sCode uint8 = 0xff
	switch c.sourceType {
	case "":
		sCode = 0
	case "null":
		sCode = 1
	case "binary":
		sCode = 2
	case "sql-number":
		sCode = 3
	case "string":
		sCode = 4
	case "date":
		sCode = 5
	case "float":
		sCode = 6
	case "currency":
		sCode = 7
	case "percentage":
		sCode = 8
	case "time":
		sCode = 9
	case "boolean":
		sCode = 10
	}
	if tCode == 0xff || sCode == 0xff {
		idx := len(*extras)
		*extras = append(*extras, *c)
		return sqlJoinCell{raw: strconv.Itoa(idx), tag: joinTagExtra}, true
	}
	tag := tCode | (sCode << joinTagSrcShift)
	if c.cacheMissing {
		tag |= joinTagMissing
	}
	var present uint8
	if !c.cacheMissing && c.sourceType != "null" && (c.raw != "" || (c.typ != "" && c.typ != "n")) {
		present = 1
	}
	return sqlJoinCell{raw: c.raw, tag: tag, present: present}, false
}

func unpackJoinCell(jc sqlJoinCell, extras []sqlCell) sqlCell {
	if jc.tag == joinTagExtra {
		return unpackJoinCellExtra(jc, extras)
	}
	return sqlCell{
		raw:          jc.raw,
		typ:          joinTypeStrings[jc.tag&joinTagTypeMask],
		sourceType:   joinSrcStrings[(jc.tag>>joinTagSrcShift)&joinTagSrcMask],
		cacheMissing: jc.tag&joinTagMissing != 0,
	}
}

func unpackJoinCellExtra(jc sqlJoinCell, extras []sqlCell) sqlCell {
	idx, _ := strconv.Atoi(jc.raw)
	return extras[idx]
}

type sqlJoinBucket struct {
	first int32
	last  int32
}

type sqlJoinFixedKey struct {
	lo, hi uint64
	scale  uint8
}

func sqlTestsNullRejecting(tests []sqlTest) bool {
	for _, t := range tests {
		if t.opCode != sqlOpIsNull {
			return true
		}
	}
	return false
}

// estimateSQLScanRows estimates post-row-bound, post-predicate cardinality for
// an indexed worksheet to guide adaptive hash-join build-side selection.
func estimateSQLScanRows(src *sqlSheet, pushed []sqlTest) (int, bool) {
	if src.idx == nil {
		return 0, false
	}
	first, last, _ := sqlRowBounds(src.header, src.lastRow, pushed)
	if first > last {
		return 0, true
	}
	start := src.idx.FindRowOffset(first)
	end := src.idx.RowCount()
	if last < src.lastRow {
		end = src.idx.FindRowOffset(last + 1)
	}
	est := max(0, end-start)
	if len(src.overlayRows) > 0 {
		oStart := sort.SearchInts(src.overlayRows, first)
		oEnd := sort.SearchInts(src.overlayRows, last+1)
		est += max(0, oEnd-oStart)
	}
	if est == 0 {
		return 0, true
	}
	for _, t := range pushed {
		if t.col == 0 && isRowBoundOp(t) {
			continue
		}
		switch t.opCode {
		case sqlOpEq:
			est = max(1, est/8)
		case sqlOpIn:
			factor := min(max(1, len(t.list)), 4)
			est = max(1, (est*factor)/8)
		default:
			est = max(1, est/2)
		}
	}
	return est, true
}

func splitSQLScanAndFilterTests(tests []sqlTest) (scanTests, filterTests []sqlTest) {
	for _, t := range tests {
		if t.col == 0 && isRowBoundOp(t) {
			scanTests = append(scanTests, t)
		} else {
			filterTests = append(filterTests, t)
		}
	}
	return scanTests, filterTests
}

func streamSQLJoin(ctx context.Context, joint *sqlSheet, sides [2]sqlJoinSide, mode sqlJoinMode, width int, columns []int, tests []sqlTest, visit func(sqlInput) error) error {
	plan := joint.plan

	// Classify WHERE predicates by side for sound relational predicate pushdown.
	var sideLocal [2][]sqlTest
	var sideOrig [2][]sqlTest
	var residual []sqlTest
	for _, t := range tests {
		switch {
		case t.col == sides[0].rowID:
			lt := t
			lt.col = 0
			sideLocal[0] = append(sideLocal[0], lt)
			sideOrig[0] = append(sideOrig[0], t)
		case t.col > 0 && t.col <= sides[0].src.lastCol:
			sideLocal[0] = append(sideLocal[0], t)
			sideOrig[0] = append(sideOrig[0], t)
		case t.col == sides[1].rowID:
			rt := t
			rt.col = 0
			sideLocal[1] = append(sideLocal[1], rt)
			sideOrig[1] = append(sideOrig[1], t)
		case t.col > sides[1].offset && t.col <= sides[1].offset+sides[1].src.lastCol:
			rt := t
			rt.col = t.col - sides[1].offset
			sideLocal[1] = append(sideLocal[1], rt)
			sideOrig[1] = append(sideOrig[1], t)
		default:
			residual = append(residual, t)
		}
	}

	effectiveMode := mode
	var pushed [2][]sqlTest
	switch mode {
	case joinInner:
		pushed[0] = sideLocal[0]
		pushed[1] = sideLocal[1]
	case joinLeft:
		pushed[0] = sideLocal[0]
		if sqlTestsNullRejecting(sideLocal[1]) {
			// A strictly NULL-rejecting WHERE predicate on the nullable right
			// side eliminates all unmatched left rows, simplifying execution to
			// an inner join and enabling full right-side pushdown.
			effectiveMode = joinInner
			pushed[1] = sideLocal[1]
		} else {
			residual = append(residual, sideOrig[1]...)
		}
	case joinRight:
		pushed[1] = sideLocal[1]
		if sqlTestsNullRejecting(sideLocal[0]) {
			// Symmetrically, a strictly NULL-rejecting WHERE predicate on the
			// nullable left side simplifies execution to an inner join.
			effectiveMode = joinInner
			pushed[0] = sideLocal[0]
		} else {
			residual = append(residual, sideOrig[0]...)
		}
	}

	if plan != nil {
		op := "hash-join"
		switch effectiveMode {
		case joinLeft:
			op = "hash-left-join"
		case joinRight:
			op = "hash-right-join"
		}
		if !slices.Contains(plan.Operators, op) {
			plan.Operators = append(plan.Operators, op)
		}
		if len(pushed[0]) > 0 || len(pushed[1]) > 0 {
			if !slices.Contains(plan.Operators, "predicate-pushdown") {
				plan.Operators = append(plan.Operators, "predicate-pushdown")
			}
		}
	}

	// Only materialize columns needed after the join (output + residual WHERE).
	// Columns used solely by pushed predicates are scanned by that side only
	// and never stored in cellPool or copied into the joined row buffer.
	neededCols := columns
	if len(residual) > 0 {
		neededCols = make([]int, len(columns), len(columns)+len(residual))
		copy(neededCols, columns)
		for _, t := range residual {
			neededCols = append(neededCols, t.col)
		}
	}

	var selected [2][]int
	var sideSlots [2][]int
	for i, side := range sides {
		src := *side.src
		src.plan = plan
		sides[i].src = &src
		for _, v := range neededCols {
			local := -1
			if v == side.rowID {
				local = 0
			} else if v > side.offset && v <= side.offset+src.lastCol {
				local = v - side.offset
			}
			if local >= 0 && !slices.Contains(selected[i], local) {
				selected[i] = append(selected[i], local)
			}
		}
		sideSlots[i] = make([]int, len(selected[i]))
		for j, col := range selected[i] {
			sideSlots[i][j] = side.slot(col)
		}
		srcCols := make([]int, 0, len(selected[i])+len(side.keys)+len(pushed[i]))
		srcCols = append(srcCols, selected[i]...)
		srcCols = append(srcCols, side.keys...)
		for _, pt := range pushed[i] {
			if pt.col > 0 {
				srcCols = append(srcCols, pt.col)
			}
		}
		src.columns = srcCols
		src.scanColumns()
	}

	// Cost-based adaptive build-side selection for order-insensitive inner joins:
	// build the hash table on the smaller estimated side and probe with the larger.
	swapBuild := false
	if effectiveMode == joinInner && joint.orderInsensitive {
		leftEst, leftOK := estimateSQLScanRows(sides[0].src, pushed[0])
		rightEst, rightOK := estimateSQLScanRows(sides[1].src, pushed[1])
		if leftOK && rightOK && leftEst < rightEst {
			swapBuild = true
		}
	}

	buildIdx, probeIdx := 1, 0
	if swapBuild {
		buildIdx, probeIdx = 0, 1
	}
	buildSide, probeSide := sides[buildIdx], sides[probeIdx]
	buildSelected, probeSelected := selected[buildIdx], selected[probeIdx]
	buildSlots, probeSlots := sideSlots[buildIdx], sideSlots[probeIdx]
	buildPushed, probePushed := pushed[buildIdx], pushed[probeIdx]
	w := len(buildSelected)

	isComposite := len(buildSide.keys) > 1
	var indexInt map[uint64]sqlJoinBucket
	var indexFixed map[sqlJoinFixedKey]sqlJoinBucket
	var indexText map[string]sqlJoinBucket
	var indexOther map[reconcile.JoinKeyPart]sqlJoinBucket
	var indexCompHash map[uint64]int32
	var compEntries []sqlCompositeEntry
	var compArena []byte

	maxInitCap := min(65536, max(64, int(formats.QuerySortMemoryBytes/int64(64+w*24))))
	initCap := 64
	if est, ok := estimateSQLScanRows(buildSide.src, buildPushed); ok {
		if est > initCap {
			initCap = min(est, maxInitCap)
		} else if est > 0 {
			initCap = est
		}
	} else if buildSide.src.lastRow > buildSide.src.header {
		est := buildSide.src.lastRow - buildSide.src.header
		if est > initCap {
			initCap = min(est, maxInitCap)
		}
	}
	if isComposite {
		indexCompHash = make(map[uint64]int32, initCap)
		compEntries = make([]sqlCompositeEntry, 0, initCap)
		compArena = make([]byte, 0, initCap*32)
	}

	var cellPool []sqlJoinCell
	if w > 0 {
		cellPool = make([]sqlJoinCell, 0, initCap*w)
	}
	next := make([]int32, 0, initCap)
	buildRows := make([]int32, 0, initCap)
	var extraCells []sqlCell
	var deferredErr map[int32]error
	var scratch []byte
	used := int64(0)
	buildCount := 0
	buildSQLite := buildSide.src.wb.Format == "sqlite"
	probeSQLite := probeSide.src.wb.Format == "sqlite"

	// On non-preserved inner-join sides, keep only pure _row index bounds in
	// scan() so pushed WHERE filters never raise false formula/SQLite errors on
	// rows that never match an ON key.
	buildScanTests, buildFilterTests := buildPushed, []sqlTest(nil)
	probeScanTests, probeFilterTests := probePushed, []sqlTest(nil)
	if effectiveMode == joinInner {
		buildScanTests, buildFilterTests = splitSQLScanAndFilterTests(buildPushed)
		probeScanTests, probeFilterTests = splitSQLScanAndFilterTests(probePushed)
	}

	var cellScratch sqlCell
	err := buildSide.src.scan(ctx, buildScanTests, 0, func(r sqlInput) error {
		var deferredFilterErr error
		if len(buildFilterTests) > 0 {
			okFilter, fErr := buildSide.src.evalSQLTests(r, buildFilterTests)
			if fErr != nil {
				deferredFilterErr = fErr
			} else if !okFilter {
				return nil
			}
		}
		var single reconcile.JoinKeyPart
		var ok bool
		var err error
		if isComposite {
			scratch, ok, err = buildSide.compositeKey(r, &cellScratch, scratch, buildSQLite)
		} else {
			single, ok, err = buildSide.singleKey(r, &cellScratch, buildSQLite)
		}
		if err != nil {
			return err
		}
		if !ok && effectiveMode != joinRight {
			return nil
		}
		rowIdx := int32(buildCount)
		buildCount++
		next = append(next, -1)
		buildRows = append(buildRows, int32(r.row))
		used += 16 + int64(w)*24
		if deferredFilterErr != nil {
			if deferredErr == nil {
				deferredErr = make(map[int32]error)
			}
			deferredErr[rowIdx] = deferredFilterErr
			used += 64
			for j := 0; j < w; j++ {
				cellPool = append(cellPool, sqlJoinCell{})
			}
		} else if w > 0 {
			for _, col := range buildSelected {
				var c *sqlCell
				var present bool
				if r.buf != nil {
					c, present = r.buf.cellPtr(col)
				}
				if c == nil {
					c, present = r.cellPtrSlow(col, &cellScratch)
				}
				if present || c.cacheMissing {
					packed, overflowed := packJoinCellPtr(c, &extraCells)
					cellPool = append(cellPool, packed)
					used += int64(len(c.raw) + len(c.sourceType))
					if overflowed {
						used += 56
					}
				} else {
					cellPool = append(cellPool, sqlJoinCell{})
				}
			}
		}
		if ok {
			if isComposite {
				h := hashJoinBytes(scratch)
				eIdx, seen := indexCompHash[h]
				matchedEntry := int32(-1)
				if seen {
					for cur := eIdx; cur >= 0; cur = compEntries[cur].hashNext {
						e := &compEntries[cur]
						if e.length == len(scratch) && bytes.Equal(compArena[e.off:e.off+e.length], scratch) {
							matchedEntry = cur
							break
						}
					}
				}
				if matchedEntry >= 0 {
					e := &compEntries[matchedEntry]
					next[e.bucket.last] = rowIdx
					e.bucket.last = rowIdx
				} else {
					off := len(compArena)
					compArena = append(compArena, scratch...)
					newIdx := int32(len(compEntries))
					prev := int32(-1)
					if seen {
						prev = eIdx
					}
					compEntries = append(compEntries, sqlCompositeEntry{
						off:      off,
						length:   len(scratch),
						hashNext: prev,
						bucket:   sqlJoinBucket{first: rowIdx, last: rowIdx},
					})
					indexCompHash[h] = newIdx
					used += int64(len(scratch)) + 64
				}
			} else if lo, hi, scale, isFixed := single.Fixed128(); isFixed {
				if pk, packed := packSQLFixedKey(lo, hi, scale); packed {
					if indexInt == nil {
						indexInt = make(map[uint64]sqlJoinBucket, initCap)
					}
					if bucket, seen := indexInt[pk]; seen {
						next[bucket.last] = rowIdx
						bucket.last = rowIdx
						indexInt[pk] = bucket
					} else {
						used += 48
						indexInt[pk] = sqlJoinBucket{first: rowIdx, last: rowIdx}
					}
				} else {
					fk := sqlJoinFixedKey{lo: lo, hi: hi, scale: scale}
					if indexFixed == nil {
						indexFixed = make(map[sqlJoinFixedKey]sqlJoinBucket, initCap)
					}
					if bucket, seen := indexFixed[fk]; seen {
						next[bucket.last] = rowIdx
						bucket.last = rowIdx
						indexFixed[fk] = bucket
					} else {
						used += 64
						indexFixed[fk] = sqlJoinBucket{first: rowIdx, last: rowIdx}
					}
				}
			} else if single.Kind == "text" {
				if indexText == nil {
					indexText = make(map[string]sqlJoinBucket, initCap)
				}
				if bucket, seen := indexText[single.Text]; seen {
					next[bucket.last] = rowIdx
					bucket.last = rowIdx
					indexText[single.Text] = bucket
				} else {
					used += int64(len(single.Text)) + 64
					indexText[single.Text] = sqlJoinBucket{first: rowIdx, last: rowIdx}
				}
			} else {
				if indexOther == nil {
					indexOther = make(map[reconcile.JoinKeyPart]sqlJoinBucket)
				}
				if bucket, seen := indexOther[single]; seen {
					next[bucket.last] = rowIdx
					bucket.last = rowIdx
					indexOther[single] = bucket
				} else {
					used += int64(len(single.Kind)+len(single.Text)) + 96
					indexOther[single] = sqlJoinBucket{first: rowIdx, last: rowIdx}
				}
			}
		}
		if used > formats.QuerySortMemoryBytes {
			if swapBuild {
				return errors.New("JOIN build side exceeds its memory budget; narrow the joined table with WHERE or a smaller key set")
			}
			return errors.New("JOIN build side exceeds its memory budget; place the smaller table on the right or narrow with WHERE")
		}
		return nil
	})
	if err != nil {
		return err
	}
	if plan != nil {
		plan.BuildRows += buildCount
	}
	if buildCount == 0 && effectiveMode == joinInner {
		return nil
	}

	emitJoined := visit
	if len(residual) > 0 {
		emitJoined = func(row sqlInput) error {
			return joint.checkInput(row, residual, visit)
		}
	}

	var matched []bool
	if effectiveMode == joinRight {
		matched = make([]bool, buildCount)
	}
	seq := 0
	rowBuf := newSQLRowBuf(width + 2)
	denseFast := width+2 < sqlDenseColLimit
	err = probeSide.src.scan(ctx, probeScanTests, 0, func(r sqlInput) error {
		var bucket sqlJoinBucket
		var found bool
		if isComposite {
			var valid bool
			var keyErr error
			scratch, valid, keyErr = probeSide.compositeKey(r, &cellScratch, scratch, probeSQLite)
			if keyErr != nil {
				return keyErr
			}
			if valid && buildCount > 0 {
				if eIdx, ok := indexCompHash[hashJoinBytes(scratch)]; ok {
					for cur := eIdx; cur >= 0; cur = compEntries[cur].hashNext {
						e := &compEntries[cur]
						if e.length == len(scratch) && bytes.Equal(compArena[e.off:e.off+e.length], scratch) {
							bucket = e.bucket
							found = true
							break
						}
					}
				}
			}
		} else {
			single, valid, keyErr := probeSide.singleKey(r, &cellScratch, probeSQLite)
			if keyErr != nil {
				return keyErr
			}
			if valid && buildCount > 0 {
				if lo, hi, scale, isFixed := single.Fixed128(); isFixed {
					if pk, packed := packSQLFixedKey(lo, hi, scale); packed {
						if indexInt != nil {
							bucket, found = indexInt[pk]
						}
					} else if indexFixed != nil {
						bucket, found = indexFixed[sqlJoinFixedKey{lo: lo, hi: hi, scale: scale}]
					}
				} else if single.Kind == "text" {
					if indexText != nil {
						bucket, found = indexText[single.Text]
					}
				} else if indexOther != nil {
					bucket, found = indexOther[single]
				}
			}
		}
		if !found && effectiveMode != joinLeft {
			return nil
		}
		if found && len(probeFilterTests) > 0 {
			okFilter, fErr := probeSide.src.evalSQLTests(r, probeFilterTests)
			if fErr != nil {
				return fErr
			}
			if !okFilter {
				if deferredErr != nil {
					for idx := bucket.first; idx >= 0; idx = next[idx] {
						if dErr := deferredErr[idx]; dErr != nil {
							return dErr
						}
					}
				}
				return nil
			}
		}
		rowBuf.reset()
		curGen := rowBuf.curGen
		if denseFast {
			dense := rowBuf.dense
			gen := rowBuf.gen
			for i, col := range probeSelected {
				var c *sqlCell
				var ok bool
				if r.buf != nil {
					c, ok = r.buf.cellPtr(col)
				}
				if c == nil {
					c, ok = r.cellPtrSlow(col, &cellScratch)
				}
				if ok || c.cacheMissing {
					slot := probeSlots[i]
					dense[slot] = *c
					g := curGen
					if ok {
						g |= 1
					}
					gen[slot] = g
				}
			}
		} else {
			for i, col := range probeSelected {
				var c *sqlCell
				var ok bool
				if r.buf != nil {
					c, ok = r.buf.cellPtr(col)
				}
				if c == nil {
					c, ok = r.cellPtrSlow(col, &cellScratch)
				}
				if ok || c.cacheMissing {
					rowBuf.set(probeSlots[i], *c)
				}
			}
		}
		if !found {
			seq++
			if seq > formats.RelationOutputRows {
				return errors.New("JOIN output exceeds the supported row limit")
			}
			return emitJoined(sqlInput{buf: rowBuf, row: seq, leftRow: r.row})
		}
		for idx := bucket.first; idx >= 0; idx = next[idx] {
			if deferredErr != nil {
				if dErr := deferredErr[idx]; dErr != nil {
					return dErr
				}
			}
			if seq&255 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			if matched != nil {
				matched[idx] = true
			}
			if w > 0 {
				base := int(idx) * w
				if denseFast {
					dense := rowBuf.dense
					gen := rowBuf.gen
					for j := 0; j < w; j++ {
						jc := &cellPool[base+j]
						slot := buildSlots[j]
						if jc.tag == joinTagExtra {
							rowBuf.set(slot, unpackJoinCellExtra(*jc, extraCells))
						} else {
							dst := &dense[slot]
							dst.raw = jc.raw
							dst.typ = joinTypeStrings[jc.tag&joinTagTypeMask]
							dst.sourceType = joinSrcStrings[(jc.tag>>joinTagSrcShift)&joinTagSrcMask]
							dst.cacheMissing = jc.tag&joinTagMissing != 0
							gen[slot] = curGen | uint32(jc.present)
						}
					}
				} else {
					for j := 0; j < w; j++ {
						jc := &cellPool[base+j]
						if jc.tag == joinTagExtra {
							rowBuf.set(buildSlots[j], unpackJoinCellExtra(*jc, extraCells))
						} else {
							rowBuf.set(buildSlots[j], sqlCell{
								raw:          jc.raw,
								typ:          joinTypeStrings[jc.tag&joinTagTypeMask],
								sourceType:   joinSrcStrings[(jc.tag>>joinTagSrcShift)&joinTagSrcMask],
								cacheMissing: jc.tag&joinTagMissing != 0,
							})
						}
					}
				}
			}
			seq++
			if seq > formats.RelationOutputRows {
				return errors.New("JOIN output exceeds the supported row limit")
			}
			lRow, rRow := r.row, int(buildRows[idx])
			if swapBuild {
				lRow, rRow = rRow, lRow
			}
			if err := emitJoined(sqlInput{buf: rowBuf, row: seq, leftRow: lRow, rightRow: rRow}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if effectiveMode == joinRight {
		for idx := 0; idx < buildCount; idx++ {
			if matched[idx] {
				continue
			}
			if seq&255 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			rowBuf.reset()
			if w > 0 {
				base := idx * w
				for j := 0; j < w; j++ {
					rowBuf.set(buildSlots[j], unpackJoinCell(cellPool[base+j], extraCells))
				}
			}
			seq++
			if seq > formats.RelationOutputRows {
				return errors.New("JOIN output exceeds the supported row limit")
			}
			if err := emitJoined(sqlInput{buf: rowBuf, row: seq, rightRow: int(buildRows[idx])}); err != nil {
				return err
			}
		}
	}
	return nil
}
