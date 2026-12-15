/**
 * Grid viewport rendering pipeline façade: virtual geometry & canvas sizing,
 * tile fetching/projection/scheduling, cache lifecycle, initial preview, and
 * delegation to ViewportDomRenderer and ViewportSelectionOverlay.
 */
import { t as localize } from '../core/i18n.ts';
import type { MergeRange, SelectionArea } from '../contracts/common.ts';
import type { CellData, RowData, SheetViewportResponse } from '../contracts/workbook.ts';
import { errorMessage } from '../core/display-format.ts';
import { byId, requireEl } from '../core/dom.ts';
import { decodeSheetPreview, decodeSheetViewport } from '../core/viewport-response.ts';
import { CellPresenter } from './cell-view.ts';
import { fontStack } from './display-font.ts';
import {
  effectiveFreeze,
  invalidateGridClientSize,
  readGridClientSize,
  refreshGridClientSize,
} from './freeze.ts';
import { loadSheetGeometry } from './columns.ts';
import { BASE_COL, BASE_ROW, Geometry } from './geometry.ts';
import { GridAppearance } from './grid-appearance.ts';
import { GridSizing } from './grid-sizing.ts';
import type { SelectionHighlight } from './multi-selection.ts';
import { hyperlinkVisitKey } from './navigation.ts';
import { RowVisibility } from './row-visibility.ts';
import type {
  FilterViewport,
  GridCellElement,
  ViewportEntry,
  ViewportRequest,
  ViewportRequestPosition,
} from './state.ts';
import {
  prepareTile,
  type TileCacheEntry,
  sameViewportRows,
  viewportCoversVisible,
  viewportHasHeadroom,
  viewportKey as makeViewportKey,
} from './viewport-cache.ts';
import { ViewportDomRenderer } from './viewport-dom-renderer.ts';
import { ViewportFallbackLayer } from './viewport-fallback.ts';
import { ViewportScheduler, type SchedulerItem } from './viewport-scheduler.ts';
import { ViewportSelectionOverlay } from './viewport-selection-overlay.ts';
import {
  DOM_MARGIN_BUDGET,
  HEADER_BASE,
  MAX_COLS_PER_REQUEST,
  PREFETCH_CELL_BUDGET,
  TEXT_SPILL_LOOKAHEAD,
  VIEWPORT_CACHE_BUDGET,
  type GridColumnLayout,
  type ViewportPipelineDeps,
  type VisibleRectInfo,
} from './viewport-types.ts';

export { BASE_ROW, BASE_COL } from './geometry.ts';
export { fontStack, isKnownFont } from './display-font.ts';
export {
  HEADER_BASE,
  DOM_MARGIN_BUDGET,
  PREFETCH_CELL_BUDGET,
  TEXT_SPILL_LOOKAHEAD,
  MAX_ROWS_PER_REQUEST,
  MAX_COLS_PER_REQUEST,
  VIEWPORT_CACHE_BUDGET,
  sameRenderedCell,
  type GridColumnLayout,
  type FinishedCellTemplate,
  type VisibleRectInfo,
  type ReferenceOverlayArea,
  type ViewportPipelinePanels,
  type ViewportPipelineDeps,
} from './viewport-types.ts';

const reread = <T>(read: () => T): T => read();

interface TileJobItem extends SchedulerItem {
  readonly request: ViewportRequest;
  readonly sheet: string;
  readonly epoch: number;
  foreground?: boolean;
}

interface GridWorkJob {
  readonly entry: ViewportEntry;
  readonly resolve: () => void;
  readonly promise: Promise<void>;
  frame: number;
  queued: boolean;
  step(): void;
}

interface BrowserScheduler {
  postTask?(callback: () => void, options?: { readonly priority?: string }): Promise<void>;
}

function visibleColumns(hidden: ReadonlySet<number>, limit: number): RowVisibility | null {
  if (!hidden.size) return null;
  const ranges: { min: number; max: number }[] = [];
  for (const col of [...hidden].filter((c) => c <= limit).sort((a, b) => a - b)) {
    const last = ranges.at(-1);
    if (last?.max === col - 1) last.max = col;
    else ranges.push({ min: col, max: col });
  }
  return new RowVisibility(limit, ranges);
}

export class ViewportPipeline {
  readonly sizing: GridSizing;
  readonly appearance: GridAppearance;
  private readonly d: ViewportPipelineDeps;
  public readonly cellPresenter: CellPresenter;
  public readonly frozenPresenter: CellPresenter;
  public readonly scheduler: ViewportScheduler<TileJobItem, TileCacheEntry | undefined>;
  public rowHeadWidth = 26;
  private bytesPerCell = 240;
  private columnVisibility: RowVisibility | null = null;
  private columnVisibilityKey = '';
  public foregroundLookups = 0;
  public foregroundHits = 0;
  private readonly fallback: ViewportFallbackLayer;
  private readonly overlay: ViewportSelectionOverlay;
  private readonly dom: ViewportDomRenderer;
  private gridWork: GridWorkJob | null = null;
  private lastViewportDemand: ViewportRequest | null = null;

  constructor(deps: ViewportPipelineDeps) {
    this.d = deps;
    this.appearance = new GridAppearance({
      S: deps.S,
      api: deps.api,
      colName: deps.colName,
      toast: deps.toast,
      rowTop: (row) => this.rowTop(row),
      colLeft: (col) => this.colLeft(col),
      activeMerge: (row, col) => this.activeMerge(row, col),
      nextVisibleRow: (row) => this.nextVisibleRow(row),
      repaint: () => {
        if (deps.S.previewOnly && deps.S.previewData && !deps.S.indexReady) {
          this.renderInitialPreview();
          return;
        }
        this.renderGridFromCurrentWindow();
        deps.getFrozenPanes().schedule(true);
      },
    });
    const presenterOptions = {
      state: deps.S,
      applyStyle: (node: HTMLElement, cell: Partial<CellData> | null | undefined) =>
        this.appearance.applyCellStyle(node, cell),
      colName: deps.colName,
      scale: () => this.scale(),
      fontStack,
      merge: (row: number, col: number) => this.activeMerge(row, col),
      richLimits: deps.fileFormats.richText,
      isHyperlinkVisited: (ref: string) =>
        Boolean(deps.S.sheet && deps.S.visitedHyperlinks.has(hyperlinkVisitKey(deps.S.sheet, ref))),
      numericPadding: (node: HTMLElement) =>
        node.classList.contains('auto-filter-header')
          ? 32
          : deps.S.showStyles && deps.fileFormats.source(deps.S.source?.format).styled
            ? 5 * this.scale()
            : 14,
    };
    this.cellPresenter = new CellPresenter(presenterOptions);
    this.frozenPresenter = new CellPresenter(presenterOptions);
    this.scheduler = new ViewportScheduler<TileJobItem, TileCacheEntry | undefined>((job, signal) =>
      this.readViewportTile(job, signal),
    );
    this.sizing = new GridSizing({
      S: deps.S,
      geometry: deps.geometry,
      api: deps.api,
      toast: deps.toast,
      colName: deps.colName,
      sourceColLimit: deps.sourceColLimit,
      scale: () => this.scale(),
      rowHeight: (row) => this.rowHeight(row),
      colWidth: (col) => this.colWidth(col),
      relayoutGrid: () => this.relayoutGrid(),
    });
    this.fallback = new ViewportFallbackLayer({
      state: deps.S,
      geometry: deps.geometry,
      motion: deps.motion,
      virtualScroll: deps.virtualScroll,
      tiles: deps.tiles,
      appearance: this.appearance,
      colName: deps.colName,
      editGrid: () => deps.panels.editCopy?.grid,
      rowHeadWidth: () => this.rowHeadWidth,
      headerHeight: () => this.headerHeight(),
      rowAtOffset: (offset) => this.rowAtOffset(offset),
      colAtOffset: (offset) => this.colAtOffset(offset),
      sourceRowTop: (row) => this.sourceRowTop(row),
      colWidth: (col) => this.colWidth(col),
      colLeft: (col) => this.colLeft(col),
      rowHeight: (row) => this.rowHeight(row),
      rowTop: (row) => this.rowTop(row),
      nextVisibleRow: (row) => this.nextVisibleRow(row),
      rowVisible: (row) => this.rowVisible(row),
      activeMerge: (row, col) => this.activeMerge(row, col),
      domReady: () => !this.gridWork,
      scheduleStylePaint: () => this.scheduleStylePaint(),
    });
    this.overlay = new ViewportSelectionOverlay({
      d: deps,
      cellPresenter: this.cellPresenter,
      rowHeadWidth: () => this.rowHeadWidth,
      headerHeight: () => this.headerHeight(),
      getVirtualScrollTop: () => this.getVirtualScrollTop(),
      sourceRowTop: (row) => this.sourceRowTop(row),
      rowTop: (row) => this.rowTop(row),
      colLeft: (col) => this.colLeft(col),
      colTotal: (count) => this.colTotal(count),
      sheetHeight: (count) => this.sheetHeight(count),
      rowVisible: (row) => this.rowVisible(row),
      activeMerge: (row, col) => this.activeMerge(row, col),
    });
    this.dom = new ViewportDomRenderer({
      d: deps,
      appearance: this.appearance,
      sizing: this.sizing,
      cellPresenter: this.cellPresenter,
      rowHeadWidth: () => this.rowHeadWidth,
      scale: () => this.scale(),
      headerHeight: () => this.headerHeight(),
      physicalCanvasHeight: (fullHeight, grid) => this.physicalCanvasHeight(fullHeight, grid),
      sourceRowTop: (row) => this.sourceRowTop(row),
      rowTop: (row) => this.rowTop(row),
      rowHeight: (row) => this.rowHeight(row),
      colLeft: (col) => this.colLeft(col),
      colWidth: (col) => this.colWidth(col),
      colTotal: (count) => this.colTotal(count),
      sheetHeight: (count) => this.sheetHeight(count),
      rowVisible: (row) => this.rowVisible(row),
      nextVisibleRow: (row) => this.nextVisibleRow(row),
      visibleSourceCount: (first, last) => this.visibleSourceCount(first, last),
      activeMerge: (row, col) => this.activeMerge(row, col),
      paintRangeCell: (node, row, col, visual) => this.overlay.paintRangeCell(node, row, col, visual),
      scheduleRangeFrames: () => this.overlay.scheduleRangeFrames(),
      paintRangeFrames: () => this.overlay.paintRangeFrames(),
      cancelGridWork: () => this.cancelGridWork(),
      hasGridWork: () => Boolean(this.gridWork),
      scheduleViewport: (force) => this.scheduleViewport(force),
    });
  }

  // ---- Geometry & Virtual Scroll ----

  scale(): number {
    return this.d.S.zoom / 100;
  }

  snapPixel(value: number): number {
    const ratio = window.devicePixelRatio || 1;
    return Math.round(value * ratio) / ratio;
  }

  headerHeight(): number {
    return this.snapPixel(HEADER_BASE * this.scale());
  }

  getVirtualScrollTop(): number {
    return this.d.virtualScroll.logical(requireEl('grid').scrollTop);
  }

  scrollTopToPhysical(logical: number): number {
    return this.d.virtualScroll.physical(logical);
  }

  setVirtualScrollTop(logical: number): void {
    requireEl('grid').scrollTop = this.scrollTopToPhysical(logical);
  }

  updateGeometryBase(): void {
    this.d.geometry.rows.setBase(this.d.S.sourceDefaultRow || BASE_ROW);
  }

  physicalCanvasHeight(fullHeight: number, grid: HTMLElement): number {
    const physical = this.d.virtualScroll.configure(fullHeight, readGridClientSize(grid).height);
    this.d.S.virtualScrollScale = this.d.virtualScroll.scale;
    return physical;
  }

  sourceRowTop(row: number): number {
    return this.d.geometry.rows.paintOffset(row, this.scale(), window.devicePixelRatio || 1);
  }

  sourceRowHeight(row: number): number {
    return this.sourceRowTop(row + 1) - this.sourceRowTop(row);
  }

  rowTop(row: number): number {
    return this.d.S.filtered
      ? this.snapPixel((row - 1) * this.d.geometry.rows.base * this.scale())
      : this.sourceRowTop(row);
  }

  rowHeight(row = 0): number {
    return row ? this.rowTop(row + 1) - this.rowTop(row) : this.d.geometry.rows.base * this.scale();
  }

  colWidth(col = 0): number {
    return col
      ? this.d.geometry.cols.paintSize(col, this.scale(), window.devicePixelRatio || 1)
      : this.d.geometry.cols.base * this.scale();
  }

  colLeft(col: number): number {
    return this.d.geometry.cols.paintOffset(col, this.scale(), window.devicePixelRatio || 1);
  }

  rowAtOffset(y: number, filtered = this.d.S.filtered): number {
    return filtered
      ? Math.max(1, Math.floor(y / this.rowHeight()) + 1)
      : this.d.geometry.rows.at(Math.max(0, y) / this.scale());
  }

  colAtOffset(x: number): number {
    return this.d.geometry.cols.at(Math.max(0, x) / this.scale());
  }

  rowTotal(count: number): number {
    return this.rowTop(count + 1);
  }

  rowVisible(row: number): boolean {
    return !this.d.S.rowVisibility || this.d.S.rowVisibility.visible(row);
  }

  nextVisibleRow(row: number): number {
    return this.d.S.rowVisibility ? this.d.S.rowVisibility.next(row) : Math.max(1, row);
  }

  previousVisibleRow(row: number): number {
    return this.d.S.rowVisibility ? this.d.S.rowVisibility.previous(row) : Math.max(0, row);
  }

  advanceVisibleRow(row: number, delta: number): number {
    return this.d.S.rowVisibility
      ? this.d.S.rowVisibility.advance(row, delta)
      : Math.max(1, Math.min(this.d.sourceRowLimit(), row + delta));
  }

  visibleSourceCount(first: number, last: number): number {
    return this.d.S.rowVisibility
      ? this.d.S.rowVisibility.count(first, last)
      : Math.max(0, last - first + 1);
  }

  filteredBodyCount(candidate?: FilterViewport, pinnedRows = this.d.getFrozenPanes().effective().rows): number {
    const { S } = this.d;
    const rows = candidate ? candidate.rows : S.rowView;
    if (rows?.filterId === (candidate?.filterId ?? S.filterId)) {
      const pinnedCount = (rows.matchedPinnedRows ?? []).filter((r) => r <= pinnedRows).length;
      return Math.max(0, rows.totalRows - pinnedCount);
    }
    return candidate?.matchedRows ?? S.filterTotal;
  }

  sheetHeight(count: number): number {
    return (
      this.rowTotal(count) +
      (this.d.S.filtered ? this.sourceRowTop(this.d.getFrozenPanes().effective().rows + 1) : 0)
    );
  }

  colTotal(count: number): number {
    return this.colLeft(count + 1);
  }

  // ---- Canvas Sizing & Resize / AutoFit ----

  syncFreezeScrollGutters(): void {
    const grid = requireEl('grid');
    const clientWidth = grid.clientWidth;
    const clientHeight = grid.clientHeight;
    refreshGridClientSize(grid, clientWidth, clientHeight);
    const vertical = Math.max(0, grid.offsetWidth - clientWidth - grid.clientLeft);
    const horizontal = Math.max(0, grid.offsetHeight - clientHeight - grid.clientTop);
    const region = document.querySelector<HTMLElement>('.grid-region');
    if (region) {
      region.style.setProperty('--grid-v-scrollbar', `${vertical}px`);
      region.style.setProperty('--grid-h-scrollbar', `${horizontal}px`);
    }
    this.d.syncTableColumnHeaders();
  }

  updateCanvasSize(): void {
    const { S, panels } = this.d;
    if (S.filtered) S.filterTotal = this.filteredBodyCount();
    const rows = S.filtered ? Math.max(0, S.filterTotal) : S.maxRow;
    this.updateGeometryBase();
    this.rowHeadWidth = Geometry.rowHeaderWidth(S.maxRow, window.devicePixelRatio || 1);
    const width = this.rowHeadWidth + this.colTotal(S.maxCol);
    const height = this.headerHeight() + this.sheetHeight(rows);
    const canvas = requireEl('gridCanvas');
    const grid = requireEl('grid');
    invalidateGridClientSize(grid);
    const gridSize = readGridClientSize(grid);
    refreshGridClientSize(grid, gridSize.width, gridSize.height);
    const oldLogicalScroll = this.getVirtualScrollTop();
    const canvasWidthPx = `${Math.max(width, gridSize.width)}px`;
    canvas.style.width = canvasWidthPx;
    canvas.style.height = `${this.physicalCanvasHeight(height, grid)}px`;
    this.setVirtualScrollTop(oldLogicalScroll);
    this.followGridScroll(true);
    canvas.style.setProperty('--canvas-width', canvasWidthPx);
    canvas.style.setProperty('--row-height', `${this.rowHeight()}px`);
    canvas.style.setProperty('--col-width', `${this.colWidth()}px`);
    canvas.style.setProperty('--header-height', `${this.headerHeight()}px`);
    canvas.style.setProperty('--row-header-width', `${this.rowHeadWidth}px`);
    requireEl('columnHeaders').style.height = `${this.headerHeight()}px`;
    const rowsLayer = requireEl('rowsLayer');
    rowsLayer.style.top = `${this.headerHeight()}px`;
    rowsLayer.style.width = `${width}px`;
    requireEl('gridStatus').textContent = localize('ui.viewportPipeline.usedAread2284fe', {
      detail: S.sheet ?? '',
      dimension: S.dimension,
    });
    this.syncFreezeScrollGutters();
    panels.pictures?.schedule();
  }

  relayoutGrid(): void {
    this.invalidateViewport({ preserveDOM: true });
    this.updateCanvasSize();
    const frozenPanes = this.d.getFrozenPanes();
    frozenPanes.reset({ preserveDOM: true });
    frozenPanes.schedule(true);
    this.scheduleViewport(true);
    this.paintRangeFrames();
  }

  ensureExtent(row: number, col: number): void {
    const { S, sourceRowLimit, sourceColLimit } = this.d;
    if (!S.indexReady) return;
    const neededRows = Math.min(sourceRowLimit(), Math.max(S.maxRow, row + 18));
    const neededCols = Math.min(sourceColLimit(), Math.max(S.maxCol, col + 3));
    if (neededRows !== S.maxRow || neededCols !== S.maxCol) {
      S.maxRow = neededRows;
      S.maxCol = neededCols;
      this.updateCanvasSize();
    }
  }

  // ---- Viewport Tile Request, Projection & Scheduling ----

  private columnOrder(): RowVisibility | null {
    const { S, geometry } = this.d;
    if (!S.hiddenColumns.size) return null;
    const key = `${geometry.cols.version}|${S.maxCol}`;
    if (this.columnVisibilityKey !== key) {
      this.columnVisibility = visibleColumns(S.hiddenColumns, S.maxCol);
      this.columnVisibilityKey = key;
    }
    return this.columnVisibility;
  }

  viewportContext(): string {
    const { S, panels } = this.d;
    const rev = panels.editCopy?.grid.active
      ? String(panels.editCopy.data?.document?.revision ?? 0)
      : '';
    return `${S.book}|${S.workbookKey}|${S.sheet ?? ''}|${rev}`;
  }

  viewportKey(request: ViewportRequest): string {
    return makeViewportKey(this.d.S.sheetEpoch, request);
  }

  windowContains(request: ViewportRequest): boolean {
    return viewportCoversVisible(this.d.S.window, request);
  }

  private viewportBand(
    base: Omit<
      ViewportRequest,
      | 'r1'
      | 'r2'
      | 'c1'
      | 'c2'
      | 'displayStart'
      | 'displayEnd'
      | 'row'
      | 'offset'
      | 'limit'
      | 'startCol'
      | 'cols'
      | 'selectedCols'
      | 'leadRow'
      | 'leadCol'
    >,
    rawR1: number,
    rawR2: number,
    rawC1: number,
    rawC2: number,
  ): ViewportRequest {
    const rowCount = base.rowCount ?? 0;
    const colCount = base.colCount ?? 0;
    const rowOrder = base.rowOrder;
    const colOrder = base.colOrder;
    const r1 = Math.max(1, Math.min(rowCount || 1, rawR1));
    const r2 = Math.max(r1, Math.min(rowCount || 1, rawR2));
    const c1 = Math.max(1, Math.min(colCount || 1, rawC1));
    const c2 = Math.max(c1, Math.min(colCount || 1, rawC2));
    const displayStart = rowOrder?.at(r1 - 1) ?? r1;
    const displayEnd = rowCount ? (rowOrder?.at(r2 - 1) ?? r2) : displayStart - 1;
    const selectedCols = colOrder
      ? Array.from({ length: c2 - c1 + 1 }, (_, i) => colOrder.at(c1 + i - 1))
      : null;
    return {
      ...base,
      r1,
      r2,
      c1,
      c2,
      displayStart,
      displayEnd,
      row: displayStart,
      offset: r1 - 1,
      limit: r2 - r1 + 1,
      startCol: selectedCols?.[0] ?? c1,
      cols: c2 - c1 + 1,
      selectedCols,
      leadRow: displayStart,
      leadCol: selectedCols?.[0] ?? c1,
    };
  }

  getViewportRequest(candidate?: FilterViewport): ViewportRequest {
    const { S, motion, getFrozenPanes } = this.d;
    const grid = requireEl('grid');
    const gridSize = readGridClientSize(grid);
    const config = candidate?.config;
    const filtered = candidate ? Boolean(candidate.filterId) : S.filtered;
    const rows = candidate ? candidate.rows : S.rowView;
    const visibility = candidate?.visibility ?? S.rowVisibility;
    const rowOrder = filtered ? null : visibility;
    const scale = (config?.zoom ?? S.zoom) / 100;
    const ratio = window.devicePixelRatio || 1;
    const header = this.snapPixel(HEADER_BASE * scale);
    const freeze = config?.freeze ?? S.freeze;
    let geometry = this.d.geometry;
    let colOrder: RowVisibility | null;
    // A named view can have an entirely different first screen. Measure it
    // off-grid so the visible geometry and column cache stay usable on failure.
    if (config || (candidate && visibility?.hidden !== S.rowVisibility?.hidden &&
      (visibility?.hidden.length || S.rowVisibility?.hidden.length))) {
      geometry = new Geometry(geometry.rows.max, geometry.cols.max);
      const layout = config?.layout ?? { rows: S.rowSizes, cols: S.columnWidths,
        columnMode: S.columnMode, columnVisibility: S.columnOverrides };
      const hidden = loadSheetGeometry(geometry, S, layout, this.d.sourceColLimit(), BASE_ROW, BASE_COL);
      geometry.rows.setHidden(visibility?.hidden);
      colOrder = visibleColumns(hidden, S.maxCol);
    } else {
      colOrder = this.columnOrder();
    }
    const pinned = candidate ? effectiveFreeze(freeze, gridSize, header, this.rowHeadWidth,
      (i) => geometry.rows.paintSize(i, scale, ratio), (i) => geometry.cols.paintSize(i, scale, ratio))
      : getFrozenPanes().effective();
    const w = Math.max(1, gridSize.width - this.rowHeadWidth);
    const h = Math.max(1, gridSize.height - header);
    const top = candidate ? 0 : this.getVirtualScrollTop();
    const left = candidate ? 0 : grid.scrollLeft;
    const ph = geometry.rows.paintOffset(pinned.rows + 1, scale, ratio);
    const pw = geometry.cols.paintOffset(pinned.cols + 1, scale, ratio);
    const rowCount = filtered
      ? this.filteredBodyCount(candidate, pinned.rows)
      : rowOrder?.count(1, S.maxRow) ?? S.maxRow;
    if (!candidate && filtered) S.filterTotal = rowCount;
    const colCount = colOrder ? colOrder.length : S.maxCol;
    const rowRank = (px: number): number => {
      const row = filtered ? Math.max(1, Math.floor(px / (geometry.rows.base * scale)) + 1)
        : geometry.rows.at(Math.max(0, px) / scale);
      return Math.min(rowCount || 1, rowOrder ? rowOrder.before(row) + 1 : row);
    };
    const colRank = (px: number): number => {
      const col = geometry.cols.at(Math.max(0, px) / scale);
      return Math.min(colCount || 1, colOrder ? colOrder.before(col) + 1 : col);
    };
    const y0 = top + (filtered ? 0 : ph);
    const y1 = top + h - (filtered ? ph : 0);
    const x0 = left + pw;
    const x1 = left + w;
    const v1 = rowRank(y0);
    const v2 = Math.max(v1, rowRank(y1 - 0.01));
    const u1 = colRank(x0);
    const u2 = Math.max(u1, colRank(x1 - 0.01));
    const visibleStart = rowOrder?.at(v1 - 1) ?? v1;
    const visibleEnd = rowCount ? (rowOrder?.at(v2 - 1) ?? v2) : 0;
    const visibleColStart = colOrder?.at(u1 - 1) ?? u1;
    const visibleColEnd = colCount ? (colOrder?.at(u2 - 1) ?? u2) : 0;
    const position: ViewportRequestPosition = {
      x: left,
      y: top,
      physical: candidate ? 0 : grid.scrollTop,
      w: w + this.rowHeadWidth,
      h: h + header,
      pinned,
      ph,
      pw,
    };
    const base = {
      position,
      freeze,
      book: S.book,
      workbookKey: S.workbookKey,
      sheet: S.sheet,
      context: this.viewportContext(),
      filtered,
      filterId: candidate?.filterId ?? (filtered ? S.filterId : ''),
      viewId: rows?.id ?? '',
      excludeThroughRow: filtered ? pinned.rows : 0,
      rowOrder,
      colOrder,
      rowCount,
      colCount,
      visibleStart,
      visibleEnd,
      visibleColStart,
      visibleColEnd,
    };
    const rowStep = Math.max(
      1,
      Math.min(
        4,
        Math.floor((DOM_MARGIN_BUDGET / (u2 - u1 + TEXT_SPILL_LOOKAHEAD + 6) - (v2 - v1 + 1)) / 3),
      ),
    );
    const r1 = Math.floor((v1 - 1) / rowStep) * rowStep + 1 - rowStep;
    const r2 = Math.ceil(v2 / rowStep) * rowStep + rowStep;
    const now = performance.now();
    const lead = motion.predict(w, h, now);
    const moving =
      !candidate && motion.time !== null &&
      now - motion.time < 280 &&
      Math.abs(motion.dx) < w * 1.5 &&
      Math.abs(motion.dy) < h * 1.5;
    const vx = moving ? motion.vx : 0;
    const vy = moving ? motion.vy : 0;
    const renderHorizon = Math.max(48, Math.min(220, motion.renderMs + 36));
    const colLead = Math.min(w * 0.4, Math.abs(vx) * Math.min(72, renderHorizon));
    const mountRank = Math.max(
      1,
      Math.min(Math.floor((u1 - 1) / 4) * 4 - 1, colRank(x0 - (vx < 0 ? colLead : 0))),
    );
    const mountEnd = Math.max(
      Math.ceil(u2 / 4) * 4 + 3,
      colRank(x1 + (vx > 0 ? colLead : 0)),
    );
    const cellRoom = Math.max(
      0,
      Math.floor(DOM_MARGIN_BUDGET / (mountEnd - mountRank + 1)) - (r2 - r1 + 1),
    );
    const rowLead = Math.min(h * 0.55, Math.abs(vy) * Math.min(72, renderHorizon));
    const mountR1 = Math.min(r1, Math.max(r1 - cellRoom, rowRank(y0 - (vy < 0 ? rowLead : 0))));
    const mountR2 = Math.max(r2, Math.min(r2 + cellRoom, rowRank(y1 + (vy > 0 ? rowLead : 0))));
    const req = this.viewportBand(base, mountR1, mountR2, mountRank - TEXT_SPILL_LOOKAHEAD, mountEnd);
    const reqR1 = req.r1 ?? 1;
    const reqR2 = req.r2 ?? reqR1;
    const reqC2 = req.c2 ?? mountEnd;
    const aheadR = vy > 0 ? v2 + 0.6 * (reqR2 - v2) : v1 - 0.6 * (v1 - reqR1);
    const aheadC = vx > 0 ? u2 + 0.6 * (reqC2 - u2) : u1 - 0.6 * (u1 - mountRank);
    const headRow = Math.max(1, Math.round(aheadR));
    const headCol = Math.max(1, Math.round(aheadC));
    let tileRows = Math.min(
      96,
      Math.max(32, Math.ceil(h / Math.max(10, geometry.rows.base * scale) / 16) * 32),
    );
    const tileCols = Math.min(
      48,
      Math.max(16, Math.ceil(w / Math.max(16, geometry.cols.base * scale) / 12) * 16),
    );
    while (tileRows * tileCols * this.bytesPerCell > VIEWPORT_CACHE_BUDGET / 8 && tileRows > 4) {
      tileRows = Math.ceil(tileRows / 2);
    }
    return {
      ...req,
      mountColStart: colOrder?.at(mountRank - 1) ?? mountRank,
      visibleRanks: [v1, v2, u1, u2],
      leadRow: rowOrder?.at(headRow - 1) ?? headRow,
      leadCol: colOrder?.at(headCol - 1) ?? headCol,
      prediction: [
        rowRank(y0 - lead.y[0]),
        rowRank(y1 + lead.y[1]),
        colRank(x0 - lead.x[0]),
        colRank(x1 + lead.x[1]),
      ],
      tileRows,
      tileCols,
    };
  }

  private mergeParts(req: ViewportRequest) {
    if (req.mergeParts) return req.mergeParts;
    const { mergedCells } = this.d;
    const groups = new Map<number, Set<number>>();
    const anchors = new Map<number, number[]>();
    const right = req.selectedCols?.at(-1) ?? req.startCol + req.cols - 1;
    if (!req.filtered && mergedCells.root) {
      for (const m of mergedCells.intersect(
        req.displayStart,
        req.displayEnd,
        req.mountColStart ?? req.startCol,
        right,
      )) {
        if (!this.activeMerge(m.row, m.col, req) || req.colOrder?.visible(m.col) === false) continue;
        if (m.row < req.displayStart || m.col < req.startCol) {
          let list = anchors.get(m.row);
          if (!list) {
            list = [];
            anchors.set(m.row, list);
          }
          list.push(m.col);
        }
        for (const r of [m.row, m.endRow]) {
          for (const c of [m.col, m.endCol]) {
            if (
              (req.rowOrder && !req.rowOrder.visible(r)) ||
              req.colOrder?.visible(c) === false ||
              (r >= req.displayStart && r <= req.displayEnd && c >= req.startCol && c <= right)
            ) {
              continue;
            }
            let set = groups.get(r);
            if (!set) {
              set = new Set<number>();
              groups.set(r, set);
            }
            set.add(c);
          }
        }
      }
    }
    const parts: ViewportRequest[] = [];
    for (const [row, set] of groups) {
      const columns = [...set].sort((a, b) => a - b);
      for (let i = 0; i < columns.length; i += MAX_COLS_PER_REQUEST) {
        const selectedCols = columns.slice(i, i + MAX_COLS_PER_REQUEST);
        parts.push({
          ...req,
          displayStart: row,
          displayEnd: row,
          row,
          limit: 1,
          startCol: selectedCols[0] ?? 1,
          cols: selectedCols.length,
          selectedCols,
        });
      }
    }
    req.mergeParts = { anchors, parts };
    return req.mergeParts;
  }

  private projectViewport(
    request: ViewportRequest,
    received?: readonly TileCacheEntry[],
  ): ViewportEntry | null {
    const { tiles } = this.d;
    const r1 = request.r1 ?? request.displayStart;
    const visuals = Array.from(
      { length: request.rowCount ? request.limit : 0 },
      (_, i) => request.rowOrder?.at(r1 + i - 1) ?? r1 + i,
    );
    const projected = tiles.project(request, visuals, received);
    if (!projected) return null;
    const bounds = {
      ...projected.bounds,
      startCol: Math.max(projected.bounds.startCol, request.mountColStart ?? projected.bounds.startCol),
    };
    const data: SheetViewportResponse = { ...projected.data };
    const { parts, anchors } = this.mergeParts(request);
    if (parts.length) {
      const lookup = tiles.reader(request, received);
      const rows = new Map<number, RowData>(data.rows.map((r) => [r.number, r]));
      for (const part of parts) {
        for (const col of part.selectedCols ?? []) {
          const sampled = lookup(part.row, col);
          if (!sampled) return null;
          let row = rows.get(part.row);
          if (!row) {
            row = { ...sampled.row, number: part.row, cells: [] };
            rows.set(part.row, row);
          }
          if (sampled.cell) row.cells.push(sampled.cell);
        }
      }
      data.rows = [...rows.values()];
      data.anchors = anchors;
    }
    return { request: projected.request, data, bounds };
  }

  private planViewport(
    request: ViewportRequest, needCurrent: boolean, scheduler = this.scheduler,
  ): Promise<TileCacheEntry[]> {
    const { S, tiles, motion } = this.d;
    const tileRows = request.tileRows ?? 32;
    const tileCols = request.tileCols ?? 16;
    const [pr1, pr2, pc1, pc2] = request.prediction ?? [1, 1, 1, 1];
    const reqR1 = request.r1 ?? 1;
    const reqR2 = request.r2 ?? reqR1;
    const reqC1 = request.c1 ?? 1;
    const reqC2 = request.c2 ?? reqC1;
    const current: TileJobItem[] = [];
    const predicted: TileJobItem[] = [];
    const resident: TileCacheEntry[] = [];
    const staged = scheduler !== this.scheduler;
    const first = (rank: number, step: number): number =>
      Math.floor((Math.max(1, rank) - 1) / step) * step + 1;
    const currentMinR = first(reqR1, tileRows);
    const currentMinC = first(reqC1, tileCols);
    const available = (r: number, c: number): boolean =>
      r >= currentMinR && r <= reqR2 && c >= currentMinC && c <= reqC2;
    const sheet = S.sheet ?? '';
    const add = (list: TileJobItem[], r: number, c: number): void => {
      const band = this.viewportBand(request, r, r + tileRows - 1, c, c + tileCols - 1);
      const key = this.viewportKey(band);
      const hit = staged && S.tilesSkippedConditional ? null : tiles.find(key, band, !staged);
      if (hit) {
        if (list === current) resident.push(hit);
      } else {
        list.push({ key, request: band, sheet, epoch: S.sheetEpoch });
      }
    };
    if (needCurrent) {
      for (const band of this.mergeParts(request).parts) {
        const key = this.viewportKey(band);
        const hit = staged && S.tilesSkippedConditional ? null : tiles.find(key, band, !staged);
        if (hit) resident.push(hit);
        else current.push({ key, request: band, sheet, epoch: S.sheetEpoch });
      }
      for (let r = currentMinR; r <= reqR2; r += tileRows) {
        for (let c = currentMinC; c <= reqC2; c += tileCols) add(current, r, c);
      }
    }
    // A staged filter has no speculative work and must not cancel requests
    // for the currently displayed grid while the user is still scrolling it.
    if (staged) {
      const results = scheduler.plan(current, []);
      return results.then((items) => resident.concat(items.filter((e): e is TileCacheEntry => Boolean(e))));
    }
    if (!needCurrent && motion.time !== null) {
      for (let r = currentMinR; r <= reqR2; r += tileRows) {
        for (let c = currentMinC; c <= reqC2; c += tileCols) add(predicted, r, c);
      }
    }
    const cap = Math.min(
      PREFETCH_CELL_BUDGET,
      Math.floor(VIEWPORT_CACHE_BUDGET / 4 / this.bytesPerCell),
    );
    const candidates: { readonly r: number; readonly c: number; readonly d: number }[] = [];
    for (let r = first(pr1, tileRows); r <= pr2; r += tileRows) {
      for (let c = first(pc1, tileCols); c <= pc2; c += tileCols) {
        if (!available(r, c)) {
          candidates.push({
            r,
            c,
            d:
              Math.abs(r - (motion.vy < 0 ? reqR1 : reqR2)) / tileRows +
              Math.abs(c - (motion.vx < 0 ? reqC1 : reqC2)) / tileCols,
          });
        }
      }
    }
    candidates.sort((a, b) => a.d - b.d);
    const allowance = Math.max(0, Math.floor(cap / (tileRows * tileCols)) - predicted.length);
    for (const { r, c } of candidates.slice(0, allowance)) add(predicted, r, c);
    return this.scheduler
      .plan(current, predicted.slice(0, Math.floor(cap / (tileRows * tileCols))))
      .then((results) =>
        resident.concat(results.filter((entry): entry is TileCacheEntry => Boolean(entry))),
      );
  }

  // ---- Fallback Style Tiles & Cache Lifecycle ----

  paintViewportFallback(req: ViewportRequest | null): void {
    if (!req) {
      const host = byId('viewportFallback');
      if (host) {
        for (const canvas of host.querySelectorAll('canvas')) {
          canvas.width = 0;
          canvas.height = 0;
        }
      }
    }
    this.fallback.paint(req);
  }

  updateViewportLoading(): void {
    const { S } = this.d;
    this.paintViewportFallback(
      S.indexReady && S.sheet ? (this.lastViewportDemand ?? this.getViewportRequest()) : null,
    );
  }

  scheduleStylePaint(): void {
    const { S } = this.d;
    if (!S.fallbackFrame) {
      S.fallbackFrame = requestAnimationFrame(() => {
        S.fallbackFrame = 0;
        this.updateViewportLoading();
      });
    }
  }

  releaseInactiveCaches(): void {
    const { S, tiles, getFrozenPanes } = this.d;
    this.dom.clearCaches();
    this.appearance.clearCache();
    this.sizing.clearCache();
    this.cellPresenter.clearCaches();
    this.frozenPresenter.clearCaches();
    getFrozenPanes().clearCache();
    tiles.clear();
    S.sheetViews.clear();
    S.sheetViewsBytes = 0;
    this.paintViewportFallback(null);
  }

  releaseOverlayBackground(): void {
    const { S } = this.d;
    if (S.viewportFrame) {
      cancelAnimationFrame(S.viewportFrame);
      S.viewportFrame = 0;
    }
    this.cancelGridWork();
    this.scheduler.reset();
    this.releaseInactiveCaches();
  }

  restoreFromOverlay(): void {
    const { S, getFrozenPanes } = this.d;
    if (!S.opened || !S.sheet) return;
    if (S.indexReady || S.previewOnly) {
      this.scheduleViewport(false);
      if (S.indexReady && (S.freeze.rows || S.freeze.cols)) {
        getFrozenPanes().schedule(false);
      }
    }
  }

  releaseForWelcome(): void {
    const { S, getFrozenPanes } = this.d;
    this.invalidateViewport({ preserveDOM: false });
    this.dom.resetFinishedCellContext();
    this.columnVisibility = null;
    this.sizing.clearCache();
    this.cellPresenter.clearCaches();
    this.frozenPresenter.clearCaches();
    getFrozenPanes().reset();
    S.sheetViews.clear();
    S.sheetViewsBytes = 0;
    S.cellMap.clear();
    S.rowNumberByVisual.clear();
    S.reusableSheetRows = null;
    S.reusableSheetData = null;
    if (S.rangeFrameRaf) {
      cancelAnimationFrame(S.rangeFrameRaf);
      S.rangeFrameRaf = 0;
    }
    byId('rangeFrames')?.replaceChildren();
    byId('formulaEntryFrames')?.replaceChildren();
    const tails = byId('crosshairTails');
    if (tails) {
      tails.hidden = true;
      tails.replaceChildren();
    }
  }

  invalidateViewport(options: { readonly preserveDOM?: boolean } = {}): void {
    const { preserveDOM = false } = options;
    const { S, motion, tiles } = this.d;
    S.previewAbort?.abort();
    S.previewAbort = null;
    S.previewOnly = false;
    S.previewData = null;
    cancelAnimationFrame(S.previewFrame);
    S.previewFrame = 0;
    cancelAnimationFrame(S.viewportFrame);
    S.viewportFrame = 0;
    this.paintViewportFallback(null);
    S.viewportForce = false;
    this.cancelGridWork();
    this.dom.clearCaches();
    this.appearance.clearCache();
    this.scheduler.reset();
    motion.reset();
    this.columnVisibilityKey = '';
    this.lastViewportDemand = null;
    clearTimeout(S.viewportRetryTimer);
    S.viewportRetryTimer = 0;
    S.viewportRetryAttempt = 0;
    ++S.viewportRequest;
    S.viewportData = null;
    tiles.clear();
    S.window = null;
    if (!preserveDOM) this.resetGridDOM();
  }

  private publishViewport(entry: ViewportEntry): void {
    const { S, syncFilteredSelection, getFrozenPanes } = this.d;
    S.window = entry.bounds;
    S.viewportData = entry;
    clearTimeout(S.viewportRetryTimer);
    S.viewportRetryTimer = 0;
    S.viewportRetryAttempt = 0;
    if (entry.request.filtered) {
      S.filterTotal = entry.data.totalRows;
      syncFilteredSelection(entry.request.excludeThroughRow);
    }
    const frozenPanes = getFrozenPanes();
    if (S.freeze.rows || S.freeze.cols || frozenPanes.base) frozenPanes.schedule();
    this.scheduleStylePaint();
  }

  cancelGridWork(): void {
    if (!this.gridWork) return;
    cancelAnimationFrame(this.gridWork.frame);
    this.gridWork.resolve();
    this.gridWork = null;
  }

  private paintViewportEntry(entry: ViewportEntry): void {
    this.renderGrid(entry.data, entry.request);
    this.publishViewport(entry);
  }

  private applyViewport(
    entry: ViewportEntry,
    sliced: boolean,
    urgent = false,
  ): Promise<void> | undefined {
    const { S, panels } = this.d;
    this.cancelGridWork();
    if (!sliced || panels.editCopy?.grid.active) {
      this.paintViewportEntry(entry);
      return undefined;
    }
    if (urgent) {
      const demand = entry.request;
      const keep = this.viewportBand(
        demand,
        (demand.r1 ?? 1) - 6,
        (demand.r2 ?? demand.displayEnd) + 6,
        (demand.c1 ?? 1) - 4,
        (demand.c2 ?? demand.startCol + demand.cols - 1) + 4,
      );
      const { displayStart, displayEnd, startCol } = keep;
      const endCol = keep.selectedCols?.at(-1) ?? startCol + keep.cols - 1;
      for (const [v, row] of S.renderedRows) {
        const anchors = entry.data.anchors?.get(v);
        if ((v < displayStart || v > displayEnd) && !anchors) {
          this.dom.retireRow(row);
          S.renderedRows.delete(v);
          S.rowNumberByVisual.delete(v);
          for (const node of row._xlCells?.values() ?? []) {
            if (node.dataset.ref) S.cellMap.delete(node.dataset.ref);
          }
          continue;
        }
        for (const [col, node] of row._xlCells ?? []) {
          if ((col >= startCol && col <= endCol) || anchors?.includes(col)) continue;
          node.remove();
          row._xlCells?.delete(col);
          if (node.dataset.ref) S.cellMap.delete(node.dataset.ref);
        }
      }
      if (S.window) {
        S.window = {
          ...S.window,
          displayStart: Math.max(displayStart, S.window.displayStart),
          displayEnd: Math.min(displayEnd, S.window.displayEnd),
          startCol: Math.max(S.window.startCol, startCol),
          endCol: Math.min(S.window.endCol, endCol),
        };
      }
    }
    const iterator = this.dom.gridSteps(entry.data, entry.request, true, urgent ? 24 : 6, urgent);
    let resolveFn: () => void = () => undefined;
    let rejectFn: (reason?: unknown) => void = () => undefined;
    const promise = new Promise<void>((ok, fail) => {
      resolveFn = ok;
      rejectFn = fail;
    });
    const browserScheduler = (window as { readonly scheduler?: BrowserScheduler }).scheduler;
    const job: GridWorkJob = {
      entry,
      resolve: resolveFn,
      promise,
      frame: 0,
      queued: false,
      step: () => {
        if (this.gridWork !== job) return;
        try {
          const latest = this.lastViewportDemand ?? entry.request;
          const b = entry.bounds;
          if (
            !sameViewportRows(b, latest) ||
            b.displayEnd < latest.visibleStart ||
            b.displayStart > latest.visibleEnd ||
            b.endCol < latest.visibleColStart ||
            b.startCol > latest.visibleColEnd
          ) {
            this.cancelGridWork();
            this.scheduleViewport();
            return;
          }
          if (!iterator.next().done) {
            if (!job.queued) {
              job.queued = true;
              const resume = (): void => {
                job.queued = false;
                job.step();
              };
              if (typeof browserScheduler?.postTask === 'function') {
                browserScheduler.postTask(resume, { priority: 'user-visible' }).catch(rejectFn);
              } else {
                job.frame = requestAnimationFrame(resume);
              }
            }
            return;
          }
          this.gridWork = null;
          this.publishViewport(entry);
          resolveFn();
          if (!viewportCoversVisible(b, latest)) this.scheduleViewport();
        } catch (error: unknown) {
          this.gridWork = null;
          rejectFn(error);
        }
      },
    };
    this.gridWork = job;
    job.step();
    return promise;
  }

  private mountCachedLeadingEdge(request: ViewportRequest): boolean {
    const { S, motion, toast, panels } = this.d;
    if (!S.window || !sameViewportRows(S.window, request) || panels.editCopy?.grid.active) {
      return false;
    }
    if (this.gridWork && viewportCoversVisible(this.gridWork.entry.bounds, request)) {
      if (!viewportCoversVisible(S.window, request)) this.gridWork.step();
      return true;
    }
    const ranks = request.visibleRanks;
    const prior = S.viewportData?.request;
    const pos = request.position;
    if (
      !ranks ||
      !prior ||
      !pos?.h ||
      !pos.w ||
      Math.abs(motion.dy) > pos.h * 1.5 ||
      Math.abs(motion.dx) > pos.w * 1.5
    ) {
      return false;
    }
    const [v1, v2, u1, u2] = ranks;
    const from = Math.max(1, u1 - (motion.vx < 0 ? 2 : 1));
    const core = this.viewportBand(
      request,
      v1 - (motion.vy < 0 ? 4 : 1),
      v2 + (motion.vy > 0 ? 4 : 1),
      from - TEXT_SPILL_LOOKAHEAD,
      u2 + (motion.vx > 0 ? 2 : 1),
    );
    core.mountColStart = request.colOrder?.at(from - 1) ?? from;
    this.foregroundLookups++;
    const entry = this.projectViewport(core);
    if (!entry) return false;
    this.foregroundHits++;
    this.applyViewport(entry, true, true)?.catch((error: unknown) => {
      toast(errorMessage(error), 'error');
    });
    return true;
  }

  scheduleViewport(force = false): void {
    const { S, toast } = this.d;
    if (S.previewOnly) {
      this.scheduleInitialPreview();
      return;
    }
    if (!S.indexReady || !S.sheet) return;
    S.viewportForce ||= force;
    const target = (this.lastViewportDemand = this.getViewportRequest());
    if (!S.viewportForce) {
      const covered = viewportCoversVisible(S.window, target);
      if (
        covered
          ? Boolean(this.gridWork) || viewportHasHeadroom(S.window, target)
          : this.mountCachedLeadingEdge(target)
      ) {
        void this.planViewport(target, false);
        this.paintViewportFallback(target);
        return;
      }
    }
    this.paintViewportFallback(target);
    if (S.viewportFrame) return;
    S.viewportFrame = requestAnimationFrame(() => {
      S.viewportFrame = 0;
      const shouldForce = S.viewportForce;
      S.viewportForce = false;
      this.loadViewport(shouldForce).catch((error: unknown) => {
        toast(errorMessage(error), 'error');
      });
    });
  }

  private async readViewportTile(
    job: TileJobItem,
    signal: AbortSignal,
    stagedStyles?: boolean,
  ): Promise<TileCacheEntry | undefined> {
    const { S, api, tiles, motion } = this.d;
    const request = job.request;
    const t = performance.now();
    const withConditional = stagedStyles ?? S.showStyles;
    const params = new URLSearchParams({
      sheet: job.sheet,
      limit: String(request.limit),
      col: String(request.startCol),
      cols: String(request.cols),
      compact: '1',
      rowWindow: '1',
    });
    if (!withConditional) params.set('conditional', '0');
    if (request.selectedCols) params.set('columns', request.selectedCols.join(','));
    if (request.viewId) params.set('viewId', request.viewId);
    if (request.filtered) {
      params.set('offset', String(request.offset));
      params.set('filterId', request.filterId);
      params.set('excludeThroughRow', String(request.excludeThroughRow));
    } else {
      params.set('row', String(request.row));
    }
    const data = await api(
      `/api/sheet?${params.toString()}`,
      {
        signal,
        activity: false,
      },
      decodeSheetViewport,
    );
    if (signal.aborted || job.epoch !== S.sheetEpoch || request.context !== this.viewportContext()) {
      return undefined;
    }
    if (
      data.sheet !== job.sheet ||
      (data.viewId ?? '') !== request.viewId ||
      (data.filterId ?? '') !== request.filterId
    ) {
      throw new Error(localize('ui.viewportPipeline.worksheetDisplayAreaChangedReload'));
    }
    if (stagedStyles === undefined && !withConditional && S.showStyles) return undefined;
    const entry = prepareTile(data, request);
    if (stagedStyles !== undefined) return entry;
    if (!job.foreground && entry.bytes > VIEWPORT_CACHE_BUDGET / 4) return undefined;
    if (!withConditional) S.tilesSkippedConditional = true;
    tiles.admit(job.key, entry);
    this.bytesPerCell =
      this.bytesPerCell * 0.75 + Math.max(64, entry.bytes / (request.cols * request.limit)) * 0.25;
    motion.observe('read', performance.now() - t);
    this.fallback.markDirty(entry.bounds);
    this.scheduleStylePaint();
    this.startTileStatistics(data, job.sheet, job.epoch);
    return entry;
  }

  private startTileStatistics(data: SheetViewportResponse, sheet: string, epoch: number): void {
    const { S, startConditionalStats } = this.d;
    if (
      S.showStyles &&
      data.conditionalStatsPending &&
      !S.conditionalStatsJob &&
      S.conditionalStatsState !== 'cancelled' &&
      S.conditionalStatsState !== 'error'
    ) {
      void startConditionalStats(sheet, epoch, { refreshOnReady: true });
    }
  }

  // Prepare the first visible tiles without replacing the active filter, row
  // view or selection. The caller rechecks its request ticket before painting.
  async prepareFilterViewport(candidate: FilterViewport, signal?: AbortSignal): Promise<() => void> {
    const { S, tiles } = this.d;
    const request = this.getViewportRequest(candidate);
    const withConditional = candidate.config?.showStyles ?? S.showStyles;
    const scheduler = new ViewportScheduler<TileJobItem, TileCacheEntry | undefined>(
      (job, abort) => this.readViewportTile(job, abort, withConditional),
    );
    const cancel = (): void => scheduler.reset();
    signal?.throwIfAborted();
    signal?.addEventListener('abort', cancel, { once: true });
    try {
      const received = await this.planViewport(request, true, scheduler);
      await S.stylesReady;
      signal?.throwIfAborted();
      const entry = this.projectViewport(request, received);
      if (!entry || request.context !== this.viewportContext()) {
        throw new Error(localize('ui.viewportPipeline.worksheetDisplayAreaChangedReload'));
      }
      return () => {
        this.lastViewportDemand = request;
        if (!withConditional) S.tilesSkippedConditional = true;
        for (const tile of received) tiles.admit(this.viewportKey(tile.request), tile);
        this.paintViewportEntry(entry);
        const pending = received.find((tile) => tile.data.conditionalStatsPending);
        if (pending) this.startTileStatistics(pending.data, pending.data.sheet, S.sheetEpoch);
      };
    } finally {
      signal?.removeEventListener('abort', cancel);
      scheduler.reset();
    }
  }

  async loadViewport(
    force = false,
    expectedEpoch: number = this.d.S.sheetEpoch,
    strict = false,
  ): Promise<void> {
    const { S } = this.d;
    if (!S.indexReady || !S.sheet || expectedEpoch !== S.sheetEpoch) return;
    const request = (this.lastViewportDemand = this.getViewportRequest());
    const ticket = S.viewportRequest;
    if (!force && viewportHasHeadroom(S.window, request)) {
      void this.planViewport(request, false);
      this.updateViewportLoading();
      return;
    }
    if (!force && this.gridWork && viewportCoversVisible(this.gridWork.entry.bounds, request)) {
      await this.gridWork.promise;
      return;
    }
    let entry = this.projectViewport(request);
    this.foregroundLookups++;
    if (entry) {
      this.foregroundHits++;
      void this.planViewport(request, false);
    } else {
      let received: TileCacheEntry[];
      try {
        received = await this.planViewport(request, true);
      } catch (error: unknown) {
        if (
          ticket !== S.viewportRequest ||
          expectedEpoch !== S.sheetEpoch ||
          (error instanceof Error && error.name === 'AbortError')
        ) {
          return;
        }
        if (strict) throw error;
        if (!S.viewportRetryTimer && ++S.viewportRetryAttempt <= 2) {
          S.viewportRetryTimer = window.setTimeout(() => {
            S.viewportRetryTimer = 0;
            this.scheduleViewport(true);
          }, S.viewportRetryAttempt * 160);
        } else if (!S.viewportRetryTimer) {
          throw error;
        }
        return;
      }
      if (
        ticket !== S.viewportRequest ||
        expectedEpoch !== S.sheetEpoch ||
        !reread(() => S.indexReady)
      ) {
        return;
      }
      const latest = this.getViewportRequest();
      if (!force && viewportHasHeadroom(S.window, latest)) return;
      entry = this.projectViewport(latest, received);
      if (!entry) {
        this.scheduleViewport();
        return;
      }
    }
    if (!force && this.gridWork) {
      const b = this.gridWork.entry.bounds;
      if (
        sameViewportRows(b, request) &&
        b.displayEnd >= request.visibleStart &&
        b.displayStart <= request.visibleEnd &&
        b.endCol >= request.visibleColStart &&
        b.startCol <= request.visibleColEnd
      ) {
        await this.gridWork.promise;
        return;
      }
    }
    const stylesReady = S.stylesReady;
    if (stylesReady) {
      await stylesReady;
      if (
        ticket !== S.viewportRequest ||
        expectedEpoch !== S.sheetEpoch ||
        !reread(() => S.indexReady)
      ) {
        return;
      }
    }
    await this.applyViewport(entry, !force && !strict);
  }

  // ---- Initial Preview ----

  async paintInitialPreview(name: string, epoch: number): Promise<void> {
    const { S, api, geometry, finishSheetSwitch } = this.d;
    if (S.filtered) return;
    const controller = new AbortController();
    S.previewAbort = controller;
    try {
      const data = await api(
        `/api/preview?compact=1&sheet=${encodeURIComponent(name)}`,
        { signal: controller.signal },
        decodeSheetPreview,
      );
      if (controller.signal.aborted || epoch !== S.sheetEpoch || S.indexReady || !data.available) {
        return;
      }
      S.previewOnly = true;
      S.previewData = data;
      S.rowSizes = {};
      S.columnWidths = {};
      S.hiddenColumns = new Set();
      geometry.rows.load({});
      geometry.cols.load({});
      S.maxRow = Math.max(1, Math.min(120, data.maxRow ?? 80));
      S.maxCol = Math.max(12, Math.min(40, (data.maxCol ?? 1) + 3));
      S.virtualScrollScale = 1;
      this.updateCanvasSize();
      this.renderInitialPreview();
      finishSheetSwitch(epoch);
      requireEl('gridStatus').textContent = localize(
        'ui.viewportPipeline.firstScreenPreviewCompleteIndex',
        { name },
      );
    } catch {
      // Full indexing remains the authoritative validation path.
    }
  }

  renderInitialPreview(): void {
    const { S } = this.d;
    if (!S.previewOnly || !S.previewData || S.indexReady) return;
    const request = this.getViewportRequest();
    const first = Math.max(1, request.visibleColStart - TEXT_SPILL_LOOKAHEAD);
    const last = Math.min(S.maxCol, request.visibleColEnd + TEXT_SPILL_LOOKAHEAD);
    const columns = Array.from({ length: Math.max(0, last - first + 1) }, (_, i) => first + i);
    const data: SheetViewportResponse = {
      sheet: S.previewData.sheet ?? S.sheet ?? '',
      offset: 0,
      limit: S.maxRow,
      totalRows: S.previewData.totalRows ?? S.maxRow,
      filtered: false,
      maxRow: S.previewData.maxRow ?? S.maxRow,
      maxCol: S.previewData.maxCol ?? S.maxCol,
      startCol: first,
      colCount: columns.length,
      columns,
      rows: S.previewData.rows ?? [],
    };
    this.renderGrid(data, {
      ...request,
      filtered: false,
      displayStart: Math.max(1, request.visibleStart - 8),
      displayEnd: Math.min(S.maxRow, request.visibleEnd + 8),
    });
  }

  scheduleInitialPreview(): void {
    const { S } = this.d;
    if (S.previewFrame) return;
    S.previewFrame = requestAnimationFrame(() => {
      S.previewFrame = 0;
      this.renderInitialPreview();
    });
  }

  // ---- Delegated DOM Rendering & Selection Overlay ----

  resetGridDOM(): void {
    this.dom.resetGridDOM();
  }

  followGridScroll(force = false): void {
    this.dom.followGridScroll(force);
  }

  activeMerge(row: number, col: number, request?: ViewportRequest): MergeRange | null {
    const { S, mergedCells } = this.d;
    if (!S.indexReady || (request?.filtered ?? S.filtered)) return null;
    const range = mergedCells.at(row, col);
    if (!range) return null;
    const order = request ? request.rowOrder : S.rowVisibility;
    if (order && !order.visible(range.row)) return null;
    const { rows, cols } = request?.freeze ?? S.freeze;
    if ((range.row <= rows && range.endRow > rows) || (range.col <= cols && range.endCol > cols)) {
      return null;
    }
    return range;
  }

  decorateMergedCell(
    node: GridCellElement,
    row: number,
    col: number,
    focus?: SelectionHighlight | null,
  ): void {
    this.dom.decorateMergedCell(node, row, col, focus);
  }

  toggleFormulaView(): void {
    this.dom.toggleFormulaView();
  }

  makeGridCell(
    cellData: CellData | undefined,
    rowData: RowData | undefined,
    rowNumber: number,
    visual: number,
    layout: GridColumnLayout,
  ): GridCellElement {
    return this.dom.makeGridCell(cellData, rowData, rowNumber, visual, layout);
  }

  paintRangeCell(
    node: GridCellElement,
    row: number,
    col: number,
    visual: number,
    list?: readonly SelectionArea[],
  ): void {
    this.overlay.paintRangeCell(node, row, col, visual, list);
  }

  scheduleRangeFrames(): void {
    this.overlay.scheduleRangeFrames();
  }

  paintRangeFrames(areas?: readonly SelectionArea[]): void {
    this.overlay.paintRangeFrames(areas);
  }

  renderGrid(data: SheetViewportResponse, request: ViewportRequest): void {
    this.dom.renderGrid(data, request);
  }

  applySelectionClasses(): void {
    this.overlay.applySelectionClasses();
  }

  inSelectedRange(row: number, col: number, visualIndex = 0): boolean {
    return this.overlay.inSelectedRange(row, col, visualIndex);
  }

  traceVisibleRect(
    node: Element,
    forEditor: true,
  ): (VisibleRectInfo & {
    readonly viewport: {
      readonly left: number;
      readonly top: number;
      readonly right: number;
      readonly bottom: number;
    };
  }) | null;
  traceVisibleRect(node: Element, forEditor?: false): VisibleRectInfo | null;
  traceVisibleRect(node: Element, forEditor = false): VisibleRectInfo | null {
    if (forEditor) return this.overlay.traceVisibleRect(node, true);
    return this.overlay.traceVisibleRect(node, false);
  }

  renderGridFromCurrentWindow(): void {
    const { S, tiles } = this.d;
    let entry = S.viewportData;
    if (!entry) return;
    const current = this.getViewportRequest();
    if (!sameViewportRows(entry.bounds, current)) {
      const prior = entry.request;
      if (
        prior.book !== S.book ||
        prior.workbookKey !== S.workbookKey ||
        prior.sheet !== S.sheet ||
        !sameViewportRows({ ...entry.bounds, context: current.context }, current)
      ) {
        return;
      }
      this.scheduler.reset();
      ++S.viewportRequest;
      tiles.clear();
      const request: ViewportRequest = { ...prior, context: current.context };
      const bounds = { ...entry.bounds, context: current.context };
      entry = { ...entry, request, bounds };
      S.viewportData = entry;
      S.window = bounds;
      tiles.store(this.viewportKey(request), entry.data, request);
    }
    this.renderGrid(entry.data, entry.request);
  }
}
