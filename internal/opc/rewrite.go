// Package opc copies and verifies the physical ZIP parts of a preflighted
// Open Packaging Conventions document. Its callers own part relationships,
// worksheet coordinates and the format-specific edits.
package opc

import (
	"archive/zip"
	"compress/flate"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"maps"
	"runtime"
	"slices"
	"strings"
)

// Change leaves the compressed data intact by default. Remove omits the part.
// Write supplies the uncompressed replacement when the part has changed.
type Change struct {
	Remove bool
	Write  func(source io.Reader, output io.Writer) error
}

// Receipt records the verified SHA-256 digests and changed-part set of a
// rewritten OPC package.
type Receipt struct {
	Parts   map[string][32]byte
	Changed map[string]bool
}

// DeflateWriter is the minimal streaming raw-DEFLATE compressor interface
// implemented by compress/flate.Writer and compatible drop-in compressors.
type DeflateWriter interface {
	io.WriteCloser
	Flush() error
	Reset(io.Writer)
}

// RewriteOptions configures optional behavior for RewriteWithOptions and
// RewriteWithAdditionsOptions.
type RewriteOptions struct {
	// NewDeflate creates a raw-DEFLATE compressor writing to dst. When nil,
	// stdlib compress/flate at flate.BestSpeed is used.
	NewDeflate func(io.Writer) (DeflateWriter, error)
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

func Rewrite(ctx context.Context, dst io.Writer, source *zip.Reader, plan func(*zip.File) (Change, error)) (Receipt, error) {
	return RewriteWithAdditionsOptions(ctx, dst, source, nil, RewriteOptions{}, plan)
}

func RewriteWithOptions(ctx context.Context, dst io.Writer, source *zip.Reader, opts RewriteOptions, plan func(*zip.File) (Change, error)) (Receipt, error) {
	return RewriteWithAdditionsOptions(ctx, dst, source, nil, opts, plan)
}

// Newly required OPC parts have explicit names and contents and receive the
// same content-digest verification as repaired parts. Existing names may only
// be changed through plan, which also owns removals.
func RewriteWithAdditions(ctx context.Context, dst io.Writer, source *zip.Reader, added map[string][]byte, plan func(*zip.File) (Change, error)) (Receipt, error) {
	return RewriteWithAdditionsOptions(ctx, dst, source, added, RewriteOptions{}, plan)
}

func writeChangedPart(ctx context.Context, archive *zip.Writer, part *zip.File, header zip.FileHeader, hash hash.Hash, newDeflate func(io.Writer) (DeflateWriter, error), writeFn func(io.Reader, io.Writer) error, copyBuf *[]byte) error {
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
		pw := newParallelDeflateWriterWith(hash, parallelDeflateChunkSize, workers, hint, newDeflate)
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
		header.Extra = stripZIP64Extra(header.Extra)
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
	header.Extra = stripZIP64Extra(header.Extra)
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

func RewriteWithAdditionsOptions(ctx context.Context, dst io.Writer, source *zip.Reader, added map[string][]byte, opts RewriteOptions, plan func(*zip.File) (Change, error)) (Receipt, error) {
	result := Receipt{Parts: make(map[string][32]byte, len(source.File)+len(added)), Changed: make(map[string]bool)}
	archive := zip.NewWriter(dst)
	if opts.NewDeflate != nil {
		archive.RegisterCompressor(zip.Deflate, func(out io.Writer) (io.WriteCloser, error) {
			return opts.NewDeflate(out)
		})
	} else {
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
	}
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
			header.Extra = stripZIP64Extra(header.Extra)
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
			if err := writeChangedPart(ctx, archive, part, header, hash, opts.NewDeflate, change.Write, &copyBuf); err != nil {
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

// stripZIP64Extra returns a copy of extra with any 0x0001 ZIP64 extended
// information extra blocks removed so archive/zip writes clean ZIP64 headers
// without duplicating stale blocks or mutating source FileHeader.Extra slices.
func stripZIP64Extra(extra []byte) []byte {
	if len(extra) == 0 {
		return nil
	}
	var out []byte
	for i := 0; i < len(extra); {
		if i+4 > len(extra) {
			return nil
		}
		tag := binary.LittleEndian.Uint16(extra[i : i+2])
		size := int(binary.LittleEndian.Uint16(extra[i+2 : i+4]))
		if i+4+size > len(extra) {
			return nil
		}
		if tag != 0x0001 {
			out = append(out, extra[i:i+4+size]...)
		}
		i += 4 + size
	}
	return out
}
