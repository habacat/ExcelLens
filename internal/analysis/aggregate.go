package analysis

import (
	"context"
	"errors"
	"math/big"
	"slices"
	"strconv"
)

const MaxQuantileSamples = 250000

var (
	errDistinctLimit = errors.New("去重值数量超出内存保护限制，请缩小分析范围")
	errQuantileLimit = errors.New("分位数样本数量超出内存保护限制，请缩小分析范围")
)

// Each referenced field is interpreted once per included record. Several
// measures may share state, while their count semantics remain independent.
type metricNeeds struct{ count, number, sum, sumSq, min, max, distinct, samples bool }
type metricField struct {
	id    string
	slot  int // dense slot index for slot-indexed scanning (-1 for COUNT "")
	needs metricNeeds
}
type metricPlan struct {
	fields   []metricField
	slots    []int
	formulas []*compiledExpr
}

var (
	countOneValue = Value{Text: "1"}
	zeroValue     Value
)

type metricInput struct {
	val      *Value // optional fast pointer into row slice; nil falls back to value
	value    Value
	exact    ExactNum
	hasExact bool
	number   *big.Rat // legacy caller/test field; used when !hasExact
}

func (m *metricInput) valuePtr() *Value {
	if m.val != nil {
		return m.val
	}
	return &m.value
}

func (m metricInput) hasNumber() bool {
	return m.hasExact || m.number != nil
}

func applyAggNeed(n *metricNeeds, agg string) {
	switch agg {
	case "count":
		n.count = true
	case "distinct":
		n.count, n.distinct = true, true
	case "sum", "average":
		n.number, n.sum = true, true
	case "stddev":
		n.number, n.sum, n.sumSq = true, true, true
	case "min":
		n.number, n.min = true, true
	case "max":
		n.number, n.max = true, true
	case "median", "p25", "p75", "p90", "p95":
		n.number, n.samples = true, true
	}
}

func compileMetrics(metrics []Metric) metricPlan {
	p := metricPlan{
		slots:    make([]int, len(metrics)),
		formulas: make([]*compiledExpr, len(metrics)),
	}
	byField := make(map[string]int, len(metrics))
	ensureField := func(fieldID string) int {
		slot, exists := byField[fieldID]
		if !exists {
			slot = len(p.fields)
			byField[fieldID] = slot
			p.fields = append(p.fields, metricField{id: fieldID})
		}
		return slot
	}
	for i, metric := range metrics {
		if metric.Aggregate == "formula" {
			p.slots[i] = -1
			expr, err := CompileAggregateExpr(metric.Formula, nil)
			if err != nil {
				continue
			}
			for _, ref := range expr.aggRefs {
				ref.slot = ensureField(ref.agg.field)
				applyAggNeed(&p.fields[ref.slot].needs, ref.agg.agg)
			}
			p.formulas[i] = expr
			continue
		}
		slot := ensureField(metric.Field)
		p.slots[i] = slot
		applyAggNeed(&p.fields[slot].needs, metric.Aggregate)
	}
	return p
}

func (p metricPlan) evalMetric(ctx context.Context, index int, metric Metric, accs []accumulator, precision int) (Cell, error) {
	if err := ctx.Err(); err != nil {
		return Cell{}, err
	}
	if metric.Aggregate == "formula" {
		if index >= 0 && index < len(p.formulas) && p.formulas[index] != nil {
			return p.formulas[index].EvalAggregate(ctx, accs, precision)
		}
		return Cell{}, nil
	}
	slot := p.slots[index]
	if slot < 0 || slot >= len(accs) {
		return Cell{}, nil
	}
	return accs[slot].result(ctx, metric.Aggregate, precision)
}

func (p metricPlan) prepare(values map[string]Value, inputs []metricInput) bool {
	hasIssue := false
	for i := range p.fields {
		field := &p.fields[i]
		in := &inputs[i]
		in.val = nil
		in.number = nil
		if field.id == "" { // COUNT records, including empty and missing-cache rows.
			in.value = countOneValue
			in.hasExact = false
			continue
		}
		v := values[field.id]
		in.value = v
		if field.needs.number {
			if !v.Numeric || v.MissingCache {
				in.hasExact = false
			} else if v.exactState == exactStateFixed {
				in.exact.lo = v.exactLo
				in.exact.hi = v.exactHi
				in.exact.scale = v.exactScale
				in.exact.rat = nil
				in.hasExact = true
			} else {
				in.exact, in.hasExact = in.value.exactNumberPtr()
			}
			if v.MissingCache || (v.Text != "" && !in.hasExact) {
				hasIssue = true
			}
		} else {
			in.hasExact = false
			if v.MissingCache {
				hasIssue = true
			}
		}
	}
	return hasIssue
}

func (p metricPlan) prepareSlots(values []Value, inputs []metricInput) bool {
	hasIssue := false
	nvals := len(values)
	for i := range p.fields {
		field := &p.fields[i]
		in := &inputs[i]
		in.number = nil
		slot := field.slot
		if slot < 0 { // COUNT records, including empty and missing-cache rows.
			in.val = &countOneValue
			in.hasExact = false
			continue
		}
		var vp *Value
		if slot < nvals {
			vp = &values[slot]
		} else {
			vp = &zeroValue
		}
		in.val = vp
		if field.needs.number {
			if !vp.Numeric || vp.MissingCache {
				in.hasExact = false
			} else if vp.exactState == exactStateFixed {
				in.exact.lo = vp.exactLo
				in.exact.hi = vp.exactHi
				in.exact.scale = vp.exactScale
				in.exact.rat = nil
				in.hasExact = true
			} else {
				in.exact, in.hasExact = vp.exactNumberPtr()
			}
			if vp.MissingCache || (vp.Text != "" && !in.hasExact) {
				hasIssue = true
			}
		} else {
			in.hasExact = false
			if vp.MissingCache {
				hasIssue = true
			}
		}
	}
	return hasIssue
}

const (
	accFlagUseRat uint8 = 1 << iota
	accFlagHasFixedSum
	accFlagHasFixedSq
	accFlagHasFixedMin
	accFlagHasFixedMax
	accFlagSorted
)

type accumulator struct {
	count, numericCount int64
	sumLo, sumHi        uint64
	sumSqLo, sumSqHi    uint64
	minLo, minHi        uint64
	maxLo, maxHi        uint64
	fixedSamples        []fixed128
	sum, sumSq          *big.Rat
	min, max            *big.Rat
	lastDistinct        string // 1-entry cache to skip map probes on repeated values
	distinct            map[string]struct{}
	samples             []*big.Rat
	numericBytes        int64 // maximum charged capacity of the four retained rational states
	sumScale            uint8
	sumSqScale          uint8
	minScale            uint8
	maxScale            uint8
	flags               uint8
}

func (a *accumulator) isRatMode() bool {
	return a.flags&accFlagUseRat != 0 || a.sum != nil || a.sumSq != nil || a.min != nil || a.max != nil || len(a.samples) > 0
}

func (a *accumulator) hasAnyNumericState() bool {
	return a.sum != nil || a.sumSq != nil || a.min != nil || a.max != nil || len(a.samples) > 0 ||
		a.flags&(accFlagHasFixedSum|accFlagHasFixedSq|accFlagHasFixedMin|accFlagHasFixedMax) != 0 ||
		len(a.fixedSamples) > 0
}

func (a *accumulator) isSorted() bool {
	return a.flags&accFlagSorted != 0
}

func (a *accumulator) setSorted(sorted bool) {
	if sorted {
		a.flags |= accFlagSorted
	} else {
		a.flags &^= accFlagSorted
	}
}

func (a *accumulator) promoteToRat(memory *queryMemory) error {
	if a.isRatMode() {
		a.flags |= accFlagUseRat
		return nil
	}
	var sumR, sqR, minR, maxR *big.Rat
	if a.flags&accFlagHasFixedSum != 0 {
		sumR = fixed128ToRat(a.sumLo, a.sumHi, a.sumScale)
	}
	if a.flags&accFlagHasFixedSq != 0 {
		sqR = ufixed128ToRat(a.sumSqLo, a.sumSqHi, a.sumSqScale)
	}
	if a.flags&accFlagHasFixedMin != 0 {
		minR = fixed128ToRat(a.minLo, a.minHi, a.minScale)
	}
	if a.flags&accFlagHasFixedMax != 0 {
		maxR = fixed128ToRat(a.maxLo, a.maxHi, a.maxScale)
	}
	var ratSamples []*big.Rat
	var sampleDelta int64
	if len(a.fixedSamples) > 0 {
		ratSamples = make([]*big.Rat, len(a.fixedSamples))
		for i, fs := range a.fixedSamples {
			r := fixed128ToRat(fs.lo, fs.hi, fs.scale)
			ratSamples[i] = r
			sampleDelta += 24 + rationalBytes(r)
		}
	}
	size := rationalBytes(sumR) + rationalBytes(sqR) + rationalBytes(minR) + rationalBytes(maxR)
	var numDelta int64
	if size > a.numericBytes {
		numDelta = size - a.numericBytes
	}
	if memory != nil && sampleDelta+numDelta > 0 {
		if err := memory.reserve(sampleDelta + numDelta); err != nil {
			return err
		}
	}
	if size > a.numericBytes {
		a.numericBytes = size
	}
	a.sum, a.sumSq, a.min, a.max = sumR, sqR, minR, maxR
	a.samples = ratSamples
	a.fixedSamples = nil
	a.sumLo, a.sumHi, a.sumScale = 0, 0, 0
	a.sumSqLo, a.sumSqHi, a.sumSqScale = 0, 0, 0
	a.minLo, a.minHi, a.minScale = 0, 0, 0
	a.maxLo, a.maxHi, a.maxScale = 0, 0, 0
	a.flags = (a.flags & accFlagSorted) | accFlagUseRat
	return nil
}

func (a *accumulator) addDistinct(value string, used *int, memory *queryMemory) error {
	if a.lastDistinct != "" && value == a.lastDistinct {
		return nil
	}
	if _, exists := a.distinct[value]; exists {
		a.lastDistinct = value
		return nil
	}
	if *used >= MaxDistinct {
		return errDistinctLimit
	}
	if err := memory.reserve(int64(len(value)) + 64); err != nil {
		return err
	}
	if err := memory.admitDistinct(); err != nil {
		return err
	}
	*used++
	if a.distinct == nil {
		a.distinct = make(map[string]struct{})
	}
	a.distinct[value] = struct{}{}
	a.lastDistinct = value
	return nil
}

func (a *accumulator) addSample(d *big.Rat, memory *queryMemory) error {
	if memory != nil {
		if err := memory.admitSample(48 + rationalBytes(d)); err != nil {
			return err
		}
	}
	a.samples = append(a.samples, d)
	a.setSorted(false)
	return nil
}

func (a *accumulator) addFixedSample(f fixed128, memory *queryMemory) error {
	if memory != nil {
		if err := memory.admitSample(24); err != nil {
			return err
		}
	}
	a.fixedSamples = append(a.fixedSamples, f)
	a.setSorted(false)
	return nil
}

func (a *accumulator) add(input metricInput, needs metricNeeds, distinctUsed *int, memory *queryMemory) error {
	return a.addPtr(&input, needs, distinctUsed, memory)
}

func (a *accumulator) addPtr(input *metricInput, needs metricNeeds, distinctUsed *int, memory *queryMemory) error {
	v := input.valuePtr()
	if v.Text == "" || v.MissingCache {
		return nil
	}
	if needs.distinct {
		if err := a.addDistinct(v.Text, distinctUsed, memory); err != nil {
			return err
		}
	}
	if needs.count {
		a.count++
	}
	var numLo, numHi uint64
	var numScale uint8
	var numRat *big.Rat
	if input.hasExact {
		numLo, numHi, numScale, numRat = input.exact.lo, input.exact.hi, input.exact.scale, input.exact.rat
	} else if input.number != nil {
		numRat = input.number
	} else {
		return nil
	}

	if !a.isRatMode() && numRat == nil {
		newSumLo, newSumHi, newSumScale := a.sumLo, a.sumHi, a.sumScale
		newHasSum := a.flags&accFlagHasFixedSum != 0
		newSqLo, newSqHi, newSqScale := a.sumSqLo, a.sumSqHi, a.sumSqScale
		newHasSq := a.flags&accFlagHasFixedSq != 0
		overflow := false

		if needs.sum {
			if !newHasSum {
				newSumLo, newSumHi, newSumScale = numLo, numHi, numScale
			} else {
				var ok bool
				newSumLo, newSumHi, newSumScale, ok = addFixed128(newSumLo, newSumHi, newSumScale, numLo, numHi, numScale)
				if !ok {
					overflow = true
				}
			}
		}
		if !overflow && needs.sumSq {
			sqLo, sqHi, sqScale, ok := squareFixed128(numLo, numHi, numScale)
			if !ok {
				overflow = true
			} else if !newHasSq {
				newSqLo, newSqHi, newSqScale = sqLo, sqHi, sqScale
			} else {
				newSqLo, newSqHi, newSqScale, ok = addUFixed128(newSqLo, newSqHi, newSqScale, sqLo, sqHi, sqScale)
				if !ok {
					overflow = true
				}
			}
		}
		if !overflow {
			if needs.samples {
				if err := a.addFixedSample(fixed128{lo: numLo, hi: numHi, scale: numScale}, memory); err != nil {
					return err
				}
			}
			a.numericCount++
			if needs.sum {
				a.sumLo, a.sumHi, a.sumScale = newSumLo, newSumHi, newSumScale
				a.flags |= accFlagHasFixedSum
			}
			if needs.sumSq {
				a.sumSqLo, a.sumSqHi, a.sumSqScale = newSqLo, newSqHi, newSqScale
				a.flags |= accFlagHasFixedSq
			}
			if needs.min && (a.flags&accFlagHasFixedMin == 0 || cmpFixed128(numLo, numHi, numScale, a.minLo, a.minHi, a.minScale) < 0) {
				a.minLo, a.minHi, a.minScale = numLo, numHi, numScale
				a.flags |= accFlagHasFixedMin
			}
			if needs.max && (a.flags&accFlagHasFixedMax == 0 || cmpFixed128(numLo, numHi, numScale, a.maxLo, a.maxHi, a.maxScale) > 0) {
				a.maxLo, a.maxHi, a.maxScale = numLo, numHi, numScale
				a.flags |= accFlagHasFixedMax
			}
			return nil
		}
	}

	if err := a.promoteToRat(memory); err != nil {
		return err
	}
	var d *big.Rat
	if numRat != nil {
		d = numRat
	} else {
		d = fixed128ToRat(numLo, numHi, numScale)
	}
	if needs.samples {
		if err := a.addSample(d, memory); err != nil {
			return err
		}
	}
	a.numericCount++
	if needs.sum {
		if a.sum == nil {
			a.sum = new(big.Rat).Set(d)
		} else {
			a.sum.Add(a.sum, d)
		}
	}
	if needs.sumSq {
		sq := new(big.Rat).Mul(d, d)
		if a.sumSq == nil {
			a.sumSq = sq
		} else {
			a.sumSq.Add(a.sumSq, sq)
		}
	}
	if needs.min && (a.min == nil || d.Cmp(a.min) < 0) {
		a.min = new(big.Rat).Set(d)
	}
	if needs.max && (a.max == nil || d.Cmp(a.max) > 0) {
		a.max = new(big.Rat).Set(d)
	}
	return a.checkStorage(memory)
}

func (a *accumulator) checkStorage(memory *queryMemory) error {
	if err := checkRational(a.sum); err != nil {
		return err
	}
	if err := checkRational(a.sumSq); err != nil {
		return err
	}
	if memory != nil {
		size := rationalBytes(a.sum) + rationalBytes(a.sumSq) + rationalBytes(a.min) + rationalBytes(a.max)
		if size > a.numericBytes {
			if err := memory.reserve(size - a.numericBytes); err != nil {
				return err
			}
			a.numericBytes = size
		}
	}
	return nil
}

func quantileProb(agg string) *big.Rat {
	switch agg {
	case "p25":
		return big.NewRat(1, 4)
	case "median":
		return big.NewRat(1, 2)
	case "p75":
		return big.NewRat(3, 4)
	case "p90":
		return big.NewRat(9, 10)
	case "p95":
		return big.NewRat(19, 20)
	default:
		return nil
	}
}

func sqrtRat(v *big.Rat) *big.Rat {
	if v == nil || v.Sign() < 0 {
		return nil
	}
	if v.Sign() == 0 {
		return new(big.Rat)
	}
	num, den := v.Num(), v.Denom()
	sNum := new(big.Int).Sqrt(num)
	sDen := new(big.Int).Sqrt(den)
	if new(big.Int).Mul(sNum, sNum).Cmp(num) == 0 && new(big.Int).Mul(sDen, sDen).Cmp(den) == 0 {
		return new(big.Rat).SetFrac(sNum, sDen)
	}
	f := new(big.Float).SetPrec(128).SetRat(v)
	f.Sqrt(f)
	// The exponent is generated here, and can fall outside the source-literal limits.
	r, _ := new(big.Rat).SetString(f.Text('g', 15))
	return r
}

func (a *accumulator) sumRat() *big.Rat {
	if a.isRatMode() {
		if a.sum == nil {
			return nil
		}
		return new(big.Rat).Set(a.sum)
	}
	if a.flags&accFlagHasFixedSum == 0 {
		return nil
	}
	return fixed128ToRat(a.sumLo, a.sumHi, a.sumScale)
}

func (a *accumulator) sumSqRat() *big.Rat {
	if a.isRatMode() {
		if a.sumSq == nil {
			return nil
		}
		return new(big.Rat).Set(a.sumSq)
	}
	if a.flags&accFlagHasFixedSq == 0 {
		return nil
	}
	return ufixed128ToRat(a.sumSqLo, a.sumSqHi, a.sumSqScale)
}

func (a *accumulator) minRat() *big.Rat {
	if a.isRatMode() {
		if a.min == nil {
			return nil
		}
		return new(big.Rat).Set(a.min)
	}
	if a.flags&accFlagHasFixedMin == 0 {
		return nil
	}
	return fixed128ToRat(a.minLo, a.minHi, a.minScale)
}

func (a *accumulator) maxRat() *big.Rat {
	if a.isRatMode() {
		if a.max == nil {
			return nil
		}
		return new(big.Rat).Set(a.max)
	}
	if a.flags&accFlagHasFixedMax == 0 {
		return nil
	}
	return fixed128ToRat(a.maxLo, a.maxHi, a.maxScale)
}

func (a *accumulator) exactRat(ctx context.Context, agg string) (*big.Rat, int64, error) {
	count := a.numericCount
	switch agg {
	case "count":
		return new(big.Rat).SetInt64(a.count), a.count, nil
	case "distinct":
		return new(big.Rat).SetInt64(int64(len(a.distinct))), a.count, nil
	case "sum":
		if a.numericCount == 0 {
			return nil, 0, nil
		}
		s := a.sumRat()
		if s == nil {
			return nil, 0, nil
		}
		return s, count, nil
	case "average":
		if count > 0 {
			if s := a.sumRat(); s != nil {
				return s.Quo(s, new(big.Rat).SetInt64(count)), count, nil
			}
		}
	case "min":
		if m := a.minRat(); m != nil {
			return m, count, nil
		}
	case "max":
		if m := a.maxRat(); m != nil {
			return m, count, nil
		}
	case "stddev":
		if count < 2 {
			return nil, count, nil
		}
		sumR, sumSqR := a.sumRat(), a.sumSqRat()
		if sumR == nil || sumSqR == nil {
			return nil, count, nil
		}
		nRat := new(big.Rat).SetInt64(count)
		sumSqMean := new(big.Rat).Mul(sumR, sumR)
		sumSqMean.Quo(sumSqMean, nRat)
		m2 := new(big.Rat).Sub(sumSqR, sumSqMean)
		if m2.Sign() < 0 {
			m2 = new(big.Rat)
		}
		variance := new(big.Rat).Quo(m2, new(big.Rat).SetInt64(count-1))
		return sqrtRat(variance), count, nil
	case "median", "p25", "p75", "p90", "p95":
		if !a.isRatMode() {
			if len(a.fixedSamples) == 0 {
				return nil, 0, nil
			}
			if !a.isSorted() {
				slices.SortFunc(a.fixedSamples, func(x, y fixed128) int {
					if ctx.Err() != nil {
						return 0
					}
					return cmpFixed128(x.lo, x.hi, x.scale, y.lo, y.hi, y.scale)
				})
				if err := ctx.Err(); err != nil {
					return nil, 0, err
				}
				a.setSorted(true)
			}
			lo, hi, frac, err := QuantileRanks(int64(len(a.fixedSamples)), quantileProb(agg), false)
			if err != nil {
				return nil, int64(len(a.fixedSamples)), nil
			}
			loVal := a.fixedSamples[lo]
			loRat := fixed128ToRat(loVal.lo, loVal.hi, loVal.scale)
			if lo == hi {
				return loRat, int64(len(a.fixedSamples)), nil
			}
			hiVal := a.fixedSamples[hi]
			hiRat := fixed128ToRat(hiVal.lo, hiVal.hi, hiVal.scale)
			return InterpolateQuantile(loRat, hiRat, frac), int64(len(a.fixedSamples)), nil
		}
		if len(a.samples) == 0 {
			return nil, 0, nil
		}
		if !a.isSorted() {
			// Once canceled, skip costly big.Int comparisons, then discard the ordering.
			slices.SortFunc(a.samples, func(x, y *big.Rat) int {
				if ctx.Err() != nil {
					return 0
				}
				return x.Cmp(y)
			})
			if err := ctx.Err(); err != nil {
				return nil, 0, err
			}
			a.setSorted(true)
		}
		lo, hi, frac, err := QuantileRanks(int64(len(a.samples)), quantileProb(agg), false)
		if err != nil {
			return nil, int64(len(a.samples)), nil
		}
		return InterpolateQuantile(a.samples[lo], a.samples[hi], frac), int64(len(a.samples)), nil
	}
	return nil, count, nil
}

func rationalCell(v *big.Rat, count int64, precision int) (Cell, error) {
	if v == nil {
		return Cell{Count: count}, nil
	}
	if err := checkRational(v); err != nil {
		return Cell{}, err
	}
	return Cell{Display: decimalDisplay(v, precision), Exact: decimalExact(v), Count: count}, nil
}

func (a *accumulator) result(ctx context.Context, agg string, precision int) (Cell, error) {
	if agg == "count" || agg == "distinct" {
		n := a.count
		if agg == "distinct" {
			n = int64(len(a.distinct))
		}
		value := strconv.FormatInt(n, 10)
		return Cell{Display: value, Exact: value, Count: a.count}, nil
	}
	if !a.isRatMode() {
		count := a.numericCount
		switch agg {
		case "sum":
			return fixedCell(ExactNumFromFixed(a.sumLo, a.sumHi, a.sumScale), count, precision), nil
		case "average":
			if count > 0 && a.flags&accFlagHasFixedSum != 0 {
				sum := ExactNumFromFixed(a.sumLo, a.sumHi, a.sumScale)
				if avg, ok := exactAverageFixed128(sum, uint64(count)); ok {
					return fixedCell(avg, count, precision), nil
				}
			}
		case "min":
			if a.flags&accFlagHasFixedMin != 0 {
				return fixedCell(ExactNumFromFixed(a.minLo, a.minHi, a.minScale), count, precision), nil
			}
		case "max":
			if a.flags&accFlagHasFixedMax != 0 {
				return fixedCell(ExactNumFromFixed(a.maxLo, a.maxHi, a.maxScale), count, precision), nil
			}
		}
	}
	// Formatting only reads the accumulator. Keep the owned copies returned
	// by exactRat for calculations that modify their operands, such as mean.
	switch agg {
	case "sum":
		if a.sum == nil {
			return rationalCell(new(big.Rat), a.numericCount, precision)
		}
		return rationalCell(a.sum, a.numericCount, precision)
	case "min":
		return rationalCell(a.min, a.numericCount, precision)
	case "max":
		return rationalCell(a.max, a.numericCount, precision)
	}
	v, count, err := a.exactRat(ctx, agg)
	if err != nil {
		return Cell{}, err
	}
	return rationalCell(v, count, precision)
}
