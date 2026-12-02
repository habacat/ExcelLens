package zipread

import (
	"archive/zip"
	"bytes"
	"errors"
	"io"
	"testing"
)

func TestArchiveSizeCRCAndInflaterReuse(t *testing.T) {
	raw := bytes.Repeat([]byte("明细 | 0000123\n"), 10000)
	var buf bytes.Buffer
	writer := zip.NewWriter(&buf)
	entry, err := writer.Create("worksheet.xml")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := entry.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	for _, corrupt := range []bool{false, true, false} {
		z, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
		if err != nil {
			t.Fatal(err)
		}
		UseDeflate(z)
		f := z.File[0]
		if corrupt {
			f.CRC32 ^= 1
		}
		r, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(r)
		_ = r.Close()
		if corrupt && !errors.Is(err, zip.ErrChecksum) || !corrupt && (err != nil || !bytes.Equal(got, raw)) {
			t.Fatalf("corrupt=%v length=%d err=%v", corrupt, len(got), err)
		}
	}
}
