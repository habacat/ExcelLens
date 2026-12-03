package opc

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math/rand/v2"
	"os"
	"runtime"
	"testing"
	"time"
)

func TestRewritePreservesRawPartsAndDetectsCorruptPayload(t *testing.T) {
	var input, output bytes.Buffer
	archive := zip.NewWriter(&input)
	for _, name := range []string{"format.xml", "sheet.xml", "chain.xml"} {
		w, err := archive.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = io.WriteString(w, name); err != nil {
			t.Fatal(err)
		}
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	open := func(data []byte) *zip.Reader {
		t.Helper()
		r, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	receipt, err := Rewrite(t.Context(), &output, open(input.Bytes()), func(part *zip.File) (Change, error) {
		switch part.Name {
		case "sheet.xml":
			return Change{Write: func(src io.Reader, out io.Writer) error { _, err := io.WriteString(out, "updated"); return err }}, nil
		case "chain.xml":
			return Change{Remove: true}, nil
		default:
			return Change{}, nil
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	result := open(output.Bytes())
	if err = receipt.Verify(t.Context(), result); err != nil {
		t.Fatal(err)
	}
	if len(receipt.Parts) != 2 || receipt.Changed["format.xml"] || !receipt.Changed["sheet.xml"] || !receipt.Changed["chain.xml"] {
		t.Fatal(receipt)
	}
	// The central directory still advertises the original CRC after a stored
	// payload byte is damaged. Verification must read to EOF to see this.
	offset, err := result.File[0].DataOffset()
	if err != nil {
		t.Fatal(err)
	}
	bad := bytes.Clone(output.Bytes())
	bad[offset] ^= 1
	if err = receipt.Verify(t.Context(), open(bad)); !errors.Is(err, zip.ErrChecksum) {
		t.Fatalf("expected CRC failure, got %v", err)
	}
	if err = receipt.Verify(t.Context(), open(input.Bytes())); err == nil {
		t.Fatal("unexpected part accepted")
	}
}

func TestVerifyWithStreamsChangedPartsAndDrainsTail(t *testing.T) {
	var input, output bytes.Buffer
	archive := zip.NewWriter(&input)
	for _, entry := range []struct{ name, body string }{
		{"keep.xml", "preserved payload"},
		{"sheet.xml", "original sheet content"},
	} {
		w, err := archive.Create(entry.name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, entry.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	open := func(data []byte) *zip.Reader {
		t.Helper()
		r, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	receipt, err := RewriteWithAdditions(t.Context(), &output, open(input.Bytes()), map[string][]byte{"added.xml": []byte("extra-data")}, func(part *zip.File) (Change, error) {
		if part.Name == "sheet.xml" {
			return Change{Write: func(_ io.Reader, out io.Writer) error {
				_, err := io.WriteString(out, "updated-sheet-body")
				return err
			}}, nil
		}
		return Change{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// Full read inside inspect on changed parts; unchanged keep.xml is not passed to inspect.
	seen := map[string]string{}
	err = receipt.VerifyWith(t.Context(), open(output.Bytes()), func(part *zip.File, stream io.Reader) error {
		b, err := io.ReadAll(stream)
		if err != nil {
			return err
		}
		seen[part.Name] = string(b)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(seen) != 2 || seen["sheet.xml"] != "updated-sheet-body" || seen["added.xml"] != "extra-data" {
		t.Fatalf("unexpected inspected parts: %+v", seen)
	}
	// Partial read inside inspect still drains tail and verifies full SHA-256 and CRC32.
	err = receipt.VerifyWith(t.Context(), open(output.Bytes()), func(part *zip.File, stream io.Reader) error {
		var head [4]byte
		_, err := io.ReadFull(stream, head[:])
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	// Propagates inspect error when stream is intact.
	sentinel := errors.New("bad xml")
	err = receipt.VerifyWith(t.Context(), open(output.Bytes()), func(part *zip.File, _ io.Reader) error {
		if part.Name == "sheet.xml" {
			return sentinel
		}
		return nil
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("expected inspect error, got %v", err)
	}
	// Corrupting a changed part's payload is caught even if inspect wraps the read error.
	res := open(output.Bytes())
	var sheetFile *zip.File
	for _, f := range res.File {
		if f.Name == "sheet.xml" {
			sheetFile = f
		}
	}
	off, err := sheetFile.DataOffset()
	if err != nil {
		t.Fatal(err)
	}
	bad := bytes.Clone(output.Bytes())
	bad[off+5] ^= 1
	err = receipt.VerifyWith(t.Context(), open(bad), func(part *zip.File, stream io.Reader) error {
		if _, rerr := io.ReadAll(stream); rerr != nil {
			return fmt.Errorf("wrapped: %v", rerr)
		}
		return nil
	})
	if err == nil {
		t.Fatal("corrupt changed part passed VerifyWith")
	}
	if !errors.Is(err, zip.ErrChecksum) && !errors.Is(err, flate.CorruptInputError(0)) {
		// Stored block payload bitflip must yield zip.ErrChecksum directly via vr.readErr.
		t.Fatalf("expected zip.ErrChecksum, got %v", err)
	}
}

func TestCRC32CombineParity(t *testing.T) {
	rng := rand.New(rand.NewPCG(42, 99))
	full := make([]byte, 3<<20+137)
	for i := range full {
		full[i] = byte(rng.Uint32())
	}
	wantFull := crc32.ChecksumIEEE(full)

	// Single split tests: empty, 1-byte, odd, power-of-2, near-end, random.
	splits := []int{0, 1, 2, 3, 7, 16, 255, 256, 4096, 65535, 65536, 1 << 20, 2<<20 + 13, len(full) - 1, len(full)}
	for range 25 {
		splits = append(splits, rng.IntN(len(full)+1))
	}
	for _, s := range splits {
		c1 := crc32.ChecksumIEEE(full[:s])
		c2 := crc32.ChecksumIEEE(full[s:])
		got := crc32Combine(c1, c2, int64(len(full)-s))
		if got != wantFull {
			t.Fatalf("split=%d: crc32Combine=0x%08x want 0x%08x", s, got, wantFull)
		}
	}

	// Multi-chunk sequential combine across varying chunk sizes.
	var combined uint32
	for off := 0; off < len(full); {
		step := min(1+rng.IntN(256<<10), len(full)-off)
		c := crc32.ChecksumIEEE(full[off : off+step])
		combined = crc32Combine(combined, c, int64(step))
		off += step
	}
	if combined != wantFull {
		t.Fatalf("multi-chunk crc32Combine=0x%08x want 0x%08x", combined, wantFull)
	}
}

func TestParallelDeflateWriterEdgeCasesAndDecompression(t *testing.T) {
	const chunkSz = 64 << 10
	cases := []struct {
		name string
		size int
	}{
		{"empty", 0},
		{"tiny", 17},
		{"exact_one_chunk", chunkSz},
		{"exact_two_chunks", 2 * chunkSz},
		{"multi_chunk_unaligned", 5*chunkSz + 12345},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := make([]byte, tc.size)
			for i := range src {
				src[i] = byte((i*31 + i/257) & 0xff)
			}
			h := sha256.New()
			pw := newParallelDeflateWriter(h, chunkSz, 4, 0)
			defer pw.Cleanup()
			// Feed in irregular write sizes to stress buffering.
			for off := 0; off < len(src); {
				step := min(7777, len(src)-off)
				n, err := pw.Write(src[off : off+step])
				if err != nil || n != step {
					t.Fatalf("Write(%d): n=%d err=%v", step, n, err)
				}
				off += n
			}
			if err := pw.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			// Idempotent Close check.
			if err := pw.Close(); err != nil {
				t.Fatalf("second Close: %v", err)
			}
			if pw.rawSize != int64(len(src)) {
				t.Fatalf("rawSize=%d want %d", pw.rawSize, len(src))
			}
			if wantCRC := crc32.ChecksumIEEE(src); pw.crc != wantCRC {
				t.Fatalf("crc=0x%08x want 0x%08x", pw.crc, wantCRC)
			}
			if gotHash, wantHash := [32]byte(h.Sum(nil)), sha256.Sum256(src); gotHash != wantHash {
				t.Fatalf("sha256 mismatch")
			}
			var rawDeflate bytes.Buffer
			if err := pw.WriteTo(&rawDeflate, nil); err != nil {
				t.Fatalf("WriteTo: %v", err)
			}
			if int64(rawDeflate.Len()) != pw.compressedSize {
				t.Fatalf("compressedSize=%d actual=%d", pw.compressedSize, rawDeflate.Len())
			}
			fr := flate.NewReader(bytes.NewReader(rawDeflate.Bytes()))
			decoded, err := io.ReadAll(fr)
			_ = fr.Close()
			if err != nil {
				t.Fatalf("flate.NewReader: %v", err)
			}
			if !bytes.Equal(decoded, src) {
				t.Fatalf("decoded mismatch: len=%d want %d", len(decoded), len(src))
			}
		})
	}

	t.Run("spill_to_temp_file_and_cleanup", func(t *testing.T) {
		rng := rand.New(rand.NewPCG(7, 13))
		src := make([]byte, 3*chunkSz+555)
		for i := range src {
			src[i] = byte(rng.Uint32())
		}
		h := sha256.New()
		pw := newParallelDeflateWriter(h, chunkSz, 2, 0)
		pw.spillMax = 32 << 10 // force spill on incompressible payload
		if _, err := pw.Write(src); err != nil {
			pw.Cleanup()
			t.Fatal(err)
		}
		if err := pw.Close(); err != nil {
			pw.Cleanup()
			t.Fatal(err)
		}
		spillPath := pw.spillPath
		if pw.spill == nil || spillPath == "" {
			pw.Cleanup()
			t.Fatal("expected temp file spill")
		}
		var rawDeflate bytes.Buffer
		if err := pw.WriteTo(&rawDeflate, make([]byte, 32<<10)); err != nil {
			pw.Cleanup()
			t.Fatal(err)
		}
		pw.Cleanup()
		if _, err := os.Stat(spillPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected spill temp file to be removed, stat err=%v", err)
		}
		fr := flate.NewReader(bytes.NewReader(rawDeflate.Bytes()))
		decoded, err := io.ReadAll(fr)
		_ = fr.Close()
		if err != nil || !bytes.Equal(decoded, src) {
			t.Fatalf("spill decoded mismatch: err=%v len=%d", err, len(decoded))
		}
	})
}

func TestParallelDeflateRewriteAndAsyncVerifyWith(t *testing.T) {
	// Build a ZIP with a >2.5 MiB compressible XML sheet (triggers parallelDeflateWriter
	// and asyncVerifyReader) plus an unchanged >1 MiB part (triggers parallelUnchanged)
	// plus a 1.2 MiB Store part (triggers asyncChunkWriter).
	var sheet1 bytes.Buffer
	sheet1.Grow(3 << 20)
	for r := 1; r <= 28000; r++ {
		fmt.Fprintf(&sheet1, `<row r="%d"><c r="A%d"><v>%d</v></c><c r="B%d" t="inlineStr"><is><t>Hello-%06d</t></is></c></row>`, r, r, r, r, r)
	}
	origSheet1 := sheet1.Bytes()
	unchangedData := bytes.Repeat([]byte("<row><c><v>123456</v></c></row>"), 40000)
	storeData := bytes.Repeat([]byte("stored-payload-block-"), 60000) // ~1.26 MiB

	var input bytes.Buffer
	zw := zip.NewWriter(&input)
	w1, err := zw.Create("xl/worksheets/sheet1.xml")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w1.Write(origSheet1); err != nil {
		t.Fatal(err)
	}
	w2, err := zw.Create("xl/worksheets/sheet2.xml")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w2.Write(unchangedData); err != nil {
		t.Fatal(err)
	}
	ws, err := zw.CreateHeader(&zip.FileHeader{Name: "xl/stored.bin", Method: zip.Store})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ws.Write(storeData); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	srcZip, err := zip.NewReader(bytes.NewReader(input.Bytes()), int64(input.Len()))
	if err != nil {
		t.Fatal(err)
	}
	editedSheet1 := bytes.Replace(origSheet1, []byte("Hello-000001"), []byte("EDITED-00001"), 1)
	editedStore := bytes.Replace(storeData, []byte("stored-payload"), []byte("edited-payload"), 1)

	var output bytes.Buffer
	receipt, err := Rewrite(t.Context(), &output, srcZip, func(part *zip.File) (Change, error) {
		switch part.Name {
		case "xl/worksheets/sheet1.xml":
			return Change{Write: func(_ io.Reader, out io.Writer) error {
				_, err := out.Write(editedSheet1)
				return err
			}}, nil
		case "xl/stored.bin":
			return Change{Write: func(_ io.Reader, out io.Writer) error {
				_, err := out.Write(editedStore)
				return err
			}}, nil
		default:
			return Change{}, nil
		}
	})
	if err != nil {
		t.Fatal(err)
	}

	outZip, err := zip.NewReader(bytes.NewReader(output.Bytes()), int64(output.Len()))
	if err != nil {
		t.Fatal(err)
	}
	// Verify parallel-deflated entry has exact non-data-descriptor header and valid content.
	var foundSheet1 *zip.File
	for _, f := range outZip.File {
		if f.Name == "xl/worksheets/sheet1.xml" {
			foundSheet1 = f
		}
	}
	if foundSheet1 == nil {
		t.Fatal("missing sheet1.xml in output")
	}
	if foundSheet1.Flags&0x08 != 0 {
		t.Fatalf("expected non-data-descriptor header for parallel deflate, flags=0x%x", foundSheet1.Flags)
	}
	if foundSheet1.UncompressedSize64 != uint64(len(editedSheet1)) || foundSheet1.CRC32 != crc32.ChecksumIEEE(editedSheet1) {
		t.Fatalf("header mismatch: size=%d crc=0x%08x", foundSheet1.UncompressedSize64, foundSheet1.CRC32)
	}

	// VerifyWith full inspect read (exercises asyncVerifyReader).
	inspected := map[string][]byte{}
	err = receipt.VerifyWith(t.Context(), outZip, func(part *zip.File, stream io.Reader) error {
		b, err := io.ReadAll(stream)
		if err != nil {
			return err
		}
		inspected[part.Name] = b
		return nil
	})
	if err != nil {
		t.Fatalf("VerifyWith full: %v", err)
	}
	if !bytes.Equal(inspected["xl/worksheets/sheet1.xml"], editedSheet1) {
		t.Fatal("inspected sheet1 mismatch")
	}
	if !bytes.Equal(inspected["xl/stored.bin"], editedStore) {
		t.Fatal("inspected stored.bin mismatch")
	}

	// VerifyWith partial read drains tail cleanly.
	err = receipt.VerifyWith(t.Context(), outZip, func(part *zip.File, stream io.Reader) error {
		var head [64]byte
		_, err := io.ReadFull(stream, head[:])
		return err
	})
	if err != nil {
		t.Fatalf("VerifyWith partial drain: %v", err)
	}

	// VerifyWith inspect error propagation on large async changed part.
	sentinel := errors.New("xml reject")
	err = receipt.VerifyWith(t.Context(), outZip, func(part *zip.File, stream io.Reader) error {
		if part.Name == "xl/worksheets/sheet1.xml" {
			var head [128]byte
			_, _ = io.ReadFull(stream, head[:])
			return sentinel
		}
		return nil
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("expected sentinel, got %v", err)
	}

	// VerifyWith detects corruption in parallel-deflated stream.
	off, err := foundSheet1.DataOffset()
	if err != nil {
		t.Fatal(err)
	}
	corrupt := bytes.Clone(output.Bytes())
	corrupt[off+100] ^= 0x55
	corruptZip, err := zip.NewReader(bytes.NewReader(corrupt), int64(len(corrupt)))
	if err != nil {
		t.Fatal(err)
	}
	err = receipt.VerifyWith(t.Context(), corruptZip, func(_ *zip.File, stream io.Reader) error {
		_, rerr := io.ReadAll(stream)
		return rerr
	})
	if err == nil {
		t.Fatal("corrupt parallel-deflated entry passed VerifyWith")
	}

	// Context cancellation during Rewrite and VerifyWith.
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Rewrite(canceled, io.Discard, srcZip, func(*zip.File) (Change, error) { return Change{}, nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on Rewrite, got %v", err)
	}
	if err := receipt.VerifyWith(canceled, outZip, func(_ *zip.File, s io.Reader) error { _, err := io.ReadAll(s); return err }); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on VerifyWith, got %v", err)
	}

	// Panic inside change.Write (both asyncChunkWriter and parallelDeflateWriter)
	// and inside VerifyWith inspect must not leak goroutines.
	beforeG := runtime.NumGoroutine()
	for _, panicPart := range []string{"xl/worksheets/sheet1.xml", "xl/stored.bin"} {
		func() {
			defer func() {
				if r := recover(); r == nil {
					t.Fatalf("expected panic for %s", panicPart)
				}
			}()
			_, _ = Rewrite(t.Context(), io.Discard, srcZip, func(part *zip.File) (Change, error) {
				if part.Name == panicPart {
					return Change{Write: func(_ io.Reader, out io.Writer) error {
						_, _ = out.Write(make([]byte, 300<<10))
						panic("simulated write panic")
					}}, nil
				}
				return Change{}, nil
			})
		}()
	}
	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Fatal("expected panic in inspect")
			}
		}()
		_ = receipt.VerifyWith(t.Context(), outZip, func(part *zip.File, s io.Reader) error {
			if part.Name == "xl/worksheets/sheet1.xml" {
				var head [64]byte
				_, _ = io.ReadFull(s, head[:])
				panic("simulated inspect panic")
			}
			return nil
		})
	}()
	// Allow runtime scheduler a brief moment to reap exited goroutines.
	deadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > beforeG+2 && time.Now().Before(deadline) {
		runtime.Gosched()
		time.Sleep(10 * time.Millisecond)
	}
	if afterG := runtime.NumGoroutine(); afterG > beforeG+2 {
		t.Fatalf("goroutine leak after panic: before=%d after=%d", beforeG, afterG)
	}
}

func BenchmarkFlateLevelsXML(b *testing.B) {
	var raw bytes.Buffer
	raw.Grow(18 << 20)
	for r := 1; r <= 100000; r++ {
		fmt.Fprintf(&raw, `<row r="%d" spans="1:5"><c r="A%d" s="1"><v>%d</v></c><c r="B%d" t="s"><v>%d</v></c><c r="C%d" s="1"><v>%d.25</v></c><c r="D%d" t="b"><v>%d</v></c><c r="E%d"><v>%d.12</v></c></row>`,
			r, r, r, r, r%100, r, r*13, r, r&1, r, (r*17)%50000)
	}
	data := raw.Bytes()
	for _, lvl := range []struct {
		name  string
		level int
	}{
		{"BestSpeed_1", flate.BestSpeed},
		{"Level_2", 2},
		{"Default_-1", flate.DefaultCompression},
	} {
		b.Run(lvl.name, func(b *testing.B) {
			var out bytes.Buffer
			out.Grow(4 << 20)
			for range b.N {
				out.Reset()
				t0 := time.Now()
				fw, _ := flate.NewWriter(&out, lvl.level)
				_, _ = fw.Write(data)
				_ = fw.Close()
				b.Logf("%s: in=%.2fMB out=%.2fMB elapsed=%v", lvl.name, float64(len(data))/(1<<20), float64(out.Len())/(1<<20), time.Since(t0).Round(time.Millisecond))
			}
		})
	}
}

func TestRewriteWithOptionsCustomDeflateAndPoolReuse(t *testing.T) {
	var sheet bytes.Buffer
	sheet.Grow(3 << 20)
	for r := 1; r <= 28000; r++ {
		fmt.Fprintf(&sheet, `<row r="%d"><c r="A%d"><v>%d</v></c></row>`, r, r, r)
	}
	orig := sheet.Bytes()
	var input bytes.Buffer
	zw := zip.NewWriter(&input)
	w, err := zw.Create("xl/worksheets/sheet1.xml")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(orig); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	srcZip, err := zip.NewReader(bytes.NewReader(input.Bytes()), int64(input.Len()))
	if err != nil {
		t.Fatal(err)
	}
	var calls int
	opts := RewriteOptions{
		NewDeflate: func(dst io.Writer) (DeflateWriter, error) {
			calls++
			return flate.NewWriter(dst, flate.BestSpeed)
		},
	}
	edited := bytes.Replace(orig, []byte("<v>1</v>"), []byte("<v>999</v>"), 1)
	for iter := range 2 {
		var out bytes.Buffer
		receipt, err := RewriteWithAdditionsOptions(t.Context(), &out, srcZip, map[string][]byte{"xl/extra.xml": []byte("<extra/>")}, opts, func(part *zip.File) (Change, error) {
			if part.Name == "xl/worksheets/sheet1.xml" {
				return Change{Write: func(_ io.Reader, dst io.Writer) error {
					_, err := dst.Write(edited)
					return err
				}}, nil
			}
			return Change{}, nil
		})
		if err != nil {
			t.Fatalf("iter %d: RewriteWithAdditionsOptions: %v", iter, err)
		}
		outZip, err := zip.NewReader(bytes.NewReader(out.Bytes()), int64(out.Len()))
		if err != nil {
			t.Fatalf("iter %d: zip.NewReader: %v", iter, err)
		}
		var got []byte
		if err := receipt.VerifyWith(t.Context(), outZip, func(part *zip.File, r io.Reader) error {
			if part.Name == "xl/worksheets/sheet1.xml" {
				var rerr error
				got, rerr = io.ReadAll(r)
				return rerr
			}
			return nil
		}); err != nil {
			t.Fatalf("iter %d: VerifyWith: %v", iter, err)
		}
		if !bytes.Equal(got, edited) {
			t.Fatalf("iter %d: content mismatch", iter)
		}
	}
	if calls == 0 {
		t.Fatal("custom NewDeflate factory was never invoked")
	}
}
