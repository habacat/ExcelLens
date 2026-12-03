package rowindex

import (
	"encoding/binary"
	"errors"
	"io"
	"iter"
	"os"
	"runtime"
	"slices"
	"sort"
	"sync"
)

// MaxResidentRowOffsets limits the heap used by a published worksheet index.
// Larger indexes map the same checksummed 20-byte records on disk.
const MaxResidentRowOffsets = 1 << 18
const DiskRowOffsetBytes = 20

const (
	// rowOffsetChunkRows is sized at 1600 * 20 = 32,000 bytes (~32 KiB) so bulk
	// offset writes feed large contiguous slices to io.Writer / crc32.Update
	// (well above the 64-byte hardware PCLMULQDQ SIMD threshold).
	rowOffsetChunkRows = 1600
	// rowOffsetSpillBufBytes is an exact multiple of DiskRowOffsetBytes (~1 MiB)
	// for zero-interface-dispatch chunked spill writes.
	rowOffsetSpillBufBytes = 52428 * DiskRowOffsetBytes
)

type RowOffset struct {
	Number int
	Start  int64
	End    int64
}

// ODSRowSpan describes a run of identical physical rows in an ODS worksheet.
type ODSRowSpan struct {
	First, Position, Count int
	Start, End             int64
}

// RowIndex provides uniform read-only row positions across resident, mmap and
// ODS run-compressed storage modes.
type RowIndex struct {
	odsRuns  []ODSRowSpan
	odsCount int
	resident []RowOffset
	records  []byte
	mapping  *mappedRowIndex
}

// NewRowIndex takes ownership of sorted source offsets in memory.
func NewRowIndex(rows []RowOffset) RowIndex {
	return RowIndex{resident: rows}
}

// NewODSRowIndex creates a run-compressed ODS row index.
func NewODSRowIndex(runs []ODSRowSpan, count int) RowIndex {
	if runs == nil {
		runs = []ODSRowSpan{}
	}
	return RowIndex{odsRuns: runs, odsCount: count}
}

type mappedRowIndex struct {
	data []byte
}

func (m *mappedRowIndex) release() {
	_ = UnmapFile(m.data)
	m.data = nil
}

func MapIndexRows(path string, start, count int) (RowIndex, error) {
	f, err := os.Open(path)
	if err != nil {
		return RowIndex{}, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return RowIndex{}, err
	}
	if start < 0 || int64(start) > st.Size() || count < 0 || int64(count) > (st.Size()-int64(start))/DiskRowOffsetBytes {
		return RowIndex{}, errors.New("行索引映射范围无效")
	}
	data, err := MapFile(f, st.Size())
	if err != nil {
		return RowIndex{}, err
	}
	m := &mappedRowIndex{data: data}
	// The owner is retained by SheetIndex and every active iterator. No mapping
	// is unmapped while a query still owns its immutable SheetIndex snapshot.
	runtime.SetFinalizer(m, (*mappedRowIndex).release)
	end := start + count*DiskRowOffsetBytes
	return RowIndex{mapping: m, records: data[start:end:end]}, nil
}

func IndexRowsStart(dimension string) int { return 8 + 4 + len(dimension) + 4 + 4 + 8 + 8 }

func (idx *RowIndex) RowsMapped() bool { return idx.mapping != nil }

// ReleaseMapping deterministically releases a file mapping when its owner is
// known to have no live views (for example in test cleanup on Windows).
func (idx *RowIndex) ReleaseMapping() {
	if idx == nil || idx.mapping == nil {
		return
	}
	m := idx.mapping
	idx.mapping = nil
	idx.records = nil
	runtime.SetFinalizer(m, nil)
	m.release()
}

func (idx *RowIndex) ODSRuns() []ODSRowSpan { return idx.odsRuns }

func (idx *RowIndex) ODSRunAt(i int) ODSRowSpan { return idx.odsRunAt(i) }

func (idx *RowIndex) RowCount() int {
	if idx.odsRuns != nil {
		return idx.odsCount
	}
	if idx.RowsMapped() {
		return len(idx.records) / DiskRowOffsetBytes
	}
	return len(idx.resident)
}

func (idx *RowIndex) odsRunAt(i int) ODSRowSpan {
	at := sort.Search(len(idx.odsRuns), func(j int) bool { return idx.odsRuns[j].Position+idx.odsRuns[j].Count > i })
	return idx.odsRuns[at]
}

func (idx *RowIndex) RowAt(i int) RowOffset {
	if idx.odsRuns != nil {
		if i < 0 || i >= idx.odsCount {
			panic("row index out of range")
		}
		r := idx.odsRunAt(i)
		return RowOffset{Number: r.First + i - r.Position, Start: r.Start, End: r.End}
	}
	if !idx.RowsMapped() {
		return idx.resident[i]
	}
	if i < 0 || i >= idx.RowCount() {
		panic("row index out of range")
	}
	start := i * DiskRowOffsetBytes
	b := idx.records[start : start+DiskRowOffsetBytes]
	row := RowOffset{Number: int(binary.LittleEndian.Uint32(b)), Start: int64(binary.LittleEndian.Uint64(b[4:])), End: int64(binary.LittleEndian.Uint64(b[12:]))}
	runtime.KeepAlive(idx.mapping)
	return row
}

func (idx *RowIndex) RowOffsets() iter.Seq2[int, RowOffset] {
	return func(yield func(int, RowOffset) bool) {
		for i := range idx.RowCount() {
			if !yield(i, idx.RowAt(i)) {
				return
			}
		}
	}
}

// Truncate returns a shallow view restricted to the first limit indexed rows.
func (idx RowIndex) Truncate(limit int) RowIndex {
	count := max(0, min(limit, idx.RowCount()))
	if idx.odsRuns != nil {
		idx.odsCount = count
		return idx
	}
	if idx.RowsMapped() {
		end := count * DiskRowOffsetBytes
		idx.records = idx.records[:end:end]
	} else {
		idx.resident = idx.resident[:count:count]
	}
	return idx
}

// EncodeRowOffsets appends rows encoded as 20-byte little-endian disk records
// to dst and returns the extended slice.
func EncodeRowOffsets(dst []byte, rows []RowOffset) []byte {
	if len(rows) == 0 {
		return dst
	}
	need := len(rows) * DiskRowOffsetBytes
	start := len(dst)
	dst = slices.Grow(dst, need)[:start+need]
	out := dst[start:]
	_ = out[need-1]
	pos := 0
	for _, row := range rows {
		binary.LittleEndian.PutUint32(out[pos:], uint32(row.Number))
		binary.LittleEndian.PutUint64(out[pos+4:], uint64(row.Start))
		binary.LittleEndian.PutUint64(out[pos+12:], uint64(row.End))
		pos += DiskRowOffsetBytes
	}
	return dst
}

// DecodeRowOffsets decodes up to min(len(src)/DiskRowOffsetBytes, len(dst))
// 20-byte disk records from src into dst and returns the number of decoded rows.
func DecodeRowOffsets(src []byte, dst []RowOffset) int {
	n := min(len(src)/DiskRowOffsetBytes, len(dst))
	if n <= 0 {
		return 0
	}
	_ = src[n*DiskRowOffsetBytes-1]
	_ = dst[n-1]
	pos := 0
	for i := 0; i < n; i++ {
		dst[i] = RowOffset{
			Number: int(binary.LittleEndian.Uint32(src[pos:])),
			Start:  int64(binary.LittleEndian.Uint64(src[pos+4:])),
			End:    int64(binary.LittleEndian.Uint64(src[pos+12:])),
		}
		pos += DiskRowOffsetBytes
	}
	return n
}

var rowOffsetChunkPool = sync.Pool{
	New: func() any {
		return new([rowOffsetChunkRows * DiskRowOffsetBytes]byte)
	},
}

// WriteRowOffsets encodes and writes rows to w in large contiguous chunks
// (~32 KiB) so downstream buffered writers and CRC32 hashers receive
// SIMD-friendly slices without per-row interface dispatch.
func WriteRowOffsets(w io.Writer, rows []RowOffset) error {
	if len(rows) == 0 {
		return nil
	}
	chunk := rowOffsetChunkPool.Get().(*[rowOffsetChunkRows * DiskRowOffsetBytes]byte)
	defer rowOffsetChunkPool.Put(chunk)
	for len(rows) > 0 {
		batch := min(len(rows), rowOffsetChunkRows)
		encoded := EncodeRowOffsets(chunk[:0], rows[:batch])
		if _, err := w.Write(encoded); err != nil {
			return err
		}
		rows = rows[batch:]
	}
	return nil
}

// RowOffsetStream buffers 20-byte RowOffset disk records and flushes contiguous
// ~32 KiB slices to an underlying io.Writer without per-row interface dispatch
// or allocations. Call Reset to reuse the buffer across writers.
type RowOffsetStream struct {
	w   io.Writer
	n   int
	buf [rowOffsetChunkRows * DiskRowOffsetBytes]byte
}

// NewRowOffsetStream returns a buffered row offset stream targeting w.
func NewRowOffsetStream(w io.Writer) *RowOffsetStream {
	return &RowOffsetStream{w: w}
}

// Reset retargets s to w and discards any unflushed bytes.
func (s *RowOffsetStream) Reset(w io.Writer) {
	s.w = w
	s.n = 0
}

// Write encodes row into the stream buffer, flushing automatically when full.
func (s *RowOffsetStream) Write(row RowOffset) error {
	if s.n+DiskRowOffsetBytes > len(s.buf) {
		if err := s.Flush(); err != nil {
			return err
		}
	}
	out := s.buf[s.n : s.n+DiskRowOffsetBytes]
	_ = out[DiskRowOffsetBytes-1]
	binary.LittleEndian.PutUint32(out[0:], uint32(row.Number))
	binary.LittleEndian.PutUint64(out[4:], uint64(row.Start))
	binary.LittleEndian.PutUint64(out[12:], uint64(row.End))
	s.n += DiskRowOffsetBytes
	return nil
}

// WriteBatch encodes and writes rows in contiguous chunks, flushing full
// chunks directly without intermediate copies.
func (s *RowOffsetStream) WriteBatch(rows []RowOffset) error {
	for len(rows) > 0 {
		if s.n == 0 && len(rows) >= rowOffsetChunkRows {
			for len(rows) >= rowOffsetChunkRows {
				encoded := EncodeRowOffsets(s.buf[:0], rows[:rowOffsetChunkRows])
				s.n = len(encoded)
				if err := s.Flush(); err != nil {
					return err
				}
				rows = rows[rowOffsetChunkRows:]
			}
			if len(rows) == 0 {
				return nil
			}
		}
		freeRows := (len(s.buf) - s.n) / DiskRowOffsetBytes
		if freeRows == 0 {
			if err := s.Flush(); err != nil {
				return err
			}
			freeRows = rowOffsetChunkRows
		}
		take := min(len(rows), freeRows)
		encoded := EncodeRowOffsets(s.buf[:s.n], rows[:take])
		s.n = len(encoded)
		rows = rows[take:]
		if s.n == len(s.buf) {
			if err := s.Flush(); err != nil {
				return err
			}
		}
	}
	return nil
}

// Flush writes all buffered bytes to the underlying writer.
func (s *RowOffsetStream) Flush() error {
	if s.n == 0 {
		return nil
	}
	want := s.n
	s.n = 0
	written, err := s.w.Write(s.buf[:want])
	if err != nil {
		return err
	}
	if written != want {
		return io.ErrShortWrite
	}
	return nil
}

// WriteOffsets serializes all row offsets in idx to w using large contiguous
// chunks across resident, memory-mapped, and ODS run-compressed modes.
func (idx *RowIndex) WriteOffsets(w io.Writer) error {
	if idx.odsRuns != nil {
		chunk := rowOffsetChunkPool.Get().(*[rowOffsetChunkRows * DiskRowOffsetBytes]byte)
		defer rowOffsetChunkPool.Put(chunk)
		buf := chunk[:0]
		emitted := 0
		for _, r := range idx.odsRuns {
			if emitted >= idx.odsCount {
				break
			}
			take := min(r.Count, idx.odsCount-emitted)
			for j := 0; j < take; j++ {
				if len(buf) == len(chunk) {
					if _, err := w.Write(buf); err != nil {
						return err
					}
					buf = chunk[:0]
				}
				off := len(buf)
				buf = buf[:off+DiskRowOffsetBytes]
				binary.LittleEndian.PutUint32(buf[off:], uint32(r.First+j))
				binary.LittleEndian.PutUint64(buf[off+4:], uint64(r.Start))
				binary.LittleEndian.PutUint64(buf[off+12:], uint64(r.End))
			}
			emitted += take
		}
		if len(buf) > 0 {
			if _, err := w.Write(buf); err != nil {
				return err
			}
		}
		return nil
	}
	if idx.RowsMapped() {
		defer runtime.KeepAlive(idx.mapping)
		data := idx.records
		const step = 64 << 10
		for len(data) > 0 {
			n := min(len(data), step)
			if _, err := w.Write(data[:n]); err != nil {
				return err
			}
			data = data[n:]
		}
		return nil
	}
	return WriteRowOffsets(w, idx.resident)
}

// RowOffsetBuilder accumulates sorted row offsets in memory and spills to a
// temporary file once MaxResidentRowOffsets is exceeded.
type RowOffsetBuilder struct {
	rows   []RowOffset
	file   *os.File
	buf    []byte
	bufLen int
	count  int
	dir    string
}

func NewRowOffsetBuilder(dir string, initialCap int) RowOffsetBuilder {
	return RowOffsetBuilder{rows: make([]RowOffset, 0, initialCap), dir: dir}
}

func (b *RowOffsetBuilder) Count() int          { return b.count }
func (b *RowOffsetBuilder) Rows() []RowOffset   { return b.rows }
func (b *RowOffsetBuilder) SpillFile() *os.File { return b.file }

func (b *RowOffsetBuilder) Close() {
	if b.file != nil {
		name := b.file.Name()
		_ = b.file.Close()
		_ = os.Remove(name)
		b.file = nil
	}
	b.buf = nil
	b.bufLen = 0
}

func WriteRowOffset(w io.Writer, data *[DiskRowOffsetBytes]byte, row RowOffset) error {
	_ = data[DiskRowOffsetBytes-1]
	binary.LittleEndian.PutUint32(data[:], uint32(row.Number))
	binary.LittleEndian.PutUint64(data[4:], uint64(row.Start))
	binary.LittleEndian.PutUint64(data[12:], uint64(row.End))
	_, err := w.Write(data[:])
	return err
}

func (b *RowOffsetBuilder) flushBuf() error {
	if b.bufLen == 0 {
		return nil
	}
	want := b.bufLen
	b.bufLen = 0
	n, err := b.file.Write(b.buf[:want])
	if err != nil {
		return err
	}
	if n != want {
		return io.ErrShortWrite
	}
	return nil
}

func (b *RowOffsetBuilder) spill() error {
	f, err := os.CreateTemp(b.dir, ".offsets-*.tmp")
	if err != nil {
		return err
	}
	b.file = f
	b.buf = make([]byte, rowOffsetSpillBufBytes)
	b.bufLen = 0
	rows := b.rows
	maxRows := rowOffsetSpillBufBytes / DiskRowOffsetBytes
	for len(rows) > 0 {
		take := min(len(rows), maxRows)
		encoded := EncodeRowOffsets(b.buf[:0], rows[:take])
		b.bufLen = len(encoded)
		if b.bufLen == len(b.buf) {
			if err := b.flushBuf(); err != nil {
				return err
			}
		}
		rows = rows[take:]
	}
	b.rows = nil
	return nil
}

func (b *RowOffsetBuilder) Append(row RowOffset) error {
	if b.file == nil && b.count >= MaxResidentRowOffsets {
		if err := b.spill(); err != nil {
			return err
		}
	}
	if b.file != nil {
		if b.bufLen+DiskRowOffsetBytes > len(b.buf) {
			if err := b.flushBuf(); err != nil {
				return err
			}
		}
		pos := b.bufLen
		out := b.buf[pos : pos+DiskRowOffsetBytes]
		_ = out[DiskRowOffsetBytes-1]
		binary.LittleEndian.PutUint32(out[0:], uint32(row.Number))
		binary.LittleEndian.PutUint64(out[4:], uint64(row.Start))
		binary.LittleEndian.PutUint64(out[12:], uint64(row.End))
		b.bufLen = pos + DiskRowOffsetBytes
	} else {
		if len(b.rows) == cap(b.rows) {
			grown := make([]RowOffset, len(b.rows), min(MaxResidentRowOffsets, max(4096, cap(b.rows)*2)))
			copy(grown, b.rows)
			b.rows = grown
		}
		b.rows = append(b.rows, row)
	}
	b.count++
	return nil
}

// AppendBatch appends multiple row offsets at once, amortizing capacity growth
// and spill buffer encoding across the batch.
func (b *RowOffsetBuilder) AppendBatch(rows []RowOffset) error {
	for len(rows) > 0 {
		if b.file == nil {
			if b.count >= MaxResidentRowOffsets {
				if err := b.spill(); err != nil {
					return err
				}
				continue
			}
			room := MaxResidentRowOffsets - b.count
			take := min(len(rows), room)
			if len(b.rows)+take > cap(b.rows) {
				target := min(MaxResidentRowOffsets, max(4096, cap(b.rows)*2, len(b.rows)+take))
				grown := make([]RowOffset, len(b.rows), target)
				copy(grown, b.rows)
				b.rows = grown
			}
			b.rows = append(b.rows, rows[:take]...)
			b.count += take
			rows = rows[take:]
			continue
		}
		maxBufRows := len(b.buf) / DiskRowOffsetBytes
		if b.bufLen == 0 && len(rows) >= maxBufRows {
			for len(rows) >= maxBufRows {
				encoded := EncodeRowOffsets(b.buf[:0], rows[:maxBufRows])
				b.bufLen = len(encoded)
				if err := b.flushBuf(); err != nil {
					return err
				}
				b.count += maxBufRows
				rows = rows[maxBufRows:]
			}
			if len(rows) == 0 {
				return nil
			}
		}
		freeRows := (len(b.buf) - b.bufLen) / DiskRowOffsetBytes
		if freeRows == 0 {
			if err := b.flushBuf(); err != nil {
				return err
			}
			freeRows = maxBufRows
		}
		take := min(len(rows), freeRows)
		encoded := EncodeRowOffsets(b.buf[:b.bufLen], rows[:take])
		b.bufLen = len(encoded)
		b.count += take
		rows = rows[take:]
		if b.bufLen == len(b.buf) {
			if err := b.flushBuf(); err != nil {
				return err
			}
		}
	}
	return nil
}

func (b *RowOffsetBuilder) Finish() error {
	if b.file != nil {
		return b.flushBuf()
	}
	return nil
}
