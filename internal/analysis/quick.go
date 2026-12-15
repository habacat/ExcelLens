package analysis

import (
	"errors"
	"math/big"

	"excellens/internal/formats"
)

// QuickSummary preserves the exact arithmetic of the shared accumulators.
// An empty series has sum 0, but no average or extrema. Row numbers are source
// coordinates, even when input arrives in a filtered or descending view.
type QuickSummary struct {
	Count      int64  `json:"count"`
	Sum        string `json:"sum"`
	Average    string `json:"average"`
	Minimum    string `json:"minimum"`
	Maximum    string `json:"maximum"`
	MinimumRow int    `json:"minimumRow"`
	MaximumRow int    `json:"maximumRow"`
}

type QuickSegment struct {
	First    int          `json:"first"`
	Last     int          `json:"last"`
	FirstRow int          `json:"firstRow"`
	LastRow  int          `json:"lastRow"`
	Summary  QuickSummary `json:"summary"`
}

// ExactStats keeps first-in-view ties and immutable numeric snapshots. Status
// and profile reports historically allow arbitrary rational sums. QuickSeries
// additionally checks the analysis limit before publishing either accumulator.
type ExactStats struct {
	Count                  int64
	Sum, Minimum, Maximum  ExactNum
	MinimumRow, MaximumRow int
}

func (a *ExactStats) Add(row int, value ExactNum) {
	a.Sum = a.Sum.addExact(value)
	if a.Count == 0 || value.Cmp(a.Minimum) < 0 {
		a.Minimum, a.MinimumRow = value, row
	}
	if a.Count == 0 || value.Cmp(a.Maximum) > 0 {
		a.Maximum, a.MaximumRow = value, row
	}
	a.Count++
}

func (a *ExactStats) summary() (QuickSummary, error) {
	if a.Count == 0 {
		return QuickSummary{Sum: "0"}, nil
	}
	_, average, err := ExactAverage(a.Sum, a.Count)
	if err != nil {
		return QuickSummary{}, err
	}
	return QuickSummary{Count: a.Count, Sum: a.Sum.ExactString(),
		Average: average, Minimum: a.Minimum.ExactString(), Maximum: a.Maximum.ExactString(),
		MinimumRow: a.MinimumRow, MaximumRow: a.MaximumRow}, nil
}

// QuickSeries consumes every selected row exactly once, including nil values.
// Consecutive visual positions form balanced, non-overlapping segments; nil
// is unavailable, never zero. Memory depends on the fixed segment budget.
type QuickSeries struct {
	rows, seen int
	total      ExactStats
	parts      []ExactStats
	segments   []QuickSegment
}

func NewQuickSeries(rows, segments int) (*QuickSeries, error) {
	if rows < 0 || rows > formats.SelectionQuickCells || segments < 1 || segments > formats.SelectionQuickSegments {
		return nil, errors.New("快速分析行数或分段数无效")
	}
	n := min(rows, segments)
	return &QuickSeries{rows: rows, parts: make([]ExactStats, n), segments: make([]QuickSegment, n)}, nil
}

func (s *QuickSeries) Add(row int, value *big.Rat) error {
	return s.AddExact(row, ExactNumFromRat(value), value != nil)
}

// AddExact also advances the visual position for an unavailable value.
func (s *QuickSeries) AddExact(row int, value ExactNum, valid bool) error {
	if row < 1 || s.seen >= s.rows {
		return errors.New("快速分析实际行数与选区不符")
	}
	at := int(int64(s.seen) * int64(len(s.parts)) / int64(s.rows))
	if valid {
		total, part := s.total, s.parts[at]
		total.Add(row, value)
		if err := checkRational(total.Sum.rat); err != nil {
			return err
		}
		part.Add(row, value)
		if err := checkRational(part.Sum.rat); err != nil {
			return err
		}
		s.total, s.parts[at] = total, part
	}
	p := &s.segments[at]
	if p.First == 0 {
		p.First, p.FirstRow = s.seen+1, row
	}
	p.Last, p.LastRow = s.seen+1, row
	s.seen++
	return nil
}

func (s *QuickSeries) Result() (QuickSummary, []QuickSegment, error) {
	if s.seen != s.rows {
		return QuickSummary{}, nil, errors.New("快速分析读取不完整，未发布部分结果")
	}
	total, err := s.total.summary()
	if err != nil {
		return QuickSummary{}, nil, err
	}
	parts := append([]QuickSegment{}, s.segments...)
	for i := range parts {
		summary, err := s.parts[i].summary()
		if err != nil {
			return QuickSummary{}, nil, err
		}
		parts[i].Summary = summary
	}
	return total, parts, nil
}
