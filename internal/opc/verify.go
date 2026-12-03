package opc

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"runtime"
	"sync"
	"sync/atomic"
)

const (
	asyncVerifyChunkSize = 256 << 10
	asyncVerifyBuffers   = 4
)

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
	if bgErr != nil && (mainErr == nil || errors.Is(mainErr, context.Canceled) && ctx.Err() == nil) {
		return bgErr
	}
	return mainErr
}
