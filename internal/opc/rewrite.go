// Package opc copies and verifies the physical ZIP parts of a preflighted
// Open Packaging Conventions document. Its callers own part relationships,
// worksheet coordinates and the format-specific edits.
package opc

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"hash/crc32"
	"io"
	"io/fs"
	"maps"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
)

// Change leaves the compressed data intact by default. Remove omits the part.
// Write supplies the uncompressed replacement when the part has changed.
type Change struct {
	Remove bool
	Write  func(source io.Reader, output io.Writer) error
}

type Receipt struct {
	Parts   map[string][32]byte
	Changed map[string]bool
}

type cancelReader struct {
	ctx context.Context
	src io.Reader
}

func (r cancelReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.src.Read(p)
}

type reusableFlate struct {
	fw    *flate.Writer
	inUse bool
}

type flateHandle struct {
	pool *reusableFlate
	fw   *flate.Writer
}

func (h *flateHandle) Write(p []byte) (int, error) { return h.fw.Write(p) }

func (h *flateHandle) Close() error {
	err := h.fw.Close()
	if h.pool != nil {
		h.pool.inUse = false
	}
	return err
}

// asyncChunkWriter overlaps source decompression/patching with DEFLATE+SHA-256
// compression for large changed parts using a small fixed pool of 256 KiB buffers.
type asyncChunkWriter struct {
	cur       []byte
	freeCh    chan []byte
	dataCh    chan []byte
	doneCh    chan error
	errCh     chan error
	closeOnce sync.Once
	closeErr  error
	failErr   error
}

const (
	asyncPipeThreshold       = 1 << 20
	asyncChunkSize           = 256 << 10
	asyncChunkBuffers        = 3
	parallelDeflateThreshold = 2 << 20
	parallelDeflateChunkSize = 1 << 20
	parallelDeflateSpillMax  = 16 << 20
	asyncVerifyChunkSize     = 256 << 10
	asyncVerifyBuffers       = 4
)

// RFC 1951 final empty stored block: BFINAL=1, BTYPE=00, LEN=0, NLEN=0xFFFF.
var (
	finalDeflateBlock  = []byte{0x01, 0x00, 0x00, 0xff, 0xff}
	flateBestSpeedPool = sync.Pool{
		New: func() any {
			fw, _ := flate.NewWriter(io.Discard, flate.BestSpeed)
			return fw
		},
	}
)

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
	for n := range 32 {
		square[n] = gf2MatrixTimes(mat, mat[n])
	}
}

// crc32Combine combines IEEE CRC-32 checksums of two sequential byte blocks
// without re-reading the first block, where len2 is the length of the second block.
func crc32Combine(crc1, crc2 uint32, len2 int64) uint32 {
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
	for len2 > 0 {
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
	}
	return crc1 ^ crc2
}

type deflateJob struct {
	data []byte
	refs *atomic.Int32
	res  chan deflateResult
}

type deflateResult struct {
	compressed []byte
	crc        uint32
	rawLen     int64
	err        error
}

// parallelDeflateWriter compresses incoming bytes in independent byte-aligned
// RFC 1951 sync-flush DEFLATE blocks across a bounded worker pool while computing
// per-chunk CRC-32 and sequential SHA-256 concurrently.
type parallelDeflateWriter struct {
	cur       []byte
	freeCh    chan []byte
	workCh    chan deflateJob
	hashCh    chan deflateJob
	orderedCh chan (chan deflateResult)
	stopCh    chan struct{}
	stopOnce  sync.Once
	closeOnce sync.Once
	wg        sync.WaitGroup

	errMu   sync.Mutex
	failErr error

	mem            bytes.Buffer
	spill          *os.File
	spillPath      string
	spillMax       int64
	compressedSize int64
	rawSize        int64
	crc            uint32
}

func newParallelDeflateWriter(digest hash.Hash, chunkSize, workers int, hintCompressed int) *parallelDeflateWriter {
	if chunkSize <= 0 {
		chunkSize = parallelDeflateChunkSize
	}
	if workers < 1 {
		workers = 1
	}
	bufCount := workers + 2
	pw := &parallelDeflateWriter{
		freeCh:    make(chan []byte, bufCount),
		workCh:    make(chan deflateJob, bufCount),
		hashCh:    make(chan deflateJob, bufCount),
		orderedCh: make(chan (chan deflateResult), bufCount),
		stopCh:    make(chan struct{}),
		spillMax:  parallelDeflateSpillMax,
	}
	if hintCompressed > 0 {
		pw.mem.Grow(min(hintCompressed, parallelDeflateSpillMax))
	}
	for range bufCount - 1 {
		pw.freeCh <- make([]byte, 0, chunkSize)
	}
	pw.cur = make([]byte, 0, chunkSize)

	// Sequential SHA-256 goroutine (overlaps with deflate workers & producer).
	pw.wg.Add(1)
	go func() {
		defer pw.wg.Done()
		for job := range pw.hashCh {
			if pw.err() == nil && digest != nil {
				_, _ = digest.Write(job.data)
			}
			if job.refs.Add(-1) == 0 {
				pw.freeCh <- job.data[:0]
			}
		}
	}()

	// Parallel DEFLATE + CRC-32 workers.
	pw.wg.Add(workers)
	for range workers {
		go func() {
			defer pw.wg.Done()
			var fw *flate.Writer
			defer func() {
				if fw != nil {
					fw.Reset(io.Discard)
					flateBestSpeedPool.Put(fw)
				}
			}()
			for job := range pw.workCh {
				var res deflateResult
				if pw.err() == nil {
					var out bytes.Buffer
					out.Grow(max(len(job.data)/5, 64))
					var err error
					if fw == nil {
						if pooled, ok := flateBestSpeedPool.Get().(*flate.Writer); ok && pooled != nil {
							fw = pooled
							fw.Reset(&out)
						} else {
							fw, err = flate.NewWriter(&out, flate.BestSpeed)
						}
					} else {
						fw.Reset(&out)
					}
					if err == nil {
						_, err = fw.Write(job.data)
					}
					if err == nil {
						err = fw.Flush()
					}
					if err != nil {
						pw.setErr(err)
						res.err = err
					} else {
						res.compressed = out.Bytes()
						res.crc = crc32.ChecksumIEEE(job.data)
						res.rawLen = int64(len(job.data))
					}
				}
				if job.refs.Add(-1) == 0 {
					pw.freeCh <- job.data[:0]
				}
				job.res <- res
			}
		}()
	}

	// Ordered collector combining CRC-32 and storing compressed blocks (spilling >16 MiB).
	pw.wg.Add(1)
	go func() {
		defer pw.wg.Done()
		for resCh := range pw.orderedCh {
			res := <-resCh
			if pw.err() != nil {
				continue
			}
			if res.err != nil {
				pw.setErr(res.err)
				continue
			}
			if err := pw.appendCompressed(res.compressed); err != nil {
				pw.setErr(err)
				continue
			}
			pw.crc = crc32Combine(pw.crc, res.crc, res.rawLen)
			pw.rawSize += res.rawLen
		}
		if pw.err() == nil {
			if err := pw.appendCompressed(finalDeflateBlock); err != nil {
				pw.setErr(err)
			}
		}
	}()

	return pw
}

func (w *parallelDeflateWriter) err() error {
	w.errMu.Lock()
	err := w.failErr
	w.errMu.Unlock()
	return err
}

func (w *parallelDeflateWriter) setErr(err error) {
	if err == nil {
		return
	}
	w.errMu.Lock()
	if w.failErr == nil {
		w.failErr = err
		w.stopOnce.Do(func() { close(w.stopCh) })
	}
	w.errMu.Unlock()
}

func (w *parallelDeflateWriter) appendCompressed(b []byte) error {
	if len(b) == 0 {
		return nil
	}
	if w.spill == nil && int64(w.mem.Len())+int64(len(b)) <= w.spillMax {
		_, _ = w.mem.Write(b)
		w.compressedSize += int64(len(b))
		return nil
	}
	if w.spill == nil {
		tmp, err := os.CreateTemp("", "excellens-opc-*")
		if err != nil {
			return err
		}
		w.spill = tmp
		w.spillPath = tmp.Name()
		if w.mem.Len() > 0 {
			if _, err := w.spill.Write(w.mem.Bytes()); err != nil {
				return err
			}
			w.mem.Reset()
		}
	}
	if _, err := w.spill.Write(b); err != nil {
		return err
	}
	w.compressedSize += int64(len(b))
	return nil
}

func (w *parallelDeflateWriter) dispatch() error {
	if len(w.cur) == 0 {
		return nil
	}
	if err := w.err(); err != nil {
		return err
	}
	refs := new(atomic.Int32)
	refs.Store(2)
	resCh := make(chan deflateResult, 1)
	job := deflateJob{data: w.cur, refs: refs, res: resCh}
	w.cur = nil
	w.orderedCh <- resCh
	w.hashCh <- job
	w.workCh <- job
	select {
	case buf := <-w.freeCh:
		w.cur = buf
	case <-w.stopCh:
		return w.err()
	}
	return w.err()
}

func (w *parallelDeflateWriter) Write(p []byte) (int, error) {
	if err := w.err(); err != nil {
		return 0, err
	}
	written := 0
	for len(p) > 0 {
		space := cap(w.cur) - len(w.cur)
		if space == 0 {
			if err := w.dispatch(); err != nil {
				return written, err
			}
			space = cap(w.cur)
		}
		n := min(len(p), space)
		w.cur = append(w.cur, p[:n]...)
		p = p[n:]
		written += n
		if len(w.cur) == cap(w.cur) {
			if err := w.dispatch(); err != nil {
				return written, err
			}
		}
	}
	return written, nil
}

func (w *parallelDeflateWriter) Close() error {
	w.closeOnce.Do(func() {
		if w.err() == nil && len(w.cur) > 0 {
			refs := new(atomic.Int32)
			refs.Store(2)
			resCh := make(chan deflateResult, 1)
			job := deflateJob{data: w.cur, refs: refs, res: resCh}
			w.cur = nil
			w.orderedCh <- resCh
			w.hashCh <- job
			w.workCh <- job
		}
		close(w.workCh)
		close(w.hashCh)
		close(w.orderedCh)
		w.wg.Wait()
	})
	return w.err()
}

func (w *parallelDeflateWriter) Cleanup() {
	_ = w.Close()
	if w.spill != nil {
		_ = w.spill.Close()
		w.spill = nil
	}
	if w.spillPath != "" {
		_ = os.Remove(w.spillPath)
		w.spillPath = ""
	}
}

func (w *parallelDeflateWriter) WriteTo(out io.Writer, copyBuf []byte) error {
	if w.spill != nil {
		if _, err := w.spill.Seek(0, io.SeekStart); err != nil {
			return err
		}
		_, err := io.CopyBuffer(out, w.spill, copyBuf)
		return err
	}
	_, err := out.Write(w.mem.Bytes())
	return err
}

func newAsyncChunkWriter(out, hash io.Writer) *asyncChunkWriter {
	w := &asyncChunkWriter{
		freeCh: make(chan []byte, asyncChunkBuffers),
		dataCh: make(chan []byte, asyncChunkBuffers),
		doneCh: make(chan error, 1),
		errCh:  make(chan error, 1),
	}
	for range asyncChunkBuffers - 1 {
		w.freeCh <- make([]byte, 0, asyncChunkSize)
	}
	w.cur = make([]byte, 0, asyncChunkSize)
	hashCh := make(chan []byte, 1)
	hashAck := make(chan struct{}, 1)
	go func() {
		for chunk := range hashCh {
			_, _ = hash.Write(chunk)
			hashAck <- struct{}{}
		}
	}()
	go func() {
		var writeErr error
		for chunk := range w.dataCh {
			if writeErr == nil {
				hashCh <- chunk
				if _, err := out.Write(chunk); err != nil {
					writeErr = err
					select {
					case w.errCh <- err:
					default:
					}
				}
				<-hashAck
			}
			w.freeCh <- chunk[:0]
		}
		close(hashCh)
		w.doneCh <- writeErr
	}()
	return w
}

func (w *asyncChunkWriter) flushCur() error {
	if len(w.cur) == 0 {
		return nil
	}
	select {
	case err := <-w.errCh:
		w.failErr = err
		return err
	default:
	}
	w.dataCh <- w.cur
	w.cur = <-w.freeCh
	select {
	case err := <-w.errCh:
		w.failErr = err
		return err
	default:
	}
	return nil
}

func (w *asyncChunkWriter) Write(p []byte) (int, error) {
	if w.failErr != nil {
		return 0, w.failErr
	}
	written := 0
	for len(p) > 0 {
		space := cap(w.cur) - len(w.cur)
		if space == 0 {
			if err := w.flushCur(); err != nil {
				return written, err
			}
			space = cap(w.cur)
		}
		n := min(len(p), space)
		w.cur = append(w.cur, p[:n]...)
		p = p[n:]
		written += n
		if len(w.cur) == cap(w.cur) {
			if err := w.flushCur(); err != nil {
				return written, err
			}
		}
	}
	return written, nil
}

func (w *asyncChunkWriter) Close() error {
	w.closeOnce.Do(func() {
		if w.failErr == nil && len(w.cur) > 0 {
			w.dataCh <- w.cur
			w.cur = nil
		}
		close(w.dataCh)
		err := <-w.doneCh
		if w.failErr != nil {
			w.closeErr = w.failErr
		} else {
			w.closeErr = err
		}
	})
	return w.closeErr
}

func Rewrite(ctx context.Context, dst io.Writer, source *zip.Reader, plan func(*zip.File) (Change, error)) (Receipt, error) {
	return RewriteWithAdditions(ctx, dst, source, nil, plan)
}

func writeChangedPart(ctx context.Context, archive *zip.Writer, part *zip.File, header zip.FileHeader, hash hash.Hash, writeFn func(io.Reader, io.Writer) error, copyBuf *[]byte) error {
	raw, err := part.Open()
	if err != nil {
		return err
	}
	defer func() { _ = raw.Close() }()

	if header.Method == zip.Deflate && part.UncompressedSize64 >= parallelDeflateThreshold && runtime.GOMAXPROCS(0) > 1 {
		workers := min(runtime.GOMAXPROCS(0), 4)
		hint := 0
		if part.CompressedSize64 > 0 && part.CompressedSize64 < uint64(parallelDeflateSpillMax) {
			hint = int(part.CompressedSize64) + (64 << 10)
		}
		pw := newParallelDeflateWriter(hash, parallelDeflateChunkSize, workers, hint)
		defer pw.Cleanup()
		err = writeFn(cancelReader{ctx, raw}, pw)
		closeErr := pw.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
		header.Method = zip.Deflate
		header.Flags &^= 0x08
		header.ReaderVersion = 20
		header.Extra = nil
		header.CRC32 = pw.crc
		header.CompressedSize64 = uint64(pw.compressedSize)
		header.UncompressedSize64 = uint64(pw.rawSize)
		out, err := archive.CreateRaw(&header)
		if err != nil {
			return err
		}
		if pw.spill != nil && *copyBuf == nil {
			*copyBuf = make([]byte, 128<<10)
		}
		return pw.WriteTo(out, *copyBuf)
	}

	header.CRC32 = 0
	header.CompressedSize64, header.UncompressedSize64 = 0, 0
	out, err := archive.CreateHeader(&header)
	if err != nil {
		return err
	}
	if part.UncompressedSize64 >= asyncPipeThreshold && runtime.GOMAXPROCS(0) > 1 {
		aw := newAsyncChunkWriter(out, hash)
		defer func() { _ = aw.Close() }()
		err = writeFn(cancelReader{ctx, raw}, aw)
		closeErr := aw.Close()
		if err == nil {
			err = closeErr
		}
		return err
	}
	return writeFn(cancelReader{ctx, raw}, io.MultiWriter(out, hash))
}

// Newly required OPC parts have explicit names and contents and receive the
// same content-digest verification as repaired parts. Existing names may only
// be changed through plan, which also owns removals.
func RewriteWithAdditions(ctx context.Context, dst io.Writer, source *zip.Reader, added map[string][]byte, plan func(*zip.File) (Change, error)) (Receipt, error) {
	result := Receipt{Parts: make(map[string][32]byte, len(source.File)+len(added)), Changed: make(map[string]bool)}
	archive := zip.NewWriter(dst)
	var compressor reusableFlate
	archive.RegisterCompressor(zip.Deflate, func(out io.Writer) (io.WriteCloser, error) {
		if !compressor.inUse {
			if compressor.fw == nil {
				fw, err := flate.NewWriter(out, flate.BestSpeed)
				if err != nil {
					return nil, err
				}
				compressor.fw = fw
			} else {
				compressor.fw.Reset(out)
			}
			compressor.inUse = true
			return &flateHandle{pool: &compressor, fw: compressor.fw}, nil
		}
		fw, err := flate.NewWriter(out, flate.BestSpeed)
		if err != nil {
			return nil, err
		}
		return &flateHandle{fw: fw}, nil
	})
	if err := archive.SetComment(source.Comment); err != nil {
		return Receipt{}, err
	}
	hash := sha256.New()
	var copyBuf []byte
	for _, part := range source.File {
		if _, exists := added[part.Name]; exists {
			return Receipt{}, fmt.Errorf("部件已存在：%s", part.Name)
		}
		if err := ctx.Err(); err != nil {
			return Receipt{}, err
		}
		if part.FileInfo().IsDir() {
			continue
		}
		change, err := plan(part)
		if err != nil {
			return Receipt{}, err
		}
		if change.Remove {
			result.Changed[part.Name] = true
			continue
		}
		header := part.FileHeader
		hash.Reset()
		if change.Write == nil {
			raw, err := part.OpenRaw()
			if err != nil {
				return Receipt{}, err
			}
			out, err := archive.CreateRaw(&header)
			if err != nil {
				return Receipt{}, err
			}
			if copyBuf == nil {
				copyBuf = make([]byte, 128<<10)
			}
			if _, err = io.CopyBuffer(io.MultiWriter(out, hash), cancelReader{ctx, raw}, copyBuf); err != nil {
				return Receipt{}, err
			}
		} else {
			if err := writeChangedPart(ctx, archive, part, header, hash, change.Write, &copyBuf); err != nil {
				return Receipt{}, err
			}
			result.Changed[part.Name] = true
		}
		var digest [32]byte
		hash.Sum(digest[:0])
		result.Parts[part.Name] = digest
	}
	for _, name := range slices.Sorted(maps.Keys(added)) {
		if err := ctx.Err(); err != nil {
			return Receipt{}, err
		}
		if !fs.ValidPath(name) || name == "." || strings.ContainsAny(name, "\\:#?%") {
			return Receipt{}, fmt.Errorf("部件路径无效：%s", name)
		}
		out, err := archive.Create(name)
		if err != nil {
			return Receipt{}, err
		}
		if _, err = out.Write(added[name]); err != nil {
			return Receipt{}, err
		}
		result.Parts[name] = sha256.Sum256(added[name])
		result.Changed[name] = true
	}
	if err := archive.Close(); err != nil {
		return Receipt{}, err
	}
	return result, nil
}

type verifyReader struct {
	ctx     context.Context
	src     io.Reader
	hash    io.Writer
	rem     int64
	eof     bool
	readErr error
}

func (r *verifyReader) Read(p []byte) (int, error) {
	if r.eof || r.rem <= 0 {
		return 0, io.EOF
	}
	if err := r.ctx.Err(); err != nil {
		r.readErr = err
		return 0, err
	}
	if int64(len(p)) > r.rem {
		p = p[:r.rem]
	}
	n, err := r.src.Read(p)
	if n > 0 {
		r.rem -= int64(n)
		if r.hash != nil {
			_, _ = r.hash.Write(p[:n])
		}
	}
	if err == io.EOF {
		r.eof = true
	} else if err != nil {
		r.readErr = err
	}
	return n, err
}

type verifyChunk struct {
	data []byte
	refs *atomic.Int32
	err  error
}

// asyncVerifyReader overlaps ZIP DEFLATE decompression/CRC32, SHA-256 hashing,
// and caller XML inspection on large changed parts with a bounded 1 MiB pool.
type asyncVerifyReader struct {
	freeCh    chan []byte
	hashCh    chan verifyChunk
	outCh     chan verifyChunk
	stopCh    chan struct{}
	stopOnce  sync.Once
	closeOnce sync.Once
	wg        sync.WaitGroup

	cur     verifyChunk
	off     int
	eof     bool
	readErr error
	written int64
}

func newAsyncVerifyReader(ctx context.Context, src io.Reader, digest io.Writer, maxBytes int64) *asyncVerifyReader {
	r := &asyncVerifyReader{
		freeCh: make(chan []byte, asyncVerifyBuffers),
		hashCh: make(chan verifyChunk, asyncVerifyBuffers),
		outCh:  make(chan verifyChunk, asyncVerifyBuffers+1),
		stopCh: make(chan struct{}),
	}
	for range asyncVerifyBuffers {
		r.freeCh <- make([]byte, asyncVerifyChunkSize)
	}
	r.wg.Add(2)
	go func() {
		defer r.wg.Done()
		for ch := range r.hashCh {
			if digest != nil {
				_, _ = digest.Write(ch.data)
			}
			if ch.refs.Add(-1) == 0 {
				r.freeCh <- ch.data[:cap(ch.data)]
			}
		}
	}()
	go func() {
		defer r.wg.Done()
		defer close(r.hashCh)
		defer close(r.outCh)
		rem := maxBytes + 1
		for {
			if rem <= 0 {
				r.outCh <- verifyChunk{err: io.EOF}
				return
			}
			if err := ctx.Err(); err != nil {
				r.readErr = err
				r.outCh <- verifyChunk{err: err}
				return
			}
			var buf []byte
			select {
			case buf = <-r.freeCh:
			case <-r.stopCh:
				return
			}
			filled := 0
			var readErr error
			for filled < len(buf) && rem > 0 {
				if err := ctx.Err(); err != nil {
					readErr = err
					break
				}
				select {
				case <-r.stopCh:
					r.freeCh <- buf
					return
				default:
				}
				target := buf[filled:]
				if int64(len(target)) > rem {
					target = target[:rem]
				}
				n, err := src.Read(target)
				if n > 0 {
					filled += n
					rem -= int64(n)
					r.written += int64(n)
				}
				if err != nil {
					readErr = err
					break
				}
			}
			if filled > 0 {
				refs := new(atomic.Int32)
				refs.Store(2)
				ch := verifyChunk{data: buf[:filled], refs: refs}
				r.hashCh <- ch
				r.outCh <- ch
			} else {
				r.freeCh <- buf
			}
			if errors.Is(readErr, io.EOF) {
				r.outCh <- verifyChunk{err: io.EOF}
				return
			}
			if readErr != nil {
				r.readErr = readErr
				r.outCh <- verifyChunk{err: readErr}
				return
			}
		}
	}()
	return r
}

func (r *asyncVerifyReader) releaseCur() {
	if r.cur.refs != nil {
		if r.cur.refs.Add(-1) == 0 {
			r.freeCh <- r.cur.data[:cap(r.cur.data)]
		}
		r.cur = verifyChunk{}
		r.off = 0
	}
}

func (r *asyncVerifyReader) Read(p []byte) (int, error) {
	for {
		if r.off < len(r.cur.data) {
			n := copy(p, r.cur.data[r.off:])
			r.off += n
			if r.off == len(r.cur.data) {
				r.releaseCur()
			}
			return n, nil
		}
		if r.eof {
			return 0, io.EOF
		}
		ch, ok := <-r.outCh
		if !ok {
			r.eof = true
			return 0, io.EOF
		}
		if ch.err != nil {
			if errors.Is(ch.err, io.EOF) {
				r.eof = true
			}
			return 0, ch.err
		}
		r.cur = ch
		r.off = 0
	}
}

func (r *asyncVerifyReader) Drain() error {
	r.releaseCur()
	if r.eof {
		return nil
	}
	for ch := range r.outCh {
		if ch.refs != nil && ch.refs.Add(-1) == 0 {
			r.freeCh <- ch.data[:cap(ch.data)]
		}
		if ch.err != nil {
			if errors.Is(ch.err, io.EOF) {
				r.eof = true
				return nil
			}
			return ch.err
		}
	}
	r.eof = true
	return nil
}

func (r *asyncVerifyReader) Close() {
	r.closeOnce.Do(func() {
		r.stopOnce.Do(func() { close(r.stopCh) })
		r.releaseCur()
		for ch := range r.outCh {
			if ch.refs != nil && ch.refs.Add(-1) == 0 {
				r.freeCh <- ch.data[:cap(ch.data)]
			}
		}
		r.wg.Wait()
	})
}

func verifyChangedPart(vctx context.Context, part *zip.File, expected [32]byte, hash hash.Hash, buf []byte, maxBytes int64, inspect func(*zip.File, io.Reader) error) error {
	if err := vctx.Err(); err != nil {
		return err
	}
	stream, err := part.Open()
	if err != nil {
		return err
	}
	defer func() { _ = stream.Close() }()
	hash.Reset()

	var written int64
	if inspect != nil && part.UncompressedSize64 >= asyncPipeThreshold && runtime.GOMAXPROCS(0) > 1 {
		ar := newAsyncVerifyReader(vctx, stream, hash, maxBytes)
		defer ar.Close()
		inspectErr := inspect(part, ar)
		if inspectErr != nil {
			ar.Close()
			if ar.readErr != nil {
				return ar.readErr
			}
			return inspectErr
		}
		if err := ar.Drain(); err != nil {
			ar.Close()
			return err
		}
		ar.Close()
		written = ar.written
	} else {
		vr := &verifyReader{
			ctx:  vctx,
			src:  stream,
			hash: hash,
			rem:  maxBytes + 1,
		}
		var inspectErr error
		if inspect != nil {
			inspectErr = inspect(part, vr)
		}
		if inspectErr != nil {
			if vr.readErr != nil {
				return vr.readErr
			}
			return inspectErr
		}
		if !vr.eof && vr.rem > 0 {
			if _, err = io.CopyBuffer(io.Discard, vr, buf); err != nil {
				return err
			}
		}
		written = (maxBytes + 1) - vr.rem
	}
	if written > maxBytes {
		return fmt.Errorf("输出部件解压体积超过安全上限：%s", part.Name)
	}
	var digest [32]byte
	hash.Sum(digest[:0])
	if digest != expected {
		return fmt.Errorf("部件核对失败：%s", part.Name)
	}
	return nil
}

// Verify checks the exact output part set and reads every part through EOF
// for CRC verification. Preserved parts must match their compressed source
// bytes. Changed parts must match the content produced by the edit plan.
func (r Receipt) Verify(ctx context.Context, archive *zip.Reader) error {
	return r.VerifyWith(ctx, archive, nil)
}

// VerifyWith checks the exact output part set, ZIP CRC32, size limits, and
// SHA-256 digests in a single streaming pass. For each changed part it calls
// inspect with the uncompressed stream (if non-nil) and drains any unread tail
// so callers can parse and verify changed parts without decompressing twice.
func (r Receipt) VerifyWith(ctx context.Context, archive *zip.Reader, inspect func(part *zip.File, stream io.Reader) error) error {
	if len(archive.File) != len(r.Parts) {
		return fmt.Errorf("输出部件数量与收据不符")
	}
	const maxVerifyPartBytes int64 = 8 << 30
	seen := make(map[string]bool, len(r.Parts))
	var changed, unchanged []*zip.File
	var largeUnchanged bool
	for _, part := range archive.File {
		if _, ok := r.Parts[part.Name]; !ok || seen[part.Name] {
			return fmt.Errorf("输出部件与收据不符：%s", part.Name)
		}
		seen[part.Name] = true
		if r.Changed[part.Name] {
			changed = append(changed, part)
		} else {
			unchanged = append(unchanged, part)
			if part.UncompressedSize64 >= 512<<10 {
				largeUnchanged = true
			}
		}
	}

	verifyUnchanged := func(vctx context.Context, part *zip.File, hash io.Writer, reset func(), sum func([]byte) []byte, buf []byte) error {
		if err := vctx.Err(); err != nil {
			return err
		}
		stream, err := part.Open()
		if err != nil {
			return err
		}
		written, err := io.CopyBuffer(io.Discard, io.LimitReader(cancelReader{vctx, stream}, maxVerifyPartBytes+1), buf)
		_ = stream.Close()
		if err != nil {
			return err
		}
		if written > maxVerifyPartBytes {
			return fmt.Errorf("输出部件解压体积超过安全上限：%s", part.Name)
		}
		reset()
		raw, err := part.OpenRaw()
		if err != nil {
			return err
		}
		if _, err = io.CopyBuffer(hash, cancelReader{vctx, raw}, buf); err != nil {
			return err
		}
		var digest [32]byte
		sum(digest[:0])
		if digest != r.Parts[part.Name] {
			return fmt.Errorf("部件核对失败：%s", part.Name)
		}
		return nil
	}

	// Verify large unchanged parts concurrently with changed parts (and each other).
	// Each zip.File.Open / OpenRaw creates an independent SectionReader over the
	// underlying ReaderAt, while inspect runs strictly sequentially on this goroutine.
	var wg sync.WaitGroup
	var bgErr error
	var bgMu sync.Mutex
	vctx, cancel := context.WithCancel(ctx)
	defer cancel()

	setBGErr := func(err error) {
		if err == nil {
			return
		}
		bgMu.Lock()
		if bgErr == nil {
			bgErr = err
			cancel()
		}
		bgMu.Unlock()
	}

	parallelUnchanged := largeUnchanged && runtime.GOMAXPROCS(0) > 1 && (len(changed) > 0 || len(unchanged) > 1)
	if parallelUnchanged {
		workers := min(runtime.GOMAXPROCS(0), 4, len(unchanged))
		jobs := make(chan *zip.File, len(unchanged))
		for _, part := range unchanged {
			jobs <- part
		}
		close(jobs)
		wg.Add(workers)
		for range workers {
			go func() {
				defer wg.Done()
				h := sha256.New()
				buf := make([]byte, 128<<10)
				for part := range jobs {
					if err := verifyUnchanged(vctx, part, h, h.Reset, h.Sum, buf); err != nil {
						setBGErr(err)
						return
					}
				}
			}()
		}
	}

	hash := sha256.New()
	buf := make([]byte, 128<<10)
	var mainErr error
	for _, part := range changed {
		if err := verifyChangedPart(vctx, part, r.Parts[part.Name], hash, buf, maxVerifyPartBytes, inspect); err != nil {
			mainErr = err
			break
		}
	}

	if mainErr != nil {
		cancel()
	}
	if parallelUnchanged {
		wg.Wait()
	} else if mainErr == nil {
		for _, part := range unchanged {
			if err := verifyUnchanged(vctx, part, hash, hash.Reset, hash.Sum, buf); err != nil {
				mainErr = err
				break
			}
		}
	}
	if bgErr != nil && (mainErr == nil || mainErr == context.Canceled && ctx.Err() == nil) {
		return bgErr
	}
	return mainErr
}
