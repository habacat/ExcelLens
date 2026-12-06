package opc

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"testing"
)

func TestAuditR3StripZIP64ExtraDoesNotMutateOrDuplicateExtra(t *testing.T) {
	// Build a ZIP64 extra block (0x0001) + custom extra block (0xCAFE) with spare slice capacity.
	extraBacking := make([]byte, 0, 64)
	extraBacking = binary.LittleEndian.AppendUint16(extraBacking, 0x0001)
	extraBacking = binary.LittleEndian.AppendUint16(extraBacking, 8)
	extraBacking = binary.LittleEndian.AppendUint64(extraBacking, 123)
	extraBacking = binary.LittleEndian.AppendUint16(extraBacking, 0xCAFE)
	extraBacking = binary.LittleEndian.AppendUint16(extraBacking, 2)
	extraBacking = append(extraBacking, 0xAA, 0xBB)
	origCopy := append([]byte(nil), extraBacking...)

	var srcBuf bytes.Buffer
	zw := zip.NewWriter(&srcBuf)
	hdr := &zip.FileHeader{Name: "xl/workbook.xml", Method: zip.Deflate, Extra: extraBacking}
	w, err := zw.CreateHeader(hdr)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write([]byte("<workbook/>"))
	hdr2 := &zip.FileHeader{Name: "xl/styles.xml", Method: zip.Deflate, Extra: append([]byte(nil), extraBacking...)}
	w2, err := zw.CreateHeader(hdr2)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w2.Write([]byte("<styleSheet/>"))
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	zr, err := zip.NewReader(bytes.NewReader(srcBuf.Bytes()), int64(srcBuf.Len()))
	if err != nil {
		t.Fatal(err)
	}
	snapshot0 := append([]byte(nil), zr.File[0].Extra...)

	var dstBuf bytes.Buffer
	_, err = RewriteWithAdditionsOptions(context.Background(), &dstBuf, zr, nil, RewriteOptions{}, func(f *zip.File) (Change, error) {
		if f.Name == "xl/workbook.xml" {
			return Change{Write: func(_ io.Reader, out io.Writer) error {
				_, e := out.Write([]byte("<workbook updated=\"1\"/>"))
				return e
			}}, nil
		}
		return Change{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(zr.File[0].Extra, snapshot0) {
		t.Fatalf("source FileHeader.Extra was mutated in place")
	}
	_ = origCopy

	outZr, err := zip.NewReader(bytes.NewReader(dstBuf.Bytes()), int64(dstBuf.Len()))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range outZr.File {
		// 0xCAFE custom tag preserved, stale 0x0001 tag stripped on small non-ZIP64 entry.
		if !bytes.HasPrefix(f.Extra, []byte{0xFE, 0xCA, 2, 0, 0xAA, 0xBB}) {
			t.Fatalf("%s lost custom extra block: %x", f.Name, f.Extra)
		}
		for i := 0; i+4 <= len(f.Extra); {
			tag := binary.LittleEndian.Uint16(f.Extra[i : i+2])
			sz := int(binary.LittleEndian.Uint16(f.Extra[i+2 : i+4]))
			if tag == 0x0001 {
				t.Fatalf("%s retained stale 0x0001 ZIP64 block: %x", f.Name, f.Extra)
			}
			i += 4 + sz
		}
	}
}
