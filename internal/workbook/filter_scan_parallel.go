package workbook

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"excellens/internal/formats"
	"excellens/internal/rowindex"
)

var (
	parallelSortChunkByteCapOverride int64 // test hook; 0 uses QuerySortMemoryBytes/(maxInFlight*4)
	lazyCacheTargetMinBytes          int64 = 16 << 20
	errExternalCacheIntCorrupt             = errors.New("外部行缓存的整数编码损坏")
	errExternalCacheCellLenCorrupt         = errors.New("外部行缓存单元格长度损坏")
	errExternalCacheExtraBytes             = errors.New("外部行缓存存在多余字节")
)

func parallelSortChunkByteBudget(maxInFlight int) int64 {
	if parallelSortChunkByteCapOverride > 0 {
		return parallelSortChunkByteCapOverride
	}
	div := int64(max(1, maxInFlight) * 4)
	return max(int64(256<<10), formats.QuerySortMemoryBytes/div)
}

type filterChunkResult struct {
	chunkID      int
	startPos     int
	endPos       int
	processedEnd int // < endPos if worker hit chunkByteBudget; consumer drains remainder
	headers      []int
	matched      []int
	sortVals     []sortValue // flattened: len == len(matched) * len(keys)
	chunkDicts   []*chunkColumnDict
	err          error
}

type parallelFilterPlan struct {
	idx                *SheetIndex
	scanner            *filterScanner
	keys               []SortKey
	opts               FilterOptions
	hasSorter          bool
	maxRecord          int64
	chunkByteBudget    int64
	cacheRuleSlots     []int
	slotTextRules      [][]compiledFilterRule
	allRuleSlotsInDict bool
	uncachedSlotByCol  []int8
	recordErr          func(error)
	cancelWork         context.CancelFunc
}

func (p *parallelFilterPlan) recordRow(ws *filterWorkerState, rowKeys []sortValue, res *filterChunkResult, chunkBytes *int64, pos int, header, matched bool) bool {
	if header {
		if !p.hasSorter {
			res.matched = append(res.matched, pos)
		} else {
			res.headers = append(res.headers, pos)
		}
		return true
	}
	if !matched {
		return true
	}
	if !p.hasSorter {
		res.matched = append(res.matched, pos)
		return true
	}
	clear(rowKeys)
	var recBytes int64
	for k, slot := range p.scanner.sortSlots {
		if ws.exists[slot] {
			rowKeys[k] = makeSortValue(ws.cells[slot], p.keys[k].Mode)
		}
		recBytes += rowindex.SortValueBytes(rowKeys[k])
		if recBytes > p.maxRecord {
			err := errors.New("单行排序比较键过长，请减少排序列或缩小范围；此次排序未发布结果")
			res.err = err
			p.recordErr(err)
			p.cancelWork()
			return false
		}
	}
	res.matched = append(res.matched, pos)
	res.sortVals = append(res.sortVals, rowKeys...)
	*chunkBytes += recBytes + int64(len(p.keys))*64 + 8
	return true
}

func (p *parallelFilterPlan) scanDenseExternalChunk(
	workCtx context.Context,
	ws *filterWorkerState,
	rowKeys []sortValue,
	chunkDicts []*chunkColumnDict,
	cStart, cEnd int,
	res *filterChunkResult,
) {
	idx := p.idx
	scanner := p.scanner
	slotByCol := p.uncachedSlotByCol
	dStarts := ws.dStarts
	dEnds := ws.dEnds
	slotMatch := ws.slotMatch
	keys := p.keys
	kLen := len(keys)
	hasSorter := p.hasSorter
	allRuleSlotsInDict := p.allRuleSlotsInDict
	cacheRuleSlots := p.cacheRuleSlots
	headerRow := p.opts.HeaderRow
	chunkByteBudget := p.chunkByteBudget
	maxRecord := p.maxRecord
	sortSlots := scanner.sortSlots
	views := scanner.views
	columns := scanner.columns
	prepared := scanner.prepared
	maxNeeded := scanner.last
	checkHeader := headerRow > 0 && cStart < cEnd && idx.RowAt(cStart).Number <= headerRow
	var chunkBytes int64
	matchedOut := res.matched

	var ruleDicts []*chunkColumnDict
	if chunkDicts != nil && len(cacheRuleSlots) > 0 {
		ruleDicts = make([]*chunkColumnDict, len(cacheRuleSlots))
		for k, slot := range cacheRuleSlots {
			ruleDicts[k] = chunkDicts[slot]
		}
	}

	pos := cStart
	for pos < cEnd && res.err == nil {
		if hasSorter && len(matchedOut) > 0 && chunkBytes >= chunkByteBudget {
			res.processedEnd = pos
			break
		}
		if err := workCtx.Err(); err != nil {
			res.err = err
			break
		}
		_, firstOff, err := ws.stream.readRaw(pos)
		if err != nil {
			res.err = err
			p.recordErr(err)
			p.cancelWork()
			break
		}
		block := ws.stream.block
		bStart := ws.stream.start
		bEnd := ws.stream.end
		off := firstOff
		for {
			if hasSorter && len(matchedOut) > 0 && chunkBytes >= chunkByteBudget {
				res.processedEnd = pos
				break
			}
			rel := pos - cStart
			if rel&127 == 0 {
				if err := workCtx.Err(); err != nil {
					res.err = err
					break
				}
			}
			header := false
			if checkHeader {
				if off.Number <= headerRow {
					header = true
				} else {
					checkHeader = false
				}
			}
			data := block[off.Start-bStart : off.End-bStart]
			if len(data) < 3 || data[0] <= 0x80 || data[1] != 0x80 || data[2] != 0x04 {
				ws.stream.lastStart, ws.stream.hasLast = off.Start, true
				matched, err := ws.evalRow(pos, header, kLen > 0)
				if err != nil {
					res.err = err
					p.recordErr(err)
					p.cancelWork()
					break
				}
				res.matched = matchedOut
				ok := p.recordRow(ws, rowKeys, res, &chunkBytes, pos, header, matched)
				matchedOut = res.matched
				if !ok {
					break
				}
			} else {
				cols := int(data[0] & 0x7f)
				at := 3
				rem := len(data)
				var existsMask uint64
				var frameErr error
				extractEnd := min(cols, maxNeeded)
				if extractEnd > 0 {
					_ = slotByCol[extractEnd]
				}
				for col := 1; col <= extractEnd; col++ {
					if at >= rem {
						frameErr = io.ErrUnexpectedEOF
						break
					}
					var size int
					if b := data[at]; b < 0x80 {
						size = int(b)
						at++
					} else {
						v, n := binary.Uvarint(data[at:])
						if n <= 0 {
							frameErr = errExternalCacheIntCorrupt
							break
						}
						if v > maxExternalCell || v > uint64(rem-at-n) {
							frameErr = errExternalCacheCellLenCorrupt
							break
						}
						size = int(v)
						at += n
					}
					if size > rem-at {
						frameErr = errExternalCacheCellLenCorrupt
						break
					}
					if size > 0 {
						if slot := slotByCol[col]; slot >= 0 {
							dStarts[slot] = at
							dEnds[slot] = at + size
							existsMask |= uint64(1) << uint(slot)
						}
					}
					at += size
				}
				if frameErr == nil {
					for col := extractEnd + 1; col <= cols; col++ {
						if at >= rem {
							frameErr = io.ErrUnexpectedEOF
							break
						}
						var size int
						if b := data[at]; b < 0x80 {
							size = int(b)
							at++
						} else {
							v, n := binary.Uvarint(data[at:])
							if n <= 0 {
								frameErr = errExternalCacheIntCorrupt
								break
							}
							if v > maxExternalCell || v > uint64(rem-at-n) {
								frameErr = errExternalCacheCellLenCorrupt
								break
							}
							size = int(v)
							at += n
						}
						if size > rem-at {
							frameErr = errExternalCacheCellLenCorrupt
							break
						}
						at += size
					}
				}
				if frameErr == nil && at != rem {
					frameErr = errExternalCacheExtraBytes
				}
				if frameErr != nil {
					res.err = frameErr
					p.recordErr(frameErr)
					p.cancelWork()
					break
				}

				rowMatched := !header
				allDecided := allRuleSlotsInDict && len(ruleDicts) > 0
				for k, d := range ruleDicts {
					slot := cacheRuleSlots[k]
					if d == nil || d.aborted {
						slotMatch[slot] = 0
						allDecided = false
						continue
					}
					if (existsMask & (uint64(1) << uint(slot))) != 0 {
						raw := data[dStarts[slot]:dEnds[slot]]
						n := len(raw)
						h := (uint32(raw[0])*31 + uint32(raw[n>>1])*17 + uint32(raw[n-1])*13 + uint32(n)*7) & 255
						code := d.fastCache[h]
						if code != 0 && int(code) < len(d.dictionary) && d.dictionary[code] == string(raw) {
							d.codes[rel] = code
							d.kind[rel] = 2
							if int(code) < len(d.codePass) {
								if d.codePass[code] != 0 {
									slotMatch[slot] = 2
								} else {
									slotMatch[slot] = 1
									rowMatched = false
								}
								continue
							}
							slotMatch[slot] = 0
							allDecided = false
							continue
						}
						if pass, decided := d.writeTextBytesAndMatchSlow(pos, raw, h); decided {
							if pass {
								slotMatch[slot] = 2
							} else {
								slotMatch[slot] = 1
								rowMatched = false
							}
						} else {
							slotMatch[slot] = 0
							allDecided = false
						}
					} else {
						if len(d.codePass) > 0 {
							if d.codePass[0] != 0 {
								slotMatch[slot] = 2
							} else {
								slotMatch[slot] = 1
								rowMatched = false
							}
						} else {
							slotMatch[slot] = 0
							allDecided = false
						}
					}
				}

				if rowMatched && !allDecided {
					for _, rule := range prepared {
						slot := rule.slot
						if view := views[slot]; view != nil {
							c, ex := cacheCell(view, pos)
							if !matchCompiledFilter(c, ex, rule) {
								rowMatched = false
								break
							}
							continue
						}
						if chunkDicts != nil {
							if sm := slotMatch[slot]; sm != 0 {
								if sm == 1 {
									rowMatched = false
									break
								}
								continue
							}
						}
						var raw []byte
						ok := (existsMask & (uint64(1) << uint(slot))) != 0
						if ok {
							raw = data[dStarts[slot]:dEnds[slot]]
						}
						if !matchCompiledFilterBytes(raw, true, ok, rule) {
							rowMatched = false
							break
						}
					}
				}

				if header {
					if !hasSorter {
						matchedOut = append(matchedOut, pos)
					} else {
						res.headers = append(res.headers, pos)
					}
				} else if rowMatched {
					if !hasSorter {
						matchedOut = append(matchedOut, pos)
					} else {
						clear(rowKeys)
						var recBytes int64
						for k, slot := range sortSlots {
							if view := views[slot]; view != nil {
								c, ex := cacheCell(view, pos)
								if ex {
									rowKeys[k] = makeSortValue(c, keys[k].Mode)
								}
							} else if (existsMask & (uint64(1) << uint(slot))) != 0 {
								val := string(data[dStarts[slot]:dEnds[slot]])
								rowKeys[k] = makeSortValue(CellData{Col: columns[slot], Raw: val, Display: val, Type: "inlineStr"}, keys[k].Mode)
							}
							recBytes += rowindex.SortValueBytes(rowKeys[k])
							if recBytes > maxRecord {
								err := errors.New("单行排序比较键过长，请减少排序列或缩小范围；此次排序未发布结果")
								res.err = err
								p.recordErr(err)
								p.cancelWork()
								break
							}
						}
						if res.err != nil {
							break
						}
						matchedOut = append(matchedOut, pos)
						res.sortVals = append(res.sortVals, rowKeys...)
						chunkBytes += recBytes + int64(kLen)*64 + 8
					}
				}
			}
			ws.stream.lastStart, ws.stream.hasLast = off.Start, true
			pos++
			if pos >= cEnd {
				break
			}
			nextOff := idx.RowAt(pos)
			if nextOff.Start < bStart || nextOff.End > bEnd || nextOff.End <= nextOff.Start || nextOff.End-nextOff.Start > maxExternalRowBytes {
				break
			}
			off = nextOff
		}
		if res.processedEnd < cEnd {
			break
		}
	}
	res.matched = matchedOut
}

func (p *parallelFilterPlan) scanXLSXChunk(
	workCtx context.Context,
	ws *filterWorkerState,
	rowKeys []sortValue,
	cStart, cEnd int,
	res *filterChunkResult,
) {
	idx := p.idx
	nCols := len(p.scanner.columns)
	kLen := len(p.keys)
	checkHeader := p.opts.HeaderRow > 0 && cStart < cEnd && idx.RowAt(cStart).Number <= p.opts.HeaderRow
	var chunkBytes int64

	pos := cStart
	for pos < cEnd && res.err == nil {
		if p.hasSorter && len(res.matched) > 0 && chunkBytes >= p.chunkByteBudget {
			res.processedEnd = pos
			break
		}
		if err := workCtx.Err(); err != nil {
			res.err = err
			break
		}
		_, firstOff, err := ws.stream.readRaw(pos)
		if err != nil {
			res.err = err
			p.recordErr(err)
			p.cancelWork()
			break
		}
		block := ws.stream.block
		bStart := ws.stream.start
		bEnd := ws.stream.end
		off := firstOff
		for {
			if p.hasSorter && len(res.matched) > 0 && chunkBytes >= p.chunkByteBudget {
				res.processedEnd = pos
				break
			}
			if (pos-cStart)&63 == 0 {
				if err := workCtx.Err(); err != nil {
					res.err = err
					break
				}
			}
			header := false
			if checkHeader {
				if off.Number <= p.opts.HeaderRow {
					header = true
				} else {
					checkHeader = false
				}
			}
			if header && len(p.cacheRuleSlots) == 0 {
				if !p.recordRow(ws, rowKeys, res, &chunkBytes, pos, true, false) {
					break
				}
			} else {
				for i := 0; i < nCols; i++ {
					ws.exists[i] = false
					ws.hasCell[i] = false
					ws.sstIDs[i] = -1
					ws.slotMatch[i] = 0
				}
				rawRow := block[off.Start-bStart : off.End-bStart]
				matched, handled, evalErr := ws.evalFastXLSXRow(pos, header, kLen > 0, rawRow)
				if evalErr == nil && !handled {
					matched, evalErr = ws.evalGenericRow(pos, header, kLen > 0, rawRow, off)
				}
				if evalErr != nil {
					res.err = evalErr
					p.recordErr(evalErr)
					p.cancelWork()
					break
				}
				if !p.recordRow(ws, rowKeys, res, &chunkBytes, pos, header, matched) {
					break
				}
			}
			ws.stream.lastStart, ws.stream.hasLast = off.Start, true
			pos++
			if pos >= cEnd {
				break
			}
			nextOff := idx.RowAt(pos)
			if nextOff.Start < bStart || nextOff.End > bEnd || nextOff.End <= nextOff.Start || nextOff.End-nextOff.Start > maxExternalRowBytes {
				break
			}
			off = nextOff
		}
		if res.processedEnd < cEnd {
			break
		}
	}
}

func (p *parallelFilterPlan) scanGenericChunk(
	workCtx context.Context,
	ws *filterWorkerState,
	rowKeys []sortValue,
	cStart, cEnd int,
	res *filterChunkResult,
) {
	idx := p.idx
	kLen := len(p.keys)
	checkHeader := p.opts.HeaderRow > 0 && cStart < cEnd && idx.RowAt(cStart).Number <= p.opts.HeaderRow
	var chunkBytes int64

	for pos := cStart; pos < cEnd; pos++ {
		if p.hasSorter && len(res.matched) > 0 && chunkBytes >= p.chunkByteBudget {
			res.processedEnd = pos
			break
		}
		if (pos-cStart)&63 == 0 {
			if err := workCtx.Err(); err != nil {
				res.err = err
				break
			}
		}
		header := false
		if checkHeader {
			if idx.RowAt(pos).Number <= p.opts.HeaderRow {
				header = true
			} else {
				checkHeader = false
			}
		}
		matched, err := ws.evalRow(pos, header, kLen > 0)
		if err != nil {
			res.err = err
			p.recordErr(err)
			p.cancelWork()
			break
		}
		if !p.recordRow(ws, rowKeys, res, &chunkBytes, pos, header, matched) {
			break
		}
	}
}

func (p *parallelFilterPlan) drainPartialChunk(
	ctx context.Context,
	drainWS *filterWorkerState,
	drainKeys []sortValue,
	res *filterChunkResult,
	order *rowindex.RowOrderBuilder,
	sorter *rowindex.RowSorter,
) error {
	kLen := len(p.keys)
	var drainDicts []*chunkColumnDict
	if len(p.cacheRuleSlots) > 0 && len(res.chunkDicts) == len(p.cacheRuleSlots) {
		drainDicts = make([]*chunkColumnDict, len(p.scanner.columns))
		for k, slot := range p.cacheRuleSlots {
			drainDicts[slot] = res.chunkDicts[k]
		}
	}
	drainWS.chunkDicts = drainDicts
	defer func() {
		drainWS.chunkDicts = nil
		for _, d := range res.chunkDicts {
			d.finishWorkerScratch()
		}
	}()

	for pos := res.processedEnd; pos < res.endPos; pos++ {
		if (pos-res.processedEnd)&63 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		header := p.opts.HeaderRow > 0 && p.idx.RowAt(pos).Number <= p.opts.HeaderRow
		matched, err := drainWS.evalRow(pos, header, kLen > 0)
		if err != nil {
			return err
		}
		if header {
			if err := order.Add(ctx, pos); err != nil {
				return err
			}
			continue
		}
		if !matched {
			continue
		}
		if sorter == nil {
			if err := order.Add(ctx, pos); err != nil {
				return err
			}
			continue
		}
		clear(drainKeys)
		var recBytes int64
		for k, slot := range p.scanner.sortSlots {
			if drainWS.exists[slot] {
				drainKeys[k] = makeSortValue(drainWS.cells[slot], p.keys[k].Mode)
			}
			recBytes += rowindex.SortValueBytes(drainKeys[k])
			if recBytes > p.maxRecord {
				return errors.New("单行排序比较键过长，请减少排序列或缩小范围；此次排序未发布结果")
			}
		}
		if err := sorter.Add(ctx, pos, drainKeys); err != nil {
			return err
		}
	}
	return nil
}

func (w *Workbook) filterRowOrderParallel(
	ctx context.Context,
	idx *SheetIndex,
	scanner *filterScanner,
	keys []SortKey,
	opts FilterOptions,
	order *rowindex.RowOrderBuilder,
	sorter *rowindex.RowSorter,
	progress func(int, int),
) error {
	total := idx.RowCount()
	workers := min(runtime.GOMAXPROCS(0), 6)
	if workers < 2 {
		workers = 2
	}
	chunkSize := 16384
	if sorter != nil && len(scanner.prepared) == 0 {
		chunkSize = 4096
	} else if total >= 256*1024 {
		chunkSize = 32768
	}
	if total < workers*chunkSize {
		chunkSize = max(4096, (total+workers-1)/workers)
	}
	numChunks := (total + chunkSize - 1) / chunkSize
	if workers > numChunks {
		workers = numChunks
	}
	maxInFlight := min(numChunks, workers*2)
	var chunkByteBudget int64
	if sorter != nil {
		chunkByteBudget = parallelSortChunkByteBudget(maxInFlight)
	}

	// Build low-cardinality dictionary caches ONLY for uncached filter columns
	// (never for high-cardinality sort-only columns).
	var cacheRuleSlots []int
	if total >= 1024 && len(scanner.ruleSlots) > 0 {
		for _, slot := range scanner.ruleSlots {
			if scanner.views[slot] == nil {
				cacheRuleSlots = append(cacheRuleSlots, slot)
			}
		}
		if len(cacheRuleSlots) > 4 || estimatedColumnBytes(total)*int64(len(cacheRuleSlots)) > columnCacheBudget/2 {
			cacheRuleSlots = nil
		}
	}
	// Group compiled rules by slot so each chunkColumnDict evaluates each unique
	// text value once per chunk instead of once per row.
	var slotTextRules [][]compiledFilterRule
	allRuleSlotsInDict := false
	if len(cacheRuleSlots) > 0 {
		slotTextRules = make([][]compiledFilterRule, len(scanner.columns))
		for _, rule := range scanner.prepared {
			slotTextRules[rule.slot] = append(slotTextRules[rule.slot], rule)
		}
		allRuleSlotsInDict = len(cacheRuleSlots) == len(scanner.ruleSlots)
	}
	var allChunkDicts [][]*chunkColumnDict
	var cacheTargets []atomic.Pointer[cachedColumn]
	var slotAborted []atomic.Bool
	lazyCacheTargets := estimatedColumnBytes(total) >= lazyCacheTargetMinBytes && numChunks > 1
	if len(cacheRuleSlots) > 0 {
		allChunkDicts = make([][]*chunkColumnDict, len(cacheRuleSlots))
		cacheTargets = make([]atomic.Pointer[cachedColumn], len(scanner.columns))
		slotAborted = make([]atomic.Bool, len(scanner.columns))
		for k, slot := range cacheRuleSlots {
			allChunkDicts[k] = make([]*chunkColumnDict, numChunks)
			if !lazyCacheTargets {
				cacheTargets[slot].Store(&cachedColumn{
					codes: make([]uint32, total), kind: make([]byte, total),
					dictionary: []string{""}, bytes: estimatedColumnBytes(total) + 80,
				})
			}
		}
	}

	// Precompute compact column->slot lookup for dense ELNROW03 block walking.
	var uncachedSlotByCol []int8
	if scanner.isExternal && !scanner.cached && scanner.last >= 0 && scanner.last < 256 && len(scanner.columns) <= 64 {
		uncachedSlotByCol = make([]int8, scanner.last+1)
		for i := range uncachedSlotByCol {
			uncachedSlotByCol[i] = -1
		}
		for slot, col := range scanner.columns {
			if scanner.views[slot] == nil {
				uncachedSlotByCol[col] = int8(slot)
			}
		}
	}

	workCtx, cancelWork := context.WithCancel(ctx)
	consumerDone := make(chan struct{})
	var (
		errMu          sync.Mutex
		firstWorkerErr error
	)
	recordWorkerErr := func(err error) {
		if err == nil {
			return
		}
		errMu.Lock()
		if firstWorkerErr == nil {
			firstWorkerErr = err
		}
		errMu.Unlock()
	}
	getWorkerErr := func() error {
		errMu.Lock()
		err := firstWorkerErr
		errMu.Unlock()
		return err
	}

	jobs := make(chan int, maxInFlight)
	results := make(chan filterChunkResult, maxInFlight)
	for id := 0; id < maxInFlight; id++ {
		jobs <- id
	}
	nextDispatch := maxInFlight
	if nextDispatch >= numChunks {
		close(jobs)
	}

	kLen := len(keys)
	var maxRecord int64
	if sorter != nil {
		maxRecord = sorter.MaxRecord()
	}

	plan := parallelFilterPlan{
		idx:                idx,
		scanner:            scanner,
		keys:               keys,
		opts:               opts,
		hasSorter:          sorter != nil,
		maxRecord:          maxRecord,
		chunkByteBudget:    chunkByteBudget,
		cacheRuleSlots:     cacheRuleSlots,
		slotTextRules:      slotTextRules,
		allRuleSlotsInDict: allRuleSlotsInDict,
		uncachedSlotByCol:  uncachedSlotByCol,
		recordErr:          recordWorkerErr,
		cancelWork:         cancelWork,
	}

	var wg sync.WaitGroup
	for wIdx := 0; wIdx < workers; wIdx++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			wf, openErr := os.Open(idx.XMLPath)
			if openErr == nil {
				defer func() { _ = wf.Close() }()
			}
			var ws *filterWorkerState
			if openErr == nil {
				ws = newFilterWorkerState(scanner, wf, 0, nil, nil)
				defer ws.release()
			}
			var rowKeys []sortValue
			if kLen > 0 {
				rowKeys = make([]sortValue, kLen)
			}
			for {
				var chunkID int
				var ok bool
				select {
				case <-workCtx.Done():
					return
				case chunkID, ok = <-jobs:
					if !ok {
						return
					}
				}
				cStart := chunkID * chunkSize
				cEnd := min(cStart+chunkSize, total)
				res := filterChunkResult{chunkID: chunkID, startPos: cStart, endPos: cEnd, processedEnd: cEnd}
				if openErr != nil {
					res.err = openErr
					recordWorkerErr(openErr)
					cancelWork()
				} else {
					var shardMaxEnd int64
					if cEnd > cStart {
						lastOff := idx.RowAt(cEnd - 1)
						if lastOff.End > 0 && lastOff.End <= idx.XMLSize {
							shardMaxEnd = lastOff.End
						}
					}
					ws.stream.maxEnd = shardMaxEnd
					var chunkDicts []*chunkColumnDict
					if len(cacheRuleSlots) > 0 {
						chunkDicts = make([]*chunkColumnDict, len(scanner.columns))
						for _, slot := range cacheRuleSlots {
							chunkDicts[slot] = newChunkColumnDictWithAbort(cStart, cEnd, slotTextRules[slot], cacheTargets[slot].Load(), &slotAborted[slot])
						}
					}
					ws.chunkDicts = chunkDicts
					clear(ws.slotMatch)

					if len(uncachedSlotByCol) > 0 {
						plan.scanDenseExternalChunk(workCtx, ws, rowKeys, chunkDicts, cStart, cEnd, &res)
					} else if !scanner.isExternal && !scanner.isODS && !scanner.cached && len(cacheRuleSlots) == len(scanner.ruleSlots) {
						plan.scanXLSXChunk(workCtx, ws, rowKeys, cStart, cEnd, &res)
					} else {
						plan.scanGenericChunk(workCtx, ws, rowKeys, cStart, cEnd, &res)
					}

					ws.chunkDicts = nil
					if res.err == nil && len(cacheRuleSlots) > 0 {
						res.chunkDicts = make([]*chunkColumnDict, len(cacheRuleSlots))
						for k, slot := range cacheRuleSlots {
							d := chunkDicts[slot]
							if res.processedEnd == cEnd {
								d.finishWorkerScratch()
							}
							res.chunkDicts[k] = d
						}
					}
				}
				select {
				case results <- res:
				case <-consumerDone:
					return
				}
				if res.err != nil {
					return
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
	defer func() {
		cancelWork()
		close(consumerDone)
		<-workersDone
	}()

	var (
		drainFile *os.File
		drainWS   *filterWorkerState
		drainKeys []sortValue
	)
	defer func() {
		if drainWS != nil {
			drainWS.release()
		}
		if drainFile != nil {
			_ = drainFile.Close()
		}
	}()

	pending := make(map[int]filterChunkResult, maxInFlight)
	lastReport := time.Now()
	for expect := 0; expect < numChunks; expect++ {
		var res filterChunkResult
		gotChunk := false
		for !gotChunk {
			if r, ok := pending[expect]; ok {
				delete(pending, expect)
				res = r
				gotChunk = true
				break
			}
			select {
			case r, ok := <-results:
				if !ok {
					if err := ctx.Err(); err != nil {
						return err
					}
					if err := getWorkerErr(); err != nil {
						return err
					}
					return errors.New("并行筛选提前中断")
				}
				pending[r.chunkID] = r
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if nextDispatch < numChunks && res.err == nil {
			select {
			case jobs <- nextDispatch:
				nextDispatch++
				if nextDispatch >= numChunks {
					close(jobs)
				}
			case <-workCtx.Done():
			}
		}
		if res.err != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
			if errors.Is(res.err, context.Canceled) {
				if err := getWorkerErr(); err != nil {
					return err
				}
			}
			return res.err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(res.headers) > 0 {
			if err := order.AddBatchContext(ctx, res.headers); err != nil {
				return err
			}
		}
		if sorter == nil {
			if len(res.matched) > 0 {
				if err := order.AddBatchContext(ctx, res.matched); err != nil {
					return err
				}
			}
		} else {
			for i, pos := range res.matched {
				if err := sorter.Add(ctx, pos, res.sortVals[i*kLen:(i+1)*kLen]); err != nil {
					return err
				}
			}
			res.sortVals = nil
			res.matched = nil
		}

		// If worker hit chunkByteBudget, drain remaining [processedEnd, endPos) directly
		// into sorter/order with O(1) memory while keeping chunkDicts complete.
		if res.processedEnd < res.endPos {
			if drainWS == nil {
				var err error
				drainFile, err = os.Open(idx.XMLPath)
				if err != nil {
					return err
				}
				drainWS = newFilterWorkerState(scanner, drainFile, 0, nil, nil)
				if kLen > 0 {
					drainKeys = make([]sortValue, kLen)
				}
			}
			if err := plan.drainPartialChunk(ctx, drainWS, drainKeys, &res, order, sorter); err != nil {
				return err
			}
		}

		for k, slot := range cacheRuleSlots {
			if k < len(res.chunkDicts) {
				d := res.chunkDicts[k]
				allChunkDicts[k][expect] = d
				if lazyCacheTargets && expect == 0 && d != nil && !d.aborted && !slotAborted[slot].Load() {
					target := &cachedColumn{
						codes: make([]uint32, total), kind: make([]byte, total),
						dictionary: []string{""}, bytes: estimatedColumnBytes(total) + 80,
					}
					cacheTargets[slot].Store(target)
				}
			}
		}
		if progress != nil && (res.endPos == total || time.Since(lastReport) >= 250*time.Millisecond) {
			progress(res.endPos, total)
			lastReport = time.Now()
		}
	}

	// Publish low-cardinality filter column caches after complete uncancelled scan.
	if err := ctx.Err(); err != nil {
		return err
	}
	for k, slot := range cacheRuleSlots {
		if merged := mergeChunkColumnDicts(cacheTargets[slot].Load(), allChunkDicts[k]); merged != nil {
			w.cacheColumn(idx, scanner.columns[slot], merged)
		}
	}
	return nil
}
