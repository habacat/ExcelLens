package server

import (
	"context"
	"crypto/sha256"
	"errors"
	"hash"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync/atomic"

	"excellens/internal/fileidentity"
)

// Produce a block manifest in the export write pass, including ZIP trailers.
// 128 bytes of digests per MiB. No dependence on path or timestamp uniqueness.
const exportBlockBytes = 256 << 10

type exportSum = [sha256.Size]byte

type exportDigest struct {
	hash   hash.Hash
	size   int64
	blocks []exportSum
}

func newExportDigest() *exportDigest { return &exportDigest{hash: sha256.New()} }

func (d *exportDigest) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		take := min(len(p), exportBlockBytes-int(d.size%exportBlockBytes))
		_, _ = d.hash.Write(p[:take])
		p = p[take:]
		d.size += int64(take)
		if d.size%exportBlockBytes == 0 {
			d.flush()
		}
	}
	return n, nil
}

func (d *exportDigest) flush() {
	var sum exportSum
	d.hash.Sum(sum[:0])
	d.blocks = append(d.blocks, sum)
	d.hash.Reset()
}

func (d *exportDigest) finish(info os.FileInfo) *exportProof {
	if d.size%exportBlockBytes != 0 {
		d.flush()
	}
	return &exportProof{info: info, blocks: d.blocks}
}

type exportProof struct {
	hint   int64
	info   os.FileInfo
	blocks []exportSum
	// Only a protected handle with a reliable revision and a fully verified
	// manifest can populate this memo. Timestamps alone never skip a digest.
	verified atomic.Pointer[fileidentity.Stamp]
}

// A changed hint invalidates a partial preflight even if a different block
// was edited. An unchanged hint is never sufficient to accept content.
func (p *exportProof) observe(path string) {
	file, err := os.Open(path)
	if err != nil {
		return
	}
	defer func() { _ = file.Close() }()
	if info, err := file.Stat(); err == nil && os.SameFile(p.info, info) {
		p.hint = fileidentity.ChangeHint(file, info)
	}
}

type exportDownload struct {
	io.ReadSeeker
	io.Closer
}

// This only narrows preflight for an unambiguous single range. ServeContent
// remains responsible for HTTP validation, multipart and If-Range handling.
func exportCheckSpan(r *http.Request, info os.FileInfo) (int64, int64) {
	size := info.Size()
	// ServeContent ignores Range when the validator cannot be satisfied.
	// Downloads don't set an ETag, so only an identical HTTP date can match.
	if validator := r.Header.Get("If-Range"); validator != "" {
		if when, err := http.ParseTime(validator); err != nil || when.Unix() != info.ModTime().Unix() || info.ModTime().IsZero() || when.Unix() == 0 {
			return 0, size
		}
	}
	if r.Method != http.MethodGet {
		return 0, size
	}
	value, ok := strings.CutPrefix(r.Header.Get("Range"), "bytes=")
	if !ok || strings.Contains(value, ",") {
		return 0, size
	}
	first, last, ok := strings.Cut(value, "-")
	if !ok {
		return 0, size
	}
	if first == "" {
		n, err := strconv.ParseInt(last, 10, 64)
		if err == nil && n > 0 && n < size {
			return size - n, size
		}
		return 0, size
	}
	start, err := strconv.ParseInt(first, 10, 64)
	if err != nil || start < 0 || start >= size {
		return 0, size
	}
	if last == "" {
		return start, size
	}
	end, err := strconv.ParseInt(last, 10, 64)
	if err != nil || end < start {
		return 0, size
	}
	return start, min(end, size-1) + 1
}

// A mutable filesystem may change even after preflight. Only copy bytes
// from the exact block buffer that passed verification, including on seek.
type checkedExport struct {
	ctx   context.Context
	src   io.ReaderAt
	proof *exportProof
	buf   []byte
	start int64
}

func (v *checkedExport) load(offset int64) error {
	if err := v.ctx.Err(); err != nil {
		return err
	}
	start := offset / exportBlockBytes * exportBlockBytes
	if start == v.start && len(v.buf) > 0 {
		return nil
	}
	n := min(int64(exportBlockBytes), v.proof.info.Size()-start)
	if n <= 0 {
		return io.EOF
	}
	if cap(v.buf) < int(n) {
		v.buf = make([]byte, n)
	}
	v.buf = v.buf[:n]
	v.start = -1
	if _, err := v.src.ReadAt(v.buf, start); err != nil {
		return err
	}
	if sha256.Sum256(v.buf) != v.proof.blocks[start/exportBlockBytes] {
		return os.ErrInvalid
	}
	v.start = start
	return nil
}

func (v *checkedExport) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, os.ErrInvalid
	}
	n := 0
	for n < len(p) {
		if err := v.load(off); err != nil {
			return n, err
		}
		copied := copy(p[n:], v.buf[off-v.start:])
		n += copied
		off += int64(copied)
	}
	return n, nil
}

// Opening a report and serving a download must bind the same file identity.
// The returned descriptor is used directly, even if its name is reassigned.
func openExportHandle(path string, proof *exportProof) (*os.File, os.FileInfo, bool, error) {
	if proof == nil || proof.info == nil {
		return nil, nil, false, os.ErrInvalid
	}
	file, protected, err := fileidentity.Open(path)
	if err != nil {
		return nil, nil, false, err
	}
	info, err := file.Stat()
	if err == nil && (!os.SameFile(proof.info, info) || info.Size() != proof.info.Size() || !info.ModTime().Equal(proof.info.ModTime()) ||
		int64(len(proof.blocks)) != (info.Size()+exportBlockBytes-1)/exportBlockBytes) {
		err = os.ErrInvalid
	}
	if err != nil {
		return nil, nil, false, errors.Join(err, file.Close())
	}
	return file, info, protected, nil
}

// The report parser needs every byte for its content fingerprint. Verify each
// block as it is consumed, with no redundant preflight pass or path-only read.
func openReportReader(ctx context.Context, path string, proof *exportProof) (io.ReadSeekCloser, error) {
	file, info, _, err := openExportHandle(path, proof)
	if err != nil {
		return nil, err
	}
	checked := &checkedExport{ctx: ctx, src: file, proof: proof, start: -1}
	return &exportDownload{io.NewSectionReader(checked, 0, info.Size()), file}, nil
}

func openPublishedExport(r *http.Request, path string, proof *exportProof) (*exportDownload, error) {
	file, info, protected, err := openExportHandle(path, proof)
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*exportDownload, error) { return nil, errors.Join(err, file.Close()) }
	var stamp fileidentity.Stamp
	var reliable bool
	if protected {
		stamp, reliable = fileidentity.Revision(file, info)
		if known := proof.verified.Load(); reliable && known != nil {
			if *known != stamp {
				return fail(os.ErrInvalid)
			}
			return &exportDownload{file, file}, nil
		}
	}
	start, end := exportCheckSpan(r, info)
	if proof.hint != 0 && fileidentity.ChangeHint(file, info) != proof.hint {
		start, end = 0, info.Size()
	}
	checked := &checkedExport{ctx: r.Context(), src: file, proof: proof, start: -1}
	for at := start / exportBlockBytes * exportBlockBytes; at < end; at += exportBlockBytes {
		if err := checked.load(at); err != nil {
			return fail(err)
		}
	}
	if protected {
		if reliable && start/exportBlockBytes == 0 && (end+exportBlockBytes-1)/exportBlockBytes == int64(len(proof.blocks)) {
			after, ok := fileidentity.Revision(file, info)
			if !ok || stamp != after {
				return fail(os.ErrInvalid)
			}
			proof.verified.Store(&stamp)
		}
		return &exportDownload{file, file}, nil
	}
	return &exportDownload{io.NewSectionReader(checked, 0, info.Size()), file}, nil
}
