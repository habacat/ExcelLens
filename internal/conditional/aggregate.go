package conditional

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"slices"
	"strings"

	"excellens/internal/formats"
)

type aggregateCell struct {
	row           int
	value         EvalValue
	notice        string
	raw           string
	groupNum      Decimal
	groupNumState uint8 // 0=unchecked, 1=not numeric text, 2=numeric text
	sumFloat      float64
	sumFault      string
	sumFloatReady bool
	hasSumFloat   bool
	sumUnknown    bool
	number        Value
	numberReady   bool
}

type groupSumCell struct {
	row     int
	sum     float64
	fault   string
	hasNum  bool
	unknown bool
}

func (c *aggregateCell) sumValue() Value {
	if c.numberReady {
		return c.number
	}
	c.numberReady = true
	c.number = Value{}
	switch {
	case c.notice != "":
		c.number = Value{Unknown: true, Fault: c.notice}
	case c.value.Kind == "error":
		c.number.Fault = c.value.Text
	case c.value.Kind == "number":
		var ok bool
		c.number.Number, ok = ValueToRat(c.value)
		if !ok {
			c.number.Fault = "#NUM!"
		}
	}
	return c.number
}

func (c *aggregateCell) sumFloatValue() (float64, bool, string, bool) {
	if c.sumFloatReady {
		return c.sumFloat, c.hasSumFloat, c.sumFault, c.sumUnknown
	}
	c.sumFloatReady = true
	c.sumFloat = 0
	c.hasSumFloat = false
	c.sumFault = ""
	c.sumUnknown = false
	switch {
	case c.notice != "":
		c.sumUnknown = true
		c.sumFault = c.notice
	case c.value.Kind == "error":
		c.sumFault = c.value.Text
	case c.value.Kind == "number":
		if c.raw != "" {
			f, st := parseExcelFloat64Status(c.raw)
			if st == excelNumOK {
				c.sumFloat = f
				c.hasSumFloat = true
			} else {
				c.sumFault = "#NUM!"
			}
		} else if f, ok := decimalToFloat64(c.value.Number); ok {
			if math.IsInf(f, 0) || math.IsNaN(f) {
				c.sumFault = "#NUM!"
			} else {
				c.sumFloat = f
				c.hasSumFloat = true
			}
		} else {
			c.sumFault = "#NUM!"
		}
	}
	return c.sumFloat, c.hasSumFloat, c.sumFault, c.sumUnknown
}

func (c *aggregateCell) appendGroupKeyPart(dst []byte) []byte {
	v := c.value
	if v.Kind == "text" {
		if v.Text == "" {
			return append(dst, 1, 'z')
		}
		if c.groupNumState == 0 {
			if maybeNumericText(v.Text) {
				if d, ok := parseDecimalFast(strings.TrimSpace(v.Text)); ok {
					c.groupNum = d
					c.groupNumState = 2
				} else {
					c.groupNumState = 1
				}
			} else {
				c.groupNumState = 1
			}
		}
		if c.groupNumState == 2 {
			return appendTypedKeyPart(dst, NumberValue(c.groupNum))
		}
	}
	return appendTypedKeyPart(dst, v)
}

type aggregateField struct {
	slot   int
	filter Criterion
}
type aggregatePlan struct {
	id                int
	from, to, sumSlot int
	kind              string
	fields            []aggregateField
}

// RowAggregator binds a worksheet's plans to compact column slots once. Feed
// strictly increasing physical rows with Next and Set, or pre-encoded chunks
// with ConsumeChunk, then call Finish.
type RowAggregator struct {
	writer            *Writer
	engine            *Engine
	ctx               context.Context
	source            []StatPlan
	date1904          bool
	columns           []int
	colToSlot         []int16
	sumOnlyGroup      []bool
	slotHasFilter     []bool
	slotIsSum         []bool
	canChunkEncode    bool
	rowPending        bool
	cells             []aggregateCell
	sumCells          []groupSumCell
	blank             aggregateCell
	plans             []aggregatePlan
	lower, upper, row int
	key               []byte
}

func NewRowAggregator(ctx context.Context, w *Writer, source []StatPlan, date1904 bool) *RowAggregator {
	a := &RowAggregator{
		writer:   w,
		engine:   NewEngine(ctx, date1904),
		ctx:      ctx,
		source:   source,
		date1904: date1904,
		lower:    formats.ExcelRows,
		upper:    1,
		blank:    aggregateCell{value: BlankValue(), sumFloatReady: true},
	}
	for _, p := range source {
		a.columns = append(a.columns, p.Cols...)
		if p.SumCol != 0 {
			a.columns = append(a.columns, p.SumCol)
		}
		a.lower = min(a.lower, p.From)
		a.upper = max(a.upper, p.To)
	}
	slices.Sort(a.columns)
	a.columns = slices.Compact(a.columns)
	a.cells = make([]aggregateCell, len(a.columns))
	a.sumCells = make([]groupSumCell, len(a.columns))
	a.sumOnlyGroup = make([]bool, len(a.columns))
	a.slotHasFilter = make([]bool, len(a.columns))
	a.slotIsSum = make([]bool, len(a.columns))
	if len(a.columns) > 0 {
		tableLen := min(a.columns[len(a.columns)-1]+1, 256)
		a.colToSlot = make([]int16, tableLen)
		for i := range a.colToSlot {
			a.colToSlot[i] = -1
		}
		for slot, col := range a.columns {
			if col >= 0 && col < tableLen {
				a.colToSlot[col] = int16(slot)
			}
		}
	}

	// Coalesce count-only "group" plans (SumCol == 0, e.g. COUNTIF/COUNTIFS) onto
	// a compatible "group" plan with a SumCol (e.g. SUMIF/SUMIFS) sharing identical
	// (From, To, Cols, Literals). Sum-column faults stay isolated on lookup.
	aliasTarget := make([]int, len(source))
	for i := range aliasTarget {
		aliasTarget[i] = -1
	}
	if w != nil {
		for i, p := range source {
			if p.Kind != "group" || p.SumCol != 0 {
				continue
			}
			for j, other := range source {
				if j == i || other.Kind != "group" || other.SumCol == 0 {
					continue
				}
				if p.From == other.From && p.To == other.To &&
					slices.Equal(p.Cols, other.Cols) &&
					slices.Equal(p.Literals, other.Literals) {
					aliasTarget[i] = j
					break
				}
			}
		}
	}

	usedAsCriteriaOrPrefix := make([]bool, len(a.columns))
	usedAsGroupSum := make([]bool, len(a.columns))
	allGroupOrMatch := true
	for id, p := range source {
		if target := aliasTarget[id]; target >= 0 {
			w.setCountOnlyAlias(id, target)
			continue
		}
		if p.Kind != "group" && p.Kind != "match" {
			allGroupOrMatch = false
		}
		bound := aggregatePlan{id: id, from: p.From, to: p.To, kind: p.Kind, sumSlot: -1}
		if p.SumCol != 0 {
			bound.sumSlot = a.slotOf(p.SumCol)
			a.slotIsSum[bound.sumSlot] = true
			if p.Kind == "prefix" {
				usedAsCriteriaOrPrefix[bound.sumSlot] = true
			} else {
				usedAsGroupSum[bound.sumSlot] = true
			}
		}
		for j, col := range p.Cols {
			slot := a.slotOf(col)
			usedAsCriteriaOrPrefix[slot] = true
			field := aggregateField{slot: slot}
			if j < len(p.Literals) && p.Literals[j] != "" {
				field.filter = a.engine.CompileCriterion(p.Constants[j])
				a.slotHasFilter[slot] = true
			}
			bound.fields = append(bound.fields, field)
		}
		a.plans = append(a.plans, bound)
	}
	for slot := range a.columns {
		a.sumOnlyGroup[slot] = usedAsGroupSum[slot] && !usedAsCriteriaOrPrefix[slot]
	}
	a.canChunkEncode = allGroupOrMatch && len(a.plans) > 0
	return a
}

func (a *RowAggregator) slotOf(col int) int {
	if uint(col) < uint(len(a.colToSlot)) {
		return int(a.colToSlot[col])
	}
	if len(a.columns) <= 16 {
		for i, c := range a.columns {
			if c == col {
				return i
			}
			if c > col {
				return -1
			}
		}
		return -1
	}
	if i, ok := slices.BinarySearch(a.columns, col); ok {
		return i
	}
	return -1
}

func (a *RowAggregator) Columns() []int              { return a.columns }
func (a *RowAggregator) Bounds() (int, int)          { return a.lower, a.upper }
func (a *RowAggregator) SupportsChunkEncoding() bool { return a.canChunkEncode }
func (a *RowAggregator) ActivePlanCount() int        { return len(a.plans) }

func (a *RowAggregator) Next(row int) error {
	if row <= a.row || row < a.lower || row > a.upper {
		return errors.New("条件统计源行顺序或范围无效")
	}
	if a.rowPending {
		if err := a.accumulate(a.row, a.row, false); err != nil {
			return err
		}
		a.rowPending = false
	}
	if err := a.writer.nextRow(); err != nil {
		return err
	}
	a.engine.ResetBudget()
	first := max(a.lower, a.row+1)
	if first < row {
		if err := a.accumulate(first, row-1, true); err != nil {
			return err
		}
	}
	a.row = row
	a.rowPending = true
	return nil
}

func (a *RowAggregator) setSumOnlyGroup(slot int, cell CellOperand) {
	sc := &a.sumCells[slot]
	sc.row = a.row
	sc.sum = 0
	sc.hasNum = false
	sc.fault = ""
	sc.unknown = false
	if cell.CacheMissing {
		sc.unknown = true
		sc.fault = "所引用公式没有保存计算结果"
		return
	}
	if len(cell.Raw) > formats.ConditionalOperandBytes || len(cell.Raw) > a.engine.TextBytes {
		sc.unknown = true
		sc.fault = "条件操作数超过本次文本容量"
		return
	}
	a.engine.TextBytes -= len(cell.Raw)
	switch cell.Type {
	case "e":
		sc.fault = cell.Raw
	case "s", "str", "inlineStr", "text", "string":
	case "b":
		switch strings.ToUpper(cell.Raw) {
		case "TRUE", "1", "FALSE", "0":
		default:
			sc.unknown = true
			sc.fault = "布尔源值无效"
		}
	case "", "n":
		if cell.Raw == "" {
			return
		}
		f, st := parseExcelFloat64Status(cell.Raw)
		switch st {
		case excelNumOK:
			sc.sum = f
			sc.hasNum = true
		case excelNumOverflow:
			sc.fault = "#NUM!"
		default:
			sc.unknown = true
			sc.fault = "数值源值无效，未按文本或零替代"
		}
	default:
		sc.unknown = true
		sc.fault = "条件规则遇到尚未支持的源类型"
	}
}

func (a *RowAggregator) Set(col int, cell CellOperand) {
	slot := a.slotOf(col)
	if slot < 0 {
		return
	}
	if a.sumOnlyGroup[slot] {
		a.setSumOnlyGroup(slot, cell)
		return
	}
	value, notice := a.engine.CellValue(cell)
	c := &a.cells[slot]
	c.row = a.row
	c.value = value
	c.notice = notice
	c.raw = cell.Raw
	c.groupNumState = 0
	c.sumFloatReady = false
	c.numberReady = false
}

func (a *RowAggregator) Finish() error {
	if a.rowPending {
		if err := a.accumulate(a.row, a.row, false); err != nil {
			return err
		}
		a.rowPending = false
	}
	first := max(a.lower, a.row+1)
	if first <= a.upper {
		return a.accumulate(first, a.upper, true)
	}
	return nil
}

func (a *RowAggregator) cell(slot int, gap bool) *aggregateCell {
	if gap {
		return &a.blank
	}
	c := &a.cells[slot]
	if c.row != a.row {
		return &a.blank
	}
	return c
}

func appendKeyPart(key []byte, s string) []byte {
	if len(s) < 128 {
		key = append(key, byte(len(s)))
	} else {
		key = binary.AppendUvarint(key, uint64(len(s)))
	}
	return append(key, s...)
}

func (a *RowAggregator) accumulate(from, to int, gap bool) error {
	for idx := range a.plans {
		p := &a.plans[idx]
		id := p.id
		first, last := max(p.from, from), min(p.to, to)
		if first > last {
			continue
		}
		if p.kind == "match" {
			cell := a.cell(p.fields[0].slot, gap)
			if cell.notice != "" {
				if err := a.writer.recordIssue(id, first, Value{Unknown: true, Fault: cell.notice}); err != nil {
					return err
				}
			} else if cell.value.Kind != "blank" {
				a.key = appendTypedKeyPart(a.key[:0], cell.value)
				if err := a.writer.putFirstMatch(id, a.key, first); err != nil {
					return err
				}
			}
			continue
		}
		a.key = a.key[:0]
		matches := true
		for _, field := range p.fields {
			cell := a.cell(field.slot, gap)
			notice := cell.notice
			if notice == "" {
				if field.filter != nil {
					matches, notice = field.filter(cell.value)
				} else {
					a.key = cell.appendGroupKeyPart(a.key)
				}
			}
			if notice != "" {
				if err := a.writer.recordIssue(id, first, Value{Unknown: true, Fault: notice}); err != nil {
					return err
				}
				matches = false
			}
			if !matches {
				break
			}
		}
		if !matches {
			continue
		}
		if p.kind == "prefix" {
			var sum Value
			if p.sumSlot >= 0 {
				sum = a.cell(p.sumSlot, gap).sumValue()
			}
			if err := a.writer.addPrefix(id, first, sum); err != nil {
				return err
			}
			continue
		}
		if len(a.key) == 0 {
			a.key = append(a.key, 0)
		}
		var (
			term    float64
			hasNum  bool
			fault   string
			unknown bool
		)
		if p.sumSlot >= 0 {
			if a.sumOnlyGroup[p.sumSlot] {
				if !gap {
					if sc := &a.sumCells[p.sumSlot]; sc.row == a.row {
						term, hasNum, fault, unknown = sc.sum, sc.hasNum, sc.fault, sc.unknown
					}
				}
			} else {
				term, hasNum, fault, unknown = a.cell(p.sumSlot, gap).sumFloatValue()
			}
		}
		if err := a.writer.addGroupFloat(id, a.key, first, last-first+1, term, hasNum, fault, unknown); err != nil {
			return err
		}
	}
	return nil
}

type encodedOpKind uint8

const (
	encodedOpGroup encodedOpKind = iota + 1
	encodedOpMatch
	encodedOpIssue
)

type encodedPlanOp struct {
	planID   int
	row      int
	keyStart int
	keyEnd   int
	sum      float64
	fault    string
	kind     encodedOpKind
	hasNum   bool
	unknown  bool
}

// EncodedChunk holds pre-encoded group/match keys and parsed float64 sum terms
// produced by a worker-local RowChunkEncoder so the single consumer only runs
// deterministic left-to-right ordered accumulation.
type EncodedChunk struct {
	rows      []int
	rowOpEnds []int
	ops       []encodedPlanOp
	keyBuf    []byte
}

func NewEncodedChunk(rowCap, plansPerRow int) *EncodedChunk {
	opCap := max(1, rowCap*max(1, plansPerRow))
	return &EncodedChunk{
		rows:      make([]int, 0, rowCap),
		rowOpEnds: make([]int, 0, rowCap),
		ops:       make([]encodedPlanOp, 0, opCap),
		keyBuf:    make([]byte, 0, opCap*16),
	}
}

func (c *EncodedChunk) Reset() {
	c.rows = c.rows[:0]
	c.rowOpEnds = c.rowOpEnds[:0]
	clear(c.ops)
	c.ops = c.ops[:0]
	c.keyBuf = c.keyBuf[:0]
}

func (c *EncodedChunk) RowCount() int { return len(c.rows) }

const (
	rawSlotNone uint8 = iota
	rawSlotText
	rawSlotSimpleInt
	rawSlotBlank
)

// RowChunkEncoder is an independent per-worker encoder mirroring RowAggregator's
// plan bindings. It performs zero-alloc key encoding and parseExcelFloat64Status
// in parallel workers without sharing mutable state with RowAggregator.
type RowChunkEncoder struct {
	engine        *Engine
	columns       []int
	colToSlot     []int16
	sumOnlyGroup  []bool
	slotHasFilter []bool
	slotIsSum     []bool
	cells         []aggregateCell
	sumCells      []groupSumCell
	cellGen       []uint64
	sumGen        []uint64
	rawKind       []uint8
	rawBytes      [][]byte
	blank         aggregateCell
	plans         []aggregatePlan
	row           int
	gen           uint64
}

func (a *RowAggregator) NewChunkEncoder() *RowChunkEncoder {
	enc := &RowChunkEncoder{
		engine:        NewEngine(a.ctx, a.date1904),
		columns:       a.columns,
		colToSlot:     a.colToSlot,
		sumOnlyGroup:  a.sumOnlyGroup,
		slotHasFilter: a.slotHasFilter,
		slotIsSum:     a.slotIsSum,
		cells:         make([]aggregateCell, len(a.columns)),
		sumCells:      make([]groupSumCell, len(a.columns)),
		cellGen:       make([]uint64, len(a.columns)),
		sumGen:        make([]uint64, len(a.columns)),
		rawKind:       make([]uint8, len(a.columns)),
		rawBytes:      make([][]byte, len(a.columns)),
		blank:         aggregateCell{value: BlankValue(), sumFloatReady: true},
		plans:         make([]aggregatePlan, 0, len(a.plans)),
	}
	for _, ap := range a.plans {
		src := a.source[ap.id]
		bound := aggregatePlan{
			id:      ap.id,
			from:    ap.from,
			to:      ap.to,
			kind:    ap.kind,
			sumSlot: ap.sumSlot,
			fields:  make([]aggregateField, len(ap.fields)),
		}
		for j, f := range ap.fields {
			field := aggregateField{slot: f.slot}
			if j < len(src.Literals) && src.Literals[j] != "" {
				field.filter = enc.engine.CompileCriterion(src.Constants[j])
			}
			bound.fields[j] = field
		}
		enc.plans = append(enc.plans, bound)
	}
	return enc
}

func (e *RowChunkEncoder) slotOf(col int) int {
	if uint(col) < uint(len(e.colToSlot)) {
		return int(e.colToSlot[col])
	}
	if len(e.columns) <= 16 {
		for i, c := range e.columns {
			if c == col {
				return i
			}
			if c > col {
				return -1
			}
		}
		return -1
	}
	if i, ok := slices.BinarySearch(e.columns, col); ok {
		return i
	}
	return -1
}

func (e *RowChunkEncoder) BeginRow(row int) {
	e.row = row
	e.gen++
	e.engine.ResetBudget()
}

func isSimpleIntBytes(raw []byte) bool {
	n := len(raw)
	if n == 0 {
		return false
	}
	if n == 1 {
		return raw[0] >= '0' && raw[0] <= '9'
	}
	start := 0
	if raw[0] == '-' {
		start = 1
	}
	if start >= n || raw[start] < '1' || raw[start] > '9' {
		return false
	}
	for i := start + 1; i < n; i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return false
		}
	}
	return true
}

func parseBoolBytes(raw []byte) (val, ok bool) {
	switch len(raw) {
	case 1:
		if raw[0] == '1' {
			return true, true
		}
		if raw[0] == '0' {
			return false, true
		}
	case 4:
		if (raw[0]|0x20) == 't' && (raw[1]|0x20) == 'r' && (raw[2]|0x20) == 'u' && (raw[3]|0x20) == 'e' {
			return true, true
		}
	case 5:
		if (raw[0]|0x20) == 'f' && (raw[1]|0x20) == 'a' && (raw[2]|0x20) == 'l' && (raw[3]|0x20) == 's' && (raw[4]|0x20) == 'e' {
			return false, true
		}
	}
	return false, false
}

func (e *RowChunkEncoder) setSumOnlyGroup(slot int, cell CellOperand) {
	sc := &e.sumCells[slot]
	sc.row = e.row
	sc.sum = 0
	sc.hasNum = false
	sc.fault = ""
	sc.unknown = false
	e.sumGen[slot] = e.gen
	if cell.CacheMissing {
		sc.unknown = true
		sc.fault = "所引用公式没有保存计算结果"
		return
	}
	if len(cell.Raw) > formats.ConditionalOperandBytes || len(cell.Raw) > e.engine.TextBytes {
		sc.unknown = true
		sc.fault = "条件操作数超过本次文本容量"
		return
	}
	e.engine.TextBytes -= len(cell.Raw)
	switch cell.Type {
	case "e":
		sc.fault = cell.Raw
	case "s", "str", "inlineStr", "text", "string":
	case "b":
		switch strings.ToUpper(cell.Raw) {
		case "TRUE", "1", "FALSE", "0":
		default:
			sc.unknown = true
			sc.fault = "布尔源值无效"
		}
	case "", "n":
		if cell.Raw == "" {
			return
		}
		f, st := parseExcelFloat64Status(cell.Raw)
		switch st {
		case excelNumOK:
			sc.sum = f
			sc.hasNum = true
		case excelNumOverflow:
			sc.fault = "#NUM!"
		default:
			sc.unknown = true
			sc.fault = "数值源值无效，未按文本或零替代"
		}
	default:
		sc.unknown = true
		sc.fault = "条件规则遇到尚未支持的源类型"
	}
}

func (e *RowChunkEncoder) setSumOnlyGroupBytes(slot int, raw []byte, typ string, cacheMissing bool) {
	sc := &e.sumCells[slot]
	sc.row = e.row
	sc.sum = 0
	sc.hasNum = false
	sc.fault = ""
	sc.unknown = false
	e.sumGen[slot] = e.gen
	if cacheMissing {
		sc.unknown = true
		sc.fault = "所引用公式没有保存计算结果"
		return
	}
	if len(raw) > formats.ConditionalOperandBytes || len(raw) > e.engine.TextBytes {
		sc.unknown = true
		sc.fault = "条件操作数超过本次文本容量"
		return
	}
	e.engine.TextBytes -= len(raw)
	switch typ {
	case "e":
		sc.fault = string(raw)
	case "s", "str", "inlineStr", "text", "string":
	case "b":
		if _, ok := parseBoolBytes(raw); !ok {
			sc.unknown = true
			sc.fault = "布尔源值无效"
		}
	case "", "n":
		if len(raw) == 0 {
			return
		}
		f, st := parseExcelFloat64StatusBytes(raw)
		switch st {
		case excelNumOK:
			sc.sum = f
			sc.hasNum = true
		case excelNumOverflow:
			sc.fault = "#NUM!"
		default:
			sc.unknown = true
			sc.fault = "数值源值无效，未按文本或零替代"
		}
	default:
		sc.unknown = true
		sc.fault = "条件规则遇到尚未支持的源类型"
	}
}

func (e *RowChunkEncoder) Set(col int, cell CellOperand) {
	slot := e.slotOf(col)
	if slot < 0 {
		return
	}
	if e.sumOnlyGroup[slot] {
		e.setSumOnlyGroup(slot, cell)
		return
	}
	value, notice := e.engine.CellValue(cell)
	c := &e.cells[slot]
	c.row = e.row
	c.value = value
	c.notice = notice
	c.raw = cell.Raw
	c.groupNumState = 0
	c.sumFloatReady = false
	c.numberReady = false
	e.rawKind[slot] = rawSlotNone
	e.cellGen[slot] = e.gen
}

// SetBytes feeds a cell directly from borrowed XML bytes (valid until EndRow)
// without allocating strings for common text, integer, boolean, and sum cells.
func (e *RowChunkEncoder) SetBytes(col int, raw []byte, typ string, cacheMissing bool) {
	slot := e.slotOf(col)
	if slot < 0 {
		return
	}
	if e.sumOnlyGroup[slot] {
		e.setSumOnlyGroupBytes(slot, raw, typ, cacheMissing)
		return
	}
	if !e.slotHasFilter[slot] && !e.slotIsSum[slot] && !cacheMissing {
		if len(raw) > formats.ConditionalOperandBytes || len(raw) > e.engine.TextBytes {
			c := &e.cells[slot]
			c.row = e.row
			c.value = EvalValue{}
			c.notice = "条件操作数超过本次文本容量"
			c.raw = ""
			c.groupNumState = 0
			c.sumFloatReady = false
			c.numberReady = false
			e.rawKind[slot] = rawSlotNone
			e.cellGen[slot] = e.gen
			return
		}
		switch typ {
		case "s", "str", "inlineStr", "text", "string":
			e.engine.TextBytes -= len(raw)
			e.rawBytes[slot] = raw
			e.rawKind[slot] = rawSlotText
			e.cellGen[slot] = e.gen
			return
		case "", "n":
			if len(raw) == 0 {
				e.rawKind[slot] = rawSlotBlank
				e.cellGen[slot] = e.gen
				return
			}
			if isSimpleIntBytes(raw) {
				e.engine.TextBytes -= len(raw)
				e.rawBytes[slot] = raw
				e.rawKind[slot] = rawSlotSimpleInt
				e.cellGen[slot] = e.gen
				return
			}
		case "b":
			if b, ok := parseBoolBytes(raw); ok {
				e.engine.TextBytes -= len(raw)
				c := &e.cells[slot]
				c.row = e.row
				c.value = EvalValue{Kind: "boolean", Boolean: b}
				c.notice = ""
				c.raw = ""
				c.groupNumState = 0
				c.sumFloatReady = false
				c.numberReady = false
				e.rawKind[slot] = rawSlotNone
				e.cellGen[slot] = e.gen
				return
			}
		}
	}
	e.Set(col, CellOperand{Raw: string(raw), Type: typ, CacheMissing: cacheMissing})
}

func (e *RowChunkEncoder) cell(slot int) *aggregateCell {
	if e.cellGen[slot] != e.gen {
		return &e.blank
	}
	return &e.cells[slot]
}

func (e *RowChunkEncoder) EndRow(out *EncodedChunk) {
	rowNum := e.row
	out.rows = append(out.rows, rowNum)
	for idx := range e.plans {
		p := &e.plans[idx]
		if rowNum < p.from || rowNum > p.to {
			continue
		}
		id := p.id
		if p.kind == "match" {
			slot := p.fields[0].slot
			if e.cellGen[slot] != e.gen {
				continue
			}
			switch e.rawKind[slot] {
			case rawSlotBlank:
				continue
			case rawSlotText:
				keyStart := len(out.keyBuf)
				if buf, ok := appendASCIIFoldedTextKeyPart(out.keyBuf, e.rawBytes[slot]); ok {
					out.keyBuf = buf
				} else {
					out.keyBuf = appendTypedKeyPart(out.keyBuf, TextValue(string(e.rawBytes[slot])))
				}
				out.ops = append(out.ops, encodedPlanOp{
					planID:   id,
					row:      rowNum,
					keyStart: keyStart,
					keyEnd:   len(out.keyBuf),
					kind:     encodedOpMatch,
				})
			case rawSlotSimpleInt:
				keyStart := len(out.keyBuf)
				out.keyBuf, _ = appendSimpleIntKeyPart(out.keyBuf, e.rawBytes[slot])
				out.ops = append(out.ops, encodedPlanOp{
					planID:   id,
					row:      rowNum,
					keyStart: keyStart,
					keyEnd:   len(out.keyBuf),
					kind:     encodedOpMatch,
				})
			default:
				c := &e.cells[slot]
				if c.notice != "" {
					out.ops = append(out.ops, encodedPlanOp{
						planID: id,
						row:    rowNum,
						fault:  c.notice,
						kind:   encodedOpIssue,
					})
				} else if c.value.Kind != "blank" {
					keyStart := len(out.keyBuf)
					out.keyBuf = appendTypedKeyPart(out.keyBuf, c.value)
					out.ops = append(out.ops, encodedPlanOp{
						planID:   id,
						row:      rowNum,
						keyStart: keyStart,
						keyEnd:   len(out.keyBuf),
						kind:     encodedOpMatch,
					})
				}
			}
			continue
		}

		// "group" plan
		keyStart := len(out.keyBuf)
		matches := true
		for _, field := range p.fields {
			slot := field.slot
			if field.filter != nil {
				c := e.cell(slot)
				notice := c.notice
				if notice == "" {
					matches, notice = field.filter(c.value)
				}
				if notice != "" {
					out.keyBuf = out.keyBuf[:keyStart]
					out.ops = append(out.ops, encodedPlanOp{
						planID: id,
						row:    rowNum,
						fault:  notice,
						kind:   encodedOpIssue,
					})
					matches = false
					break
				}
				if !matches {
					out.keyBuf = out.keyBuf[:keyStart]
					break
				}
				continue
			}
			if e.cellGen[slot] != e.gen {
				out.keyBuf = append(out.keyBuf, 1, 'z')
				continue
			}
			switch e.rawKind[slot] {
			case rawSlotBlank:
				out.keyBuf = append(out.keyBuf, 1, 'z')
			case rawSlotSimpleInt:
				out.keyBuf, _ = appendSimpleIntKeyPart(out.keyBuf, e.rawBytes[slot])
			case rawSlotText:
				raw := e.rawBytes[slot]
				if len(raw) == 0 {
					out.keyBuf = append(out.keyBuf, 1, 'z')
				} else if maybeNumericTextBytes(raw) {
					s := string(raw)
					if d, ok := parseDecimalFast(strings.TrimSpace(s)); ok {
						out.keyBuf = appendTypedKeyPart(out.keyBuf, NumberValue(d))
					} else if buf, ok := appendASCIIFoldedTextKeyPart(out.keyBuf, raw); ok {
						out.keyBuf = buf
					} else {
						out.keyBuf = appendTypedKeyPart(out.keyBuf, TextValue(s))
					}
				} else if buf, ok := appendASCIIFoldedTextKeyPart(out.keyBuf, raw); ok {
					out.keyBuf = buf
				} else {
					out.keyBuf = appendTypedKeyPart(out.keyBuf, TextValue(string(raw)))
				}
			default:
				c := &e.cells[slot]
				if c.notice != "" {
					out.keyBuf = out.keyBuf[:keyStart]
					out.ops = append(out.ops, encodedPlanOp{
						planID: id,
						row:    rowNum,
						fault:  c.notice,
						kind:   encodedOpIssue,
					})
					matches = false
					break
				}
				out.keyBuf = c.appendGroupKeyPart(out.keyBuf)
			}
			if !matches {
				break
			}
		}
		if !matches {
			continue
		}
		if len(out.keyBuf) == keyStart {
			out.keyBuf = append(out.keyBuf, 0)
		}
		var (
			term    float64
			hasNum  bool
			fault   string
			unknown bool
		)
		if p.sumSlot >= 0 {
			if e.sumOnlyGroup[p.sumSlot] {
				if e.sumGen[p.sumSlot] == e.gen {
					sc := &e.sumCells[p.sumSlot]
					term, hasNum, fault, unknown = sc.sum, sc.hasNum, sc.fault, sc.unknown
				}
			} else {
				term, hasNum, fault, unknown = e.cell(p.sumSlot).sumFloatValue()
			}
		}
		out.ops = append(out.ops, encodedPlanOp{
			planID:   id,
			row:      rowNum,
			keyStart: keyStart,
			keyEnd:   len(out.keyBuf),
			sum:      term,
			fault:    fault,
			kind:     encodedOpGroup,
			hasNum:   hasNum,
			unknown:  unknown,
		})
	}
	out.rowOpEnds = append(out.rowOpEnds, len(out.ops))
}

// ConsumeChunk applies a pre-encoded chunk produced by RowChunkEncoder in strict
// ascending physical row order, preserving bit-identical float64 accumulation,
// gap handling, and issue/fault isolation.
func (a *RowAggregator) ConsumeChunk(chunk *EncodedChunk) error {
	if a.rowPending {
		if err := a.accumulate(a.row, a.row, false); err != nil {
			return err
		}
		a.rowPending = false
	}
	opIdx := 0
	for i, rowNum := range chunk.rows {
		if rowNum <= a.row || rowNum < a.lower || rowNum > a.upper {
			return errors.New("条件统计源行顺序或范围无效")
		}
		if err := a.writer.nextRow(); err != nil {
			return err
		}
		first := max(a.lower, a.row+1)
		if first < rowNum {
			if err := a.accumulate(first, rowNum-1, true); err != nil {
				return err
			}
		}
		a.row = rowNum
		opEnd := chunk.rowOpEnds[i]
		for ; opIdx < opEnd; opIdx++ {
			op := &chunk.ops[opIdx]
			switch op.kind {
			case encodedOpGroup:
				key := chunk.keyBuf[op.keyStart:op.keyEnd]
				if err := a.writer.addGroupFloat(op.planID, key, op.row, 1, op.sum, op.hasNum, op.fault, op.unknown); err != nil {
					return err
				}
			case encodedOpMatch:
				key := chunk.keyBuf[op.keyStart:op.keyEnd]
				if err := a.writer.putFirstMatch(op.planID, key, op.row); err != nil {
					return err
				}
			case encodedOpIssue:
				if err := a.writer.recordIssue(op.planID, op.row, Value{Unknown: true, Fault: op.fault}); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
