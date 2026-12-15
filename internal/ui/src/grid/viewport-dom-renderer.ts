/**
 * Incremental DOM reconciler for the virtualized spreadsheet viewport:
 * row/template pooling, cell creation & merge/decoration painting, column
 * headers, scroll-following, and time-sliced batch commit.
 */
import { interfaceLocale, t as localize } from '../core/i18n.ts';
import type { MergeRange } from '../contracts/common.ts';
import type { CellData, RowData, SheetViewportResponse } from '../contracts/workbook.ts';
import { requireButton, requireEl } from '../core/dom.ts';
import { isTextCell, type CellPresenter } from './cell-view.ts';
import { readGridClientSize } from './freeze.ts';
import type { GridAppearance } from './grid-appearance.ts';
import type { GridSizing } from './grid-sizing.ts';
import type { SelectionHighlight } from './multi-selection.ts';
import type { GridCellElement, GridRowElement, ViewportRequest } from './state.ts';
import { isTableHeader } from './table-headers.ts';
import { rowColumns, sameViewportRows } from './viewport-cache.ts';
import {
  DOM_MARGIN_BUDGET,
  sameRenderedCell,
  type FinishedCellTemplate,
  type GridColumnLayout,
  type ViewportPipelineDeps,
} from './viewport-types.ts';

interface BrowserInputScheduling {
  isInputPending?(options?: { readonly includeContinuous?: boolean }): boolean;
}

interface MutableBorderEdgeContext {
  nextCol?: number;
  belowRightCell?: CellData | null;
  mergeFree?: boolean;
  columns?: readonly number[];
  firstRow?: number;
  lastRow?: number;
  rows?: ReadonlyMap<number, RowData>;
  cellMap?: ReadonlyMap<string, CellData>;
  outerLeft?: boolean;
  outerTop?: boolean;
}

interface PendingRowUpdate {
  readonly row: GridRowElement;
  readonly cells: Map<number, GridCellElement>;
  readonly newCells: DocumentFragment;
  readonly remove: GridCellElement[];
  readonly below: number | undefined;
}

interface SliceTimer {
  sliceStart: number;
  cpuMs: number;
}

interface RenderBatchContext {
  readonly data: SheetViewportResponse;
  readonly request: ViewportRequest;
  readonly initialDecor: number;
  readonly width: number;
  readonly pinned: { readonly rows: number; readonly cols: number };
  readonly pinnedHeight: number;
  readonly physicalScroll: number;
  readonly visibleColumns: readonly number[];
  readonly focus: SelectionHighlight;
  readonly headerKey: string;
  readonly rowDataByNumber: Map<number, RowData>;
  readonly models: Map<string, CellData>;
  readonly rowNumbers: Map<number, number>;
  readonly previous: Map<number, GridRowElement>;
  readonly next: Map<number, GridRowElement>;
  readonly newNodes: DocumentFragment;
  readonly firstVisual: number;
  readonly lastVisual: number;
  readonly rowPaintWidth: string;
  readonly layoutFor: (col: number) => GridColumnLayout;
  readonly bodyLayouts: readonly GridColumnLayout[];
  readonly layoutVersion: string;
  readonly numericPadding: number;
  readonly extraMarks: boolean;
  readonly mountStart: number;
  readonly mountLeft: number;
  readonly replacedRows: GridRowElement[];
  readonly updates: PendingRowUpdate[];
  readonly reusable: Map<number, GridRowElement> | null;
  readonly restoring: boolean;
  readonly rowsLayer: HTMLElement;
  readonly visuals: number[];
  readonly sheet: string;
  readonly lastCol: number;
  readonly edge: MutableBorderEdgeContext;
  reusedRows: number;
  createdRows: number;
  createdCells: number;
  liveRoom: number;
}

interface RowReconcileContext {
  readonly visual: number;
  readonly rowNumber: number;
  readonly rowData: RowData | undefined;
  readonly belowRow: RowData | undefined;
  readonly savedRow: GridRowElement | undefined;
  readonly headChild: Element | null;
  readonly columnLayouts: readonly GridColumnLayout[];
  readonly byColumn: Record<number, CellData | undefined>;
  readonly belowColumns: Record<number, CellData | undefined>;
  readonly existingCells: Map<number, GridCellElement>;
  readonly cells: Map<number, GridCellElement>;
  readonly newCells: DocumentFragment;
  readonly remove: GridCellElement[];
  readonly redecorate: boolean;
  readonly stableRows: boolean;
  readonly stableColumns: boolean;
  readonly mergeFree: boolean;
  readonly outerTop: boolean;
}

export interface ViewportDomRendererDeps {
  readonly d: ViewportPipelineDeps;
  readonly appearance: GridAppearance;
  readonly sizing: GridSizing;
  readonly cellPresenter: CellPresenter;
  readonly rowHeadWidth: () => number;
  readonly scale: () => number;
  readonly headerHeight: () => number;
  readonly physicalCanvasHeight: (fullHeight: number, grid: HTMLElement) => number;
  readonly sourceRowTop: (row: number) => number;
  readonly rowTop: (row: number) => number;
  readonly rowHeight: (row?: number) => number;
  readonly colLeft: (col: number) => number;
  readonly colWidth: (col?: number) => number;
  readonly colTotal: (count: number) => number;
  readonly sheetHeight: (count: number) => number;
  readonly rowVisible: (row: number) => boolean;
  readonly nextVisibleRow: (row: number) => number;
  readonly visibleSourceCount: (first: number, last: number) => number;
  readonly activeMerge: (row: number, col: number) => MergeRange | null;
  readonly paintRangeCell: (
    node: GridCellElement,
    row: number,
    col: number,
    visual: number,
  ) => void;
  readonly scheduleRangeFrames: () => void;
  readonly paintRangeFrames: () => void;
  readonly cancelGridWork: () => void;
  readonly hasGridWork: () => boolean;
  readonly scheduleViewport: (force?: boolean) => void;
}

export class ViewportDomRenderer {
  private readonly o: ViewportDomRendererDeps;
  private readonly finishedCells = new Map<string, FinishedCellTemplate>();
  private finishedCellContext = '';
  private readonly rowPool = new Map<number, GridRowElement>();
  private poolCells = 0;

  constructor(deps: ViewportDomRendererDeps) {
    this.o = deps;
  }

  clearCaches(): void {
    this.rowPool.clear();
    this.poolCells = 0;
    this.finishedCells.clear();
    this.finishedCellContext = '';
  }

  resetFinishedCellContext(): void {
    this.finishedCellContext = '';
  }

  resetGridDOM(): void {
    const { S } = this.o.d;
    S.renderedRows = new Map();
    // No rows remain relative to the previous scroll position. The next
    // render captures its own physical offset before mounting anything.
    S.renderedScrollTop = 0;
    S.renderedHeadersKey = '';
    requireEl('rowsLayer').replaceChildren();
    requireEl('columnHeaders').replaceChildren();
  }

  followGridScroll(force = false): void {
    const { S, virtualScroll, getFrozenPanes } = this.o.d;
    if (virtualScroll.scale === 1) return;
    const physical = requireEl('grid').scrollTop;
    if (!S.renderedRows.size) {
      S.renderedScrollTop = physical;
      return;
    }
    if (!force && physical === S.renderedScrollTop) return;
    const frozenHeight = S.filtered ? this.o.sourceRowTop(getFrozenPanes().effective().rows + 1) : 0;
    for (const [visual, row] of S.renderedRows) {
      row.style.top = `${virtualScroll.rowPosition(this.o.rowTop(visual) + frozenHeight, physical)}px`;
    }
    S.renderedScrollTop = physical;
  }

  decorateMergedCell(
    node: GridCellElement,
    row: number,
    col: number,
    focus?: SelectionHighlight | null,
  ): void {
    const { mergedCells, selectionHighlight } = this.o.d;
    mergedCells.decorate(
      node,
      this.o.activeMerge(row, col),
      row,
      col,
      (c) => this.o.colLeft(c),
      (r) => this.o.rowTop(r),
      (c) => this.o.colWidth(c),
    );
    if (node._xlMerge) {
      const target = focus ? focus.mergeTarget : selectionHighlight().mergeTarget;
      mergedCells.paintCrosshair(node, target, (c) => this.o.colLeft(c), (r) => this.o.rowTop(r));
    }
  }

  private replaceCellText(node: HTMLElement, value: string): void {
    if (node.firstElementChild?.classList.contains('cell-overflow-content')) {
      node.firstElementChild.textContent = value;
    } else if (node.firstChild?.nodeType === Node.TEXT_NODE) {
      node.firstChild.nodeValue = value;
    } else {
      node.insertBefore(document.createTextNode(value), node.firstChild);
    }
  }

  toggleFormulaView(): void {
    const { S, toast, getFrozenPanes } = this.o.d;
    S.showFormulas = !S.showFormulas;
    requireButton('formulaViewBtn').setAttribute('aria-pressed', String(S.showFormulas));
    if (S.viewportData) {
      this.renderGrid(S.viewportData.data, S.viewportData.request);
      getFrozenPanes().schedule(true);
    } else {
      for (const el of document.querySelectorAll<HTMLElement>('.grid-region .grid-cell')) {
        const ref = el.dataset.ref ?? '';
        const data = S.cellMap.get(ref) ?? S.frozenCellMap.get(ref);
        this.replaceCellText(el, this.o.cellPresenter.value(data));
        el.classList.toggle('formula-view-cell', Boolean(S.showFormulas && data?.hasFormula));
      }
    }
    toast(
      S.showFormulas
        ? localize('ui.viewportPipeline.displayFormula')
        : localize('ui.viewportPipeline.displayValue'),
    );
  }

  private updateGridCellGeometry(cell: GridCellElement, layout: GridColumnLayout): void {
    if (cell._xlColumnLeft !== layout.left) {
      cell.style.left = `${layout.left}px`;
      cell._xlColumnLeft = layout.left;
    }
    if (cell._xlColumnWidth !== layout.width) {
      cell.style.width = `${layout.width}px`;
      cell._xlColumnWidth = layout.width;
    }
  }

  makeGridCell(
    cellData: CellData | undefined,
    rowData: RowData | undefined,
    rowNumber: number,
    visual: number,
    layout: GridColumnLayout,
  ): GridCellElement {
    const { col, letter } = layout;
    const ref = `${letter}${rowNumber}`;
    const cell = this.o.cellPresenter.create(cellData, rowData, rowNumber, col);
    cell.dataset.ref = ref;
    cell.dataset.row = String(rowNumber);
    cell.dataset.col = String(col);
    cell.dataset.visualIndex = String(visual);
    this.updateGridCellGeometry(cell, layout);
    return cell;
  }

  decorateGridCell(
    cell: GridCellElement,
    row: number,
    col: number,
    ref: string,
    focus: SelectionHighlight,
  ): void {
    const { S, isPrecedent, isSearchMatch, selectedColumnSpan, panels } = this.o.d;
    const sheet = S.sheet ?? '';
    cell.classList.toggle('selected', S.selected?.ref === ref);
    cell.classList.toggle('active-column', focus.hasCol(col));
    cell.classList.toggle('precedent', S.traceRefs.length > 0 && isPrecedent(row, col));
    cell.classList.toggle('search-match', isSearchMatch(sheet, ref));
    this.o.paintRangeCell(cell, row, col, Number(cell.dataset.visualIndex));
    const columnSpan = selectedColumnSpan();
    cell.classList.toggle(
      'column-range-cell',
      Boolean(columnSpan && col >= columnSpan.start && col <= columnSpan.end),
    );
    cell.classList.toggle('audit-marked', Boolean(panels.bookmarkCenter?.has(sheet, ref)));
    panels.formulaInspector?.decorateCell(cell, row, col, sheet);
    panels.selectionInspector?.decorateCell(cell, ref, sheet);
  }

  retireRow(row: GridRowElement): void {
    const { S } = this.o.d;
    row.remove();
    const cells = row._xlCells?.size ?? 0;
    if (!cells || row._xlSheetEpoch !== S.sheetEpoch || cells > 384 || row._xlHeavy) return;
    const visual = Number(row.dataset.visualIndex);
    const old = this.rowPool.get(visual);
    if (old) this.poolCells -= old._xlCells?.size ?? 0;
    this.rowPool.delete(visual);
    this.rowPool.set(visual, row);
    this.poolCells += cells;
    while (this.poolCells > 384) {
      const oldest = this.rowPool.entries().next().value;
      if (!oldest) break;
      const [k, r] = oldest;
      this.rowPool.delete(k);
      this.poolCells -= r._xlCells?.size ?? 0;
    }
  }

  renderGrid(data: SheetViewportResponse, request: ViewportRequest): void {
    const interrupted = this.o.hasGridWork();
    this.o.cancelGridWork();
    const steps = this.gridSteps(data, request, false);
    steps.next();
    if (interrupted) this.o.scheduleViewport();
  }

  private prepareRenderContext(
    data: SheetViewportResponse,
    request: ViewportRequest,
    sliced: boolean,
    retain: boolean,
  ): RenderBatchContext {
    const {
      S,
      fileFormats,
      geometry,
      motion,
      virtualScroll,
      colName,
      toast,
      selectedColumnSpan,
      selectionHighlight,
      getFrozenPanes,
      panels,
    } = this.o.d;
    const initialDecor = S.decorVersion;
    this.o.cellPresenter.prepare(data.rows);
    if (data.hyperlinkError && S.linkErrorSheet !== S.sheet) {
      S.linkErrorSheet = S.sheet ?? '';
      toast(localize('ui.viewportPipeline.failureReadWorksheetHyperlinkMetadata'), 'error');
    }
    const hh = this.o.headerHeight();
    const rh = this.o.rowHeadWidth();
    const canvas = requireEl('gridCanvas');
    const rowExtent = S.filtered ? data.totalRows : S.maxRow;
    const width = rh + this.o.colTotal(S.maxCol);
    const height = hh + this.o.sheetHeight(rowExtent);
    const grid = requireEl('grid');
    const frozen = getFrozenPanes();
    const pinned = request.position?.pinned ?? frozen.effective();
    const pinnedHeight = S.filtered ? this.o.sourceRowTop(pinned.rows + 1) : 0;
    const measured = sliced ? request.position : null;
    const measuredWidth = measured?.w ?? readGridClientSize(grid).width;
    const canvasWidth = `${Math.max(width, measuredWidth)}px`;
    const canvasHeight = `${
      measured?.h
        ? virtualScroll.configure(height, measured.h)
        : this.o.physicalCanvasHeight(height, grid)
    }px`;
    S.virtualScrollScale = virtualScroll.scale;
    if (canvas.hasAttribute('data-viewport') !== S.indexReady) {
      canvas.toggleAttribute('data-viewport', S.indexReady);
    }
    if (canvas.style.width !== canvasWidth) canvas.style.width = canvasWidth;
    if (canvas.style.height !== canvasHeight) canvas.style.height = canvasHeight;
    if (canvas.style.getPropertyValue('--canvas-width') !== canvasWidth) {
      canvas.style.setProperty('--canvas-width', canvasWidth);
    }

    const columns: readonly number[] = data.columns?.length
      ? data.columns
      : Array.from({ length: data.colCount }, (_, i) => data.startCol + i);
    const visibleColumns = columns.filter((col) => !S.hiddenColumns.has(col));
    const focus = selectionHighlight();
    const headerKey = `${visibleColumns.join(',')}|${S.zoom}|${geometry.version}|${window.devicePixelRatio}|${S.indexReady}|${S.textHeaderRevision}|${rh}|${S.sheetEpoch}`;
    const rowDataByNumber = new Map<number, RowData>();
    if (!S.filtered) {
      for (const row of data.rows) rowDataByNumber.set(row.number, row);
    }

    const models = new Map<string, CellData>();
    const rowNumbers = new Map<number, number>();
    for (const row of data.rows) {
      for (const cell of row.cells) {
        models.set(cell.ref || `${colName(cell.col)}${row.number}`, cell);
      }
    }
    const previous = S.renderedRows;
    const next = retain ? new Map(previous) : new Map<number, GridRowElement>();
    const newNodes = document.createDocumentFragment();
    const firstVisual = request.displayStart;
    const lastVisual = S.filtered
      ? Math.min(data.totalRows, request.displayStart + data.rows.length - 1)
      : Math.min(S.maxRow, request.displayEnd);
    let liveRoom = sliced && sameViewportRows(S.window, request) ? DOM_MARGIN_BUDGET : 0;
    if (liveRoom) {
      for (const row of previous.values()) liveRoom -= row._xlCells?.size ?? 0;
    }
    const lastCol = (columns.at(-1) ?? data.startCol) + 1;
    const rowPaintWidth = `${rh + this.o.colLeft(lastCol)}px`;
    const layoutFor = (col: number): GridColumnLayout => ({
      col,
      letter: colName(col),
      left: rh + this.o.colLeft(col),
      width: this.o.colWidth(col),
    });
    const bodyLayouts = visibleColumns.map(layoutFor);
    const layoutVersion = `${geometry.version}|${S.zoom}|${window.devicePixelRatio || 1}`;
    const paintKey = this.o.cellPresenter.paintKey();
    const cellContext = [
      S.sheetEpoch,
      layoutVersion,
      paintKey,
      rh,
      S.source?.format ?? '',
    ].join('|');
    if (cellContext !== this.finishedCellContext) {
      this.finishedCells.clear();
      this.finishedCellContext = cellContext;
    }
    const numericPadding =
      S.showStyles && fileFormats.source(S.source?.format).styled ? 5 * this.o.scale() : 14;
    const extraMarks = Boolean(
      S.range ||
        S.multiRanges.length ||
        selectedColumnSpan() ||
        S.traceRefs.length ||
        (S.sheet && S.searchHitMap.get(S.sheet)?.size) ||
        panels.bookmarkCenter?.keys?.size ||
        panels.formulaInspector?.active ||
        panels.selectionInspector?.hits?.size ||
        panels.editCopy?.grid.active,
    );
    const mountStart = request.mountColStart ?? visibleColumns[0] ?? 1;
    const mountLeft = rh + this.o.colLeft(mountStart);
    const reusable = S.reusableSheetRows;
    const restoring = Boolean(reusable && S.reusableSheetData === data);
    S.reusableSheetRows = null;
    S.reusableSheetData = null;
    const rowsLayer = requireEl('rowsLayer');
    const physicalScroll = measured?.physical ?? grid.scrollTop;
    if (sliced && virtualScroll.scale !== 1) this.followGridScroll();
    const visuals: number[] = [...(data.anchors?.keys() ?? [])].filter((r) => r < firstVisual);
    for (
      let r = firstVisual;
      r <= lastVisual;
      r = S.filtered ? r + 1 : this.o.nextVisibleRow(r + 1) || Infinity
    ) {
      visuals.push(r);
    }
    if (sliced) {
      const priority = (v: number): number => {
        if (v < firstVisual) return -3;
        if (v >= request.visibleStart && v <= request.visibleEnd) {
          const row = previous.get(v);
          return !row?._xlCells?.has(request.visibleColStart) ||
            !row._xlCells.has(request.visibleColEnd)
            ? 0
            : 2;
        }
        return (motion.vy < 0 ? v < request.visibleStart : v > request.visibleEnd) ? 1 : 3;
      };
      const order = new Map<number, number>(visuals.map((v) => [v, priority(v)]));
      visuals.sort(
        (a, b) =>
          (order.get(a) ?? 0) - (order.get(b) ?? 0) || (motion.vy > 0 ? b - a : a - b),
      );
    }
    const edge: MutableBorderEdgeContext = {
      nextCol: undefined,
      belowRightCell: null,
      mergeFree: false,
      columns: visibleColumns,
      firstRow: firstVisual,
      lastRow: lastVisual,
      rows: rowDataByNumber,
      cellMap: models,
      outerLeft: false,
      outerTop: false,
    };
    return {
      data,
      request,
      initialDecor,
      width,
      pinned,
      pinnedHeight,
      physicalScroll,
      visibleColumns,
      focus,
      headerKey,
      rowDataByNumber,
      models,
      rowNumbers,
      previous,
      next,
      newNodes,
      firstVisual,
      lastVisual,
      rowPaintWidth,
      layoutFor,
      bodyLayouts,
      layoutVersion,
      numericPadding,
      extraMarks,
      mountStart,
      mountLeft,
      replacedRows: [],
      updates: [],
      reusable,
      restoring,
      rowsLayer,
      visuals,
      sheet: S.sheet ?? '',
      lastCol,
      edge,
      reusedRows: 0,
      createdRows: 0,
      createdCells: 0,
      liveRoom,
    };
  }

  private reconcileCell(
    ctx: RenderBatchContext,
    rowCtx: RowReconcileContext,
    layoutIndex: number,
    sliced: boolean,
  ): void {
    const { S, panels, getFrozenPanes } = this.o.d;
    const {
      columnLayouts,
      rowNumber,
      visual,
      rowData,
      belowRow,
      savedRow,
      headChild,
      byColumn,
      belowColumns,
      existingCells,
      cells,
      newCells,
      remove,
      redecorate,
      stableRows,
      stableColumns,
      mergeFree,
      outerTop,
    } = rowCtx;
    const layout = columnLayouts[layoutIndex];
    if (!layout) return;
    const col = layout.col;
    const cellData = byColumn[col];
    const ref = `${layout.letter}${rowNumber}`;
    if (col < ctx.mountStart) {
      const merge = this.o.activeMerge(rowNumber, col);
      if (
        !(merge?.row === rowNumber && merge.col === col && merge.endCol >= ctx.mountStart) &&
        !(
          cellData &&
          layout.left +
            this.o.cellPresenter.spillWidth(
              cellData,
              byColumn,
              columnLayouts,
              layoutIndex,
              rowData?.style,
              rowNumber,
            ) >
            ctx.mountLeft
        )
      ) {
        return;
      }
    }
    let cell = existingCells.get(col);
    if (cell) cells.set(col, cell);
    const nextCol = columnLayouts[layoutIndex + 1]?.col;
    if (
      sliced &&
      cell &&
      stableRows &&
      !redecorate &&
      !cellData?.richText &&
      !cellData?.conditional &&
      !cellData?.hyperlink &&
      cell._xlRowPresentationNotice === (rowData?.presentationNotice ?? '') &&
      cell._xlRowStyle === (rowData?.style ?? 0) &&
      cell._xlModel === (cellData ?? null) &&
      (mergeFree ||
        (!this.o.activeMerge(rowNumber, col) &&
          !this.o.activeMerge(rowNumber, nextCol ?? col + 1) &&
          !this.o.activeMerge(belowRow?.number ?? rowNumber + 1, col) &&
          !this.o.activeMerge(belowRow?.number ?? rowNumber + 1, nextCol ?? col + 1)))
    ) {
      const interior =
        layoutIndex > 0 &&
        cell._xlNextCol === nextCol &&
        cell._xlColumnLeft === layout.left &&
        cell._xlColumnWidth === layout.width;
      if (stableColumns || (interior && !isTextCell(cellData))) return;
    }
    const replaced = Boolean(
      cell &&
        (!sameRenderedCell(cell._xlModel, cellData) ||
          cell._xlRowStyle !== (rowData?.style ?? 0) ||
          this.o.cellPresenter.needsPaint(cell, cellData, rowData)),
    );
    if (replaced && cell) {
      const freshNode = this.makeGridCell(cellData, rowData, rowNumber, visual, layout);
      remove.push(cell);
      newCells.appendChild(freshNode);
      cells.set(col, freshNode);
      cell = freshNode;
      ctx.createdCells++;
    }
    const fresh = !cell || replaced;
    const needsDecoration = fresh || redecorate;
    let templateKey: string | null = null;
    let cloned = false;
    if (
      !cell &&
      mergeFree &&
      belowRow &&
      nextCol &&
      cellData &&
      (!cellData.type || cellData.type === 'n') &&
      !cellData.conditional &&
      !cellData.richText &&
      !cellData.hyperlink &&
      !cellData.cacheMissing &&
      !byColumn[nextCol]?.conditional &&
      !belowColumns[col]?.conditional &&
      !belowColumns[nextCol]?.conditional &&
      !rowData?.presentationNotice &&
      !S.showFormulas &&
      !panels.editCopy?.grid.active &&
      rowNumber !== S.autoFilter?.row
    ) {
      const metric = this.o.cellPresenter.numberMetrics(cellData, rowData?.style);
      if (metric && metric.width <= layout.width - ctx.numericPadding + 0.25) {
        const outerLeft = layoutIndex === 0 && col > 1 && layout.left === this.o.rowHeadWidth();
        templateKey = [
          cellData.style ?? rowData?.style ?? 0,
          cellData.valueColor ?? '',
          cellData.hasFormula,
          byColumn[nextCol]?.style ?? rowData?.style ?? 0,
          belowColumns[col]?.style ?? belowRow.style ?? 0,
          belowColumns[nextCol]?.style ?? belowRow.style ?? 0,
          outerTop,
          outerLeft,
        ].join('|');
        const saved = this.finishedCells.get(templateKey);
        if (saved) {
          cell = saved.node.cloneNode(false) as GridCellElement;
          cell.textContent = metric.text;
          cell.dataset.ref = ref;
          cell.dataset.row = String(rowNumber);
          cell.dataset.col = String(col);
          cell.dataset.visualIndex = String(visual);
          Object.assign(cell, saved.metadata, {
            _xlModel: cellData,
            _xlRowStyle: rowData?.style ?? 0,
          });
          cells.set(col, cell);
          newCells.appendChild(cell);
          ctx.createdCells++;
          cloned = true;
        }
      }
    }
    if (!cell) {
      cell = this.makeGridCell(cellData, rowData, rowNumber, visual, layout);
      cells.set(col, cell);
      newCells.appendChild(cell);
      ctx.createdCells++;
    }
    this.updateGridCellGeometry(cell, layout);
    cell._xlNextCol = nextCol;
    if (!cloned) {
      ctx.edge.nextCol = nextCol;
      ctx.edge.belowRightCell = nextCol ? belowColumns[nextCol] : null;
      ctx.edge.outerLeft = layoutIndex === 0 && col > 1;
      this.o.appearance.updateSharedBorders(
        cell,
        cellData,
        rowData,
        nextCol ? byColumn[nextCol] : null,
        rowData,
        belowColumns[col],
        belowRow,
        ctx.edge,
      );
    }
    if (
      layoutIndex === 0 &&
      headChild instanceof HTMLElement &&
      (!ctx.pinned.cols || !getFrozenPanes().paintLeftRowHeader(headChild, visual, rowNumber))
    ) {
      if (col === 1) {
        this.o.appearance.paintRowHeaderBorder(
          headChild,
          cellData,
          rowData,
          belowColumns[1],
          belowRow,
        );
      } else if (headChild.classList.contains('row-head-bordered')) {
        this.o.appearance.paintRowHeaderBorder(headChild);
      }
    }
    if (!mergeFree || cell._xlMerge || cell._xlCovered) {
      this.decorateMergedCell(cell, rowNumber, col, ctx.focus);
    }
    if (
      !templateKey &&
      (!ctx.restoring || !savedRow || replaced) &&
      (cellData || cell._xlOverflowSpan || cell._xlNumericSpan)
    ) {
      this.o.cellPresenter.overflow(cell, cellData, byColumn, columnLayouts, layoutIndex);
    }
    if (templateKey && !cloned && !cell.childElementCount && !cell.title) {
      const metadata: FinishedCellTemplate['metadata'] = {
        _xlColumnLeft: cell._xlColumnLeft,
        _xlColumnWidth: cell._xlColumnWidth,
        _xlPaintKey: cell._xlPaintKey,
        _xlRichAllowed: cell._xlRichAllowed,
        _xlRowPresentationNotice: cell._xlRowPresentationNotice,
        _xlborderRight: cell._xlborderRight,
        _xlborderBottom: cell._xlborderBottom,
        _xlOuterLeft: cell._xlOuterLeft,
        _xlOuterTop: cell._xlOuterTop,
        _xlNextCol: cell._xlNextCol,
      };
      if (this.finishedCells.size >= 1024) this.finishedCells.clear();
      this.finishedCells.set(templateKey, {
        node: cell.cloneNode(false) as GridCellElement,
        metadata,
      });
    }
    if (fresh && !ctx.extraMarks) {
      if (S.selected?.ref === ref) cell.classList.add('selected');
      if (ctx.focus.hasCol(col)) cell.classList.add('active-column');
    } else if (needsDecoration) {
      this.decorateGridCell(cell, rowNumber, col, ref, ctx.focus);
    }
  }

  private *reconcileRow(
    ctx: RenderBatchContext,
    visual: number,
    sliced: boolean,
    sliceBudget: number,
    retain: boolean,
    timer: SliceTimer,
  ): Generator<void, void, void> {
    const { S, mergedCells, virtualScroll, panels } = this.o.d;
    const extra = ctx.data.anchors?.get(visual);
    const columnLayouts = extra
      ? [
          ...extra
            .filter((c) => visual < ctx.firstVisual || c < ctx.data.startCol)
            .sort((a, b) => a - b)
            .map(ctx.layoutFor),
          ...(visual < ctx.firstVisual ? [] : ctx.bodyLayouts),
        ]
      : ctx.bodyLayouts;
    if (!S.filtered && !this.o.rowVisible(visual)) return;
    const rowData = S.filtered
      ? ctx.data.rows[visual - ctx.request.displayStart]
      : ctx.rowDataByNumber.get(visual);
    if (S.filtered && !rowData) return;
    const rowNumber = rowData?.number ?? visual;
    ctx.rowNumbers.set(visual, rowNumber);
    const oldRow = ctx.previous.get(visual);
    const savedRow = ctx.reusable?.get(visual);
    let row: GridRowElement | undefined = savedRow ?? oldRow;
    const pooled = !row ? this.rowPool.get(visual) : undefined;
    if (pooled) {
      this.rowPool.delete(visual);
      this.poolCells -= pooled._xlCells?.size ?? 0;
      if (pooled.dataset.row === String(rowNumber)) {
        row = pooled;
        row._xlDecorVersion = -1;
        ctx.newNodes.appendChild(row);
      }
    }
    if (savedRow?.dataset.row === String(rowNumber)) {
      savedRow._xlSheetEpoch = S.sheetEpoch;
      savedRow._xlDecorVersion = -1;
      if (savedRow.parentElement !== ctx.rowsLayer) ctx.newNodes.appendChild(savedRow);
    }
    if (oldRow && oldRow !== row) ctx.replacedRows.push(oldRow);
    if (row && (row.dataset.row !== String(rowNumber) || row._xlSheetEpoch !== S.sheetEpoch)) {
      ctx.replacedRows.push(row);
      row = undefined;
    }
    if (!row) {
      ctx.createdRows++;
      row = document.createElement('div');
      row.className = 'grid-row';
      row.dataset.visualIndex = String(visual);
      row.dataset.row = String(rowNumber);
      row._xlSheetEpoch = S.sheetEpoch;
      row.style.width = ctx.rowPaintWidth;
      row._xlCells = new Map<number, GridCellElement>();
      const rowHead = document.createElement('div');
      rowHead.className = 'row-head';
      rowHead.textContent = String(rowNumber);
      const grip = document.createElement('span');
      grip.className = 'row-resize-grip';
      this.o.sizing.bindResizeGrip(grip, 'row', rowNumber);
      rowHead.append(grip);
      row.appendChild(rowHead);
      ctx.newNodes.appendChild(row);
    } else {
      ctx.reusedRows++;
      if (row.style.width !== ctx.rowPaintWidth) row.style.width = ctx.rowPaintWidth;
    }
    const rowTopPx = this.o.rowTop(visual);
    const logicalTop = rowTopPx + ctx.pinnedHeight;
    const topScroll = sliced && virtualScroll.scale !== 1 ? S.renderedScrollTop : ctx.physicalScroll;
    const topPx = `${virtualScroll.rowPosition(logicalTop, topScroll)}px`;
    const heightPx = `${this.o.rowHeight(visual)}px`;
    if (row.style.top !== topPx) row.style.top = topPx;
    if (row.style.height !== heightPx) {
      row.style.height = heightPx;
      row.style.setProperty('--row-height', heightPx);
    }
    const headChild = row.firstElementChild;
    if (headChild instanceof HTMLElement && headChild.style.height !== heightPx) {
      headChild.style.height = heightPx;
    }
    row.classList.toggle('active-row', ctx.focus.hasRow(rowNumber, visual));
    row.classList.toggle('whole-row-selected', S.wholeRowSelected && S.selected?.row === rowNumber);
    const tableMode = isTableHeader(S.autoFilter);
    row.classList.toggle('table-header-row', tableMode && S.autoFilter?.row === rowNumber);
    row.classList.toggle(
      'table-band',
      Boolean(
        tableMode &&
          S.autoFilter &&
          rowNumber > S.autoFilter.row &&
          (visual - S.autoFilter.row) % 2 === 0,
      ),
    );
    let byColumn: Record<number, CellData | undefined> = rowColumns(rowData) ?? {};
    if (panels.editCopy?.grid.active) {
      byColumn = { ...byColumn };
      for (const { col, letter } of columnLayouts) {
        byColumn[col] =
          panels.editCopy.grid.project(ctx.sheet, `${letter}${rowNumber}`, byColumn[col]) ??
          undefined;
      }
    }
    const belowRow = S.filtered
      ? ctx.data.rows[visual + 1 - ctx.request.displayStart]
      : ctx.rowDataByNumber.get(this.o.nextVisibleRow(rowNumber + 1));
    const belowColumns: Record<number, CellData | undefined> = rowColumns(belowRow) ?? {};
    const redecorate = row._xlDecorVersion !== S.decorVersion;
    const newCells = document.createDocumentFragment();
    const existingCells = (row._xlCells ??= new Map<number, GridCellElement>());
    const cells = retain ? new Map(existingCells) : new Map<number, GridCellElement>();
    const remove: GridCellElement[] = [];
    const stableRows =
      row._xlBelow === belowRow?.number &&
      row._xlLayoutVersion === ctx.layoutVersion &&
      !panels.editCopy?.grid.active;
    const stableColumns = row._xlGridKey === ctx.headerKey;
    const mergeFree =
      S.filtered ||
      !mergedCells.root ||
      !mergedCells.intersect(
        rowNumber,
        belowRow?.number ?? rowNumber + 1,
        ctx.bodyLayouts[0]?.col ?? 1,
        ctx.lastCol,
      ).length;
    row._xlHeavy = Boolean(
      rowData?.cells.some(
        (c) =>
          Boolean(c.richText) ||
          Boolean(c.conditional) ||
          c.raw.length + c.display.length + (c.formula?.length ?? 0) > 512,
      ),
    );

    const outerTop = rowTopPx === 0;
    ctx.edge.mergeFree = mergeFree;
    ctx.edge.outerTop = outerTop;
    const rowCtx: RowReconcileContext = {
      visual,
      rowNumber,
      rowData,
      belowRow,
      savedRow,
      headChild,
      columnLayouts,
      byColumn,
      belowColumns,
      existingCells,
      cells,
      newCells,
      remove,
      redecorate,
      stableRows,
      stableColumns,
      mergeFree,
      outerTop,
    };

    for (let layoutIndex = 0; layoutIndex < columnLayouts.length; layoutIndex++) {
      if (
        sliced &&
        columnLayouts.length > 48 &&
        (layoutIndex & 7) === 0 &&
        performance.now() - timer.sliceStart >= sliceBudget
      ) {
        timer.cpuMs += performance.now() - timer.sliceStart;
        yield;
        timer.sliceStart = performance.now();
      }
      this.reconcileCell(ctx, rowCtx, layoutIndex, sliced);
    }

    if (!oldRow && newCells.childNodes.length) row.appendChild(newCells);
    for (const [col, existingCell] of existingCells) {
      if (!cells.has(col)) remove.push(existingCell);
    }
    if (sliced && ctx.liveRoom > 0 && (!oldRow || row === oldRow)) {
      const additions: [number, GridCellElement][] = [];
      for (const [col, node] of cells) {
        if (!oldRow?._xlCells?.has(col)) additions.push([col, node]);
      }
      if (additions.length && additions.length <= ctx.liveRoom) {
        ctx.liveRoom -= additions.length;
        if (!oldRow) {
          if (virtualScroll.scale !== 1) {
            row.style.top = `${virtualScroll.rowPosition(logicalTop, S.renderedScrollTop)}px`;
          }
          ctx.rowsLayer.append(row);
          ctx.previous.set(visual, row);
        }
        const ready = document.createDocumentFragment();
        for (const [col, node] of additions) {
          if (node.parentNode !== row) ready.appendChild(node);
          existingCells.set(col, node);
          if (node._xlModel && node.dataset.ref) S.cellMap.set(node.dataset.ref, node._xlModel);
        }
        if (ready.childNodes.length) row.appendChild(ready);
        S.rowNumberByVisual.set(visual, rowNumber);
      }
    }
    ctx.updates.push({ row, cells, newCells, remove, below: belowRow?.number });
    ctx.next.set(visual, row);
  }

  private commitRenderedBatch(
    ctx: RenderBatchContext,
    sliced: boolean,
    retain: boolean,
    started: number,
    timer: SliceTimer,
  ): void {
    const {
      S,
      motion,
      selectionHighlight,
      syncTableColumnHeaders,
      updateSearchNavButtons,
      panels,
    } = this.o.d;
    if (S.renderedHeadersKey !== ctx.headerKey) {
      this.renderColumnHeaders(ctx.visibleColumns, ctx.width, selectionHighlight());
      S.renderedHeadersKey = ctx.headerKey;
    }
    for (const { row, cells, newCells, remove, below } of ctx.updates) {
      if (newCells.childNodes.length) row.appendChild(newCells);
      for (const cell of remove) {
        if (cell.parentNode === row) cell.remove();
      }
      row._xlCells = cells;
      row._xlGridKey = ctx.headerKey;
      row._xlBelow = below;
      row._xlLayoutVersion = ctx.layoutVersion;
      row._xlDecorVersion = ctx.initialDecor;
    }
    if (retain) {
      for (const [visual, row] of ctx.next) {
        if (!ctx.rowNumbers.has(visual)) ctx.rowNumbers.set(visual, Number(row.dataset.row));
        for (const node of row._xlCells?.values() ?? []) {
          if (node._xlModel && node.dataset.ref && !ctx.models.has(node.dataset.ref)) {
            ctx.models.set(node.dataset.ref, node._xlModel);
          }
        }
      }
    }
    S.cellMap = ctx.models;
    S.rowNumberByVisual = ctx.rowNumbers;
    ctx.rowsLayer.appendChild(ctx.newNodes);
    for (const row of ctx.replacedRows) row.remove();
    for (const [visual, row] of ctx.previous) {
      if (!ctx.next.has(visual)) this.retireRow(row);
    }
    S.renderedRows = ctx.next;
    S.renderedScrollTop = ctx.physicalScroll;
    if (sliced) this.followGridScroll(true);
    if (!sliced) syncTableColumnHeaders();
    if (sliced && S.decorVersion !== ctx.initialDecor) {
      const current = selectionHighlight();
      for (const [visual, row] of ctx.next) {
        const number = Number(row.dataset.row);
        row.classList.toggle('active-row', current.hasRow(number, visual));
        row.classList.toggle(
          'whole-row-selected',
          S.wholeRowSelected && S.selected?.row === number,
        );
        for (const [col, node] of row._xlCells ?? []) {
          this.decorateMergedCell(node, number, col, current);
          this.decorateGridCell(node, number, col, node.dataset.ref ?? '', current);
        }
        row._xlDecorVersion = S.decorVersion;
      }
    }
    if (S.selected || S.range || S.multiRanges.length) {
      if (sliced) this.o.scheduleRangeFrames();
      else this.o.paintRangeFrames();
    }
    const hasVisibleRows = S.filtered
      ? ctx.data.rows.length > 0
      : this.o.visibleSourceCount(1, S.maxRow) > 0;
    const gridEmpty = requireEl('gridEmpty');
    gridEmpty.hidden = hasVisibleRows;
    if (!hasVisibleRows) {
      gridEmpty.textContent = S.filtered
        ? localize('ui.viewportPipeline.thereNoVisibleFilterRecords')
        : localize('ui.viewportPipeline.thereNoVisibleRowsAll');
    }
    this.updateGridStatus(ctx.data);
    panels.editCopy?.grid.schedulePosition();
    panels.traceUI?.refreshPulse();
    updateSearchNavButtons();
    S.renderMetrics = {
      commits: S.renderMetrics.commits + 1,
      reusedRows: ctx.reusedRows,
      createdRows: ctx.createdRows,
      createdCells: ctx.createdCells,
      lastMs: Math.round((timer.cpuMs + performance.now() - timer.sliceStart) * 100) / 100,
    };
    motion.observe('render', performance.now() - started);
  }

  *gridSteps(
    data: SheetViewportResponse,
    request: ViewportRequest,
    sliced: boolean,
    sliceBudget = sliced ? 6 : 0,
    retain = false,
  ): Generator<void, void, void> {
    const started = performance.now();
    const timer: SliceTimer = { sliceStart: started, cpuMs: 0 };
    const ctx = this.prepareRenderContext(data, request, sliced, retain);
    const navScheduling = (navigator as { readonly scheduling?: BrowserInputScheduling }).scheduling;

    for (const visual of ctx.visuals) {
      yield* this.reconcileRow(ctx, visual, sliced, sliceBudget, retain, timer);
      const spent = sliced ? performance.now() - timer.sliceStart : 0;
      if (
        sliced &&
        (spent >= sliceBudget ||
          (spent >= 3 && navScheduling?.isInputPending?.({ includeContinuous: true })))
      ) {
        timer.cpuMs += performance.now() - timer.sliceStart;
        yield;
        timer.sliceStart = performance.now();
      }
    }

    this.commitRenderedBatch(ctx, sliced, retain, started, timer);
  }

  private renderColumnHeaders(
    columns: readonly number[],
    width: number,
    focus: SelectionHighlight,
  ): void {
    const {
      S,
      colName,
      selectedColumnSpan,
      decorateTableColumnHeader,
      selectColumnSpan,
      captureColumnSelection,
      paintColumnSelection,
    } = this.o.d;
    const rh = this.o.rowHeadWidth();
    const hh = this.o.headerHeight();
    const fragment = document.createDocumentFragment();
    const corner = document.createElement('div');
    corner.className = 'column-head corner';
    corner.textContent = '';
    corner.style.width = `${rh}px`;
    corner.style.height = `${hh}px`;
    fragment.appendChild(corner);
    const span = selectedColumnSpan();
    for (const col of columns) {
      const head = document.createElement('div');
      const activeCol = focus.hasCol(col);
      head.className =
        'column-head' +
        (activeCol ? ' active' : '') +
        (span && col >= span.start && col <= span.end ? ' column-selected' : '');
      head.style.left = `${rh + this.o.colLeft(col)}px`;
      head.style.width = `${this.o.colWidth(col)}px`;
      head.style.height = `${hh}px`;
      head.dataset.col = String(col);
      if (!decorateTableColumnHeader(head, col)) {
        const label = document.createElement('span');
        label.textContent = colName(col);
        head.appendChild(label);
      }
      const grip = document.createElement('span');
      grip.className = 'column-resize-grip';
      this.o.sizing.bindResizeGrip(grip, 'col', col);
      head.append(grip);
      head.addEventListener('click', (event: MouseEvent) => {
        if (
          event.target instanceof Element &&
          event.target.closest('.column-resize-grip,.column-filter,.auto-filter-button')
        ) {
          return;
        }
        if (event.detail === 0) {
          selectColumnSpan(event.shiftKey ? (S.columnAnchor || col) : col, col);
          captureColumnSelection();
        }
      });
      fragment.appendChild(head);
    }
    const headers = requireEl('columnHeaders');
    headers.style.width = `${width}px`;
    headers.style.height = `${hh}px`;
    headers.replaceChildren(fragment);
    paintColumnSelection();
  }

  private updateGridStatus(data: SheetViewportResponse): void {
    const { S } = this.o.d;
    const sheet = S.sheet ?? '';
    if (S.previewOnly) {
      requireEl('gridStatus').textContent = localize(
        'ui.viewportPipeline.firstScreenPreviewCompleteIndex7822e2f',
        { sheet },
      );
      return;
    }
    const total = S.filtered ? data.totalRows : S.maxRow;
    const filterText = S.filtered
      ? ` ${localize('ui.viewportPipeline.rowsAfterFilteringMarked', {
          total: total.toLocaleString(interfaceLocale()),
        })}`
      : '';
    const tableText = isTableHeader(S.autoFilter)
      ? ` ${localize('ui.viewportPipeline.headerRow', {
          row: S.autoFilter.row,
          detail: S.autoFilter.detected ? localize('ui.viewportPipeline.automatic') : '',
        })}`
      : '';
    const label = localize('ui.viewportPipeline.usedArea', {
      sheet,
      dimension: S.dimension,
      filterText,
      tableText,
    });
    const gridStatus = requireEl('gridStatus');
    if (gridStatus.textContent !== label) gridStatus.textContent = label;
    requireEl('filterStatus').hidden = !S.filtered;
    requireButton('clearFilterBtn').disabled = !S.filtered;
  }
}
