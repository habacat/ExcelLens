package workbook

import (
	"context"
	"errors"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"

	"excellens/internal/conditional"
	"excellens/internal/formats"
	"excellens/internal/styles"
)

// ConditionalPresentation is a derived view. Source Raw, Display, Type,
// Style, Ref, formula/cache state and rich text remain unchanged.
type ConditionalPresentation struct {
	ConditionalFormatResult
	Visual     *VisualStyle `json:"visual,omitempty"`
	Display    *string      `json:"display,omitempty"`
	ValueColor *string      `json:"valueColor,omitempty"`
}

type conditionalAddress struct{ row, col int }
type conditionalRangeKey struct{ r1, c1, r2, c2 int }

type conditionalRead struct {
	statBindings                     map[boundStatKey]boundStatQuery
	statKeyBuf                       []byte
	statDepth                        int
	statistics                       *conditional.Index
	statNotice                       string
	statPending                      bool
	statNeedsBuild                   bool
	statDamaged                      bool
	readOnlyStats                    bool
	statsStatus                      string
	statProgress                     func(int, int)
	w                                *Workbook
	idx                              *SheetIndex
	ctx                              context.Context
	index                            *SourceConditionalFormats
	evaluator                        *ConditionalEvaluator
	stream                           indexedStream
	depScratch                       []CellData
	extraScratch                     []CellData
	row                              RowData
	first, last                      int
	selected                         map[int]struct{}
	columns                          []int
	active                           conditionalSourceRow
	batchRows                        []conditionalSourceRow
	batchStart                       int
	batchPositions                   map[int]int
	operandResolver                  ConditionalCellResolver
	batchFirst, batchLast            int
	batchSelected                    map[int]struct{}
	cache                            map[conditionalAddress]CellData
	foreignValues                    map[conditionalForeignAddress]CellData
	foreignOpens                     int
	rangeCache                       map[conditionalRangeKey]conditional.RangeData
	cacheBytes                       int
	remainingBytes, remainingCells   int
	dependencyReads, dependencyBytes int
}

func (w *Workbook) newConditionalRead(ctx context.Context, idx *SheetIndex, file *os.File, options RowReadOptions) (*conditionalRead, error) {
	if !options.ConditionalFormats {
		return nil, nil
	}
	capability, ok := formats.Lookup(w.Format)
	if !ok || !capability.ConditionalMetadata {
		return nil, nil
	}
	var meta SheetMeta
	for _, candidate := range w.Sheets {
		if candidate.Path == idx.SheetPath {
			meta = candidate
			break
		}
	}
	if meta.Path == "" {
		return nil, errors.New("条件呈现的工作表与源索引不匹配")
	}
	index, err := w.SourceConditionalFormats(ctx, meta, idx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		index = &SourceConditionalFormats{root: -1, notice: "条件格式元数据无法读取，原值保留：" + conditionalNotice(err.Error())}
	}
	if len(index.groups) == 0 && index.notice == "" {
		return nil, nil
	}
	r := &conditionalRead{
		w:             w,
		idx:           idx,
		ctx:           ctx,
		index:         index,
		evaluator:     index.NewEvaluator(ctx),
		stream:        indexedStream{f: file, idx: idx},
		depScratch:    make([]CellData, 0, 32),
		cache:         make(map[conditionalAddress]CellData),
		rangeCache:    make(map[conditionalRangeKey]conditional.RangeData),
		readOnlyStats: options.ConditionalStatsReadOnly,
		statsStatus:   options.ConditionalStatsStatus,
	}
	r.operandResolver = r.resolve
	r.evaluator.SetRangeResolver(r.resolveRange)
	r.evaluator.engine.ForeignCell = func(sheet string, row, col int) (conditional.CellOperand, string, error) {
		cell, notice, err := r.resolveForeignCell(sheet, row, col)
		return toConditionalOperand(cell), notice, err
	}
	if len(index.statistics) > 0 && idx.RowCount() >= formats.ConditionalStatsMinRows {
		r.evaluator.engine.StatHandler = r.indexedStatistic
		r.evaluator.nativeLookup = r.lookupNativeStatistic
	}
	r.columns = slices.Clone(options.Columns)
	if !slices.IsSorted(r.columns) {
		slices.Sort(r.columns)
	}
	r.columns = slices.Compact(r.columns)
	r.resetBudget()
	return r, nil
}

func conditionalNotice(s string) string {
	if len(s) <= formats.ConditionalNoticeBytes {
		return s
	}
	return strings.ToValidUTF8(s[:formats.ConditionalNoticeBytes], "") + "…"
}

func (r *conditionalRead) resetBudget() {
	r.foreignOpens = formats.ConditionalForeignOpens
	r.remainingBytes, r.remainingCells = formats.ConditionalReadBytes, formats.ConditionalReadCells
	r.dependencyReads, r.dependencyBytes = formats.ConditionalDependencyReads, formats.ConditionalDependencyXMLBytes
	r.evaluator.engine.ResetBudget()
}

func conditionalOperand(cell CellData) CellData {
	return CellData{Raw: cell.Raw, Type: cell.Type, CacheMissing: cell.CacheMissing, HasFormula: cell.HasFormula}
}

func (r *conditionalRead) batchHasColumn(col int) bool {
	if col < r.batchFirst || col > r.batchLast {
		return false
	}
	if r.batchSelected == nil {
		return true
	}
	_, ok := r.batchSelected[col]
	return ok
}

func (r *conditionalRead) cacheSingleCell(rowNum, col int, cell CellData) {
	key := conditionalAddress{rowNum, col}
	if _, exists := r.cache[key]; exists {
		return
	}
	cost := 512 + 2*(len(cell.Raw)+len(cell.Ref)+len(cell.Type))
	if len(r.cache) < formats.ConditionalDependencyReads && cost <= formats.ConditionalDependencyCacheBytes-r.cacheBytes {
		r.cache[key] = conditionalOperand(cell)
		r.cacheBytes += cost
	}
}

func (r *conditionalRead) resolve(row, col int) (CellData, bool, error) {
	if err := r.ctx.Err(); err != nil {
		return CellData{}, false, err
	}
	if row == r.row.Number && col >= r.first && col <= r.last {
		if _, included := r.selected[col]; r.selected == nil || included {
			return r.active.cell(col), true, nil // an omitted, read column is a proven blank
		}
	}
	if r.batchRows != nil && r.batchHasColumn(col) {
		if source, ok := r.batchRow(row); ok {
			return conditionalOperand(source.cell(col)), true, nil
		}
	}
	key := conditionalAddress{row, col}
	if cell, ok := r.cache[key]; ok {
		return cell, true, nil
	}
	position := r.idx.FindRowOffset(row)
	if position == r.idx.RowCount() || r.idx.RowAt(position).Number != row {
		return CellData{}, true, nil
	}
	offset := r.idx.RowAt(position)
	size := offset.End - offset.Start
	if r.dependencyReads == 0 || size <= 0 || size > int64(r.dependencyBytes) {
		return CellData{}, false, &conditional.DependencyUnavailableError{Reason: "条件格式引用超过本次读取容量，未用空白或零替代"}
	}
	r.dependencyReads--
	r.dependencyBytes -= int(size)
	data, err := r.stream.readWithOptions(r.w, position, col, col, nil, RowReadOptions{OmitRef: true, cellScratch: &r.depScratch})
	if err != nil {
		if r.ctx.Err() != nil {
			return CellData{}, false, r.ctx.Err()
		}
		return CellData{}, false, &conditional.DependencyUnavailableError{Reason: "条件格式引用读取失败，原值保留：" + conditionalNotice(err.Error())}
	}
	cell := CellData{}
	for _, candidate := range data.Cells {
		if candidate.Col == col {
			cell = candidate
			break
		}
	}
	clear(data.Cells)
	r.cacheSingleCell(row, col, cell)
	return cell, true, nil
}

func (r *conditionalRead) resolveRange(r1, c1, r2, c2 int) (conditional.RangeData, string, error) {
	if err := r.ctx.Err(); err != nil {
		return conditional.RangeData{}, "", err
	}
	key := conditionalRangeKey{r1, c1, r2, c2}
	if cached, ok := r.rangeCache[key]; ok {
		return cached, "", nil
	}
	width := c2 - c1 + 1
	totalArea := int64(r2-r1+1) * int64(width)
	// Fast path: range entirely within the currently loaded row window.
	if r1 == r2 && r1 == r.row.Number && c1 >= r.first && c2 <= r.last && r.selected == nil {
		out := conditional.RangeData{R1: r1, C1: c1, R2: r2, C2: c2}
		r.active.appendRange(&out, r1, c1, c2)
		out.BlankCount = totalArea - int64(len(out.Cells))
		return out, "", nil
	}
	startPos := r.idx.FindRowOffset(r1)
	endPos := r.idx.FindRowOffset(r2 + 1)
	occupiedRows := endPos - startPos
	if occupiedRows > formats.ConditionalDependencyReads || int64(occupiedRows)*int64(width) > int64(formats.ConditionalRangeCells) {
		return conditional.RangeData{}, "条件格式引用范围超过本次读取容量，未扫描整表", nil
	}
	out := conditional.RangeData{R1: r1, C1: c1, R2: r2, C2: c2}
	estBytes := 128
	batchCoversCols := r.batchRows != nil && c1 >= r.batchFirst && c2 <= r.batchLast && r.batchSelected == nil
	for pos := startPos; pos < endPos; pos++ {
		if err := r.ctx.Err(); err != nil {
			return conditional.RangeData{}, "", err
		}
		offset := r.idx.RowAt(pos)
		rowNum := offset.Number
		if rowNum == r.row.Number && c1 >= r.first && c2 <= r.last && r.selected == nil {
			estBytes += r.active.appendRange(&out, rowNum, c1, c2)
			continue
		}
		if batchCoversCols {
			if source, ok := r.batchRow(rowNum); ok {
				estBytes += source.appendRange(&out, rowNum, c1, c2)
				continue
			}
		}
		if width == 1 {
			if cached, ok := r.cache[conditionalAddress{rowNum, c1}]; ok {
				if cached.CacheMissing || cached.Type != "" || cached.Raw != "" {
					out.Cells = append(out.Cells, conditional.RangeCell{Row: rowNum, Col: c1, Cell: toConditionalOperand(cached)})
					estBytes += len(cached.Raw) + len(cached.Type)
				}
				continue
			}
		}
		size := offset.End - offset.Start
		if r.dependencyReads == 0 || size <= 0 || size > int64(r.dependencyBytes) {
			return conditional.RangeData{}, "条件格式引用超过本次读取容量，未用空白或零替代", nil
		}
		r.dependencyReads--
		r.dependencyBytes -= int(size)
		data, err := r.stream.readWithOptions(r.w, pos, c1, c2, nil, RowReadOptions{OmitRef: true, cellScratch: &r.depScratch})
		if err != nil {
			if r.ctx.Err() != nil {
				return conditional.RangeData{}, "", r.ctx.Err()
			}
			return conditional.RangeData{}, "条件格式引用读取失败，原值保留：" + conditionalNotice(err.Error()), nil
		}
		var singleFound CellData
		for _, cell := range data.Cells {
			if cell.Col < c1 || cell.Col > c2 {
				continue
			}
			if width == 1 && cell.Col == c1 {
				singleFound = cell
			}
			if !cell.CacheMissing && cell.Type == "" && cell.Raw == "" {
				continue
			}
			out.Cells = append(out.Cells, conditional.RangeCell{Row: rowNum, Col: cell.Col, Cell: toConditionalOperand(cell)})
			estBytes += len(cell.Raw) + len(cell.Type)
		}
		clear(data.Cells)
		if width == 1 {
			r.cacheSingleCell(rowNum, c1, singleFound)
		}
	}
	// Count backing-array capacity and retained source text before caching.
	estBytes += cap(out.Cells) * 512
	out.BlankCount = totalArea - int64(len(out.Cells))
	if len(r.rangeCache) < formats.ConditionalRangeCacheEntries && estBytes <= formats.ConditionalDependencyCacheBytes-r.cacheBytes {
		r.rangeCache[key] = out
		r.cacheBytes += estBytes
	}
	return out, "", nil
}

func (r *conditionalRead) apply(row *RowData, first, last int, selected map[int]struct{}) error {
	return r.applySource(row, indexConditionalRow(row.Cells), first, last, selected)
}

func (r *conditionalRead) applySource(row *RowData, source conditionalSourceRow, first, last int, selected map[int]struct{}) error {
	r.row, r.first, r.last, r.selected = *row, first, last, selected
	r.active = source
	extra := r.extraScratch[:0]
	rowSuffix := ""
	columns := r.columns
	count := last - first + 1
	if selected != nil {
		if len(columns) == 0 {
			for col := range selected {
				columns = append(columns, col)
			}
			sort.Ints(columns)
		}
		count = len(columns)
	}
	for at := 0; at < count; at++ {
		col := first + at
		if selected != nil {
			col = columns[at]
			if col < first || col > last {
				continue
			}
		}
		if err := r.ctx.Err(); err != nil {
			return err
		}
		notice := r.evaluator.prepare(row.Number, col)
		if notice == "" && len(r.evaluator.rules) == 0 {
			if selected == nil {
				at = r.evaluator.nextCol - first - 1
			}
			continue
		}
		if r.remainingCells == 0 {
			row.PresentationNotice = "条件格式超过本次显示格数容量，原文完整保留"
			break
		}
		r.remainingCells--
		position := source.position(col)
		var cell CellData
		if position >= 0 {
			cell = row.Cells[position]
		} else {
			if rowSuffix == "" {
				rowSuffix = strconv.Itoa(row.Number)
			}
			ref := ""
			if col >= 1 && col < len(nativeColumnNames) {
				ref = nativeColumnNames[col] + rowSuffix
			} else {
				ref = ColumnName(col) + rowSuffix
			}
			cell = CellData{Ref: ref, Col: col, Style: row.Style, PresentationOnly: true}
		}
		result, err := r.evaluator.evaluatePrepared(row.Number, col, toConditionalOperand(cell), r.operandResolver, notice)
		if err != nil {
			return err
		}
		if result == nil {
			continue
		}
		view := r.w.conditionalPresentation(cell, *result)
		encodedBytes := estimateCellPresentationJSONBytes(view)
		if encodedBytes > r.remainingBytes {
			row.PresentationNotice = "条件格式超过本次显示字节容量，原文完整保留"
			break
		}
		r.remainingBytes -= encodedBytes
		cell.Conditional = view
		if position >= 0 {
			row.Cells[position].Conditional = view
		} else {
			extra = append(extra, cell)
		}
	}
	row.Cells = source.withExtra(extra)
	clear(extra)
	r.extraScratch = extra[:0]
	return nil
}

// estimateCellPresentationJSONBytes returns a deterministic, conservative O(1)
// byte-size upper bound matching encoding/json output for ConditionalPresentation
// without allocating or marshaling JSON on every matching cell.
func estimateCellPresentationJSONBytes(p *ConditionalPresentation) int {
	if p == nil {
		return 4 // null
	}
	n := 2 + 8 + estimateDifferentialStyleJSONBytes(&p.Style) // {"style":...}
	if p.Bar != nil {
		n += 256 + estJSONStringBytes(p.Bar.Color) + estJSONStringBytes(p.Bar.AxisColor) + estJSONStringBytes(p.Bar.Border)
	}
	if p.Icon != nil {
		n += 48 + estJSONStringBytes(p.Icon.Set) + estJSONIntBytes(p.Icon.Index)
	}
	if p.HideValue {
		n += 18
	}
	if p.Matched != 0 {
		n += 11 + estJSONIntBytes(p.Matched) // ,"matched":N
	}
	if len(p.Priorities) > 0 {
		n += 15 // ,"priorities":[]
		for _, pr := range p.Priorities {
			n += estJSONIntBytes(pr) + 1
		}
	}
	if p.Notice != "" {
		n += 10 + estJSONStringBytes(p.Notice) // ,"notice":"..."
	}
	if p.Pending {
		n += 15 // ,"pending":true
	}
	if p.Visual != nil {
		n += 10 + estimateVisualStyleJSONBytes(p.Visual) // ,"visual":{...}
	}
	if p.Display != nil {
		n += 11 + estJSONStringBytes(*p.Display) // ,"display":"..."
	}
	if p.ValueColor != nil {
		n += 14 + estJSONStringBytes(*p.ValueColor) // ,"valueColor":"..."
	}
	return n
}

func estimateDifferentialStyleJSONBytes(s *DifferentialStyle) int {
	n := 2 + 7 + estimateRichFontJSONBytes(&s.Font) // {"font":{...}}
	if s.Background != nil {
		n += 14 + estJSONStringBytes(*s.Background) // ,"background":"..."
	}
	if s.Border != nil {
		n += 12 // ,"border":{}
		if s.Border.Top != nil {
			n += 7 + estimateBorderSideJSONBytes(s.Border.Top) // ,"top":{...}
		}
		if s.Border.Bottom != nil {
			n += 10 + estimateBorderSideJSONBytes(s.Border.Bottom) // ,"bottom":{...}
		}
		if s.Border.Left != nil {
			n += 8 + estimateBorderSideJSONBytes(s.Border.Left) // ,"left":{...}
		}
		if s.Border.Right != nil {
			n += 9 + estimateBorderSideJSONBytes(s.Border.Right) // ,"right":{...}
		}
	}
	if s.NumberFormat != nil {
		n += 22 + estJSONIntBytes(s.NumberFormat.ID) + 8 + estJSONStringBytes(s.NumberFormat.Code) + 1
	}
	if s.Horizontal != nil {
		n += 14 + estJSONStringBytes(*s.Horizontal)
	}
	if s.Vertical != nil {
		n += 12 + estJSONStringBytes(*s.Vertical)
	}
	if s.Wrap != nil {
		n += 13 // ,"wrap":false
	}
	if s.Rotation != nil {
		n += 12 + estJSONIntBytes(*s.Rotation)
	}
	if s.Notice != "" {
		n += 10 + estJSONStringBytes(s.Notice)
	}
	return n
}

func estimateBorderSideJSONBytes(b *styles.DifferentialBorderSide) int {
	n := 2 // {}
	if b.Style != nil {
		n += 9 + estJSONStringBytes(*b.Style) // ,"style":"..."
	}
	if b.Color != nil {
		n += 9 + estJSONStringBytes(*b.Color) // ,"color":"..."
	}
	if b.AutoColor {
		n += 17 // ,"autoColor":true
	}
	return n
}

func estimateRichFontJSONBytes(f *RichFont) int {
	n := 2 // {}
	if f.Name != "" {
		n += 8 + estJSONStringBytes(f.Name) // ,"name":"..."
	}
	if f.Size != 0 {
		n += 8 + 24 // ,"size":<float64>
	}
	if f.Color != "" {
		n += 9 + estJSONStringBytes(f.Color) // ,"color":"..."
	}
	if f.AutoColor {
		n += 17 // ,"autoColor":true
	}
	if f.Bold != nil {
		n += 13 // ,"bold":false
	}
	if f.Italic != nil {
		n += 15 // ,"italic":false
	}
	if f.Strike != nil {
		n += 15 // ,"strike":false
	}
	if f.Underline != "" {
		n += 13 + estJSONStringBytes(f.Underline) // ,"underline":"..."
	}
	if f.Vertical != "" {
		n += 12 + estJSONStringBytes(f.Vertical) // ,"vertical":"..."
	}
	return n
}

func estimateVisualStyleJSONBytes(v *VisualStyle) int {
	n := 2 // {}
	if v.ShortDate != "" {
		n += 13 + estJSONStringBytes(v.ShortDate)
	}
	if v.NumFmtID != 0 {
		n += 12 + estJSONIntBytes(v.NumFmtID)
	}
	if v.Color != "" {
		n += 9 + estJSONStringBytes(v.Color)
	}
	if v.Background != "" {
		n += 14 + estJSONStringBytes(v.Background)
	}
	if v.FontName != "" {
		n += 12 + estJSONStringBytes(v.FontName)
	}
	if v.FontSize != 0 {
		n += 12 + 24
	}
	if v.Bold {
		n += 12 // ,"bold":true
	}
	if v.Italic {
		n += 14 // ,"italic":true
	}
	if v.Underline {
		n += 17 // ,"underline":true
	}
	if v.UnderlineStyle != "" {
		n += 18 + estJSONStringBytes(v.UnderlineStyle)
	}
	if v.FontVertical != "" {
		n += 16 + estJSONStringBytes(v.FontVertical)
	}
	if v.Strike {
		n += 14 // ,"strike":true
	}
	if v.Horizontal != "" {
		n += 14 + estJSONStringBytes(v.Horizontal)
	}
	if v.Vertical != "" {
		n += 12 + estJSONStringBytes(v.Vertical)
	}
	if v.Wrap {
		n += 12 // ,"wrap":true
	}
	if v.Rotation != 0 {
		n += 12 + estJSONIntBytes(v.Rotation)
	}
	if v.BorderTop != "" {
		n += 13 + estJSONStringBytes(v.BorderTop)
	}
	if v.BorderBottom != "" {
		n += 16 + estJSONStringBytes(v.BorderBottom)
	}
	if v.BorderLeft != "" {
		n += 14 + estJSONStringBytes(v.BorderLeft)
	}
	if v.BorderRight != "" {
		n += 15 + estJSONStringBytes(v.BorderRight)
	}
	return n
}

func estJSONIntBytes(v int) int {
	n := 1
	if v < 0 {
		n++
		if v == -1<<63 {
			return 20
		}
		v = -v
	}
	for v >= 10 {
		v /= 10
		n++
	}
	return n
}

func estJSONStringBytes(s string) int {
	n := len(s) + 2
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c == '<' || c == '>' || c == '&' {
			n += 5
		} else if c == '"' || c == '\\' {
			n++
		} else if c == 0xe2 && i+2 < len(s) && s[i+1] == 0x80 && (s[i+2] == 0xa8 || s[i+2] == 0xa9) {
			n += 3
		}
	}
	return n
}

func (w *Workbook) conditionalPresentation(cell CellData, result ConditionalFormatResult) *ConditionalPresentation {
	p := &ConditionalPresentation{ConditionalFormatResult: result}
	if result.Style.Empty() {
		return p
	}
	visual := VisualStyle{}
	if cell.Style >= 0 && cell.Style < len(w.VisualStyles) {
		visual = w.VisualStyles[cell.Style]
	}
	v, display, valueColor, notice := styles.ApplyDifferential(visual, result.Style, cell.Raw, cell.Type, cell.CacheMissing, w.Date1904)
	p.Visual = v
	p.Display = display
	p.ValueColor = valueColor
	if notice != "" {
		p.Notice = joinConditionalNotice(p.Notice, notice)
	}
	return p
}

func joinConditionalNotice(a, b string) string {
	if a == "" {
		return b
	}
	return conditionalNotice(a + "；" + b)
}
