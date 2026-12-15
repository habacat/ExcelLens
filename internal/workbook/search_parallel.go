package workbook

import (
	"context"
	"errors"
	"os"
	"runtime"
	"sync"
	"time"

	"excellens/internal/formats"
)

// A large row is retried by the ordered serial scanner at its original
// position. No worker queues a partial row, and no checkpoint crosses it.
var errSerialSearchRow = errors.New("retry large search row serially")

func searchHitBytes(h SearchResult) int {
	return 112 + len(h.Sheet) + len(h.Ref) + len(h.Value) + len(h.Formula)
}

// Keep row-local candidates bounded before they enter a worker batch. XML
// shared strings and formatting can expand far beyond the encoded row length.
// Serial full searches retain one complete source row for parser fallback.
type searchRowHits struct {
	hits              []SearchResult
	maxBytes, maxHits int
	size              int
	overflow          bool
}

func (b *searchRowHits) reset() {
	clear(b.hits)
	b.hits = b.hits[:0]
	b.size, b.overflow = 0, false
}

func (b *searchRowHits) add(h SearchResult) {
	if b.overflow || (b.maxHits > 0 && len(b.hits) >= b.maxHits) {
		return
	}
	if b.maxBytes > 0 {
		b.size += searchHitBytes(h)
		if b.size > b.maxBytes {
			b.overflow = true
			return
		}
	}
	b.hits = append(b.hits, h)
}

func serialRowHits(stream *searchStream, limit int) searchRowHits {
	if stream != nil {
		return searchRowHits{}
	}
	return searchRowHits{maxBytes: formats.QuickSearchBytes, maxHits: limit}
}

// The worker has already measured every candidate before retaining it.
type searchBatchRow func(pos int, row []SearchResult, weight int) bool

type searchChunkHit struct {
	pos int
	hit SearchResult
}

type searchChunkResult struct {
	final    bool
	startPos int
	endPos   int
	hits     []searchChunkHit
	err      error
	errPos   int
}

// runParallelSearchChunks partitions [start, total) into contiguous row chunks
// processed by up to min(GOMAXPROCS, 6) workers. Each worker opens its own
// read-only *os.File handle (avoiding Windows ReadAt serialization) and closes
// it before returning. Results are merged in strict ascending (row, col) order
// so matches, truncation cursors, checkpoints and streaming callbacks are 100%
// identical to the serial scanner.
func runParallelSearchChunks(
	ctx context.Context,
	xmlPath string,
	total, start, limit int,
	state SearchCheckpoint,
	save SearchCheckpointSave,
	progress func(int, int, []SearchResult),
	stream *searchStream,
	budget *searchHitBudget,
	progressInterval time.Duration,
	scanChunk func(workCtx context.Context, workerFile *os.File, startPos, endPos int, addRow searchBatchRow) searchChunkResult,
) (SearchCheckpoint, error) {
	remaining := total - start
	workers := min(runtime.GOMAXPROCS(0), 6)
	if workers < 2 {
		workers = 2
	}
	chunkSize := 16384
	if remaining < workers*chunkSize {
		chunkSize = max(4096, (remaining+workers-1)/workers)
	}
	numChunks := (remaining + chunkSize - 1) / chunkSize
	if workers > numChunks {
		workers = numChunks
	}
	// Allow one prefetched batch per worker. Sparse scans can start the next
	// chunk while earlier lanes finish; dense scans buffer at most one queued
	// and one in-progress batch per worker, each ending at a row boundary.
	// Ownership moves from the worker to the ordered consumer on send. Only
	// consumed slices go back to this search's pool, with all strings cleared.
	// A single unusually wide row must not set the retained size for later hits.
	recycled := make(chan []searchChunkHit, workers*2)
	recycle := func(hits []searchChunkHit) {
		if cap(hits) < 32 || cap(hits) > 4096 {
			return
		}
		clear(hits)
		select {
		case recycled <- hits[:0]:
		default:
		}
	}
	hitLimit := limit - len(state.Matches)
	workCtx, cancelWork := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer func() {
		cancelWork()
		wg.Wait()
	}()
	lanes := make([]chan searchChunkResult, workers)
	for lane := range workers {
		out := make(chan searchChunkResult, 1)
		lanes[lane] = out
		wg.Add(1)
		go func() {
			defer wg.Done()
			wf, openErr := os.Open(xmlPath)
			if openErr == nil {
				defer wf.Close()
			}
			for id := lane; id < numChunks && workCtx.Err() == nil; id += workers {
				cStart := start + id*chunkSize
				cEnd := min(cStart+chunkSize, total)
				next := cStart
				var hits []searchChunkHit
				size, count := 0, 0
				send := func(res searchChunkResult) bool {
					res.startPos, res.hits = next, hits
					select {
					case out <- res:
						next, hits, size = res.endPos, nil, 0
						return true
					case <-workCtx.Done():
						return false
					}
				}
				retry := -1
				addRow := func(pos int, row []SearchResult, weight int) bool {
					if stream == nil {
						row = row[:min(len(row), hitLimit-count)]
					}
					if weight > formats.SearchBatchBytes {
						retry = pos
						return false
					}
					if size+weight > formats.SearchBatchBytes && !send(searchChunkResult{endPos: pos}) {
						return false
					}
					if hits == nil {
						select {
						case hits = <-recycled:
						default:
						}
					}
					for _, hit := range row {
						hits = append(hits, searchChunkHit{pos: pos, hit: hit})
					}
					size += weight
					count += len(row)
					return stream != nil || count < hitLimit
				}
				res := searchChunkResult{err: openErr, errPos: cStart}
				if openErr == nil {
					res = scanChunk(workCtx, wf, cStart, cEnd, addRow)
				}
				if retry >= 0 {
					res.err, res.errPos = errSerialSearchRow, retry
				}
				res.endPos, res.final = cEnd, true
				if !send(res) || res.err != nil {
					return
				}
			}
		}()
	}

	matches := state.Matches
	lastProgress := time.Now()

	advanceCheckpoints := func(upToPos int) error {
		if save == nil {
			state.Next = upToPos
			state.Matches = matches
			state.Complete = state.Next == total
			return nil
		}
		for state.Next < upToPos {
			cp := ((state.Next / formats.CheckpointSearchRows) + 1) * formats.CheckpointSearchRows
			if cp <= upToPos {
				state.Next = cp
				state.Matches = matches
				state.Complete = state.Next == total
				if err := saveSearchCheckpoint(state, save, state.Complete, nil); err != nil {
					return err
				}
			} else {
				state.Next = upToPos
				state.Matches = matches
				state.Complete = state.Next == total
				break
			}
		}
		return nil
	}

	for expect := 0; expect < numChunks; {
		var res searchChunkResult
		select {
		case res = <-lanes[expect%workers]:
		case <-ctx.Done():
			return state, ctx.Err()
		}
		if res.final {
			expect++
		}
		if err := ctx.Err(); err != nil {
			return state, err
		}

		if stream != nil {
			hitIdx := 0
			endLimit := res.endPos
			if res.err != nil {
				endLimit = res.errPos
			}
			for pos := res.startPos; pos < endLimit; pos++ {
				if stream.checkpointsOnly {
					// Jump over empty rows, stopping at the next checkpoint or hit.
					boundary := (pos/formats.CheckpointSearchRows+1)*formats.CheckpointSearchRows - 1
					if hitIdx < len(res.hits) {
						boundary = min(boundary, res.hits[hitIdx].pos)
					}
					pos = min(endLimit-1, boundary)
				}
				if pos&63 == 0 || stream.checkpointsOnly {
					if err := ctx.Err(); err != nil {
						return state, err
					}
				}
				for hitIdx < len(res.hits) && res.hits[hitIdx].pos == pos {
					if err := budget.collect(&matches, res.hits[hitIdx].hit); err != nil {
						return state, err
					}
					hitIdx++
				}
				state.Next, state.Matches, state.Complete = pos+1, matches, pos+1 == total
				if err := stream.advance(state.Next, state.Complete); err != nil {
					return state, err
				}
			}
			recycle(res.hits)
			if res.err != nil {
				return state, res.err
			}
			if progress != nil && (res.endPos == total || time.Since(lastProgress) > progressInterval) {
				progress(res.endPos, total, matches)
				lastProgress = time.Now()
			}
			continue
		}

		for _, h := range res.hits {
			if h.pos > state.Next {
				if err := advanceCheckpoints(h.pos); err != nil {
					return state, err
				}
			}
			if err := budget.collect(&matches, h.hit); err != nil {
				return state, err
			}
			if len(matches) >= limit {
				state.Matches, state.Complete, state.Truncated = matches, true, true
				if err := saveSearchCheckpoint(state, save, true, nil); err != nil {
					return state, err
				}
				if progress != nil {
					progress(h.pos+1, total, matches)
				}
				return state, nil
			}
		}
		recycle(res.hits)
		if res.err != nil {
			if res.errPos > state.Next {
				if err := advanceCheckpoints(res.errPos); err != nil {
					return state, err
				}
			}
			return state, res.err
		}
		if res.endPos > state.Next {
			if err := advanceCheckpoints(res.endPos); err != nil {
				return state, err
			}
		}
		if res.endPos > res.startPos && state.Complete && save != nil && state.Next%formats.CheckpointSearchRows != 0 {
			if err := saveSearchCheckpoint(state, save, true, nil); err != nil {
				return state, err
			}
		}
		if progress != nil && (res.endPos == total || time.Since(lastProgress) > progressInterval) {
			progress(res.endPos, total, matches)
			lastProgress = time.Now()
		}
	}
	return state, nil
}
