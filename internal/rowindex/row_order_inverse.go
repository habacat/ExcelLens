package rowindex

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"hash"
	"hash/crc32"
	"io"
	"os"
	"slices"
)

const pairRunMagic = "ELPAIR01"
const pairRunHeader = 16
const pairMergeFanIn = 16

// Build the reverse lookup with bounded sorted runs. A sorted result must not
// reintroduce an O(rows) heap map just to navigate back to a source address.
func (b *RowOrderBuilder) appendInverse(ctx context.Context) error {
	var allFiles []*QueryFile
	defer func() {
		for _, file := range allFiles {
			_ = file.Discard()
		}
	}()
	observed := crc32.NewIEEE()
	input := bufio.NewReaderSize(io.TeeReader(io.NewSectionReader(b.file.file, orderHeaderBytes, int64(b.count)*4), observed), 64<<10)
	var runs []*QueryFile
	chunk := make([]uint64, min(b.resident, b.count))
	var rawBuf [4096]byte
	for offset := 0; offset < b.count; {
		if err := ctx.Err(); err != nil {
			return err
		}
		cur := chunk[:min(b.resident, b.count-offset)]
		for i := 0; i < len(cur); {
			take := min(len(cur)-i, len(rawBuf)/4)
			buf := rawBuf[:take*4]
			if _, err := io.ReadFull(input, buf); err != nil {
				return err
			}
			for j := 0; j < take; j++ {
				source := binary.LittleEndian.Uint32(buf[j*4:])
				if uint64(source) >= uint64(b.sourceRows) {
					return errors.New("行序源位置校验失败")
				}
				cur[i+j] = uint64(source)<<32 | uint64(uint32(offset+i+j))
			}
			i += take
		}
		slices.Sort(cur)
		run, err := b.writePairRun(ctx, len(cur), func(emit func(uint64) error) error {
			for _, pair := range cur {
				if err := emit(pair); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		runs, allFiles = append(runs, run), append(allFiles, run)
		offset += len(cur)
	}
	if observed.Sum32() != b.crc.Sum32() {
		return errors.New("行序原始内容校验失败")
	}
	for len(runs) > pairMergeFanIn {
		next := make([]*QueryFile, 0, (len(runs)+pairMergeFanIn-1)/pairMergeFanIn)
		for start := 0; start < len(runs); start += pairMergeFanIn {
			group := runs[start:min(start+pairMergeFanIn, len(runs))]
			count := 0
			for _, run := range group {
				count += int((run.size - pairRunHeader) / 8)
			}
			merged, err := b.writePairRun(ctx, count, func(emit func(uint64) error) error {
				return mergePairRuns(ctx, group, emit)
			})
			if err != nil {
				return err
			}
			allFiles, next = append(allFiles, merged), append(next, merged)
			for _, run := range group {
				if err := run.Discard(); err != nil {
					return err
				}
			}
		}
		runs = next
	}
	previous := -1
	count := 0
	var outBuf [4096]byte
	outLen := 0
	err := mergePairRuns(ctx, runs, func(pair uint64) error {
		source := int(pair >> 32)
		if source <= previous || int(uint32(pair)) >= b.count {
			return errors.New("行序包含重复或无效源位置")
		}
		previous = source
		binary.LittleEndian.PutUint64(outBuf[outLen:], pair)
		outLen += 8
		if outLen == len(outBuf) {
			if _, err := b.out.Write(outBuf[:]); err != nil {
				return err
			}
			outLen = 0
		}
		count++
		return nil
	})
	if err == nil && outLen > 0 {
		_, err = b.out.Write(outBuf[:outLen])
	}
	if err == nil && count != b.count {
		err = errors.New("行序反向索引数量不符")
	}
	return err
}

func (b *RowOrderBuilder) writePairRun(ctx context.Context, count int, write func(func(uint64) error) error) (_ *QueryFile, err error) {
	f, err := newQueryFile(b.dir, b.quota)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = f.Discard()
		}
	}()
	if _, err = f.Write(make([]byte, pairRunHeader)); err != nil {
		return nil, err
	}
	checksum := crc32.NewIEEE()
	out := bufio.NewWriterSize(io.MultiWriter(f, checksum), 64<<10)
	written := 0
	var outBuf [4096]byte
	outLen := 0
	err = write(func(pair uint64) error {
		if written&4095 == 0 && ctx.Err() != nil {
			return ctx.Err()
		}
		binary.LittleEndian.PutUint64(outBuf[outLen:], pair)
		outLen += 8
		if outLen == len(outBuf) {
			if _, err := out.Write(outBuf[:]); err != nil {
				return err
			}
			outLen = 0
		}
		written++
		return nil
	})
	if err != nil {
		return nil, err
	}
	if outLen > 0 {
		if _, err = out.Write(outBuf[:outLen]); err != nil {
			return nil, err
		}
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	if written != count {
		return nil, errors.New("行序排序段数量不符")
	}
	if err = out.Flush(); err != nil {
		return nil, err
	}
	var header [pairRunHeader]byte
	copy(header[:], pairRunMagic)
	binary.LittleEndian.PutUint32(header[8:], uint32(count))
	binary.LittleEndian.PutUint32(header[12:], checksum.Sum32())
	if _, err = f.file.WriteAt(header[:], 0); err != nil {
		return nil, err
	}
	if err = f.Close(); err != nil {
		return nil, err
	}
	return f, nil
}

type pairReader struct {
	file      *os.File
	input     *bufio.Reader
	checksum  hash.Hash32
	expected  uint32
	remaining int
	previous  uint64
	started   bool
	buf       [4096]byte
	bufPos    int
	bufEnd    int
}

func openPairRun(run *QueryFile) (*pairReader, error) {
	f, err := os.Open(run.path)
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*pairReader, error) { _ = f.Close(); return nil, err }
	info, err := f.Stat()
	if err != nil {
		return fail(err)
	}
	var header [pairRunHeader]byte
	if _, err := io.ReadFull(f, header[:]); err != nil {
		return fail(err)
	}
	count := binary.LittleEndian.Uint32(header[8:])
	if string(header[:8]) != pairRunMagic || info.Size() != int64(pairRunHeader)+int64(count)*8 || info.Size() != run.size {
		return fail(errors.New("行序排序段头部或长度无效"))
	}
	checksum := crc32.NewIEEE()
	section := io.NewSectionReader(f, pairRunHeader, int64(count)*8)
	return &pairReader{file: f, input: bufio.NewReaderSize(io.TeeReader(section, checksum), 64<<10), checksum: checksum, expected: binary.LittleEndian.Uint32(header[12:]), remaining: int(count)}, nil
}

func (r *pairReader) next() (uint64, bool, error) {
	if r.remaining == 0 {
		if r.checksum.Sum32() != r.expected {
			return 0, false, errors.New("行序排序段内容校验失败")
		}
		return 0, false, nil
	}
	if r.bufPos >= r.bufEnd {
		take := min(r.remaining, len(r.buf)/8)
		n := take * 8
		if _, err := io.ReadFull(r.input, r.buf[:n]); err != nil {
			return 0, false, err
		}
		r.bufPos = 0
		r.bufEnd = n
	}
	value := binary.LittleEndian.Uint64(r.buf[r.bufPos:])
	r.bufPos += 8
	if r.started && value < r.previous {
		return 0, false, errors.New("行序排序段次序无效")
	}
	r.remaining--
	r.previous, r.started = value, true
	return value, true, nil
}

type pairCursor struct {
	value uint64
	run   int
}

func siftDownPairHeap(h []pairCursor, i int) {
	n := len(h)
	for {
		left := 2*i + 1
		if left >= n {
			return
		}
		smallest := left
		if right := left + 1; right < n && h[right].value < h[left].value {
			smallest = right
		}
		if h[smallest].value >= h[i].value {
			return
		}
		h[i], h[smallest] = h[smallest], h[i]
		i = smallest
	}
}

func mergePairRuns(ctx context.Context, runs []*QueryFile, emit func(uint64) error) error {
	if len(runs) > pairMergeFanIn {
		return errors.New("行序排序段打开数量超限")
	}
	readers := make([]*pairReader, 0, len(runs))
	defer func() {
		for _, r := range readers {
			_ = r.file.Close()
		}
	}()
	heads := make([]pairCursor, 0, len(runs))
	for i, run := range runs {
		r, err := openPairRun(run)
		if err != nil {
			return err
		}
		readers = append(readers, r)
		value, ok, err := r.next()
		if err != nil {
			return err
		}
		if ok {
			heads = append(heads, pairCursor{value: value, run: i})
		}
	}
	for i := len(heads)/2 - 1; i >= 0; i-- {
		siftDownPairHeap(heads, i)
	}
	processed := 0
	for len(heads) > 0 {
		if processed&4095 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		processed++
		first := heads[0]
		if err := emit(first.value); err != nil {
			return err
		}
		value, ok, err := readers[first.run].next()
		if err != nil {
			return err
		}
		if ok {
			heads[0].value = value
			siftDownPairHeap(heads, 0)
		} else {
			last := len(heads) - 1
			if last == 0 {
				heads = heads[:0]
			} else {
				heads[0] = heads[last]
				heads = heads[:last]
				siftDownPairHeap(heads, 0)
			}
		}
	}
	return ctx.Err()
}
