package workbook

import (
	"context"
	"errors"
	"math/bits"
	"os"
	"runtime"
	"sync"
	"time"

	"excellens/internal/rowindex"
)

var parallelDictSortChunkRows = 4096

func (w *Workbook) filterDictSortParallel(
	ctx context.Context,
	idx *SheetIndex,
	scanner *filterScanner,
	filters []dictionaryFilter,
	keys []SortKey,
	opts FilterOptions,
	order *rowindex.RowOrderBuilder,
	sorter *rowindex.RowSorter,
	progress func(int, int),
) error {
	total := idx.RowCount()
	matched := make([]int, 0, min(total, 1024))
	pos := 0
	if opts.HeaderRow > 0 {
		var hdrBuf [256]int
		hdrBatch := hdrBuf[:0]
		for pos < total {
			if pos&4095 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			if idx.RowAt(pos).Number > opts.HeaderRow {
				break
			}
			hdrBatch = append(hdrBatch, pos)
			if len(hdrBatch) == len(hdrBuf) {
				if err := order.AddBatchContext(ctx, hdrBatch); err != nil {
					return err
				}
				hdrBatch = hdrBatch[:0]
			}
			pos++
		}
		if len(hdrBatch) > 0 {
			if err := order.AddBatchContext(ctx, hdrBatch); err != nil {
				return err
			}
		}
	}
	blocks := 0
	for blockStart := pos; blockStart < total; blockStart += 64 {
		if blocks&63 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		blocks++
		mask := dictionaryBlockMask(filters, blockStart, min(blockStart+64, total))
		if mask == 0 {
			continue
		}
		for mask != 0 {
			bit := bits.TrailingZeros64(mask)
			mask &= mask - 1
			matched = append(matched, blockStart+bit)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(matched) == 0 {
		if progress != nil {
			progress(total, total)
		}
		return nil
	}
	kLen := len(keys)
	if len(matched) < 512 {
		rowKeys := make([]sortValue, kLen)
		for _, pos := range matched {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := scanner.readSortSlots(pos); err != nil {
				return err
			}
			if err := addFilterSortRecord(ctx, sorter, scanner, keys, rowKeys, pos); err != nil {
				return err
			}
		}
		clear(rowKeys)
		if progress != nil {
			progress(total, total)
		}
		return nil
	}

	workers := min(runtime.GOMAXPROCS(0), 6, (len(matched)+255)/256)
	if workers < 2 {
		workers = 2
	}
	chunkLen := max(256, parallelDictSortChunkRows)
	if len(matched) < workers*chunkLen {
		chunkLen = max(256, (len(matched)+workers-1)/workers)
	}
	numChunks := (len(matched) + chunkLen - 1) / chunkLen
	if workers > numChunks {
		workers = numChunks
	}
	maxInFlight := min(numChunks, workers*2)
	chunkByteBudget := parallelSortChunkByteBudget(maxInFlight)

	type sortFetchChunk struct {
		chunkID   int
		doneCount int // < len(positions) if chunkByteBudget hit; consumer drains remainder
		vals      []sortValue
		err       error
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
	results := make(chan sortFetchChunk, maxInFlight)
	for id := 0; id < maxInFlight; id++ {
		jobs <- id
	}
	nextDispatch := maxInFlight
	if nextDispatch >= numChunks {
		close(jobs)
	}

	maxRecord := sorter.MaxRecord()
	var wg sync.WaitGroup
	for wIdx := 0; wIdx < workers; wIdx++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			wf, openErr := os.Open(idx.XMLPath)
			if openErr == nil {
				defer func() { _ = wf.Close() }()
			}
			var rs indexedStream
			if openErr == nil {
				rs = indexedStream{f: wf, idx: idx, sequential: false}
				defer rs.release()
			}
			decoded := make([]CellData, 0, len(scanner.missingSortMap))
			cells := make([]CellData, len(scanner.columns))
			exists := make([]bool, len(scanner.columns))
			rowKeys := make([]sortValue, kLen)
			readOpts := RowReadOptions{
				FormatValue: scanner.sortNeedsFormat,
				OmitRef:     true,
				colFilter:   &scanner.missingSortFilter,
				cellScratch: &decoded,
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
				cStart := chunkID * chunkLen
				cEnd := min(cStart+chunkLen, len(matched))
				positions := matched[cStart:cEnd]
				res := sortFetchChunk{chunkID: chunkID, doneCount: len(positions)}
				if openErr != nil {
					res.err = openErr
					recordWorkerErr(openErr)
					cancelWork()
				} else {
					var shardMaxEnd int64
					useSeq := false
					if len(positions) > 0 {
						firstOff := idx.RowAt(positions[0])
						lastOff := idx.RowAt(positions[len(positions)-1])
						if lastOff.End > 0 && lastOff.End <= idx.XMLSize {
							shardMaxEnd = lastOff.End
						}
						if len(positions) >= 8 && lastOff.End > firstOff.Start {
							avgStride := (lastOff.End - firstOff.Start) / int64(len(positions))
							useSeq = avgStride <= indexedReadAhead/4
						}
					}
					rs.maxEnd = shardMaxEnd
					rs.sequential = useSeq
					initRows := len(positions)
					if estMax := int(chunkByteBudget / max(int64(64), int64(kLen)*64)); estMax < initRows {
						initRows = max(1, estMax)
					}
					vals := make([]sortValue, 0, initRows*kLen)
					var chunkBytes int64
					for i, pos := range positions {
						if i > 0 && chunkBytes >= chunkByteBudget {
							res.doneCount = i
							break
						}
						if i&63 == 0 {
							if err := workCtx.Err(); err != nil {
								res.err = err
								break
							}
						}
						for _, slot := range scanner.sortSlots {
							if view := scanner.views[slot]; view != nil {
								cells[slot], exists[slot] = cacheCell(view, pos)
							} else {
								exists[slot] = false
							}
						}
						row, err := rs.readWithOptions(w, pos, scanner.sortFirst, scanner.sortLast, nil, readOpts)
						if err != nil {
							res.err = err
							recordWorkerErr(err)
							cancelWork()
							break
						}
						for _, cell := range row.Cells {
							if slot := scanner.slotOf(cell.Col); slot >= 0 && scanner.views[slot] == nil {
								cells[slot], exists[slot] = cell, true
							}
						}
						clear(decoded[:min(len(row.Cells), cap(decoded))])
						clear(rowKeys)
						var recBytes int64
						for k, slot := range scanner.sortSlots {
							if exists[slot] {
								rowKeys[k] = makeSortValue(cells[slot], keys[k].Mode)
							}
							recBytes += rowindex.SortValueBytes(rowKeys[k])
							if recBytes > maxRecord {
								err := errors.New("单行排序比较键过长，请减少排序列或缩小范围；此次排序未发布结果")
								res.err = err
								recordWorkerErr(err)
								cancelWork()
								break
							}
						}
						if res.err != nil {
							break
						}
						vals = append(vals, rowKeys...)
						chunkBytes += recBytes + int64(kLen)*64
					}
					if res.err == nil {
						res.vals = vals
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

	var drainKeys []sortValue
	pending := make(map[int]sortFetchChunk, maxInFlight)
	lastReport := time.Now()
	for expect := 0; expect < numChunks; expect++ {
		var res sortFetchChunk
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
					return errors.New("并行排序键值读取提前中断")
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
		cStart := expect * chunkLen
		cEnd := min(cStart+chunkLen, len(matched))
		positions := matched[cStart:cEnd]
		vals := res.vals
		for i := 0; i < res.doneCount; i++ {
			if err := sorter.Add(ctx, positions[i], vals[i*kLen:(i+1)*kLen]); err != nil {
				return err
			}
		}
		res.vals = nil
		if res.doneCount < len(positions) {
			if drainKeys == nil {
				drainKeys = make([]sortValue, kLen)
			}
			for i := res.doneCount; i < len(positions); i++ {
				if err := ctx.Err(); err != nil {
					return err
				}
				pos := positions[i]
				if err := scanner.readSortSlots(pos); err != nil {
					return err
				}
				if err := addFilterSortRecord(ctx, sorter, scanner, keys, drainKeys, pos); err != nil {
					return err
				}
			}
		}
		if progress != nil && (expect == numChunks-1 || time.Since(lastReport) >= 250*time.Millisecond) {
			donePos := total
			if expect < numChunks-1 && len(positions) > 0 {
				donePos = positions[len(positions)-1] + 1
			}
			progress(donePos, total)
			lastReport = time.Now()
		}
	}
	if progress != nil {
		progress(total, total)
	}
	return nil
}
