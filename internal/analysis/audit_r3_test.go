package analysis

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"testing"
)

func TestAuditR3ShardedDistinctSharedBudgetAndQuickRationalLimit(t *testing.T) {
	// 1. Parallel RunSharded must enforce MaxDistinct globally across shards during scan.
	fields := []Field{{ID: "C1", Name: "grp"}, {ID: "C2", Name: "val"}}
	q := Query{
		Source:  "wb:test",
		Rows:    []string{"C1"},
		Metrics: []Metric{{Field: "C2", Aggregate: "distinct"}},
	}
	perShard := MaxDistinct/2 + 500
	scanShard := func(ctx context.Context, shardIdx, shardCount int, _ []string, visit func(SlotRecord) error) error {
		rowBuf := make([]Value, 2)
		grp := fmt.Sprintf("G%d", shardIdx)
		for i := range perShard {
			if err := ctx.Err(); err != nil {
				return err
			}
			val := fmt.Sprintf("S%d_%d", shardIdx, i)
			rowBuf[0] = Value{Text: grp, Display: grp}
			rowBuf[1] = Value{Text: val, Display: val}
			if err := visit(SlotRecord{Number: shardIdx*perShard + i + 1, Values: rowBuf}); err != nil {
				return err
			}
		}
		return nil
	}
	if _, err := RunSharded(context.Background(), q, fields, 4, scanShard, nil); !errors.Is(err, errDistinctLimit) {
		t.Fatalf("expected errDistinctLimit across 4 shards, got %v", err)
	}

	// 2. QuickSeries.Add must propagate errRationalLimit instead of silently ignoring huge denominators.
	qs, err := NewQuickSeries(1, 1)
	if err != nil {
		t.Fatal(err)
	}
	hugeDenom := new(big.Int).Lsh(big.NewInt(1), maxRationalBits+64)
	hugeRat := new(big.Rat).SetFrac(big.NewInt(1), hugeDenom)
	if err := qs.Add(1, hugeRat); !errors.Is(err, errRationalLimit) {
		t.Fatalf("expected errRationalLimit from QuickSeries.Add, got %v", err)
	}

	// 3. HAVING recountDistinct includes surviving group distinct sets for Top+Other budget.
	qHaving := Query{
		Source:   "wb:h",
		Rows:     []string{"C1"},
		Top:      1,
		TopOther: true,
		Having:   []Filter{{Field: "M0", Op: "gt", Value: "0"}},
		Metrics:  []Metric{{Field: "C2", Aggregate: "distinct"}},
	}
	res, err := Run(context.Background(), qHaving, fields, func(_ context.Context, _ []string, visit func(Record) error) error {
		for g := 1; g <= 3; g++ {
			k := "G" + strconv.Itoa(g)
			if err := visit(Record{Number: g, Values: map[string]Value{"C1": {Text: k}, "C2": {Text: "V" + strconv.Itoa(g)}}}); err != nil {
				return err
			}
		}
		return nil
	}, nil)
	if err != nil || len(res.Rows) != 2 || !res.Rows[1].IsOther || res.Rows[1].Total.Exact != "2" {
		t.Fatalf("HAVING + Top/Other distinct unexpected: rows=%+v err=%v", res.Rows, err)
	}
}
