package conditional

import (
	"strings"

	"excellens/internal/excelformula"
	"excellens/internal/formats"
)

// FrequencyCache belongs to one evaluator and its fixed source range resolver.
// Only completed counts are reused, never a partial result after a failed read.
type FrequencyCache struct {
	groups map[int]*valueFrequencies
	bytes  int
}

type valueFrequencies struct {
	counts map[string]int
	texts  []string // Wildcard criteria match the original text, including numeric text.
}

// A wildcard is a predicate over many different keys and cannot be answered
// by a single disk lookup. Empty text shares the true-blank bucket.
func FrequencyLookupKey(v EvalValue) (string, bool) {
	if v.Kind == "text" && hasWildcardChar(v.Text) {
		return "", false
	}
	return frequencyKey(v), true
}

func (c *FrequencyCache) Match(e *Engine, group int, areas []Area, unique bool) (bool, string, error) {
	v, notice := e.CurrentValue()
	if notice != "" || v.Kind == "blank" {
		return false, notice, nil
	}
	f := c.groups[group]
	if f == nil {
		table, size, notice, err := e.readFrequencies(areas)
		if notice != "" || err != nil {
			return false, notice, err
		}
		f = table
		// Direct Evaluate callers can supply a different cell resolver on each call.
		if e.RangeResolver != nil && len(c.groups) < formats.ConditionalRangeCacheEntries && size <= formats.ConditionalDependencyCacheBytes-c.bytes {
			if c.groups == nil {
				c.groups = make(map[int]*valueFrequencies)
			}
			c.groups[group] = f
			c.bytes += size
		}
	}
	n := 0
	if v.Kind == "text" && hasWildcardChar(v.Text) {
		pattern := excelformula.Wildcard(v.Text, true)
		for _, text := range f.texts {
			if !e.Spend(1 + len(text)) {
				return false, WorkNotice, nil
			}
			pos, complete := e.WildcardPosition(pattern, []rune(text), false)
			if !complete {
				return false, WorkNotice, nil
			}
			if pos >= 0 {
				n++
				if n > 1 {
					break
				}
			}
		}
	} else {
		n = f.counts[frequencyKey(v)]
	}
	// An escaped wildcard can match zero entries, including its own source.
	return unique && n == 1 || !unique && n > 1, "", nil
}

func (e *Engine) readFrequencies(areas []Area) (*valueFrequencies, int, string, error) {
	f := &valueFrequencies{counts: make(map[string]int)}
	size := 128
	hasBlank, notice, err := e.visitAreas(areas, func(v EvalValue) string {
		if v.Kind == "text" {
			f.texts = append(f.texts, v.Text)
			size += 32 + len(v.Text)
		}
		key := frequencyKey(v)
		if f.counts[key] == 0 {
			size += 80 + len(key)
		}
		f.counts[key]++
		return ""
	})
	if notice != "" || err != nil {
		return nil, 0, notice, err
	}
	// Excel skips true blanks as targets. An empty text result can still
	// match them, and one such blank suffices to prove a duplicate.
	if hasBlank {
		f.counts[groupKey(BlankValue())]++
	}
	return f, size, "", nil
}

// In a duplicate rule, comparisons and boolean-looking strings remain text.
// Normalization changes the comparison key only, never the source value.
func frequencyKey(v EvalValue) string {
	if v.Kind != "text" || !maybeNumericText(v.Text) || !strings.ContainsAny(v.Text, "%,") {
		return groupKey(v)
	}
	s, percent := strings.CutSuffix(strings.TrimSpace(v.Text), "%")
	if strings.Contains(s, ",") {
		integer, fraction, _ := strings.Cut(s, ".")
		if integer != "" && (integer[0] == '+' || integer[0] == '-') {
			integer = integer[1:]
		}
		first, rest, _ := strings.Cut(integer, ",")
		if len(first) < 1 || len(first) > 3 || strings.Trim(first, "0123456789") != "" || strings.Contains(fraction, ",") {
			return typedKey(v)
		}
		for part := range strings.SplitSeq(rest, ",") {
			if len(part) != 3 || strings.Trim(part, "0123456789") != "" {
				return typedKey(v)
			}
		}
		s = strings.ReplaceAll(s, ",", "")
	}
	d, ok := ParseDecimal(s)
	if !ok {
		return typedKey(v)
	}
	if percent && d.Digits != "0" {
		d.Exponent -= 2
	}
	return typedKey(NumberValue(d))
}
