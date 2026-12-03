package rowindex

import (
	"context"
	"errors"
	"math/rand"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"

	"excellens/internal/formats"
)

func TestRowOrderBuilderAddBatchParity(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name      string
		resident  int
		positions []int
	}{
		{"contiguous", 64, []int{10, 11, 12, 13, 14, 15}},
		{"contiguous-over-resident", 16, func() []int {
			out := make([]int, 120)
			for i := range out {
				out[i] = 50 + i
			}
			return out
		}()},
		{"contiguous-then-spill", 16, func() []int {
			out := make([]int, 80)
			for i := 0; i < 40; i++ {
				out[i] = i
			}
			for i := 40; i < 80; i++ {
				out[i] = i * 2
			}
			return out
		}()},
		{"sparse-resident", 64, []int{2, 5, 9, 10, 14, 20}},
		{"spilled-increasing", 16, func() []int {
			out := make([]int, 100)
			for i := range out {
				out[i] = i * 3
			}
			return out
		}()},
		{"spilled-permuted", 32, rand.New(rand.NewSource(42)).Perm(250)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sourceRows := 1000
			quota := &QueryQuota{max: 16 << 20}
			b1, err := NewRowOrderBuilder(t.TempDir(), sourceRows, tc.resident, quota)
			if err != nil {
				t.Fatal(err)
			}
			defer b1.Abort()
			for _, pos := range tc.positions {
				if err := b1.Add(ctx, pos); err != nil {
					t.Fatal(err)
				}
			}
			want, err := b1.Finish(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer want.Close()

			b2, err := NewRowOrderBuilder(t.TempDir(), sourceRows, tc.resident, quota)
			if err != nil {
				t.Fatal(err)
			}
			defer b2.Abort()
			for i := 0; i < len(tc.positions); {
				step := min(17, len(tc.positions)-i)
				if err := b2.AddBatch(tc.positions[i : i+step]); err != nil {
					t.Fatal(err)
				}
				i += step
			}
			got, err := b2.Finish(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer got.Close()

			if got.Len() != want.Len() || got.Increasing() != want.Increasing() {
				t.Fatalf("len/increasing mismatch: got (%d,%v) want (%d,%v)", got.Len(), got.Increasing(), want.Len(), want.Increasing())
			}
			for i := 0; i < want.Len(); i++ {
				if got.At(i) != want.At(i) {
					t.Fatalf("At(%d) = %d, want %d", i, got.At(i), want.At(i))
				}
				pGot, okGot := got.Position(want.At(i))
				pWant, okWant := want.Position(want.At(i))
				if okGot != okWant || pGot != pWant {
					t.Fatalf("Position(%d) = (%d,%v), want (%d,%v)", want.At(i), pGot, okGot, pWant, okWant)
				}
			}
		})
	}

	b, err := NewRowOrderBuilder(t.TempDir(), 10, 4, &QueryQuota{max: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Abort()
	if err := b.AddBatch([]int{1, 1}); err == nil {
		t.Fatal("expected error on adjacent duplicate in AddBatch")
	}
	if err := b.AddBatch([]int{-1}); err == nil {
		t.Fatal("expected error on negative position in AddBatch")
	}
	bContig, err := NewRowOrderBuilder(t.TempDir(), 10, 4, &QueryQuota{max: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer bContig.Abort()
	if err := bContig.AddBatch([]int{7, 8, 9, 10}); err == nil {
		t.Fatal("expected error on out-of-range position after contiguous run in AddBatch")
	}
}

type countdownCancelCtx struct {
	context.Context
	remaining atomic.Int64
}

func (c *countdownCancelCtx) Err() error {
	if c.remaining.Add(-1) < 0 {
		return context.Canceled
	}
	return nil
}

func TestRowOrderBuilderAddBatchContextSpilledCancel(t *testing.T) {
	ctx := context.Background()
	const sourceRows = 50000

	newSpilledBuilder := func(t *testing.T) *RowOrderBuilder {
		t.Helper()
		b, err := NewRowOrderBuilder(t.TempDir(), sourceRows, 16, &QueryQuota{max: 16 << 20})
		if err != nil {
			t.Fatal(err)
		}
		seed := make([]int, 20)
		for i := range seed {
			seed[i] = i * 2
		}
		if err := b.AddBatchContext(ctx, seed); err != nil {
			t.Fatal(err)
		}
		if b.file == nil {
			t.Fatal("expected builder to spill to disk")
		}
		return b
	}

	t.Run("pre-cancelled", func(t *testing.T) {
		b := newSpilledBuilder(t)
		defer b.Abort()
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		before := b.count
		err := b.AddBatchContext(cctx, []int{100, 102, 104})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("AddBatchContext err = %v, want context.Canceled", err)
		}
		if b.count != before {
			t.Fatalf("count changed on pre-cancelled context: got %d, want %d", b.count, before)
		}
	})

	t.Run("mid-batch-4096-boundary", func(t *testing.T) {
		b := newSpilledBuilder(t)
		defer b.Abort()
		batch := make([]int, 10000)
		for i := range batch {
			batch[i] = 100 + i*2
		}
		// Allow entry check + i==0 check, then cancel at i==4096.
		cctx := &countdownCancelCtx{Context: ctx}
		cctx.remaining.Store(2)
		err := b.AddBatchContext(cctx, batch)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("AddBatchContext err = %v, want context.Canceled", err)
		}
		if b.count != 20+4096 {
			t.Fatalf("count = %d, want %d (stopped at 4096 boundary)", b.count, 20+4096)
		}
	})

	t.Run("trailing-sub-batch", func(t *testing.T) {
		b := newSpilledBuilder(t)
		defer b.Abort()
		batch := make([]int, 100)
		for i := range batch {
			batch[i] = 100 + i*2
		}
		// Allow entry check + i==0 check, then cancel on trailing ctx.Err().
		cctx := &countdownCancelCtx{Context: ctx}
		cctx.remaining.Store(2)
		err := b.AddBatchContext(cctx, batch)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("AddBatchContext err = %v, want context.Canceled", err)
		}
	})
}

func TestRowSorterPlainNumericTieBreakAndDirections(t *testing.T) {
	ctx := context.Background()
	for _, desc := range []bool{false, true} {
		for _, n := range []int{200, 20000} {
			name := "asc"
			if desc {
				name = "desc"
			}
			t.Run(name+"-"+strconv.Itoa(n), func(t *testing.T) {
				keys := []SortKey{{Column: 1, Mode: "number", Descending: desc}}
				s, _ := sortFixture(t, n, keys, 64<<20)
				vals := make([]SortValue, n)
				for i := 0; i < n; i++ {
					switch i % 5 {
					case 0:
						vals[i] = SortValue{Text: "9007199254740993.31", Number: 9007199254740993.31, IsNumber: true}
					case 1:
						vals[i] = SortValue{Text: "9007199254740993.30", Number: 9007199254740993.30, IsNumber: true}
					default:
						v := float64((i*7919)%n) - float64(n/2)
						vals[i] = SortValue{Text: strconv.FormatFloat(v, 'f', 0, 64), Number: v, IsNumber: true}
					}
					if err := s.Add(ctx, i, []SortValue{vals[i]}); err != nil {
						t.Fatal(err)
					}
				}
				if !s.plainNumeric {
					t.Fatal("expected plainNumeric tracking to stay true")
				}
				got := make([]int, 0, n)
				if err := s.Finish(ctx, func(idx int) error {
					got = append(got, idx)
					return nil
				}, nil); err != nil {
					t.Fatal(err)
				}
				if len(got) != n {
					t.Fatalf("got %d rows, want %d", len(got), n)
				}
				for i := 1; i < len(got); i++ {
					a := sortRecord{index: got[i-1], values: []SortValue{vals[got[i-1]]}}
					b := sortRecord{index: got[i], values: []SortValue{vals[got[i]]}}
					if compareSortRecords(a, b, keys) >= 0 {
						t.Fatalf("order violation at %d: %+v >= %+v", i, a, b)
					}
				}
			})
		}
	}
}

func TestRowProjectionMonotonicAndPageParity(t *testing.T) {
	ctx := context.Background()
	const count = 12000
	offsets := make([]RowOffset, count)
	for i := range offsets {
		offsets[i].Number = i*2 + 1
	}
	idx := NewRowIndex(offsets)
	pos := make([]int, 0, count)
	for i := 0; i < count; i += 2 {
		pos = append(pos, i)
	}
	base, err := NewRowOrder(ctx, t.TempDir(), count, pos)
	if err != nil {
		t.Fatal(err)
	}
	defer base.Close()
	vis, err := BuildAxisVisibility(ctx, AxisLayoutInput{
		RowStates: []SourceAxisRange{
			{Min: 1, Max: 100, Hidden: true, HiddenSet: true},
			{Min: 500, Max: 1500, Hidden: true, HiddenSet: true},
			{Min: 4000, Max: 9000, Hidden: true, HiddenSet: true},
		},
	}, "row", formats.ExcelRows, AxisViewSettings{})
	if err != nil {
		t.Fatal(err)
	}
	p, err := NewRowProjection(ctx, t.TempDir(), &idx, count*2, base, vis, 200, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	var want []int
	for _, src := range pos {
		num := idx.RowAt(src).Number
		if num > 200 && vis.Visible(num) {
			want = append(want, src)
		}
	}
	if p.Len() != len(want) {
		t.Fatalf("projection len = %d, want %d", p.Len(), len(want))
	}
	for _, tc := range [][2]int{{0, 0}, {0, 100}, {50, 500}, {p.Len() - 10, 100}, {p.Len(), 10}} {
		gotPage, err := p.Page(tc[0], tc[1])
		if err != nil {
			t.Fatal(err)
		}
		end := min(len(want), tc[0]+tc[1])
		if !slices.Equal(gotPage, want[tc[0]:end]) {
			t.Fatalf("RowProjection.Page(%d,%d) mismatch", tc[0], tc[1])
		}
	}
	for _, tc := range [][2]int{{0, 0}, {0, 200}, {123, 456}, {4000, 300}} {
		gotPage, err := vis.Page(tc[0], tc[1])
		if err != nil {
			t.Fatal(err)
		}
		for i, v := range gotPage {
			if wantAt := vis.At(tc[0] + i); v != wantAt {
				t.Fatalf("AxisVisibility.Page(%d,%d)[%d] = %d, want %d", tc[0], tc[1], i, v, wantAt)
			}
		}
	}
}
