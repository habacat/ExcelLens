package archives

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"

	"github.com/bodgit/sevenzip"
	"github.com/ulikunitz/xz/lzma"
)

const maxArchiveDictBytes = 512 << 20

// Bound 7z decompressors before allocation. Small header streams also do not
// need the entire dictionary advertised by the producing application.
func init() {
	sevenzip.RegisterDecompressor([]byte{0x21}, boundedLZMA2)
	sevenzip.RegisterDecompressor([]byte{0x03, 0x01, 0x01}, boundedLZMA1)
	sevenzip.RegisterDecompressor([]byte{0x03, 0x04, 0x01}, rejectUnboundedPPMd)
}

func boundedLZMA2(properties []byte, size uint64, readers []io.ReadCloser) (io.ReadCloser, error) {
	if len(properties) != 1 || properties[0] > 40 || len(readers) != 1 {
		return nil, errors.New("无效的 7z LZMA2 参数")
	}
	if size > uint64(MaxContainerBytes) {
		return nil, errors.New("7z 固实数据流超过 64GB 上限")
	}
	dict := (uint64(2) | (uint64(properties[0]) & 1)) << (properties[0]/2 + 11)
	if size > 0 && size < dict {
		dict = size
	}
	if dict < 4096 {
		dict = 4096
	}
	if dict > maxArchiveDictBytes {
		return nil, errors.New("7z 解码字典超过 512MB，请使用较小字典重新压缩")
	}
	r, err := (lzma.Reader2Config{DictCap: int(dict)}).NewReader2(readers[0])
	if err != nil {
		return nil, err
	}
	return &decoderCloser{Reader: r, Closer: readers[0]}, nil
}

func boundedLZMA1(properties []byte, size uint64, readers []io.ReadCloser) (io.ReadCloser, error) {
	if len(properties) != 5 || len(readers) != 1 {
		return nil, errors.New("无效的 7z LZMA 参数")
	}
	if size > uint64(MaxContainerBytes) {
		return nil, errors.New("7z 固实数据流超过 64GB 上限")
	}
	dict := binary.LittleEndian.Uint32(properties[1:5])
	if uint64(dict) > maxArchiveDictBytes {
		return nil, errors.New("7z 解码字典超过 512MB，请使用较小字典重新压缩")
	}
	if dict < 4096 {
		dict = 4096
	}
	var header [13]byte
	copy(header[:5], properties)
	binary.LittleEndian.PutUint64(header[5:], size)
	r, err := (lzma.ReaderConfig{DictCap: int(dict)}).NewReader(io.MultiReader(bytes.NewReader(header[:]), readers[0]))
	if err != nil {
		return nil, err
	}
	return &decoderCloser{Reader: r, Closer: readers[0]}, nil
}

func rejectUnboundedPPMd(_ []byte, _ uint64, _ []io.ReadCloser) (io.ReadCloser, error) {
	return nil, errors.New("暂不支持 7z PPMd 压缩算法，请使用 LZMA2 或 LZMA 重新压缩")
}

type decoderCloser struct {
	io.Reader
	io.Closer
}

var decodeSlots = make(chan struct{}, 2)
