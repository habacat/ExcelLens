package workbook

// Native external-row cache. Adapters preserve their source limits and use
// independently indexed, length-checked records for bounded viewport reads.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"excellens/internal/formats"
	"excellens/internal/rowindex"
)

const (
	nativeRowMagic      = "ELNROW03"
	denseTextRowFlag    = 1 << 16
	maxExternalRows     = formats.ExternalRows // memory/storage guard, NOT the Excel row limit
	maxExternalCell     = 8 << 20
	maxExternalRowBytes = 128 << 20
	externalRowBufSize  = 1 << 20
)

type externalCell struct {
	Col                int
	Raw                string
	RawBytes           []byte // optional zero-alloc alternative to Raw when writing external rows
	Type               byte   // 's' string, 'n' numeric, 'b' boolean, 'e' error
	Style              int
	Formula            string // optional, includes leading '='
	HasFormula         bool
	CacheMissing       bool
	SharedFormula      bool
	ArrayFormula       *CellMerge
	ArrayFormulaMember bool
	Rich               []byte // optional XLSB payload in ELNROW02 flag bit 2
}

type externalRowWriter struct {
	rawOut     io.Writer
	buf        []byte
	pooledBuf  *[]byte
	count      int64
	offsets    rowindex.RowOffsetBuilder
	direct     *directIndexBuilder
	rows, cols int
	scratch    []byte
}

func newExternalRowWriter(f *os.File) (*externalRowWriter, error) {
	return newExternalRowWriterTo(f, filepath.Dir(f.Name()))
}

func newExternalRowWriterDirect(f *os.File, dimLenHint func() int) (*externalRowWriter, error) {
	return newExternalRowWriterDirectWithCap(f, 4096, dimLenHint)
}

func newExternalRowWriterDirectWithCap(f *os.File, initialCap int, dimLenHint func() int) (*externalRowWriter, error) {
	d := newDirectIndexBuilder(filepath.Dir(f.Name()), initialCap, dimLenHint)
	bp := ioBuf1MPool.Get().(*[]byte)
	w := &externalRowWriter{
		rawOut:    f,
		buf:       (*bp)[:0],
		pooledBuf: bp,
		direct:    &d,
	}
	w.buf = append(w.buf, nativeRowMagic...)
	w.count = int64(len(nativeRowMagic))
	return w, nil
}

func newExternalRowWriterTo(out io.Writer, dir string) (*externalRowWriter, error) {
	bp := ioBuf1MPool.Get().(*[]byte)
	w := &externalRowWriter{
		rawOut:    out,
		buf:       (*bp)[:0],
		pooledBuf: bp,
		offsets:   rowindex.NewRowOffsetBuilder(dir, 4096),
	}
	w.buf = append(w.buf, nativeRowMagic...)
	w.count = int64(len(nativeRowMagic))
	return w, nil
}

func (w *externalRowWriter) releaseBuf() {
	if w.pooledBuf != nil {
		bp := w.pooledBuf
		w.pooledBuf = nil
		w.buf = nil
		if cap(*bp) == externalRowBufSize {
			*bp = (*bp)[:externalRowBufSize]
			ioBuf1MPool.Put(bp)
		}
	}
}

func (w *externalRowWriter) closeOffsets() {
	w.releaseBuf()
	if w.direct != nil {
		w.direct.Close()
	}
	w.offsets.Close()
}

func (w *externalRowWriter) setDimLenHint(fn func() int) {
	if w.direct != nil {
		w.direct.dimLenHint = fn
	}
}

func (w *externalRowWriter) flushBuf() error {
	if len(w.buf) == 0 {
		return nil
	}
	want := len(w.buf)
	n, err := w.rawOut.Write(w.buf)
	w.buf = w.buf[:0]
	if err != nil {
		return err
	}
	if n != want {
		return io.ErrShortWrite
	}
	return nil
}

func (w *externalRowWriter) writeDirect(b []byte) error {
	if err := w.flushBuf(); err != nil {
		return err
	}
	n, err := w.rawOut.Write(b)
	w.count += int64(n)
	if err != nil {
		return err
	}
	if n != len(b) {
		return io.ErrShortWrite
	}
	return nil
}

func (w *externalRowWriter) complete(start int64) error {
	if w.count-start > maxExternalRowBytes {
		return fmt.Errorf("第 %d 行超过 128MB 安全上限", w.rows)
	}
	off := RowOffset{Number: w.rows, Start: start, End: w.count}
	if w.direct != nil {
		return w.direct.Append(off)
	}
	return w.offsets.Append(off)
}

func appendUvarintFast(dst []byte, v uint64) []byte {
	if v < 0x80 {
		return append(dst, byte(v))
	}
	return binary.AppendUvarint(dst, v)
}

func appendDenseRowHeader(dst []byte, trimmed int) []byte {
	v := denseTextRowFlag | uint64(trimmed)
	return append(dst, byte(v)|0x80, byte(v>>7)|0x80, byte(v>>14))
}

func appendEncodedTextRowBytes(buf []byte, fields [][]byte, trimmed, count int, dense bool) []byte {
	if dense {
		buf = appendDenseRowHeader(buf, trimmed)
		for col := 0; col < trimmed; col++ {
			s := fields[col]
			if len(s) < 0x80 {
				buf = append(buf, byte(len(s)))
			} else {
				buf = binary.AppendUvarint(buf, uint64(len(s)))
			}
			buf = append(buf, s...)
		}
		return buf
	}
	buf = appendUvarintFast(buf, uint64(count))
	for col := 0; col < trimmed; col++ {
		s := fields[col]
		if len(s) == 0 {
			continue
		}
		buf = appendUvarintFast(buf, uint64(col+1))
		buf = append(buf, 's', 0, 0)
		buf = appendUvarintFast(buf, uint64(len(s)))
		buf = append(buf, s...)
	}
	return buf
}

func (w *externalRowWriter) appendEncodedChunk(encoded []byte, rowLens []uint32, maxCols int, offsetScratch *[]RowOffset) error {
	if len(rowLens) == 0 {
		return nil
	}
	if w.rows+len(rowLens) > maxExternalRows {
		return fmt.Errorf("数据超过 %d 行的索引安全上限，请分批查看", maxExternalRows)
	}
	startOffset := w.count
	if len(encoded) > 0 {
		if len(w.buf)+len(encoded) <= cap(w.buf) {
			w.buf = append(w.buf, encoded...)
			w.count += int64(len(encoded))
		} else if err := w.writeDirect(encoded); err != nil {
			return err
		}
	}
	offs := (*offsetScratch)[:0]
	if cap(offs) < len(rowLens) {
		offs = make([]RowOffset, len(rowLens))
	} else {
		offs = offs[:len(rowLens)]
	}
	cur := startOffset
	rowNum := w.rows
	for i, n := range rowLens {
		rowNum++
		next := cur + int64(n)
		offs[i] = RowOffset{Number: rowNum, Start: cur, End: next}
		cur = next
	}
	*offsetScratch = offs
	w.rows = rowNum
	if maxCols > w.cols {
		w.cols = maxCols
	}
	if w.direct != nil {
		return w.direct.AppendBatch(offs)
	}
	for _, off := range offs {
		if err := w.offsets.Append(off); err != nil {
			return err
		}
	}
	return nil
}

func (w *externalRowWriter) row(fields []string) error {
	if w.rows >= maxExternalRows {
		return fmt.Errorf("数据超过 %d 行的索引安全上限，请分批查看", maxExternalRows)
	}
	if len(fields) > formats.ExcelColumns {
		return fmt.Errorf("第 %d 行有 %d 列，超过当前界面支持的 %d 列", w.rows+1, len(fields), formats.ExcelColumns)
	}
	trimmed := len(fields)
	for trimmed > 0 && fields[trimmed-1] == "" {
		trimmed--
	}
	count := 0
	sumBytes := 0
	for i := 0; i < trimmed; i++ {
		n := len(fields[i])
		if n > 0 {
			if n > maxExternalCell {
				return fmt.Errorf("第 %d 行 %d 列：单元格内容超过 8MB 安全上限", w.rows+1, i+1)
			}
			count++
			sumBytes += n
		}
	}
	dense := count > 0 && trimmed <= count*4
	var maxNeed int
	if dense {
		maxNeed = 3 + trimmed*5 + sumBytes
	} else {
		maxNeed = 3 + count*13 + sumBytes
	}
	start := w.count
	if maxNeed <= cap(w.buf) {
		if len(w.buf)+maxNeed > cap(w.buf) {
			if err := w.flushBuf(); err != nil {
				return err
			}
		}
		rowStart := len(w.buf)
		buf := w.buf
		if dense {
			buf = appendDenseRowHeader(buf, trimmed)
			for col := 0; col < trimmed; col++ {
				s := fields[col]
				if len(s) < 0x80 {
					buf = append(buf, byte(len(s)))
				} else {
					buf = binary.AppendUvarint(buf, uint64(len(s)))
				}
				buf = append(buf, s...)
			}
		} else {
			buf = appendUvarintFast(buf, uint64(count))
			for col := 0; col < trimmed; col++ {
				s := fields[col]
				if len(s) == 0 {
					continue
				}
				buf = appendUvarintFast(buf, uint64(col+1))
				buf = append(buf, 's', 0, 0)
				buf = appendUvarintFast(buf, uint64(len(s)))
				buf = append(buf, s...)
			}
		}
		w.buf = buf
		w.count += int64(len(buf) - rowStart)
	} else {
		// Giant row (> 1 MiB): assemble in scratch and write directly.
		if dense {
			w.scratch = appendDenseRowHeader(w.scratch[:0], trimmed)
			for col := 0; col < trimmed; col++ {
				s := fields[col]
				if len(w.scratch)+len(s)+16 > maxExternalRowBytes {
					return fmt.Errorf("第 %d 行超过 128MB 安全上限", w.rows+1)
				}
				w.scratch = appendUvarintFast(w.scratch, uint64(len(s)))
				w.scratch = append(w.scratch, s...)
			}
		} else {
			w.scratch = appendUvarintFast(w.scratch[:0], uint64(count))
			for col := 0; col < trimmed; col++ {
				s := fields[col]
				if s == "" {
					continue
				}
				if len(w.scratch)+len(s)+32 > maxExternalRowBytes {
					return fmt.Errorf("第 %d 行超过 128MB 安全上限", w.rows+1)
				}
				w.scratch = appendUvarintFast(w.scratch, uint64(col+1))
				w.scratch = append(w.scratch, 's', 0, 0)
				w.scratch = appendUvarintFast(w.scratch, uint64(len(s)))
				w.scratch = append(w.scratch, s...)
			}
		}
		if err := w.writeDirect(w.scratch); err != nil {
			return err
		}
		if cap(w.scratch) > 1<<20 {
			w.scratch = nil
		}
	}
	w.rows++
	w.cols = max(w.cols, len(fields))
	return w.complete(start)
}

func (w *externalRowWriter) rowBytes(fields [][]byte) error {
	if w.rows >= maxExternalRows {
		return fmt.Errorf("数据超过 %d 行的索引安全上限，请分批查看", maxExternalRows)
	}
	if len(fields) > formats.ExcelColumns {
		return fmt.Errorf("第 %d 行有 %d 列，超过当前界面支持的 %d 列", w.rows+1, len(fields), formats.ExcelColumns)
	}
	trimmed := len(fields)
	for trimmed > 0 && len(fields[trimmed-1]) == 0 {
		trimmed--
	}
	count := 0
	sumBytes := 0
	for i := 0; i < trimmed; i++ {
		n := len(fields[i])
		if n > 0 {
			if n > maxExternalCell {
				return fmt.Errorf("第 %d 行 %d 列：单元格内容超过 8MB 安全上限", w.rows+1, i+1)
			}
			count++
			sumBytes += n
		}
	}
	dense := count > 0 && trimmed <= count*4
	var maxNeed int
	if dense {
		maxNeed = 3 + trimmed*5 + sumBytes
	} else {
		maxNeed = 3 + count*13 + sumBytes
	}
	start := w.count
	if maxNeed <= cap(w.buf) {
		if len(w.buf)+maxNeed > cap(w.buf) {
			if err := w.flushBuf(); err != nil {
				return err
			}
		}
		rowStart := len(w.buf)
		buf := appendEncodedTextRowBytes(w.buf, fields, trimmed, count, dense)
		w.buf = buf
		w.count += int64(len(buf) - rowStart)
	} else {
		if dense {
			w.scratch = appendDenseRowHeader(w.scratch[:0], trimmed)
			for col := 0; col < trimmed; col++ {
				s := fields[col]
				if len(w.scratch)+len(s)+16 > maxExternalRowBytes {
					return fmt.Errorf("第 %d 行超过 128MB 安全上限", w.rows+1)
				}
				w.scratch = appendUvarintFast(w.scratch, uint64(len(s)))
				w.scratch = append(w.scratch, s...)
			}
		} else {
			w.scratch = appendUvarintFast(w.scratch[:0], uint64(count))
			for col := 0; col < trimmed; col++ {
				s := fields[col]
				if len(s) == 0 {
					continue
				}
				if len(w.scratch)+len(s)+32 > maxExternalRowBytes {
					return fmt.Errorf("第 %d 行超过 128MB 安全上限", w.rows+1)
				}
				w.scratch = appendUvarintFast(w.scratch, uint64(col+1))
				w.scratch = append(w.scratch, 's', 0, 0)
				w.scratch = appendUvarintFast(w.scratch, uint64(len(s)))
				w.scratch = append(w.scratch, s...)
			}
		}
		if err := w.writeDirect(w.scratch); err != nil {
			return err
		}
		if cap(w.scratch) > 1<<20 {
			w.scratch = nil
		}
	}
	w.rows++
	w.cols = max(w.cols, len(fields))
	return w.complete(start)
}

func (w *externalRowWriter) cells(cells []externalCell, cols int) error {
	return w.cellsWithStyle(cells, cols, 0)
}

func storedExternalCell(c externalCell) bool {
	return c.Raw != "" || len(c.RawBytes) != 0 || c.HasFormula || c.Style != 0 || c.Type == 'S' || c.Type == 't' || c.Type == 'z' || c.Type == '0'
}

func (w *externalRowWriter) cellsWithStyle(cells []externalCell, cols, style int) error {
	if w.rows >= maxExternalRows {
		return fmt.Errorf("数据超过 %d 行的索引安全上限，请分批查看", maxExternalRows)
	}
	rowNum := w.rows + 1
	if cols > formats.ExcelColumns {
		return fmt.Errorf("第 %d 行有 %d 列，超过当前界面支持的 %d 列", rowNum, cols, formats.ExcelColumns)
	}
	count := 0
	maxNeed := 16
	for _, c := range cells {
		if !storedExternalCell(c) {
			continue
		}
		count++
		rawLen := len(c.Raw)
		if rawLen == 0 {
			rawLen = len(c.RawBytes)
		}
		maxNeed += rawLen + len(c.Rich) + 48
		if c.HasFormula {
			maxNeed += len(c.Formula)
		}
	}
	if count > formats.ExcelColumns {
		return fmt.Errorf("第 %d 行非空列数量过大", rowNum)
	}
	header := uint64(count)
	if style != 0 {
		header |= 1 << 15
	}
	useBuf := maxNeed <= cap(w.buf)
	var buf []byte
	rowStart := 0
	if useBuf {
		if len(w.buf)+maxNeed > cap(w.buf) {
			if err := w.flushBuf(); err != nil {
				return err
			}
		}
		rowStart = len(w.buf)
		buf = w.buf
	} else {
		buf = w.scratch[:0]
	}
	buf = appendUvarintFast(buf, header)
	if style != 0 {
		buf = appendUvarintFast(buf, uint64(style))
	}
	prev := 0
	for _, c := range cells {
		if !storedExternalCell(c) {
			continue
		}
		if c.Col <= prev {
			if useBuf {
				w.buf = w.buf[:rowStart]
			}
			return fmt.Errorf("第 %d 行的单元格列位置不递增", rowNum)
		}
		if c.Col <= 0 || c.Col > formats.ExcelColumns {
			if useBuf {
				w.buf = w.buf[:rowStart]
			}
			return fmt.Errorf("第 %d 行：%w", rowNum, errors.New("无效单元格列号"))
		}
		rawLen := len(c.Raw)
		if rawLen == 0 {
			rawLen = len(c.RawBytes)
		}
		if rawLen > maxExternalCell || len(c.Formula) > maxExternalCell {
			if useBuf {
				w.buf = w.buf[:rowStart]
			}
			return fmt.Errorf("第 %d 行：%w", rowNum, fmt.Errorf("单元格内容超过 %d MB 安全上限", maxExternalCell>>20))
		}
		prev = c.Col
		kind := c.Type
		if kind == 0 {
			kind = 's'
		}
		flags := byte(0)
		if c.HasFormula {
			flags |= 1
		}
		if c.CacheMissing {
			flags |= 2
		}
		if len(c.Rich) != 0 {
			flags |= 4
		}
		if c.SharedFormula {
			flags |= 8
		}
		if c.ArrayFormulaMember {
			flags |= 16
		}
		if c.ArrayFormula != nil {
			flags |= 32
		}
		if !useBuf {
			extra := rawLen + len(c.Rich) + 48
			if c.HasFormula {
				extra += len(c.Formula)
			}
			if len(buf)+extra > maxExternalRowBytes {
				return fmt.Errorf("第 %d 行超过 128MB 安全上限", rowNum)
			}
		}
		buf = appendUvarintFast(buf, uint64(c.Col))
		buf = append(buf, kind, flags)
		buf = appendUvarintFast(buf, uint64(c.Style))
		buf = appendUvarintFast(buf, uint64(rawLen))
		if len(c.Raw) != 0 {
			buf = append(buf, c.Raw...)
		} else if len(c.RawBytes) != 0 {
			buf = append(buf, c.RawBytes...)
		}
		if c.HasFormula {
			buf = appendUvarintFast(buf, uint64(len(c.Formula)))
			buf = append(buf, c.Formula...)
		}
		if len(c.Rich) != 0 {
			buf = appendUvarintFast(buf, uint64(len(c.Rich)))
			buf = append(buf, c.Rich...)
		}
		if c.ArrayFormula != nil {
			buf = appendUvarintFast(buf, uint64(c.ArrayFormula.EndRow))
			buf = appendUvarintFast(buf, uint64(c.ArrayFormula.EndCol))
		}
	}
	start := w.count
	if useBuf {
		w.buf = buf
		w.count += int64(len(buf) - rowStart)
	} else {
		w.scratch = buf
		if err := w.writeDirect(buf); err != nil {
			return err
		}
		if cap(w.scratch) > 1<<20 {
			w.scratch = nil
		}
	}
	w.rows++
	if cols > w.cols {
		w.cols = cols
	}
	return w.complete(start)
}
func (w *externalRowWriter) finish() error {
	if err := w.flushBuf(); err != nil {
		w.releaseBuf()
		return err
	}
	w.releaseBuf()
	if w.direct != nil {
		return w.direct.Finish()
	}
	return w.offsets.Finish()
}
func (w *externalRowWriter) dimension() string {
	if w.rows == 0 || w.cols == 0 {
		return "A1"
	}
	return "A1:" + ColumnName(w.cols) + fmt.Sprint(w.rows)
}

// decodeExternalRow accepts a bounded row record and only allocates cells for
// requested columns. The outer row index supplies the original row number.
// MaxRowsForIndex preserves the Excel worksheet ceiling for OOXML while
// allowing external CSV/TXT/SQLite rows to extend beyond it. XLS is BIFF8
// and stays within its own 65,536-row source ceiling.
func MaxRowsForIndex(idx *SheetIndex) int {
	if idx != nil {
		if source, ok := formats.Lookup(idx.SourceFormat); ok {
			return source.MaxRows
		}
	}
	if idx != nil && isExternalRows(idx.XMLPath) {
		return maxExternalRows
	}
	return maxExcelRows
}

var nativeColumnNames = func() [16385]string {
	var names [16385]string
	for col := 1; col < len(names); col++ {
		names[col] = ColumnName(col)
	}
	return names
}()

func (w *Workbook) decodeExternalRow(data []byte, number, first, last int, selected map[int]struct{}, options RowReadOptions) (RowData, error) {
	if w.source != nil && w.source.ods != nil {
		return w.decodeODS(data, number, first, last, selected, options.FormatValue, options.IncludeFormula)
	}
	options = prepareRichRead(options)
	res := RowData{Number: number}
	p := 0
	get := func() (uint64, error) {
		if p >= len(data) {
			return 0, io.ErrUnexpectedEOF
		}
		if b := data[p]; b < 0x80 {
			p++
			return uint64(b), nil
		}
		v, n := binary.Uvarint(data[p:])
		if n <= 0 {
			return 0, errors.New("外部行缓存的整数编码损坏")
		}
		p += n
		return v, nil
	}
	count, err := get()
	if err != nil {
		return res, err
	}
	rowSuffix := ""
	if !options.OmitRef && options.nativeValueQuery == nil {
		rowSuffix = strconv.Itoa(number)
	}
	colFilter := options.colFilter
	if count&denseTextRowFlag != 0 {
		cols := count &^ denseTextRowFlag
		if cols == 0 || cols > formats.ExcelColumns {
			return res, errors.New("外部行缓存列数损坏")
		}
		capacity := min(int(cols), max(0, last-first+1), 32)
		if colFilter != nil {
			capacity = min(capacity, colFilter.count)
		} else if selected != nil {
			capacity = min(capacity, len(selected))
		}
		res.Cells = options.cells(capacity)
		isDB := w.Format == "db-online"
		for col := 1; col <= int(cols); col++ {
			if p >= len(data) {
				return res, io.ErrUnexpectedEOF
			}
			var size uint64
			if b := data[p]; b < 0x80 {
				size = uint64(b)
				p++
			} else {
				v, n := binary.Uvarint(data[p:])
				if n <= 0 {
					return res, errors.New("外部行缓存的整数编码损坏")
				}
				size = v
				p += n
			}
			if size > maxExternalCell || size > uint64(len(data)-p) {
				return res, errors.New("外部行缓存单元格长度损坏")
			}
			rawStart := p
			p += int(size)
			if size == 0 || col < first || col > last {
				continue
			}
			if colFilter != nil {
				if !colFilter.contains(col) {
					continue
				}
			} else if selected != nil {
				if _, ok := selected[col]; !ok {
					continue
				}
			}
			rawBytes := data[rawStart : rawStart+int(size)]
			if options.nativeValueQuery != nil && !options.nativeValueQuery.contains(string(rawBytes)) {
				continue
			}
			raw := internFastBytesState(options.internState, options.stringIntern, rawBytes)
			var ref string
			if !options.OmitRef {
				if rowSuffix == "" {
					rowSuffix = strconv.Itoa(number)
				}
				ref = nativeColumnNames[col] + rowSuffix
			}
			c := CellData{Col: col, Ref: ref, Raw: raw, Display: raw, Type: "inlineStr"}
			if isDB {
				c.SourceType = "string"
			}
			res.Cells = append(res.Cells, c)
		}
		if p != len(data) {
			return res, errors.New("外部行缓存存在多余字节")
		}
		return res, nil
	}
	if count&(1<<15) != 0 && w.Format == "xlsb" {
		count &^= 1 << 15
		style, err := get()
		if err != nil || style >= uint64(len(w.Styles)) {
			return res, errors.New("XLSB 行缓存样式索引无效")
		}
		res.Style = int(style)
	}
	if count > formats.ExcelColumns {
		return res, errors.New("外部行缓存列数损坏")
	}
	capacity := min(int(count), max(0, last-first+1), 32)
	if colFilter != nil {
		capacity = min(capacity, colFilter.count)
	} else if selected != nil {
		capacity = min(capacity, len(selected))
	}
	res.Cells = options.cells(capacity)
	prev := uint64(0)
	for i := uint64(0); i < count; i++ {
		col, err := get()
		if err != nil {
			return res, err
		}
		if col <= prev || col > formats.ExcelColumns {
			return res, errors.New("外部行缓存列号无效")
		}
		prev = col
		if p+2 > len(data) {
			return res, io.ErrUnexpectedEOF
		}
		kind, flags := data[p], data[p+1]
		p += 2
		style, err := get()
		if err != nil {
			return res, err
		}
		if style > 1<<16 {
			return res, errors.New("外部行缓存样式索引无效")
		}
		size, err := get()
		if err != nil {
			return res, err
		}
		if size > maxExternalCell || size > uint64(len(data)-p) {
			return res, errors.New("外部行缓存单元格长度损坏")
		}
		rawStart := p
		p += int(size)
		var formula string
		if flags&1 != 0 {
			fsize, err := get()
			if err != nil {
				return res, err
			}
			if fsize > maxExternalCell || fsize > uint64(len(data)-p) {
				return res, errors.New("外部行缓存公式长度损坏")
			}
			if options.IncludeFormula {
				formula = string(data[p : p+int(fsize)])
			}
			p += int(fsize)
		}
		var richData []byte
		if flags&4 != 0 {
			rsize, err := get()
			if err != nil {
				return res, err
			}
			if w.Format != "xlsb" || rsize < 1 || rsize > 4*formats.MaxCellRichRuns+1 || rsize > uint64(len(data)-p) {
				return res, errors.New("外部行缓存富文本长度无效")
			}
			richData = data[p : p+int(rsize)]
			p += int(rsize)
		}
		var array *CellMerge
		if flags&32 != 0 {
			r, e1 := get()
			c, e2 := get()
			if e1 != nil || e2 != nil || w.Format != "xlsb" || r < uint64(number) || r > formats.ExcelRows || c < col || c > formats.ExcelColumns {
				return res, errors.New("XLSB 行缓存的数组公式范围无效")
			}
			array = &CellMerge{Row: number, Col: int(col), EndRow: int(r), EndCol: int(c)}
		}
		if int(col) < first || int(col) > last {
			continue
		}
		if colFilter != nil {
			if !colFilter.contains(int(col)) {
				continue
			}
		} else if selected != nil {
			if _, ok := selected[int(col)]; !ok {
				continue
			}
		}
		rawBytes := data[rawStart : rawStart+int(size)]
		if kind == 's' && options.nativeValueQuery != nil && !options.nativeValueQuery.contains(string(rawBytes)) {
			continue
		}
		var raw string
		if kind == 's' || kind == 't' || kind == 'S' || kind == 'F' {
			raw = internFastBytesState(options.internState, options.stringIntern, rawBytes)
		} else {
			raw = string(rawBytes)
		}
		suffix := rowSuffix
		if kind == 's' && !options.OmitRef && suffix == "" {
			rowSuffix = strconv.Itoa(number)
			suffix = rowSuffix
		}
		c := w.externalCellValue(suffix, externalCell{Col: int(col), Raw: raw, Style: int(style), Type: kind,
			HasFormula: flags&1 != 0, Formula: formula, CacheMissing: flags&2 != 0, SharedFormula: flags&8 != 0,
			ArrayFormula: array, ArrayFormulaMember: flags&16 != 0}, options.FormatValue)
		if kind != 's' && options.nativeValueQuery != nil {
			if !options.nativeValueQuery.matchesCell(c) {
				continue
			}
			if !options.OmitRef && c.Ref == "" {
				if rowSuffix == "" {
					rowSuffix = strconv.Itoa(number)
				}
				c.Ref = nativeColumnNames[int(col)] + rowSuffix
			}
		}
		if options.RichText && len(richData) != 0 {
			if options.richBudget.admit(len(richData)) {
				c.RichText, err = w.xlsbRichPresentation(raw, richData)
				if err != nil {
					return res, err
				}
			} else {
				c.RichText = &RichText{Notice: "本次读取的富文本超过呈现容量"}
			}
		}
		res.Cells = append(res.Cells, c)
	}
	if p != len(data) {
		return res, errors.New("外部行缓存存在多余字节")
	}
	return res, nil
}

func (w *Workbook) externalCellValue(rowSuffix string, value externalCell, formatValue bool) CellData {
	var ref string
	if rowSuffix != "" {
		ref = nativeColumnNames[value.Col] + rowSuffix
	}
	c := CellData{Col: value.Col, Ref: ref, Raw: value.Raw, Display: value.Raw,
		Style: value.Style, Formula: value.Formula, HasFormula: value.HasFormula, CacheMissing: value.CacheMissing, SharedFormula: value.SharedFormula,
		ArrayFormula: value.ArrayFormula, ArrayFormulaMember: value.ArrayFormulaMember}
	switch value.Type {
	case 'n':
		c.Type = "n"
		if formatValue {
			c.Display = w.formatNumeric(c.Raw, c.Style)
			c.ValueColor = w.numericTextColor(c.Raw, c.Style)
		}
	case 'b':
		c.Type = "b"
		switch c.Raw {
		case "1":
			c.Raw, c.Display = "TRUE", "TRUE"
		case "0":
			c.Raw, c.Display = "FALSE", "FALSE"
		}
	case 'e':
		c.Type = "e"
	case 'z':
	case 'S':
		c.Type = "s"
	case 'F':
		c.Type = "str"
	case '0':
		c.SourceType, c.Display = "null", "[NULL]"
	case 'x':
		c.Type, c.SourceType = "inlineStr", "binary"
	case 'd':
		c.Type, c.SourceType = "d", "date"
	default:
		c.Type = "inlineStr"
		if w.Format == "db-online" {
			c.SourceType = "string"
		}
	}
	return c
}
func (w *Workbook) readExternalRow(f *os.File, idx *SheetIndex, rowIndex, first, last int, selected map[int]struct{}, options RowReadOptions, reuse *[]byte) (RowData, error) {
	if rowIndex < 0 || rowIndex >= idx.RowCount() {
		return RowData{}, errors.New("行索引超出范围")
	}
	off := idx.RowAt(rowIndex)
	length := off.End - off.Start
	if length <= 0 || length > maxExternalRowBytes || length > idx.XMLSize {
		return RowData{}, errors.New("外部行缓存偏移量无效")
	}
	if int64(cap(*reuse)) < length {
		*reuse = make([]byte, length)
	}
	b := (*reuse)[:int(length)]
	if _, err := f.ReadAt(b, off.Start); err != nil {
		return RowData{}, err
	}
	return w.decodeExternalRow(b, off.Number, first, last, selected, options)
}
func isExternalRows(path string) bool { return strings.HasSuffix(path, ".rows") }
