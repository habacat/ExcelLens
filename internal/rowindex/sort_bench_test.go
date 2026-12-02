package rowindex

import (
	"context"
	"fmt"
	"hash/crc32"
	"io"
	"path/filepath"
	"strconv"
	"testing"
)

func BenchmarkCompareSortNumeric(b *testing.B) {
	b.Run("DistinctPlain", func(b *testing.B) {
		b.ReportAllocs()
		sink := 0
		for b.Loop() {
			sink += CompareSortNumeric("12345.67", "98765.43", 12345.67, 98765.43)
		}
		_ = sink
	})
	b.Run("DistinctPercent", func(b *testing.B) {
		b.ReportAllocs()
		sink := 0
		for b.Loop() {
			sink += CompareSortNumeric("12.5%", "98.5%", 0.125, 0.985)
		}
		_ = sink
	})
	b.Run("ValuesDistinctPlain", func(b *testing.B) {
		a := SortValue{Text: "12345.67", Number: 12345.67, IsNumber: true}
		c := SortValue{Text: "98765.43", Number: 98765.43, IsNumber: true}
		b.ReportAllocs()
		sink := 0
		for b.Loop() {
			sink += CompareSortNumericValues(a, c)
		}
		_ = sink
	})
}

func BenchmarkRowSorterChunkNumeric(b *testing.B) {
	const rows = 100000
	vals := make([]SortValue, rows)
	for i := range vals {
		v := float64((i*7919)%rows) + 0.25
		vals[i] = SortValue{
			Text:     strconv.FormatFloat(v, 'f', 2, 64),
			Number:   v,
			IsNumber: true,
		}
	}
	keys := []SortKey{{Column: 1, Mode: "number"}}
	dir := filepath.Join(b.TempDir(), "queries")
	quota := &QueryQuota{max: 64 << 20}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		s, err := NewRowSorter(dir, rows, keys, 64<<20, quota)
		if err != nil {
			b.Fatal(err)
		}
		s.items = make([]sortItem, rows)
		s.values = make([]SortValue, rows)
		copy(s.values, vals)
		for j := range rows {
			s.items[j] = sortItem{index: j, offset: j}
		}
		b.StartTimer()
		if err := s.sortChunk(context.Background()); err != nil {
			b.Fatal(err)
		}
		b.StopTimer()
		s.Abort()
	}
}

func BenchmarkRowSorterChunkText(b *testing.B) {
	const rows = 100000
	vals := make([]SortValue, rows)
	for i := range vals {
		t := fmt.Sprintf("item-%06d", (i*7919)%rows)
		vals[i] = SortValue{
			Text:   t,
			Folded: t,
		}
	}
	keys := []SortKey{{Column: 1, Mode: "text"}}
	dir := filepath.Join(b.TempDir(), "queries")
	quota := &QueryQuota{max: 64 << 20}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		s, err := NewRowSorter(dir, rows, keys, 64<<20, quota)
		if err != nil {
			b.Fatal(err)
		}
		s.items = make([]sortItem, rows)
		s.values = make([]SortValue, rows)
		copy(s.values, vals)
		for j := range rows {
			s.items[j] = sortItem{index: j, offset: j}
		}
		b.StartTimer()
		if err := s.sortChunk(context.Background()); err != nil {
			b.Fatal(err)
		}
		b.StopTimer()
		s.Abort()
	}
}

func BenchmarkRowOffsetBuilderSpill(b *testing.B) {
	const rows = MaxResidentRowOffsets + 50000
	dir := b.TempDir()
	b.ReportAllocs()
	for b.Loop() {
		builder := NewRowOffsetBuilder(dir, 4096)
		for i := range rows {
			if err := builder.Append(RowOffset{Number: i + 1, Start: int64(i * 64), End: int64(i*64 + 60)}); err != nil {
				b.Fatal(err)
			}
		}
		if err := builder.Finish(); err != nil {
			b.Fatal(err)
		}
		builder.Close()
	}
}

func BenchmarkWriteRowOffsetPerRowCRC(b *testing.B) {
	const rows = 100000
	offsets := make([]RowOffset, rows)
	for i := range offsets {
		offsets[i] = RowOffset{Number: i + 1, Start: int64(i * 64), End: int64(i*64 + 60)}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		h := crc32.NewIEEE()
		w := io.MultiWriter(io.Discard, h)
		var rec [DiskRowOffsetBytes]byte
		for _, r := range offsets {
			if err := WriteRowOffset(w, &rec, r); err != nil {
				b.Fatal(err)
			}
		}
		_ = h.Sum32()
	}
}

func BenchmarkWriteRowOffsetsBulkCRC(b *testing.B) {
	const rows = 100000
	offsets := make([]RowOffset, rows)
	for i := range offsets {
		offsets[i] = RowOffset{Number: i + 1, Start: int64(i * 64), End: int64(i*64 + 60)}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		h := crc32.NewIEEE()
		w := io.MultiWriter(io.Discard, h)
		if err := WriteRowOffsets(w, offsets); err != nil {
			b.Fatal(err)
		}
		_ = h.Sum32()
	}
}
