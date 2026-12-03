package conditional

import (
	"errors"
	"slices"
	"strings"

	"excellens/internal/formats"
)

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
