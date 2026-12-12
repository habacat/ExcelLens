package searchresults

import (
	"encoding/json"
	"math"
	"unicode/utf8"

	"excellens/internal/searchtext"
)

// Fields borrow the current frame or the unescape buffer. No slice outlives
// decode; materialize strings only for hits that the caller will actually see.
type hitFields struct {
	sheet, ref, formula, value []byte
	row, col                   int
}

type hitDecoder struct {
	sheet     string
	query     searchtext.Query
	minBytes  int
	lastSheet string
	scratch   []byte
}

func (d *hitDecoder) decode(raw []byte) (Hit, bool, error) {
	d.scratch = d.scratch[:0]
	var f hitFields
	ok := f.parse(raw, &d.scratch)
	if cap(d.scratch) > appendBufMaxReuse {
		d.scratch = nil
	}
	q := &d.query
	if !ok {
		// Other key orders, Unicode escapes and old records use the reference
		// decoder. A miss must never suppress a malformed record error.
		var h Hit
		if err := json.Unmarshal(raw, &h); err != nil {
			return Hit{}, false, err
		}
		match := (d.sheet == "" || h.Sheet == d.sheet) &&
			(q.Needle() == "" || q.Contains(h.Sheet) || q.Contains(h.Ref) || q.Contains(h.Formula) || q.Contains(h.Value))
		return h, match, nil
	}
	if d.sheet != "" && string(f.sheet) != d.sheet {
		return Hit{}, false, nil
	}
	if q.Needle() != "" && !d.matches(f.value) && !d.matches(f.formula) &&
		!d.matches(f.ref) && !d.matches(f.sheet) {
		return Hit{}, false, nil
	}
	if string(f.sheet) != d.lastSheet {
		d.lastSheet = string(f.sheet)
	}
	return Hit{Sheet: d.lastSheet, Ref: string(f.ref), Row: f.row, Col: f.col,
		Formula: string(f.formula), Value: string(f.value)}, true, nil
}

func (d *hitDecoder) matches(field []byte) bool {
	return len(field) >= d.minBytes && d.query.ContainsBytes(field)
}

func hasKey(data []byte, key string) bool {
	return len(data) >= len(key) && string(data[:len(key)]) == key
}

// Only recognize the exact compact layout written by Store.Append.
func (f *hitFields) parse(data []byte, scratch *[]byte) bool {
	if len(data) < 2 || data[0] != '{' || data[len(data)-1] != '}' {
		return false
	}
	i := 1
	var ok bool
	if hasKey(data[i:], `"sheet":`) {
		f.sheet, i, ok = parseJSONString(data, i+len(`"sheet":`), scratch)
		if !ok || i >= len(data) || data[i] != ',' {
			return false
		}
		i++
	}
	if !hasKey(data[i:], `"ref":`) {
		return false
	}
	f.ref, i, ok = parseJSONString(data, i+len(`"ref":`), scratch)
	if !ok || !hasKey(data[i:], `,"row":`) {
		return false
	}
	f.row, i, ok = parseJSONInt(data, i+len(`,"row":`))
	if !ok || !hasKey(data[i:], `,"col":`) {
		return false
	}
	f.col, i, ok = parseJSONInt(data, i+len(`,"col":`))
	if !ok {
		return false
	}
	if hasKey(data[i:], `,"formula":`) {
		f.formula, i, ok = parseJSONString(data, i+len(`,"formula":`), scratch)
		if !ok {
			return false
		}
	}
	if hasKey(data[i:], `,"value":`) {
		f.value, i, ok = parseJSONString(data, i+len(`,"value":`), scratch)
		if !ok {
			return false
		}
	}
	return i == len(data)-1
}

// One classification per byte on the common unescaped ASCII path. Stop at
// non-ASCII as well: the general path validates the complete UTF-8 field.
var plainJSONByte = func() [256]bool {
	var plain [256]bool
	for i := 0x20; i < utf8.RuneSelf; i++ {
		plain[i] = i != '"' && i != '\\'
	}
	return plain
}()

func parseJSONString(data []byte, start int, scratch *[]byte) ([]byte, int, bool) {
	n := len(data)
	if start >= n || data[start] != '"' {
		return nil, 0, false
	}
	i := start + 1
	for i < n && plainJSONByte[data[i]] {
		i++
	}
	if i < n && data[i] == '"' {
		return data[start+1 : i], i + 1, true
	}
	var seen byte
	for i < n {
		b := data[i]
		if b == '"' {
			raw := data[start+1 : i]
			if seen >= utf8.RuneSelf && !utf8.Valid(raw) {
				return nil, 0, false
			}
			return raw, i + 1, true
		}
		if b == '\\' {
			break
		}
		if b < 0x20 {
			return nil, 0, false
		}
		seen |= b
		i++
	}
	if i >= n {
		return nil, 0, false
	}
	offset := len(*scratch)
	buf := *scratch
	buf = append(buf, data[start+1:i]...)
	for i < n {
		b := data[i]
		if b == '"' {
			if seen >= utf8.RuneSelf && !utf8.Valid(buf[offset:]) {
				return nil, 0, false
			}
			*scratch = buf
			return buf[offset:], i + 1, true
		}
		if b == '\\' {
			i++
			if i >= n {
				return nil, 0, false
			}
			switch data[i] {
			case '"', '\\', '/':
				buf = append(buf, data[i])
			case 'b':
				buf = append(buf, '\b')
			case 'f':
				buf = append(buf, '\f')
			case 'n':
				buf = append(buf, '\n')
			case 'r':
				buf = append(buf, '\r')
			case 't':
				buf = append(buf, '\t')
			default:
				// Delegate \uXXXX (including surrogate pairs) and invalid escapes to encoding/json.
				return nil, 0, false
			}
			i++
			continue
		}
		if b < 0x20 {
			return nil, 0, false
		}
		seen |= b
		buf = append(buf, b)
		i++
	}
	return nil, 0, false
}

func parseJSONInt(data []byte, start int) (int, int, bool) {
	n := len(data)
	if start >= n {
		return 0, 0, false
	}
	i := start
	neg := false
	if data[i] == '-' {
		neg = true
		i++
		if i >= n {
			return 0, 0, false
		}
	}
	c0 := data[i]
	if c0 < '0' || c0 > '9' {
		return 0, 0, false
	}
	if c0 == '0' {
		i++
		if i < n && data[i] >= '0' && data[i] <= '9' {
			return 0, 0, false // leading zero invalid in JSON
		}
		if i < n && data[i] != ',' && data[i] != '}' {
			return 0, 0, false
		}
		return 0, i, true
	}
	// Positive sheet coordinates dominate. Nine digits always fit an int,
	// including on 32-bit platforms. Longer numbers take the checked path.
	if !neg {
		v := 0
		for i < n && i-start < 9 && data[i] >= '0' && data[i] <= '9' {
			v = v*10 + int(data[i]-'0')
			i++
		}
		if i < n && (data[i] == ',' || data[i] == '}') {
			return v, i, true
		}
		i = start
	}
	var limit uint64 = math.MaxInt
	if neg {
		limit = uint64(math.MaxInt) + 1
	}
	var v uint64
	for i < n {
		c := data[i]
		if c < '0' || c > '9' {
			break
		}
		d := uint64(c - '0')
		if v > (limit-d)/10 {
			return 0, 0, false
		}
		v = v*10 + d
		i++
	}
	if i < n && data[i] != ',' && data[i] != '}' {
		return 0, 0, false
	}
	if neg {
		if v == uint64(math.MaxInt)+1 {
			return math.MinInt, i, true
		}
		return -int(v), i, true
	}
	return int(v), i, true
}
