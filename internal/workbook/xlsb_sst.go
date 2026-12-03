package workbook

import (
	"archive/zip"
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"excellens/internal/formats"
	"excellens/internal/rowindex"
	"excellens/internal/styles"
)

const (
	xlsbSSTMagic         = "ELNSST01"
	xlsbSSTHeaderBytes   = 24
	xlsbSSTInMemoryLimit = 64 << 20
)

type xlsbString struct {
	text string
	rich []byte
}

type xlsbSSTSlot struct {
	xlsbString
	id    uint32
	valid bool
}

type xlsbSST struct {
	// Contiguous in-memory text arena + offset table for SSTs <= 64 MiB.
	// Lookups perform an O(1) slice index with zero syscalls and zero allocations.
	arena     string
	offs      []uint64
	lastValid bool
	lastID    uint32
	lastVal   xlsbString

	// Mmap backing for SSTs > 64 MiB, deterministically unmapped on close().
	mmap []byte

	file       *os.File
	offsets    int64
	count      uint64
	recent     *[4096]xlsbSSTSlot
	previous   uint32
	indexPage  xlsbSSTPage
	stringPage xlsbSSTPage
}

func leUint32Str(s string, off int) uint32 {
	return uint32(s[off]) | uint32(s[off+1])<<8 | uint32(s[off+2])<<16 | uint32(s[off+3])<<24
}

// Index and text pages have separate bounds, so reading the last text entry
// never consumes index bytes. Random misses leave the read-ahead pages intact.
type xlsbSSTPage struct {
	start int64
	data  []byte
}

func (p *xlsbSSTPage) lookup(file *os.File, pos, end int64, size, readAhead int) ([]byte, error) {
	if offset := pos - p.start; offset >= 0 && offset <= int64(len(p.data)-size) {
		at := int(offset)
		return p.data[at : at+size], nil
	}
	if size > readAhead {
		return nil, nil
	}
	if cap(p.data) < readAhead {
		p.data = make([]byte, readAhead)
	}
	p.data = p.data[:min(int64(readAhead), end-pos)]
	if _, err := file.ReadAt(p.data, pos); err != nil {
		p.data = p.data[:0]
		return nil, err
	}
	p.start = pos
	return p.data[:size], nil
}

func (p *xlsbSSTPage) readHeader(file *os.File, pos, end int64, readAhead int) (uint64, error) {
	const size = 8
	data, err := p.lookup(file, pos, end, size, readAhead)
	if err != nil {
		return 0, err
	}
	if data == nil {
		var word [size]byte
		if _, err := file.ReadAt(word[:], pos); err != nil {
			return 0, err
		}
		return binary.LittleEndian.Uint64(word[:]), nil
	}
	return binary.LittleEndian.Uint64(data), nil
}

func xlsbPreviewStrings(part *zip.File, wrap func(io.Reader) io.Reader) (func(uint32) (xlsbString, error), func() error, error) {
	input, err := part.Open()
	if err != nil {
		return nil, nil, err
	}
	var source = io.LimitReader(input, 8<<20)
	if wrap != nil {
		source = wrap(source)
	}
	record := newXLSBRecords(source)
	var prefix []xlsbString
	used := 0
	get := func(id uint32) (xlsbString, error) {
		if id >= 16384 {
			return xlsbString{}, ErrPreviewUnavailable
		}
		for uint32(len(prefix)) <= id {
			kind, data, err := record.next()
			if err != nil || kind == brtEndSst {
				return xlsbString{}, ErrPreviewUnavailable
			}
			if kind == brtSSTItem {
				f := xlsbFields{data: data}
				value := f.richString()
				if f.err != nil {
					return xlsbString{}, f.err
				}
				used += len(value.text) + len(value.rich)
				if used > 4<<20 {
					return xlsbString{}, ErrPreviewUnavailable
				}
				prefix = append(prefix, value)
			}
		}
		return prefix[id], nil
	}
	return get, input.Close, nil
}

var xlsbSSTGates = func() [16]chan struct{} {
	var gates [16]chan struct{}
	for i := range gates {
		gates[i] = make(chan struct{}, 1)
	}
	return gates
}()

// RichStr keeps the original plain text and bounded presentation start/font
// pairs. A phonetic layer is identified separately from the base text.
func (f *xlsbFields) richString() xlsbString {
	flags := f.u8()
	result := xlsbString{text: f.wide(false, 32767)}
	var runs []byte
	if flags&1 != 0 {
		count := f.u32()
		if count > formats.MaxCellRichRuns {
			f.err = errors.New("XLSB 富文本片段超过容量")
		} else {
			runs = f.take(4 * int(count))
		}
	}
	if len(runs) > 0 || flags&2 != 0 {
		result.rich = append([]byte{flags & 2}, runs...)
	}
	return result
}

func openXLSBSSTFile(path string) (*xlsbSST, error) {
	return openXLSBSSTFileWithLimit(path, xlsbSSTInMemoryLimit)
}

func openXLSBSSTFileWithLimit(path string, inMemoryLimit int64) (*xlsbSST, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	bad := func(err error) (*xlsbSST, error) {
		f.Close()
		return nil, err
	}
	stat, err := f.Stat()
	if err != nil {
		return bad(err)
	}
	var head [xlsbSSTHeaderBytes]byte
	if _, err := io.ReadFull(f, head[:]); err != nil {
		return bad(err)
	}
	count, offsets := binary.LittleEndian.Uint64(head[8:]), binary.LittleEndian.Uint64(head[16:])
	if string(head[:8]) != xlsbSSTMagic || offsets < xlsbSSTHeaderBytes ||
		offsets > uint64(stat.Size()) || count > (uint64(stat.Size())-offsets)/8 || offsets+count*8 != uint64(stat.Size()) {
		return bad(errors.New("XLSB 共享字符串缓存结构损坏"))
	}
	if stat.Size() <= inMemoryLimit {
		payloadBytes := int64(offsets) - xlsbSSTHeaderBytes
		var sb strings.Builder
		if payloadBytes > 0 {
			sb.Grow(int(payloadBytes))
			if _, err := io.CopyN(&sb, f, payloadBytes); err != nil {
				return bad(err)
			}
		}
		offs := make([]uint64, count)
		if count > 0 {
			rawOffs := make([]byte, count*8)
			if _, err := io.ReadFull(f, rawOffs); err != nil {
				return bad(err)
			}
			for i := uint64(0); i < count; i++ {
				offs[i] = binary.LittleEndian.Uint64(rawOffs[i*8:])
			}
		}
		_ = f.Close()
		return &xlsbSST{
			arena:   sb.String(),
			offs:    offs,
			offsets: int64(offsets),
			count:   count,
		}, nil
	}
	if mapped, mapErr := rowindex.MapFile(f, stat.Size()); mapErr == nil {
		return &xlsbSST{
			file:     f,
			mmap:     mapped,
			offsets:  int64(offsets),
			count:    count,
			recent:   new([4096]xlsbSSTSlot),
			previous: ^uint32(0),
		}, nil
	}
	return &xlsbSST{file: f, offsets: int64(offsets), count: count, recent: new([4096]xlsbSSTSlot), previous: ^uint32(0)}, nil
}

func (s *xlsbSST) close() {
	if s == nil {
		return
	}
	if s.mmap != nil {
		_ = rowindex.UnmapFile(s.mmap)
		s.mmap = nil
	}
	if s.file != nil {
		_ = s.file.Close()
		s.file = nil
	}
}

func (s *xlsbSST) get(id uint32) (xlsbString, error) {
	if s == nil || uint64(id) >= s.count {
		return xlsbString{}, errors.New("XLSB 共享字符串索引越界")
	}
	if s.offs != nil {
		if s.lastValid && s.lastID == id {
			return s.lastVal, nil
		}
		pos := s.offs[id]
		if pos < xlsbSSTHeaderBytes || pos > uint64(s.offsets)-8 {
			return xlsbString{}, errors.New("XLSB 共享字符串缓存偏移无效")
		}
		rel := int(pos - xlsbSSTHeaderBytes)
		n := uint64(leUint32Str(s.arena, rel))
		r := uint64(leUint32Str(s.arena, rel+4))
		total := n + r
		if n > maxExternalCell || r > 4*formats.MaxCellRichRuns+1 || total > uint64(s.offsets)-pos-8 {
			return xlsbString{}, errors.New("XLSB 共享字符串缓存长度无效")
		}
		var value xlsbString
		if n != 0 {
			value.text = s.arena[rel+8 : rel+8+int(n)]
		}
		if r != 0 {
			value.rich = []byte(s.arena[rel+8+int(n) : rel+8+int(total)])
		}
		s.lastID = id
		s.lastVal = value
		s.lastValid = true
		return value, nil
	}
	slot := &s.recent[id%uint32(len(s.recent))]
	if slot.valid && slot.id == id {
		return slot.xlsbString, nil
	}
	if s.mmap != nil {
		index := binary.LittleEndian.Uint64(s.mmap[s.offsets+8*int64(id):])
		pos := int64(index)
		if pos < xlsbSSTHeaderBytes || pos > s.offsets-8 {
			return xlsbString{}, errors.New("XLSB 共享字符串缓存偏移无效")
		}
		n := uint64(binary.LittleEndian.Uint32(s.mmap[pos:]))
		r := uint64(binary.LittleEndian.Uint32(s.mmap[pos+4:]))
		total := n + r
		if n > maxExternalCell || r > 4*formats.MaxCellRichRuns+1 || total > uint64(s.offsets-pos-8) {
			return xlsbString{}, errors.New("XLSB 共享字符串缓存长度无效")
		}
		var value xlsbString
		if total != 0 {
			payload := s.mmap[pos+8 : pos+8+int64(total)]
			value.text = string(payload[:n])
			if r != 0 {
				value.rich = bytes.Clone(payload[n:])
			}
		}
		if total <= 2048 {
			*slot = xlsbSSTSlot{xlsbString: value, id: id, valid: true}
		}
		return value, nil
	}
	var indexAhead, textAhead int
	if id == s.previous+1 {
		indexAhead, textAhead = 16<<10, 64<<10
	}
	s.previous = id
	index, err := s.indexPage.readHeader(s.file, s.offsets+8*int64(id), s.offsets+8*int64(s.count), indexAhead)
	if err != nil {
		return xlsbString{}, err
	}
	pos := int64(index)
	if pos < xlsbSSTHeaderBytes || pos > s.offsets-8 {
		return xlsbString{}, errors.New("XLSB 共享字符串缓存偏移无效")
	}
	header, err := s.stringPage.readHeader(s.file, pos, s.offsets, textAhead)
	if err != nil {
		return xlsbString{}, err
	}
	n, r := uint64(uint32(header)), header>>32
	total := n + r
	if n > maxExternalCell || r > 4*formats.MaxCellRichRuns+1 || total > uint64(s.offsets-pos-8) {
		return xlsbString{}, errors.New("XLSB 共享字符串缓存长度无效")
	}
	var value xlsbString
	if total != 0 {
		payload, err := s.stringPage.lookup(s.file, pos+8, s.offsets, int(total), textAhead)
		if err != nil {
			return xlsbString{}, err
		}
		if payload == nil {
			payload = make([]byte, int(total))
			if _, err := s.file.ReadAt(payload, pos+8); err != nil {
				return xlsbString{}, err
			}
			if r != 0 {
				value.rich = payload[n:]
			}
		} else if r != 0 {
			value.rich = bytes.Clone(payload[n:])
		}
		value.text = string(payload[:n])
	}
	if total <= 2048 {
		*slot = xlsbSSTSlot{xlsbString: value, id: id, valid: true}
	}
	return value, nil
}

func (w *Workbook) xlsbStrings(part *zip.File, cancel <-chan struct{}) (*xlsbSST, error) {
	if part == nil {
		return nil, nil
	}
	path := filepath.Join(w.CacheDir, "strings.xlsb-sst")
	if s, err := openXLSBSSTFile(path); err == nil {
		return s, nil
	}
	gate := xlsbSSTGates[w.Fingerprint[0]%byte(len(xlsbSSTGates))]
	select {
	case gate <- struct{}{}:
		defer func() { <-gate }()
	case <-cancel:
		return nil, errors.New("XLSB 共享字符串读取已取消")
	}
	if s, err := openXLSBSSTFile(path); err == nil {
		return s, nil
	}
	return w.buildXLSBSST(part, path, cancel)
}

func (w *Workbook) buildXLSBSST(part *zip.File, target string, cancel <-chan struct{}) (*xlsbSST, error) {
	if cancel != nil {
		select {
		case <-cancel:
			return nil, errors.New("XLSB 共享字符串读取已取消")
		default:
		}
	}
	var (
		arena       strings.Builder
		offs        []uint64
		scratch     []byte
		spilled     bool
		temp        *os.File
		offsetsFile *os.File
		textWriter  *bufio.Writer
		indexWriter *bufio.Writer
	)
	defer func() {
		if temp != nil {
			_ = temp.Close()
			_ = os.Remove(temp.Name())
		}
		if offsetsFile != nil {
			_ = offsetsFile.Close()
			_ = os.Remove(offsetsFile.Name())
		}
	}()
	spillToDisk := func() error {
		var err error
		temp, err = os.CreateTemp(w.CacheDir, ".xlsb-sst-*")
		if err != nil {
			return err
		}
		offsetsFile, err = os.CreateTemp(w.CacheDir, ".xlsb-sst-idx-*")
		if err != nil {
			return err
		}
		if _, err := temp.Seek(xlsbSSTHeaderBytes, io.SeekStart); err != nil {
			return err
		}
		textWriter = bufio.NewWriterSize(temp, 256<<10)
		indexWriter = bufio.NewWriterSize(offsetsFile, 64<<10)
		if arena.Len() > 0 {
			if _, err := textWriter.WriteString(arena.String()); err != nil {
				return err
			}
			arena.Reset()
		}
		var offBuf [8]byte
		for _, off := range offs {
			binary.LittleEndian.PutUint64(offBuf[:], off)
			if _, err := indexWriter.Write(offBuf[:]); err != nil {
				return err
			}
		}
		offs = nil
		spilled = true
		return nil
	}

	var seen, ended bool
	var count, expected uint64
	offset := uint64(xlsbSSTHeaderBytes)
	var recHdr [8]byte
	err := readXLSBPart(part, formats.XLSBSharedStringBytes, func(kind uint16, data []byte) error {
		if cancel != nil && count&4095 == 0 {
			select {
			case <-cancel:
				return errors.New("XLSB 共享字符串读取已取消")
			default:
			}
		}
		f := xlsbFields{data: data}
		switch kind {
		case brtBeginSst:
			if seen {
				return errors.New("XLSB 共享字符串表重复")
			}
			seen = true
			f.u32()
			expected = uint64(f.u32())
			if !spilled && expected > 0 {
				maxOffs := min(expected, uint64(xlsbSSTInMemoryLimit/16))
				if part.UncompressedSize64 > 0 {
					maxOffs = min(maxOffs, max(uint64(64), part.UncompressedSize64/5))
				}
				if part.CompressedSize64 > 0 && part.CompressedSize64 <= uint64(xlsbSSTInMemoryLimit)/16 {
					maxOffs = min(maxOffs, max(uint64(64), part.CompressedSize64*4+4096))
				}
				offs = make([]uint64, 0, maxOffs)
				var estArena uint64
				if part.UncompressedSize64 > 0 {
					estArena = part.UncompressedSize64 / 2
				} else {
					estArena = expected*24 + 4096
				}
				if capByExpected := expected*64 + 4096; estArena > capByExpected {
					estArena = capByExpected
				}
				if part.CompressedSize64 > 0 && part.CompressedSize64 <= uint64(xlsbSSTInMemoryLimit)/16 {
					if capByCompressed := part.CompressedSize64*16 + 65536; estArena > capByCompressed {
						estArena = capByCompressed
					}
				}
				if estArena > uint64(xlsbSSTInMemoryLimit) {
					estArena = uint64(xlsbSSTInMemoryLimit)
				}
				if estArena > 0 {
					arena.Grow(int(estArena))
				}
			}
		case brtEndSst:
			ended = true
		case brtSSTItem:
			if !seen || ended || count >= expected {
				return errors.New("XLSB 共享字符串数量不一致")
			}
			flags := f.u8()
			nChars := f.u32()
			if nChars > 32767 && f.err == nil {
				f.err = errors.New("BIFF12 字符串长度超限")
			}
			rawUTF16 := f.take(int(nChars) * 2)
			if f.err != nil {
				return f.err
			}
			var decErr error
			scratch, decErr = appendXLSBUTF16(scratch[:0], rawUTF16)
			if decErr != nil {
				return decErr
			}
			var runs []byte
			if flags&1 != 0 {
				runCount := f.u32()
				if runCount > formats.MaxCellRichRuns {
					return errors.New("XLSB 富文本片段超过容量")
				}
				runs = f.take(4 * int(runCount))
				if f.err != nil {
					return f.err
				}
			}
			richLen := 0
			if len(runs) > 0 || flags&2 != 0 {
				richLen = 1 + len(runs)
			}
			entryBytes := uint64(8 + len(scratch) + richLen)
			if !spilled && offset+entryBytes+(count+1)*8 > xlsbSSTInMemoryLimit {
				if err := spillToDisk(); err != nil {
					return err
				}
			}
			binary.LittleEndian.PutUint32(recHdr[:4], uint32(len(scratch)))
			binary.LittleEndian.PutUint32(recHdr[4:], uint32(richLen))
			if !spilled {
				offs = append(offs, offset)
				arena.Write(recHdr[:])
				arena.Write(scratch)
				if richLen > 0 {
					arena.WriteByte(flags & 2)
					arena.Write(runs)
				}
			} else {
				var offBuf [8]byte
				binary.LittleEndian.PutUint64(offBuf[:], offset)
				if _, err := indexWriter.Write(offBuf[:]); err != nil {
					return err
				}
				if _, err := textWriter.Write(recHdr[:]); err != nil {
					return err
				}
				if _, err := textWriter.Write(scratch); err != nil {
					return err
				}
				if richLen > 0 {
					if err := textWriter.WriteByte(flags & 2); err != nil {
						return err
					}
					if _, err := textWriter.Write(runs); err != nil {
						return err
					}
				}
			}
			count++
			offset += entryBytes
		}
		return f.err
	})
	if err != nil {
		return nil, err
	}
	if !seen || !ended || count != expected {
		return nil, errors.New("XLSB 共享字符串表不完整")
	}

	var header [xlsbSSTHeaderBytes]byte
	copy(header[:], xlsbSSTMagic)
	binary.LittleEndian.PutUint64(header[8:], count)
	binary.LittleEndian.PutUint64(header[16:], offset)

	if !spilled {
		payload := arena.String()
		temp, err = os.CreateTemp(w.CacheDir, ".xlsb-sst-*")
		if err != nil {
			return nil, err
		}
		bw := bufio.NewWriterSize(temp, 256<<10)
		if _, err := bw.Write(header[:]); err != nil {
			return nil, err
		}
		if _, err := bw.WriteString(payload); err != nil {
			return nil, err
		}
		var offChunk [512 * 8]byte
		for i := 0; i < len(offs); {
			n := min(len(offs)-i, 512)
			for j := 0; j < n; j++ {
				binary.LittleEndian.PutUint64(offChunk[j*8:], offs[i+j])
			}
			if _, err := bw.Write(offChunk[:n*8]); err != nil {
				return nil, err
			}
			i += n
		}
		if err := bw.Flush(); err != nil {
			return nil, err
		}
		tmpName := temp.Name()
		if err := temp.Close(); err != nil {
			return nil, err
		}
		if err := w.checkExternalUnchanged(); err != nil {
			return nil, err
		}
		if err := replaceFile(tmpName, target); err != nil {
			return nil, err
		}
		temp = nil
		if offs == nil {
			offs = make([]uint64, 0)
		}
		return &xlsbSST{
			arena:   payload,
			offs:    offs,
			offsets: int64(offset),
			count:   count,
		}, nil
	}

	if err := errors.Join(textWriter.Flush(), indexWriter.Flush()); err != nil {
		return nil, err
	}
	if _, err := offsetsFile.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	if _, err := io.Copy(temp, offsetsFile); err != nil {
		return nil, err
	}
	if _, err := temp.WriteAt(header[:], 0); err != nil {
		return nil, err
	}
	tmpName := temp.Name()
	if err := temp.Close(); err != nil {
		return nil, err
	}
	if err := w.checkExternalUnchanged(); err != nil {
		return nil, err
	}
	if err := replaceFile(tmpName, target); err != nil {
		return nil, err
	}
	temp = nil
	return openXLSBSSTFile(target)
}

func (w *Workbook) xlsbRichPresentation(text string, data []byte) (*RichText, error) {
	if len(data) < 1 || (len(data)-1)%4 != 0 {
		return nil, errors.New("XLSB 富文本缓存无效")
	}
	ends := make(map[int]bool, len(text)+1)
	ends[0] = true
	units := 0
	for _, r := range text {
		units++
		if r > 0xFFFF {
			units++
		}
		ends[units] = true
	}
	rich := &RichText{}
	if data[0]&2 != 0 {
		rich.Notice = "XLSB 文本含有未显示的注音层"
	}
	start := 0
	var font RichFont
	for at := 1; at < len(data); at += 4 {
		next := int(binary.LittleEndian.Uint16(data[at:]))
		id := int(binary.LittleEndian.Uint16(data[at+2:]))
		if next < start || !ends[next] || id >= len(w.source.xlsb.fonts) {
			return &RichText{Notice: "XLSB 富文本字体或字符范围无法呈现"}, nil
		}
		if next > start {
			rich.Runs = append(rich.Runs, RichTextRun{End: next, Font: font})
		}
		start, font = next, w.xlsbRichFont(id)
	}
	if start < units && len(data) > 1 {
		rich.Runs = append(rich.Runs, RichTextRun{End: units, Font: font})
	}
	return rich, nil
}

func (w *Workbook) xlsbRichFont(id int) RichFont {
	f := w.source.xlsb.fonts[id]
	size, _ := strconv.ParseFloat(f.Size.Val, 64)
	bold, italic, strike := styles.FlagEnabled(f.Bold), styles.FlagEnabled(f.Italic), styles.FlagEnabled(f.Strike)
	out := RichFont{
		Name: f.Name.Val, Size: size, Color: w.resolveColor(f.Color, w.IndexedColors),
		Bold: &bold, Italic: &italic, Strike: &strike, Vertical: f.Vertical.Val,
		Underline: "none", AutoColor: f.Color != nil && f.Color.Auto == "1",
	}
	if f.Underline != nil {
		out.Underline = f.Underline.Val
	}
	return out
}
