import { test } from 'node:test';
import assert from 'node:assert/strict';
import type {
  AnalysisField,
  AnalysisReport,
  AnalysisResult,
  AnalysisWorkspaceResponse,
} from '../contracts/analysis.ts';
import type { ApiRequestOptions } from '../contracts/common.ts';
import type { SheetViewportResponse, WorkbookStatusResponse } from '../contracts/workbook.ts';
import { installDom, MockHTMLCanvasElement } from '../test-helpers/dom-mock.ts';
import {
  makeCellData,
  makeDefaultViewportPipelineDeps,
  makeNoopApi,
  makeTestFileFormatsConfig,
  makeTestFrozenPanes,
} from '../test-helpers/grid-fixture.ts';
import { createFileFormats } from '../core/formats.ts';
import { CellPresenter, type ColumnLayoutItem } from '../grid/cell-view.ts';
import { FrozenPanes } from '../grid/freeze.ts';
import { GridAppearance } from '../grid/grid-appearance.ts';
import { Pictures } from '../grid/images.ts';
import { createInitialWorkbookState, type GridCellElement } from '../grid/state.ts';
import { ViewportPipeline } from '../grid/viewport-pipeline.ts';
import {
  drawChart,
  resetChartListeners,
  resizeCharts,
  resumeObservers,
  setExternalVisibilityControl,
  suspendObservers,
  type ChartResultLike,
} from './charts.ts';
import {
  AnalysisDashboardController,
  type AnalysisDashboardState,
  type ExecutedAnalysisQuery,
} from './dashboard.ts';
import { AnalysisResultCache, type WorkspaceAnalysisQuery } from './results.ts';
import { ANALYSIS_TEMPLATES } from './templates.ts';
import { AnalysisWorkspace } from './workspace.ts';

function makeCell(v: number) {
  return { display: String(v), exact: String(v), count: 1 };
}

function makeQuery(overrides: Partial<WorkspaceAnalysisQuery> = {}): WorkspaceAnalysisQuery {
  return {
    source: 'wb:Sheet1',
    headerRow: 1,
    rows: ['C1'],
    columns: [],
    value: 'C2',
    aggregate: 'sum',
    metrics: [{ field: 'C2', aggregate: 'sum', name: 'Amount' }],
    filters: [],
    transforms: [],
    sort: 'value_desc',
    top: 30,
    precision: 2,
    chart: 'bar',
    chartMetric: 0,
    layout: '',
    ...overrides,
  };
}

function makeResult(): AnalysisResult {
  return {
    rowFields: ['C1'],
    columnKeys: [''],
    metrics: [{ field: 'C2', aggregate: 'sum', name: 'Amount' }],
    rows: [
      {
        keys: ['East'],
        values: [makeCell(420)],
        total: makeCell(420),
        metricValues: [[makeCell(420)]],
        metricTotals: [makeCell(420)],
        count: 3,
      },
      {
        keys: ['West'],
        values: [makeCell(180)],
        total: makeCell(180),
        metricValues: [[makeCell(180)]],
        metricTotals: [makeCell(180)],
        count: 2,
      },
    ],
    totals: [makeCell(600)],
    metricColumnTotals: [[makeCell(600)]],
    metricGrand: [makeCell(600)],
    grand: makeCell(600),
    scanned: 5,
    included: 5,
    invalidNumbers: 0,
    missingFormulaCaches: 0,
    aggregation: 'sum',
  };
}

function makeRect(width = 640, height = 300): DOMRect {
  return {
    x: 0,
    y: 0,
    left: 0,
    top: 0,
    right: width,
    bottom: height,
    width,
    height,
    toJSON() {
      return this;
    },
  };
}

function attachChartCanvasMocks(
  canvas: MockHTMLCanvasElement | HTMLCanvasElement,
  visible = (): boolean => true,
): void {
  Object.defineProperty(canvas, 'getBoundingClientRect', {
    value: () => makeRect(640, 300),
    configurable: true,
    writable: true,
  });
  Object.defineProperty(canvas, 'getClientRects', {
    value: () => (visible() ? [makeRect(640, 300)] : []),
    configurable: true,
    writable: true,
  });
}

function canvasDims(canvas: { readonly width: number; readonly height: number }): readonly [number, number] {
  return [canvas.width, canvas.height];
}

test('FrozenPanes.clearCache clears cached parts and resets byte accounting without wiping live cells', () => {
  const dom = installDom({ fromIndexHtml: true });
  try {
    const state = createInitialWorkbookState(1_048_576, 16_384);
    const grid = document.getElementById('grid') ?? document.createElement('div');
    const panes = new FrozenPanes({
      state,
      grid,
      rowHead: 26,
      api: makeNoopApi(),
      getRequest: () => ({
        context: '',
        filtered: false,
        filterId: '',
        viewId: '',
        excludeThroughRow: 0,
        displayStart: 1,
        displayEnd: 10,
        visibleStart: 1,
        visibleEnd: 10,
        visibleColStart: 1,
        visibleColEnd: 10,
        row: 1,
        offset: 0,
        limit: 10,
        startCol: 1,
        cols: 10,
        selectedCols: null,
        leadRow: 0,
        leadCol: 0,
      }),
      rowHeight: () => 25,
      colWidth: () => 120,
      rowTop: (r) => (r - 1) * 25,
      colLeft: (c) => (c - 1) * 120,
      headerHeight: () => 27,
      colName: (c) => String.fromCharCode(64 + c),
      bindResizeGrip: () => undefined,
      getVirtualScrollTop: () => 0,
      paintRowHeaderBorder: () => undefined,
      updateSharedBorders: () => undefined,
      isPrecedent: () => false,
      isSearchMatch: () => false,
      applyCellStyle: () => undefined,
      onRender: () => undefined,
      paintCell: () => undefined,
      estimateBytes: () => 4096,
      cacheBudget: 1024 * 1024,
      onError: () => undefined,
    });
    const viewport: SheetViewportResponse = {
      sheet: 'Sheet1',
      offset: 0,
      limit: 2,
      totalRows: 10,
      filtered: false,
      maxRow: 10,
      maxCol: 5,
      startCol: 1,
      colCount: 2,
      rows: [],
    };
    const pinnedCell = document.createElement('div') as GridCellElement;
    panes.cells.set('A1', pinnedCell);
    panes.cachePart('corner|1', viewport);
    panes.cachePart('top|1', viewport);
    assert.equal(panes.cache.size, 2);
    assert.equal(panes.cacheSizes.size, 2);
    assert.equal(panes.cacheBytes, 8192);

    panes.clearCache();
    assert.equal(panes.cache.size, 0);
    assert.equal(panes.cacheSizes.size, 0);
    assert.equal(panes.cacheBytes, 0);
    assert.equal(panes.cells.get('A1'), pinnedCell, 'clearCache preserves live pinned cell DOM references');
  } finally {
    dom.restore();
  }
});

test('GridAppearance.clearCache evicts cached CSS style strings so updated styles re-evaluate cleanly', () => {
  const dom = installDom({ fromIndexHtml: true });
  try {
    const state = createInitialWorkbookState(1_048_576, 16_384);
    state.showStyles = true;
    state.styles = [{ bold: true, background: '#FFEEAA' }];
    const appearance = new GridAppearance({
      S: state,
      api: makeNoopApi(),
      colName: (c) => String.fromCharCode(64 + c),
      toast: () => undefined,
      repaint: () => undefined,
      activeMerge: () => null,
      rowTop: (r) => (r - 1) * 25,
      colLeft: (c) => (c - 1) * 100,
      nextVisibleRow: (r) => r,
    });

    const cell1 = document.createElement('div');
    appearance.applyCellStyle(cell1, { style: 0, type: 's', raw: 'A' });
    assert.equal(cell1.style.getPropertyValue('--xl-fill'), '#FFEEAA');

    // Replace palette entry without calling loadStylePalette: cache still holds old CSS until clearCache().
    state.styles = [{ bold: false, background: '#DDEEFF' }];
    const cachedNode = document.createElement('div');
    appearance.applyCellStyle(cachedNode, { style: 0, type: 's', raw: 'A' });
    assert.equal(cachedNode.style.getPropertyValue('--xl-fill'), '#FFEEAA');

    appearance.clearCache();
    const freshNode = document.createElement('div');
    appearance.applyCellStyle(freshNode, { style: 0, type: 's', raw: 'A' });
    assert.equal(freshNode.style.getPropertyValue('--xl-fill'), '#DDEEFF');
  } finally {
    dom.restore();
  }
});

test('CellPresenter.clearCaches clears lookup caches, zeroes its measurement canvas, and re-initializes cleanly', () => {
  const dom = installDom();
  try {
    const createdCanvases: MockHTMLCanvasElement[] = [];
    let measureCalls = 0;
    const origCreate = dom.document.createMockElement.bind(dom.document);
    dom.document.createMockElement = (tag: string) => {
      const el = origCreate(tag);
      if (el instanceof MockHTMLCanvasElement) {
        createdCanvases.push(el);
        Reflect.set(el, 'getContext', () => ({
          font: '',
          measureText: (s: string) => {
            measureCalls++;
            return { width: s.length * 10 };
          },
        }));
      }
      return el;
    };

    const state = createInitialWorkbookState(1_048_576, 16_384);
    state.showStyles = true;
    state.styles = [{}];
    const presenter = new CellPresenter({
      state,
      applyStyle: () => undefined,
      colName: (c) => String.fromCharCode(64 + c),
      scale: () => 1,
      fontStack: (f) => f,
    });

    const textCell = makeCellData(1, 'Long descriptive financial text', {
      type: 'inlineStr',
      style: 0,
    });
    const numCell = makeCellData(1, '1234567890.25', {
      type: 'n',
      style: 0,
    });
    const layouts: readonly ColumnLayoutItem[] = [
      { col: 1, width: 80 },
      { col: 2, width: 120 },
      { col: 3, width: 120 },
    ];

    presenter.create(textCell, {}, 1, 1);
    const widthBefore = presenter.spillWidth(textCell, {}, layouts, 0);
    const numBefore = presenter.numberMetrics(numCell);
    assert.ok(widthBefore > 0);
    assert.ok(numBefore && numBefore.width > 0);
    assert.equal(createdCanvases.length, 1);
    const firstCanvas = createdCanvases[0];
    assert.ok(firstCanvas);
    assert.deepEqual(canvasDims(firstCanvas), [1, 1]);

    const callsAfterWarm = measureCalls;
    assert.equal(presenter.spillWidth(textCell, {}, layouts, 0), widthBefore);
    assert.equal(presenter.numberMetrics(numCell)?.width, numBefore.width);
    assert.equal(measureCalls, callsAfterWarm, 'warm caches must avoid re-measuring');

    presenter.clearCaches();
    assert.deepEqual(canvasDims(firstCanvas), [0, 0], 'offscreen measurement canvas must be zeroed');

    // Next measurements transparently recreate the offscreen canvas and recompute identical metrics.
    const widthAfter = presenter.spillWidth(textCell, {}, layouts, 0);
    const numAfter = presenter.numberMetrics(numCell);
    assert.equal(createdCanvases.length, 2);
    const secondCanvas = createdCanvases[1];
    assert.ok(secondCanvas);
    assert.deepEqual(canvasDims(secondCanvas), [1, 1]);
    assert.ok(measureCalls > callsAfterWarm, 'cleared caches must re-measure cleanly');
    assert.equal(widthAfter, widthBefore);
    assert.equal(numAfter?.width, numBefore.width);
  } finally {
    dom.restore();
  }
});

test('Pictures.copy zeroes temporary PNG conversion canvas in finally on both success and failure', async () => {
  const dom = installDom({ fromIndexHtml: true });
  const prevFetch = globalThis.fetch;
  const prevCreateImageBitmap: unknown = Reflect.get(globalThis, 'createImageBitmap');
  const prevClipboardItem: unknown = Reflect.get(globalThis, 'ClipboardItem');
  const prevClipboard: unknown = Reflect.get(navigator, 'clipboard');
  try {
    const createdCanvases: MockHTMLCanvasElement[] = [];
    let toBlobShouldFail = false;
    let bitmapClosed = 0;
    const origCreate = dom.document.createMockElement.bind(dom.document);
    dom.document.createMockElement = (tag: string) => {
      const el = origCreate(tag);
      if (el instanceof MockHTMLCanvasElement) {
        createdCanvases.push(el);
        Reflect.set(el, 'toBlob', (cb: (b: Blob | null) => void) => {
          cb(toBlobShouldFail ? null : new Blob(['png'], { type: 'image/png' }));
        });
      }
      return el;
    };

    const state = createInitialWorkbookState(1_048_576, 16_384);
    state.sheet = 'Sheet1';
    state.sheetEpoch = 1;
    state.indexReady = true;
    const grid = document.getElementById('grid');
    assert.ok(grid);

    const imagesReply: unknown = {
      images: [
        {
          id: 0,
          kind: 'absolute',
          x: 10,
          y: 10,
          width: 100,
          height: 80,
          name: 'Photo',
          src: '/api/image?id=0',
        },
      ],
    };

    const pictures = new Pictures({
      state,
      grid,
      api: async <T = unknown>() => imagesReply as T,
      toast: () => undefined,
      rowHead: 26,
      scale: () => 1,
      rowTop: () => 0,
      colLeft: () => 0,
      headerHeight: () => 27,
      frozen: () => ({ rows: 0, cols: 0 }),
    });

    await pictures.load('Sheet1', 1);
    pictures.open(0);

    const mockFetchResp = new Response(new Blob(['jpeg-bytes'], { type: 'image/jpeg' }), {
      status: 200,
      headers: { 'Content-Type': 'image/jpeg' },
    });
    globalThis.fetch = async () => mockFetchResp.clone();
    Reflect.set(globalThis, 'createImageBitmap', async () => ({
      width: 320,
      height: 240,
      close() {
        bitmapClosed++;
      },
    }));
    class MockClipboardItem {
      readonly items: Record<string, Blob>;
      constructor(items: Record<string, Blob>) {
        this.items = items;
      }
    }
    Reflect.set(globalThis, 'ClipboardItem', MockClipboardItem);
    Object.defineProperty(navigator, 'clipboard', {
      value: { write: async () => undefined },
      configurable: true,
    });

    const waitUntil = async (predicate: () => boolean, timeoutMs = 2000): Promise<void> => {
      const deadline = Date.now() + timeoutMs;
      while (!predicate() && Date.now() < deadline) {
        await new Promise((r) => setTimeout(r, 10));
      }
    };

    const copyBtn = document.getElementById('pictureCopy');
    assert.ok(copyBtn);
    copyBtn.click();
    await waitUntil(() => createdCanvases.length >= 1 && bitmapClosed >= 1);
    assert.equal(createdCanvases.length, 1);
    const firstCanvas = createdCanvases[0];
    assert.ok(firstCanvas);
    assert.deepEqual(canvasDims(firstCanvas), [0, 0]);
    assert.equal(bitmapClosed, 1);

    // Also verify zeroing when conversion fails
    toBlobShouldFail = true;
    copyBtn.click();
    await waitUntil(() => createdCanvases.length >= 2 && bitmapClosed >= 2);
    assert.equal(createdCanvases.length, 2);
    const secondCanvas = createdCanvases[1];
    assert.ok(secondCanvas);
    assert.deepEqual(canvasDims(secondCanvas), [0, 0]);
    assert.equal(bitmapClosed, 2);
  } finally {
    globalThis.fetch = prevFetch;
    Reflect.set(globalThis, 'createImageBitmap', prevCreateImageBitmap);
    Reflect.set(globalThis, 'ClipboardItem', prevClipboardItem);
    Object.defineProperty(navigator, 'clipboard', { value: prevClipboard, configurable: true });
    dom.restore();
  }
});

test('ViewportPipeline releases inactive caches, overlay background, and full welcome-screen caches/DOM cleanly', async () => {
  const dom = installDom({ fromIndexHtml: true });
  try {
    const rawGrid = dom.document.getElementById('grid');
    assert.ok(rawGrid);
    rawGrid.clientWidth = 800;
    rawGrid.clientHeight = 400;

    const viewportResp: SheetViewportResponse = {
      sheet: 'Sheet1',
      offset: 0,
      limit: 32,
      totalRows: 5,
      filtered: false,
      maxRow: 5,
      maxCol: 4,
      startCol: 1,
      colCount: 4,
      rows: [
        { number: 1, cells: [makeCellData(1, '12345.67', { ref: 'A1', type: 'n', style: 0 })] },
        { number: 2, cells: [makeCellData(1, 'Long text cell', { ref: 'A2', type: 'inlineStr', style: 0 })] },
      ],
    };

    let frozenRef: FrozenPanes | null = null;
    const deps = makeDefaultViewportPipelineDeps({
      api: async <T = unknown>(url: string) => {
        if (url.startsWith('/api/sheet?')) return viewportResp as T;
        throw new Error(`unexpected ${url}`);
      },
      getFrozenPanes: () => {
        if (!frozenRef) throw new Error('frozen not set');
        return frozenRef;
      },
    });
    deps.S.opened = true;
    deps.S.sheet = 'Sheet1';
    deps.S.sheetEpoch = 1;
    deps.S.indexReady = true;
    deps.S.maxRow = 5;
    deps.S.maxCol = 4;
    deps.S.styles = [{ bold: true, background: '#F4F8FF' }];
    frozenRef = makeTestFrozenPanes(deps.S);

    const pipeline = new ViewportPipeline(deps);

    const runtimeCanvases: MockHTMLCanvasElement[] = [];
    const origCreate = dom.document.createMockElement.bind(dom.document);
    dom.document.createMockElement = (tag: string) => {
      const el = origCreate(tag);
      if (el instanceof MockHTMLCanvasElement) {
        runtimeCanvases.push(el);
        Reflect.set(el, 'getContext', () => ({
          font: '',
          measureText: (s: string) => ({ width: s.length * 8 }),
        }));
      }
      return el;
    };

    await pipeline.loadViewport(true, 1, true);
    assert.ok(runtimeCanvases.length > 0, 'rendering cells creates presenter measurement canvas');
    frozenRef.cachePart('corner|1', viewportResp);
    deps.S.sheetViews.set('Sheet2', {
      bytes: 1024,
      index: { ready: true, jobId: 'idx-1', sheet: 'Sheet2', maxRow: 1, maxCol: 1, dimension: 'A1' },
      layout: { rows: {}, cols: {}, font: '' },
      freeze: { rows: 0, cols: 0 },
      entry: {
        data: viewportResp,
        request: pipeline.getViewportRequest(),
        bounds: {
          context: '',
          filtered: false,
          filterId: '',
          viewId: '',
          excludeThroughRow: 0,
          displayStart: 1,
          displayEnd: 2,
          startCol: 1,
          endCol: 4,
          columns: null,
        },
        bytes: 1024,
      },
      frozen: new Map(),
      selected: null,
      filterId: '',
      maxRow: 1,
      maxCol: 1,
      rows: new Map(),
      presentation: '100|true|false|1',
      hasConditionalData: false,
      conditionalStatsReady: false,
    });
    deps.S.sheetViewsBytes = 1024;

    assert.ok(deps.tiles.size > 0);
    assert.ok(deps.S.renderedRows.size > 0);
    assert.equal(frozenRef.cache.size, 1);

    // 1. releaseInactiveCaches releases all backing caches while keeping live grid DOM
    pipeline.releaseInactiveCaches();
    assert.equal(deps.tiles.size, 0);
    assert.equal(deps.S.sheetViews.size, 0);
    assert.equal(deps.S.sheetViewsBytes, 0);
    assert.equal(frozenRef.cache.size, 0);
    assert.equal(frozenRef.cacheBytes, 0);
    assert.ok(runtimeCanvases.every((c) => c.width === 0 && c.height === 0));
    assert.ok(deps.S.renderedRows.size > 0, 'hidden tab release keeps visible DOM rows');

    // 2. releaseOverlayBackground + restoreFromOverlay preserves scroll/index and schedules cleanly
    rawGrid.scrollTop = 120;
    pipeline.releaseOverlayBackground();
    assert.equal(rawGrid.scrollTop, 120);
    assert.equal(deps.S.indexReady, true);
    pipeline.restoreFromOverlay();
    assert.equal(rawGrid.scrollTop, 120);

    // 3. releaseForWelcome clears rendered DOM, tile caches, frozen DOM/caches, and presenter caches
    frozenRef.cachePart('top|1', viewportResp);
    frozenRef.cells.set('A1', document.createElement('div'));
    document.getElementById('rangeFrames')?.append(document.createElement('i'));
    pipeline.releaseForWelcome();
    assert.equal(deps.tiles.size, 0);
    assert.equal(deps.S.renderedRows.size, 0);
    assert.equal(document.getElementById('rowsLayer')?.childElementCount, 0);
    assert.equal(document.getElementById('columnHeaders')?.childElementCount, 0);
    assert.equal(deps.S.cellMap.size, 0);
    assert.equal(deps.S.rowNumberByVisual.size, 0);
    assert.equal(deps.S.window, null);
    assert.equal(deps.S.viewportData, null);
    assert.equal(frozenRef.cache.size, 0);
    assert.equal(frozenRef.cells.size, 0);
    assert.equal(document.getElementById('rangeFrames')?.childElementCount, 0);
    assert.equal(document.getElementById('crosshairTails')?.hidden, true);
  } finally {
    dom.restore();
  }
});

test('AnalysisDashboardController aborts offscreen in-flight card queries, zeroes canvases to 0x0, and restores hidden canvases with 0 queries', async () => {
  const dom = installDom({ fromIndexHtml: true });
  resetChartListeners();
  const prevIO: unknown = Reflect.get(globalThis, 'IntersectionObserver');
  try {
    const root = document.getElementById('analysisRoot');
    assert.ok(root);
    root.hidden = false;

    const observed = new Map<Element, { readonly cb: IntersectionObserverCallback; readonly obs: IntersectionObserver }>();
    class MockIO implements IntersectionObserver {
      readonly root = null;
      readonly rootMargin = '0px';
      readonly scrollMargin = '0px';
      readonly thresholds: readonly number[] = [];
      readonly cb: IntersectionObserverCallback;
      constructor(cb: IntersectionObserverCallback) {
        this.cb = cb;
      }
      observe(el: Element): void {
        observed.set(el, { cb: this.cb, obs: this });
      }
      unobserve(el: Element): void {
        observed.delete(el);
      }
      disconnect(): void {
        observed.clear();
      }
      takeRecords(): IntersectionObserverEntry[] {
        return [];
      }
    }
    Reflect.set(globalThis, 'IntersectionObserver', MockIO);

    const emitVisible = (el: Element, isIntersecting: boolean): void => {
      const rec = observed.get(el);
      if (!rec) return;
      const entry: IntersectionObserverEntry = {
        boundingClientRect: makeRect(),
        intersectionRatio: isIntersecting ? 1 : 0,
        intersectionRect: makeRect(),
        isIntersecting,
        rootBounds: makeRect(),
        target: el,
        time: 0,
      };
      rec.cb([entry], rec.obs);
    };

    const origCreate = dom.document.createMockElement.bind(dom.document);
    dom.document.createMockElement = (tag: string) => {
      const el = origCreate(tag);
      if (el instanceof MockHTMLCanvasElement) {
        attachChartCanvasMocks(el);
      }
      return el;
    };

    const reports: readonly AnalysisReport[] = [
      { id: 'R1', name: 'Card 1', updated: '2026-12-03T00:00:00Z', query: makeQuery({ top: 10 }) },
      { id: 'R2', name: 'Card 2', updated: '2026-12-03T00:00:00Z', query: makeQuery({ top: 20 }) },
    ];
    const fields: readonly AnalysisField[] = [
      { id: 'C1', name: 'Region', column: 1, numeric: false },
      { id: 'C2', name: 'Amount', column: 2, numeric: true },
    ];
    const state: AnalysisDashboardState = {
      opened: true,
      tab: 'dashboard',
      fingerprint: 'fp-dash',
      book: 'book.xlsx',
      openSerial: 1,
      source: 'wb:Sheet1',
      activeReportID: '',
      workspace: {
        sheets: [],
        reports,
        dashboardOrder: null,
        dashboardConfig: { linkage: false, slicers: [], widgets: [] },
        sourceSheets: [{ name: 'Sheet1' }],
        workbook: 'book.xlsx',
        fingerprint: 'fp-dash',
      },
      dashboardObserver: null,
      reportCache: new AnalysisResultCache(),
      fields,
      query: makeQuery(),
      activeResultQuery: null,
      templateCategory: 'all',
      templateText: '',
    };

    interface PendingQuery {
      readonly query: WorkspaceAnalysisQuery;
      readonly signal: AbortSignal | undefined;
      readonly resolve: (val: ExecutedAnalysisQuery) => void;
      readonly reject: (err: Error) => void;
    }
    const calls: PendingQuery[] = [];
    const controller = new AnalysisDashboardController({
      root,
      state,
      templates: ANALYSIS_TEMPLATES,
      post: async () => ({}),
      toast: () => undefined,
      askText: async () => null,
      refreshWorkspace: async () => true,
      openReport: async () => undefined,
      executeQuery: (q, opts) =>
        new Promise<ExecutedAnalysisQuery>((resolve, reject) => {
          calls.push({ query: q, signal: opts?.signal, resolve, reject });
          opts?.signal?.addEventListener(
            'abort',
            () => {
              const err = new Error('aborted');
              err.name = 'AbortError';
              reject(err);
            },
            { once: true },
          );
        }),
      effectiveMetrics: (q) => q?.metrics ?? [{ field: 'C2', aggregate: 'sum', name: 'Amount' }],
      activateResult: () => false,
      renderResult: () => undefined,
      drill: async () => undefined,
      openResultImage: () => undefined,
      allFields: () => fields,
      setTab: () => undefined,
      queryBase: (s) => makeQuery({ source: s }),
      renderFields: () => undefined,
      renderBuilder: () => undefined,
      run: async () => undefined,
    });

    controller.renderDashboard();
    const card1 = document.querySelector<HTMLElement>('.analysis-dashboard-card[data-report-id="R1"]');
    assert.ok(card1);

    // 1. Scroll Card 1 into view -> starts query, then scroll out immediately -> aborts query cleanly
    emitVisible(card1, true);
    assert.equal(calls.length, 1);
    const firstCall = calls[0];
    assert.ok(firstCall?.signal);
    assert.equal(firstCall.signal.aborted, false);

    emitVisible(card1, false);
    assert.equal(firstCall.signal.aborted, true, 'scrolling out while loading must abort in-flight fetch immediately');
    await new Promise((r) => setTimeout(r, 10));
    assert.equal(card1.querySelector('.analysis-card-error'), null, 'aborted load must not paint an error state');

    // 2. Scroll Card 1 back into view -> starts fresh load immediately (loading was reset!) and paints canvas
    emitVisible(card1, true);
    assert.equal(calls.length, 2, 're-entering after abort must start a fresh load immediately');
    const secondCall = calls[1];
    assert.ok(secondCall);
    secondCall.resolve({
      result: makeResult(),
      job: 'job-2',
      sourceFields: fields,
      query: secondCall.query,
      current: () => true,
    });
    await new Promise((r) => setTimeout(r, 10));

    const canvas1 = card1.querySelector('canvas');
    assert.ok(canvas1);
    const [w1, h1] = canvasDims(canvas1);
    assert.ok(w1 > 0 && h1 > 0);

    // 3. Scroll Card 1 offscreen -> tears down canvas setting BOTH width=0 AND height=0
    emitVisible(card1, false);
    assert.deepEqual(canvasDims(canvas1), [0, 0]);
    assert.equal(card1.querySelector('canvas'), null);

    // 4. Scroll Card 1 back into view -> served from reportCache with ZERO extra executeQuery calls
    emitVisible(card1, true);
    await new Promise((r) => setTimeout(r, 10));
    assert.equal(calls.length, 2, 'cached card must not trigger another backend query');
    const canvas2 = card1.querySelector('canvas');
    assert.ok(canvas2);
    const [w2, h2] = canvasDims(canvas2);
    assert.ok(w2 > 0 && h2 > 0);

    // 5. Hidden-tab release zeroes canvas (0x0) without dropping cached result; restore repaints with 0 queries
    controller.releaseHiddenCanvases();
    assert.deepEqual(canvasDims(canvas2), [0, 0]);

    controller.restoreVisibleCanvases();
    const [w2Restored, h2Restored] = canvasDims(canvas2);
    assert.ok(w2Restored > 0 && h2Restored > 0);
    assert.equal(calls.length, 2, 'restoring hidden dashboard canvases must execute zero backend queries');

    controller.resetRuntimeState();
    assert.deepEqual(canvasDims(canvas2), [0, 0]);
    assert.equal(document.getElementById('analysisDashboardCards')?.childElementCount, 0);
  } finally {
    Reflect.set(globalThis, 'IntersectionObserver', prevIO);
    resetChartListeners();
    dom.restore();
  }
});

test('charts lifecycle suspends/resumes ResizeObserver and releases/repaints canvases on hidden visibilitychange', (t) => {
  const dom = installDom();
  resetChartListeners();
  t.mock.timers.enable({ apis: ['setTimeout'] });
  try {
    let disconnected = 0;
    let observedCount = 0;
    class MockRO {
      observe(): void {
        observedCount++;
      }
      unobserve(): void {}
      disconnect(): void {
        disconnected++;
      }
    }
    Object.defineProperty(globalThis, 'ResizeObserver', { value: MockRO, configurable: true, writable: true });
    Object.defineProperty(window, 'ResizeObserver', { value: MockRO, configurable: true, writable: true });

    const frames: FrameRequestCallback[] = [];
    Object.defineProperty(globalThis, 'requestAnimationFrame', {
      value: (fn: FrameRequestCallback): number => {
        frames.push(fn);
        return frames.length;
      },
      configurable: true,
      writable: true,
    });
    Object.defineProperty(window, 'requestAnimationFrame', {
      value: globalThis.requestAnimationFrame,
      configurable: true,
      writable: true,
    });

    const root = document.createElement('div');
    root.id = 'analysisRoot';
    const panel = document.createElement('div');
    panel.className = 'analysis-panel';
    const canvas = document.createElement('canvas');
    attachChartCanvasMocks(canvas);
    panel.append(canvas);
    root.append(panel);
    document.body.append(root);

    const data: ChartResultLike = {
      columnKeys: ['Amount'],
      rows: [{ keys: ['A'], values: [makeCell(10)] }],
    };
    drawChart(canvas, data, 'bar', () => undefined);
    const [wInit, hInit] = canvasDims(canvas);
    assert.ok(wInit > 0 && hInit > 0);
    assert.equal(observedCount, 1);

    // Suspend disconnects observer and blocks resizeCharts rAF scheduling
    suspendObservers();
    assert.equal(disconnected, 1);
    resizeCharts();
    assert.equal(frames.length, 0);

    // Resume re-observes panels
    resumeObservers();
    assert.equal(observedCount, 2);

    // Hidden visibilitychange releases canvas after 10s idle; returning visible repaints synchronously
    Object.defineProperty(document, 'hidden', { value: true, configurable: true });
    document.dispatchEvent(new Event('visibilitychange'));
    t.mock.timers.tick(9999);
    const [wBeforeIdle, hBeforeIdle] = canvasDims(canvas);
    assert.ok(wBeforeIdle > 0 && hBeforeIdle > 0, 'must wait for idle delay before releasing');
    t.mock.timers.tick(1);
    assert.deepEqual(canvasDims(canvas), [0, 0]);
    assert.equal(canvas.onclick, null);

    Object.defineProperty(document, 'hidden', { value: false, configurable: true });
    document.dispatchEvent(new Event('visibilitychange'));
    const [wRestored, hRestored] = canvasDims(canvas);
    assert.ok(wRestored > 0 && hRestored > 0, 'returning visible repaints canvas from snapshot');
    assert.notEqual(canvas.onclick, null);
  } finally {
    resetChartListeners();
    dom.restore();
  }
});

test('AnalysisWorkspace releases canvas/DOM on tab switch, hidden tab, and close, and cleanly re-hydrates on reopen', async () => {
  const dom = installDom({ fromIndexHtml: true });
  resetChartListeners();
  try {
    // Make rAF execute synchronously on microtask so pivotView.renderChart() completes deterministically.
    Object.defineProperty(globalThis, 'requestAnimationFrame', {
      value: (fn: FrameRequestCallback): number => {
        queueMicrotask(() => fn(0));
        return 1;
      },
      configurable: true,
      writable: true,
    });
    Object.defineProperty(window, 'requestAnimationFrame', {
      value: globalThis.requestAnimationFrame,
      configurable: true,
      writable: true,
    });

    const chartCanvas = document.getElementById('analysisChart');
    assert.ok(chartCanvas instanceof HTMLCanvasElement);
    attachChartCanvasMocks(chartCanvas);

    let queryStartCalls = 0;
    const fields: readonly AnalysisField[] = [
      { id: 'C1', name: 'Region', column: 1, numeric: false },
      { id: 'C2', name: 'Amount', column: 2, numeric: true },
    ];
    const result = makeResult();
    const statusResp: WorkbookStatusResponse = {
      opened: true,
      workbookKey: 'wb-key-1',
      book: 'book-1',
      fileName: 'sales.xlsx',
      activeTab: 0,
      source: { format: 'xlsx' },
      sheets: [{ name: 'Sheet1' }],
    };
    const workspaceResp: AnalysisWorkspaceResponse = {
      workbook: 'sales.xlsx',
      fingerprint: 'wb-key-1',
      sourceSheets: [{ name: 'Sheet1' }],
      sheets: [
        {
          id: 'S1',
          name: 'Scratch 1',
          columns: ['ColA', 'ColB'],
          rows: 2,
          updated: '2026-12-03T00:00:00Z',
          revision: 1,
        },
      ],
      reports: [],
      dashboardOrder: null,
      dashboardConfig: null,
    };

    const api = async <T = unknown>(url: string, _opts?: ApiRequestOptions): Promise<T> => {
      if (url === '/api/status') return statusResp as T;
      if (url === '/api/analysis/workspace') return workspaceResp as T;
      if (url === '/api/analysis/settings') {
        const settings: unknown = { precision: 2, groupThousands: true, scientific: false };
        return settings as T;
      }
      if (url.startsWith('/api/analysis/fields?')) {
        const fieldsResp: unknown = {
          fields,
          preview: [{ row: 2, cells: ['East', '420'] }],
          totalRows: 5,
        };
        return fieldsResp as T;
      }
      if (url === '/api/analysis/query/start') {
        queryStartCalls++;
        const startResp: unknown = { jobId: `job-${queryStartCalls}` };
        return startResp as T;
      }
      if (url.startsWith('/api/analysis/query/status?')) {
        const queryStatus: unknown = {
          id: `job-${queryStartCalls}`,
          status: 'done',
          progress: 5,
          total: 5,
          result,
          sourceFields: fields,
        };
        return queryStatus as T;
      }
      if (url.startsWith('/api/analysis/sheet?')) {
        const sheetResp: unknown = {
          id: 'S1',
          name: 'Scratch 1',
          columns: ['ColA', 'ColB'],
          rows: [
            ['a1', '10'],
            ['a2', '20'],
          ],
          offset: 0,
          total: 2,
          revision: 1,
        };
        return sheetResp as T;
      }
      const empty: unknown = {};
      return empty as T;
    };

    const root = document.getElementById('analysisRoot');
    assert.ok(root);
    // Attach tab buttons and panels inside #analysisRoot (parseIndexHtmlSpecs only mounts id'd nodes flat)
    for (const tabName of ['pivot', 'dashboard', 'sheets', 'templates'] as const) {
      const btn = document.createElement('button');
      btn.type = 'button';
      btn.dataset.analysisTab = tabName;
      root.append(btn);
      const panel = document.createElement('section');
      panel.dataset.analysisPanel = tabName;
      if (tabName === 'pivot') panel.append(chartCanvas);
      root.append(panel);
    }
    const workspace = new AnalysisWorkspace(root, {
      api,
      formats: createFileFormats(makeTestFileFormatsConfig()),
      getSourceContext: () => ({
        workbookKey: 'wb-key-1',
        book: 'book-1',
        source: 'wb:Sheet1',
        filterId: '',
        viewId: '',
        excludeThroughRow: 0,
      }),
    });

    await workspace.open();
    assert.equal(workspace.state.opened, true);
    assert.ok((document.getElementById('analysisFields')?.childElementCount ?? 0) > 0);
    assert.equal(workspace.state.preview.length, 1);

    // Run a pivot query to populate metrics, pivot table, and #analysisChart
    assert.ok(workspace.state.query);
    workspace.state.query.rows = ['C1'];
    workspace.state.query.metrics = [{ field: 'C2', aggregate: 'sum', name: 'Amount' }];
    document.getElementById('analysisRun')?.click();
    await new Promise((r) => setTimeout(r, 320));

    assert.equal(queryStartCalls, 1);
    const [wRun, hRun] = canvasDims(chartCanvas);
    assert.ok(wRun > 0 && hRun > 0);
    assert.ok((document.getElementById('analysisPivotTable')?.childElementCount ?? 0) > 0);
    assert.ok((document.getElementById('analysisMetrics')?.childElementCount ?? 0) > 0);

    // Switch pivot -> sheets: #analysisChart becomes 0x0, #analysisEditableGrid populates
    document.querySelector<HTMLElement>('[data-analysis-tab="sheets"]')?.click();
    await new Promise((r) => setTimeout(r, 20));
    assert.deepEqual(canvasDims(chartCanvas), [0, 0]);
    assert.ok((document.getElementById('analysisEditableGrid')?.childElementCount ?? 0) > 0);
    assert.ok(workspace.state.gridData !== null);

    // Switch sheets -> pivot: #analysisEditableGrid emptied, #analysisChart repaints with ZERO queries
    document.querySelector<HTMLElement>('[data-analysis-tab="pivot"]')?.click();
    assert.equal(document.getElementById('analysisEditableGrid')?.childElementCount, 0);
    await new Promise((r) => setTimeout(r, 70));
    const [wPivotReturn, hPivotReturn] = canvasDims(chartCanvas);
    assert.ok(wPivotReturn > 0 && hPivotReturn > 0);
    assert.equal(queryStartCalls, 1, 'returning to pivot tab must repaint with zero backend queries');

    // Hidden-tab resource release + 0-query visible restore
    workspace.releaseHiddenResources();
    assert.deepEqual(canvasDims(chartCanvas), [0, 0]);

    workspace.restoreVisibleResources();
    const [wVisRestore, hVisRestore] = canvasDims(chartCanvas);
    assert.ok(wVisRestore > 0 && hVisRestore > 0);
    assert.equal(queryStartCalls, 1, 'restoring hidden workspace must execute zero backend queries');

    // Populate templates + drill DOM, then close workspace -> all heavy DOM & canvases released
    document.querySelector<HTMLElement>('[data-analysis-tab="templates"]')?.click();
    assert.ok((document.getElementById('analysisTemplateGrid')?.childElementCount ?? 0) > 0);
    document.getElementById('analysisDrillTable')?.append(document.createElement('table'));
    document.querySelector<HTMLElement>('[data-analysis-tab="pivot"]')?.click();
    await new Promise((r) => setTimeout(r, 70));

    workspace.close();
    assert.equal(workspace.state.opened, false);
    assert.deepEqual(canvasDims(chartCanvas), [0, 0]);
    for (const id of [
      'analysisPivotTable',
      'analysisDrillTable',
      'analysisEditableGrid',
      'analysisTemplateGrid',
      'analysisFields',
      'analysisMetrics',
      'analysisDashboardCards',
    ]) {
      assert.equal(
        document.getElementById(id)?.childElementCount,
        0,
        `#${id} must be emptied on workspace close`,
      );
    }
    assert.equal(workspace.state.gridData, null);
    assert.equal(workspace.state.preview.length, 0);

    // Reopen workspace -> cleanly re-hydrates fields, metrics, pivot table, and chart with 0 extra queries
    await workspace.open();
    await new Promise((r) => setTimeout(r, 70));
    assert.equal(workspace.state.opened, true);
    assert.ok((document.getElementById('analysisFields')?.childElementCount ?? 0) > 0);
    assert.ok((document.getElementById('analysisMetrics')?.childElementCount ?? 0) > 0);
    assert.ok((document.getElementById('analysisPivotTable')?.childElementCount ?? 0) > 0);
    const [wReopen, hReopen] = canvasDims(chartCanvas);
    assert.ok(wReopen > 0 && hReopen > 0);
    assert.equal(queryStartCalls, 1, 'reopening with existing result must not re-run pivot query');

    workspace.close();
  } finally {
    resetChartListeners();
    dom.restore();
  }
});

test('setExternalVisibilityControl suppresses duplicate charts.ts visibility timer and AnalysisWorkspace avoids double sheet fetch & preserves SQL optgroup on refresh', async (t) => {
  const dom = installDom({ fromIndexHtml: true });
  resetChartListeners();
  t.mock.timers.enable({ apis: ['setTimeout'] });
  try {
    // 1. External visibility control prevents charts.ts from scheduling a duplicate hidden release timer
    const root = document.getElementById('analysisRoot');
    assert.ok(root);
    root.hidden = false;
    const canvas = document.getElementById('analysisChart');
    assert.ok(canvas instanceof HTMLCanvasElement);
    attachChartCanvasMocks(canvas);

    setExternalVisibilityControl(true);
    drawChart(
      canvas,
      { columnKeys: ['Amount'], rows: [{ keys: ['A'], values: [makeCell(10)] }] },
      'bar',
      () => undefined,
    );
    assert.ok(canvas.width > 0 && canvas.height > 0);
    Object.defineProperty(document, 'hidden', { value: true, configurable: true });
    document.dispatchEvent(new Event('visibilitychange'));
    t.mock.timers.tick(15_000);
    assert.ok(canvas.width > 0 && canvas.height > 0, 'external visibility mode must not auto-release via duplicate charts listener');
    Object.defineProperty(document, 'hidden', { value: false, configurable: true });

    // 2. AnalysisWorkspace.open() on sheets tab fetches sheet once, and refreshWorkspace() keeps SQL optgroup split
    let sheetFetches = 0;
    const statusResp: WorkbookStatusResponse = {
      opened: true,
      workbookKey: 'wb-key-2',
      book: 'book-2',
      fileName: 'sales.xlsx',
      activeTab: 0,
      source: { format: 'xlsx' },
      sheets: [{ name: 'Sheet1' }],
    };
    const workspaceResp: AnalysisWorkspaceResponse = {
      workbook: 'sales.xlsx',
      fingerprint: 'wb-key-2',
      sourceSheets: [{ name: 'Sheet1' }],
      sheets: [
        {
          id: 'S1',
          name: 'Scratch 1',
          columns: ['ColA'],
          rows: 1,
          updated: '2026-12-03T00:00:00Z',
          revision: 1,
        },
        {
          id: 'Q1',
          name: 'SQL Result 1',
          columns: ['ColA'],
          rows: 1,
          updated: '2026-12-03T00:00:00Z',
          revision: 1,
          sqlResult: true,
        },
      ],
      reports: [],
      dashboardOrder: null,
      dashboardConfig: null,
    };

    const api = async <T = unknown>(url: string): Promise<T> => {
      if (url === '/api/status') return statusResp as T;
      if (url === '/api/analysis/workspace') return workspaceResp as T;
      if (url === '/api/analysis/settings') {
        const settings: unknown = { precision: 2, groupThousands: true, scientific: false };
        return settings as T;
      }
      if (url.startsWith('/api/analysis/fields?')) {
        const fieldsResp: unknown = {
          fields: [{ id: 'C1', name: 'Region', column: 1, numeric: false }],
          preview: [],
          totalRows: 1,
        };
        return fieldsResp as T;
      }
      if (url.startsWith('/api/analysis/sheet?')) {
        sheetFetches++;
        const sheetResp: unknown = {
          id: 'S1',
          name: 'Scratch 1',
          columns: ['ColA'],
          rows: [['a1']],
          offset: 0,
          total: 1,
          revision: 1,
        };
        return sheetResp as T;
      }
      const empty: unknown = {};
      return empty as T;
    };

    const workspace = new AnalysisWorkspace(root, {
      api,
      formats: createFileFormats(makeTestFileFormatsConfig()),
      getSourceContext: () => ({
        workbookKey: 'wb-key-2',
        book: 'book-2',
        source: 'wb:Sheet1',
        filterId: '',
        viewId: '',
        excludeThroughRow: 0,
      }),
    });

    workspace.state.tab = 'sheets';
    await workspace.open();
    assert.equal(sheetFetches, 1, 'opening on sheets tab must not fetch sheet twice');

    const countOptGroups = (): number =>
      document.getElementById('analysisSourceSelect')?.querySelectorAll('optgroup').length ?? 0;
    assert.equal(countOptGroups(), 3, 'open() must create original, editable, and SQL result optgroups');

    await workspace.refreshWorkspace();
    assert.equal(countOptGroups(), 3, 'refreshWorkspace() must preserve separate SQL result optgroup');
    workspace.close();
  } finally {
    resetChartListeners();
    dom.restore();
  }
});
