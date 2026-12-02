package workbook

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"

	"excellens/internal/formats"
)

type xlsbMetaRecord struct {
	Kind uint16
	Data []byte
}

type xlsbSheetData struct {
	Layout          SourceLayout
	Dimension       CellMerge
	DefaultRowTwips uint16
	DefaultColRaw   uint32
	DefaultColBase  uint16
	PrintFit        *bool
	Columns         []xlsbColumn
	Drawing         string
	Records         []xlsbMetaRecord
	recordBytes     int
}

type xlsbColumn struct {
	Min, Max int
	Width    float64
	Style    int
}

func newXLSBSheetData(digits float64) *xlsbSheetData {
	return &xlsbSheetData{Layout: SourceLayout{Cols: make(map[int]float64), digitWidth: digits}}
}

func (m *xlsbSheetData) capture(kind uint16, data []byte) error {
	if (kind >= brtCellBlank && kind <= brtFmlaError) || kind == brtCellRString {
		return nil
	}
	f := xlsbFields{data: data}
	switch kind {
	case brtWsDim:
		m.Dimension = f.area()
	case brtWsProp:
		bits := f.u16()
		summaryRows := bits&64 != 0
		summaryCols := bits&128 != 0
		printFit := bits&256 != 0
		m.PrintFit = &printFit
		m.Layout.SummaryBelow = &summaryRows
		m.Layout.SummaryRight = &summaryCols
	case brtBeginWsView:
		flags := f.u16()
		if m.Layout.GridLines == nil {
			lines := flags&4 != 0
			m.Layout.GridLines = &lines
		}
	case brtPane:
		x, y := f.f64(), f.f64()
		f.take(12) // first visible cell and active pane
		flags := f.u8()
		if flags&3 != 0 {
			if x < 0 || x >= formats.ExcelColumns || y < 0 || y >= formats.ExcelRows || math.Trunc(x) != x || math.Trunc(y) != y {
				return errors.New("XLSB 冻结窗格的行列坐标无效")
			}
			m.Layout.FrozenCols, m.Layout.FrozenRows = int(x), int(y)
		}
	case brtWsFmtInfo:
		width, fallback, height := f.u32(), f.u16(), f.u16()
		m.DefaultColRaw, m.DefaultColBase, m.DefaultRowTwips = width, fallback, height
		flags := f.u16()
		m.Layout.ZeroHeight = flags&2 != 0
		m.Layout.DefaultRowZeroSize = height == 0 && flags&1 != 0
		if h := float64(height) / 15; validSourceSize(h) {
			m.Layout.DefaultRow = h
		}
		col := defaultColumnPixels(float64(fallback), m.Layout.digitWidth)
		if width != ^uint32(0) {
			col = storedColumnPixels(float64(width)/256, m.Layout.digitWidth)
			m.Layout.DefaultColZeroSize = width == 0
		}
		if validSourceSize(col) {
			m.Layout.DefaultCol = col
		}
	case brtColInfo:
		if len(m.Layout.ColStates) >= 100000 || len(m.Columns) >= 100000 {
			return errors.New("XLSB 列样式范围数量超限")
		}
		first, last := int(f.u32())+1, int(f.u32())+1
		width, style, flags := f.u32(), f.u32(), f.u16()
		if first <= 0 || last < first || last > formats.ExcelColumns || width > math.MaxUint16 || style > formats.XLSXStyleRecords {
			return errors.New("XLSB 列范围无效")
		}
		state := SourceAxisRange{Min: first, Max: last, Hidden: flags&1 != 0, HiddenSet: true, Level: uint8((flags >> 8) & 7), Collapsed: flags&0x1000 != 0, ZeroSize: width == 0, PositiveSize: width > 0}
		size := storedColumnPixels(float64(width)/256, m.Layout.digitWidth)
		m.Layout.ColStates = append(m.Layout.ColStates, state)
		if validSourceSize(size) {
			for col := first; col <= last; col++ {
				m.Layout.Cols[col] = size
			}
		}
		m.Columns = append(m.Columns, xlsbColumn{Min: first, Max: last, Width: float64(width) / 256, Style: int(style)})
	case brtRowHdr:
		row := int(f.u32()) + 1
		f.u32() // row style is recorded with the row
		height := f.u16()
		f.u8()
		flags := f.u8()
		if f.err != nil {
			return f.err
		}
		return m.captureRowHdr(row, height, flags)
	case brtMergeCell:
		if len(m.Layout.Merges) >= 100000 {
			return errors.New("XLSB 合并区域数量超限")
		}
		m.Layout.Merges = append(m.Layout.Merges, f.area())
	case brtDrawing:
		m.Drawing = f.wide(true, 255)
	case brtHLink, brtBeginDVals, brtBeginDVals14, brtDVal, brtDVal14, brtListPart, brtPrintOptions, brtMargins, brtPageSetup, brtBeginHeaderFooter,
		brtBeginRwBrk, brtBeginColBrk, brtBrk, brtEndRwBrk, brtEndColBrk,
		brtBeginConditionalFormatting, brtEndConditionalFormatting, brtBeginCFRule, brtEndCFRule,
		brtBeginColorScale, brtEndColorScale, brtBeginDatabar, brtEndDatabar, brtBeginIconSet, brtEndIconSet, brtCFVO, brtColor,
		brtBeginConditionalFormatting14, brtEndConditionalFormatting14, brtBeginCFRule14, brtEndCFRule14,
		brtBeginDatabar14, brtBeginIconSet14, brtBeginColorScale14, brtCFVO14, brtColor14, brtCFIcon, brtCFRuleExt:
		m.recordBytes += len(data) + 8
		if m.recordBytes > maxMetadataPart || len(m.Records) >= formats.XLSXStyleRecords {
			return errors.New("XLSB 工作表元数据超过读取容量")
		}
		m.Records = append(m.Records, xlsbMetaRecord{kind, append([]byte(nil), data...)})
	}
	return f.err
}

func (m *xlsbSheetData) captureRowHdr(row int, height uint16, flags byte) error {
	if row <= 0 || row > formats.ExcelRows {
		return errors.New("XLSB 行坐标无效")
	}
	custom := flags&32 != 0
	if size := float64(height) / 15; custom && validSourceSize(size) {
		appendSourceRowSize(&m.Layout.Rows, row, size)
	}
	if flags&31 != 0 || custom || m.Layout.ZeroHeight {
		m.Layout.appendRowAxisState(SourceAxisRange{
			Min:          row,
			Max:          row,
			Hidden:       flags&16 != 0,
			HiddenSet:    true,
			Level:        flags & 7,
			Collapsed:    flags&8 != 0,
			ZeroSize:     custom && height == 0,
			PositiveSize: custom && height > 0,
		})
	}
	return nil
}

type xlsbPosition struct {
	row, col int
}

type xlsbFormulaGroup struct {
	area      CellMerge
	formula   xlsbFormula
	arrayText string
	kind      uint16
}

type xlsbGroupRef struct {
	idx    int
	anchor xlsbPosition
}

func (w *Workbook) streamXLSBRows(meta SheetMeta, writer *externalRowWriter, cancel <-chan struct{}, progress func(int64, int64, string)) (*xlsbSheetData, error) {
	var wsDim CellMerge
	writer.setDimLenHint(func() int {
		rows := max(writer.rows, wsDim.EndRow)
		cols := max(writer.cols, wsDim.EndCol)
		if rows == 0 || cols == 0 {
			return 2
		}
		return 3 + len(ColumnName(cols)) + len(strconv.Itoa(rows))
	})
	data, err := w.walkXLSBRowsCore(meta, 0, 0, cancel, progress, nil, &wsDim, func(row, style int, cells []externalCell) error {
		if row <= writer.rows {
			return errors.New("XLSB 行坐标顺序无效")
		}
		last := 0
		if len(cells) != 0 {
			last = cells[len(cells)-1].Col
		}
		writer.rows = row - 1
		return writer.cellsWithStyle(cells, last, style)
	})
	if err != nil {
		return nil, err
	}
	writer.rows = max(writer.rows, data.Dimension.EndRow)
	writer.cols = max(writer.cols, data.Dimension.EndCol)
	return data, nil
}

func (w *Workbook) walkXLSBRows(meta SheetMeta, previewRows, previewCols int, cancel <-chan struct{}, progress func(int64, int64, string), wrap func(io.Reader) io.Reader, emit func(int, int, []externalCell) error) (*xlsbSheetData, error) {
	return w.walkXLSBRowsCore(meta, previewRows, previewCols, cancel, progress, wrap, nil, emit)
}

func (w *Workbook) walkXLSBRowsCore(meta SheetMeta, previewRows, previewCols int, cancel <-chan struct{}, progress func(int64, int64, string), wrap func(io.Reader) io.Reader, dimOut *CellMerge, emit func(int, int, []externalCell) error) (*xlsbSheetData, error) {
	if cancel != nil {
		select {
		case <-cancel:
			return nil, context.Canceled
		default:
		}
	}
	pkg, parts, err := openXLSBParts(w.Path)
	if err != nil {
		return nil, err
	}
	defer pkg.Close()
	src := parts[meta.Path]
	if src == nil {
		return nil, errors.New("XLSB 工作表部件不存在")
	}
	b := w.source.xlsb
	var previewLookup func(uint32) (xlsbString, error)
	var sst *xlsbSST
	if previewRows != 0 && parts[b.sharedStrings] != nil {
		get, closeFn, err := xlsbPreviewStrings(parts[b.sharedStrings], wrap)
		if err != nil {
			return nil, err
		}
		defer closeFn()
		previewLookup = get
	} else {
		defer func() { sst.close() }()
	}
	td := newXLSBSheetData(w.normalDigitWidth())
	groups := make(map[xlsbPosition]xlsbFormulaGroup)
	expires := make(map[int][]xlsbPosition)
	groupBytes := 0
	cells := make([]externalCell, 0, 64)
	var rowBuf []byte
	var rowBufPtr *[]byte
	if previewRows == 0 {
		rowBuf = make([]byte, 0, 4096)
		rowBufPtr = &rowBuf
	}
	var groupRefs []xlsbGroupRef
	row, style := -1, 0
	lastProgress := 0
	recordCount := 0
	rowsSeen := 0
	flush := func() error {
		if row < 0 {
			return nil
		}
		for _, ref := range groupRefs {
			cell := &cells[ref.idx]
			group, ok := groups[ref.anchor]
			if !ok || row+1 < group.area.Row || row+1 > group.area.EndRow || cell.Col < group.area.Col || cell.Col > group.area.EndCol {
				cell.Formula = "[XLSB 共享或数组公式锚点无法核实]"
			} else if group.kind == brtTable {
				cell.Formula = "[XLSB 模拟运算表结果，实际算式在表头]"
			} else if group.kind == brtArrFmla {
				cell.Formula = group.arrayText
				if row+1 == group.area.Row && cell.Col == group.area.Col {
					area := group.area
					cell.ArrayFormula = &area
				} else {
					cell.ArrayFormulaMember = true
				}
			} else {
				cell.Formula, _ = b.formulaText(group.formula, row, cell.Col-1, true)
				cell.SharedFormula = true
			}
		}
		return emit(row+1, style, cells)
	}
	var begin, inData, dataDone, end bool
	err = readXLSBPartWithReader(src, uint64(maxSheetXMLSize), wrap, func(kind uint16, data []byte) error {
		recordCount++
		if cancel != nil && recordCount&16383 == 0 {
			select {
			case <-cancel:
				return context.Canceled
			default:
			}
		}
		if !begin && kind != brtBeginSheet || end {
			return errors.New("BIFF12 工作表记录顺序无效")
		}
		if kind != brtRowHdr && (kind < brtCellBlank || kind > brtFmlaError) && kind != brtCellRString {
			if err := td.capture(kind, data); err != nil {
				return err
			}
			if kind == brtWsDim && dimOut != nil {
				*dimOut = td.Dimension
			}
		}
		switch kind {
		case brtBeginSheet:
			if begin {
				return errors.New("BIFF12 工作表开始记录重复")
			}
			begin = true
		case brtEndSheet:
			end = true
		case brtBeginSheetData:
			if inData || dataDone {
				return errors.New("BIFF12 工作表数据区重复")
			}
			inData = true
		case brtEndSheetData:
			if !inData {
				return errors.New("BIFF12 工作表没有数据区开始记录")
			}
			if err := flush(); err != nil {
				return err
			}
			inData, dataDone = false, true
		case brtRowHdr:
			rowsSeen++
			if cancel != nil && rowsSeen&4095 == 0 {
				select {
				case <-cancel:
					return context.Canceled
				default:
				}
			}
			if !inData {
				return errors.New("BIFF12 行记录出现在数据区之外")
			}
			if err := flush(); err != nil {
				return err
			}
			f := xlsbFields{data: data}
			next, rowStyle := int(f.u32()), int(f.u32())
			height := f.u16()
			f.u8()
			flags := f.u8()
			f.u8()
			spans := f.u32()
			if f.err != nil || next <= row || next >= formats.ExcelRows || spans > 16 || len(f.data) != int(spans)*8 {
				return errors.New("BIFF12 行记录无效")
			}
			if previewRows != 0 && next >= previewRows {
				return errPreviewDone
			}
			if err := td.captureRowHdr(next+1, height, flags); err != nil {
				return err
			}
			for previous := max(0, row); len(expires) != 0 && previous < next; previous++ {
				for _, key := range expires[previous] {
					g := groups[key]
					groupBytes -= len(g.formula.tokens) + len(g.formula.extra)
					delete(groups, key)
				}
				delete(expires, previous)
			}
			clear(cells)
			cells = cells[:0]
			if rowBufPtr != nil {
				if cap(rowBuf) > 1<<20 {
					rowBuf = make([]byte, 0, 4096)
				} else {
					rowBuf = rowBuf[:0]
				}
			}
			groupRefs = groupRefs[:0]
			row, style = next, 0
			if flags&64 != 0 {
				if rowStyle < 0 || rowStyle != 0 && rowStyle >= len(w.Styles) {
					return errors.New("BIFF12 行样式索引无效")
				}
				style = rowStyle
			}
			if progress != nil && next-lastProgress >= 4096 {
				lastProgress = next
				progress(int64(next), int64(max(next, td.Dimension.EndRow)), "正在建立 XLSB 行索引")
			}
		case brtCellBlank, brtCellRk, brtCellError, brtCellBool, brtCellReal, brtCellSt, brtCellIsst, brtCellRString,
			brtFmlaString, brtFmlaNum, brtFmlaBool, brtFmlaError:
			if row < 0 || !inData {
				return errors.New("BIFF12 单元格缺少行坐标")
			}
			if previewCols != 0 && len(data) >= 8 && binary.LittleEndian.Uint32(data) >= uint32(previewCols) {
				return nil
			}
			if kind == brtCellIsst && sst == nil && previewLookup == nil {
				var sstErr error
				sst, sstErr = w.xlsbStrings(parts[b.sharedStrings], cancel)
				if sstErr != nil {
					return sstErr
				}
			}
			cell, anchor, isGroup, err := w.readXLSBCell(kind, data, sst, previewLookup, row, rowBufPtr)
			if err != nil {
				return err
			}
			if len(cells) != 0 && cell.Col <= cells[len(cells)-1].Col {
				return errors.New("BIFF12 单元格列坐标顺序无效")
			}
			if isGroup {
				groupRefs = append(groupRefs, xlsbGroupRef{idx: len(cells), anchor: anchor})
			}
			cells = append(cells, cell)
		case brtShrFmla, brtArrFmla, brtTable:
			f := xlsbFields{data: data}
			area := f.area()
			if f.err == nil && previewCols != 0 && area.Col > previewCols {
				return nil
			}
			var formula xlsbFormula
			switch kind {
			case brtArrFmla:
				f.u8()
				formula = f.formula()
			case brtShrFmla:
				formula = f.formula()
			case brtTable:
				f.take(17) // Two input positions and flags. There is no formula token stream.
			}
			key := xlsbPosition{area.Row - 1, area.Col - 1}
			if f.err != nil || !inData || key.row != row || len(groupRefs) == 0 || groupRefs[len(groupRefs)-1].idx != len(cells)-1 || groupRefs[len(groupRefs)-1].anchor != key {
				return errors.New("BIFF12 共享或数组公式记录无效")
			}
			if _, duplicate := groups[key]; duplicate {
				return errors.New("BIFF12 公式锚点重复")
			}
			groupBytes += len(formula.tokens) + len(formula.extra)
			if groupBytes > maxMetadataPart || len(groups) >= formats.XLSXStyleRecords {
				return errors.New("XLSB 同时有效的共享或数组公式超限")
			}
			group := xlsbFormulaGroup{area: area, formula: formula.copy(), kind: kind}
			if kind == brtArrFmla {
				group.arrayText, _ = b.formulaText(formula, key.row, key.col, false)
			}
			groups[key] = group
			expires[area.EndRow-1] = append(expires[area.EndRow-1], key)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !begin || !dataDone || !end {
		return nil, errors.New("XLSB 工作表数据或终止记录不完整")
	}
	if !td.Layout.valid() {
		return nil, errors.New("XLSB 工作表布局无效或超出容量")
	}
	return td, nil
}

func appendXLSBNumber(dst []byte, value float64) []byte {
	if value >= -9007199254740992 && value <= 9007199254740992 && math.Trunc(value) == value && (value != 0 || !math.Signbit(value)) {
		return strconv.AppendInt(dst, int64(value), 10)
	}
	return strconv.AppendFloat(dst, value, 'f', -1, 64)
}

func (w *Workbook) readXLSBCell(kind uint16, data []byte, sst *xlsbSST, previewLookup func(uint32) (xlsbString, error), row int, rowBuf *[]byte) (externalCell, xlsbPosition, bool, error) {
	f := xlsbFields{data: data}
	col, style := f.u32(), f.u32()&0xFFFFFF
	if f.err != nil || col >= formats.ExcelColumns || style > 65536 || style != 0 && int(style) >= len(w.Styles) {
		return externalCell{}, xlsbPosition{}, false, errors.New("BIFF12 单元格坐标或样式无效")
	}
	c := externalCell{Col: int(col) + 1, Style: int(style)}
	var anchor xlsbPosition
	isGroup := false
	switch kind {
	case brtCellBlank:
		c.Type = 'z'
	case brtCellRk:
		rk := f.u32()
		if f.err != nil {
			return c, anchor, false, f.err
		}
		c.Type = 'n'
		if rk&3 == 2 {
			v := int64(int32(rk) >> 2)
			if rowBuf != nil {
				start := len(*rowBuf)
				*rowBuf = strconv.AppendInt(*rowBuf, v, 10)
				c.RawBytes = (*rowBuf)[start:]
			} else {
				c.Raw = strconv.FormatInt(v, 10)
			}
		} else {
			value := xlsRK(rk)
			if math.IsNaN(value) || math.IsInf(value, 0) {
				return c, anchor, false, errors.New("BIFF12 RK 数值无效")
			}
			if rowBuf != nil {
				start := len(*rowBuf)
				*rowBuf = appendXLSBNumber(*rowBuf, value)
				c.RawBytes = (*rowBuf)[start:]
			} else {
				c.Raw = xlsbNumber(value)
			}
		}
	case brtCellReal, brtFmlaNum:
		value := f.f64()
		c.Type = 'n'
		if f.err == nil {
			if rowBuf != nil {
				start := len(*rowBuf)
				*rowBuf = appendXLSBNumber(*rowBuf, value)
				c.RawBytes = (*rowBuf)[start:]
			} else {
				c.Raw = xlsbNumber(value)
			}
		}
	case brtCellError, brtFmlaError:
		c.Type, c.Raw = 'e', xlsbErrorValue(f.u8())
	case brtCellBool, brtFmlaBool:
		value := f.u8()
		if value > 1 {
			return c, anchor, false, errors.New("BIFF12 布尔缓存值无效")
		}
		c.Type = 'b'
		if value == 1 {
			c.Raw = "1"
		} else {
			c.Raw = "0"
		}
	case brtCellSt:
		c.Type = 't'
		if rowBuf != nil {
			n := f.u32()
			if n > 32767 && f.err == nil {
				f.err = errors.New("BIFF12 字符串长度超限")
			}
			raw := f.take(int(n) * 2)
			if f.err == nil && len(raw) > 0 {
				start := len(*rowBuf)
				out, decErr := appendXLSBUTF16(*rowBuf, raw)
				if decErr != nil {
					f.err = decErr
				} else {
					*rowBuf = out
					c.RawBytes = (*rowBuf)[start:]
				}
			}
		} else {
			c.Raw = f.wide(false, 32767)
		}
	case brtFmlaString:
		c.Type = 'F'
		if rowBuf != nil {
			n := f.u32()
			if n > 32767 && f.err == nil {
				f.err = errors.New("BIFF12 字符串长度超限")
			}
			raw := f.take(int(n) * 2)
			if f.err == nil && len(raw) > 0 {
				start := len(*rowBuf)
				out, decErr := appendXLSBUTF16(*rowBuf, raw)
				if decErr != nil {
					f.err = decErr
				} else {
					*rowBuf = out
					c.RawBytes = (*rowBuf)[start:]
				}
			}
		} else {
			c.Raw = f.wide(false, 32767)
		}
	case brtCellIsst:
		id := f.u32()
		if f.err != nil {
			return c, anchor, false, f.err
		}
		var value xlsbString
		var err error
		if previewLookup != nil {
			value, err = previewLookup(id)
		} else {
			value, err = sst.get(id)
		}
		if err != nil {
			return c, anchor, false, err
		}
		c.Type, c.Raw, c.Rich = 'S', value.text, value.rich
	case brtCellRString:
		value := f.richString()
		c.Type, c.Raw, c.Rich = 't', value.text, value.rich
	}
	if kind >= brtFmlaString && kind <= brtFmlaError {
		f.u16() // GrbitFmla describes recalculation, not the presence of this cache.
		formula := f.formula()
		c.HasFormula = true
		if rr, cc, ok := formula.pointer(); ok {
			isGroup, anchor = true, xlsbPosition{rr, cc}
		} else {
			c.Formula, _ = w.source.xlsb.formulaText(formula, row, int(col), false)
		}
	}
	return c, anchor, isGroup, f.err
}

const xlsbMetaVersion = 2

func (w *Workbook) xlsbMetaPath(sheet SheetMeta) string {
	_, index := w.cachePaths(sheet.Path)
	return index + ".xlsb-meta"
}

type xlsbMetaFile struct {
	Version     int
	Fingerprint string
	Sheet       string
	Checksum    string
	Data        *xlsbSheetData
}

func (m xlsbMetaFile) checksum() string {
	m.Checksum = ""
	raw, err := json.Marshal(m)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func (w *Workbook) saveXLSBSheetData(sheet SheetMeta, data *xlsbSheetData) error {
	meta := xlsbMetaFile{
		Version:     xlsbMetaVersion,
		Fingerprint: w.Fingerprint,
		Sheet:       sheet.Path,
		Data:        data,
	}
	meta.Checksum = meta.checksum()
	raw, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	if len(raw) > 2*maxMetadataPart {
		return errors.New("XLSB 工作表元数据缓存超限")
	}
	tmp, err := os.CreateTemp(w.CacheDir, ".xlsb-meta-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(raw)
	if err = errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	if err := replaceFile(tmp.Name(), w.xlsbMetaPath(sheet)); err != nil {
		return err
	}
	w.rememberXLSBSheetData(sheet, data)
	return nil
}

func (w *Workbook) rememberXLSBSheetData(sheet SheetMeta, data *xlsbSheetData) {
	b := w.source.xlsb
	b.metaMu.Lock()
	defer b.metaMu.Unlock()
	if b.metadata == nil || len(b.metadata) >= 4 {
		b.metadata = make(map[string]*xlsbSheetData)
	}
	b.metadata[sheet.Path] = data
}

func (w *Workbook) xlsbSheetMeta(ctx context.Context, sheet SheetMeta) (*xlsbSheetData, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b := w.source.xlsb
	b.metaMu.Lock()
	cached := b.metadata[sheet.Path]
	b.metaMu.Unlock()
	if cached != nil {
		return cached, nil
	}
	f, err := os.Open(w.xlsbMetaPath(sheet))
	if err == nil {
		raw, readErr := io.ReadAll(io.LimitReader(f, 2*maxMetadataPart+1))
		_ = f.Close()
		var cache xlsbMetaFile
		if readErr == nil && len(raw) <= 2*maxMetadataPart &&
			json.Unmarshal(raw, &cache) == nil &&
			cache.Version == xlsbMetaVersion &&
			cache.Fingerprint == w.Fingerprint &&
			cache.Sheet == sheet.Path &&
			cache.Data != nil &&
			cache.Data.Layout.valid() &&
			cache.Checksum != "" &&
			cache.Checksum == cache.checksum() {
			w.rememberXLSBSheetData(sheet, cache.Data)
			return cache.Data, nil
		}
	}
	if err := w.CheckSourceUnchanged(); err != nil {
		return nil, err
	}
	pkg, parts, err := openXLSBParts(w.Path)
	if err != nil {
		return nil, err
	}
	defer pkg.Close()
	meta := newXLSBSheetData(w.normalDigitWidth())
	var ended bool
	recordCount := 0
	err = readXLSBPart(parts[sheet.Path], uint64(maxSheetXMLSize), func(kind uint16, data []byte) error {
		recordCount++
		if recordCount&16383 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if (kind >= brtCellBlank && kind <= brtFmlaError) || kind == brtCellRString {
			return nil
		}
		if kind == brtEndSheet {
			ended = true
		}
		return meta.capture(kind, data)
	})
	if err != nil {
		return nil, err
	}
	if !ended || !meta.Layout.valid() {
		return nil, fmt.Errorf("XLSB 工作表 %q 元数据未完整读出", filepath.Base(sheet.Path))
	}
	if err := w.checkExternalUnchanged(); err != nil {
		return nil, err
	}
	w.rememberXLSBSheetData(sheet, meta)
	return meta, nil
}
