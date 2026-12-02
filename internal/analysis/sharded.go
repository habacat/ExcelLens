package analysis

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// SlotRecord carries one source row in dense slot order matching the
// neededFields slice passed to ShardScanner. Callers may reuse the Values
// slice across successive visit callbacks without copying.
type SlotRecord struct {
	Number   int
	Values   []Value
	Sequence int64
	Origin   *SourceOrigin
}

// ShardScanner scans shard shardIndex of shardCount (0 <= shardIndex < shardCount).
// Shards must partition the source in strictly ascending source-row order
// (every row in shard s precedes every row in shard s+1) so deterministic
// ordered merging produces bit-for-bit identical results to serial Run.
type ShardScanner func(ctx context.Context, shardIndex, shardCount int, neededFields []string, visit func(SlotRecord) error) error

// QueryNeededFields validates q against fields and returns the sorted unique
// original source field IDs needed to evaluate q, along with whether any
// date/time filter or transform reads Value.Display. For tree layouts, pass
// the expanded parent path (empty for the root level) so unexpanded descendant
// row dimensions are omitted.
func QueryNeededFields(q Query, fields []Field, path ...string) (needed []string, needsDisplay bool, err error) {
	if err := Validate(q, fields); err != nil {
		return nil, false, err
	}
	readQuery := q
	if q.Layout == "tree" {
		if err := ValidateTreePath(q, path); err != nil {
			return nil, false, err
		}
		readQuery.Rows = q.Rows[:len(path)+1]
	}
	prepared, err := compileQueryFilters(q)
	if err != nil {
		return nil, false, err
	}
	return required(readQuery), prepared.needsDisplay() || transformsNeedDisplay(q.Transforms), nil
}

// RunSharded executes q using slot-indexed zero-map row scanning across
// shardCount parallel shards, deterministically merging shards in ascending
// shard order to match serial Run bit-for-bit.
func RunSharded(ctx context.Context, q Query, fields []Field, shardCount int, scanShard ShardScanner, progress func(int64)) (Result, error) {
	if q.Layout == "tree" {
		return RunTreeLevelSharded(ctx, q, fields, nil, shardCount, scanShard, progress)
	}
	return runLevelSharded(ctx, q, fields, q.Rows, nil, shardCount, scanShard, progress)
}

// RunTreeLevelSharded executes a single tree-layout pivot level across
// shardCount parallel shards with deterministic ordered merging.
func RunTreeLevelSharded(ctx context.Context, q Query, fields []Field, path []string, shardCount int, scanShard ShardScanner, progress func(int64)) (Result, error) {
	if err := ValidateTreePath(q, path); err != nil {
		return Result{}, err
	}
	result, err := runLevelSharded(ctx, q, fields, q.Rows[:len(path)+1], path, shardCount, scanShard, progress)
	if err != nil {
		return Result{}, err
	}
	result.Tree = &TreeLevel{Path: append([]string{}, path...), Levels: len(q.Rows), HasChildren: len(path)+1 < len(q.Rows)}
	return result, nil
}

type shardState struct {
	groups               *groupTable
	seenCols             map[string]struct{}
	hasDefaultCol        bool
	scanned              int64
	included             int64
	invalidNumbers       int64
	invalidConversions   int64
	missingFormulaCaches int64
	issues               []Issue
	issuesTruncated      bool
	distinctUsed         int
	memory               queryMemory
}

func matchTreePathSlots(values []Value, pathSlots []int, path []string) bool {
	for i, key := range path {
		slot := pathSlots[i]
		text := ""
		if slot >= 0 && slot < len(values) {
			text = values[slot].Text
		}
		if text != key {
			return false
		}
	}
	return true
}

func runLevelSharded(ctx context.Context, q Query, fields []Field, rowFields, path []string, shardCount int, scanShard ShardScanner, progress func(int64)) (Result, error) {
	var result Result
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if err := Validate(q, fields); err != nil {
		return result, err
	}
	if shardCount <= 0 {
		shardCount = 1
	}

	metrics := queryMetrics(q)
	count := len(metrics)
	plan := compileMetrics(metrics)
	issues := compileIssues(q, fields, plan)
	stateCount := len(plan.fields)

	result.Aggregation = metrics[0].Aggregate
	result.RowFields = append([]string(nil), rowFields...)
	hasCol := len(q.Columns) > 0
	if hasCol {
		result.ColumnField = q.Columns[0]
	}
	if len(q.Metrics) > 0 {
		result.Metrics = append([]Metric(nil), metrics...)
	}

	prepared, err := compileQueryFilters(q)
	if err != nil {
		return result, err
	}
	having, err := compileHaving(q.Having, count)
	if err != nil {
		return result, err
	}
	compiledSteps := compileTransforms(q.Transforms)

	readQuery := q
	readQuery.Rows = rowFields
	need := required(readQuery)
	totalSlots := len(need) + len(q.Transforms)
	slotOf := make(map[string]int, totalSlots)
	for i, id := range need {
		slotOf[id] = i
	}
	for i, t := range q.Transforms {
		slotOf[t.ID] = len(need) + i
	}

	for i := range plan.fields {
		if plan.fields[i].id == "" {
			plan.fields[i].slot = -1
		} else if slot, ok := slotOf[plan.fields[i].id]; ok {
			plan.fields[i].slot = slot
		} else {
			plan.fields[i].slot = -1
		}
	}
	prepared.bindSlots(slotOf)
	bindTransformSlots(compiledSteps, slotOf)
	issues.bindSlots(slotOf)

	rowFieldCount := len(rowFields)
	rowFieldSlots := make([]int, rowFieldCount)
	for i, id := range rowFields {
		if slot, ok := slotOf[id]; ok {
			rowFieldSlots[i] = slot
		} else {
			rowFieldSlots[i] = -1
		}
	}
	var rs0, rs1, rs2 int
	if rowFieldCount >= 1 {
		rs0 = rowFieldSlots[0]
	}
	if rowFieldCount >= 2 {
		rs1 = rowFieldSlots[1]
	}
	if rowFieldCount >= 3 {
		rs2 = rowFieldSlots[2]
	}

	pathSlots := make([]int, len(path))
	for i := range path {
		if slot, ok := slotOf[q.Rows[i]]; ok {
			pathSlots[i] = slot
		} else {
			pathSlots[i] = -1
		}
	}
	colFieldSlot := -1
	if hasCol {
		if slot, ok := slotOf[q.Columns[0]]; ok {
			colFieldSlot = slot
		}
	}

	budget := &sharedBudget{shards: int64(shardCount)}
	shards := make([]shardState, shardCount)
	shardErrs := make([]error, shardCount)

	var globalScanned atomic.Int64
	var nextReportNano atomic.Int64
	nextReportNano.Store(time.Now().Add(250 * time.Millisecond).UnixNano())
	var progressMu sync.Mutex
	var lastReported int64

	shardCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	runOneShard := func(s int) {
		sh := &shards[s]
		sh.groups = newGroupTable(rowFieldCount)
		if hasCol {
			sh.seenCols = make(map[string]struct{})
		}
		sh.memory.shared = budget
		defer sh.memory.releaseCredits()

		inputs := make([]metricInput, stateCount)
		var rowBuf []Value
		if len(compiledSteps) > 0 || totalSlots > 0 {
			rowBuf = make([]Value, totalSlots)
		}
		var unflushed int64
		needCount := len(need)
		hasTransforms := len(compiledSteps) > 0
		hasPath := len(path) > 0
		hasFilters := len(prepared.report)+len(prepared.dashboard) > 0

		err := scanShard(shardCtx, s, shardCount, need, func(rec SlotRecord) error {
			if err := shardCtx.Err(); err != nil {
				return err
			}
			sh.scanned++
			unflushed++
			if unflushed == 256 {
				total := globalScanned.Add(256)
				unflushed = 0
				if progress != nil {
					now := time.Now().UnixNano()
					if now >= nextReportNano.Load() {
						progressMu.Lock()
						if now >= nextReportNano.Load() {
							cur := max(total, globalScanned.Load())
							if cur > lastReported {
								lastReported = cur
								progress(cur)
							}
							nextReportNano.Store(now + int64(250*time.Millisecond))
						}
						progressMu.Unlock()
					}
				}
			}

			var rowVals []Value
			if !hasTransforms && len(rec.Values) >= needCount {
				rowVals = rec.Values
			} else {
				n := min(len(rec.Values), needCount)
				copy(rowBuf[:n], rec.Values[:n])
				if n < totalSlots {
					clear(rowBuf[n:totalSlots])
				}
				if hasTransforms {
					if err := applyCompiledTransformsSlots(shardCtx, rowBuf, compiledSteps); err != nil {
						return err
					}
				}
				rowVals = rowBuf
			}

			if hasPath && !matchTreePathSlots(rowVals, pathSlots, path) {
				return nil
			}
			included := !hasFilters || prepared.matchesSlots(rowVals)
			if included {
				plan.prepareSlots(rowVals, inputs)
			}
			if err := issues.visitSlots(rowVals, inputs, included, func(kind string, field issueField, reason string) error {
				switch kind {
				case "conversion":
					sh.invalidConversions++
				case "missing_cache":
					sh.missingFormulaCaches++
				case "number":
					sh.invalidNumbers++
				}
				if len(sh.issues) < MaxIssueSamples {
					sh.issues = append(sh.issues, makeIssueSlots(rec, rowVals, kind, field, reason, IssueSampleChars))
				} else {
					sh.issuesTruncated = true
				}
				return nil
			}); err != nil {
				return err
			}
			if !included {
				return nil
			}
			sh.included++

			var column string
			if colFieldSlot >= 0 && colFieldSlot < len(rowVals) {
				column = rowVals[colFieldSlot].Text
			}

			var g *metricGroup
			var err error
			switch rowFieldCount {
			case 0:
				g, err = sh.groups.getOrCreate0(stateCount, hasCol, false, &sh.memory)
			case 1:
				g, err = sh.groups.getOrCreate1(slotText(rowVals, rs0), stateCount, hasCol, false, &sh.memory)
			case 2:
				g, err = sh.groups.getOrCreate2(slotText(rowVals, rs0), slotText(rowVals, rs1), stateCount, hasCol, false, &sh.memory)
			case 3:
				g, err = sh.groups.getOrCreate3(slotText(rowVals, rs0), slotText(rowVals, rs1), slotText(rowVals, rs2), stateCount, hasCol, false, &sh.memory)
			default:
				rowKeys := make([]string, rowFieldCount)
				for i, slot := range rowFieldSlots {
					rowKeys[i] = slotText(rowVals, slot)
				}
				g, err = sh.groups.getOrCreateKeys(rowKeys, stateCount, hasCol, false, &sh.memory)
			}
			if err != nil {
				return err
			}

			var bucket []accumulator
			if !hasCol {
				bucket = g.singleBucket
			} else if len(g.columns) == 1 && g.columns[0] == column {
				// A group that contributes to just one cross-tab column is
				// common. Its cell already proves that the column was admitted.
				bucket = g.singleBucket
			} else {
				bucket = g.buckets[column]
			}
			if bucket == nil {
				colCount := 1
				if hasCol {
					if _, known := sh.seenCols[column]; !known {
						if err := sh.memory.reserve(int64(len(column)) + 128); err != nil {
							return err
						}
						if len(sh.seenCols) >= MaxColumns {
							return fmt.Errorf("列维度的分类超过 %d 个，请增加筛选条件", MaxColumns)
						}
						sh.seenCols[column] = struct{}{}
					}
					colCount = len(sh.seenCols)
				} else if !sh.hasDefaultCol {
					if err := sh.memory.reserve(128); err != nil {
						return err
					}
					sh.hasDefaultCol = true
				}
				if err := sh.memory.reserve(int64(stateCount)*192 + 64); err != nil {
					return err
				}
				if sh.groups.len()*colCount*count > MaxCells {
					return errors.New("透视表维度组合过大，请先筛选数据")
				}
				bucket = make([]accumulator, stateCount)
				if len(g.columns) == 0 {
					g.singleBucket = bucket
				}
				if hasCol {
					g.buckets[column] = bucket
				}
				g.columns = append(g.columns, column)
			}

			for i, field := range plan.fields {
				if err := bucket[i].add(inputs[i], field.needs, &sh.distinctUsed, &sh.memory); err != nil {
					return err
				}
			}
			g.count++
			return nil
		})
		if unflushed > 0 {
			globalScanned.Add(unflushed)
		}
		if err != nil {
			shardErrs[s] = err
			cancel()
		}
	}

	if shardCount == 1 {
		runOneShard(0)
	} else {
		var wg sync.WaitGroup
		wg.Add(shardCount)
		for s := range shardCount {
			go func(idx int) {
				defer wg.Done()
				runOneShard(idx)
			}(s)
		}
		wg.Wait()
	}

	// Preserve parent cancellation first, then lowest-shard-index root error
	// (ignoring secondary context.Canceled triggered by sibling cancellation).
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	for _, sErr := range shardErrs {
		if sErr != nil && !errors.Is(sErr, context.Canceled) {
			return Result{}, sErr
		}
	}
	for _, sErr := range shardErrs {
		if sErr != nil {
			return Result{}, sErr
		}
	}

	memory := &queryMemory{
		used:    budget.used.Load(),
		samples: int(budget.samples.Load()),
	}

	if shardCount == 1 {
		sh := &shards[0]
		result.Scanned = sh.scanned
		result.Included = sh.included
		result.InvalidNumbers = sh.invalidNumbers
		result.InvalidConversions = sh.invalidConversions
		result.MissingFormulaCaches = sh.missingFormulaCaches
		result.Issues = sh.issues
		result.IssuesTruncated = sh.issuesTruncated
		colTotals := make(map[string][]accumulator)
		if !hasCol {
			if sh.hasDefaultCol {
				colTotals[""] = make([]accumulator, stateCount)
			}
		} else {
			for col := range sh.seenCols {
				colTotals[col] = make([]accumulator, stateCount)
			}
		}
		grand := make([]accumulator, stateCount)
		return finalizePivot(ctx, q, rowFields, metrics, plan, having, result, sh.groups, colTotals, grand, sh.distinctUsed, false, memory, progress)
	}

	// Deterministic ordered merge across shards 0 .. shardCount-1.
	fullNeeds := make([]metricNeeds, stateCount)
	for i, field := range plan.fields {
		fullNeeds[i] = field.needs
	}

	mergedGroups := shards[0].groups
	seenCols := shards[0].seenCols
	if hasCol && seenCols == nil {
		seenCols = make(map[string]struct{})
	}
	hasDefaultMerged := shards[0].hasDefaultCol
	distinctUsed := shards[0].distinctUsed

	for s := range shardCount {
		sh := &shards[s]
		result.Scanned += sh.scanned
		result.Included += sh.included
		result.InvalidNumbers += sh.invalidNumbers
		result.InvalidConversions += sh.invalidConversions
		result.MissingFormulaCaches += sh.missingFormulaCaches
		if len(sh.issues) > 0 {
			if len(result.Issues) < MaxIssueSamples {
				room := MaxIssueSamples - len(result.Issues)
				if len(sh.issues) <= room {
					result.Issues = append(result.Issues, sh.issues...)
				} else {
					result.Issues = append(result.Issues, sh.issues[:room]...)
					result.IssuesTruncated = true
				}
			} else {
				result.IssuesTruncated = true
			}
		}
		if sh.issuesTruncated {
			result.IssuesTruncated = true
		}
	}

	countBucketDistinct := func(bkt []accumulator) error {
		for i, field := range plan.fields {
			if field.needs.distinct {
				distinctUsed += len(bkt[i].distinct)
				if distinctUsed > MaxDistinct {
					return errDistinctLimit
				}
			}
		}
		return nil
	}

	for s := 1; s < shardCount; s++ {
		sh := &shards[s]
		if !hasCol && sh.hasDefaultCol {
			hasDefaultMerged = true
		}
		for _, sg := range sh.groups.order {
			if err := ctx.Err(); err != nil {
				return Result{}, err
			}
			mg := mergedGroups.lookup(sg.keys)
			if mg == nil {
				if hasCol {
					for _, col := range sg.columns {
						if _, exists := seenCols[col]; !exists {
							if len(seenCols) >= MaxColumns {
								return Result{}, fmt.Errorf("列维度的分类超过 %d 个，请增加筛选条件", MaxColumns)
							}
							seenCols[col] = struct{}{}
						}
					}
				}
				if err := mergedGroups.insertExisting(sg); err != nil {
					return Result{}, err
				}
				colCount := 1
				if hasCol {
					colCount = len(seenCols)
				}
				if mergedGroups.len()*colCount*count > MaxCells {
					return Result{}, errors.New("透视表维度组合过大，请先筛选数据")
				}
				for _, col := range sg.columns {
					bkt, _ := sg.bucketFor(col)
					if err := countBucketDistinct(bkt); err != nil {
						return Result{}, err
					}
				}
				continue
			}

			mg.count += sg.count
			if !hasCol {
				if sg.singleBucket != nil {
					if mg.singleBucket == nil {
						mg.singleBucket = sg.singleBucket
						mg.columns = []string{""}
						if err := countBucketDistinct(sg.singleBucket); err != nil {
							return Result{}, err
						}
					} else if err := mergeMetrics(ctx, mg.singleBucket, sg.singleBucket, fullNeeds, &distinctUsed, memory); err != nil {
						return Result{}, err
					}
				}
				continue
			}

			for _, col := range sg.columns {
				if _, exists := seenCols[col]; !exists {
					if len(seenCols) >= MaxColumns {
						return Result{}, fmt.Errorf("列维度的分类超过 %d 个，请增加筛选条件", MaxColumns)
					}
					seenCols[col] = struct{}{}
				}
				srcBkt, _ := sg.bucketFor(col)
				dstBkt, exists := mg.buckets[col]
				if !exists {
					if mergedGroups.len()*len(seenCols)*count > MaxCells {
						return Result{}, errors.New("透视表维度组合过大，请先筛选数据")
					}
					mg.buckets[col] = srcBkt
					mg.columns = append(mg.columns, col)
					if err := countBucketDistinct(srcBkt); err != nil {
						return Result{}, err
					}
				} else if err := mergeMetrics(ctx, dstBkt, srcBkt, fullNeeds, &distinctUsed, memory); err != nil {
					return Result{}, err
				}
			}
		}
	}

	colTotals := make(map[string][]accumulator)
	if !hasCol {
		if hasDefaultMerged {
			colTotals[""] = make([]accumulator, stateCount)
		}
	} else {
		for col := range seenCols {
			colTotals[col] = make([]accumulator, stateCount)
		}
	}
	grand := make([]accumulator, stateCount)
	return finalizePivot(ctx, q, rowFields, metrics, plan, having, result, mergedGroups, colTotals, grand, distinctUsed, false, memory, progress)
}
