package workbook

import (
	"bufio"
	"bytes"
	"encoding/csv"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"excellens/internal/fileidentity"
	"excellens/internal/formats"
)

var (
	previewReaderPool = sync.Pool{
		New: func() any {
			return bufio.NewReaderSize(nil, 32<<10)
		},
	}
	bufioReader1MPool = sync.Pool{
		New: func() any {
			return bufio.NewReaderSize(nil, 1<<20)
		},
	}
	csvChunk512KPool = sync.Pool{
		New: func() any {
			b := make([]byte, 512<<10)
			return &b
		},
	}
	csvChunk1MPool = sync.Pool{
		New: func() any {
			b := make([]byte, 1<<20)
			return &b
		},
	}
	csvEncodedBufPool = sync.Pool{
		New: func() any {
			b := make([]byte, 0, (1<<20)+(128<<10))
			return &b
		},
	}
	parallelCSVMinBytes     int64 = 2 << 20
	disableParallelCSVIndex bool
)

const maxTextLine = 64 << 20

// CreateUploadFile creates a unique temporary upload file in dir with
// exclusive write/delete protection while the handle remains open.
func CreateUploadFile(dir, ext string) (*os.File, error) {
	return fileidentity.CreateExclusiveTemp(dir, "ExcelLens-upload-", ext)
}

// NewTextUploadHasher returns a streaming hash.Hash pre-seeded for a text
// workbook upload (.csv, .tsv, .txt) and a commit function that syncs, closes,
// binds the digest to the revision of the protected upload handle
// into fileidentity. Returns (nil, nil) for non-text extensions.
func NewTextUploadHasher(ext string) (hash.Hash, func(f *os.File, expectedSize int64) error) {
	format := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(ext)), ".")
	switch format {
	case "csv", "tsv", "txt":
	default:
		return nil, nil
	}
	cacheFormat := format + ":text-layout-v3"
	h := fileidentity.NewExternalHasher(cacheFormat)
	return h, func(f *os.File, expectedSize int64) error {
		digest := hex.EncodeToString(h.Sum(nil))
		return fileidentity.CloseAndRememberExternalFile(f, cacheFormat, expectedSize, digest)
	}
}

func openTextWorkbook(filePath string) (*Workbook, error) {
	return openTextWorkbookMode(filePath, false)
}

// OpenTextFragment is an explicit recovery view, never a normal import. Only
// layouts with unambiguous physical record boundaries can be recovered.
func OpenTextFragment(filePath string) (*Workbook, error) {
	if !strings.EqualFold(filepath.Ext(filePath), ".txt") {
		return nil, errors.New("片段查看仅支持 TXT 文件")
	}
	return openTextWorkbookMode(filePath, true)
}

func openTextWorkbookMode(filePath string, fragment bool) (*Workbook, error) {
	format := strings.TrimPrefix(strings.ToLower(filepath.Ext(filePath)), ".")
	// Layout changes must not reuse indexes built with an older delimiter or
	// record-boundary interpretation of the same source bytes.
	cacheFormat := format + ":text-layout-v3"
	if fragment {
		cacheFormat += ":complete-physical-records-v1"
	}
	fingerprint, st, err := fileidentity.Fingerprint(filePath, cacheFormat)
	if err != nil {
		return nil, err
	}
	wb, err := newExternalWorkbook(filePath, format, fingerprint, st)
	if err != nil {
		return nil, err
	}
	wb.source.sqliteNames = nil
	wb.source.fingerprintDomain = cacheFormat
	f, err := os.Open(filePath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	sample := make([]byte, 256<<10)
	n, err := f.Read(sample)
	if err != nil && err != io.EOF {
		return nil, err
	}
	if fragment {
		return configureTextWorkbook(wb, sample[:n], f)
	}
	return configureTextWorkbook(wb, sample[:n], nil)
}

// OpenVerifiedCSV consumes the exact verified stream for both the fingerprint
// and preview layout. Later previews, cold indexes and rebuilds must go through
// the supplied verifier too. The caller owns the initial reader.
func OpenVerifiedCSV(path string, info os.FileInfo, initial io.Reader, reopen func() (io.ReadSeekCloser, error)) (*Workbook, error) {
	format, ok := formats.FormatForExtension(strings.ToLower(filepath.Ext(path)))
	if !ok || format != "csv" || info == nil || initial == nil || reopen == nil || info.Size() < 0 {
		return nil, os.ErrInvalid
	}
	domain := format + ":text-layout-v3"
	h := fileidentity.NewExternalHasher(domain)
	sample := make([]byte, min(info.Size(), 256<<10))
	if _, err := io.ReadFull(io.TeeReader(initial, h), sample); err != nil {
		return nil, err
	}
	if n, err := io.Copy(h, initial); err != nil {
		return nil, err
	} else if n+int64(len(sample)) != info.Size() {
		return nil, io.ErrUnexpectedEOF
	}
	wb, err := newExternalWorkbook(path, format, hex.EncodeToString(h.Sum(nil)), info)
	if err != nil {
		return nil, err
	}
	wb.source.fingerprintDomain = domain
	wb.source.verifiedText = reopen
	return configureTextWorkbook(wb, sample, nil)
}

func configureTextWorkbook(wb *Workbook, sample []byte, fragmentFile *os.File) (*Workbook, error) {
	format := wb.Format
	encoding := detectTextEncoding(sample)
	wb.source.encoding = encoding
	sampleText, err := decodeTextSample(sample, encoding)
	if err != nil {
		return nil, err
	}
	delimiter, fixed := detectTextLayout(sampleText, format)
	wb.source.delimiter = delimiter
	wb.source.fixed = fixed
	if format == "txt" {
		wb.source.oracle = detectOracleTextLayout(sampleText, delimiter)
	}
	detail := ""
	switch {
	case fixed != nil:
		detail = "Oracle SQL*Plus 定宽列"
	case delimiter == '\t':
		detail = "Tab"
	case delimiter == '|':
		detail = "|"
	case delimiter == ',':
		detail = ","
	case delimiter == ';':
		detail = ";"
	case delimiter == '@':
		detail = "@"
	default:
		detail = "未识别结构，按单列原文读取"
	}
	wb.SourceInfo = SourceInfo{Format: format, Encoding: encoding, Delimiter: detail, ReadOnly: true,
		Notice: "所有字段按文本原值保留（含前导零、长编号与高精度金额），不执行公式。"}
	if format == "txt" {
		wb.SourceInfo.TableHeader = wb.detectTextTableHeader(sampleText)
	}
	if wb.source.oracle != nil && wb.source.oracle.joinedHeader {
		wb.SourceInfo.Notice += "检测到 Oracle 表头与首条数据缺少换行，已按完整字段结构拆分为两行；源文件未改写。"
	}
	if fragmentFile != nil {
		if wb.source.oracle == nil && fixed == nil && delimiter != 0 {
			return nil, errors.New("此 TXT 的记录边界无法安全确认，暂不支持片段查看；请重新获取完整压缩包（支持已识别的 Oracle 凭证、SQL*Plus 定宽或单列原文 TXT）")
		}
		limit, err := completeTextPrefix(fragmentFile, wb.source.size, encoding)
		if err != nil {
			return nil, err
		}
		wb.source.textReadLimit = limit
		wb.SourceInfo.Incomplete = true
		wb.SourceInfo.Notice += fmt.Sprintf("当前仅为不完整 TXT 的现存片段；末尾未结束的物理行（%d 字节）未纳入表格，原始片段字节仍保留。统计和导出仅涵盖当前片段，不能代表全量账目。", wb.source.size-limit)
	}
	wb.Sheets = []SheetMeta{{Name: "数据", Path: "external/data"}}
	return wb, nil
}

// At most one bounded physical line is inspected. UTF-16 newlines are matched
// on code-unit boundaries so an odd trailing byte cannot become a character.
func completeTextPrefix(f *os.File, size int64, encoding string) (int64, error) {
	floor := max(int64(0), size-maxTextLine-4)
	utf16Text := encoding == "UTF-16 LE" || encoding == "UTF-16 BE"
	if utf16Text {
		floor -= floor % 2
	}
	end := size
	if utf16Text {
		end -= end % 2
	}
	buf := make([]byte, 64<<10)
	for end > floor {
		start := max(floor, end-int64(len(buf)))
		block := buf[:int(end-start)]
		if _, err := f.ReadAt(block, start); err != nil {
			return 0, err
		}
		if !utf16Text {
			if at := bytes.LastIndexByte(block, '\n'); at >= 0 {
				return start + int64(at) + 1, nil
			}
		} else {
			for at := len(block) - 2; at >= 0; at -= 2 {
				if encoding == "UTF-16 LE" && block[at] == '\n' && block[at+1] == 0 || encoding == "UTF-16 BE" && block[at] == 0 && block[at+1] == '\n' {
					return start + int64(at) + 2, nil
				}
			}
		}
		end = start
	}
	return 0, errors.New("TXT 片段末尾 64MB 内没有完整换行，无法安全确认记录边界；请重新获取完整文件")
}

type utf8BOMSkipper struct {
	r       io.Reader
	checked bool
	pending []byte
}

func (s *utf8BOMSkipper) Read(p []byte) (int, error) {
	if !s.checked {
		s.checked = true
		var bom [3]byte
		n, err := io.ReadFull(s.r, bom[:])
		if n == 3 && bom[0] == 0xEF && bom[1] == 0xBB && bom[2] == 0xBF {
			if err != nil {
				return 0, err
			}
		} else if n > 0 {
			copied := copy(p, bom[:n])
			if copied < n {
				s.pending = append(s.pending[:0], bom[copied:n]...)
			}
			if err == io.ErrUnexpectedEOF || err == io.EOF {
				if len(s.pending) == 0 {
					return copied, io.EOF
				}
				return copied, nil
			}
			return copied, err
		} else if err != nil {
			return 0, err
		}
	}
	if len(s.pending) > 0 {
		n := copy(p, s.pending)
		s.pending = s.pending[n:]
		return n, nil
	}
	return s.r.Read(p)
}

func (w *Workbook) streamTextRows(emit func([]string) error, progress func(int64, int64, string)) error {
	return w.streamTextRowsCore(emit, nil, nil, nil, progress)
}

func (w *Workbook) streamTextRowsToWriter(writer *externalRowWriter, cancel <-chan struct{}, progress func(int64, int64, string)) error {
	emitStrings := func(fields []string) error {
		if cancel != nil && (writer.rows == 0 || writer.rows&255 == 0) {
			select {
			case <-cancel:
				return errors.New("读取已取消")
			default:
			}
		}
		return writer.row(fields)
	}
	emitBytes := func(fields [][]byte) error {
		if cancel != nil && (writer.rows == 0 || writer.rows&255 == 0) {
			select {
			case <-cancel:
				return errors.New("读取已取消")
			default:
			}
		}
		return writer.rowBytes(fields)
	}
	return w.streamTextRowsCore(emitStrings, emitBytes, writer, cancel, progress)
}

func isParallelCSVDelimiter(delim rune) bool {
	switch delim {
	case ',', '\t', ';', '|':
		return true
	default:
		return false
	}
}

func (w *Workbook) streamTextRowsCore(emitStrings func([]string) error, emitBytes func([][]byte) error, writer *externalRowWriter, cancel <-chan struct{}, progress func(int64, int64, string)) error {
	var f io.ReadSeekCloser
	var err error
	if w.source.verifiedText != nil {
		f, err = w.source.verifiedText()
	} else {
		f, err = os.Open(w.Path)
	}
	if err != nil {
		return err
	}
	defer f.Close()
	var raw io.Reader = f
	totalSize := w.source.size
	if w.source.textReadLimit > 0 {
		raw = io.LimitReader(f, w.source.textReadLimit)
		totalSize = w.source.textReadLimit
	}
	directUTF8 := w.source.encoding == "UTF-8" || w.source.encoding == "UTF-8 BOM"
	if writer != nil && !disableParallelCSVIndex &&
		w.source.fixed == nil && w.source.oracle == nil &&
		w.source.textReadLimit == 0 && directUTF8 &&
		isParallelCSVDelimiter(w.source.delimiter) &&
		totalSize >= parallelCSVMinBytes && runtime.GOMAXPROCS(0) > 1 {
		return w.streamDelimitedParallelToWriter(f, totalSize, writer, emitStrings, emitBytes, cancel, progress)
	}
	input := &countingReader{r: raw}
	if writer != nil {
		writer.setDimLenHint(func() int {
			rows := max(writer.rows, 1)
			cols := max(writer.cols, 1)
			estRows := rows
			if input.n > 0 && totalSize > input.n {
				est := int64(rows) * totalSize / input.n
				if est > int64(estRows) {
					estRows = int(min(est, int64(maxExternalRows)))
				}
			}
			return 3 + len(ColumnName(cols)) + len(strconv.Itoa(estRows))
		})
	}
	var source io.Reader
	if directUTF8 {
		if w.source.encoding == "UTF-8 BOM" {
			source = &utf8BOMSkipper{r: input}
		} else {
			source = input
		}
	} else {
		source = newDecodedTextReader(input, w.source.encoding)
	}
	seen := int64(0)
	reportProgress := func() {
		if progress != nil && input.n-seen >= 1<<20 {
			seen = input.n
			progress(min(input.n, w.source.size), w.source.size, "正在解析文本并建立只读索引")
		}
	}
	if w.source.fixed == nil && w.source.oracle == nil && w.source.delimiter != 0 {
		return w.streamDelimitedRecordsCore(source, maxTextLine, directUTF8, emitStrings, emitBytes, reportProgress)
	}
	track := func(fields []string) error {
		if directUTF8 {
			for col, field := range fields {
				if !utf8.ValidString(field) {
					return fmt.Errorf("第 %d 列含非法 UTF-8 字节；请检查原文件编码", col+1)
				}
			}
		}
		if err := emitStrings(fields); err != nil {
			return err
		}
		reportProgress()
		return nil
	}
	return w.streamTextRecords(source, track)
}

type csvChunkJob struct {
	id            int
	startOff      int64
	endOff        int64
	data          []byte
	pooled        *[]byte
	chunkTarget   int
	forceFallback bool
	readErr       error
}

type csvChunkResult struct {
	id         int
	startOff   int64
	endOff     int64
	encoded    []byte
	encodedPoo *[]byte
	rowLens    []uint32
	lines      int
	maxCols    int
	failed     bool
	readErr    error
}

func getCSVChunkBuf(target int) (*[]byte, []byte) {
	if target == 512<<10 {
		bp := csvChunk512KPool.Get().(*[]byte)
		return bp, *bp
	}
	bp := csvChunk1MPool.Get().(*[]byte)
	return bp, *bp
}

func putCSVChunkBuf(target int, bp *[]byte) {
	if bp == nil {
		return
	}
	if target == 512<<10 && cap(*bp) == 512<<10 {
		*bp = (*bp)[:512<<10]
		csvChunk512KPool.Put(bp)
	} else if target == 1<<20 && cap(*bp) == 1<<20 {
		*bp = (*bp)[:1<<20]
		csvChunk1MPool.Put(bp)
	}
}

func encodeCSVChunk(job csvChunkJob, delim byte, trimPipe bool) csvChunkResult {
	defer putCSVChunkBuf(job.chunkTarget, job.pooled)
	if job.readErr != nil {
		return csvChunkResult{id: job.id, startOff: job.startOff, readErr: job.readErr}
	}
	if job.forceFallback {
		return csvChunkResult{id: job.id, startOff: job.startOff, failed: true}
	}
	buf := job.data
	if !utf8.Valid(buf) {
		return csvChunkResult{id: job.id, startOff: job.startOff, failed: true}
	}

	encPool := csvEncodedBufPool.Get().(*[]byte)
	encoded := (*encPool)[:0]
	releaseEnc := func() {
		if cap(encoded) <= 2<<20 {
			*encPool = encoded[:0]
			csvEncodedBufPool.Put(encPool)
		}
	}
	rowLens := make([]uint32, 0, max(64, len(buf)/64))
	var fieldBytes [][]byte
	var quotedScratch []byte

	nextQuote := bytes.IndexByte(buf, '"')
	if nextQuote < 0 {
		nextQuote = len(buf)
	}
	nextCR := bytes.IndexByte(buf, '\r')
	if nextCR < 0 {
		nextCR = len(buf)
	}
	pos := 0
	maxCols := 0
	lines := 0
	for pos < len(buf) {
		lines++
		b0 := buf[pos]
		if b0 == '\n' {
			pos++
			continue
		}
		if b0 == '\r' {
			if pos+1 < len(buf) && buf[pos+1] == '\n' {
				pos += 2
				if nextCR < pos {
					if rel := bytes.IndexByte(buf[pos:], '\r'); rel >= 0 {
						nextCR = pos + rel
					} else {
						nextCR = len(buf)
					}
				}
				continue
			}
			releaseEnc()
			return csvChunkResult{id: job.id, startOff: job.startOff, failed: true}
		}
		nl := bytes.IndexByte(buf[pos:], '\n')
		var lineEnd, contentEnd int
		if nl < 0 {
			lineEnd = len(buf)
			contentEnd = len(buf)
			if nextCR < contentEnd {
				releaseEnc()
				return csvChunkResult{id: job.id, startOff: job.startOff, failed: true}
			}
		} else {
			lineEnd = pos + nl + 1
			contentEnd = pos + nl
			if nextCR < contentEnd {
				if nextCR == contentEnd-1 {
					contentEnd--
					if rel := bytes.IndexByte(buf[lineEnd:], '\r'); rel >= 0 {
						nextCR = lineEnd + rel
					} else {
						nextCR = len(buf)
					}
				} else {
					releaseEnc()
					return csvChunkResult{id: job.id, startOff: job.startOff, failed: true}
				}
			}
		}
		if lineEnd-pos > maxTextLine {
			releaseEnc()
			return csvChunkResult{id: job.id, startOff: job.startOff, failed: true}
		}
		content := buf[pos:contentEnd]
		if nextQuote < contentEnd {
			var ok bool
			fieldBytes, quotedScratch, ok = splitQuotedCSVLine(content, delim, fieldBytes[:0], quotedScratch[:0])
			if !ok {
				releaseEnc()
				return csvChunkResult{id: job.id, startOff: job.startOff, failed: true}
			}
			nextQuote = len(buf)
			if lineEnd < len(buf) {
				if rel := bytes.IndexByte(buf[lineEnd:], '"'); rel >= 0 {
					nextQuote = lineEnd + rel
				}
			}
		} else {
			fieldBytes = fieldBytes[:0]
			start := 0
			for {
				idx := bytes.IndexByte(content[start:], delim)
				if idx < 0 {
					fieldBytes = append(fieldBytes, content[start:])
					break
				}
				fieldBytes = append(fieldBytes, content[start:start+idx])
				start += idx + 1
			}
		}
		if len(fieldBytes) > formats.ExcelColumns {
			releaseEnc()
			return csvChunkResult{id: job.id, startOff: job.startOff, failed: true}
		}
		if trimPipe {
			trimReportFields(fieldBytes)
		}
		if len(fieldBytes) > maxCols {
			maxCols = len(fieldBytes)
		}
		trimmed := len(fieldBytes)
		for trimmed > 0 && len(fieldBytes[trimmed-1]) == 0 {
			trimmed--
		}
		count := 0
		for i := 0; i < trimmed; i++ {
			n := len(fieldBytes[i])
			if n > 0 {
				if n > maxExternalCell {
					releaseEnc()
					return csvChunkResult{id: job.id, startOff: job.startOff, failed: true}
				}
				count++
			}
		}
		dense := count > 0 && trimmed <= count*4
		rowStart := len(encoded)
		encoded = appendEncodedTextRowBytes(encoded, fieldBytes, trimmed, count, dense)
		rowLen := len(encoded) - rowStart
		if rowLen > maxExternalRowBytes {
			releaseEnc()
			return csvChunkResult{id: job.id, startOff: job.startOff, failed: true}
		}
		rowLens = append(rowLens, uint32(rowLen))
		pos = lineEnd
	}
	return csvChunkResult{
		id:         job.id,
		startOff:   job.startOff,
		endOff:     job.endOff,
		encoded:    encoded,
		encodedPoo: encPool,
		rowLens:    rowLens,
		lines:      lines,
		maxCols:    maxCols,
	}
}

func (w *Workbook) streamDelimitedParallelToWriter(
	f io.ReadSeeker,
	totalSize int64,
	writer *externalRowWriter,
	emitStrings func([]string) error,
	emitBytes func([][]byte) error,
	cancel <-chan struct{},
	progress func(int64, int64, string),
) error {
	startOff := int64(0)
	if w.source.encoding == "UTF-8 BOM" {
		var bom [3]byte
		n, err := io.ReadFull(f, bom[:])
		if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			return err
		}
		if n == 3 && bom[0] == 0xEF && bom[1] == 0xBB && bom[2] == 0xBF {
			startOff = 3
		} else if _, err := f.Seek(0, io.SeekStart); err != nil {
			return err
		}
	}

	committedBytes := startOff
	committedLines := 0
	writer.setDimLenHint(func() int {
		rows := max(writer.rows, 1)
		cols := max(writer.cols, 1)
		estRows := rows
		if committedBytes > 0 && totalSize > committedBytes {
			est := int64(rows) * totalSize / committedBytes
			if est > int64(estRows) {
				estRows = int(min(est, int64(maxExternalRows)))
			}
		}
		return 3 + len(ColumnName(cols)) + len(strconv.Itoa(estRows))
	})

	workers := min(4, runtime.GOMAXPROCS(0))
	chunkTarget := 1 << 20
	if totalSize < 8<<20 {
		chunkTarget = 512 << 10
	}
	maxInFlight := workers * 2
	delim := byte(w.source.delimiter)
	trimPipe := w.Format == "txt" && delim == '|'

	stop := make(chan struct{})
	var stopOnce sync.Once
	triggerStop := func() {
		stopOnce.Do(func() { close(stop) })
	}

	permits := make(chan struct{}, maxInFlight)
	jobs := make(chan csvChunkJob, maxInFlight)
	results := make(chan csvChunkResult, maxInFlight)
	producerDone := make(chan struct{})

	go func() {
		defer close(producerDone)
		defer close(jobs)
		var carry []byte
		curStartOff := startOff
		chunkID := 0
		for {
			select {
			case <-stop:
				return
			case permits <- struct{}{}:
			}
			bp, buf := getCSVChunkBuf(chunkTarget)
			n := copy(buf, carry)
			carry = carry[:0]
			r, readErr := io.ReadFull(f, buf[n:])
			total := n + r
			if readErr != nil && readErr != io.EOF && readErr != io.ErrUnexpectedEOF {
				putCSVChunkBuf(chunkTarget, bp)
				select {
				case jobs <- csvChunkJob{id: chunkID, startOff: curStartOff, readErr: readErr}:
				case <-stop:
				}
				return
			}
			eof := readErr == io.EOF || readErr == io.ErrUnexpectedEOF
			if total == 0 {
				putCSVChunkBuf(chunkTarget, bp)
				return
			}
			var job csvChunkJob
			if eof {
				job = csvChunkJob{
					id:          chunkID,
					startOff:    curStartOff,
					endOff:      curStartOff + int64(total),
					data:        buf[:total],
					pooled:      bp,
					chunkTarget: chunkTarget,
				}
				curStartOff += int64(total)
			} else {
				lastNL := bytes.LastIndexByte(buf[:total], '\n')
				if lastNL < 0 {
					putCSVChunkBuf(chunkTarget, bp)
					select {
					case jobs <- csvChunkJob{id: chunkID, startOff: curStartOff, forceFallback: true}:
					case <-stop:
					}
					return
				}
				chunkLen := lastNL + 1
				tail := buf[chunkLen:total]
				if len(tail) > 0 {
					carry = append(carry[:0], tail...)
				}
				job = csvChunkJob{
					id:          chunkID,
					startOff:    curStartOff,
					endOff:      curStartOff + int64(chunkLen),
					data:        buf[:chunkLen],
					pooled:      bp,
					chunkTarget: chunkTarget,
				}
				curStartOff += int64(chunkLen)
			}
			chunkID++
			select {
			case jobs <- job:
			case <-stop:
				putCSVChunkBuf(chunkTarget, job.pooled)
				return
			}
			if eof {
				return
			}
		}
	}()

	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				case job, ok := <-jobs:
					if !ok {
						return
					}
					res := encodeCSVChunk(job, delim, trimPipe)
					select {
					case results <- res:
					case <-stop:
						if res.encodedPoo != nil && cap(res.encoded) <= 2<<20 {
							*res.encodedPoo = res.encoded[:0]
							csvEncodedBufPool.Put(res.encodedPoo)
						}
						return
					}
				}
			}
		}()
	}

	workersDone := make(chan struct{})
	go func() {
		wg.Wait()
		close(results)
		close(workersDone)
	}()

	waitAll := func() {
		triggerStop()
		<-producerDone
		<-workersDone
		for job := range jobs {
			putCSVChunkBuf(job.chunkTarget, job.pooled)
		}
		for res := range results {
			if res.encodedPoo != nil && cap(res.encoded) <= 2<<20 {
				*res.encodedPoo = res.encoded[:0]
				csvEncodedBufPool.Put(res.encodedPoo)
			}
		}
	}
	defer waitAll()

	pending := make(map[int]csvChunkResult, maxInFlight)
	releasePending := func() {
		for k, res := range pending {
			if res.encodedPoo != nil && cap(res.encoded) <= 2<<20 {
				*res.encodedPoo = res.encoded[:0]
				csvEncodedBufPool.Put(res.encodedPoo)
			}
			delete(pending, k)
		}
	}
	defer releasePending()

	var offsetScratch []RowOffset
	seen := startOff
	fallbackOff := int64(-1)
	expect := 0
	for {
		if cancel != nil {
			select {
			case <-cancel:
				return errors.New("读取已取消")
			default:
			}
		}
		var res csvChunkResult
		for {
			if r, ok := pending[expect]; ok {
				delete(pending, expect)
				res = r
				break
			}
			select {
			case r, ok := <-results:
				if !ok {
					goto doneParallel
				}
				pending[r.id] = r
			case <-cancel:
				return errors.New("读取已取消")
			}
		}
		select {
		case <-permits:
		default:
		}
		if res.readErr != nil {
			return res.readErr
		}
		if res.failed {
			if res.encodedPoo != nil && cap(res.encoded) <= 2<<20 {
				*res.encodedPoo = res.encoded[:0]
				csvEncodedBufPool.Put(res.encodedPoo)
			}
			fallbackOff = res.startOff
			break
		}
		committedBytes = res.endOff
		committedLines += res.lines
		err := writer.appendEncodedChunk(res.encoded, res.rowLens, res.maxCols, &offsetScratch)
		if res.encodedPoo != nil && cap(res.encoded) <= 2<<20 {
			*res.encodedPoo = res.encoded[:0]
			csvEncodedBufPool.Put(res.encodedPoo)
		}
		if err != nil {
			return err
		}
		if progress != nil && committedBytes-seen >= 1<<20 {
			seen = committedBytes
			progress(min(committedBytes, w.source.size), w.source.size, "正在解析文本并建立只读索引")
		}
		expect++
	}

doneParallel:
	if fallbackOff < 0 {
		return nil
	}

	// Exact fallback: stop all workers and producer so f is exclusively owned,
	// seek to the failed chunk's exact starting byte offset, and finish cleanly
	// using the standard serial parser from writer.rows+1.
	releasePending()
	waitAll()
	if _, err := f.Seek(fallbackOff, io.SeekStart); err != nil {
		return err
	}
	input := &countingReader{r: f, n: fallbackOff}
	writer.setDimLenHint(func() int {
		rows := max(writer.rows, 1)
		cols := max(writer.cols, 1)
		estRows := rows
		if input.n > 0 && totalSize > input.n {
			est := int64(rows) * totalSize / input.n
			if est > int64(estRows) {
				estRows = int(min(est, int64(maxExternalRows)))
			}
		}
		return 3 + len(ColumnName(cols)) + len(strconv.Itoa(estRows))
	})
	reportProgress := func() {
		if progress != nil && input.n-seen >= 1<<20 {
			seen = input.n
			progress(min(input.n, w.source.size), w.source.size, "正在解析文本并建立只读索引")
		}
	}
	return w.streamDelimitedRecordsCoreFrom(input, maxTextLine, true, writer.rows+1, committedLines, emitStrings, emitBytes, reportProgress)
}

// The same record parser is used for the bounded header sample and the full
// import, including repaired Oracle headers and quoted multiline records.
func (w *Workbook) streamTextRecords(source io.Reader, track func([]string) error) error {
	if w.source.fixed != nil {
		return streamOracleFixed(source, w.source.fixed, track)
	}
	if w.source.oracle != nil {
		return streamOracleDelimited(source, w.source.oracle, track)
	}
	if w.source.delimiter == 0 {
		scanner := bufio.NewReaderSize(source, 256<<10)
		for {
			raw, err := readBoundedLineBytes(scanner, maxTextLine)
			if len(raw) > 0 {
				if e := track([]string{strings.TrimRight(string(raw), "\r\n")}); e != nil {
					return e
				}
			}
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
		}
	}
	return w.streamDelimitedRecords(source, maxTextLine, track)
}

func (w *Workbook) streamDelimitedRecords(source io.Reader, limit int, track func([]string) error) error {
	return w.streamDelimitedRecordsCore(source, limit, false, track, nil, nil)
}

func (w *Workbook) streamDelimitedRecordsCore(source io.Reader, limit int, validateUTF8 bool, trackStrings func([]string) error, trackBytes func([][]byte) error, onProgress func()) error {
	return w.streamDelimitedRecordsCoreFrom(source, limit, validateUTF8, 1, 0, trackStrings, trackBytes, onProgress)
}

func (w *Workbook) streamDelimitedRecordsCoreFrom(source io.Reader, limit int, validateUTF8 bool, startRecord, skippedLines int, trackStrings func([]string) error, trackBytes func([][]byte) error, onProgress func()) error {
	bufSize := 1 << 20
	pool := &bufioReader1MPool
	if trackBytes == nil {
		// Preview and header detection stop after a short prefix. Avoid
		// reading and UTF-8 validating a full indexer's buffer up front.
		bufSize, pool = 32<<10, &previewReaderPool
	}
	if limit < bufSize {
		bufSize = max(4096, limit)
		pool = nil
	}
	// encoding/csv reuses this bufio.Reader directly (since bufSize >= 4096).
	// Account for one buffer of read-ahead while parsing, then enforce the exact
	// logical record length.
	recordGuard := &boundedRecordReader{r: source, limit: limit + bufSize}
	var buffer *bufio.Reader
	if pool != nil {
		buffer = pool.Get().(*bufio.Reader)
		buffer.Reset(recordGuard)
		defer func() {
			buffer.Reset(nil)
			pool.Put(buffer)
		}()
	} else {
		buffer = bufio.NewReaderSize(recordGuard, bufSize)
	}
	reader := csv.NewReader(buffer)
	reader.Comma = w.source.delimiter
	reader.FieldsPerRecord = -1
	reader.LazyQuotes = w.Format == "txt"
	reader.ReuseRecord = true

	trimPipe := w.Format == "txt" && w.source.delimiter == '|'
	canFastLine := (!trimPipe || trackBytes != nil) && w.source.delimiter > 0 && w.source.delimiter < 0x80 &&
		w.source.delimiter != '"' && w.source.delimiter != '\r' && w.source.delimiter != '\n'
	fastDelim := byte(w.source.delimiter)
	var quotedScratch []byte
	var fieldBytes [][]byte
	var fieldStrings []string

	validatedBytes := 0
	consecutiveSlow := 0
	skipFastProbe := 0

	for record := startRecord; ; {
		if canFastLine && skipFastProbe == 0 {
			avail := buffer.Buffered()
			if avail == 0 {
				recordGuard.used = 0
				_, err := buffer.Peek(1)
				if err == io.EOF {
					return nil
				}
				if err != nil {
					return err
				}
				avail = buffer.Buffered()
				validatedBytes = 0
			}
			peek, err := buffer.Peek(avail)
			if err != nil && err != io.EOF {
				return err
			}
			if validateUTF8 && validatedBytes == 0 && len(peek) > 0 {
				if lastNL := bytes.LastIndexByte(peek, '\n'); lastNL >= 0 && utf8.Valid(peek[:lastNL+1]) {
					validatedBytes = lastNL + 1
				}
			}
			nextQuote := bytes.IndexByte(peek, '"')
			if nextQuote < 0 {
				nextQuote = len(peek)
			}
			nextCR := bytes.IndexByte(peek, '\r')
			if nextCR < 0 {
				nextCR = len(peek)
			}
			pos := 0
			for pos < len(peek) {
				b0 := peek[pos]
				if b0 == '\n' {
					pos++
					skippedLines++
					continue
				}
				if b0 == '\r' {
					if pos+1 < len(peek) && peek[pos+1] == '\n' {
						pos += 2
						skippedLines++
						if nextCR < pos {
							if rel := bytes.IndexByte(peek[pos:], '\r'); rel >= 0 {
								nextCR = pos + rel
							} else {
								nextCR = len(peek)
							}
						}
						continue
					}
					break
				}
				nl := bytes.IndexByte(peek[pos:], '\n')
				if nl < 0 {
					break
				}
				lineEnd := pos + nl + 1
				if lineEnd-pos > limit {
					return fmt.Errorf("CSV/TXT 单条记录超过 %d MB 安全上限", maxTextLine>>20)
				}
				contentEnd := pos + nl
				if nextCR < contentEnd {
					if nextCR == contentEnd-1 {
						contentEnd--
						if rel := bytes.IndexByte(peek[lineEnd:], '\r'); rel >= 0 {
							nextCR = lineEnd + rel
						} else {
							nextCR = len(peek)
						}
					} else {
						break
					}
				}
				content := peek[pos:contentEnd]
				if nextQuote < contentEnd {
					var ok bool
					fieldBytes, quotedScratch, ok = splitQuotedCSVLine(content, fastDelim, fieldBytes[:0], quotedScratch[:0])
					if !ok {
						break
					} // multiline, malformed and lazy-quote cases use encoding/csv
					nextQuote = len(peek)
					if rel := bytes.IndexByte(peek[lineEnd:], '"'); rel >= 0 {
						nextQuote = lineEnd + rel
					}
				} else {
					fieldBytes = fieldBytes[:0]
					start := 0
					for {
						idx := bytes.IndexByte(content[start:], fastDelim)
						if idx < 0 {
							fieldBytes = append(fieldBytes, content[start:])
							break
						}
						fieldBytes = append(fieldBytes, content[start:start+idx])
						start += idx + 1
					}
				}
				if validateUTF8 && lineEnd > validatedBytes {
					for col, fb := range fieldBytes {
						if !utf8.Valid(fb) {
							return fmt.Errorf("第 %d 列含非法 UTF-8 字节；请检查原文件编码", col+1)
						}
					}
				}
				// Pipe-delimited reports trim each decoded field, including quoted
				// fields. The slow reader below owns ambiguous and multiline input.
				if trimPipe {
					trimReportFields(fieldBytes)
				}
				if trackBytes != nil {
					if err := trackBytes(fieldBytes); err != nil {
						return err
					}
				} else {
					if cap(fieldStrings) < len(fieldBytes) {
						fieldStrings = make([]string, len(fieldBytes))
					} else {
						fieldStrings = fieldStrings[:len(fieldBytes)]
					}
					// Preview keeps strings after the input buffer is reused. Copy
					// one logical record, as encoding/csv does, without retaining
					// trimmed padding or the full read-ahead block.
					var recordText strings.Builder
					size := 0
					for _, field := range fieldBytes {
						size += len(field)
					}
					if size > 32<<10 {
						// A preview can keep just the first few columns. Do not pin a
						// large off-screen field through a tiny visible substring.
						for i, field := range fieldBytes {
							fieldStrings[i] = string(field)
						}
					} else {
						recordText.Grow(size)
						for i, field := range fieldBytes {
							start := recordText.Len()
							recordText.Write(field)
							fieldStrings[i] = recordText.String()[start:]
						}
					}
					if err := trackStrings(fieldStrings); err != nil {
						return err
					}
				}
				pos = lineEnd
				skippedLines++
				record++
				consecutiveSlow = 0
			}
			if pos > 0 {
				_, _ = buffer.Discard(pos)
				if validatedBytes > pos {
					validatedBytes -= pos
				} else {
					validatedBytes = 0
				}
				if onProgress != nil {
					onProgress()
				}
				if pos == len(peek) {
					continue
				}
			}
		} else if skipFastProbe > 0 {
			skipFastProbe--
		}

		// Blank lines between records have no CSV fields. Leave every byte
		// inside quoted multiline fields to the standard reader.
		for {
			recordGuard.used = 0
			first, err := buffer.Peek(1)
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			n := 1
			if first[0] == '\r' {
				pair, err := buffer.Peek(2)
				if err != nil && err != io.EOF {
					return err
				}
				if len(pair) != 2 || pair[1] != '\n' {
					break
				}
				n = 2
			} else if first[0] != '\n' {
				break
			}
			_, _ = buffer.Discard(n)
			if validatedBytes > n {
				validatedBytes -= n
			} else {
				validatedBytes = 0
			}
			skippedLines++
		}
		if validateUTF8 && validatedBytes == 0 {
			if avail := buffer.Buffered(); avail > 0 {
				if peek, err := buffer.Peek(avail); err == nil || err == io.EOF {
					if lastNL := bytes.LastIndexByte(peek, '\n'); lastNL >= 0 && utf8.Valid(peek[:lastNL+1]) {
						validatedBytes = lastNL + 1
					}
				}
			}
		}
		recordGuard.used = buffer.Buffered()
		readBefore := recordGuard.totalRead
		bufBefore := buffer.Buffered()
		start := reader.InputOffset()
		fields, err := reader.Read()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			var parseErr *csv.ParseError
			if errors.As(err, &parseErr) {
				parseErr.StartLine += skippedLines
				parseErr.Line += skippedLines
			}
			return fmt.Errorf("CSV/TXT 第 %d 条记录解析失败：%w", record, err)
		}
		if reader.InputOffset()-start > int64(limit) {
			return fmt.Errorf("CSV/TXT 单条记录超过 %d MB 安全上限", maxTextLine>>20)
		}
		consumed := (recordGuard.totalRead - readBefore) + int64(bufBefore-buffer.Buffered())
		recordValidated := validateUTF8 && consumed <= int64(validatedBytes)
		if int64(validatedBytes) > consumed {
			validatedBytes -= int(consumed)
		} else {
			validatedBytes = 0
		}
		if trimPipe {
			for i, v := range fields {
				fields[i] = strings.TrimSpace(v)
			}
		}
		if validateUTF8 && !recordValidated {
			for col, field := range fields {
				if !utf8.ValidString(field) {
					return fmt.Errorf("第 %d 列含非法 UTF-8 字节；请检查原文件编码", col+1)
				}
			}
		}
		if err := trackStrings(fields); err != nil {
			return err
		}
		if onProgress != nil {
			onProgress()
		}
		record++
		consecutiveSlow++
		if consecutiveSlow >= 32 {
			skipFastProbe = 256
			consecutiveSlow = 0
		}
	}
}

func trimReportFields(fields [][]byte) {
	for i, field := range fields {
		fields[i] = bytes.TrimSpace(field)
	}
}

// A complete physical line is eligible only when its quoting is unambiguous.
// Ordinary fields borrow the input. Only doubled quotes need a decoded copy.
func splitQuotedCSVLine(line []byte, delimiter byte, fields [][]byte, scratch []byte) ([][]byte, []byte, bool) {
	for {
		if len(line) == 0 || line[0] != '"' {
			n := bytes.IndexByte(line, delimiter)
			if n < 0 {
				n = len(line)
			}
			field := line[:n]
			if bytes.IndexByte(field, '"') >= 0 {
				return fields, scratch, false
			}
			fields = append(fields, field)
			line = line[n:]
		} else {
			line = line[1:]
			start := len(scratch)
			for {
				q := bytes.IndexByte(line, '"')
				if q < 0 {
					return fields, scratch, false
				}
				chunk := line[:q]
				line = line[q+1:]
				if len(line) > 0 && line[0] == '"' {
					scratch = append(scratch, chunk...)
					scratch = append(scratch, '"')
					line = line[1:]
					continue
				}
				if len(line) > 0 && line[0] != delimiter {
					return fields, scratch, false
				}
				if len(scratch) > start {
					scratch = append(scratch, chunk...)
					chunk = scratch[start:]
				}
				fields = append(fields, chunk)
				break
			}
		}
		if len(line) == 0 {
			return fields, scratch, true
		}
		line = line[1:]
	}
}

type boundedRecordReader struct {
	r         io.Reader
	used      int
	limit     int
	totalRead int64
}

func (b *boundedRecordReader) Read(p []byte) (int, error) {
	if b.used > b.limit {
		return 0, fmt.Errorf("CSV/TXT 单条记录超过 %d MB 安全上限", maxTextLine>>20)
	}
	n, err := b.r.Read(p)
	b.used += n
	b.totalRead += int64(n)
	if b.used > b.limit {
		return 0, fmt.Errorf("CSV/TXT 单条记录超过 %d MB 安全上限", maxTextLine>>20)
	}
	return n, err
}

// The returned physical line is valid until the next read from br.
func readBoundedLineBytes(br *bufio.Reader, limit int) ([]byte, error) {
	var out []byte
	for {
		frag, err := br.ReadSlice('\n')
		if len(out)+len(frag) > limit {
			return nil, fmt.Errorf("文本单行超过 %d MB 安全上限", limit>>20)
		}
		if out == nil && err != bufio.ErrBufferFull {
			return frag, err
		}
		out = append(out, frag...)
		if err != bufio.ErrBufferFull {
			return out, err
		}
	}
}

func streamOracleFixed(src io.Reader, rule *fixedColumns, emit func([]string) error) error {
	if err := emit(rule.header); err != nil {
		return err
	}
	br := bufio.NewReaderSize(src, 256<<10)
	inData := false
	for {
		raw, err := readBoundedLineBytes(br, maxTextLine)
		line := string(raw)
		if len(line) > 0 {
			line = strings.TrimRight(line, "\r\n")
			trimmed := strings.TrimSpace(strings.ReplaceAll(line, "\f", ""))
			switch {
			case trimmed == "":
			case parseOracleRule(line) != nil:
				inData = true
			case sameFixedHeader(splitFixedLine(line, rule), rule.header):
				// A repeated page header.
			case strings.HasPrefix(trimmed, "SQL>"):
			case strings.HasSuffix(strings.ToLower(trimmed), "rows selected."):
			case strings.Contains(trimmed, "已选择") && strings.Contains(trimmed, "行"):
			case inData:
				fields := splitFixedLine(line, rule)
				if err := emit(fields); err != nil {
					return err
				}
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func sameFixedHeader(row, header []string) bool {
	if len(row) != len(header) {
		return false
	}
	for i := range row {
		if strings.TrimSpace(row[i]) != strings.TrimSpace(header[i]) {
			return false
		}
	}
	return true
}
