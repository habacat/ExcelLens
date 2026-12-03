package workbook

import (
	"archive/zip"
	"bufio"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"

	"excellens/internal/formats"
	"excellens/internal/rowindex"
	"excellens/internal/zipread"
)

const (
	maxExcelRows    = formats.ExcelRows
	maxSheetXMLSize = 8 << 30
)

func (w *Workbook) BuildIndex(meta SheetMeta, progress func(done, total int64, stage string), cancel <-chan struct{}) (*SheetIndex, error) {
	if idx := w.GetCachedIndex(meta.Path); idx != nil {
		if progress != nil {
			progress(1, 1, "已读取本机索引缓存")
		}
		return idx, nil
	}
	key := sha256.Sum256([]byte(w.CacheDir + "\x00" + meta.Path))
	gate := indexBuildGates[key[0]%64]
	select {
	case gate <- struct{}{}:
		defer func() { <-gate }()
	case <-cancel:
		return nil, errors.New("index cancelled")
	}
	if w.Format == "ods" {
		return w.buildODSIndex(meta, progress, cancel)
	}
	if w.source != nil {
		return w.buildExternalIndex(meta, progress, cancel)
	}
	if idx := w.GetCachedIndex(meta.Path); idx != nil {
		if progress != nil {
			progress(1, 1, "已读取本机索引缓存")
		}
		return idx, nil
	}
	zr, err := zip.OpenReader(w.Path)
	if err != nil {
		return nil, fmt.Errorf("重新打开工作簿失败：%w", err)
	}
	defer zr.Close()
	zipread.UseDeflate(&zr.Reader)
	if fingerprintZip(zr.File) != w.Fingerprint {
		return nil, errors.New("工作簿文件在打开后发生了变化，请重新选择文件")
	}
	var entry *zip.File
	for _, f := range zr.File {
		if path.Clean(f.Name) == meta.Path {
			entry = f
			break
		}
	}
	if entry == nil {
		return nil, fmt.Errorf("找不到工作表数据：%s", meta.Path)
	}
	if entry.UncompressedSize64 > uint64(maxSheetXMLSize) {
		return nil, fmt.Errorf("工作表解压后超过 %d GB 安全上限", maxSheetXMLSize>>30)
	}

	xmlPath, idxPath := w.cachePaths(meta.Path)
	// On an index-schema upgrade, reuse the previously decompressed XML if
	// its size and CRC32 still match the current OOXML part. This avoids
	// decompressing a 500+ MB worksheet just to recompute its used extent.
	if cached, err := os.Stat(xmlPath); err == nil && cached.Mode().IsRegular() && uint64(cached.Size()) == entry.UncompressedSize64 {
		f, openErr := os.Open(xmlPath)
		if openErr == nil {
			hash := crc32.NewIEEE()
			if progress != nil {
				progress(0, cached.Size(), "正在更新有效内容边界索引")
			}
			linkStart := int64(-1)
			layout := SourceLayout{DefaultRow: 20, DefaultCol: defaultColumnPixels(8, w.normalDigitWidth()), digitWidth: w.normalDigitWidth(), catalogue: new(worksheetCatalogueSeed)}
			direct := newDirectIndexBuilder(w.CacheDir, estimateIndexRowCap(cached.Size(), 200), nil)
			defer direct.Close()
			_, usedCount, anchors, dim, maxRow, maxCol, scanErr := scanWorksheetDirect(io.TeeReader(f, hash), cached.Size(), cancel, progress, w.Shared, &linkStart, &direct, &layout)
			_ = f.Close()
			if scanErr == nil && hash.Sum32() == entry.CRC32 {
				idx := &SheetIndex{
					SheetPath: meta.Path, XMLPath: xmlPath, IndexPath: idxPath,
					Dimension: dim, MaxRow: maxRow, MaxCol: maxCol,
					XMLSize: cached.Size(), SharedAnchors: anchors, HyperlinkStart: linkStart,
				}
				if err := direct.publish(idx, usedCount); err != nil {
					return nil, err
				}
				w.rememberWorksheetCatalogue(meta, idx, layout.catalogue, entry.CRC32)
				layout.catalogue = nil
				w.rememberSourceLayout(meta, layout)
				w.indexMu.Lock()
				w.indexes[meta.Path] = idx
				w.indexMu.Unlock()
				if progress != nil {
					progress(cached.Size(), cached.Size(), "索引更新完成")
				}
				return idx, nil
			}
			direct.Close()
			if scanErr != nil && cancel != nil {
				select {
				case <-cancel:
					return nil, scanErr
				default:
				}
			}
		}
	}
	tmp, err := os.CreateTemp(w.CacheDir, ".sheet-*.xml")
	if err != nil {
		return nil, fmt.Errorf("创建工作表缓存失败：%w", err)
	}
	tmpPath := tmp.Name()
	keepTemp := false
	defer func() {
		if !keepTemp {
			_ = os.Remove(tmpPath)
		}
	}()
	rc, err := entry.Open()
	if err != nil {
		_ = tmp.Close()
		return nil, err
	}

	// For large worksheets, decompress/spool and scan concurrently via a
	// bounded 1 MiB chunk channel so deflate, disk writes and XML scanning
	// overlap without lockstep stalls or tiny write syscalls.
	linkStart := int64(-1)
	layout := SourceLayout{DefaultRow: 20, DefaultCol: defaultColumnPixels(8, w.normalDigitWidth()), digitWidth: w.normalDigitWidth(), catalogue: new(worksheetCatalogueSeed)}
	limitedRC := &limitFailReader{
		r:         rc,
		remaining: maxSheetXMLSize,
		err:       fmt.Errorf("工作表解压后超过 %d GB 安全上限", maxSheetXMLSize>>30),
	}
	direct := newDirectIndexBuilder(w.CacheDir, estimateIndexRowCap(int64(entry.UncompressedSize64), 200), nil)
	defer direct.Close()
	_, usedCount, anchors, dimension, maxRow, maxCol, scanErr := scanAndSpoolWorksheetDirect(limitedRC, tmp, int64(entry.UncompressedSize64), cancel, progress, w.Shared, &linkStart, &direct, &layout)
	if scanErr != nil {
		_ = rc.Close()
		_ = tmp.Close()
		return nil, scanErr
	}
	if err := rc.Close(); err != nil {
		_ = tmp.Close()
		return nil, fmt.Errorf("读取工作表时校验压缩数据失败：%w", err)
	}
	if err := tmp.Close(); err != nil {
		return nil, err
	}
	st, err := os.Stat(tmpPath)
	if err != nil {
		return nil, err
	}
	if err := replaceFile(tmpPath, xmlPath); err != nil {
		return nil, fmt.Errorf("保存工作表缓存失败：%w", err)
	}
	keepTemp = true

	idx := &SheetIndex{
		SheetPath: meta.Path, XMLPath: xmlPath, IndexPath: idxPath,
		Dimension: dimension, MaxRow: maxRow, MaxCol: maxCol,
		XMLSize: st.Size(), SharedAnchors: anchors, HyperlinkStart: linkStart,
	}
	if err := direct.publish(idx, usedCount); err != nil {
		return nil, fmt.Errorf("保存行索引失败：%w", err)
	}
	w.rememberWorksheetCatalogue(meta, idx, layout.catalogue, entry.CRC32)
	layout.catalogue = nil
	w.rememberSourceLayout(meta, layout)
	w.indexMu.Lock()
	w.indexes[meta.Path] = idx
	w.indexMu.Unlock()
	if progress != nil {
		progress(int64(entry.UncompressedSize64), int64(entry.UncompressedSize64), "索引建立完成")
	}
	return idx, nil
}

var indexBuildGates = func() [64]chan struct{} {
	var gates [64]chan struct{}
	for i := range gates {
		gates[i] = make(chan struct{}, 1)
	}
	return gates
}()

// scanAndSpoolWorksheet never keeps an entire worksheet in RAM. The producer
// writes the exact uncompressed ZIP bytes to disk and a bounded pipe, while
// the consumer indexes those same bytes. Closing the reader on scan error is
// essential: it unblocks the producer and prevents leaked goroutines on a
// malformed, cancelled or over-limit worksheet.
func scanAndSpoolWorksheet(rc io.Reader, dst io.Writer, size int64, cancel <-chan struct{}, progress func(int64, int64, string), shared []string) ([]RowOffset, map[string]SharedFormulaAnchor, string, int, int, error) {
	return scanAndSpoolWorksheetHint(rc, dst, size, cancel, progress, shared, nil)
}

var errSpoolPipelineAborted = errors.New("spool pipeline aborted")

type spoolChunk struct {
	buf  []byte
	data []byte
	refs atomic.Int32
}

func readFullChunk(r io.Reader, buf []byte) (int, error) {
	total := 0
	for total < len(buf) {
		n, err := r.Read(buf[total:])
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

func scanAndSpoolWorksheetHint(rc io.Reader, dst io.Writer, size int64, cancel <-chan struct{}, progress func(int64, int64, string), shared []string, hyperlinkStart *int64, layouts ...*SourceLayout) ([]RowOffset, map[string]SharedFormulaAnchor, string, int, int, error) {
	rows, _, anchors, dim, maxRow, maxCol, err := scanAndSpoolWorksheetCore(rc, dst, size, cancel, progress, shared, hyperlinkStart, nil, nil, layouts...)
	return rows, anchors, dim, maxRow, maxCol, err
}

func scanAndSpoolWorksheetDirect(rc io.Reader, dst io.Writer, size int64, cancel <-chan struct{}, progress func(int64, int64, string), shared []string, hyperlinkStart *int64, direct *directIndexBuilder, layouts ...*SourceLayout) ([]RowOffset, int, map[string]SharedFormulaAnchor, string, int, int, error) {
	return scanAndSpoolWorksheetCore(rc, dst, size, cancel, progress, shared, hyperlinkStart, nil, direct, layouts...)
}

func scanAndSpoolWorksheetCore(rc io.Reader, dst io.Writer, size int64, cancel <-chan struct{}, progress func(int64, int64, string), shared []string, hyperlinkStart *int64, builder *rowindex.RowOffsetBuilder, direct *directIndexBuilder, layouts ...*SourceLayout) ([]RowOffset, int, map[string]SharedFormulaAnchor, string, int, int, error) {
	if size < 4<<20 {
		bufSize := 1 << 20
		if size > 0 && int(size) < bufSize {
			bufSize = max(64<<10, int(size))
		}
		bw := bufio.NewWriterSize(dst, bufSize)
		src := newReaderChunkSource(io.TeeReader(rc, bw), size)
		rows, usedCount, anchors, dim, maxRow, maxCol, scanErr := scanWorksheetChunks(&src, size, cancel, progress, shared, hyperlinkStart, builder, direct, layouts...)
		flushErr := bw.Flush()
		if scanErr != nil {
			return nil, 0, nil, "", 0, 0, scanErr
		}
		if flushErr != nil {
			return nil, 0, nil, "", 0, 0, flushErr
		}
		return rows, usedCount, anchors, dim, maxRow, maxCol, nil
	}

	const (
		numChunks = 6
		chunkSize = 1 << 20
	)
	freeCh := make(chan *spoolChunk, numChunks)
	writeCh := make(chan *spoolChunk, numChunks)
	scanCh := make(chan *spoolChunk, numChunks)
	for range numChunks {
		freeCh <- &spoolChunk{buf: make([]byte, chunkSize)}
	}
	abort := make(chan struct{})
	var abortOnce sync.Once
	closeAbort := func() { abortOnce.Do(func() { close(abort) }) }
	defer closeAbort()

	var prodErrMu sync.Mutex
	var prodErrVal error
	setProdErr := func(err error) {
		prodErrMu.Lock()
		prodErrVal = err
		prodErrMu.Unlock()
	}
	getProdErr := func() error {
		prodErrMu.Lock()
		err := prodErrVal
		prodErrMu.Unlock()
		return err
	}

	prodErrCh := make(chan error, 1)
	go func() {
		defer func() {
			close(writeCh)
			close(scanCh)
		}()
		for {
			select {
			case <-abort:
				prodErrCh <- nil
				return
			default:
			}
			var c *spoolChunk
			select {
			case <-abort:
				prodErrCh <- nil
				return
			case c = <-freeCh:
			}
			n, err := readFullChunk(rc, c.buf)
			if n > 0 {
				c.data = c.buf[:n]
				c.refs.Store(2)
				writeCh <- c
				scanCh <- c
			} else {
				freeCh <- c
			}
			if err == io.EOF {
				prodErrCh <- nil
				return
			}
			if err != nil {
				setProdErr(err)
				prodErrCh <- err
				return
			}
		}
	}()

	writeErrCh := make(chan error, 1)
	go func() {
		for c := range writeCh {
			select {
			case <-abort:
				if c.refs.Add(-1) == 0 {
					freeCh <- c
				}
				writeErrCh <- nil
				return
			default:
			}
			_, err := dst.Write(c.data)
			if c.refs.Add(-1) == 0 {
				freeCh <- c
			}
			if err != nil {
				closeAbort()
				writeErrCh <- err
				return
			}
		}
		writeErrCh <- nil
	}()

	// Scan directly over spoolChunk.data slices with zero intermediate bufio copies.
	chunkSrc := worksheetChunkSource{ch: scanCh, free: freeCh, abort: abort, errFn: getProdErr}
	rows, usedCount, anchors, dimension, maxRow, maxCol, scanErr := scanWorksheetChunks(&chunkSrc, size, cancel, progress, shared, hyperlinkStart, builder, direct, layouts...)
	chunkSrc.release()
	if scanErr != nil {
		closeAbort()
	}
	prodErr := <-prodErrCh
	writeErr := <-writeErrCh
	if scanErr != nil {
		if errors.Is(scanErr, errSpoolPipelineAborted) {
			if writeErr != nil {
				return nil, 0, nil, "", 0, 0, writeErr
			}
			if prodErr != nil {
				return nil, 0, nil, "", 0, 0, fmt.Errorf("工作表解压与 CRC 校验失败：%w", prodErr)
			}
		}
		return nil, 0, nil, "", 0, 0, scanErr
	}
	if writeErr != nil {
		return nil, 0, nil, "", 0, 0, writeErr
	}
	if prodErr != nil {
		return nil, 0, nil, "", 0, 0, fmt.Errorf("工作表解压与 CRC 校验失败：%w", prodErr)
	}
	return rows, usedCount, anchors, dimension, maxRow, maxCol, nil
}

type limitFailReader struct {
	r         io.Reader
	remaining int64
	err       error
}

func (l *limitFailReader) Read(p []byte) (int, error) {
	if l.remaining <= 0 {
		var probe [1]byte
		n, err := l.r.Read(probe[:])
		if n > 0 {
			return 0, l.err
		}
		return 0, err
	}
	if int64(len(p)) > l.remaining {
		p = p[:l.remaining]
	}
	n, err := l.r.Read(p)
	l.remaining -= int64(n)
	return n, err
}

func replaceFile(src, dst string) error {
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	if err := os.Remove(dst); err != nil && !os.IsNotExist(err) {
		return err
	}
	return os.Rename(src, dst)
}

func saveIndex(idx *SheetIndex) error {
	return writeIndex(idx, idx.RowCount(), nil)
}

// A spill file belongs only to the writer. Publish an index for readers after
// replacing the checksummed file and obtaining its final read-only mapping.
func writeIndex(idx *SheetIndex, count int, spill *os.File) error {
	if err := writeIndexFile(idx, count, spill, nil); err != nil {
		return err
	}
	if count > MaxResidentRowOffsets {
		rows, err := rowindex.MapIndexRows(idx.IndexPath, rowindex.IndexRowsStart(idx.Dimension), count)
		if err != nil {
			return err
		}
		idx.RowIndex = rows
	} else if spill != nil && count > 0 && idx.RowCount() != count {
		rows := make([]RowOffset, count)
		if err := readSpilledRowOffsets(spill, rows); err != nil {
			return err
		}
		idx.RowIndex = NewRowIndex(rows)
	}
	return nil
}

func readSpilledRowOffsets(spill *os.File, dst []RowOffset) error {
	return readSectionRowOffsets(spill, 0, dst)
}

func readSectionRowOffsets(f *os.File, start int64, dst []RowOffset) error {
	const chunkRows = 8192
	chunkCap := min(len(dst), chunkRows)
	buf := make([]byte, chunkCap*diskRowOffsetBytes)
	r := io.NewSectionReader(f, start, int64(len(dst))*diskRowOffsetBytes)
	for done := 0; done < len(dst); {
		batch := min(len(dst)-done, chunkCap)
		need := batch * diskRowOffsetBytes
		if _, err := io.ReadFull(r, buf[:need]); err != nil {
			return err
		}
		rowindex.DecodeRowOffsets(buf[:need], dst[done:done+batch])
		done += batch
	}
	return nil
}

// A snapshot digests the exact encoded bytes, including the CRC footer.
// It maps indexes only from their final directory after publication.
func writeIndexFile(idx *SheetIndex, count int, spill *os.File, digest io.Writer) error {
	var rawRows io.Reader
	if spill != nil {
		rawRows = io.NewSectionReader(spill, 0, int64(count)*diskRowOffsetBytes)
	}
	return writeIndexFileFromReader(idx, count, rawRows, digest)
}

func writeIndexFileFromReader(idx *SheetIndex, count int, rawRows io.Reader, digest io.Writer) error {
	tmp, err := os.CreateTemp(filepathDir(idx.IndexPath), ".rows-*.idx")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	var out io.Writer = tmp
	if digest != nil {
		out = io.MultiWriter(tmp, digest)
	}
	bw := bufio.NewWriterSize(out, 1<<20)
	checksum := crc32.NewIEEE()
	payload := io.MultiWriter(bw, checksum)
	fail := func(e error) error { _ = tmp.Close(); return e }
	if _, err := io.WriteString(payload, "XLIDX009"); err != nil {
		return fail(err)
	}
	if err := writeIndexString(payload, idx.Dimension); err != nil {
		return fail(err)
	}
	if err := writeU32(payload, uint32(idx.MaxRow)); err != nil {
		return fail(err)
	}
	if err := writeU32(payload, uint32(idx.MaxCol)); err != nil {
		return fail(err)
	}
	if err := writeU64(payload, uint64(idx.XMLSize)); err != nil {
		return fail(err)
	}
	if err := writeU64(payload, uint64(count)); err != nil {
		return fail(err)
	}
	if rawRows != nil {
		size := int64(count) * diskRowOffsetBytes
		copyBuf := make([]byte, 1<<20)
		n, err := io.CopyBuffer(payload, rawRows, copyBuf)
		if err != nil {
			return fail(err)
		}
		if n != size {
			return fail(io.ErrUnexpectedEOF)
		}
	} else {
		if err := idx.WriteOffsets(payload); err != nil {
			return fail(err)
		}
	}
	keys := make([]string, 0, len(idx.SharedAnchors))
	for key := range idx.SharedAnchors {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	if err := writeU32(payload, uint32(len(keys))); err != nil {
		return fail(err)
	}
	for _, key := range keys {
		anchor := idx.SharedAnchors[key]
		if err := writeIndexString(payload, key); err != nil {
			return fail(err)
		}
		if err := writeIndexString(payload, anchor.Ref); err != nil {
			return fail(err)
		}
		if err := writeIndexString(payload, anchor.Formula); err != nil {
			return fail(err)
		}
	}
	if err := writeU64(payload, uint64(idx.HyperlinkStart)); err != nil {
		return fail(err)
	}
	// The footer is excluded from the payload checksum. Any in-place index
	// corruption that leaves sizes/offsets plausible is detected on reload.
	if err := writeU32(bw, checksum.Sum32()); err != nil {
		return fail(err)
	}
	if err := bw.Flush(); err != nil {
		return fail(err)
	}
	if digest != nil {
		if err := tmp.Sync(); err != nil {
			return fail(err)
		}
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := replaceFile(name, idx.IndexPath); err != nil {
		return err
	}
	return nil
}

const directIndexBufBytes = 52428 * diskRowOffsetBytes // ~1 MiB exact multiple of 20 bytes

// directIndexBuilder accumulates row offsets in memory up to maxResident and,
// once exceeded, streams encoded 20-byte offsets and their running CRC32
// directly into a staged XLIDX009 file (with a placeholder header at offset 0).
// On publish, if the final Dimension length matches the reserved header, the
// finalized header and CRC32 trailer are patched in place without copying the
// 20-100 MiB offset array a second time.
type directIndexBuilder struct {
	dir                string
	maxResident        int
	dimLenHint         func() int
	rows               []RowOffset
	count              int
	usedCount          int
	file               *os.File
	path               string
	buf                []byte
	bufLen             int
	reservedDimLen     int
	reservedHeaderSize int64
	rowsCRC            uint32
	usedCRC            uint32
	crcOnEncode        bool
}

func estimateIndexRowCap(sizeBytes, bytesPerRow int64) int {
	if sizeBytes <= 0 || bytesPerRow <= 0 {
		return 4096
	}
	est := sizeBytes / bytesPerRow
	if est < 64 {
		return 64
	}
	if est > int64(MaxResidentRowOffsets) {
		return MaxResidentRowOffsets
	}
	return int(est)
}

func newDirectIndexBuilder(dir string, initialCap int, dimLenHint func() int) directIndexBuilder {
	if initialCap < 0 {
		initialCap = 0
	} else if initialCap > MaxResidentRowOffsets {
		initialCap = MaxResidentRowOffsets
	}
	return directIndexBuilder{
		dir:         dir,
		maxResident: MaxResidentRowOffsets,
		dimLenHint:  dimLenHint,
		rows:        make([]RowOffset, 0, initialCap),
	}
}

func (b *directIndexBuilder) Close() {
	if b.file != nil {
		_ = b.file.Close()
		b.file = nil
	}
	if b.path != "" {
		_ = os.Remove(b.path)
		b.path = ""
	}
}

func (b *directIndexBuilder) flushBuf() error {
	if b.bufLen == 0 {
		return nil
	}
	want := b.bufLen
	b.bufLen = 0
	if !b.crcOnEncode {
		b.rowsCRC = crc32.Update(b.rowsCRC, crc32.IEEETable, b.buf[:want])
		b.usedCRC = b.rowsCRC
	}
	n, err := b.file.Write(b.buf[:want])
	if err != nil {
		return err
	}
	if n != want {
		return io.ErrShortWrite
	}
	return nil
}

func (b *directIndexBuilder) spill(crcOnEncode bool) error {
	b.crcOnEncode = crcOnEncode
	dimLen := 0
	if b.dimLenHint != nil {
		dimLen = max(0, b.dimLenHint())
	}
	if dimLen > 4096 {
		dimLen = 0
	}
	b.reservedDimLen = dimLen
	b.reservedHeaderSize = int64(8 + 4 + dimLen + 4 + 4 + 8 + 8)
	f, err := os.CreateTemp(b.dir, ".rows-*.idx")
	if err != nil {
		return err
	}
	b.file = f
	b.path = f.Name()
	placeholder := make([]byte, b.reservedHeaderSize)
	if _, err := f.Write(placeholder); err != nil {
		return err
	}
	b.buf = make([]byte, directIndexBufBytes)
	b.bufLen = 0
	rows := b.rows
	maxRows := directIndexBufBytes / diskRowOffsetBytes
	usedRemaining := b.usedCount
	for len(rows) > 0 {
		take := min(len(rows), maxRows)
		encoded := rowindex.EncodeRowOffsets(b.buf[:0], rows[:take])
		b.bufLen = len(encoded)
		if crcOnEncode {
			switch {
			case usedRemaining <= 0:
				b.rowsCRC = crc32.Update(b.rowsCRC, crc32.IEEETable, encoded)
			case usedRemaining >= take:
				b.rowsCRC = crc32.Update(b.rowsCRC, crc32.IEEETable, encoded)
				b.usedCRC = b.rowsCRC
				usedRemaining -= take
			default:
				split := usedRemaining * diskRowOffsetBytes
				b.rowsCRC = crc32.Update(b.rowsCRC, crc32.IEEETable, encoded[:split])
				b.usedCRC = b.rowsCRC
				b.rowsCRC = crc32.Update(b.rowsCRC, crc32.IEEETable, encoded[split:])
				usedRemaining = 0
			}
		}
		if err := b.flushBuf(); err != nil {
			return err
		}
		rows = rows[take:]
	}
	b.rows = nil
	return nil
}

func (b *directIndexBuilder) Append(row RowOffset) error {
	if b.file == nil && b.count >= b.maxResident {
		if err := b.spill(false); err != nil {
			return err
		}
	}
	if b.file != nil {
		if b.bufLen+diskRowOffsetBytes > len(b.buf) {
			if err := b.flushBuf(); err != nil {
				return err
			}
		}
		pos := b.bufLen
		out := b.buf[pos : pos+diskRowOffsetBytes]
		_ = out[diskRowOffsetBytes-1]
		binary.LittleEndian.PutUint32(out[0:], uint32(row.Number))
		binary.LittleEndian.PutUint64(out[4:], uint64(row.Start))
		binary.LittleEndian.PutUint64(out[12:], uint64(row.End))
		b.bufLen = pos + diskRowOffsetBytes
	} else {
		if len(b.rows) == cap(b.rows) {
			grown := make([]RowOffset, len(b.rows), min(b.maxResident, max(4096, cap(b.rows)*2)))
			copy(grown, b.rows)
			b.rows = grown
		}
		b.rows = append(b.rows, row)
	}
	b.count++
	b.usedCount = b.count
	return nil
}

func (b *directIndexBuilder) AppendBatch(rows []RowOffset) error {
	for len(rows) > 0 {
		if b.file == nil {
			if b.count >= b.maxResident {
				if err := b.spill(false); err != nil {
					return err
				}
				continue
			}
			room := b.maxResident - b.count
			take := min(len(rows), room)
			if len(b.rows)+take > cap(b.rows) {
				target := min(b.maxResident, max(4096, cap(b.rows)*2, len(b.rows)+take))
				grown := make([]RowOffset, len(b.rows), target)
				copy(grown, b.rows)
				b.rows = grown
			}
			b.rows = append(b.rows, rows[:take]...)
			b.count += take
			b.usedCount = b.count
			rows = rows[take:]
			continue
		}
		freeRows := (len(b.buf) - b.bufLen) / diskRowOffsetBytes
		if freeRows == 0 {
			if err := b.flushBuf(); err != nil {
				return err
			}
			freeRows = len(b.buf) / diskRowOffsetBytes
		}
		take := min(len(rows), freeRows)
		startOff := b.bufLen
		encoded := rowindex.EncodeRowOffsets(b.buf[:startOff], rows[:take])
		b.bufLen = len(encoded)
		if b.crcOnEncode {
			b.rowsCRC = crc32.Update(b.rowsCRC, crc32.IEEETable, encoded[startOff:])
			b.usedCRC = b.rowsCRC
		}
		b.count += take
		b.usedCount = b.count
		rows = rows[take:]
	}
	return nil
}

func (b *directIndexBuilder) AppendBatchUsed(rows []RowOffset, usedInBatch int) error {
	for len(rows) > 0 {
		if b.file == nil {
			if b.count >= b.maxResident {
				if err := b.spill(true); err != nil {
					return err
				}
				continue
			}
			room := b.maxResident - b.count
			take := min(len(rows), room)
			if len(b.rows)+take > cap(b.rows) {
				target := min(b.maxResident, max(4096, cap(b.rows)*2, len(b.rows)+take))
				grown := make([]RowOffset, len(b.rows), target)
				copy(grown, b.rows)
				b.rows = grown
			}
			b.rows = append(b.rows, rows[:take]...)
			if usedInBatch > 0 {
				if usedInBatch <= take {
					b.usedCount = b.count + usedInBatch
					usedInBatch = 0
				} else {
					b.usedCount = b.count + take
					usedInBatch -= take
				}
			}
			b.count += take
			rows = rows[take:]
			continue
		}
		freeRows := (len(b.buf) - b.bufLen) / diskRowOffsetBytes
		if freeRows == 0 {
			if err := b.flushBuf(); err != nil {
				return err
			}
			freeRows = len(b.buf) / diskRowOffsetBytes
		}
		take := min(len(rows), freeRows)
		startOff := b.bufLen
		encoded := rowindex.EncodeRowOffsets(b.buf[:startOff], rows[:take])
		chunkBytes := encoded[startOff:]
		b.bufLen = len(encoded)
		switch {
		case usedInBatch <= 0:
			b.rowsCRC = crc32.Update(b.rowsCRC, crc32.IEEETable, chunkBytes)
		case usedInBatch >= take:
			b.rowsCRC = crc32.Update(b.rowsCRC, crc32.IEEETable, chunkBytes)
			b.usedCRC = b.rowsCRC
			b.usedCount = b.count + take
			usedInBatch -= take
		default:
			split := usedInBatch * diskRowOffsetBytes
			b.rowsCRC = crc32.Update(b.rowsCRC, crc32.IEEETable, chunkBytes[:split])
			b.usedCRC = b.rowsCRC
			b.usedCount = b.count + usedInBatch
			b.rowsCRC = crc32.Update(b.rowsCRC, crc32.IEEETable, chunkBytes[split:])
			usedInBatch = 0
		}
		b.count += take
		rows = rows[take:]
	}
	return nil
}

func (b *directIndexBuilder) Finish() error {
	if b.file != nil {
		return b.flushBuf()
	}
	return nil
}

func (b *directIndexBuilder) publish(idx *SheetIndex, usedCount int) error {
	if err := b.Finish(); err != nil {
		return err
	}
	if usedCount < 0 || usedCount > b.count {
		return errors.New("行索引数量无效")
	}
	if b.file == nil {
		idx.RowIndex = NewRowIndex(b.rows[:usedCount])
		return writeIndex(idx, usedCount, nil)
	}
	if usedCount <= b.maxResident {
		rows := make([]RowOffset, usedCount)
		if usedCount > 0 {
			if err := readSectionRowOffsets(b.file, b.reservedHeaderSize, rows); err != nil {
				return err
			}
		}
		b.Close()
		idx.RowIndex = NewRowIndex(rows)
		return writeIndex(idx, usedCount, nil)
	}
	sameDir := filepath.Clean(b.dir) == filepath.Clean(filepathDir(idx.IndexPath))
	if sameDir && len(idx.Dimension) == b.reservedDimLen && usedCount == b.usedCount {
		if usedCount < b.count {
			endPos := b.reservedHeaderSize + int64(usedCount)*diskRowOffsetBytes
			if err := b.file.Truncate(endPos); err != nil {
				return err
			}
			if _, err := b.file.Seek(endPos, io.SeekStart); err != nil {
				return err
			}
		}
		header := make([]byte, 0, b.reservedHeaderSize)
		header = append(header, "XLIDX009"...)
		header = binary.LittleEndian.AppendUint32(header, uint32(len(idx.Dimension)))
		header = append(header, idx.Dimension...)
		header = binary.LittleEndian.AppendUint32(header, uint32(idx.MaxRow))
		header = binary.LittleEndian.AppendUint32(header, uint32(idx.MaxCol))
		header = binary.LittleEndian.AppendUint64(header, uint64(idx.XMLSize))
		header = binary.LittleEndian.AppendUint64(header, uint64(usedCount))

		keys := make([]string, 0, len(idx.SharedAnchors))
		for key := range idx.SharedAnchors {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		trailer := make([]byte, 0, 16+len(keys)*32)
		trailer = binary.LittleEndian.AppendUint32(trailer, uint32(len(keys)))
		for _, key := range keys {
			anchor := idx.SharedAnchors[key]
			if len(key) > 1<<20 || len(anchor.Ref) > 1<<20 || len(anchor.Formula) > 1<<20 {
				return errors.New("索引字符串过长")
			}
			trailer = binary.LittleEndian.AppendUint32(trailer, uint32(len(key)))
			trailer = append(trailer, key...)
			trailer = binary.LittleEndian.AppendUint32(trailer, uint32(len(anchor.Ref)))
			trailer = append(trailer, anchor.Ref...)
			trailer = binary.LittleEndian.AppendUint32(trailer, uint32(len(anchor.Formula)))
			trailer = append(trailer, anchor.Formula...)
		}
		trailer = binary.LittleEndian.AppendUint64(trailer, uint64(idx.HyperlinkStart))

		headerCRC := crc32.ChecksumIEEE(header)
		combinedCRC := crc32CombineIEEE(headerCRC, b.usedCRC, int64(usedCount)*diskRowOffsetBytes)
		combinedCRC = crc32.Update(combinedCRC, crc32.IEEETable, trailer)
		trailer = binary.LittleEndian.AppendUint32(trailer, combinedCRC)

		if _, err := b.file.Write(trailer); err != nil {
			return err
		}
		if _, err := b.file.WriteAt(header, 0); err != nil {
			return err
		}
		stagedPath := b.path
		closeErr := b.file.Close()
		b.file = nil
		if closeErr != nil {
			return closeErr
		}
		if err := replaceFile(stagedPath, idx.IndexPath); err != nil {
			return err
		}
		b.path = ""
		rows, err := rowindex.MapIndexRows(idx.IndexPath, rowindex.IndexRowsStart(idx.Dimension), usedCount)
		if err != nil {
			return err
		}
		idx.RowIndex = rows
		return nil
	}
	section := io.NewSectionReader(b.file, b.reservedHeaderSize, int64(usedCount)*diskRowOffsetBytes)
	err := writeIndexFileFromReader(idx, usedCount, section, nil)
	b.Close()
	if err != nil {
		return err
	}
	rows, err := rowindex.MapIndexRows(idx.IndexPath, rowindex.IndexRowsStart(idx.Dimension), usedCount)
	if err != nil {
		return err
	}
	idx.RowIndex = rows
	return nil
}

func gf2MatrixTimes(mat *[32]uint32, vec uint32) uint32 {
	var sum uint32
	for i := 0; vec != 0; i++ {
		if vec&1 != 0 {
			sum ^= mat[i]
		}
		vec >>= 1
	}
	return sum
}

func gf2MatrixSquare(square, mat *[32]uint32) {
	for n := 0; n < 32; n++ {
		square[n] = gf2MatrixTimes(mat, mat[n])
	}
}

// crc32CombineIEEE computes crc32.ChecksumIEEE(a || b) from crc1=CRC(a),
// crc2=CRC(b), and len2=len(b) in O(log len2) time without re-reading b.
func crc32CombineIEEE(crc1, crc2 uint32, len2 int64) uint32 {
	if len2 <= 0 {
		return crc1
	}
	var even, odd [32]uint32
	odd[0] = crc32.IEEE
	row := uint32(1)
	for n := 1; n < 32; n++ {
		odd[n] = row
		row <<= 1
	}
	gf2MatrixSquare(&even, &odd)
	gf2MatrixSquare(&odd, &even)
	for {
		gf2MatrixSquare(&even, &odd)
		if len2&1 != 0 {
			crc1 = gf2MatrixTimes(&even, crc1)
		}
		len2 >>= 1
		if len2 == 0 {
			break
		}
		gf2MatrixSquare(&odd, &even)
		if len2&1 != 0 {
			crc1 = gf2MatrixTimes(&odd, crc1)
		}
		len2 >>= 1
		if len2 == 0 {
			break
		}
	}
	return crc1 ^ crc2
}

func loadIndex(indexPath, xmlPath, sheetPath string) (*SheetIndex, error) {
	st, err := os.Stat(xmlPath)
	if err != nil || st.Size() == 0 {
		return nil, errors.New("本机工作表缓存不存在或不完整")
	}
	f, err := os.Open(indexPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	indexStat, err := f.Stat()
	if err != nil {
		return nil, err
	}
	br := bufio.NewReaderSize(f, 1<<20)
	checksum := crc32.NewIEEE()
	payload := io.TeeReader(br, checksum)
	magic := make([]byte, 8)
	if _, err := io.ReadFull(payload, magic); err != nil || (string(magic) != "XLIDX007" && string(magic) != "XLIDX008" && string(magic) != "XLIDX009") {
		return nil, errors.New("row index version mismatch")
	}
	if string(magic) != "XLIDX009" && !isExternalRows(xmlPath) {
		return nil, errors.New("原生工作表已用区域规则更新，需要重建旧索引")
	}
	newest := string(magic) != "XLIDX007"
	dim, err := readIndexString(payload, 4096)
	if err != nil {
		return nil, err
	}
	maxRow, err := readU32(payload)
	if err != nil {
		return nil, err
	}
	maxCol, err := readU32(payload)
	if err != nil {
		return nil, err
	}
	xmlSize, err := readU64(payload)
	if err != nil || int64(xmlSize) != st.Size() {
		return nil, errors.New("缓存 XML 与行索引不匹配")
	}
	count, err := readU64(payload)
	if err != nil || count > uint64(maxIndexRowsForPath(xmlPath)) {
		return nil, errors.New("行索引记录数量无效")
	}
	// Each persisted row uses 20 bytes. Check the actual file before a large
	// allocation: a damaged count must not reserve memory for a billion rows.
	minimumTail := int64(8) // shared-count field and checksum
	if newest {
		minimumTail += 8 // hyperlink offset
	}
	rowBytes := indexStat.Size() - int64(8+4+len(dim)+4+4+8+8) - minimumTail
	if rowBytes < 0 || count > uint64(rowBytes/20) {
		return nil, errors.New("行索引记录数量与缓存长度不匹配")
	}
	maxAllowed := maxIndexRowsForPath(xmlPath)
	if maxRow > uint32(maxAllowed) || maxCol > formats.ExcelColumns {
		return nil, errors.New("行索引源坐标超出格式容量")
	}
	var rows []RowOffset
	if count <= MaxResidentRowOffsets {
		rows = make([]RowOffset, int(count))
	}
	if count > 0 {
		const chunkRows = 8192 // 160 KiB chunks stay above the SIMD CRC32 threshold.
		chunkCap := min(int(count), chunkRows)
		chunkBuf := make([]byte, chunkCap*diskRowOffsetBytes)
		var scratch []RowOffset
		if rows == nil {
			scratch = make([]RowOffset, chunkCap)
		}
		var previousEnd int64
		previousNumber := 0
		for done := 0; done < int(count); {
			batch := min(int(count)-done, chunkCap)
			need := batch * diskRowOffsetBytes
			buf := chunkBuf[:need]
			if _, err := io.ReadFull(br, buf); err != nil {
				return nil, err
			}
			_, _ = checksum.Write(buf)
			var target []RowOffset
			if rows != nil {
				target = rows[done : done+batch]
			} else {
				target = scratch[:batch]
			}
			rowindex.DecodeRowOffsets(buf, target)
			for i := 0; i < batch; i++ {
				r := target[i]
				if r.Number <= previousNumber || r.Number > maxAllowed || r.Start < previousEnd || r.Start >= r.End || uint64(r.End) > xmlSize {
					return nil, errors.New("行索引偏移量无效")
				}
				previousNumber = r.Number
				previousEnd = r.End
			}
			done += batch
		}
	}
	sharedCount, err := readU32(payload)
	if err != nil || sharedCount > 1_000_000 {
		return nil, errors.New("共享公式索引数量无效")
	}
	anchors := make(map[string]SharedFormulaAnchor, sharedCount)
	for i := uint32(0); i < sharedCount; i++ {
		key, err := readIndexString(payload, 128)
		if err != nil {
			return nil, err
		}
		ref, err := readIndexString(payload, 64)
		if err != nil {
			return nil, err
		}
		formula, err := readIndexString(payload, 1<<20)
		if err != nil {
			return nil, err
		}
		anchors[key] = SharedFormulaAnchor{Ref: ref, Formula: formula}
	}
	hyperlinkStart := int64(-2)
	if newest {
		value, err := readU64(payload)
		if err != nil {
			return nil, err
		}
		hyperlinkStart = int64(value)
		if hyperlinkStart < -1 || hyperlinkStart >= int64(xmlSize) {
			return nil, errors.New("invalid hyperlink metadata offset")
		}
	}
	// Read the footer from the underlying buffer, not payload; otherwise
	// the checksum would incorrectly include itself. Reject appended bytes.
	wanted, err := readU32(br)
	if err != nil || wanted != checksum.Sum32() {
		return nil, errors.New("本机行索引完整性校验失败，将重新建立索引")
	}
	if _, err := br.ReadByte(); err != io.EOF {
		return nil, errors.New("本机行索引包含多余数据")
	}
	idx := &SheetIndex{SheetPath: sheetPath, XMLPath: xmlPath, IndexPath: indexPath, Dimension: dim, MaxRow: int(maxRow), MaxCol: int(maxCol), XMLSize: int64(xmlSize), RowIndex: NewRowIndex(rows), SharedAnchors: anchors, HyperlinkStart: hyperlinkStart}
	if count > MaxResidentRowOffsets {
		idx.RowIndex, err = rowindex.MapIndexRows(indexPath, rowindex.IndexRowsStart(dim), int(count))
		if err != nil {
			return nil, err
		}
	}
	return idx, nil
}

func writeIndexString(w io.Writer, s string) error {
	if len(s) > 1<<20 {
		return errors.New("索引字符串过长")
	}
	if err := writeU32(w, uint32(len(s))); err != nil {
		return err
	}
	_, err := io.WriteString(w, s)
	return err
}

func readIndexString(r io.Reader, max uint32) (string, error) {
	n, err := readU32(r)
	if err != nil {
		return "", err
	}
	if n > max {
		return "", errors.New("索引字符串超过限制")
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		return "", err
	}
	return string(b), nil
}

func writeU32(w io.Writer, n uint32) error {
	var b [4]byte
	binary.LittleEndian.PutUint32(b[:], n)
	_, err := w.Write(b[:])
	return err
}

func writeU64(w io.Writer, n uint64) error {
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], n)
	_, err := w.Write(b[:])
	return err
}

func readU32(r io.Reader) (uint32, error) {
	var b [4]byte
	if _, err := io.ReadFull(r, b[:]); err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint32(b[:]), nil
}

func readU64(r io.Reader) (uint64, error) {
	var b [8]byte
	if _, err := io.ReadFull(r, b[:]); err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint64(b[:]), nil
}

func filepathDir(p string) string {
	return filepath.Dir(p)
}

func maxIndexRowsForPath(path string) int {
	if isExternalRows(path) {
		return maxExternalRows
	}
	return maxExcelRows
}
