/**
 * Worksheet lifecycle, conditional stats polling, freeze panes, AutoFilter /
 * advanced filter & multi-sort orchestration, text table headers, row-view
 * adoption, named view capture/apply, task recovery adoption, and search execution.
 */
import { interfaceLocale, t as localize } from '../core/i18n.ts';
import { SheetConditionalStats, type ConditionalStatsDeps } from './sheet-conditional-stats.ts';
import type { ActivityHandle, SelectionArea } from '../contracts/common.ts';
import type {
  AxisViewSettings,
  SourceFilterRule,
  SourceFilterSpec,
  SourceSortKey,
} from '../contracts/analysis.ts';
import type {
  NamedView,
  NamedViewConfig,
  TaskCheckpointInfo,
} from '../contracts/features.ts';
import type {
  AutoFilterRule,
  AutoFilterState,
  CellData,
  FilterStatusResponse,
  IndexStartResponse,
  IndexStatusResponse,
  RowViewState,
  SearchStatusResponse,
  SheetLayoutResponse,
  TextTableHeader,
} from '../contracts/workbook.ts';
import { beginActivity } from '../core/activity.ts';
import { errorMessage, icon } from '../core/display-format.ts';
import { requireButton, requireEl, requireInput, requireSelect, requireTextArea } from '../core/dom.ts';
import type { AutoFilterApplyOptions, AutoFilterDropdown } from './autofilter.ts';
import { estimateConditionalBytes } from './conditional.ts';
import { readGridClientSize } from './freeze.ts';
import type { Geometry } from './geometry.ts';
import { paintBackdrop } from './grid-backdrop.ts';
import type { WorkbookIO } from './grid-workbook-io.ts';
import type { Pictures } from './images.ts';
import type { MergedCells } from './merges.ts';
import type { ReadingMode } from './reading-mode.ts';
import { estimateRichTextBytes } from './richtext.ts';
import type { RowVisibility } from './row-visibility.ts';
import {
  lockedFilterHeader, type FilterViewport, type PendingFilterSpec, type SheetPositionSnapshot,
  type ViewportRequest, type WorkbookState,
} from './state.ts';
import {
  decorateTableHeader,
  isTableHeader,
  tableHeaderFromSource,
  useStickyTableLabels,
} from './table-headers.ts';
import { estimateViewportBytes, type TileCache } from './viewport-cache.ts';
import {
  decodeCachedJobStart,
  decodeFilterStartResponse,
  decodeFilterStatusResponse,
  decodeFreezeViewResponse,
  decodeIndexStartResponse,
  decodeIndexStatusResponse,
  decodeSheetLayoutResponse,
  decodeTextTableHeader,
} from '../core/http-decoders.generated.ts';

/** @httpResponse CachedJobStart */
export interface CachedJobStart {
  readonly jobId: string;
  readonly cached?: boolean;
}

export interface NamedViewPrepared {
  readonly view: NamedView;
  readonly tableHeader?: TextTableHeader | null;
}

// A transaction owns its runtime overrides and coordinates, never a tile,
// selected cell model, rendered row or expanded list of hidden rows.
interface NamedViewOrigin {
  readonly layout: NamedViewConfig['layout'];
  readonly freeze: NamedViewConfig['freeze'];
  readonly maxRow: number;
  readonly maxCol: number;
  readonly position: SheetPositionSnapshot;
  readonly filterId: string;
  readonly rowView?: Pick<RowViewState, 'id' | 'digest' | 'settings'>;
  readonly selection: Pick<WorkbookState,
    'range' | 'multiRanges' | 'rangeAnchor' | 'wholeRowSelected' | 'columnSelection' | 'columnAnchor'>;
  readonly crosshair: NonNullable<WorkbookState['selected']>['crosshair'];
  readonly name: string;
  readonly status: string;
}

const reread = <T>(read: () => T): T => read();

function isExpiredFilter(error: unknown): boolean {
  return error instanceof Error && 'code' in error && error.code === 'service.filter.expired';
}

export const FILTER_OPERATORS: readonly (readonly [string, string])[] = [
  ['contains', localize('ui.common.including')],
  ['notContains', localize('ui.common.notIncluded')],
  ['equals', localize('ui.common.equal')],
  ['notEquals', localize('ui.common.notEqual')],
  ['startsWith', localize('ui.common.beginning')],
  ['endsWith', localize('ui.common.ending')],
  ['gt', localize('ui.common.greaterThan')],
  ['gte', localize('ui.common.greaterThanOrEqual')],
  ['lt', localize('ui.common.lessThan')],
  ['lte', localize('ui.common.lessThanOrEqual')],
  ['blank', localize('ui.common.ifEmptyThenLeaveEmpty')],
  ['notBlank', localize('ui.common.notEmpty')],
];

export interface SheetControllerPanels {
  readonly editCopy?: {
    readonly grid: {
      readonly active: boolean;
      readonly draft?: unknown;
      controls(): void;
      selection(): void;
      act(): Promise<boolean>;
      readonly entry: {
        focusAfterSwitch(): void;
        switchDraft(name: string): unknown;
      };
    };
  } | null;
  readonly traceUI?: { clearPulse(): void; selectionChanged(): void } | null;
  readonly selectionStats?: { clear(): void } | null;
  readonly formulaInspector?: { clear(): void } | null;
  readonly catalogueCenter?: { controls(): void } | null;
  readonly dataRulesCenter?: { controls(): void; resetBook(): void } | null;
  readonly printingCenter?: { controls(): void; resetBook(): void } | null;
  readonly recordCardCenter?: { controls(): void; resetBook(): void } | null;
  readonly selectionQuick?: { changed(): void; resetBook(): void } | null;
  readonly transposeCenter?: { changed(): void; resetBook(): void } | null;
  readonly cellExplanation?: { changed(): void; resetBook(): void } | null;
  readonly profileCenter?: { changed(): void; resetBook(): void } | null;
  readonly rowViews?: {
    readonly busy: boolean;
    readonly serial: number;
    readonly cache: Map<string, { readonly id?: string; readonly settings?: AxisViewSettings }>;
    cancel(): void;
    prepare(options: { readonly signal?: AbortSignal; readonly settings?: AxisViewSettings }): Promise<unknown>;
    prepareFilter(
      filterId: string,
      options: { readonly guard?: () => boolean; readonly signal?: AbortSignal },
    ): Promise<RowViewState>;
    build(options: {
      readonly sheet: string;
      readonly filterId: string;
      readonly settings: AxisViewSettings;
      readonly guard?: () => boolean;
    }): Promise<RowViewState>;
    install(data: RowViewState): void;
    validate(data: RowViewState, sheet: string, filterId: string): RowVisibility | undefined;
    cleanup(id: string): void;
  } | null;
  readonly searchPanel: {
    leavePages(): void;
    buildHits(matches: readonly SearchStatusResponse['matches'][number][]): void;
    applyHighlightClasses(): void;
    displaySummary(message: string): void;
    renderResults(data: {
      readonly matches: readonly SearchStatusResponse['matches'][number][];
      readonly status?: string;
      readonly mode: string;
      readonly truncated?: boolean;
    }): void;
    syncMode(): void;
    poll(
      jobID: string,
      requestID: number,
      alreadyCached: boolean,
      activity?: ActivityHandle | null,
    ): Promise<void>;
  };
  readonly exportCenter: {
    adoptRecovered(start: RecoveredTaskStart, item: TaskCheckpointInfo): Promise<boolean> | boolean;
  };
  readonly autoFilterUI?: AutoFilterDropdown | null;
  readonly readingMode?: ReadingMode | null;
  readonly pictures?: Pick<Pictures, 'reset' | 'load' | 'schedule'> | null;
}

/** @httpResponse RecoveredTaskStart */
export interface RecoveredTaskStart {
  readonly operation: string;
  readonly jobId: string;
  readonly filter?: SourceFilterSpec;
  readonly downloadUrl?: string;
  readonly fileName?: string;
}

export interface SheetControllerDeps extends ConditionalStatsDeps {
  readonly geometry: Geometry;
  readonly mergedCells: MergedCells;
  readonly tiles: TileCache;
  readonly setStatus: (text: string, hidden?: boolean) => void;
  readonly colName: (col: number) => string;
  readonly parseColumn: (text: string) => number;
  readonly parseRef: (text: string | null | undefined) => {
    readonly row: number;
    readonly col: number;
    readonly ref: string;
  } | null;
  readonly sourceRowLimit: () => number;
  readonly sourceColLimit: () => number;
  readonly fontExists: (font: string) => boolean;
  readonly setDisplayFontSelection: (font: string) => void;
  readonly rowHeight: (row?: number) => number;
  readonly colWidth: (col?: number) => number;
  readonly headerHeight: () => number;
  readonly rowHead: () => number;
  readonly sourceRowTop: (row: number) => number;
  readonly rowTop: (row: number) => number;
  readonly rowTotal: (count: number) => number;
  readonly colTotal: (count: number) => number;
  readonly rowAtOffset: (y: number) => number;
  readonly rowVisible: (row: number) => boolean;
  readonly nextVisibleRow: (row: number) => number;
  readonly previousVisibleRow: (row: number) => number;
  readonly filteredBodyCount: () => number;
  readonly prepareFilterViewport: (candidate: FilterViewport, signal?: AbortSignal) => Promise<() => void>;
  readonly getVirtualScrollTop: () => number;
  readonly setVirtualScrollTop: (logical: number) => void;
  readonly updateGeometryBase: () => void;
  readonly updateCanvasSize: () => void;
  readonly viewportKey: (request: ViewportRequest) => string;
  readonly paintInitialPreview: (name: string, epoch: number) => Promise<void>;
  readonly paintRangeFrames: (areas?: readonly SelectionArea[]) => void;
  readonly applyColumnVisibility: () => void;
  readonly openDialog: (id: string) => void;
  readonly closeDialog: (id: string) => void;
  readonly showWorkspace: () => void;
  readonly cellAt: (row: number, col: number) => CellData;
  readonly selectInitialCell: () => void;
  readonly navigateToCell: (
    sheet: string,
    ref: string,
    preserveTrace?: boolean,
    guard?: (() => boolean) | null,
  ) => Promise<boolean>;
  readonly getWorkbookIO: () => WorkbookIO;
  readonly delay?: (ms: number) => Promise<void>;
  readonly panels: SheetControllerPanels;
}

const INDEX_POLL_BACKOFF_MS: readonly number[] = [15, 25, 40, 80, 150];
const LONG_POLL_THRESHOLD_MS = 50;

const delay = (ms: number, signal?: AbortSignal): Promise<void> =>
  new Promise((resolve) => {
    if (signal?.aborted) {
      resolve();
      return;
    }
    const onAbort = (): void => {
      clearTimeout(timer);
      resolve();
    };
    const timer = setTimeout(() => {
      signal?.removeEventListener('abort', onAbort);
      resolve();
    }, ms);
    signal?.addEventListener('abort', onAbort, { once: true });
  });

function searchEditor(mode: string): HTMLInputElement | HTMLTextAreaElement {
  return mode === 'advanced' ? requireTextArea('searchAdvancedInput') : requireInput('searchInput');
}

export function searchKey(mode: string, scope: string, query: string, sheet: string): string {
  const text = query.trim();
  return [
    mode,
    scope,
    mode === 'advanced' ? text : text.toLowerCase(),
    scope === 'all' ? '*' : sheet,
  ].join('\u0000');
}

export class SheetController {
  readonly conditional: SheetConditionalStats;
  private readonly d: SheetControllerDeps;
  private freezeSerial = 0;

  constructor(deps: SheetControllerDeps) {
    this.d = deps;
    this.conditional = new SheetConditionalStats(deps);
  }

  private sheetPresentationKey(): string {
    const { S } = this.d;
    return [S.zoom, S.showStyles, S.showFormulas, window.devicePixelRatio || 1].join('|');
  }

  rememberSheetView(): void {
    const { S, getFrozenPanes, panels } = this.d;
    if (panels.editCopy?.grid.active) return;
    if (
      !S.sheet ||
      !S.indexReady ||
      !S.index ||
      !S.sheetLayout ||
      !S.viewportData ||
      S.filterJob ||
      S.viewportData.data.conditionalStatsPending
    ) {
      return;
    }
    const layout: SheetLayoutResponse = {
      ...S.sheetLayout,
      rows: S.rowSizes,
      cols: S.columnWidths,
      font: S.fontOverride,
      columnMode: S.columnMode,
      columnVisibility: S.columnOverrides,
    };
    const frozen = new Map([...getFrozenPanes().cache].slice(-3));
    let nodes = S.renderedRows.size;
    let retainedText = 0;
    const textBytes = (cell: CellData | null | undefined): number =>
      2 * ((cell?.raw.length ?? 0) + (cell?.display.length ?? 0) + (cell?.formula?.length ?? 0));
    for (const row of S.renderedRows.values()) {
      nodes += row._xlCells?.size ?? 0;
      for (const cell of row._xlCells?.values() ?? []) {
        nodes += (cell.childElementCount || 0) + (cell._xlRichNode?.childNodes.length ?? 0) * 2;
        nodes +=
          (cell._xlborderRightParts?.childElementCount ?? 0) +
          (cell._xlborderBottomParts?.childElementCount ?? 0);
        retainedText +=
          textBytes(cell._xlModel) +
          estimateRichTextBytes(cell._xlModel?.richText) +
          estimateConditionalBytes(cell._xlModel?.conditional);
      }
    }
    const bytes =
      estimateViewportBytes(S.viewportData.data) +
      [...frozen.values()].reduce((n, data) => n + estimateViewportBytes(data), 0) +
      512 +
      nodes * 1024 +
      retainedText +
      textBytes(S.selected) +
      estimateRichTextBytes(S.selected?.richText) +
      estimateConditionalBytes(S.selected?.conditional) +
      (layout.sourceMerges?.length ?? 0) * 224 +
      (layout.sourceRows?.length ?? 0) * 128 +
      (Object.keys(layout.rows ?? {}).length +
        Object.keys(layout.cols ?? {}).length +
        Object.keys(layout.sourceCols ?? {}).length) *
        96;
    const old = S.sheetViews.get(S.sheet);
    if (old) S.sheetViewsBytes -= old.bytes;
    S.sheetViews.delete(S.sheet);
    if (bytes > 16 * 1024 * 1024) return;
    S.sheetViews.set(S.sheet, {
      bytes,
      index: S.index,
      layout,
      freeze: { ...S.freeze },
      entry: S.viewportData,
      frozen,
      selected: S.selected,
      filterId: S.filterId,
      maxRow: S.maxRow,
      maxCol: S.maxCol,
      rows: S.renderedRows,
      presentation: this.sheetPresentationKey(),
      hasConditionalData: !S.tilesSkippedConditional,
      conditionalStatsReady:
        S.conditionalStatsState === 'done' || S.conditionalStatsState === 'not_needed',
    });
    S.sheetViewsBytes += bytes;
    while (S.sheetViews.size > 6 || S.sheetViewsBytes > 16 * 1024 * 1024) {
      const oldestKey = S.sheetViews.keys().next().value;
      if (oldestKey === undefined) break;
      const oldest = S.sheetViews.get(oldestKey);
      if (oldest) S.sheetViewsBytes -= oldest.bytes;
      S.sheetViews.delete(oldestKey);
    }
  }

  finishSheetSwitch(epoch: number, ready = true): void {
    const { S, panels } = this.d;
    if (epoch !== S.sheetEpoch) return;
    S.sheetLoadingEpoch = 0;
    const grid = requireEl('grid');
    grid.inert = !ready;
    grid.parentElement?.classList.remove('sheet-switching');
    panels.editCopy?.grid.controls();
    if (ready && panels.editCopy?.grid.active) {
      panels.editCopy.grid.selection();
      panels.editCopy.grid.entry.focusAfterSwitch();
    }
    this.refreshReadControls();
  }

  selectSheetTab(name: string): Promise<boolean | undefined> {
    const editor = this.d.panels.editCopy?.grid;
    const draft = editor?.active ? editor.entry.switchDraft(name) : null;
    return this.selectSheet(name, '', false, null, null, { retainedDraft: draft });
  }

  private sheetPosition(): SheetPositionSnapshot {
    const { S, getVirtualScrollTop } = this.d;
    return {
      top: getVirtualScrollTop(), left: requireEl('grid').scrollLeft,
      // Empty projections have no active address. Let selectInitialCell check
      // the restored projection instead of fetching an excluded A1.
      ref: S.selected?.ref ?? '', visual: S.selectedVisualIndex, frozenThrough: S.selectedFrozenThrough,
    };
  }

  private async pollIndex(
    jobID: string,
    epoch: number,
    activity: ActivityHandle | null | undefined,
    signal?: AbortSignal,
  ): Promise<IndexStatusResponse | null> {
    const { S, api, getWorkbookIO } = this.d;
    const wait = this.d.delay ?? ((ms: number) => delay(ms, signal));
    let attempt = 0;
    while (epoch === S.sheetEpoch && !signal?.aborted) {
      const started = performance.now();
      const progress = await api(
        `/api/index/status?id=${encodeURIComponent(jobID)}&wait=1`,
        signal ? { signal } : undefined,
        decodeIndexStatusResponse,
      );
      if (epoch !== S.sheetEpoch || signal?.aborted) return null;
      getWorkbookIO().reportIndexProgress(activity, progress);
      if (progress.status === 'error') throw new Error(progress.error || localize('ui.sheetController.indexCreationFailed'));
      if (progress.status === 'cancelled') throw new Error(localize('ui.sheetController.indexTaskCancelled'));
      if (progress.status === 'done') return progress;
      const elapsed = performance.now() - started;
      if (elapsed >= LONG_POLL_THRESHOLD_MS) {
        attempt = 0;
      } else {
        const ms = INDEX_POLL_BACKOFF_MS[Math.min(attempt, INDEX_POLL_BACKOFF_MS.length - 1)] ?? 150;
        attempt++;
        await wait(ms);
      }
    }
    return null;
  }

  async selectSheet(
    name: string,
    targetRef = '',
    preserveTrace = false,
    navigationGuard: (() => boolean) | null = null,
    openingActivity: ActivityHandle | null = null,
    { retainedDraft, restore }: { readonly retainedDraft?: unknown; readonly restore?: NamedViewOrigin } = {},
  ): Promise<boolean | undefined> {
    const {
      S,
      api,
      geometry,
      mergedCells,
      tiles,
      toast,
      setStatus,
      colName,
      parseRef,
      sourceRowLimit,
      sourceColLimit,
      fontExists,
      setDisplayFontSelection,
      rowVisible,
      filteredBodyCount,
      setVirtualScrollTop,
      updateGeometryBase,
      updateCanvasSize,
      invalidateViewport,
      loadViewport,
      viewportKey,
      paintInitialPreview,
      paintRangeFrames,
      applyColumnVisibility,
      getCell,
      cellAt,
      selectCell,
      selectInitialCell,
      navigateToCell,
      getFrozenPanes,
      getWorkbookIO,
      panels,
    } = this.d;

    if (
      panels.editCopy?.grid.active &&
      panels.editCopy.grid.draft &&
      panels.editCopy.grid.draft !== retainedDraft &&
      !(await panels.editCopy.grid.act())
    ) {
      return false;
    }
    if (navigationGuard && !navigationGuard()) return undefined;
    if (!name || !S.opened) return undefined;
    if (S.sheet === name && S.indexReady) {
      return targetRef ? navigateToCell(name, targetRef, preserveTrace, navigationGuard) : true;
    }
    panels.dataRulesCenter?.resetBook();
    panels.printingCenter?.resetBook();
    panels.recordCardCenter?.resetBook();
    panels.selectionQuick?.resetBook();
    panels.transposeCenter?.resetBook();
    panels.cellExplanation?.resetBook();
    panels.profileCenter?.resetBook();

    const grid = requireEl('grid');
    if (S.sheet && S.indexReady) {
      S.positionsBySheet.set(S.sheet, this.sheetPosition());
      this.rememberSheetView();
    }
    const previousView = restore?.position ?? S.positionsBySheet.get(name);
    if (preserveTrace) panels.traceUI?.clearPulse();
    else panels.traceUI?.selectionChanged();
    let warm = S.sheetViews.get(name) ?? null;
    if (warm && warm.filterId !== (S.filtersBySheet.get(name) ?? '')) warm = null;
    S.sheetLoadAbort?.abort();
    const opening = new AbortController();
    S.sheetLoadAbort = opening;
    const workbookIO = getWorkbookIO();
    if (S.indexJob) void workbookIO.cancelIndex(S.indexJob);
    if (S.filterJob) void this.cancelFilter(S.filterJob);
    this.conditional.cancelConditionalStats(true, false);
    S.tilesSkippedConditional = false;
    invalidateViewport({ preserveDOM: true });
    S.reusableSheetRows = warm?.presentation === this.sheetPresentationKey() ? warm.rows : null;
    S.reusableSheetData = S.reusableSheetRows && warm ? warm.entry.data : null;
    S.navigationAbort?.abort();
    ++S.navigationTicket;
    const epoch = ++S.sheetEpoch;
    panels.rowViews?.cancel();
    S.rowView = null;
    S.rowVisibility = null;
    S.rowViewFailure = false;
    geometry.rows.setHidden([]);
    S.sheetLoadingEpoch = epoch;
    panels.editCopy?.grid.controls();
    grid.inert = true;
    grid.parentElement?.classList.add('sheet-switching');
    panels.pictures?.reset();
    S.sheet = name;
    S.sourceRowSizes = [];
    S.sourceColumnWidths = {};
    S.sourceDefaultRow = 0;
    S.sourceDefaultCol = 0;
    S.sourceGridLines = S.source?.format !== 'xls-html';
    this.conditional.updateSourceAppearance();
    S.index = null;
    S.indexReady = false;
    S.sheetLayout = null;
    mergedCells.load([]);
    S.window = null;
    const frozenPanes = getFrozenPanes();
    frozenPanes.reset();
    S.freeze = { rows: 0, cols: 0 };
    setDisplayFontSelection('');
    S.cellMap.clear();
    S.rowNumberByVisual.clear();
    if (!preserveTrace) S.traceRefs = [];
    S.filterId = S.filtersBySheet.get(name) ?? '';
    S.filtered = Boolean(S.filterId);
    S.filterTotal = S.filterTotalsBySheet.get(name) ?? 0;
    if (S.source?.format === 'txt' && !S.autoFiltersBySheet.has(name)) {
      S.autoFiltersBySheet.set(name, tableHeaderFromSource(S.source.tableHeader));
    }
    S.autoFilter = S.autoFiltersBySheet.get(name) ?? null;
    ++S.textHeaderRevision;
    S.selected = null;
    S.wholeRowSelected = false;
    S.range = null;
    S.multiRanges = [];
    S.rangeAnchor = null;
    paintRangeFrames([]);
    S.columnSelection = null;
    S.columnAnchor = 0;
    panels.selectionStats?.clear();
    S.selectedVisualIndex = 1;
    requireInput('nameBox').value = '';
    panels.formulaInspector?.clear();
    requireEl('formulaValue').textContent = '-';
    requireButton('tracePrecedentsBtn').disabled = true;
    requireButton('traceDependentsBtn').disabled = true;
    requireButton('cellDetailBtn').disabled = true;
    requireEl('filterStatus').hidden = !S.filtered;
    requireButton('clearFilterBtn').disabled = !S.filtered;
    this.updateAutoFilterButton();
    requireEl('gridEmpty').hidden = true;
    requireEl('indexOverlay').hidden = true;
    S.previewOnly = false;
    requireEl('retryIndexBtn').hidden = true;
    requireEl('showRowsRecoveryBtn').hidden = true;
    workbookIO.renderSheetTabs();
    setStatus(localize('ui.sheetController.opening', { name }));
    const activity =
      openingActivity ?? beginActivity(localize('ui.common.preparingScheduleProgress'), { priority: 2, signal: opening.signal });
    const onOpeningAbort = (): void => {
      activity?.end();
    };
    if (openingActivity) opening.signal.addEventListener('abort', onOpeningAbort, { once: true });
    activity?.stage(localize('ui.sheetController.readingWorksheets'), openingActivity ? 65 : 0, 85);
    try {
      const start: IndexStartResponse = warm
        ? { ...(warm.index as IndexStartResponse), ready: true }
        : await api('/api/index/start', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ sheet: name }),
            signal: opening.signal,
          }, decodeIndexStartResponse);
      if (epoch !== S.sheetEpoch) return undefined;
      if (start.ready) {
        S.index = start;
      } else {
        S.indexJob = start.jobId;
        activity?.onCancel(() => {
          void workbookIO.cancelIndex(start.jobId);
        });
        // Give an already prewarmed index one frame to answer. A fast status
        // avoids fetching and mounting a preview that would immediately disappear.
        const preview = requestAnimationFrame(() => {
          if (S.sheetEpoch === epoch && S.indexJob === start.jobId && !opening.signal.aborted) {
            void paintInitialPreview(name, epoch);
          }
        });
        try {
          S.index = await this.pollIndex(start.jobId, epoch, activity, opening.signal);
        } finally {
          cancelAnimationFrame(preview);
        }
      }
      if (epoch !== S.sheetEpoch || !S.index) return undefined;
      S.indexJob = null;
      if (reread(() => S.previewOnly)) {
        for (const row of S.renderedRows.values()) row._xlSheetEpoch = -1;
      }
      S.previewAbort?.abort();
      S.previewAbort = null;
      S.previewOnly = false;
      S.previewData = null;
      cancelAnimationFrame(S.previewFrame);
      S.previewFrame = 0;
      activity?.stage(localize('ui.sheetController.readingWorksheetLayoutProgress'), 85, 95);
      S.usedMaxRow = Math.max(1, S.index.maxRow ?? 1);
      S.usedMaxCol = Math.max(1, S.index.maxCol ?? 1);
      S.dimension =
        S.index.usedDimension || S.index.dimension || `A1:${colName(S.usedMaxCol)}${S.usedMaxRow}`;
      const layoutTask: Promise<
        { readonly ok: true; readonly value: SheetLayoutResponse } | { readonly ok: false; readonly error: unknown }
      > = warm
        ? Promise.resolve({ ok: true as const, value: warm.layout })
        : api(`/api/layout?sheet=${encodeURIComponent(name)}`, {
            signal: opening.signal,
          }, decodeSheetLayoutResponse).then(
            (value) => ({ ok: true as const, value }),
            (error: unknown) => ({ ok: false as const, error }),
          );
      const knownFreeze = restore?.freeze ?? warm?.freeze;
      const viewTask: Promise<{ readonly rows: number; readonly cols: number } | null> = knownFreeze
        ? Promise.resolve(knownFreeze)
        : api(`/api/view?sheet=${encodeURIComponent(name)}`, {
            signal: opening.signal,
          }, decodeFreezeViewResponse).then(
            (value) => ({ rows: value.rows || 0, cols: value.cols || 0 }),
            () => null,
          );
      const previousRows = panels.rowViews?.cache.get(name);
      const restoreRows = restore?.rowView;
      const settings = restoreRows && previousRows?.id !== restoreRows.id
        ? restoreRows.settings : undefined;
      const rowViewsTask: Promise<{ readonly ok: true } | { readonly ok: false; readonly error: unknown }> =
        panels.rowViews
          ? panels.rowViews.prepare({ signal: opening.signal, settings }).then(
              () => ({ ok: true as const }),
              (error: unknown) => ({ ok: false as const, error }),
            )
          : Promise.resolve({ ok: true as const });
      const [layoutResult, viewResult, rowViewsResult] = await Promise.all([
        layoutTask,
        viewTask,
        rowViewsTask,
      ]);
      if (epoch !== S.sheetEpoch || opening.signal.aborted) return undefined;
      if (!layoutResult.ok) {
        toast(localize('ui.sheetController.failedReadColumnLayout', { detail: errorMessage(layoutResult.error) }), 'error');
      }
      if (layoutResult.ok || restore) {
        const source = layoutResult.ok ? layoutResult.value : {};
        const sizes: SheetLayoutResponse = restore ? { ...source, ...restore.layout } : source;
        S.sheetLayout = sizes;
        mergedCells.load(sizes.sourceMerges);
        S.rowSizes = { ...(sizes.rows ?? {}) };
        S.columnWidths = { ...(sizes.cols ?? {}) };
        S.sourceRowSizes = sizes.sourceRows ? [...sizes.sourceRows] : [];
        S.sourceColumnWidths = { ...(sizes.sourceCols ?? {}) };
        S.sourceGridLines = sizes.sourceGridLines ?? S.source?.format !== 'xls-html';
        S.sourceDefaultRow = sizes.sourceDefaultRow ?? 0;
        S.sourceDefaultCol = sizes.sourceDefaultCol ?? 0;
        this.conditional.updateSourceAppearance();
        S.columnSourceRanges = sizes.sourceHidden ? [...sizes.sourceHidden] : [];
        S.columnMode = sizes.columnMode || 'original';
        S.columnOverrides = { ...(sizes.columnVisibility ?? {}) };
        applyColumnVisibility();
        setDisplayFontSelection(sizes.font && fontExists(sizes.font) ? sizes.font : '');
      } else {
        mergedCells.load([]);
        S.rowSizes = {};
        S.columnWidths = {};
        S.columnSourceRanges = [];
        S.columnMode = 'original';
        S.columnOverrides = {};
        applyColumnVisibility();
        setDisplayFontSelection('');
      }
      S.freeze = viewResult ? { rows: viewResult.rows || 0, cols: viewResult.cols || 0 } : { rows: 0, cols: 0 };
      S.indexReady = true;
      this.updateAutoFilterButton();
      this.updateFreezeUI();
      const gridSize = readGridClientSize(grid);
      S.maxRow = Math.min(
        sourceRowLimit(),
        Math.max(S.usedMaxRow + 18, Math.ceil(gridSize.height / 25) + 4),
      );
      S.maxCol = Math.min(
        sourceColLimit(),
        Math.max(S.usedMaxCol + 3, Math.ceil(gridSize.width / 132) + 2),
      );
      const extent = restore ?? warm;
      if (extent) {
        S.maxRow = Math.min(sourceRowLimit(), Math.max(S.maxRow, extent.maxRow));
        S.maxCol = Math.min(sourceColLimit(), Math.max(S.maxCol, extent.maxCol));
      }
      if (panels.rowViews) {
        if (!rowViewsResult.ok) {
          if (!S.filtered || !isExpiredFilter(rowViewsResult.error)) throw rowViewsResult.error;
          S.filtersBySheet.delete(name);
          S.filterTotalsBySheet.delete(name);
          S.filterId = '';
          S.filtered = false;
          S.filterTotal = 0;
          this.resetFilterSettings(name);
          requireEl('filterStatus').hidden = true;
          requireButton('clearFilterBtn').disabled = true;
          await panels.rowViews.prepare({
            signal: opening.signal,
            settings: restoreRows?.settings ?? previousRows?.settings,
          });
          if (epoch !== S.sheetEpoch) return undefined;
          toast(localize('ui.sheetController.previousFilterResultsHaveBecome'), 'warning');
        }
        const preparedVisibility = this.d.S.rowVisibility;
        if (preparedVisibility) geometry.rows.setHidden(preparedVisibility.hidden);
        if (S.filtered) S.filterTotal = filteredBodyCount();
      }
      updateGeometryBase();
      updateCanvasSize();
      if (previousView && !targetRef) {
        setVirtualScrollTop(previousView.top);
        grid.scrollLeft = previousView.left;
      } else {
        setVirtualScrollTop(0);
        grid.scrollLeft = 0;
      }
      const activeRowView = this.d.S.rowView;
      if (
        warm &&
        (!S.showStyles || warm.hasConditionalData) &&
        (!activeRowView || warm.entry.request.viewId === activeRowView.id)
      ) {
        for (const [key, data] of warm.frozen) frozenPanes.cachePart(key, data);
        tiles.store(viewportKey(warm.entry.request), warm.entry.data, warm.entry.request);
      }
      try {
        activity?.stage(localize('ui.sheetController.displayingCells'), 95, 99);
        await loadViewport(true, epoch, true);
      } catch (error: unknown) {
        if (S.filtered && isExpiredFilter(error)) {
          if (S.sheet) {
            S.filtersBySheet.delete(S.sheet);
            S.filterTotalsBySheet.delete(S.sheet);
            this.resetFilterSettings(S.sheet);
          }
          S.filterId = '';
          S.filtered = false;
          S.filterTotal = 0;
          requireEl('filterStatus').hidden = true;
          requireButton('clearFilterBtn').disabled = true;
          updateCanvasSize();
          await loadViewport(true, epoch, true);
        } else {
          throw error;
        }
      }
      if (epoch !== S.sheetEpoch) return undefined;
      requireEl('indexOverlay').hidden = true;
      setStatus(localize('ui.sheetController.opened', { name }), true);
      let arrived = true;
      if (targetRef) {
        try {
          arrived = await navigateToCell(name, targetRef, preserveTrace, navigationGuard);
        } catch (error: unknown) {
          if (epoch !== S.sheetEpoch) return false;
          toast(errorMessage(error), 'error');
          arrived = false;
        }
        if (epoch !== S.sheetEpoch) return false;
        if (!arrived && !reread(() => S.selected)) selectInitialCell();
      } else if (previousView?.ref) {
        const ref = parseRef(previousView.ref);
        if (
          ref &&
          rowVisible(ref.row) &&
          S.filtered &&
          (!previousView.visual || previousView.frozenThrough !== frozenPanes.effective().rows)
        ) {
          if (!(await navigateToCell(name, ref.ref)) && epoch === S.sheetEpoch && !reread(() => S.selected)) {
            selectInitialCell();
          }
        } else if (ref && rowVisible(ref.row)) {
          const cell =
            S.cellMap.get(ref.ref) ??
            S.frozenCellMap.get(ref.ref) ??
            (warm?.selected?.ref === ref.ref ? warm.selected : null) ??
            (await getCell(name, ref.ref).catch(() => cellAt(ref.row, ref.col)));
          if (epoch !== S.sheetEpoch) return undefined;
          const keep = restore && this.restoreNamedSelection(restore);
          selectCell(cell, ref.row, ref.col, ref.ref, previousView.visual || ref.row,
            false, keep, keep ? restore.crosshair : null);
          grid.focus({ preventScroll: true });
        } else {
          selectInitialCell();
        }
      } else {
        selectInitialCell();
      }
      if (warm) await frozenPanes.refresh(true);
      else frozenPanes.schedule(true);
      if (epoch !== S.sheetEpoch) return undefined;
      this.finishSheetSwitch(epoch);
      if (panels.pictures && this.d.fileFormats.source(S.source?.format).pictureMetadata) {
        const pictures = panels.pictures;
        queueMicrotask(() => {
          if (epoch !== S.sheetEpoch) return;
          pictures
            .load(name, epoch)
            .then(() => pictures.schedule())
            .catch((error: unknown) => {
              if (epoch === S.sheetEpoch) {
                toast(localize('ui.sheetController.imageReadingFailed', { detail: errorMessage(error) }), 'error');
              }
            });
        });
      }
      if (S.showStyles && (!warm?.conditionalStatsReady || !warm.hasConditionalData)) {
        void this.conditional.startConditionalStats(name, epoch, {
          refreshOnReady: Boolean(S.viewportData?.data.conditionalStatsPending),
        });
      } else if (warm?.conditionalStatsReady) {
        S.conditionalStatsState = 'done';
      }
      return arrived;
    } catch (error: unknown) {
      if (epoch !== S.sheetEpoch) return undefined;
      S.previewAbort?.abort();
      S.previewOnly = false;
      requireEl('indexOverlay').hidden = false;
      S.indexReady = false;
      this.finishSheetSwitch(epoch, false);
      requireEl('indexTitle').textContent = localize('ui.sheetController.readFailure', { name });
      requireEl('indexDetail').textContent = errorMessage(error);
      requireEl('retryIndexBtn').hidden = false;
      requireEl('showRowsRecoveryBtn').hidden = !S.rowViewFailure;
      setStatus(localize('ui.sheetController.readingFailure'));
      toast(errorMessage(error), 'error');
      return undefined;
    } finally {
      if (openingActivity) opening.signal.removeEventListener('abort', onOpeningAbort);
      else {
        await activity?.paintIfDue();
        activity?.end();
      }
    }
  }

  refreshReadControls(): void {
    const { panels } = this.d;
    panels.catalogueCenter?.controls();
    panels.dataRulesCenter?.controls();
    panels.printingCenter?.controls();
    panels.recordCardCenter?.controls();
    panels.selectionQuick?.changed();
    panels.transposeCenter?.changed();
    panels.cellExplanation?.changed();
    panels.profileCenter?.changed();
  }

  updateFreezeUI(): void {
    const { S } = this.d;
    this.refreshReadControls();
    const rows = S.freeze.rows;
    const cols = S.freeze.cols;
    const label =
      !rows && !cols ? localize('ui.sheetController.freeze') : localize('ui.sheetController.freeze0dbdef2', { detail: rows ? localize('ui.sheetController.row', { rows }) : '', detail2: cols ? ` ${localize('ui.sheetController.column', { cols })}` : '' });
    requireEl('freezeBtnLabel').textContent = label;
    const status = requireEl('freezeStatus');
    status.hidden = !rows && !cols;
    status.textContent = label;
  }

  openFreezeDialog(): void {
    const { S, openDialog } = this.d;
    if (!S.indexReady) return;
    requireInput('freezeRowsInput').value = String(S.freeze.rows);
    requireInput('freezeColsInput').value = String(S.freeze.cols);
    openDialog('freezeDialog');
  }

  async applyFreeze(rawRows: number, rawCols: number): Promise<void> {
    const {
      S,
      api,
      toast,
      invalidateViewport,
      updateCanvasSize,
      loadViewport,
      closeDialog,
      getFrozenPanes,
      panels,
    } = this.d;
    const rows = rawRows;
    const cols = rawCols;
    if (
      !Number.isSafeInteger(rows) ||
      !Number.isSafeInteger(cols) ||
      rows < 0 ||
      cols < 0 ||
      rows > 30 ||
      cols > 12
    ) {
      toast(localize('ui.sheetController.numberFrozenRowsShouldBe'), 'warning');
      return;
    }
    if (!S.indexReady || !S.sheet) return;
    const sheet = S.sheet;
    const epoch = S.sheetEpoch;
    const serial = ++this.freezeSerial;
    try {
      await api('/api/view', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ sheet, rows, cols }),
      });
      if (epoch !== S.sheetEpoch || sheet !== S.sheet || serial !== this.freezeSerial) return;
      S.freeze = { rows, cols };
      const frozenPanes = getFrozenPanes();
      frozenPanes.reset();
      this.updateFreezeUI();
      invalidateViewport();
      updateCanvasSize();
      await loadViewport(true, epoch);
      if (epoch !== S.sheetEpoch || sheet !== S.sheet || serial !== this.freezeSerial) return;
      frozenPanes.schedule(true);
      panels.pictures?.schedule();
      closeDialog('freezeDialog');
    } catch (error: unknown) {
      if (
        epoch === S.sheetEpoch &&
        sheet === S.sheet &&
        serial === this.freezeSerial &&
        !(error instanceof Error && error.name === 'AbortError')
      ) {
        toast(localize('ui.sheetController.failedSaveFrozenPane', { detail: errorMessage(error) }), 'error');
      }
    }
  }

  currentQueryRules(): readonly SourceFilterRule[] {
    const { S } = this.d;
    if (S.filtered && S.sheet && S.lastRulesBySheet.has(S.sheet)) {
      return S.lastRulesBySheet.get(S.sheet) ?? [];
    }
    if (!S.autoFilter) return [];
    return [...S.autoFilter.rules.values()].map((rule) => ({ ...rule, value: rule.value ?? '' }));
  }

  async runSearch(preferredSheet: string | null = null): Promise<void> {
    const { S, api, panels } = this.d;
    const modeEl = requireSelect('searchMode');
    const mode = modeEl.value;
    const inputEl = searchEditor(mode);
    const input = inputEl.value.trim();
    const currentSheet = preferredSheet || S.sheet || '';
    if (!input || !currentSheet) {
      inputEl.focus();
      return;
    }
    const scope = requireSelect('searchScope').value;
    let query = input;
    if (mode === 'reference' && scope === 'all' && !query.includes('!')) {
      query = `'${currentSheet.replaceAll("'", "''")}'!${query}`;
    }
    const full = requireInput('searchFull').checked;
    const key = (full ? 'full:' : '') + searchKey(mode, scope, query, currentSheet);
    const recoverable = requireInput('searchRecoverable').checked;
    const book = S.book;
    const workbookKey = S.workbookKey;
    const requestID = ++S.searchRequestID;
    S.searchActivity?.end();
    const current = (): boolean =>
      requestID === S.searchRequestID && book === S.book && workbookKey === S.workbookKey;
    if (S.searchJob) await this.cancelSearch(S.searchJob, false);
    if (!current()) return;
    const oldSession = S.searchSession;
    if (!full && !recoverable && oldSession?.key === key && oldSession.status === 'done') {
      panels.searchPanel.displaySummary(localize('ui.sheetController.itemsMatchedRetained', { count: oldSession.matches.length }));
      panels.searchPanel.renderResults({ matches: oldSession.matches, status: 'done', mode });
      return;
    }
    this.beginSearchSession({ key, sheet: currentSheet, input, query, mode, scope, full });
    const cached = !full && !recoverable ? S.searchCache.get(key) : undefined;
    if (cached && S.searchSession) {
      S.searchSession.matches = [...cached.matches];
      panels.searchPanel.buildHits(S.searchSession.matches);
      panels.searchPanel.renderResults({ ...cached, mode });
      panels.searchPanel.applyHighlightClasses();
      S.searchSession.status = 'done';
      S.searchSession.truncated = Boolean(cached.truncated);
      panels.searchPanel.displaySummary(
        localize('ui.sheetController.itemsMatchedLocalCache', { count: cached.matches.length, detail: cached.truncated ? localize('ui.sheetController.truncated') : '' }),
      );
      requireButton('searchBtn').disabled = false;
      requireEl('cancelSearchBtn').hidden = true;
      return;
    }
    const activity = beginActivity(localize('ui.common.searching'), { slot: 'searchActivity' });
    S.searchActivity = activity;
    try {
      const start = await api(
        '/api/search/start',
        {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({
            sheet: currentSheet,
            query,
            mode,
            scope,
            recoverable,
            full,
            book,
            workbookKey,
          }),
        },
        decodeCachedJobStart,
      );
      if (!current()) {
        void this.cancelSearch(start.jobId, false);
        return;
      }
      S.searchJob = start.jobId;
      await panels.searchPanel.poll(start.jobId, requestID, Boolean(start.cached), activity);
    } catch (error: unknown) {
      if (!current()) return;
      if (S.searchSession) S.searchSession.status = 'error';
      panels.searchPanel.displaySummary(errorMessage(error));
      requireButton('searchBtn').disabled = false;
      requireEl('cancelSearchBtn').hidden = true;
    } finally {
      activity?.end();
    }
  }

  beginSearchSession(spec: {
    readonly key: string;
    readonly sheet: string;
    readonly input: string;
    readonly query: string;
    readonly mode: string;
    readonly scope: string;
    readonly full: boolean;
  }): void {
    const { S, panels } = this.d;
    panels.searchPanel.leavePages();
    S.searchSession = {
      ...spec,
      matches: [],
      status: 'running',
      truncated: false,
      summary: localize('ui.common.searching39739fa'),
      selected: -1,
    };
    requireInput('searchResultFilter').value = '';
    requireSelect('searchResultSheet').value = '';
    S.visibleSearchIndexes = [];
    S.searchSelectedIndex = -1;
    panels.searchPanel.buildHits([]);
    panels.searchPanel.applyHighlightClasses();
    panels.searchPanel.displaySummary(localize('ui.common.searching39739fa'));
    requireEl('searchResults').replaceChildren();
    requireEl('searchResultsPane').hidden = true;
    requireButton('searchBtn').disabled = true;
    requireEl('cancelSearchBtn').hidden = false;
  }

  async cancelSearch(jobID: string | null | undefined, updateUI = true): Promise<void> {
    const { S, api, panels } = this.d;
    if (!jobID) return;
    const owned = S.searchJob === jobID;
    if (owned) {
      S.searchJob = null;
      S.searchActivity?.end();
    }
    if (owned && updateUI) {
      ++S.searchRequestID;
      if (S.searchSession) S.searchSession.status = 'cancelled';
      requireButton('searchBtn').disabled = false;
      requireEl('cancelSearchBtn').hidden = true;
      panels.searchPanel.displaySummary(localize('ui.sheetController.searchCanceledFoundResultsStill'));
    }
    try {
      await api('/api/search/cancel', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ id: jobID }),
      });
    } catch {
      // Already completed.
    }
  }

  async adoptRecoveredTask(start: RecoveredTaskStart, item: TaskCheckpointInfo): Promise<boolean> {
    const { S, showWorkspace, openDialog, toast, panels } = this.d;
    if (item.book !== S.book || item.workbookKey !== S.workbookKey) return false;
    showWorkspace();
    if (start.operation === 'export') return panels.exportCenter.adoptRecovered(start, item);
    if (start.operation === 'search') {
      if (S.searchJob) return false;
      const query = item.query;
      const mode = item.mode || 'value';
      const scope = item.scope || 'current';
      const sheet = item.sheet;
      const key = searchKey(mode, scope, query, sheet);
      const request = ++S.searchRequestID;
      requireSelect('searchMode').value = mode;
      requireSelect('searchScope').value = scope;
      searchEditor(mode).value = query;
      panels.searchPanel.syncMode();
      requireInput('searchFull').checked = Boolean(item.full);
      this.beginSearchSession({
        key: (item.full ? 'full:' : '') + key,
        sheet,
        input: query,
        query,
        mode,
        scope,
        full: Boolean(item.full),
      });
      S.searchJob = start.jobId;
      openDialog('searchDialog');
      panels.searchPanel.poll(start.jobId, request, false).catch((error: unknown) => {
        toast(errorMessage(error), 'error');
      });
      return true;
    }
    if (start.operation === 'filter') {
      const spec = start.filter;
      if (S.filterJob || !spec || !Number.isSafeInteger(spec.headerRow)) return false;
      const book = S.book;
      const key = S.workbookKey;
      const request = S.filterRequest;
      const search = S.searchRequestID;
      const opening = S.sheet !== item.sheet ? this.selectSheet(item.sheet) : null;
      const expectedEpoch = S.sheetEpoch;
      if (opening) await opening;
      const activeSheet = S.sheet;
      if (
        !activeSheet ||
        book !== S.book ||
        key !== S.workbookKey ||
        expectedEpoch !== S.sheetEpoch ||
        request !== S.filterRequest ||
        search !== S.searchRequestID ||
        activeSheet !== item.sheet ||
        !S.indexReady ||
        S.filterJob ||
        S.searchJob
      ) {
        return false;
      }
      const sheet = activeSheet;
      const epoch = S.sheetEpoch;
      const specRules = spec.rules ?? [];
      ++S.filterRequest;
      S.filterJob = start.jobId;
      S.pendingFilterSpec = {
        sheet,
        rules: specRules,
        options: { headerRow: spec.headerRow, sortColumn: spec.sortColumn, descending: spec.descending },
        restore: spec,
      };
      this.filterRecoveryMode(true);
      requireEl('filterProgress').hidden = false;
      requireButton('applyFilterBtn').disabled = true;
      requireEl('cancelFilterJobBtn').hidden = false;
      openDialog('filterDialog');
      this.pollFilter(start.jobId, sheet, epoch).catch((error: unknown) => {
        if (S.filterJob === start.jobId) {
          S.filterJob = null;
          S.pendingFilterSpec = null;
          requireButton('applyFilterBtn').disabled = false;
          requireEl('cancelFilterJobBtn').hidden = true;
          requireEl('filterProgressText').textContent = errorMessage(error);
          toast(errorMessage(error), 'error');
        }
      });
      return true;
    }
    return false;
  }

  private resetFilterSettings(sheet: string): void {
    const { S, panels } = this.d;
    panels.autoFilterUI?.hide();
    S.sortKeysBySheet.delete(sheet);
    S.queryHeaderBySheet.delete(sheet);
    S.lastRulesBySheet.delete(sheet);
    if (S.autoFilter) {
      S.autoFilter = { ...S.autoFilter, rules: new Map(), sortColumn: 0, descending: false };
      S.autoFiltersBySheet.set(sheet, S.autoFilter);
    }
  }

  private installQuerySort(sheet: string, keys: readonly SourceSortKey[], header: number): void {
    const { S } = this.d;
    if (keys.length) S.sortKeysBySheet.set(sheet, [...keys]);
    else S.sortKeysBySheet.delete(sheet);
    S.queryHeaderBySheet.set(sheet, header);
  }

  private commitFilterSettings(pending: PendingFilterSpec): void {
    const { S, panels } = this.d;
    const { sheet, rules, options, draft, restore } = pending;
    panels.autoFilterUI?.hide();
    if (restore) {
      this.installRestoredFilter(sheet, restore);
      return;
    }
    S.lastRulesBySheet.set(sheet, [...rules]);
    this.installQuerySort(sheet, options.sortKeys ?? [], options.headerRow ?? 0);
    if (draft || S.autoFilter) {
      S.autoFilter = draft ?? (S.autoFilter && {
        ...S.autoFilter,
        rules: new Map(rules.map((rule) => [rule.column, rule])),
        sortColumn: options.sortColumn ?? 0,
        descending: Boolean(options.descending),
      });
      S.autoFiltersBySheet.set(sheet, S.autoFilter);
      this.updateAutoFilterButton();
    }
  }

  private installRestoredFilter(sheet: string, spec: SourceFilterSpec): void {
    const { S } = this.d;
    const keys: SourceSortKey[] = spec.sortKeys?.length
      ? [...spec.sortKeys]
      : spec.sortColumn
        ? [{ column: spec.sortColumn, descending: Boolean(spec.descending), mode: '' }]
        : [];
    this.installQuerySort(sheet, keys, spec.headerRow);
    const specRules = spec.rules ?? [];
    S.lastRulesBySheet.set(sheet, [...specRules]);
    if (spec.headerRow) {
      const nextRules = new Map<number, AutoFilterRule>(
        specRules.map((rule) => [
          rule.column,
          { ...rule },
        ]),
      );
      S.autoFilter = {
        ...(S.autoFilter ?? { row: spec.headerRow, startCol: 1, endCol: S.usedMaxCol }),
        row: spec.headerRow,
        startCol: 1,
        endCol: S.usedMaxCol,
        rules: nextRules,
        sortColumn: spec.sortColumn ?? 0,
        descending: Boolean(spec.descending),
      };
      S.autoFiltersBySheet.set(sheet, S.autoFilter);
    } else if (S.autoFilter) {
      S.autoFilter = null;
      S.autoFiltersBySheet.set(sheet, null);
    }
    this.updateAutoFilterButton();
  }

  addFilterRule(
    column: number = this.d.S.selected?.col ?? 1,
    operator = 'contains',
    value = '',
  ): void {
    const { colName } = this.d;
    const row = document.createElement('div');
    row.className = 'filter-rule';
    const colInput = document.createElement('input');
    colInput.className = 'field-control filter-column';
    colInput.value = colName(column);
    colInput.placeholder = localize('ui.sheetController.column52fc639');
    colInput.title = localize('ui.sheetController.columnIdentifierSuchAsOr');
    const op = document.createElement('select');
    op.className = 'field-control filter-operator';
    for (const [v, label] of FILTER_OPERATORS) {
      const option = document.createElement('option');
      option.value = v;
      option.textContent = label;
      op.appendChild(option);
    }
    op.value = operator;
    const val = document.createElement('input');
    val.className = 'field-control filter-value';
    val.value = value;
    val.placeholder = localize('ui.common.filteringValues');
    const remove = document.createElement('button');
    remove.type = 'button';
    remove.className = 'remove-rule';
    remove.innerHTML = icon('x');
    remove.title = localize('ui.sheetController.deletionConditions');
    remove.setAttribute('aria-label', localize('ui.sheetController.deletionConditions'));
    remove.addEventListener('click', () => row.remove());
    op.addEventListener('change', () => {
      val.disabled = ['blank', 'notBlank'].includes(op.value);
      val.placeholder = val.disabled ? localize('ui.sheetController.noNeedFill') : localize('ui.common.filteringValues');
    });
    const fields: readonly (readonly [string, HTMLElement])[] = [
      [localize('ui.common.column'), colInput],
      [localize('ui.sheetController.conditions'), op],
      [localize('ui.common.filteringValues'), val],
    ];
    for (const [caption, control] of fields) {
      const label = document.createElement('label');
      const text = document.createElement('span');
      text.textContent = caption;
      control.setAttribute('aria-label', caption);
      label.append(text, control);
      row.appendChild(label);
    }
    row.appendChild(remove);
    requireEl('filterRules').appendChild(row);
    op.dispatchEvent(new Event('change'));
  }

  updateAutoFilterButton(): void {
    const { S, fileFormats } = this.d;
    S.largeData = S.indexReady && (S.index?.totalRows ?? 0) > fileFormats.largeDataRows;
    requireButton('multiSortBtn').disabled = !S.indexReady;
    for (const id of ['autoFilterSortAsc', 'autoFilterSortDesc']) {
      requireButton(id).disabled = !S.indexReady;
    }
    const largeStatus = requireEl('largeDataStatus');
    largeStatus.hidden = !S.largeData;
    largeStatus.title = localize('ui.sheetController.largeTableModeEnabledDisabling', { largeDataRows: fileFormats.largeDataRows.toLocaleString(interfaceLocale()), queryTempBytes: (fileFormats.queryTempBytes / 1024 ** 3).toLocaleString(interfaceLocale()) });
    const enabled = Boolean(S.autoFilter);
    const button = requireButton('filterOpenBtn');
    button.classList.toggle('format-active', enabled);
    button.setAttribute('aria-pressed', String(enabled));
    button.title = S.autoFilter
      ? localize('ui.sheetController.disableFilteringHeaderAppearsRow', { row: S.autoFilter.row })
      : localize('ui.sheetController.filterCurrentRowAsHeader');
    button.innerHTML = localize('ui.sheetController.filtering', { icon: icon('filter') });
    const headerButton = requireButton('textHeaderBtn');
    headerButton.hidden = S.source?.format !== 'txt';
    headerButton.disabled = !S.indexReady;
    const tableMode = isTableHeader(S.autoFilter);
    headerButton.classList.toggle('format-active', tableMode);
    headerButton.title =
      tableMode && S.autoFilter
        ? localize('ui.sheetController.rowHeaderClickChangeOr', { row: S.autoFilter.row, detail: S.autoFilter.detected ? localize('ui.sheetController.automaticallyRecognized') : '' })
        : localize('ui.sheetController.automaticallyIdentifiedOrSpecifiedTxt');
    document.querySelector('.grid-region')?.classList.toggle('text-table-view', tableMode);
    this.syncTableColumnHeaders();
  }

  syncTableColumnHeaders(): void {
    const { S, getVirtualScrollTop, sourceRowTop, getFrozenPanes } = this.d;
    const config = S.autoFilter;
    const host = requireEl('grid').parentElement;
    if (host) {
      if (config) {
        const pinned = getFrozenPanes().effective().rows;
        host.classList.toggle(
          'table-header-scrolled',
          useStickyTableLabels(
            config,
            getVirtualScrollTop(),
            sourceRowTop(config.row + 1) - sourceRowTop(pinned + 1),
            pinned,
          ),
        );
      } else if (host.classList.contains('table-header-scrolled')) {
        host.classList.remove('table-header-scrolled');
      }
    }
    this.syncGridBackdrop();
  }

  syncGridBackdrop(): void {
    const {
      S,
      headerHeight,
      rowHead,
      colTotal,
      sourceRowTop,
      rowTotal,
      getVirtualScrollTop,
      getFrozenPanes,
      panels,
    } = this.d;
    const backdrop = requireEl('gridBackdrop');
    backdrop.hidden = !panels.readingMode?.textureEnabled || !S.indexReady;
    if (backdrop.hidden) return;
    const grid = requireEl('grid');
    const hh = headerHeight();
    const pinned = getFrozenPanes().effective();
    const rows = S.filtered ? S.filterTotal + pinned.rows : S.usedMaxRow;
    const rh = rowHead();
    const fixedRight = rh + colTotal(S.usedMaxCol);
    const gridSize = readGridClientSize(grid);
    paintBackdrop(backdrop, {
      width: gridSize.width,
      height: gridSize.height,
      rowHead: rh,
      header: hh,
      pinWidth: colTotal(pinned.cols),
      pinHeight: sourceRowTop(pinned.rows + 1),
      right: fixedRight - grid.scrollLeft,
      bottom: hh + rowTotal(rows) - getVirtualScrollTop(),
      fixedRight,
      fixedBottom: hh + rowTotal(S.usedMaxRow),
    });
  }

  decorateTableColumnHeader(head: HTMLElement, col: number): boolean {
    const { S, colName } = this.d;
    return decorateTableHeader(head, col, S.autoFilter, colName, S.indexReady);
  }

  refreshAutoFilterHeaders(): void {
    const { resetGridDOM, renderGridFromCurrentWindow, getFrozenPanes } = this.d;
    resetGridDOM();
    renderGridFromCurrentWindow();
    getFrozenPanes().schedule(true);
  }

  async applyTextTableHeader(number: number, automatic = false): Promise<void> {
    const { S, api, toast, closeDialog, panels } = this.d;
    if (!S.indexReady || !S.sheet || S.source?.format !== 'txt') return;
    const sheet = S.sheet;
    const epoch = S.sheetEpoch;
    const revision = ++S.textHeaderRevision;
    panels.autoFilterUI?.hide();
    if (S.filterJob) await this.cancelFilter(S.filterJob);
    if (epoch !== S.sheetEpoch || sheet !== S.sheet || revision !== S.textHeaderRevision) return;
    let header: TextTableHeader | undefined;
    if (automatic) {
      header = S.source.tableHeader;
      if (!header) {
        toast(localize('ui.sheetController.noReliableHeaderWasIdentified'), 'warning');
        return;
      }
    } else {
      if (!Number.isInteger(number) || number < 1 || number > S.usedMaxRow) {
        toast(localize('ui.sheetController.headerRowsMustBeWithin'), 'warning');
        return;
      }
      try {
        header = await api(
          `/api/table/header?${new URLSearchParams({ sheet, row: String(number) }).toString()}`,
          undefined,
          decodeTextTableHeader,
        );
      } catch (error: unknown) {
        if (epoch === S.sheetEpoch) toast(localize('ui.sheetController.headerReadingFailed', { detail: errorMessage(error) }), 'error');
        return;
      }
    }
    if (epoch !== S.sheetEpoch || sheet !== S.sheet || revision !== S.textHeaderRevision) return;
    if (S.filterId && !(await this.clearFilter())) return;
    if (epoch !== S.sheetEpoch || sheet !== S.sheet || revision !== S.textHeaderRevision) return;
    S.sortKeysBySheet.delete(sheet);
    S.queryHeaderBySheet.delete(sheet);
    S.lastRulesBySheet.delete(sheet);
    S.autoFilter = tableHeaderFromSource(header);
    S.autoFiltersBySheet.set(sheet, S.autoFilter);
    this.updateAutoFilterButton();
    this.refreshAutoFilterHeaders();
    closeDialog('textHeaderDialog');
    toast(localize('ui.sheetController.rowSetAsHeaderTop', { row: header.row }), 'success');
  }

  async disableTextTableHeader(): Promise<void> {
    const { S, closeDialog, panels } = this.d;
    if (!S.indexReady || !S.sheet) return;
    const sheet = S.sheet;
    const epoch = S.sheetEpoch;
    const revision = ++S.textHeaderRevision;
    panels.autoFilterUI?.hide();
    if (S.filterJob) await this.cancelFilter(S.filterJob);
    if (epoch !== S.sheetEpoch || sheet !== S.sheet || revision !== S.textHeaderRevision) return;
    if (S.filterId && !(await this.clearFilter())) return;
    if (epoch !== S.sheetEpoch || sheet !== S.sheet || revision !== S.textHeaderRevision) return;
    S.autoFilter = null;
    S.autoFiltersBySheet.set(sheet, null);
    S.sortKeysBySheet.delete(sheet);
    S.queryHeaderBySheet.delete(sheet);
    S.lastRulesBySheet.delete(sheet);
    this.updateAutoFilterButton();
    this.refreshAutoFilterHeaders();
    closeDialog('textHeaderDialog');
  }

  async toggleAutoFilter(): Promise<void> {
    const { S, toast, panels } = this.d;
    if (!S.indexReady || !S.sheet) return;
    panels.autoFilterUI?.hide();
    if (S.autoFilter && S.source?.format === 'txt') {
      await this.disableTextTableHeader();
      if (!reread(() => S.autoFilter)) toast(localize('ui.sheetController.switchedNormalTextView'));
      return;
    }
    const sheet = S.sheet;
    const epoch = S.sheetEpoch;
    if (S.autoFilter) {
      const rev = ++S.textHeaderRevision;
      if (!(await this.clearFilter())) return;
      if (S.sheet !== sheet || S.sheetEpoch !== epoch || S.textHeaderRevision !== rev) return;
      S.autoFilter = null;
      S.autoFiltersBySheet.set(sheet, null);
      this.refreshAutoFilterHeaders();
      toast(localize('ui.sheetController.automaticFilterDisabled'));
    } else {
      const row = Math.max(1, Math.min(S.usedMaxRow, S.selected?.row ?? 1));
      if (S.source?.format === 'txt') {
        await this.applyTextTableHeader(row);
        return;
      }
      const rev = ++S.textHeaderRevision;
      if (!(await this.clearFilter())) return;
      if (S.sheet !== sheet || S.sheetEpoch !== epoch || S.textHeaderRevision !== rev) return;
      S.autoFilter = {
        row,
        startCol: 1,
        endCol: Math.max(1, S.usedMaxCol),
        rules: new Map(),
        sortColumn: 0,
        descending: false,
      };
      S.autoFiltersBySheet.set(sheet, S.autoFilter);
      this.refreshAutoFilterHeaders();
      toast(localize('ui.sheetController.rowSetAsHeaderClick', { row }), 'success');
    }
    this.updateAutoFilterButton();
  }

  async submitSort(keys: SourceSortKey[], header: number, recoverable: boolean): Promise<void> {
    const { S } = this.d;
    const draft = S.autoFilter ? { ...S.autoFilter, sortColumn: 0, descending: false } : undefined;
    await this.submitFilterRules(this.currentQueryRules(), {
      headerRow: lockedFilterHeader(S) ?? header, sortKeys: keys, recoverable,
    }, draft);
  }

  async applyAutoFilter(options: AutoFilterApplyOptions = {}): Promise<void> {
    const { S } = this.d;
    const draft = options.draft ?? S.autoFilter;
    if (!draft || !S.sheet) return;
    const multi = options.replaceSort ? [] : S.sortKeysBySheet.get(S.sheet) ?? [];
    let rules: readonly SourceFilterRule[];
    if (options.preserveRules) {
      rules = this.currentQueryRules();
    } else if (options.changedColumn !== undefined) {
      // The header map can show only one indicator per column. Preserve the
      // full advanced predicates on every column the user did not edit.
      const col = options.changedColumn;
      const remaining = this.currentQueryRules().filter((rule) => rule.column !== col);
      const replacement = draft.rules.get(col);
      if (replacement) remaining.push({ ...replacement, value: replacement.value ?? '' });
      rules = remaining;
    } else {
      rules = [...draft.rules.values()].map((rule) => ({ ...rule, value: rule.value ?? '' }));
    }
    if (rules.length === 0 && !draft.sortColumn && !multi.length) {
      await this.clearFilter();
      return;
    }
    await this.submitFilterRules(rules, {
      headerRow: draft.row,
      sortColumn: draft.sortColumn,
      descending: draft.descending,
      sortKeys: multi,
      recoverable: Boolean(options.recoverable),
    }, draft);
  }

  async filterSelectedValue(): Promise<void> {
    const { S, toast } = this.d;
    if (!S.indexReady || !S.selected || !S.sheet) return;
    const selected = { ...S.selected };
    const value = selected.display;
    if (value.length > 1024) {
      toast(localize('ui.sheetController.currentCellExceedsCharactersUse'), 'warning');
      return;
    }
    const config: AutoFilterState = S.autoFilter
      ? { ...S.autoFilter, rules: new Map(S.autoFilter.rules) }
      : {
          row: 1, startCol: 1, endCol: Math.max(1, S.usedMaxCol),
          rules: new Map(), sortColumn: 0, descending: false,
        };
    if (selected.row <= config.row) {
      toast(localize('ui.sheetController.selectDataCellsBelowHeader', { row: config.row }), 'warning');
      return;
    }
    config.rules.set(
      selected.col,
      value === ''
        ? { column: selected.col, operator: 'blank', value: '' }
        : { column: selected.col, operator: 'in', values: [value] },
    );
    await this.applyAutoFilter({ draft: config, changedColumn: selected.col });
  }

  openFilter(column: number = this.d.S.selected?.col ?? 1): void {
    const { S, openDialog } = this.d;
    if (!S.sheet) return;
    this.filterRecoveryMode(false);
    requireEl('filterRules').replaceChildren();
    this.addFilterRule(column);
    requireEl('filterProgress').hidden = true;
    requireButton('applyFilterBtn').disabled = false;
    requireEl('cancelFilterJobBtn').hidden = true;
    openDialog('filterDialog');
  }

  private filterRecoveryMode(recovered: boolean): void {
    for (const id of [
      'filterRules',
      'addFilterRuleBtn',
      'applyFilterBtn',
      'filterHelp',
      'filterProgressChoice',
    ]) {
      requireEl(id).hidden = recovered;
    }
  }

  private collectFilterRules(): SourceFilterRule[] {
    const { parseColumn } = this.d;
    const rows = [...requireEl('filterRules').querySelectorAll('.filter-rule')];
    if (!rows.length) throw new Error(localize('ui.sheetController.addAtLeastOneFilter'));
    if (rows.length > 32) throw new Error(localize('ui.sheetController.supportsUpFilteringConditions'));
    return rows.map((row, index) => {
      const colEl = row.querySelector<HTMLInputElement>('.filter-column');
      const opEl = row.querySelector<HTMLSelectElement>('.filter-operator');
      const valEl = row.querySelector<HTMLInputElement>('.filter-value');
      const column = parseColumn(colEl?.value ?? '');
      const operator = opEl?.value ?? 'contains';
      const value = valEl?.value ?? '';
      if (!column) throw new Error(localize('ui.sheetController.columnIdentifierThConditionInvalid', { index: index + 1 }));
      if (!['blank', 'notBlank'].includes(operator) && !value.trim()) {
        throw new Error(localize('ui.sheetController.thConditionRequiresFillingFilter', { index: index + 1 }));
      }
      return { column, operator, value };
    });
  }

  async applyFilter(): Promise<void> {
    const { S, toast } = this.d;
    let rules: SourceFilterRule[];
    try {
      rules = this.collectFilterRules();
    } catch (error: unknown) {
      toast(errorMessage(error), 'error');
      return;
    }
    await this.submitFilterRules(rules, {
      headerRow: S.autoFilter?.row ?? 0,
      recoverable: requireInput('filterRecoverable').checked,
    });
  }

  async submitFilterRules(
    rules: readonly SourceFilterRule[],
    options: PendingFilterSpec['options'] = {},
    draft?: AutoFilterState,
  ): Promise<boolean> {
    const { S, api, setStatus, toast } = this.d;
    const sheet = S.sheet;
    if (!sheet) return false;
    const epoch = S.sheetEpoch;
    const book = S.workbookKey;
    const stopping = S.filterJob ? this.cancelFilter(S.filterJob) : null;
    const ticket = ++S.filterRequest;
    ++S.textHeaderRevision;
    const current = (): boolean =>
      ticket === S.filterRequest &&
      sheet === S.sheet &&
      epoch === S.sheetEpoch &&
      book === S.workbookKey;
    if (stopping) await stopping;
    if (!current()) return false;
    S.filterJob = `pending:${ticket}`;
    requireButton('applyFilterBtn').disabled = true;
    requireEl('filterProgress').hidden = false;
    requireEl('filterBar').style.width = '0%';
    requireEl('filterProgressText').textContent = localize('ui.sheetController.scanningCurrentWorksheet');
    setStatus(localize('ui.sheetController.filtering5cfa1ef', { sheet }));
    S.filterActivity?.end();
    const activity = beginActivity(localize('ui.common.filteringDataProgress'), { slot: 'filterActivity' });
    S.filterActivity = activity;
    try {
      const start = await api('/api/filter/start', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ sheet, rules, ...options, workbookKey: book, book: S.book }),
      }, decodeFilterStartResponse);
      if (!current()) {
        if (S.filterJob === `pending:${ticket}`) S.filterJob = null;
        api('/api/filter/cancel', {
          method: 'POST',
          body: JSON.stringify({ id: start.jobId }),
        }).catch(() => undefined);
        return false;
      }
      S.filterJob = start.jobId;
      S.pendingFilterSpec = { sheet, rules, options, draft };
      requireEl('cancelFilterJobBtn').hidden = false;
      return await this.pollFilter(start.jobId, sheet, epoch, activity);
    } catch (error: unknown) {
      if (!current()) return false;
      S.filterJob = null;
      S.pendingFilterSpec = null;
      requireEl('filterProgressText').textContent = errorMessage(error);
      requireButton('applyFilterBtn').disabled = false;
      requireEl('cancelFilterJobBtn').hidden = true;
      setStatus(localize('ui.sheetController.openedbb2d14e', { sheet }), true);
      toast(errorMessage(error), 'error');
      return false;
    } finally {
      activity?.end();
    }
  }

  async commitRowView(data: RowViewState, guard: () => boolean = () => true): Promise<boolean> {
    const {
      S,
      geometry,
      rowAtOffset,
      getVirtualScrollTop,
      setVirtualScrollTop,
      sourceRowTop,
      filteredBodyCount,
      invalidateViewport,
      updateCanvasSize,
      nextVisibleRow,
      previousVisibleRow,
      loadViewport,
      parseRef,
      rowVisible,
      navigateToCell,
      selectInitialCell,
      getFrozenPanes,
      panels,
    } = this.d;
    if (!guard() || !S.sheet || !panels.rowViews) return false;
    panels.recordCardCenter?.resetBook();
    panels.selectionQuick?.resetBook();
    panels.transposeCenter?.resetBook();
    panels.cellExplanation?.resetBook();
    panels.profileCenter?.resetBook();
    const sheet = S.sheet;
    const epoch = S.sheetEpoch;
    const anchor = S.selected?.ref;
    const current = (): boolean =>
      guard() && sheet === S.sheet && epoch === S.sheetEpoch && S.rowView?.id === data.id;
    const frozenPanes = getFrozenPanes();
    const topSource = S.filtered
      ? 0
      : rowAtOffset(getVirtualScrollTop() + sourceRowTop(frozenPanes.effective().rows + 1));
    panels.rowViews.install(data);
    if (S.rowVisibility) geometry.rows.setHidden(S.rowVisibility.hidden);
    if (S.filtered) S.filterTotal = filteredBodyCount();
    S.sheetViews.clear();
    S.sheetViewsBytes = 0;
    invalidateViewport();
    frozenPanes.reset();
    panels.selectionStats?.clear();
    S.selected = null;
    S.range = null;
    S.multiRanges = [];
    S.rangeAnchor = null;
    S.wholeRowSelected = false;
    updateCanvasSize();
    if (topSource) {
      const next = nextVisibleRow(topSource) || previousVisibleRow(topSource);
      setVirtualScrollTop(
        Math.max(0, sourceRowTop(next || 1) - sourceRowTop(frozenPanes.effective().rows + 1)),
      );
    }
    await loadViewport(true);
    if (!current()) return false;
    if (anchor) {
      const parsed = parseRef(anchor);
      if (parsed && rowVisible(parsed.row)) {
        await navigateToCell(sheet, anchor, false, current);
        return current();
      }
    }
    selectInitialCell();
    frozenPanes.schedule(true);
    return true;
  }

  private releaseFilter(id: string): void {
    if (!id) return;
    this.d.api('/api/filter/clear', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ id }),
    }).catch(() => undefined);
  }

  private filterLayoutRevision(): string {
    const { S, geometry } = this.d;
    return JSON.stringify([geometry.version, this.freezeSerial, S.freeze.rows, S.freeze.cols,
      S.zoom, S.showStyles, S.showFormulas, S.fontOverride, S.maxRow, S.maxCol]);
  }

  private filterViewportRevision(): string {
    const size = readGridClientSize(requireEl('grid'));
    return `${this.d.S.viewportRequest}|${size.width}|${size.height}|${window.devicePixelRatio}`;
  }

  async adoptFilterResult(
    data: Pick<FilterStatusResponse, 'filterId' | 'matchedRows'> | null,
    sheet: string = this.d.S.sheet ?? '',
    initialPreparedRows: RowViewState | null = null,
    options: {
      readonly guard?: () => boolean;
      readonly signal?: AbortSignal;
      readonly config?: NamedViewConfig;
      readonly onCommit?: () => void;
    } = {},
  ): Promise<boolean> {
    const { guard = () => true, signal, onCommit } = options;
    const {
      S, geometry, filteredBodyCount, invalidateViewport, updateCanvasSize,
      prepareFilterViewport, selectInitialCell, getFrozenPanes, panels,
    } = this.d;
    const filterId = data?.filterId ?? '';
    if (data && !filterId) throw new Error(localize('ui.sheetController.filterFailure'));
    const oldID = S.filterId;
    const epoch = S.sheetEpoch;
    const book = S.workbookKey;
    const request = S.filterRequest;
    let rowTicket = initialPreparedRows ? panels.rowViews?.serial : undefined;
    const current = (): boolean =>
      sheet === S.sheet &&
      epoch === S.sheetEpoch &&
      book === S.workbookKey &&
      request === S.filterRequest &&
      oldID === S.filterId &&
      (rowTicket === undefined || rowTicket === panels.rowViews?.serial) &&
      !signal?.aborted &&
      guard();
    let preparedRows = initialPreparedRows;
    try {
      if (!current()) return false;
      if (panels.rowViews && !preparedRows) {
        const pending = panels.rowViews.prepareFilter(filterId, { guard: current, signal });
        rowTicket = panels.rowViews.serial;
        preparedRows = await pending;
      }
      if (!current()) return false;
      const visibility = preparedRows ? panels.rowViews?.validate(preparedRows, sheet, filterId) : undefined;
      const matchedRows = data?.matchedRows ?? 0;
      let paint: () => void;
      for (;;) {
        const revision = this.filterLayoutRevision();
        const viewport = this.filterViewportRevision();
        try {
          paint = await prepareFilterViewport({ filterId, matchedRows, rows: preparedRows,
            visibility, config: options.config }, signal);
        } catch (error) {
          if (!current()) return false;
          if (revision === this.filterLayoutRevision()) throw error;
          if (options.config) throw new Error(localize('ui.viewportPipeline.worksheetDisplayAreaChangedReload'), { cause: error });
          continue;
        }
        if (!current()) return false;
        if (revision === this.filterLayoutRevision()) {
          // Scrollbars and background formatting can invalidate the screen
          // without changing the user's layout or owning the navigation.
          if (viewport === this.filterViewportRevision()) break;
          continue;
        }
        // Reuse the row projection, never the obsolete screen. A later manual
        // layout edit takes precedence over a pending named view.
        if (options.config) throw new Error(localize('ui.viewportPipeline.worksheetDisplayAreaChangedReload'));
      }

      // No awaits from here through publication. Neither the old result nor
      // its row projection is released until the new first screen is ready.
      panels.recordCardCenter?.resetBook();
      panels.selectionQuick?.resetBook();
      panels.transposeCenter?.resetBook();
      panels.cellExplanation?.resetBook();
      panels.profileCenter?.resetBook();
      S.filterId = filterId;
      S.filtered = Boolean(filterId);
      S.filterTotal = matchedRows;
      if (filterId) {
        S.filtersBySheet.set(sheet, filterId);
        S.filterTotalsBySheet.set(sheet, matchedRows);
      } else {
        S.filtersBySheet.delete(sheet);
        S.filterTotalsBySheet.delete(sheet);
      }
      if (preparedRows && panels.rowViews) {
        panels.rowViews.install(preparedRows);
        if (S.rowVisibility) geometry.rows.setHidden(S.rowVisibility.hidden);
        if (filterId) S.filterTotal = filteredBodyCount();
      }
      invalidateViewport();
      S.selected = null;
      S.traceRefs = [];
      const grid = requireEl('grid');
      grid.scrollTop = 0;
      grid.scrollLeft = 0;
      onCommit?.();
      updateCanvasSize();
      paint();
      selectInitialCell();
      getFrozenPanes().schedule(true);
      requireEl('filterStatus').hidden = !filterId;
      requireButton('clearFilterBtn').disabled = !filterId;
      if (oldID !== filterId) this.releaseFilter(oldID);
      return true;
    } finally {
      if (preparedRows && !initialPreparedRows && panels.rowViews && S.rowView?.id !== preparedRows.id) {
        panels.rowViews.cleanup(preparedRows.id);
      }
    }
  }

  private captureLayout(): NamedViewConfig['layout'] {
    const { S } = this.d;
    return {
      rows: { ...S.rowSizes }, cols: { ...S.columnWidths }, font: S.fontOverride,
      columnMode: S.columnMode, columnVisibility: { ...S.columnOverrides },
    };
  }

  private captureNamedOrigin(): NamedViewOrigin {
    const { S } = this.d;
    const rows = S.rowView;
    // Zoom, formula display and styles are workbook-wide. They stay live until
    // commit and are covered by the layout guard, so never overwrite them here.
    return {
      layout: this.captureLayout(), freeze: { ...S.freeze }, maxRow: S.maxRow, maxCol: S.maxCol,
      position: this.sheetPosition(), filterId: S.filterId,
      rowView: rows ? { id: rows.id, digest: rows.digest, settings: rows.settings } : undefined,
      selection: {
        range: S.range, rangeAnchor: S.rangeAnchor, multiRanges: S.multiRanges.slice(),
        wholeRowSelected: S.wholeRowSelected, columnSelection: S.columnSelection, columnAnchor: S.columnAnchor,
      },
      crosshair: S.selected?.crosshair,
      name: requireInput('nameBox').value, status: requireEl('selectionStatus').textContent,
    };
  }

  private restoreNamedSelection(origin: NamedViewOrigin): boolean {
    const { S } = this.d;
    if (S.filterId !== origin.filterId || S.rowView?.digest !== origin.rowView?.digest) return false;
    Object.assign(S, origin.selection);
    if (S.range) requireInput('nameBox').value = origin.name;
    requireEl('selectionStatus').textContent = origin.status;
    return true;
  }

  captureNamedView(): {
    readonly sheet: string;
    readonly filterId: string;
    readonly viewId?: string;
    readonly headerRow: number;
    readonly config: NamedViewConfig;
  } {
    const { S } = this.d;
    if (!S.opened || !S.indexReady || !S.sheet || S.opening || S.sheetLoadingEpoch || S.filterJob) {
      throw new Error(localize('ui.sheetController.completeWorksheetLoadingOrFiltering'));
    }
    const table = S.autoFilter;
    return {
      sheet: S.sheet,
      filterId: S.filtered ? S.filterId : '',
      ...(S.rowView ? { viewId: S.rowView.id } : {}),
      headerRow: S.queryHeaderBySheet.get(S.sheet) ?? table?.row ?? 0,
      config: {
        freeze: { ...S.freeze },
        layout: this.captureLayout(),
        table: table
          ? {
              row: table.row,
              startCol: table.startCol,
              endCol: table.endCol,
              sticky: Boolean(table.table),
            }
          : null,
        zoom: S.zoom,
        showStyles: S.showStyles,
        showFormulas: S.showFormulas,
      },
    };
  }

  private installNamedLayout(config: NamedViewConfig): void {
    const {
      S,
      setDisplayFontSelection,
      applyColumnVisibility,
      rowHeight,
      colWidth,
      headerHeight,
      getFrozenPanes,
    } = this.d;
    S.sheetViews.clear();
    S.sheetViewsBytes = 0;
    S.rowSizes = { ...config.layout.rows };
    S.columnWidths = { ...config.layout.cols };
    S.columnMode = config.layout.columnMode || 'original';
    S.columnOverrides = { ...config.layout.columnVisibility };
    setDisplayFontSelection(config.layout.font);
    S.showStyles = config.showStyles;
    if (!S.showStyles) {
      if (S.conditionalStatsJob) this.conditional.cancelConditionalStats(true, false);
      else this.conditional.updateConditionalStatsUI('');
    } else {
      S.tilesSkippedConditional = false;
    }
    S.showFormulas = config.showFormulas;
    S.zoom = config.zoom;
    S.freeze = { ...config.freeze };
    S.sheetLayout = {
      ...(S.sheetLayout ?? {}),
      rows: S.rowSizes,
      cols: S.columnWidths,
      font: S.fontOverride,
      columnMode: S.columnMode,
      columnVisibility: S.columnOverrides,
    };
    requireEl('zoomValue').textContent = `${S.zoom}%`;
    const formatBtn = requireButton('formatBtn');
    formatBtn.classList.toggle('format-active', S.showStyles);
    formatBtn.setAttribute('aria-pressed', String(S.showStyles));
    requireButton('formulaViewBtn').setAttribute('aria-pressed', String(S.showFormulas));
    applyColumnVisibility();
    this.conditional.updateSourceAppearance();
    this.updateFreezeUI();
    const frozenPanes = getFrozenPanes();
    frozenPanes.reset();
    document.documentElement.style.setProperty('--row-height', `${rowHeight()}px`);
    document.documentElement.style.setProperty('--col-width', `${colWidth()}px`);
    document.documentElement.style.setProperty('--header-height', `${headerHeight()}px`);
  }

  async applyNamedView(
    prepared: NamedViewPrepared,
    data: Pick<FilterStatusResponse, 'filterId' | 'matchedRows' | 'sheet'> | null,
    current: () => boolean,
  ): Promise<boolean> {
    const { S, panels } = this.d;
    const origin = S.sheetEpoch;
    const originSheet = S.sheet;
    const book = S.workbookKey;
    const filterRequest = S.filterRequest;
    const revision = this.filterLayoutRevision();
    if (!current()) return false;
    if (S.filterJob) throw new Error(localize('ui.sheetController.thereFilteringTaskProgressView'));
    const view = prepared.view;
    const sheet = view.source.sheet;
    const config = view.config;
    const query = view.query;
    if (data && (!data.filterId || data.sheet !== sheet)) throw new Error(localize('ui.sheetController.viewQuerySourcesInconsistent'));
    let preparedRows: RowViewState | null = null;
    if (panels.rowViews) {
      preparedRows = await panels.rowViews.build({
        sheet,
        filterId: data?.filterId ?? '',
        settings: config.rowVisibility ?? { mode: 'original' },
        guard: current,
      });
      if (!current()) {
        panels.rowViews.cleanup(preparedRows.id);
        return false;
      }
    }
    let restoreSheet: (() => Promise<boolean | undefined>) | undefined;
    try {
      let table: AutoFilterState | null = null;
      if (config.table) {
        table = config.table.sticky
          ? tableHeaderFromSource(prepared.tableHeader)
          : {
              row: config.table.row,
              startCol: config.table.startCol,
              endCol: config.table.endCol,
              rules: new Map(),
              sortColumn: 0,
              descending: false,
            };
        if (!table || (query.rules?.length && table.row !== query.headerRow)) {
          throw new Error(localize('ui.sheetController.viewHeaderInvalid'));
        }
        const queryRules = query.rules ?? [];
        table.rules = new Map(
          queryRules.map((rule) => [
            rule.column,
            { ...rule },
          ]),
        );
        table.sortColumn = query.sortColumn ?? 0;
        table.descending = Boolean(query.descending);
      }
      if (S.sheetEpoch !== origin || S.filterRequest !== filterRequest || !current()) return false;
      if (revision !== this.filterLayoutRevision()) throw new Error(localize('ui.viewportPipeline.worksheetDisplayAreaChangedReload'));
      const restore = originSheet && originSheet !== sheet && S.indexReady ? this.captureNamedOrigin() : undefined;
      const opening = this.selectSheet(sheet, '', false, current);
      const epoch = S.sheetEpoch;
      const opened = await opening;
      const atTarget = (): boolean => current() && book === S.workbookKey &&
        S.sheet === sheet && S.sheetEpoch === epoch;
      if (!atTarget() || filterRequest !== S.filterRequest) return false;
      if (originSheet === sheet && revision !== this.filterLayoutRevision()) {
        throw new Error(localize('ui.viewportPipeline.worksheetDisplayAreaChangedReload'));
      }
      const request = ++S.filterRequest;
      if (originSheet && originSheet !== sheet) {
        // Only this navigation can consume its snapshot. A newer user action
        // wins even when the failed candidate completes after that action.
        const targetLayout = this.filterLayoutRevision();
        const rowTicket = panels.rowViews?.serial;
        const navigation = S.navigationTicket;
        // A style refresh replaces the cell model but preserves its anchor.
        // An explicit click (even on the same address) creates a new anchor.
        const selected = S.selected?.ref;
        const anchor = S.rangeAnchor;
        const range = S.range;
        const columns = S.columnSelection;
        const ownsTarget = (): boolean => atTarget() && request === S.filterRequest &&
          navigation === S.navigationTicket && selected === S.selected?.ref && anchor === S.rangeAnchor &&
          range === S.range && columns === S.columnSelection &&
          rowTicket === panels.rowViews?.serial && targetLayout === this.filterLayoutRevision();
        restoreSheet = () => this.selectSheet(originSheet, '', false, ownsTarget, null, { restore });
      }
      if (!opened || !S.indexReady) return false;
      const accepted = await this.adoptFilterResult(data, sheet, preparedRows, {
        guard: current,
        config,
        onCommit: () => {
          restoreSheet = undefined;
          this.installNamedLayout(config);
          panels.autoFilterUI?.hide();
          S.autoFilter = table;
          S.autoFiltersBySheet.set(sheet, table);
          const keys: SourceSortKey[] = query.sortKeys?.length
            ? [...query.sortKeys]
            : query.sortColumn
              ? [{ column: query.sortColumn, descending: Boolean(query.descending), mode: '' }]
              : [];
          this.installQuerySort(sheet, keys, query.headerRow);
          S.lastRulesBySheet.set(sheet, [...(query.rules ?? [])]);
          S.pendingFilterSpec = null;
          S.range = null;
          S.multiRanges = [];
          S.rangeAnchor = null;
          S.traceRefs = [];
          this.updateAutoFilterButton();
        },
      });
      if (!accepted) return false;
      if (
        S.showStyles &&
        S.conditionalStatsState !== 'done' &&
        S.conditionalStatsState !== 'not_needed' &&
        !S.conditionalStatsJob
      ) {
        void this.conditional.startConditionalStats(sheet, epoch, {
          refreshOnReady: Boolean(S.viewportData?.data.conditionalStatsPending),
        });
      }
      panels.pictures?.schedule();
      return true;
    } finally {
      if (preparedRows && panels.rowViews && S.rowView?.id !== preparedRows.id) {
        panels.rowViews.cleanup(preparedRows.id);
      }
      if (restoreSheet) await restoreSheet();
    }
  }

  public async pollFilter(
    jobID: string,
    sheet: string = this.d.S.sheet ?? '',
    epoch: number = this.d.S.sheetEpoch,
    initialActivity?: ActivityHandle | null,
  ): Promise<boolean> {
    const { S, api, setStatus, toast } = this.d;
    const activity = initialActivity ?? beginActivity(localize('ui.common.filteringDataProgress'), { slot: 'filterActivity' });
    S.filterActivity = activity;
    try {
      while (S.filterJob === jobID) {
        const data = await api(
          `/api/filter/status?id=${encodeURIComponent(jobID)}&wait=1`,
          undefined,
          decodeFilterStatusResponse,
        );
        if (S.filterJob !== jobID) return false;
        if (S.sheet !== sheet || S.sheetEpoch !== epoch) {
          S.filterJob = null;
          S.pendingFilterSpec = null;
          return false;
        }
        const percent = data.progress ?? 0;
        activity?.job({
          stage: data.stage,
          progress: data.progress,
          scanned: data.scanned,
          total: data.total,
        });
        requireEl('filterBar').style.width = `${percent}%`;
        requireEl('filterProgressText').textContent =
          data.status === 'done'
            ? localize('ui.sheetController.displayingFilteredResults614770e')
            : localize('ui.sheetController.row72d7d52', { stage: data.stage || localize('ui.sheetController.filteringProgress'), detail: data.scanned ?? 0, detail2: data.total ?? 0 });
        if (data.status === 'done') {
          activity?.stage(localize('ui.sheetController.displayingFilteredResults'), 95, 99);
          const abort = new AbortController();
          S.filterCommitAbort = abort;
          let accepted = false;
          try {
            accepted = await this.adoptFilterResult(data, sheet, null, {
              guard: () => S.filterJob === jobID,
              signal: abort.signal,
              onCommit: () => {
                if (S.pendingFilterSpec?.sheet === sheet) {
                  this.commitFilterSettings(S.pendingFilterSpec);
                  S.pendingFilterSpec = null;
                }
              },
            });
          } finally {
            if (S.filterCommitAbort === abort) S.filterCommitAbort = null;
            if (!accepted && data.filterId && data.filterId !== S.filterId) this.releaseFilter(data.filterId);
          }
          if (S.filterJob !== jobID || S.sheet !== sheet || S.sheetEpoch !== epoch) return false;
          if (!accepted) {
            S.filterJob = null;
            S.pendingFilterSpec = null;
            requireButton('applyFilterBtn').disabled = false;
            requireEl('cancelFilterJobBtn').hidden = true;
            requireEl('filterProgressText').textContent = localize('ui.sheetController.viewChangedFilteringTaskCompleted');
            setStatus(localize('ui.sheetController.openedbb2d14e', { sheet }), true);
            return false;
          }
          requireEl('filterProgressText').textContent =
            localize('ui.sheetController.filterCompletedRowsMeetConditions', { filterTotal: S.filterTotal.toLocaleString(interfaceLocale()) });
          requireEl('filterStatus').hidden = false;
          requireButton('clearFilterBtn').disabled = false;
          requireButton('applyFilterBtn').disabled = false;
          requireEl('cancelFilterJobBtn').hidden = true;
          S.filterJob = null;
          setStatus(localize('ui.sheetController.openedbb2d14e', { sheet }), true);
          toast(
            localize('ui.sheetController.filterCompletedRow', { detail: Math.max(0, S.filterTotal - (S.autoFilter?.row ?? 0)).toLocaleString(interfaceLocale()) }),
            'success',
          );
          return true;
        }
        if (data.status === 'error' || data.status === 'cancelled') {
          S.pendingFilterSpec = null;
          requireEl('filterProgressText').textContent = data.error || localize('ui.sheetController.filterCancelled');
          requireButton('applyFilterBtn').disabled = false;
          requireEl('cancelFilterJobBtn').hidden = true;
          S.filterJob = null;
          setStatus(localize('ui.sheetController.openedbb2d14e', { sheet }), true);
          if (data.status === 'error') toast(data.error || localize('ui.sheetController.filterFailure'), 'error');
          return false;
        }
      }
      return false;
    } finally {
      activity?.end();
    }
  }

  async cancelFilter(jobID: string | null | undefined): Promise<void> {
    const { S, api, setStatus } = this.d;
    if (!jobID) return;
    if (S.filterJob === jobID) {
      S.filterActivity?.end();
      S.filterRequest = (S.filterRequest || 0) + 1;
      S.filterCommitAbort?.abort();
      S.filterCommitAbort = null;
      S.filterJob = null;
      S.pendingFilterSpec = null;
      requireButton('applyFilterBtn').disabled = false;
      requireEl('cancelFilterJobBtn').hidden = true;
      requireEl('filterProgressText').textContent = localize('ui.sheetController.filterCancelled');
      setStatus(localize('ui.sheetController.openeda77e173', { detail: S.sheet ?? '' }), true);
    }
    try {
      if (!jobID.startsWith('pending:')) {
        await api('/api/filter/cancel', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ id: jobID }),
        });
      }
    } catch {
      // Ignore already finished filter job.
    }
  }

  async clearFilter(): Promise<boolean> {
    const { S, toast } = this.d;
    const sheet = S.sheet;
    if (!sheet) return false;
    const oldID = S.filterId;
    const epoch = S.sheetEpoch;
    const book = S.workbookKey;
    const stopping = S.filterJob ? this.cancelFilter(S.filterJob) : null;
    const ticket = ++S.filterRequest;
    const current = (): boolean =>
      sheet === S.sheet && epoch === S.sheetEpoch && book === S.workbookKey &&
      ticket === S.filterRequest && S.filterId === oldID;
    if (stopping) await stopping;
    if (!current()) return false;
    if (!oldID) return true;
    try {
      return await this.adoptFilterResult(null, sheet, null, {
        guard: current, onCommit: () => this.resetFilterSettings(sheet),
      });
    } catch (error: unknown) {
      if (current() && !(error instanceof Error && error.name === 'AbortError')) {
        toast(localize('ui.sheetController.filterClearingFailed', { detail: errorMessage(error) }), 'error');
      }
      return false;
    }
  }
}
