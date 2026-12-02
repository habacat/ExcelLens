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
	needs metricNeeds
}
type metricPlan struct {
	fields   []metricField
	slots    []int
	formulas []*compiledExpr
}
type metricInput struct {
	value  Value
	number *big.Rat // immutable until every aggregate for this row has consumed it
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

func (p metricPlan) prepare(values map[string]Value, inputs []metricInput) {
	for i, field := range p.fields {
		v := values[field.id]
		if field.id == "" { // COUNT records, including empty and missing-cache rows.
			v = Value{Text: "1"}
		}
		inputs[i] = metricInput{value: v}
		if field.needs.number {
			inputs[i].number, _ = numericOrEmpty(v)
		}
	}
}

type accumulator struct {
	count, numericCount int64
	sum, sumSq          *big.Rat
	min, max            *big.Rat
	distinct            map[string]struct{}
	samples             []*big.Rat
	sorted              bool
	numericBytes        int64 // maximum charged capacity of the four retained rational states
}

func (a *accumulator) addDistinct(value string, used *int, memory *queryMemory) error {
	if _, exists := a.distinct[value]; exists {
		return nil
	}
	if err := memory.reserve(int64(len(value)) + 64); err != nil {
		return err
	}
	*used++
	if *used > MaxDistinct {
		return errDistinctLimit
	}
	if a.distinct == nil {
		a.distinct = make(map[string]struct{})
	}
	a.distinct[value] = struct{}{}
	return nil
}

func (a *accumulator) addSample(d *big.Rat, memory *queryMemory) error {
	if memory != nil {
		if memory.samples >= MaxQuantileSamples {
			return errQuantileLimit
		}
		if err := memory.reserve(48 + rationalBytes(d)); err != nil {
			return err
		}
		memory.samples++
	}
	a.samples = append(a.samples, d)
	a.sorted = false
	return nil
}

func (a *accumulator) add(input metricInput, needs metricNeeds, distinctUsed *int, memory *queryMemory) error {
	v := input.value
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
	d := input.number
	if d == nil {
		return nil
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

func (a *accumulator) exactRat(ctx context.Context, agg string) (*big.Rat, int64, error) {
	count := a.numericCount
	switch agg {
	case "count":
		return new(big.Rat).SetInt64(a.count), a.count, nil
	case "distinct":
		return new(big.Rat).SetInt64(int64(len(a.distinct))), a.count, nil
	case "sum":
		if a.numericCount == 0 || a.sum == nil {
			return nil, 0, nil
		}
		return new(big.Rat).Set(a.sum), count, nil
	case "average":
		if count > 0 && a.sum != nil {
			return new(big.Rat).Quo(a.sum, new(big.Rat).SetInt64(count)), count, nil
		}
	case "min":
		if a.min != nil {
			return new(big.Rat).Set(a.min), count, nil
		}
	case "max":
		if a.max != nil {
			return new(big.Rat).Set(a.max), count, nil
		}
	case "stddev":
		if count < 2 || a.sum == nil || a.sumSq == nil {
			return nil, count, nil
		}
		nRat := new(big.Rat).SetInt64(count)
		sumSqMean := new(big.Rat).Mul(a.sum, a.sum)
		sumSqMean.Quo(sumSqMean, nRat)
		m2 := new(big.Rat).Sub(a.sumSq, sumSqMean)
		if m2.Sign() < 0 {
			m2 = new(big.Rat)
		}
		variance := new(big.Rat).Quo(m2, new(big.Rat).SetInt64(count-1))
		return sqrtRat(variance), count, nil
	case "median", "p25", "p75", "p90", "p95":
		if len(a.samples) == 0 {
			return nil, 0, nil
		}
		if !a.sorted {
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
			a.sorted = true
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
	if agg == "sum" {
		if a.sum == nil {
			return rationalCell(new(big.Rat), a.numericCount, precision)
		}
		return rationalCell(a.sum, a.numericCount, precision)
	}
	v, count, err := a.exactRat(ctx, agg)
	if err != nil {
		return Cell{}, err
	}
	return rationalCell(v, count, precision)
}
