package opc

import (
	"compress/flate"
	"hash"
	"hash/crc32"
	"io"
	"os"
	"sync"
	"sync/atomic"
)

const (
	asyncPipeThreshold       = 1 << 20
	asyncChunkSize           = 256 << 10
	asyncChunkBuffers        = 3
	parallelDeflateThreshold = 2 << 20
	parallelDeflateChunkSize = 1 << 20
	parallelDeflateSpillMax  = 16 << 20
	parallelOutPoolMax       = 512 << 10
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
	parallelInputPool = sync.Pool{
		New: func() any {
			b := make([]byte, 0, parallelDeflateChunkSize)
			return &b
		},
	}
	parallelOutPool = sync.Pool{}
)

func getParallelInputBuf(chunkSize int) []byte {
	if chunkSize == parallelDeflateChunkSize {
		if bp, ok := parallelInputPool.Get().(*[]byte); ok && bp != nil && cap(*bp) == parallelDeflateChunkSize {
			return (*bp)[:0]
		}
	}
	return make([]byte, 0, chunkSize)
}

func putParallelInputBuf(b []byte) {
	if cap(b) == parallelDeflateChunkSize {
		buf := b[:0]
		parallelInputPool.Put(&buf)
	}
}

func getParallelOutBuf(minCap int) []byte {
	if bp, ok := parallelOutPool.Get().(*[]byte); ok && bp != nil {
		b := (*bp)[:0]
		if cap(b) >= minCap {
			return b
		}
	}
	return make([]byte, 0, max(minCap, 64))
}

func putParallelOutBuf(b []byte) {
	if cap(b) > 0 && cap(b) <= parallelOutPoolMax {
		buf := b[:0]
		parallelOutPool.Put(&buf)
	}
}

type sliceWriter struct {
	buf []byte
}

func (w *sliceWriter) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	return len(p), nil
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

	chunks         [][]byte
	hasFinal       bool
	spill          *os.File
	spillPath      string
	spillMax       int64
	compressedSize int64
	rawSize        int64
	crc            uint32
}

func newParallelDeflateWriter(digest hash.Hash, chunkSize, workers int, hintCompressed int) *parallelDeflateWriter {
	return newParallelDeflateWriterWith(digest, chunkSize, workers, hintCompressed, nil)
}

func newParallelDeflateWriterWith(digest hash.Hash, chunkSize, workers int, hintCompressed int, newDeflate func(io.Writer) (DeflateWriter, error)) *parallelDeflateWriter {
	if chunkSize <= 0 {
		chunkSize = parallelDeflateChunkSize
	}
	if workers < 1 {
		workers = 1
	}
	bufCount := workers + 2
	chunkCap := 8
	if hintCompressed > 0 {
		chunkCap = max(chunkCap, min(hintCompressed/(64<<10)+2, 256))
	}
	pw := &parallelDeflateWriter{
		freeCh:    make(chan []byte, bufCount),
		workCh:    make(chan deflateJob, bufCount),
		hashCh:    make(chan deflateJob, bufCount),
		orderedCh: make(chan (chan deflateResult), bufCount),
		stopCh:    make(chan struct{}),
		chunks:    make([][]byte, 0, chunkCap),
		spillMax:  parallelDeflateSpillMax,
	}
	for range bufCount - 1 {
		pw.freeCh <- getParallelInputBuf(chunkSize)
	}
	pw.cur = getParallelInputBuf(chunkSize)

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
			var customFW DeflateWriter
			var stdFW *flate.Writer
			defer func() {
				if customFW != nil {
					customFW.Reset(io.Discard)
					_ = customFW.Close()
				}
				if stdFW != nil {
					stdFW.Reset(io.Discard)
					flateBestSpeedPool.Put(stdFW)
				}
			}()
			for job := range pw.workCh {
				var res deflateResult
				if pw.err() == nil {
					sw := sliceWriter{buf: getParallelOutBuf(max(len(job.data)/5, 64))}
					var err error
					if newDeflate != nil {
						if customFW == nil {
							customFW, err = newDeflate(&sw)
						} else {
							customFW.Reset(&sw)
						}
						if err == nil {
							_, err = customFW.Write(job.data)
						}
						if err == nil {
							err = customFW.Flush()
						}
						if customFW != nil {
							customFW.Reset(io.Discard)
						}
					} else {
						if stdFW == nil {
							if pooled, ok := flateBestSpeedPool.Get().(*flate.Writer); ok && pooled != nil {
								stdFW = pooled
								stdFW.Reset(&sw)
							} else {
								stdFW, err = flate.NewWriter(&sw, flate.BestSpeed)
							}
						} else {
							stdFW.Reset(&sw)
						}
						if err == nil {
							_, err = stdFW.Write(job.data)
						}
						if err == nil {
							err = stdFW.Flush()
						}
						if stdFW != nil {
							stdFW.Reset(io.Discard)
						}
					}
					if err != nil {
						putParallelOutBuf(sw.buf)
						pw.setErr(err)
						res.err = err
					} else {
						res.compressed = sw.buf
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
				putParallelOutBuf(res.compressed)
				continue
			}
			if res.err != nil {
				putParallelOutBuf(res.compressed)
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
			if err := pw.appendFinalBlock(); err != nil {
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

func (w *parallelDeflateWriter) spillExistingChunks() error {
	tmp, err := os.CreateTemp("", "excellens-opc-*")
	if err != nil {
		return err
	}
	w.spill = tmp
	w.spillPath = tmp.Name()
	for i, ch := range w.chunks {
		if len(ch) > 0 {
			if _, err := w.spill.Write(ch); err != nil {
				return err
			}
		}
		putParallelOutBuf(ch)
		w.chunks[i] = nil
	}
	w.chunks = nil
	return nil
}

func (w *parallelDeflateWriter) appendCompressed(b []byte) error {
	if len(b) == 0 {
		putParallelOutBuf(b)
		return nil
	}
	if w.spill == nil && w.compressedSize+int64(len(b)) <= w.spillMax {
		w.chunks = append(w.chunks, b)
		w.compressedSize += int64(len(b))
		return nil
	}
	if w.spill == nil {
		if err := w.spillExistingChunks(); err != nil {
			putParallelOutBuf(b)
			return err
		}
	}
	_, err := w.spill.Write(b)
	putParallelOutBuf(b)
	if err != nil {
		return err
	}
	w.compressedSize += int64(len(b))
	return nil
}

func (w *parallelDeflateWriter) appendFinalBlock() error {
	if w.spill == nil && w.compressedSize+int64(len(finalDeflateBlock)) <= w.spillMax {
		w.hasFinal = true
		w.compressedSize += int64(len(finalDeflateBlock))
		return nil
	}
	if w.spill == nil {
		if err := w.spillExistingChunks(); err != nil {
			return err
		}
	}
	if _, err := w.spill.Write(finalDeflateBlock); err != nil {
		return err
	}
	w.compressedSize += int64(len(finalDeflateBlock))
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
	if w.cur != nil {
		putParallelInputBuf(w.cur)
		w.cur = nil
	}
	for {
		select {
		case buf := <-w.freeCh:
			putParallelInputBuf(buf)
		default:
			goto drained
		}
	}
drained:
	for i, ch := range w.chunks {
		putParallelOutBuf(ch)
		w.chunks[i] = nil
	}
	w.chunks = nil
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
	for _, ch := range w.chunks {
		if _, err := out.Write(ch); err != nil {
			return err
		}
	}
	if w.hasFinal {
		if _, err := out.Write(finalDeflateBlock); err != nil {
			return err
		}
	}
	return nil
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
