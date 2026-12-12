package workbook

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strings"
)

// One stable ID carries the raw and EqualFold keys. This lets a saved checklist
// switch between exact and ordinary matching without retaining the menu, the
// workbook, or an ephemeral server token. Literal strings never double as IDs.
type filterKey [16]byte

func valueKey(value string) filterKey {
	sum := sha256.Sum256([]byte(value))
	return filterKey(sum[:16])
}

const valueIDLength = 43 // raw URL base64 of two 128-bit keys

func filterValueID(value string) string {
	// Keep short labels inspectable. Count escapes too, including control
	// characters and the HTML escapes used by durable task JSON.
	if len(value) <= valueIDLength {
		if len(value) <= valueIDLength/6 || strings.IndexFunc(value, func(r rune) bool {
			return r < ' ' || r == '"' || r == '\\' || r == '<' || r == '>' || r == '&' || r == '\u2028' || r == '\u2029'
		}) < 0 {
			return ""
		}
		encoded, _ := json.Marshal(value)
		if len(encoded) <= valueIDLength+2 {
			return ""
		}
	}
	// Reuse one scratch copy for the common ASCII case. For non-ASCII
	// values the canonical Excel simple-fold implementation owns the mapping.
	data := []byte(value)
	raw := sha256.Sum256(data)
	folded := raw
	changed, ascii := false, true
	for i, c := range data {
		if c >= 128 {
			ascii = false
			break
		}
		if c >= 'a' && c <= 'z' {
			data[i] = c - ('a' - 'A')
			changed = true
		}
	}
	if ascii {
		if changed {
			folded = sha256.Sum256(data)
		}
	} else if key := filterFoldKey(value); key != value {
		folded = sha256.Sum256([]byte(key))
	}
	var id [32]byte
	copy(id[:16], raw[:16])
	copy(id[16:], folded[:16])
	return base64.RawURLEncoding.EncodeToString(id[:])
}

func parseFilterKey(id string, exact bool) (filterKey, bool) {
	var buf [32]byte
	if len(id) != valueIDLength {
		return filterKey{}, false
	}
	n, err := base64.RawURLEncoding.Strict().Decode(buf[:], []byte(id))
	if err != nil || n != len(buf) {
		return filterKey{}, false
	}
	if exact {
		return filterKey(buf[:16]), true
	}
	return filterKey(buf[16:]), true
}

func (rule *compiledFilterRule) matchesID(value string) bool {
	if rule.Operator == "in" {
		value = filterFoldKey(value)
	}
	_, ok := rule.keys[valueKey(value)]
	return ok
}
