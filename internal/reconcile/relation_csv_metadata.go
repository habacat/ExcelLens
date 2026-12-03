package reconcile

import (
	"encoding/json"
	"strings"
	"unicode/utf8"

	"excellens/internal/formats"
)

const jsonHexDigits = "0123456789abcdef"

// jsonInvalidUTF8Repl matches the active Go encoding/json replacement bytes
// for invalid UTF-8 (3-byte U+FFFD in jsonv2, 6-byte \ufffd in legacy jsonv1).
var jsonInvalidUTF8Repl = func() string {
	b, _ := json.Marshal("\xff")
	return string(b[1 : len(b)-1])
}()

// appendJSONString encodes s identically to encoding/json.Marshal(s),
// including HTML escaping of <, >, &, control characters, \u2028/\u2029, and
// invalid UTF-8 replacement.
func appendJSONString(dst []byte, s string) []byte {
	dst = append(dst, '"')
	start := 0
	for i := 0; i < len(s); {
		b := s[i]
		if b < utf8.RuneSelf {
			if b >= 0x20 && b != '\\' && b != '"' && b != '<' && b != '>' && b != '&' {
				i++
				continue
			}
			if i > start {
				dst = append(dst, s[start:i]...)
			}
			switch b {
			case '\\':
				dst = append(dst, '\\', '\\')
			case '"':
				dst = append(dst, '\\', '"')
			case '\b':
				dst = append(dst, '\\', 'b')
			case '\f':
				dst = append(dst, '\\', 'f')
			case '\n':
				dst = append(dst, '\\', 'n')
			case '\r':
				dst = append(dst, '\\', 'r')
			case '\t':
				dst = append(dst, '\\', 't')
			default:
				dst = append(dst, '\\', 'u', '0', '0', jsonHexDigits[b>>4], jsonHexDigits[b&0xF])
			}
			i++
			start = i
			continue
		}
		c, size := utf8.DecodeRuneInString(s[i:])
		if c == utf8.RuneError && size == 1 {
			if i > start {
				dst = append(dst, s[start:i]...)
			}
			dst = append(dst, jsonInvalidUTF8Repl...)
			i++
			start = i
			continue
		}
		if c == '\u2028' || c == '\u2029' {
			if i > start {
				dst = append(dst, s[start:i]...)
			}
			dst = append(dst, '\\', 'u', '2', '0', '2', jsonHexDigits[c&0xF])
			i += size
			start = i
			continue
		}
		i += size
	}
	if start < len(s) {
		dst = append(dst, s[start:]...)
	}
	return append(dst, '"')
}

func appendJSONStringSlice(dst []byte, items []string) []byte {
	if items == nil {
		return append(dst, "null"...)
	}
	dst = append(dst, '[')
	for i, item := range items {
		if i > 0 {
			dst = append(dst, ',')
		}
		dst = appendJSONString(dst, item)
	}
	return append(dst, ']')
}

type relationCSVCellState struct {
	kind, state string
	flags       byte
}

func relationCSVState(v Value) relationCSVCellState {
	var flags byte
	if v.Exists {
		flags |= 1
	}
	if v.MissingCache {
		flags |= 2
	}
	if v.TypeMissing {
		flags |= 4
	}
	if v.Truncated {
		flags |= 8
	}
	return relationCSVCellState{v.Type, v.Uncertain, flags}
}

type relationCSVStateEncoding struct {
	cells   []relationCSVCellState
	encoded [6]string
}

type relationCSVStateCache struct {
	entries map[uint64]*relationCSVStateEncoding
	bytes   int
	vals    []relationCSVCellState
	scratch []byte
}

// The signature is only an index. Full ordered state equality is required on
// a hit; a collision bypasses admission and cannot substitute another state.
func relationCSVStateHash(record *Record, columns []int) uint64 {
	h := uint64(14695981039346656037)
	text := func(s string) {
		h = (h ^ uint64(len(s))) * 1099511628211
		for i := 0; i < len(s); i++ {
			h = (h ^ uint64(s[i])) * 1099511628211
		}
	}
	for _, column := range columns {
		v := record.Values[column]
		text(v.Type)
		text(v.Uncertain)
		h = (h ^ uint64(relationCSVState(v).flags)) * 1099511628211
	}
	return h
}

func (entry *relationCSVStateEncoding) matches(record *Record, columns []int) bool {
	if len(entry.cells) != len(columns) {
		return false
	}
	for i, column := range columns {
		if entry.cells[i] != relationCSVState(record.Values[column]) {
			return false
		}
	}
	return true
}

func appendJSONBoolFlags(dst []byte, vals []relationCSVCellState, mask byte) []byte {
	dst = append(dst, '[')
	for i, v := range vals {
		if i > 0 {
			dst = append(dst, ',')
		}
		if v.flags&mask != 0 {
			dst = append(dst, "true"...)
		} else {
			dst = append(dst, "false"...)
		}
	}
	return append(dst, ']')
}

func (cache *relationCSVStateCache) encode(record *Record, columns []int) [6]string {
	signature := relationCSVStateHash(record, columns)
	if entry := cache.entries[signature]; entry != nil && entry.matches(record, columns) {
		return entry.encoded
	}
	n := len(columns)
	if cap(cache.vals) < n {
		cache.vals = make([]relationCSVCellState, n)
	}
	vals := cache.vals[:n]
	defer clear(vals)

	retained := 256 + n*64
	for i, column := range columns {
		v := record.Values[column]
		vals[i] = relationCSVState(v)
		retained += len(v.Type) + len(v.Uncertain)
	}

	buf := cache.scratch[:0]
	var offsets [6]int

	// 0: kinds ([]string)
	buf = append(buf, '[')
	for i, v := range vals {
		if i > 0 {
			buf = append(buf, ',')
		}
		buf = appendJSONString(buf, v.kind)
	}
	buf = append(buf, ']')
	offsets[0] = len(buf)

	// 1..4: exists, missing, typeMissing, truncated ([]bool)
	buf = appendJSONBoolFlags(buf, vals, 1)
	offsets[1] = len(buf)
	buf = appendJSONBoolFlags(buf, vals, 2)
	offsets[2] = len(buf)
	buf = appendJSONBoolFlags(buf, vals, 4)
	offsets[3] = len(buf)
	buf = appendJSONBoolFlags(buf, vals, 8)
	offsets[4] = len(buf)

	// 5: states ([]string)
	buf = append(buf, '[')
	for i, v := range vals {
		if i > 0 {
			buf = append(buf, ',')
		}
		buf = appendJSONString(buf, v.state)
	}
	buf = append(buf, ']')
	offsets[5] = len(buf)

	retained += len(buf)
	joined := string(buf)
	if cap(buf) <= 64<<10 {
		cache.scratch = buf[:0]
	} else {
		cache.scratch = nil
	}
	encoded := [6]string{
		joined[0:offsets[0]],
		joined[offsets[0]:offsets[1]],
		joined[offsets[1]:offsets[2]],
		joined[offsets[2]:offsets[3]],
		joined[offsets[3]:offsets[4]],
		joined[offsets[4]:offsets[5]],
	}

	if len(cache.entries) < formats.RelationCSVCacheEntries && retained <= formats.RelationCSVCacheBytes-cache.bytes && cache.entries[signature] == nil {
		if cache.entries == nil {
			cache.entries = make(map[uint64]*relationCSVStateEncoding)
		}
		entry := &relationCSVStateEncoding{cells: make([]relationCSVCellState, n), encoded: encoded}
		for i, v := range vals {
			// Bound retained backing storage as well as visible string lengths.
			v.kind, v.state = strings.Clone(v.kind), strings.Clone(v.state)
			entry.cells[i] = v
		}
		cache.entries[signature] = entry
		cache.bytes += retained
	}
	return encoded
}
