package rowindex

import (
	"bytes"
	"context"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
)

func TestCompareSortNumericValuesAndPercent(t *testing.T) {
	vals := []SortValue{
		{Text: "-100.5", Number: -100.5, IsNumber: true},
		{Text: "(2.00)", Number: -2.0, IsNumber: true},
		{Text: "0", Number: 0, IsNumber: true},
		{Text: "0.57", Number: 0.57, IsNumber: true},
		{Text: "57%", Number: 0.57, IsNumber: true, IsPercent: true},
		{Text: "57% ", Number: 0.57, IsNumber: true, IsPercent: true},
		{Text: "57%\u00a0", Number: 0.57, IsNumber: true, IsPercent: true},
		{Text: "57.00000000000001%", Number: 0.5700000000000001, IsNumber: true, IsPercent: true},
		{Text: "1234.50", Number: 1234.50, IsNumber: true},
		{Text: "9007199254740993.30", Number: 9007199254740994, IsNumber: true},
		{Text: "9007199254740993.31", Number: 9007199254740994, IsNumber: true},
	}
	for i, a := range vals {
		for j, b := range vals {
			got1 := CompareSortNumeric(a.Text, b.Text, a.Number, b.Number)
			got2 := CompareSortNumericValues(a, b)
			if got1 != got2 {
				t.Fatalf("mismatch for (%d:%q, %d:%q): CompareSortNumeric=%d, CompareSortNumericValues=%d",
					i, a.Text, j, b.Text, got1, got2)
			}
		}
	}
	// Verify close percent tie resolution
	if cmp := CompareSortNumericValues(vals[3], vals[4]); cmp != 0 {
		t.Fatalf("0.57 vs 57%% = %d, want 0", cmp)
	}
	if cmp := CompareSortNumericValues(vals[3], vals[7]); cmp >= 0 {
		t.Fatalf("0.57 vs 57.00000000000001%% = %d, want < 0", cmp)
	}
	if cmp := CompareSortNumericValues(vals[9], vals[10]); cmp >= 0 {
		t.Fatalf("high-precision float tie = %d, want < 0", cmp)
	}
	// Verify CompareSortValues categories: numbers before text, blanks last even when descending.
	keys := []SortKey{{Column: 1, Mode: "number", Descending: true}}
	numVal := []SortValue{{Text: "10", Number: 10, IsNumber: true}}
	txtVal := []SortValue{{Text: "abc", Folded: "abc"}}
	blankVal := []SortValue{{Text: ""}}
	if CompareSortValues(numVal, txtVal, keys) >= 0 {
		t.Fatal("numbers must precede text even when descending")
	}
	if CompareSortValues(txtVal, blankVal, keys) >= 0 {
		t.Fatal("blanks must sort last even when descending")
	}
}

func TestParallelChunkSortMatchesReferenceDeterministically(t *testing.T) {
	const rows = 25000 // well above parallelSortMinItems (8192) and parallelMergeMinItems (16384)
	cases := []struct {
		name string
		keys []SortKey
	}{
		{"SingleNumericAsc", []SortKey{{Column: 1, Mode: "number"}}},
		{"SingleNumericDesc", []SortKey{{Column: 1, Mode: "number", Descending: true}}},
		{"SingleTextAsc", []SortKey{{Column: 1, Mode: "text"}}},
		{"SingleNaturalDesc", []SortKey{{Column: 1, Mode: "natural", Descending: true}}},
		{"MultiKeyMixed", []SortKey{
			{Column: 1, Mode: "number"},
			{Column: 2, Mode: "natural", Descending: true},
			{Column: 3, Mode: "text"},
		}},
	}

	amounts := []string{
		"9007199254740993.31", "9007199254740993.30",
		"57%", "0.57", "57.00000000000001%",
		"(2.00)", "￥1,234.50", "0", "", "NaN",
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := sortFixture(t, rows, tc.keys, 64<<20)
			ref := make([]sortRecord, rows)
			for i := 0; i < rows; i++ {
				vals := make([]SortValue, len(tc.keys))
				for k, key := range tc.keys {
					var text string
					switch key.Mode {
					case "number":
						if i%5 == 0 {
							text = amounts[(i*17+k*3)%len(amounts)]
						} else {
							text = strconv.FormatFloat(float64((i*7919+k*13)%10000)-5000.25, 'f', 2, 64)
						}
					case "natural":
						text = fmt.Sprintf("item%03d-part%d", (i*997)%250, i%19)
					default:
						text = fmt.Sprintf("val-%04d", (i*3571)%500)
					}
					vals[k] = makeTestSortValue(text, key.Mode)
				}
				if err := s.Add(context.Background(), i, vals); err != nil {
					t.Fatal(err)
				}
				ref[i] = sortRecord{index: i, values: append([]SortValue(nil), vals...)}
			}
			// Sort reference sequentially with compareSortRecords
			slices.SortFunc(ref, func(a, b sortRecord) int {
				return compareSortRecords(a, b, tc.keys)
			})
			var got []int
			if err := s.Finish(context.Background(), func(pos int) error {
				got = append(got, pos)
				return nil
			}, nil); err != nil {
				t.Fatal(err)
			}
			if len(got) != rows {
				t.Fatalf("got %d rows, want %d", len(got), rows)
			}
			for i := range rows {
				if got[i] != ref[i].index {
					t.Fatalf("position %d: got source %d, want %d", i, got[i], ref[i].index)
				}
			}
		})
	}
}

func TestEncodeDecodeWriteRowOffsetsAndBuilderBatch(t *testing.T) {
	rows := make([]RowOffset, 3500)
	for i := range rows {
		rows[i] = RowOffset{
			Number: i + 1,
			Start:  int64(i) * 128,
			End:    int64(i)*128 + 120,
		}
	}

	// 1. EncodeRowOffsets & DecodeRowOffsets roundtrip + bounds checks
	prefix := []byte("HDR!")
	encoded := EncodeRowOffsets(prefix, rows)
	if len(encoded) != len(prefix)+len(rows)*DiskRowOffsetBytes {
		t.Fatalf("encoded len = %d, want %d", len(encoded), len(prefix)+len(rows)*DiskRowOffsetBytes)
	}
	payload := encoded[len(prefix):]

	decoded := make([]RowOffset, len(rows)+5)
	n := DecodeRowOffsets(append(payload, 0xFF, 0xFE), decoded) // trailing partial bytes ignored
	if n != len(rows) {
		t.Fatalf("decoded count = %d, want %d", n, len(rows))
	}
	for i := range rows {
		if decoded[i] != rows[i] {
			t.Fatalf("row %d: got %+v, want %+v", i, decoded[i], rows[i])
		}
	}
	// Smaller dst truncates cleanly
	small := make([]RowOffset, 7)
	if got := DecodeRowOffsets(payload, small); got != 7 || small[6] != rows[6] {
		t.Fatalf("bounded decode failed: got=%d row6=%+v", got, small[6])
	}
	if got := DecodeRowOffsets(payload[:19], small); got != 0 {
		t.Fatalf("short src decode = %d, want 0", got)
	}

	// 2. WriteRowOffsets & RowIndex.WriteOffsets match per-row WriteRowOffset byte-for-byte
	var refBuf bytes.Buffer
	refCRC := crc32.NewIEEE()
	var rec [DiskRowOffsetBytes]byte
	for _, r := range rows {
		if err := WriteRowOffset(io.MultiWriter(&refBuf, refCRC), &rec, r); err != nil {
			t.Fatal(err)
		}
	}

	var bulkBuf bytes.Buffer
	bulkCRC := crc32.NewIEEE()
	if err := WriteRowOffsets(io.MultiWriter(&bulkBuf, bulkCRC), rows); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(bulkBuf.Bytes(), refBuf.Bytes()) || bulkCRC.Sum32() != refCRC.Sum32() {
		t.Fatal("WriteRowOffsets output or CRC32 diverged from WriteRowOffset")
	}

	// Resident RowIndex.WriteOffsets
	resIdx := NewRowIndex(rows)
	var resBuf bytes.Buffer
	if err := resIdx.WriteOffsets(&resBuf); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(resBuf.Bytes(), refBuf.Bytes()) {
		t.Fatal("resident RowIndex.WriteOffsets mismatch")
	}

	// Mapped RowIndex.WriteOffsets
	mapPath := filepath.Join(t.TempDir(), "rows.idx")
	if err := os.WriteFile(mapPath, append([]byte("01234567"), refBuf.Bytes()...), 0600); err != nil {
		t.Fatal(err)
	}
	mappedIdx, err := MapIndexRows(mapPath, 8, len(rows))
	if err != nil {
		t.Fatal(err)
	}
	defer mappedIdx.ReleaseMapping()
	var mapBuf bytes.Buffer
	if err := mappedIdx.WriteOffsets(&mapBuf); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(mapBuf.Bytes(), refBuf.Bytes()) {
		t.Fatal("mapped RowIndex.WriteOffsets mismatch")
	}

	// ODS run-compressed RowIndex.WriteOffsets (including truncation)
	odsIdx := NewODSRowIndex([]ODSRowSpan{
		{First: 1, Position: 0, Count: 1700, Start: 10, End: 50},
		{First: 1701, Position: 1700, Count: 500, Start: 50, End: 90},
	}, 2200).Truncate(1850)
	var odsWant, odsGot bytes.Buffer
	for _, r := range odsIdx.RowOffsets() {
		if err := WriteRowOffset(&odsWant, &rec, r); err != nil {
			t.Fatal(err)
		}
	}
	if err := odsIdx.WriteOffsets(&odsGot); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(odsGot.Bytes(), odsWant.Bytes()) {
		t.Fatal("ODS RowIndex.WriteOffsets mismatch")
	}

	// 3. RowOffsetBuilder Append vs AppendBatch across MaxResidentRowOffsets spill
	const totalSpill = MaxResidentRowOffsets + 1000
	dir := t.TempDir()
	b1 := NewRowOffsetBuilder(dir, 1024)
	defer b1.Close()
	b2 := NewRowOffsetBuilder(dir, 1024)
	defer b2.Close()

	batch := make([]RowOffset, 0, 512)
	for i := 0; i < totalSpill; i++ {
		r := RowOffset{Number: i + 1, Start: int64(i * 32), End: int64(i*32 + 28)}
		if err := b1.Append(r); err != nil {
			t.Fatal(err)
		}
		batch = append(batch, r)
		if len(batch) == cap(batch) || i == totalSpill-1 {
			if err := b2.AppendBatch(batch); err != nil {
				t.Fatal(err)
			}
			batch = batch[:0]
		}
	}
	if err := b1.Finish(); err != nil {
		t.Fatal(err)
	}
	if err := b2.Finish(); err != nil {
		t.Fatal(err)
	}
	if b1.Count() != totalSpill || b2.Count() != totalSpill || b1.SpillFile() == nil || b2.SpillFile() == nil {
		t.Fatal("builders did not spill as expected")
	}
	d1, err := os.ReadFile(b1.SpillFile().Name())
	if err != nil {
		t.Fatal(err)
	}
	d2, err := os.ReadFile(b2.SpillFile().Name())
	if err != nil {
		t.Fatal(err)
	}
	if len(d1) != totalSpill*DiskRowOffsetBytes || !bytes.Equal(d1, d2) {
		t.Fatalf("spill files mismatch: len1=%d len2=%d", len(d1), len(d2))
	}
}

func TestRowOffsetBuilderCloseIdempotent(t *testing.T) {
	dir := t.TempDir()

	// 1. Resident builder: calling Close twice is a safe no-op.
	res := NewRowOffsetBuilder(dir, 16)
	if err := res.Append(RowOffset{Number: 1, Start: 0, End: 10}); err != nil {
		t.Fatal(err)
	}
	res.Close()
	res.Close()
	if res.SpillFile() != nil {
		t.Fatal("resident builder SpillFile should remain nil")
	}

	// 2. Spilled builder: first Close deletes temp file and clears b.file;
	// second Close is strictly idempotent and must not touch the old path.
	spilled := NewRowOffsetBuilder(dir, 1024)
	batch := make([]RowOffset, MaxResidentRowOffsets+8)
	for i := range batch {
		batch[i] = RowOffset{Number: i + 1, Start: int64(i * 16), End: int64(i*16 + 12)}
	}
	if err := spilled.AppendBatch(batch); err != nil {
		t.Fatal(err)
	}
	if err := spilled.Finish(); err != nil {
		t.Fatal(err)
	}
	sf := spilled.SpillFile()
	if sf == nil {
		t.Fatal("expected spilled builder to have a spill file")
	}
	spillPath := sf.Name()
	if _, err := os.Stat(spillPath); err != nil {
		t.Fatalf("expected spill file to exist: %v", err)
	}

	spilled.Close()
	if spilled.SpillFile() != nil {
		t.Fatal("SpillFile() must be nil after Close()")
	}
	if _, err := os.Stat(spillPath); !os.IsNotExist(err) {
		t.Fatalf("expected spill file to be removed after Close(), stat err=%v", err)
	}

	// Recreate a sentinel file at the former spill path to prove a second
	// Close() does not attempt os.Remove(name) again.
	if err := os.WriteFile(spillPath, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	spilled.Close()
	if spilled.SpillFile() != nil {
		t.Fatal("SpillFile() must remain nil after second Close()")
	}
	if data, err := os.ReadFile(spillPath); err != nil || string(data) != "keep" {
		t.Fatalf("second Close() altered recreated file at old spill path: data=%q err=%v", data, err)
	}
}

func TestRowOffsetBuilderAppendBatchLargeDirectSpill(t *testing.T) {
	maxBufRows := rowOffsetSpillBufBytes / DiskRowOffsetBytes
	// Exercise crossing MaxResidentRowOffsets, partial buffer fill -> full flush,
	// multi-buffer direct writes (batch >= maxBufRows), and exact-buffer-multiple batches.
	total := MaxResidentRowOffsets + maxBufRows*2 + 137
	all := make([]RowOffset, total)
	for i := range all {
		all[i] = RowOffset{
			Number: i + 1,
			Start:  int64(i) * 40,
			End:    int64(i)*40 + 36,
		}
	}

	dir := t.TempDir()
	b := NewRowOffsetBuilder(dir, 1024)
	defer b.Close()

	// 1. Cross resident limit + leave partial spill buffer.
	cut1 := MaxResidentRowOffsets + 17
	if err := b.AppendBatch(all[:cut1]); err != nil {
		t.Fatal(err)
	}
	// 2. Append a batch larger than the spill buffer while bufLen > 0.
	cut2 := cut1 + maxBufRows + 53
	if err := b.AppendBatch(all[cut1:cut2]); err != nil {
		t.Fatal(err)
	}
	// 3. Fill to an exact buffer boundary, then append an exact maxBufRows batch
	// so the b.bufLen == 0 && len(rows) >= maxBufRows fast path is hit directly.
	if err := b.Finish(); err != nil {
		t.Fatal(err)
	}
	cut3 := cut2 + maxBufRows
	if err := b.AppendBatch(all[cut2:cut3]); err != nil {
		t.Fatal(err)
	}
	// 4. Append remaining tail.
	if err := b.AppendBatch(all[cut3:]); err != nil {
		t.Fatal(err)
	}
	if err := b.Finish(); err != nil {
		t.Fatal(err)
	}
	if b.Count() != total || b.SpillFile() == nil {
		t.Fatalf("unexpected count=%d spill=%v", b.Count(), b.SpillFile())
	}

	got, err := os.ReadFile(b.SpillFile().Name())
	if err != nil {
		t.Fatal(err)
	}
	var want bytes.Buffer
	if err := WriteRowOffsets(&want, all); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want.Bytes()) {
		t.Fatalf("large batch spill mismatch: got %d bytes, want %d bytes", len(got), want.Len())
	}
}

type shortWriter struct {
	limit int
}

func (w shortWriter) Write(p []byte) (int, error) {
	if len(p) > w.limit {
		return w.limit, nil
	}
	return len(p), nil
}

func TestRowOffsetStream(t *testing.T) {
	total := rowOffsetChunkRows*3 + 319
	rows := make([]RowOffset, total)
	for i := range rows {
		rows[i] = RowOffset{Number: i + 1, Start: int64(i * 64), End: int64(i*64 + 55)}
	}
	var want bytes.Buffer
	if err := WriteRowOffsets(&want, rows); err != nil {
		t.Fatal(err)
	}

	// 1. Mixed Write and WriteBatch (small, huge > chunk, exact chunk, tail)
	var got bytes.Buffer
	stream := NewRowOffsetStream(&got)
	for i := range 25 {
		if err := stream.Write(rows[i]); err != nil {
			t.Fatal(err)
		}
	}
	if err := stream.WriteBatch(rows[25 : 25+rowOffsetChunkRows*2+10]); err != nil {
		t.Fatal(err)
	}
	if err := stream.Flush(); err != nil {
		t.Fatal(err)
	}
	// Now s.n == 0 and remaining >= rowOffsetChunkRows -> hits direct chunk loop.
	if err := stream.WriteBatch(rows[25+rowOffsetChunkRows*2+10:]); err != nil {
		t.Fatal(err)
	}
	if err := stream.Flush(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Bytes(), want.Bytes()) {
		t.Fatalf("RowOffsetStream output mismatch: got %d bytes, want %d bytes", got.Len(), want.Len())
	}

	// 2. Reset reuses the stream with zero allocations on steady-state writes.
	stream.Reset(io.Discard)
	allocs := testing.AllocsPerRun(50, func() {
		stream.Reset(io.Discard)
		if err := stream.WriteBatch(rows[:rowOffsetChunkRows+17]); err != nil {
			t.Fatal(err)
		}
		if err := stream.Write(rows[0]); err != nil {
			t.Fatal(err)
		}
		if err := stream.Flush(); err != nil {
			t.Fatal(err)
		}
	})
	if allocs != 0 {
		t.Fatalf("RowOffsetStream steady-state allocated %.0f times, want 0", allocs)
	}

	// 3. Short write reports io.ErrShortWrite.
	stream.Reset(shortWriter{limit: 5})
	if err := stream.Write(rows[0]); err != nil {
		t.Fatal(err)
	}
	if err := stream.Flush(); err != io.ErrShortWrite {
		t.Fatalf("expected io.ErrShortWrite, got %v", err)
	}
}
