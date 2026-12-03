package reconcile

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"unicode"
	"unicode/utf8"

	"excellens/internal/formats"
)

const (
	csvBufioSize   = 64 << 10
	csvLineInitCap = 4 << 10
	csvLineMaxCap  = 256 << 10
)

// fastCSVWriter writes RFC 4180 CSV records with byte-for-byte parity to Go's
// encoding/csv.Writer (Comma=',', UseCRLF=false) over a 64 KiB bufio.Writer.
type fastCSVWriter struct {
	out *bufio.Writer
	buf []byte
}

func newFastCSVWriter(dst io.Writer) fastCSVWriter {
	return fastCSVWriter{
		out: bufio.NewWriterSize(dst, csvBufioSize),
		buf: make([]byte, 0, csvLineInitCap),
	}
}

func appendCSVField(dst []byte, field string) []byte {
	if field == "" {
		return dst
	}
	needsQuote := field == `\.`
	if !needsQuote {
		c0 := field[0]
		if c0 == ' ' || (c0 >= '\t' && c0 <= '\r') {
			needsQuote = true
		} else if c0 >= utf8.RuneSelf {
			r1, _ := utf8.DecodeRuneInString(field)
			needsQuote = unicode.IsSpace(r1)
		}
	}
	if !needsQuote {
		for i := 0; i < len(field); i++ {
			c := field[i]
			if c == ',' || c == '"' || c == '\r' || c == '\n' {
				needsQuote = true
				break
			}
		}
	}
	if !needsQuote {
		return append(dst, field...)
	}
	dst = append(dst, '"')
	start := 0
	for i := 0; i < len(field); i++ {
		if field[i] == '"' {
			dst = append(dst, field[start:i]...)
			dst = append(dst, '"', '"')
			start = i + 1
		}
	}
	dst = append(dst, field[start:]...)
	return append(dst, '"')
}

func (w *fastCSVWriter) Write(record []string) error {
	buf := w.buf[:0]
	for i, field := range record {
		if i > 0 {
			buf = append(buf, ',')
		}
		buf = appendCSVField(buf, field)
	}
	buf = append(buf, '\n')
	_, err := w.out.Write(buf)
	if cap(buf) <= csvLineMaxCap {
		w.buf = buf[:0]
	} else {
		w.buf = nil
	}
	return err
}

func (w *fastCSVWriter) flushBuf(buf []byte) error {
	buf = append(buf, '\n')
	_, err := w.out.Write(buf)
	if cap(buf) <= csvLineMaxCap {
		w.buf = buf[:0]
	} else {
		w.buf = nil
	}
	return err
}

func (w *fastCSVWriter) Flush() error {
	return w.out.Flush()
}

// RelationCSVWriter writes one complete relation record per CSV row. Values
// remain ordinary columns; aligned JSON arrays retain original source columns,
// types, existence and uncertainty without multiplying the result rows.
type RelationCSVWriter struct {
	out          fastCSVWriter
	query        RelationQuery
	sources      [2]SourceInfo
	protect      func(string) string
	row          []string
	columns      [2]string
	sourcePrefix [2][]byte
	columnsCSV   [2][]byte
	absentTail   [2][]byte
	states       relationCSVStateCache
	Rows         int64
}

func NewRelationCSVWriter(dst io.Writer, relation *Relation, protect func(string) string) (*RelationCSVWriter, error) {
	if dst == nil || relation == nil {
		return nil, errors.New("关联CSV缺少输出器或已完成预检")
	}
	w := &RelationCSVWriter{out: newFastCSVWriter(dst), query: relation.Query(), sources: relation.Sources(), protect: protect}
	header := []string{"结果序号", "关联状态", "原因", "右侧匹配数"}
	for side, columns := range [][]int{w.query.LeftColumns, w.query.RightColumns} {
		encoded, _ := json.Marshal(columns)
		w.columns[side] = string(encoded)
		label := "左"
		if side == 1 {
			label = "右"
		}
		for _, name := range []string{"文件", "来源身份", "来源指纹", "快照", "工作表", "源行", "记录存在", "源列(JSON)", "读取类型(JSON)", "单元格存在(JSON)", "缺少缓存(JSON)", "类型未保留(JSON)", "原文截断(JSON)", "读取状态(JSON)"} {
			header = append(header, label+name)
		}
		for _, column := range columns {
			name := label + " " + fieldName(w.sources[side], column)
			if protect != nil {
				name += "（文本保护）"
			}
			header = append(header, name)
		}
		if protect == nil {
			info := w.sources[side]
			var prefix []byte
			for _, field := range [5]string{info.Name, info.ID, info.Fingerprint, info.Stamp, info.Sheet} {
				prefix = append(prefix, ',')
				prefix = appendCSVField(prefix, field)
			}
			w.sourcePrefix[side] = prefix
			w.columnsCSV[side] = appendCSVField([]byte{','}, w.columns[side])
			absent := make([]byte, 0, 16+len(columns))
			absent = append(absent, ",,false,,,,,,,"...)
			for range columns {
				absent = append(absent, ',')
			}
			w.absentTail[side] = absent
		}
	}
	if err := w.out.Write(header); err != nil {
		return nil, err
	}
	w.row = make([]string, len(header))
	return w, nil
}

func (w *RelationCSVWriter) Write(row RelationRow) error {
	if row.Sequence != w.Rows+1 || row.Sequence > formats.RelationOutputRows || row.Left == nil && row.Right == nil {
		return errors.New("关联CSV记录序号或来源无效")
	}
	var status string
	switch row.Status {
	case "matched":
		status = "已匹配"
	case "unmatched":
		status = "未匹配"
	case "invalid_key":
		status = "无效关联键"
	default:
		return errors.New("关联CSV记录状态无效")
	}
	if w.protect == nil {
		return w.writeDirect(row, status)
	}
	// Synchronous write. Reuse only our string slots and release every
	// borrowed value on success or failure before returning.
	defer clear(w.row)
	out := append(w.row[:0], strconv.FormatInt(row.Sequence, 10), status, row.Reason, strconv.FormatInt(row.RightMatches, 10))
	for side, record := range [2]*Record{row.Left, row.Right} {
		info, columns := w.sources[side], w.query.LeftColumns
		if side == 1 {
			columns = w.query.RightColumns
		}
		out = append(out, info.Name, info.ID, info.Fingerprint, info.Stamp, info.Sheet)
		if record == nil {
			out = append(out, "", "false", "", "", "", "", "", "", "")
			for range columns {
				out = append(out, "")
			}
			continue
		}
		if record.Number < 1 || record.Number > formats.ExternalRows {
			return errors.New("关联CSV源行号无效")
		}
		state := w.states.encode(record, columns)
		out = append(out, strconv.Itoa(record.Number), "true", w.columns[side])
		out = append(out, state[:]...)
		for _, column := range columns {
			out = append(out, record.Values[column].Raw)
		}
	}
	for i, value := range out {
		out[i] = w.protect(value)
	}
	if err := w.out.Write(out); err != nil {
		return err
	}
	w.Rows++
	return nil
}

func (w *RelationCSVWriter) writeDirect(row RelationRow, status string) error {
	if row.Left != nil && (row.Left.Number < 1 || row.Left.Number > formats.ExternalRows) {
		return errors.New("关联CSV源行号无效")
	}
	if row.Right != nil && (row.Right.Number < 1 || row.Right.Number > formats.ExternalRows) {
		return errors.New("关联CSV源行号无效")
	}
	buf := w.out.buf[:0]
	buf = strconv.AppendInt(buf, row.Sequence, 10)
	buf = append(buf, ',')
	buf = append(buf, status...)
	buf = append(buf, ',')
	buf = appendCSVField(buf, row.Reason)
	buf = append(buf, ',')
	buf = strconv.AppendInt(buf, row.RightMatches, 10)
	records := [2]*Record{row.Left, row.Right}
	for side, record := range records {
		buf = append(buf, w.sourcePrefix[side]...)
		if record == nil {
			buf = append(buf, w.absentTail[side]...)
			continue
		}
		columns := w.query.LeftColumns
		if side == 1 {
			columns = w.query.RightColumns
		}
		state := w.states.encode(record, columns)
		buf = append(buf, ',')
		buf = strconv.AppendInt(buf, int64(record.Number), 10)
		buf = append(buf, ",true"...)
		buf = append(buf, w.columnsCSV[side]...)
		for i := range state {
			buf = append(buf, ',')
			buf = appendCSVField(buf, state[i])
		}
		for _, column := range columns {
			buf = append(buf, ',')
			buf = appendCSVField(buf, record.Values[column].Raw)
		}
	}
	if err := w.out.flushBuf(buf); err != nil {
		return err
	}
	w.Rows++
	return nil
}

func (w *RelationCSVWriter) Flush() error { return w.out.Flush() }
