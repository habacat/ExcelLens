package reconcile

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"excellens/internal/analysis"
	"excellens/internal/formats"
	"excellens/internal/workbook"
)

func valueKind(v Value) string {
	if !v.Exists {
		return "missing"
	}
	switch v.Type {
	case "s", "str", "inlineStr":
		return "text"
	case "", "n":
		if v.Raw == "" {
			return "blank"
		}
		return "number"
	case "b":
		return "boolean"
	case "d":
		return "date"
	case "e":
		return "error"
	default:
		return "unknown"
	}
}

var ratHundred = big.NewRat(100, 1)

func exactNumber(v Value, explicit bool) (*big.Rat, bool) {
	kind := valueKind(v)
	if kind != "number" && (!explicit || kind != "text") {
		return nil, false
	}
	text := strings.TrimSpace(v.Raw)
	percent := false
	if explicit && kind == "text" && strings.HasSuffix(text, "%") {
		text, percent = strings.TrimSpace(strings.TrimSuffix(text, "%")), true
	}
	var number *big.Rat
	var ok bool
	if explicit && kind == "text" {
		number, ok = analysis.AccountingDecimal(text)
	} else {
		number, ok = analysis.Decimal(text)
	}
	if ok && percent {
		number.Quo(number, ratHundred)
	}
	return number, ok
}

// AmountTolerance is a nonnegative decimal in the same units as the delta.
func (p Pair) AmountTolerance() (*big.Rat, error) {
	if p.Tolerance == "" {
		return nil, nil
	}
	if p.Mode != "number" || len(p.Tolerance) > formats.ReconcileToleranceChars || strings.Trim(p.Tolerance, "0123456789.") != "" {
		return nil, errors.New("容差限精确数值字段，须填写非负十进制数")
	}
	r, ok := analysis.Decimal(p.Tolerance)
	if !ok {
		return nil, errors.New("金额容差无效")
	}
	return r, nil
}

func normalize(v Value, pair Pair, rules int) (string, string, *big.Rat, string) {
	if v.MissingCache {
		return "", "", nil, "公式缺少缓存值"
	}
	if v.Uncertain != "" {
		return "", "", nil, v.Uncertain
	}
	if v.TypeMissing && pair.Mode == "" {
		return "", "", nil, "此来源未保留原始值类型，请显式选择按文本或数值核对"
	}
	kind := valueKind(v)
	if kind == "error" || kind == "unknown" {
		return "", "", nil, "源单元格为错误值或未支持的类型"
	}
	if pair.Mode == "number" || pair.Mode == "" && kind == "number" {
		number, ok := exactNumber(v, pair.Mode == "number")
		if !ok {
			return "", "", nil, "无法按精确数值核对"
		}
		return "number", number.RatString(), number, ""
	}
	text := v.Raw
	if pair.Mode == "text" {
		kind = "text"
		if v.Display != "" {
			text = v.Display
		}
	}
	if kind == "boolean" {
		if rules >= 2 {
			switch strings.ToLower(text) {
			case "true":
				text = "1"
			case "false":
				text = "0"
			}
		}
		if text != "0" && text != "1" {
			return "", "", nil, "布尔源值无效"
		}
	}
	if kind == "text" {
		if pair.Trim {
			text = strings.TrimSpace(text)
		}
		if pair.IgnoreCase {
			text = workbook.FoldComparisonText(text)
		}
	}
	return kind, text, nil, ""
}

func appendKeyPart(out *strings.Builder, kind, text string) bool {
	if len(kind)+len(text)+out.Len()+20 > MaxKeyBytes {
		return false
	}
	out.WriteString(kind)
	out.WriteByte(0)
	var raw [10]byte
	n := binary.PutUvarint(raw[:], uint64(len(text)))
	out.Write(raw[:n])
	out.WriteString(text)
	return true
}

// JoinKeyPart is directly comparable for single-column joins. Composite keys
// use the same length-delimited encoding as reconciliation.
type JoinKeyPart struct {
	Kind  string
	Text  string
	numLo uint64
	numHi uint64
	scale uint8
	fixed bool
}

func (p JoinKeyPart) Fixed128() (lo, hi uint64, scale uint8, ok bool) {
	return p.numLo, p.numHi, p.scale, p.fixed
}

var fastPow10 = [19]uint64{
	1,
	10,
	100,
	1000,
	10000,
	100000,
	1000000,
	10000000,
	100000000,
	1000000000,
	10000000000,
	100000000000,
	1000000000000,
	10000000000000,
	100000000000000,
	1000000000000000,
	10000000000000000,
	100000000000000000,
	1000000000000000000,
}

// parseFastCanonicalFixed parses plain ASCII signed/unsigned integers and
// decimals up to 18 digits directly into canonical signed fixed128 (minimal
// scale with no trailing fractional zeroes, zero always having scale 0). Any
// scientific notation, whitespace, fraction, or >18-digit input returns false
// so callers fall back to analysis.ParseExactNum + CanonicalFixed.
func parseFastCanonicalFixed(s string) (lo, hi uint64, scale uint8, ok bool) {
	n := len(s)
	if n == 0 || n > 20 {
		return 0, 0, 0, false
	}
	i := 0
	neg := false
	switch s[0] {
	case '-':
		neg = true
		i = 1
	case '+':
		i = 1
	}
	if i >= n {
		return 0, 0, 0, false
	}
	var val uint64
	var sc int
	digits := 0
	dot := false
	zeroRun := 0
	for ; i < n; i++ {
		c := s[i]
		if c >= '0' && c <= '9' {
			digits++
			if digits > 18 {
				return 0, 0, 0, false
			}
			d := uint64(c - '0')
			if !dot {
				val = val*10 + d
			} else if d == 0 {
				zeroRun++
			} else {
				val = val*fastPow10[zeroRun+1] + d
				sc += zeroRun + 1
				zeroRun = 0
			}
			continue
		}
		if c == '.' && !dot {
			dot = true
			continue
		}
		return 0, 0, 0, false
	}
	if digits == 0 {
		return 0, 0, 0, false
	}
	if val == 0 {
		return 0, 0, 0, true
	}
	if neg {
		return uint64(-int64(val)), ^uint64(0), uint8(sc), true
	}
	return val, 0, uint8(sc), true
}

func NativeJoinKey(c workbook.CellData) (JoinKeyPart, error) {
	return NativeJoinKeyRaw(c.Type, c.Raw, c.SourceType)
}

func NativeJoinKeyRaw(typ, raw, sourceType string) (JoinKeyPart, error) {
	if sourceType == "binary" {
		if len("binary")+len(raw)+20 > MaxKeyBytes {
			return JoinKeyPart{}, errors.New("join key exceeds 1 MiB")
		}
		return JoinKeyPart{Kind: "binary", Text: raw}, nil
	}
	switch typ {
	case "s", "str", "inlineStr":
		if len("text")+len(raw)+20 > MaxKeyBytes {
			return JoinKeyPart{}, errors.New("join key exceeds 1 MiB")
		}
		return JoinKeyPart{Kind: "text", Text: raw}, nil
	case "", "n":
		if raw == "" {
			return JoinKeyPart{Kind: "blank"}, nil
		}
		if lo, hi, scale, ok := parseFastCanonicalFixed(raw); ok {
			return JoinKeyPart{Kind: "number", numLo: lo, numHi: hi, scale: scale, fixed: true}, nil
		}
		n, ok := analysis.ParseExactNum(raw, false)
		if !ok {
			return JoinKeyPart{}, errors.New("无法按精确数值核对")
		}
		if lo, hi, scale, ok := n.CanonicalFixed(); ok {
			return JoinKeyPart{Kind: "number", numLo: lo, numHi: hi, scale: scale, fixed: true}, nil
		}
		text := n.Rat().RatString()
		if len("number")+len(text)+20 > MaxKeyBytes {
			return JoinKeyPart{}, errors.New("join key exceeds 1 MiB")
		}
		return JoinKeyPart{Kind: "number", Text: text}, nil
	case "b":
		switch {
		case raw == "1" || strings.EqualFold(raw, "true"):
			return JoinKeyPart{Kind: "boolean", Text: "1"}, nil
		case raw == "0" || strings.EqualFold(raw, "false"):
			return JoinKeyPart{Kind: "boolean", Text: "0"}, nil
		default:
			return JoinKeyPart{}, errors.New("布尔源值无效")
		}
	case "d":
		if len("date")+len(raw)+20 > MaxKeyBytes {
			return JoinKeyPart{}, errors.New("join key exceeds 1 MiB")
		}
		return JoinKeyPart{Kind: "date", Text: raw}, nil
	default:
		return JoinKeyPart{}, errors.New("源单元格为错误值或未支持的类型")
	}
}

func (p JoinKeyPart) AppendBytes(dst []byte) ([]byte, bool) {
	if p.fixed {
		if len(dst)+20 > MaxKeyBytes {
			return dst, false
		}
		dst = append(dst, '#', 0, 17)
		dst = binary.LittleEndian.AppendUint64(dst, p.numLo)
		dst = binary.LittleEndian.AppendUint64(dst, p.numHi)
		dst = append(dst, p.scale)
		return dst, true
	}
	if len(p.Kind)+len(p.Text)+len(dst)+20 > MaxKeyBytes {
		return dst, false
	}
	dst = append(dst, p.Kind...)
	dst = append(dst, 0)
	dst = binary.AppendUvarint(dst, uint64(len(p.Text)))
	dst = append(dst, p.Text...)
	return dst, true
}

func (p JoinKeyPart) AppendTo(out *strings.Builder) bool {
	if p.fixed {
		if out.Len()+20 > MaxKeyBytes {
			return false
		}
		var raw [20]byte
		raw[0] = '#'
		raw[1] = 0
		raw[2] = 17
		binary.LittleEndian.PutUint64(raw[3:11], p.numLo)
		binary.LittleEndian.PutUint64(raw[11:19], p.numHi)
		raw[19] = p.scale
		out.Write(raw[:])
		return true
	}
	return appendKeyPart(out, p.Kind, p.Text)
}

func recordKey(record Record, keys []Pair, right bool, rules int) (string, string) {
	var out strings.Builder
	grown := false
	for i, pair := range keys {
		col := pair.Left
		if right {
			col = pair.Right
		}
		value := record.Values[col]
		if value.MissingCache || value.Uncertain != "" {
			_, _, _, reason := normalize(value, pair, rules)
			return "", reason
		}
		if !value.Exists || strings.TrimSpace(value.Raw) == "" {
			return "", "主键为空"
		}
		kind, text, _, reason := normalize(value, pair, rules)
		if reason != "" {
			return "", reason
		}
		if !grown {
			est := 1 + len(kind) + len(text) + 12
			for _, rem := range keys[i+1:] {
				rc := rem.Left
				if right {
					rc = rem.Right
				}
				est += len(record.Values[rc].Raw) + 16
			}
			if est > MaxKeyBytes {
				est = MaxKeyBytes
			}
			out.Grow(est)
			out.WriteByte(1)
			grown = true
		}
		if !appendKeyPart(&out, kind, text) {
			return "", "主键超过1MiB核对限制"
		}
	}
	if !grown {
		out.WriteByte(1)
	}
	return out.String(), ""
}

func normalizeForCompare(v Value, pair Pair, rules int) (kind, text string, lo, hi uint64, scale uint8, isFixed bool, rat *big.Rat, reason string) {
	if v.MissingCache {
		return "", "", 0, 0, 0, false, nil, "公式缺少缓存值"
	}
	if v.Uncertain != "" {
		return "", "", 0, 0, 0, false, nil, v.Uncertain
	}
	if v.TypeMissing && pair.Mode == "" {
		return "", "", 0, 0, 0, false, nil, "此来源未保留原始值类型，请显式选择按文本或数值核对"
	}
	kind = valueKind(v)
	if kind == "error" || kind == "unknown" {
		return "", "", 0, 0, 0, false, nil, "源单元格为错误值或未支持的类型"
	}
	if pair.Mode == "number" || pair.Mode == "" && kind == "number" {
		explicit := pair.Mode == "number"
		if kind != "number" && (!explicit || kind != "text") {
			return "", "", 0, 0, 0, false, nil, "无法按精确数值核对"
		}
		if flo, fhi, fsc, ok := parseFastCanonicalFixed(v.Raw); ok {
			return "number", "", flo, fhi, fsc, true, nil, ""
		}
		if !explicit || kind != "text" {
			n, ok := analysis.ParseExactNum(v.Raw, false)
			if !ok {
				return "", "", 0, 0, 0, false, nil, "无法按精确数值核对"
			}
			if flo, fhi, fsc, ok := n.CanonicalFixed(); ok {
				return "number", "", flo, fhi, fsc, true, nil, ""
			}
			return "number", "", 0, 0, 0, false, n.Rat(), ""
		}
		number, ok := exactNumber(v, true)
		if !ok {
			return "", "", 0, 0, 0, false, nil, "无法按精确数值核对"
		}
		return "number", "", 0, 0, 0, false, number, ""
	}
	text = v.Raw
	if pair.Mode == "text" {
		kind = "text"
		if v.Display != "" {
			text = v.Display
		}
	}
	if kind == "boolean" {
		if rules >= 2 {
			switch strings.ToLower(text) {
			case "true":
				text = "1"
			case "false":
				text = "0"
			}
		}
		if text != "0" && text != "1" {
			return "", "", 0, 0, 0, false, nil, "布尔源值无效"
		}
	}
	if kind == "text" {
		if pair.Trim {
			text = strings.TrimSpace(text)
		}
		if pair.IgnoreCase {
			text = workbook.FoldComparisonText(text)
		}
	}
	return kind, text, 0, 0, 0, false, nil, ""
}

func compareValues(left, right Value, pair Pair, position, rules int, tolerance *big.Rat) Comparison {
	leftKind, a, lLo, lHi, lScale, lFixed, an, ae := normalizeForCompare(left, pair, rules)
	rightKind, b, rLo, rHi, rScale, rFixed, bn, be := normalizeForCompare(right, pair, rules)
	comparison := Comparison{Pair: position}
	if ae != "" || be != "" {
		switch {
		case ae != "" && be != "":
			comparison.Reason = "左侧：" + ae + "；右侧：" + be
		case ae != "":
			comparison.Reason = "左侧：" + ae
		default:
			comparison.Reason = "右侧：" + be
		}
		return comparison
	}
	if leftKind != rightKind {
		return comparison
	}
	if leftKind == "number" {
		if lFixed && rFixed {
			if lLo == rLo && lHi == rHi && lScale == rScale {
				comparison.Equal = true
				comparison.Delta = "0"
				return comparison
			}
			an = analysis.ExactNumFromFixed(lLo, lHi, lScale).Rat()
			bn = analysis.ExactNumFromFixed(rLo, rHi, rScale).Rat()
		} else {
			if lFixed {
				an = analysis.ExactNumFromFixed(lLo, lHi, lScale).Rat()
			}
			if rFixed {
				bn = analysis.ExactNumFromFixed(rLo, rHi, rScale).Rat()
			}
		}
		delta := new(big.Rat).Sub(an, bn)
		comparison.Equal = delta.Sign() == 0
		comparison.Delta = analysis.ExactDecimalString(delta)
		comparison.WithinTolerance = tolerance != nil && delta.Sign() != 0 && delta.Abs(delta).Cmp(tolerance) <= 0
		return comparison
	}
	comparison.Equal = a == b
	return comparison
}

func Validate(query Query, left, right Source) error {
	if len(query.Keys) == 0 || len(query.Keys) > MaxKeys || len(query.Fields) > MaxFields {
		return errors.New("请选择1至4组主键，最多8组比较字段")
	}
	for _, source := range []Source{left, right} {
		if source.Scan == nil || source.Read == nil || source.SourceRows < 0 || source.Info.Total < 0 || source.Info.Total > source.SourceRows {
			return errors.New("核对来源快照无效")
		}
	}
	if query.Rules() != 1 && query.Rules() != CurrentRuleVersion {
		return errors.New("核查规则版本不受支持")
	}
	for section, pairs := range [][]Pair{query.Keys, query.Fields} {
		seenLeft, seenRight := map[int]bool{}, map[int]bool{}
		for _, pair := range pairs {
			if pair.Tolerance != "" {
				if section == 0 || query.Rules() == 1 {
					return errors.New("主键和旧版规则不支持金额容差")
				}
				if _, err := pair.AmountTolerance(); err != nil {
					return err
				}
			}
			if pair.Mode != "" && pair.Mode != "text" && pair.Mode != "number" {
				return errors.New("字段核对方式无效")
			}
			if seenLeft[pair.Left] || seenRight[pair.Right] {
				return errors.New("同组主键或比较字段不能重复")
			}
			for side, column := range []int{pair.Left, pair.Right} {
				fields := left.Info.Fields
				if side == 1 {
					fields = right.Info.Fields
				}
				found := false
				for _, field := range fields {
					if column == field.Column && column > 0 {
						found = true
						break
					}
				}
				if !found {
					return fmt.Errorf("核对字段%d不存在，请重新选择", column)
				}
			}
			seenLeft[pair.Left], seenRight[pair.Right] = true, true
		}
	}
	return nil
}
