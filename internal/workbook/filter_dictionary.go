package workbook

import (
	"context"
	"math/bits"
)

// Each code has one display value. Missing and present empty cells both use
// code zero and agree for these text predicates. Numeric comparisons also
// depend on the source type and continue to use the ordinary cell evaluator.
type dictionaryFilter struct {
	codes   []uint32
	allowed []byte
}

func (s *filterScanner) dictionaryFilters(ctx context.Context, remaining int) ([]dictionaryFilter, error) {
	if len(s.prepared) == 0 || !s.rulesCached || remaining < 64 {
		return nil, nil
	}
	for ri := range s.prepared {
		rule := &s.prepared[ri]
		view := s.views[rule.slot]
		if view == nil || view.codes == nil || len(view.dictionary) > remaining/8 && (rule.keys == nil || view.optionIDs == nil) {
			return nil, nil
		}
		switch rule.Operator {
		case "equals", "notEquals":
			if rule.hasNumeric {
				return nil, nil
			}
		case "in", "inExact", "blank", "notBlank", "contains", "notContains", "startsWith", "endsWith":
		default:
			return nil, nil
		}
	}
	filters := make([]dictionaryFilter, 0, len(s.prepared))
	for ri := range s.prepared {
		rule := &s.prepared[ri]
		view := s.views[rule.slot]
		f := dictionaryFilter{codes: view.codes, allowed: make([]byte, len(view.dictionary))}
		for code, value := range view.dictionary {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if rule.keys != nil && view.optionIDs != nil && view.optionIDs[code] != "" {
				key, _ := parseFilterKey(view.optionIDs[code], rule.Operator == "inExact")
				if _, ok := rule.keys[key]; ok {
					f.allowed[code] = 1
					continue
				}
				// A literal can fold to the same key even across byte lengths.
				if rule.Operator == "inExact" {
					_, ok := rule.allowedExact[value]
					if ok {
						f.allowed[code] = 1
					}
				} else if len(rule.allowedExact) > 0 && matchInFoldStr(value, rule.allowedExact, rule.allowed) {
					f.allowed[code] = 1
				}
				continue
			}
			if rule.matches(CellData{Display: value, Type: "s"}, true) {
				f.allowed[code] = 1
			}
		}
		filters = append(filters, f)
	}
	return filters, nil
}

// Evaluate up to 64 source positions per contiguous column pass. The tail
// is bounded by end. Checkpoints and the output order still advance by row.
func dictionaryBlockMask(filters []dictionaryFilter, start, end int) uint64 {
	n := end - start
	if len(filters) == 0 || n <= 0 {
		return 0
	}
	var mask uint64
	f0 := filters[0]
	codes0 := f0.codes[start:end]
	allowed0 := f0.allowed
	if n == 64 {
		_ = codes0[63]
		for i := 0; i < 64; i += 8 {
			w := uint64(allowed0[codes0[i]]) |
				uint64(allowed0[codes0[i+1]])<<1 |
				uint64(allowed0[codes0[i+2]])<<2 |
				uint64(allowed0[codes0[i+3]])<<3 |
				uint64(allowed0[codes0[i+4]])<<4 |
				uint64(allowed0[codes0[i+5]])<<5 |
				uint64(allowed0[codes0[i+6]])<<6 |
				uint64(allowed0[codes0[i+7]])<<7
			mask |= w << uint(i)
		}
	} else {
		for i, code := range codes0 {
			mask |= uint64(allowed0[code]) << uint(i)
		}
	}
	if mask == 0 || len(filters) == 1 {
		return mask
	}
	for _, f := range filters[1:] {
		codes := f.codes[start:end]
		allowed := f.allowed
		if bits.OnesCount64(mask) <= 16 {
			var next uint64
			for m := mask; m != 0; m &= m - 1 {
				bit := bits.TrailingZeros64(m)
				if allowed[codes[bit]] != 0 {
					next |= uint64(1) << uint(bit)
				}
			}
			mask = next
		} else if n == 64 {
			var word uint64
			_ = codes[63]
			for i := 0; i < 64; i += 8 {
				w := uint64(allowed[codes[i]]) |
					uint64(allowed[codes[i+1]])<<1 |
					uint64(allowed[codes[i+2]])<<2 |
					uint64(allowed[codes[i+3]])<<3 |
					uint64(allowed[codes[i+4]])<<4 |
					uint64(allowed[codes[i+5]])<<5 |
					uint64(allowed[codes[i+6]])<<6 |
					uint64(allowed[codes[i+7]])<<7
				word |= w << uint(i)
			}
			mask &= word
		} else {
			var word uint64
			for i, code := range codes {
				word |= uint64(allowed[code]) << uint(i)
			}
			mask &= word
		}
		if mask == 0 {
			break
		}
	}
	return mask
}
