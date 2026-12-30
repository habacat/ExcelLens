package workbook

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"excellens/internal/conditional"
	"excellens/internal/formats"
)

// ConditionalStatsState describes the readiness of a worksheet's disk conditional statistics.
type ConditionalStatsState string

const (
	ConditionalStatsNotNeeded ConditionalStatsState = "not_needed"
	ConditionalStatsReady     ConditionalStatsState = "ready"
	ConditionalStatsMissing   ConditionalStatsState = "missing"
	ConditionalStatsDamaged   ConditionalStatsState = "damaged"
)

// ConditionalStatsInfo reports whether disk statistics are required and verified on disk.
type ConditionalStatsInfo struct {
	State    ConditionalStatsState
	Plans    int
	FilePath string
}

// ConditionalStatsUsage summarizes disk usage and active protection in ConditionalStatsRoot.
type ConditionalStatsUsage struct {
	Files          int   `json:"files"`
	Bytes          int64 `json:"bytes"`
	ProtectedFiles int   `json:"protectedFiles"`
	ProtectedBytes int64 `json:"protectedBytes"`
}

// ConditionalStatsEviction summarizes LRU eviction performed for the global budget.
type ConditionalStatsEviction struct {
	EvictedFiles   int
	FreedBytes     int64
	RemainingBytes int64
	RemainingFiles int
}

// ConditionalStatsCleanup summarizes manual cleanup of conditional statistics caches.
type ConditionalStatsCleanup struct {
	RemovedFiles int
	FreedBytes   int64
	KeptFiles    int
	KeptBytes    int64
}

func InspectConditionalStatsCache(isProtected func(name string) bool) (ConditionalStatsUsage, error) {
	stats, err := conditional.InspectDir(ConditionalStatsRoot(), isProtected)
	return ConditionalStatsUsage{
		Files:          stats.Files,
		Bytes:          stats.Bytes,
		ProtectedFiles: stats.ProtectedFiles,
		ProtectedBytes: stats.ProtectedBytes,
	}, err
}

func EnforceConditionalStatsBudget(budgetBytes int64, isProtected func(name string) bool) (ConditionalStatsEviction, error) {
	report, err := conditional.EnforceBudget(conditional.BudgetPolicy{
		Dir:         ConditionalStatsRoot(),
		BudgetBytes: budgetBytes,
		Protected:   isProtected,
	}, 0, "")
	return ConditionalStatsEviction{
		EvictedFiles:   report.EvictedFiles,
		FreedBytes:     report.FreedBytes,
		RemainingBytes: report.RemainingBytes,
		RemainingFiles: report.RemainingFiles,
	}, err
}

func ClearUnusedConditionalStats(isProtected func(name string) bool) (ConditionalStatsCleanup, error) {
	report, err := conditional.ClearUnused(ConditionalStatsRoot(), isProtected)
	return ConditionalStatsCleanup{
		RemovedFiles: report.RemovedFiles,
		FreedBytes:   report.FreedBytes,
		KeptFiles:    report.KeptFiles,
		KeptBytes:    report.KeptBytes,
	}, err
}

func ClearAllConditionalStats() (ConditionalStatsCleanup, error) {
	return ClearUnusedConditionalStats(nil)
}

func ClearWorkbookConditionalStats(fingerprint string) error {
	return conditional.ClearPrefix(ConditionalStatsRoot(), ConditionalStatsFilePrefix(fingerprint))
}

func (index *SourceConditionalFormats) statisticPlans() []conditional.StatPlan {
	inputs := make([]conditional.RulePlanInput, 0, len(index.rules))
	for _, rule := range index.rules {
		if rule.predicateNotice != "" {
			continue
		}
		g := &index.groups[rule.group]
		inputs = append(inputs, conditional.RulePlanInput{
			AnchorRow: g.anchorRow,
			AnchorCol: g.anchorCol,
			Ranges:    g.areas,
			Exprs:     rule.exprs,
		})
	}
	return conditional.CollectDiskPlans(inputs)
}

func (r *conditionalRead) closeStatistics() {
	if r == nil {
		return
	}
	r.stream.release()
	if r.statistics != nil {
		_ = r.statistics.Close()
		r.statistics = nil
	}
}

type boundStatKey struct {
	node *conditionalExpr
	col  int
}

type boundStatQuery struct {
	query conditional.StatQuery
	id    int
}

func (r *conditionalRead) indexedStatistic(n *conditionalExpr, anchorRow, anchorCol int, ranges []conditional.Area) (conditionalValue, string, bool, error, bool) {
	eng := r.evaluator.engine
	key := boundStatKey{n, eng.Col}
	bound, ok := r.statBindings[key]
	if !ok {
		q, supported := conditional.AnalyzeStatQuery(n, anchorRow, anchorCol, ranges, eng.Row, eng.Col)
		id := -1
		if supported && q.Plan.Strategy.NeedsDiskIndex() {
			for i, p := range r.index.statistics {
				if p.Equal(q.Plan) {
					id = i
					break
				}
			}
		}
		bound = boundStatQuery{q, id}
		if supported && len(r.statBindings) < formats.ConditionalRangeCacheEntries {
			if r.statBindings == nil {
				r.statBindings = make(map[boundStatKey]boundStatQuery)
			}
			r.statBindings[key] = bound
		}
	}
	q, id := bound.query, bound.id
	if id < 0 {
		return conditionalValue{}, "", false, nil, false
	}
	if q.Plan.Kind == "prefix" {
		lo, _, hi, _, valid := eng.ResolveRangeBounds(n.Args[0], anchorRow, anchorCol)
		if !valid {
			return conditional.ErrorValue("#REF!"), "", false, nil, true
		}
		q.Lo, q.Hi = lo, hi
	}
	r.statDepth++
	defer func() { r.statDepth-- }()
	ownBuf := r.statDepth == 1
	var keyBuf []byte
	if ownBuf {
		keyBuf = r.statKeyBuf[:0]
	}
	partCount := 0
	isMatch := q.Plan.Kind == "match"
	for i, t := range q.Terms {
		if q.Plan.Kind == "group" && q.Plan.Literals[i] != "" {
			continue
		}
		v, notice, err := eng.Eval(t, anchorRow, anchorCol, ranges)
		if notice != "" || err != nil {
			if ownBuf {
				r.statKeyBuf = keyBuf[:0]
			}
			return conditionalValue{}, notice, eng.Pending, err, true
		}
		if isMatch && v.Kind == "error" {
			if ownBuf {
				r.statKeyBuf = keyBuf[:0]
			}
			return v, "", false, nil, true
		}
		var valid bool
		keyBuf, valid = conditional.AppendLookupKeyPart(keyBuf, v, isMatch)
		if !valid {
			if ownBuf {
				r.statKeyBuf = keyBuf[:0]
			}
			return conditionalValue{}, "", false, nil, false
		}
		partCount++
	}
	if partCount == 0 && q.Plan.Kind != "prefix" {
		keyBuf = append(keyBuf, 0)
	}
	if ownBuf {
		r.statKeyBuf = keyBuf
	}

	if why, pending, err, stop := r.ensureStatistics(); why != "" || err != nil {
		return conditionalValue{}, why, pending, err, stop
	}

	if q.Plan.Kind == "prefix" {
		result, err := r.statistics.Sum(id, q.Lo, q.Hi)
		if err != nil {
			return conditionalValue{}, "条件统计查询失败：" + conditionalNotice(err.Error()), false, nil, false
		}
		if result.Unknown {
			return conditionalValue{}, result.Fault, false, nil, true
		}
		if result.Fault != "" {
			return conditional.ErrorValue(result.Fault), "", false, nil, true
		}
		return conditional.SumResult(result.Number), "", false, nil, true
	}

	res, err := r.statistics.LookupFloat(id, keyBuf, isMatch)
	if err != nil {
		return conditionalValue{}, "条件统计查询失败：" + conditionalNotice(err.Error()), false, nil, false
	}
	if res.Unknown {
		return conditionalValue{}, res.Fault, false, nil, true
	}
	if res.Fault != "" {
		return conditional.ErrorValue(res.Fault), "", false, nil, true
	}
	switch n.Op {
	case "COUNTIF", "COUNTIFS":
		return conditional.IntValue(int64(res.Count)), "", false, nil, true
	case "MATCH":
		if res.First == 0 {
			return conditional.ErrorValue("#N/A"), "", false, nil, true
		}
		return conditional.IntValue(int64(res.First - q.Plan.From + 1)), "", false, nil, true
	}
	return conditional.FloatResult(res.Sum), "", false, nil, true
}

// ensureStatistics preserves pending, cancelled, failed and retryable states
// for both formula lookups and native range rules.
func (r *conditionalRead) ensureStatistics() (string, bool, error, bool) {
	if r.readOnlyStats {
		if r.statPending {
			return r.statNotice, true, nil, true
		}
		if r.statistics == nil && r.statNotice == "" {
			err := r.openExistingStatistics()
			if err != nil {
				if errors.Is(err, conditional.ErrMissing) || errors.Is(err, conditional.ErrDamaged) {
					r.statNeedsBuild = true
					r.statDamaged = errors.Is(err, conditional.ErrDamaged)
					switch r.statsStatus {
					case "cancelled":
						r.statNotice = "条件统计索引已取消，尚未应用该规则样式"
						return r.statNotice, false, nil, true
					case "error":
						if recent := r.index.recentStatisticsIssue(); recent != "" {
							r.statNotice = recent
						} else {
							r.statNotice = "条件统计索引建立失败，尚未应用该规则样式"
						}
						return r.statNotice, false, nil, true
					default:
						r.statPending = true
						if r.statDamaged {
							r.statNotice = "条件统计索引重建中，尚未应用该规则样式"
						} else {
							r.statNotice = "条件统计索引计算中，尚未应用该规则样式"
						}
						return r.statNotice, true, nil, true
					}
				}
				r.statNotice = r.index.rememberStatisticsIssue(err)
			}
		}
		if r.statNotice != "" {
			if r.statsStatus == "cancelled" || r.statsStatus == "error" {
				return r.statNotice, false, nil, true
			}
			return r.statNotice, false, nil, false
		}
	} else {
		if r.statistics == nil && r.statNotice == "" {
			r.statNotice = r.index.recentStatisticsIssue()
		}
		if r.statistics == nil && r.statNotice == "" {
			if err := r.openStatistics(nil); err != nil {
				if r.ctx.Err() != nil {
					return "", false, r.ctx.Err(), true
				}
				r.statNotice = r.index.rememberStatisticsIssue(err)
			}
		}
		if r.statNotice != "" {
			return r.statNotice, false, nil, false
		}
	}

	return "", false, nil, false
}

func (index *SourceConditionalFormats) recentStatisticsIssue() string {
	index.statsMu.Lock()
	defer index.statsMu.Unlock()
	if time.Now().Before(index.statsRetry) {
		return index.statsIssue
	}
	return ""
}

func (index *SourceConditionalFormats) clearStatisticsIssue() {
	index.statsMu.Lock()
	index.statsIssue = ""
	index.statsRetry = time.Time{}
	index.statsMu.Unlock()
}

func (index *SourceConditionalFormats) rememberStatisticsIssue(err error) string {
	index.statsMu.Lock()
	defer index.statsMu.Unlock()
	index.statsIssue = "条件统计索引无法使用：" + conditionalNotice(err.Error())
	index.statsRetry = time.Now().Add(time.Minute)
	return index.statsIssue
}

func (r *conditionalRead) statisticsFile() (string, string) {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "conditional-stats-v1\x00%s\x00%s\x00", r.w.Fingerprint, r.idx.SheetPath)
	for _, p := range r.index.statistics {
		_, _ = fmt.Fprintln(h, p.Key())
	}
	sig := hex.EncodeToString(h.Sum(nil))
	dir := ConditionalStatsRoot()
	return filepath.Join(dir, ConditionalStatsFilePrefix(r.w.Fingerprint)+sig+".db"), sig
}

func (r *conditionalRead) openExistingStatistics() error {
	file, sig := r.statisticsFile()
	idx, err := conditional.OpenExisting(file, sig, len(r.index.statistics))
	if err != nil {
		return err
	}
	r.statistics = idx
	return nil
}

func (r *conditionalRead) openStatistics(policy *conditional.BudgetPolicy) error {
	file, sig := r.statisticsFile()
	if policy == nil {
		idx, err := conditional.OpenExisting(file, sig, len(r.index.statistics))
		if err == nil {
			r.statistics = idx
			return nil
		}
		if !errors.Is(err, conditional.ErrMissing) && !errors.Is(err, conditional.ErrDamaged) {
			return err
		}
		r.w.conditionalMu.Lock()
		snapshot := r.w.conditionalPolicy
		r.w.conditionalMu.Unlock()
		policy = &conditional.BudgetPolicy{Dir: filepath.Dir(file), BudgetBytes: formats.ConditionalStatsDefaultBudgetBytes}
		if snapshot != nil {
			policy.BudgetBytes, policy.Protected = snapshot()
		}
	}
	idx, _, err := conditional.Build(r.ctx, file, sig, len(r.index.statistics), r.buildStatistics, policy)
	r.statistics = idx
	return err
}

// SetConditionalStatsPolicy supplies the current application budget and protected
// workbooks when a synchronous consumer (such as a formatted export) builds an index.
func (w *Workbook) SetConditionalStatsPolicy(snapshot func() (int64, func(string) bool)) {
	w.conditionalMu.Lock()
	defer w.conditionalMu.Unlock()
	w.conditionalPolicy = snapshot
}

func (w *Workbook) statisticsReader(ctx context.Context, meta SheetMeta, idx *SheetIndex, ignoreRecentIssue bool) *conditionalRead {
	if idx == nil || idx.RowCount() < formats.ConditionalStatsMinRows {
		return nil
	}
	capability, ok := formats.Lookup(w.Format)
	if !ok || !capability.ConditionalMetadata {
		return nil
	}
	source, err := w.SourceConditionalFormats(ctx, meta, idx)
	if err != nil || source.notice != "" || len(source.statistics) == 0 {
		return nil
	}
	if !ignoreRecentIssue && source.recentStatisticsIssue() != "" {
		return nil
	}
	return &conditionalRead{w: w, ctx: ctx, index: source, idx: idx}
}

// ConditionalStatisticsState inspects the disk statistics file for meta without
// rebuilding it, accurately distinguishing missing and damaged/zero-byte caches.
func (w *Workbook) ConditionalStatisticsState(ctx context.Context, meta SheetMeta, idx *SheetIndex) (ConditionalStatsInfo, error) {
	r := w.statisticsReader(ctx, meta, idx, true)
	if r == nil {
		return ConditionalStatsInfo{State: ConditionalStatsNotNeeded}, nil
	}
	file, sig := r.statisticsFile()
	state, err := conditional.Check(file, sig, len(r.index.statistics))
	info := ConditionalStatsInfo{Plans: len(r.index.statistics), FilePath: file}
	if err != nil {
		info.State = ConditionalStatsMissing
		return info, err
	}
	switch state {
	case conditional.StateReady:
		info.State = ConditionalStatsReady
	case conditional.StateDamaged:
		info.State = ConditionalStatsDamaged
	default:
		info.State = ConditionalStatsMissing
	}
	return info, nil
}

// ConditionalStatisticsPending reports whether a worksheet requires background
// conditional statistics preparation or repair before disk-indexed rules can apply.
func (w *Workbook) ConditionalStatisticsPending(ctx context.Context, meta SheetMeta, idx *SheetIndex) bool {
	info, err := w.ConditionalStatisticsState(ctx, meta, idx)
	if err != nil {
		return false
	}
	return info.State == ConditionalStatsMissing || info.State == ConditionalStatsDamaged
}

// PrepareConditionalStatistics builds or repairs disk conditional statistics using
// the default cross-workbook capacity budget.
func (w *Workbook) PrepareConditionalStatistics(ctx context.Context, meta SheetMeta, idx *SheetIndex, progress func(int, int)) error {
	return w.PrepareConditionalStatisticsWithPolicy(ctx, meta, idx, formats.ConditionalStatsDefaultBudgetBytes, nil, progress)
}

// PrepareConditionalStatisticsWithPolicy builds or repairs disk conditional statistics
// in a cancellable background task while enforcing the global cumulative cache budget.
func (w *Workbook) PrepareConditionalStatisticsWithPolicy(ctx context.Context, meta SheetMeta, idx *SheetIndex, budgetBytes int64, isProtected func(name string) bool, progress func(int, int)) error {
	r := w.statisticsReader(ctx, meta, idx, true)
	if r == nil {
		return ctx.Err()
	}
	r.statProgress = progress
	policy := &conditional.BudgetPolicy{
		Dir:         ConditionalStatsRoot(),
		BudgetBytes: budgetBytes,
		Protected:   isProtected,
	}
	file, sig := r.statisticsFile()
	if _, err := conditional.BuildToFile(r.ctx, file, sig, len(r.index.statistics), r.buildStatistics, policy); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		r.index.rememberStatisticsIssue(err)
		return err
	}
	r.index.clearStatisticsIssue()
	return nil
}

const statDecodeChunkRows = 4096

var (
	statParallelMinRows = 32768
	fastTrueBytes       = []byte("TRUE")
	fastFalseBytes      = []byte("FALSE")
)

type statDecodedRow struct {
	number    int
	cellStart int
	cellEnd   int
}

type statDecodedChunk struct {
	seq      int
	startPos int
	endPos   int
	rows     []statDecodedRow
	cols     []int
	cells    []conditional.CellOperand
	encoded  *conditional.EncodedChunk
	err      error
}

func (r *conditionalRead) buildStatistics(w *conditional.Writer) error {
	builder := conditional.NewRowAggregator(r.ctx, w, r.index.statistics, r.index.date1904)
	columns := builder.Columns()
	if len(columns) == 0 {
		return errors.New("条件统计缺少引用列")
	}
	lower, upper := builder.Bounds()
	start, end := r.idx.FindRowOffset(lower), r.idx.FindRowOffset(upper+1)
	total := end - start
	if r.statProgress != nil {
		r.statProgress(0, total)
	}
	if total <= 0 {
		return builder.Finish()
	}

	isODS := r.idx.ODSRuns() != nil || (r.w.source != nil && r.w.source.ods != nil)
	workers := min(runtime.GOMAXPROCS(0), 6)
	if isODS || total < statParallelMinRows || workers <= 1 {
		opts := RowReadOptions{
			Columns:        columns,
			FormatValue:    false,
			IncludeFormula: false,
			OmitRef:        true,
		}
		visited := 0
		err := r.w.VisitRowRangeWithOptionsContext(r.ctx, r.idx, start, end, opts, func(row RowData) error {
			if err := builder.Next(row.Number); err != nil {
				return err
			}
			for i := range row.Cells {
				c := &row.Cells[i]
				builder.Set(c.Col, conditional.CellOperand{Raw: c.Raw, Type: c.Type, CacheMissing: c.CacheMissing})
			}
			visited++
			if r.statProgress != nil && (visited%2048 == 0 || visited == total) {
				r.statProgress(visited, total)
			}
			return nil
		})
		if err != nil {
			return err
		}
		return builder.Finish()
	}

	return r.buildStatisticsParallel(builder, columns, start, end, workers)
}

// encodeFastXLSXStatRow scans a standard OOXML <row> directly from borrowed
// bytes into enc without allocating CellData or Raw strings. Returns false if
// any unusual XML construct (formulas, rich text, entities, non-canonical refs,
// comments, CDATA, PIs, or unclosed row) is present so the caller falls back
// cleanly to stream.readWithOptions.
func encodeFastXLSXStatRow(
	w *Workbook,
	row []byte,
	fallbackRowNum int,
	firstCol, lastCol int,
	cf *columnFilter,
	enc *conditional.RowChunkEncoder,
	out *conditional.EncodedChunk,
) bool {
	if len(row) < 5 || row[0] != '<' || row[1] != 'r' || row[2] != 'o' || row[3] != 'w' ||
		(!isXMLSpace(row[4]) && row[4] != '>' && row[4] != '/') {
		return false
	}
	headerEnd := fastTagEnd(row, 0)
	if headerEnd < 0 {
		return false
	}
	headerTag := row[:headerEnd+1]
	rAttr, _ := parseRowHeaderAttrs(headerTag)
	rowNum := fallbackRowNum
	if n := parsePositiveIntBytes(rAttr); n > 0 {
		rowNum = n
	}
	enc.BeginRow(rowNum)
	if isSelfClosingTag(headerTag) {
		if headerEnd+1 < len(row) && bytes.IndexByte(row[headerEnd+1:], '<') >= 0 {
			return false
		}
		enc.EndRow(out)
		return true
	}

	p := headerEnd + 1
	sawClose := false
	for p < len(row) {
		if row[p] != '<' {
			rel := bytes.IndexByte(row[p:], '<')
			if rel < 0 {
				break
			}
			p += rel
		}
		if p+1 >= len(row) {
			return false
		}
		nextByte := row[p+1]
		if nextByte == '/' {
			if bytes.HasPrefix(row[p:], fastRowCloseTag) {
				sawClose = true
				p += len(fastRowCloseTag)
				if p < len(row) && bytes.IndexByte(row[p:], '<') >= 0 {
					return false
				}
				break
			}
			return false
		}
		if nextByte != 'c' || p+2 >= len(row) ||
			(!isXMLSpace(row[p+2]) && row[p+2] != '>' && row[p+2] != '/') {
			return false
		}
		end := fastTagEnd(row, p)
		if end < 0 {
			return false
		}
		tag := row[p : end+1]
		var ref, cellType []byte
		var col int
		var want bool
		if len(tag) >= 9 && tag[2] == ' ' && tag[3] == 'r' && tag[4] == '=' && tag[5] == '"' {
			if q := bytes.IndexByte(tag[6:], '"'); q > 0 {
				ref = tag[6 : 6+q]
				col = parseStrictCellRefColBytes(ref)
				if col == 0 {
					return false
				}
				want = col >= firstCol && col <= lastCol && cf.contains(col)
				if want {
					_, cellType, _ = xmlCellAttributes(tag)
				}
			} else {
				ref, cellType, _ = xmlCellAttributes(tag)
				if len(ref) == 0 {
					return false
				}
				col = parseStrictCellRefColBytes(ref)
				if col == 0 {
					return false
				}
				want = col >= firstCol && col <= lastCol && cf.contains(col)
			}
		} else {
			ref, cellType, _ = xmlCellAttributes(tag)
			if len(ref) == 0 {
				return false
			}
			col = parseStrictCellRefColBytes(ref)
			if col == 0 {
				return false
			}
			want = col >= firstCol && col <= lastCol && cf.contains(col)
		}

		bodyStart := end + 1
		if isSelfClosingTag(tag) {
			p = bodyStart
			if !want {
				continue
			}
			typ := internCellType(cellType)
			if typ == "s" {
				enc.Set(col, conditional.CellOperand{Raw: "[共享字符串索引无效]", Type: "s"})
			} else {
				enc.SetBytes(col, nil, typ, false)
			}
			continue
		}

		// Fast path 1: <c ...><v>...</v></c>
		if bodyStart+11 <= len(row) && row[bodyStart] == '<' && row[bodyStart+1] == 'v' && row[bodyStart+2] == '>' {
			valStart := bodyStart + 3
			lt := bytes.IndexByte(row[valStart:], '<')
			if lt >= 0 && valStart+lt+len(fastVCloseCClose) <= len(row) &&
				bytes.Equal(row[valStart+lt:valStart+lt+len(fastVCloseCClose)], fastVCloseCClose) {
				rawBytes := row[valStart : valStart+lt]
				p = valStart + lt + len(fastVCloseCClose)
				if !want {
					continue
				}
				if bytes.IndexByte(rawBytes, '&') >= 0 || bytes.IndexByte(rawBytes, '\r') >= 0 {
					return false
				}
				typ := internCellType(cellType)
				switch typ {
				case "s":
					id, ok := parseNonNegativeIntBytes(rawBytes)
					if ok && id < len(w.Shared) {
						enc.Set(col, conditional.CellOperand{Raw: w.Shared[id], Type: "s"})
					} else {
						enc.Set(col, conditional.CellOperand{Raw: "[共享字符串索引无效]", Type: "s"})
					}
				case "b":
					if len(rawBytes) == 1 && rawBytes[0] == '1' {
						enc.SetBytes(col, fastTrueBytes, "b", false)
					} else if len(rawBytes) == 1 && rawBytes[0] == '0' {
						enc.SetBytes(col, fastFalseBytes, "b", false)
					} else {
						enc.SetBytes(col, rawBytes, "b", false)
					}
				case "inlineStr":
					// OOXML inlineStr ignores <v> and takes only <is>.
					enc.SetBytes(col, nil, "inlineStr", false)
				default:
					enc.SetBytes(col, rawBytes, typ, false)
				}
				continue
			}
		}

		// Fast path 2: <c ...><is><t>...</t></is></c>
		if bodyStart+20 <= len(row) &&
			row[bodyStart] == '<' && row[bodyStart+1] == 'i' && row[bodyStart+2] == 's' && row[bodyStart+3] == '>' &&
			row[bodyStart+4] == '<' && row[bodyStart+5] == 't' && row[bodyStart+6] == '>' {
			valStart := bodyStart + 7
			lt := bytes.IndexByte(row[valStart:], '<')
			if lt >= 0 && valStart+lt+len(fastTCloseIsCloseCClose) <= len(row) &&
				bytes.Equal(row[valStart+lt:valStart+lt+len(fastTCloseIsCloseCClose)], fastTCloseIsCloseCClose) {
				inner := row[valStart : valStart+lt]
				p = valStart + lt + len(fastTCloseIsCloseCClose)
				if !want {
					continue
				}
				if bytes.IndexByte(inner, '&') >= 0 || bytes.IndexByte(inner, '\r') >= 0 {
					return false
				}
				typ := internCellType(cellType)
				switch typ {
				case "inlineStr":
					enc.SetBytes(col, inner, "inlineStr", false)
				case "s":
					enc.Set(col, conditional.CellOperand{Raw: "[共享字符串索引无效]", Type: "s"})
				default:
					enc.SetBytes(col, nil, typ, false)
				}
				continue
			}
		}

		if want {
			return false
		}
		closing := bytes.Index(row[bodyStart:], fastCCloseTag)
		if closing < 0 {
			return false
		}
		if hasUnsafeXMLTag(row[bodyStart : bodyStart+closing]) {
			return false
		}
		p = bodyStart + closing + len(fastCCloseTag)
	}
	if !sawClose {
		return false
	}
	enc.EndRow(out)
	return true
}

func (r *conditionalRead) buildStatisticsParallel(builder *conditional.RowAggregator, columns []int, start, end, workers int) error {
	total := end - start
	numChunks := (total + statDecodeChunkRows - 1) / statDecodeChunkRows
	workers = min(workers, numChunks)
	slots := workers * 2
	useChunkEncode := builder.SupportsChunkEncoding()
	isExternal := isExternalRows(r.idx.XMLPath)

	freeCh := make(chan *statDecodedChunk, slots)
	workCh := make(chan *statDecodedChunk, slots)
	doneCh := make(chan *statDecodedChunk, slots)

	cellCap := statDecodeChunkRows * max(1, len(columns))
	for range slots {
		if useChunkEncode {
			freeCh <- &statDecodedChunk{
				encoded: conditional.NewEncodedChunk(statDecodeChunkRows, builder.ActivePlanCount()),
			}
		} else {
			freeCh <- &statDecodedChunk{
				rows:  make([]statDecodedRow, 0, statDecodeChunkRows),
				cols:  make([]int, 0, cellCap),
				cells: make([]conditional.CellOperand, 0, cellCap),
			}
		}
	}

	workerCtx, cancelWorkers := context.WithCancel(r.ctx)
	var firstReadErr error
	var readErrOnce sync.Once
	recordReadErr := func(err error) {
		if err != nil && workerCtx.Err() == nil {
			readErrOnce.Do(func() { firstReadErr = err })
		}
	}

	var cf columnFilter
	cf.initFromSlice(columns)
	firstCol, lastCol := columns[0], columns[len(columns)-1]

	dispatchDone := make(chan struct{})
	go func() {
		defer close(workCh)
		defer close(dispatchDone)
		for seq := 0; seq < numChunks; seq++ {
			var chunk *statDecodedChunk
			select {
			case chunk = <-freeCh:
			case <-workerCtx.Done():
				return
			}
			chunk.seq = seq
			chunk.startPos = start + seq*statDecodeChunkRows
			chunk.endPos = min(end, chunk.startPos+statDecodeChunkRows)
			if useChunkEncode {
				chunk.encoded.Reset()
			} else {
				chunk.rows = chunk.rows[:0]
				chunk.cols = chunk.cols[:0]
				chunk.cells = chunk.cells[:0]
			}
			chunk.err = nil
			select {
			case workCh <- chunk:
			case <-workerCtx.Done():
				return
			}
		}
	}()

	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f, openErr := os.Open(r.idx.XMLPath)
			if openErr == nil {
				defer func() { _ = f.Close() }()
			}
			stream := indexedStream{
				f:          f,
				idx:        r.idx,
				sequential: true,
			}
			defer stream.release()
			var enc *conditional.RowChunkEncoder
			if useChunkEncode {
				enc = builder.NewChunkEncoder()
			}
			scratch := make([]CellData, 0, min(len(columns), 36))
			opts := RowReadOptions{
				Columns:        columns,
				FormatValue:    false,
				IncludeFormula: false,
				OmitRef:        true,
				colFilter:      &cf,
				cellScratch:    &scratch,
			}
			for chunk := range workCh {
				if openErr != nil {
					chunk.err = openErr
					recordReadErr(openErr)
					cancelWorkers()
					doneCh <- chunk
					continue
				}
				if err := workerCtx.Err(); err != nil {
					chunk.err = err
					doneCh <- chunk
					continue
				}
				lastOff := r.idx.RowAt(chunk.endPos - 1)
				stream.hasLast = false
				if lastOff.End > 0 && lastOff.End <= r.idx.XMLSize {
					stream.maxEnd = lastOff.End
				} else {
					stream.maxEnd = 0
				}
				var readErr error
				var cancelErr error
				for pos := chunk.startPos; pos < chunk.endPos; pos++ {
					if (pos-chunk.startPos)&63 == 0 {
						if err := workerCtx.Err(); err != nil {
							cancelErr = err
							break
						}
					}
					if useChunkEncode {
						if !isExternal {
							rawRow, off, err := stream.readRaw(pos)
							if err != nil {
								readErr = err
								break
							}
							if encodeFastXLSXStatRow(r.w, rawRow, off.Number, firstCol, lastCol, &cf, enc, chunk.encoded) {
								continue
							}
						}
						row, err := stream.readWithOptions(r.w, pos, firstCol, lastCol, nil, opts)
						if err != nil {
							readErr = err
							break
						}
						enc.BeginRow(row.Number)
						for i := range row.Cells {
							c := &row.Cells[i]
							enc.Set(c.Col, conditional.CellOperand{
								Raw:          c.Raw,
								Type:         c.Type,
								CacheMissing: c.CacheMissing,
							})
						}
						enc.EndRow(chunk.encoded)
						if len(row.Cells) > 0 {
							if cap(row.Cells) > cap(scratch) && cap(row.Cells) <= 512 {
								scratch = row.Cells
							}
							clear(scratch[:min(len(row.Cells), cap(scratch))])
						}
						continue
					}

					row, err := stream.readWithOptions(r.w, pos, firstCol, lastCol, nil, opts)
					if err != nil {
						readErr = err
						break
					}
					cellStart := len(chunk.cells)
					for i := range row.Cells {
						c := &row.Cells[i]
						chunk.cols = append(chunk.cols, c.Col)
						chunk.cells = append(chunk.cells, conditional.CellOperand{
							Raw:          c.Raw,
							Type:         c.Type,
							CacheMissing: c.CacheMissing,
						})
					}
					chunk.rows = append(chunk.rows, statDecodedRow{
						number:    row.Number,
						cellStart: cellStart,
						cellEnd:   len(chunk.cells),
					})
					if len(row.Cells) > 0 {
						if cap(row.Cells) > cap(scratch) && cap(row.Cells) <= 512 {
							scratch = row.Cells
						}
						clear(scratch[:min(len(row.Cells), cap(scratch))])
					}
				}
				if readErr != nil {
					chunk.err = readErr
					recordReadErr(readErr)
					cancelWorkers()
				} else if cancelErr != nil {
					chunk.err = cancelErr
				}
				doneCh <- chunk
			}
		}()
	}

	workersDone := make(chan struct{})
	go func() {
		wg.Wait()
		close(doneCh)
		<-dispatchDone
		close(workersDone)
	}()

	pending := make(map[int]*statDecodedChunk, slots)
	expectSeq := 0
	visited := 0
	var buildErr error

	consumeChunk := func(chunk *statDecodedChunk) error {
		if chunk.err != nil {
			return chunk.err
		}
		if useChunkEncode {
			if err := builder.ConsumeChunk(chunk.encoded); err != nil {
				return err
			}
			visited += chunk.encoded.RowCount()
			if r.statProgress != nil {
				r.statProgress(visited, total)
			}
			return nil
		}
		for i := range chunk.rows {
			row := chunk.rows[i]
			if err := builder.Next(row.number); err != nil {
				return err
			}
			for j := row.cellStart; j < row.cellEnd; j++ {
				builder.Set(chunk.cols[j], chunk.cells[j])
			}
			visited++
			if r.statProgress != nil && (visited%2048 == 0 || visited == total) {
				r.statProgress(visited, total)
			}
		}
		return nil
	}

	for expectSeq < numChunks && buildErr == nil {
		chunk, ok := <-doneCh
		if !ok {
			break
		}
		pending[chunk.seq] = chunk
		for {
			nextChunk, ready := pending[expectSeq]
			if !ready {
				break
			}
			delete(pending, expectSeq)
			if err := consumeChunk(nextChunk); err != nil {
				buildErr = err
				cancelWorkers()
				break
			}
			if useChunkEncode {
				nextChunk.encoded.Reset()
			} else {
				clear(nextChunk.cells)
				nextChunk.cells = nextChunk.cells[:0]
				nextChunk.cols = nextChunk.cols[:0]
				nextChunk.rows = nextChunk.rows[:0]
			}
			freeCh <- nextChunk
			expectSeq++
		}
	}

	cancelWorkers()
	<-workersDone

	if err := r.ctx.Err(); err != nil {
		return err
	}
	if buildErr != nil {
		if errors.Is(buildErr, context.Canceled) && firstReadErr != nil {
			return firstReadErr
		}
		return buildErr
	}
	if firstReadErr != nil {
		return firstReadErr
	}
	if expectSeq != numChunks {
		return errors.New("条件统计并行解码提前中断")
	}
	return builder.Finish()
}
