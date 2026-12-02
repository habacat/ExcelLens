package archives

import (
	"bytes"
	"encoding/binary"
	"io"
	"testing"

	"errors"
	"github.com/ulikunitz/xz"
	"github.com/ulikunitz/xz/lzma"
)

func TestArchiveDecompressionBounds(t *testing.T) {
	// 3. 7z LZMA1 rejects dictionaries > 512 MiB and solid streams > 64 GiB.
	var props [5]byte
	props[0] = 0x5d
	binary.LittleEndian.PutUint32(props[1:5], 1<<30) // 1 GiB
	if _, err := boundedLZMA1(props[:], 1024, []io.ReadCloser{io.NopCloser(bytes.NewReader(nil))}); err == nil {
		t.Fatal("oversized 7z LZMA1 dictionary accepted")
	}
	binary.LittleEndian.PutUint32(props[1:5], 64<<10)
	if _, err := boundedLZMA1(props[:], uint64(MaxContainerBytes)+1, []io.ReadCloser{io.NopCloser(bytes.NewReader(nil))}); err == nil {
		t.Fatal("oversized 7z LZMA1 solid stream accepted")
	}

	// 4. 7z PPMd fails cleanly instead of allowing unbounded upstream allocation.
	if _, err := rejectUnboundedPPMd(nil, 0, nil); err == nil {
		t.Fatal("PPMd decompressor should fail with explicit unsupported error")
	}
}

func TestXZDictionaryLimitAppliesToEveryStream(t *testing.T) {
	// Exercise the upstream reader with two small, valid concatenated streams.
	var encoded bytes.Buffer
	for _, capacity := range []int{1 << 16, 1 << 17} {
		w, err := (xz.WriterConfig{DictCap: capacity}).NewWriter(&encoded)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, "row\n"); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
	}
	for _, limit := range []int{1 << 16, maxArchiveDictBytes} {
		r, err := (xz.ReaderConfig{DictCap: limit}).NewReader(bytes.NewReader(encoded.Bytes()))
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(r)
		if limit == maxArchiveDictBytes {
			if err != nil || string(data) != "row\nrow\n" {
				t.Fatal(string(data), err)
			}
		} else {
			var limitErr *lzma.ErrDictSize
			if !errors.As(err, &limitErr) || string(data) != "row\n" {
				t.Fatal(string(data), err)
			}
		}
	}
}
