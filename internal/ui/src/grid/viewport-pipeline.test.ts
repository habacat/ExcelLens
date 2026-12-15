import { test } from 'node:test';
import assert from 'node:assert/strict';
import type { PreviewResponse, SheetViewportResponse, StylesResponse } from '../contracts/workbook.ts';
import { installDom } from '../test-helpers/dom-mock.ts';
import { makeCellData, makeDefaultViewportPipelineDeps } from '../test-helpers/grid-fixture.ts';
import { FrozenPanes } from './freeze.ts';
import { sameRenderedCell, ViewportPipeline } from './viewport-pipeline.ts';

test('a reused cell repaints changed short-date formatting and hyperlink text', () => {
  const cell = makeCellData(1, '45000', { display: '2023-03-15', shortDate: 'm/d', displayNumFmt: 14 });
  assert.equal(sameRenderedCell(cell, { ...cell, shortDate: 'd/m' }), false);
  assert.equal(sameRenderedCell(cell, { ...cell, displayNumFmt: 0 }), false);
  const link = { kind: 'internal' as const, ref: 'A1', tooltip: 'First' };
  assert.equal(sameRenderedCell({ ...cell, hyperlink: link }, { ...cell, hyperlink: { ...link, tooltip: 'Updated' } }), false);
});

test('ViewportPipeline.loadStylePalette tolerates Go null style slices, surfaces richTextNotice, and recovers from errors', async () => {
  const dom = installDom({ fromIndexHtml: true });
  try {
    const toasts: { readonly msg: string; readonly tone?: string }[] = [];
    let reply: StylesResponse | Error = { styles: null, richTextNotice: '' };
    const deps = makeDefaultViewportPipelineDeps({
      api: async <T = unknown>() => {
        if (reply instanceof Error) throw reply;
        return reply as T;
      },
      toast: (msg, tone) => toasts.push({ msg, tone }),
    });
    deps.S.styles = [{ bold: true }];
    const pipeline = new ViewportPipeline(deps);

    await pipeline.appearance.loadStylePalette();
    assert.equal(deps.S.styles.length, 0);
    assert.equal(toasts.length, 0, 'null styles slice from CSV/TXT must not trigger an error toast');

    reply = { styles: [{ background: '#FFEEAA' }], richTextNotice: '部分富文本字体已回退' };
    await pipeline.appearance.loadStylePalette();
    assert.equal(deps.S.styles.length, 1);
    assert.equal(deps.S.styles[0]?.background, '#FFEEAA');
    assert.deepEqual(toasts.at(-1), { msg: '部分富文本字体已回退', tone: 'warning' });

    reply = new Error('样式表读取中断');
    await pipeline.appearance.loadStylePalette();
    assert.equal(deps.S.styles.length, 0);
    assert.equal(toasts.at(-1)?.tone, 'error');
    assert.match(toasts.at(-1)?.msg ?? '', /原始格式暂不可用：样式表读取中断/);
  } finally {
    dom.restore();
  }
});

test('loadViewport fetches tile data in parallel with stylesReady and waits before DOM commit', async () => {
  const dom = installDom({ fromIndexHtml: true });
  try {
    let sheetFetched = false;
    let releaseStyles: (() => void) | undefined;
    const deps = makeDefaultViewportPipelineDeps({
      api: async <T = unknown>(url: string) => {
        if (url.startsWith('/api/sheet?')) {
          sheetFetched = true;
          const res: SheetViewportResponse = {
            sheet: 'Sheet1',
            offset: 0,
            limit: 32,
            totalRows: 1,
            filtered: false,
            maxRow: 1,
            maxCol: 1,
            startCol: 1,
            colCount: 16,
            rows: [{ number: 1, cells: [makeCellData(1, 'hello', { ref: 'A1', style: 0 })] }],
          };
          return res as T;
        }
        throw new Error(`unexpected ${url}`);
      },
    });
    deps.S.opened = true;
    deps.S.sheet = 'Sheet1';
    deps.S.sheetEpoch = 1;
    deps.S.indexReady = true;
    deps.S.maxRow = 1;
    deps.S.maxCol = 1;
    deps.S.stylesReady = new Promise<void>((resolve) => {
      releaseStyles = () => {
        deps.S.styles = [{ bold: true, background: '#FFEEAA' }];
        deps.S.stylesReady = null;
        resolve();
      };
    });

    const pipeline = new ViewportPipeline(deps);
    const loading = pipeline.loadViewport(true, 1, true);
    await new Promise<void>((resolve) => setImmediate(resolve));
    assert.equal(sheetFetched, true, '/api/sheet must not wait for /api/styles');
    assert.equal(deps.S.window, null, 'DOM viewport must wait for stylesReady before committing styled cells');

    releaseStyles?.();
    await loading;
    assert.ok(deps.S.window);
    const cell = document.querySelector<HTMLElement>('.grid-cell[data-ref="A1"]');
    assert.ok(cell);
    assert.equal(cell.style.fontWeight, '700');
  } finally {
    dom.restore();
  }
});

test('stale loadStylePalette response after switching workbooks is ignored', async () => {
  const dom = installDom({ fromIndexHtml: true });
  try {
    let resolveOld: ((value: StylesResponse) => void) | undefined;
    const deps = makeDefaultViewportPipelineDeps({
      api: async <T = unknown>() =>
        (await new Promise<StylesResponse>((resolve) => {
          resolveOld = resolve;
        })) as T,
    });
    deps.S.workbookKey = 'old-book';
    deps.S.book = 'old';
    const pipeline = new ViewportPipeline(deps);
    const pending = pipeline.appearance.loadStylePalette();
    deps.S.workbookKey = 'new-book';
    deps.S.book = 'new';
    deps.S.styles = [{ italic: true }];
    resolveOld?.({ styles: [{ bold: true }], richTextNotice: '' });
    await pending;
    assert.deepEqual(deps.S.styles, [{ italic: true }]);
  } finally {
    dom.restore();
  }
});

test('loadStylePalette resolving after frozen pane render automatically repaints frozen panes with styles', async () => {
  const dom = installDom({ fromIndexHtml: true });
  try {
    const grid = document.getElementById('grid');
    const rawGrid = dom.document.getElementById('grid');
    assert.ok(grid && rawGrid);
    rawGrid.clientWidth = 1000;
    rawGrid.clientHeight = 700;

    let resolveStyles: ((value: StylesResponse) => void) | undefined;
    const sheetResponse: SheetViewportResponse = {
      sheet: 'Sheet1',
      offset: 0,
      limit: 2,
      totalRows: 10,
      filtered: false,
      maxRow: 10,
      maxCol: 5,
      startCol: 1,
      colCount: 5,
      rows: [
        { number: 1, cells: [makeCellData(1, 'Header', { ref: 'A1', style: 0 })] },
        { number: 2, cells: [makeCellData(1, 'Row2', { ref: 'A2', style: 0 })] },
      ],
    };

    const api = async <T = unknown>(url: string): Promise<T> => {
      if (url === '/api/styles') {
        return (await new Promise<StylesResponse>((resolve) => {
          resolveStyles = resolve;
        })) as T;
      }
      if (url.startsWith('/api/sheet?')) {
        return sheetResponse as T;
      }
      throw new Error(`unexpected ${url}`);
    };

    let frozenPanesRef: FrozenPanes | null = null;
    const deps = makeDefaultViewportPipelineDeps({
      api,
      getFrozenPanes: () => {
        if (!frozenPanesRef) throw new Error('frozenPanes not ready');
        return frozenPanesRef;
      },
    });
    deps.S.opened = true;
    deps.S.workbookKey = 'book-key';
    deps.S.book = 'book-1';
    deps.S.sheet = 'Sheet1';
    deps.S.sheetEpoch = 1;
    deps.S.indexReady = true;
    deps.S.maxRow = 10;
    deps.S.maxCol = 5;
    deps.S.freeze = { rows: 1, cols: 1 };
    deps.S.styles = [];

    const pipeline = new ViewportPipeline(deps);
    frozenPanesRef = new FrozenPanes({
      state: deps.S,
      grid,
      rowHead: pipeline.rowHeadWidth,
      api,
      getRequest: () => pipeline.getViewportRequest(),
      rowHeight: (r) => pipeline.rowHeight(r),
      colWidth: (c) => pipeline.colWidth(c),
      rowTop: (r) => pipeline.rowTop(r),
      colLeft: (c) => pipeline.colLeft(c),
      headerHeight: () => pipeline.headerHeight(),
      colName: deps.colName,
      bindResizeGrip: () => undefined,
      sourceRowTop: (r) => pipeline.sourceRowTop(r),
      sourceRowHeight: (r) => pipeline.sourceRowHeight(r),
      getVirtualScrollTop: () => pipeline.getVirtualScrollTop(),
      paintRowHeaderBorder: () => undefined,
      updateSharedBorders: () => undefined,
      isPrecedent: () => false,
      isSearchMatch: () => false,
      applyCellStyle: (node, cell) => pipeline.appearance.applyCellStyle(node, cell),
      onRender: () => undefined,
      paintCell: (el, cell, row) => pipeline.frozenPresenter.paint(el, cell, row),
      onError: (err) => {
        throw err;
      },
    });

    // Start non-blocking /api/styles, then render frozen panes while styles are still in-flight.
    const stylesPending = pipeline.appearance.loadStylePalette();
    await frozenPanesRef.refresh(true);
    const beforeCell = frozenPanesRef.cells.get('A1');
    assert.ok(beforeCell, 'frozen corner cell A1 must be rendered');
    assert.equal(beforeCell.style.fontWeight, '', 'frozen cell starts unstyled before /api/styles resolves');

    // Resolve /api/styles AFTER indexReady and frozen pane render.
    resolveStyles?.({
      styles: [{ bold: true, background: '#FFEEAA' }],
      richTextNotice: '',
    });
    await stylesPending;
    // Allow scheduled frozenPanes.schedule(true) setTimeout(0) + async refresh to complete.
    await new Promise<void>((resolve) => setTimeout(resolve, 20));

    const afterCell = frozenPanesRef.cells.get('A1');
    assert.ok(afterCell, 'frozen corner cell A1 must remain present after repaint');
    assert.equal(afterCell.style.fontWeight, '700', 'frozen pane must repaint with loaded bold style');
    assert.equal(afterCell.style.getPropertyValue('--xl-fill'), '#FFEEAA');
    frozenPanesRef.reset();
  } finally {
    dom.restore();
  }
});

test('loadStylePalette resolving during initial preview repaints preview cells with loaded styles', async () => {
  const dom = installDom({ fromIndexHtml: true });
  try {
    const rawGrid = dom.document.getElementById('grid');
    assert.ok(rawGrid);
    rawGrid.clientWidth = 800;
    rawGrid.clientHeight = 400;

    let resolveStyles: ((value: StylesResponse) => void) | undefined;
    const deps = makeDefaultViewportPipelineDeps({
      api: async <T = unknown>(url: string) => {
        if (url === '/api/styles') {
          return (await new Promise<StylesResponse>((resolve) => {
            resolveStyles = resolve;
          })) as T;
        }
        if (url.startsWith('/api/preview?')) {
          const preview: PreviewResponse = {
            available: true,
            partial: true,
            sheet: 'Sheet1',
            maxRow: 5,
            maxCol: 3,
            totalRows: 5,
            rows: [{ number: 1, cells: [makeCellData(1, 'Preview', { ref: 'A1', style: 0 })] }],
          };
          return preview as T;
        }
        throw new Error(`unexpected ${url}`);
      },
    });
    deps.S.opened = true;
    deps.S.workbookKey = 'preview-book';
    deps.S.book = 'book-p';
    deps.S.sheet = 'Sheet1';
    deps.S.sheetEpoch = 2;
    deps.S.indexReady = false;
    deps.S.styles = [];

    const pipeline = new ViewportPipeline(deps);
    const stylesPending = pipeline.appearance.loadStylePalette();
    await pipeline.paintInitialPreview('Sheet1', 2);

    const beforeCell = document.querySelector<HTMLElement>('.grid-cell[data-ref="A1"]');
    assert.ok(beforeCell);
    assert.equal(beforeCell.style.fontWeight, '');

    resolveStyles?.({ styles: [{ bold: true, background: '#DDEEFF' }], richTextNotice: '' });
    await stylesPending;

    const afterCell = document.querySelector<HTMLElement>('.grid-cell[data-ref="A1"]');
    assert.ok(afterCell);
    assert.equal(afterCell.style.fontWeight, '700');
    assert.equal(afterCell.style.getPropertyValue('--xl-fill'), '#DDEEFF');
  } finally {
    dom.restore();
  }
});

test('preparing a filtered first viewport keeps the current cells visible and reuses the fetched tiles on commit', async () => {
  const dom = installDom({ fromIndexHtml: true });
  try {
    let reads = 0;
    const deps = makeDefaultViewportPipelineDeps({
      api: async <T = unknown>(url: string) => {
        const params = new URL(url, 'http://localhost').searchParams;
        reads++;
        const id = params.get('filterId') ?? '';
        const row = id ? 9 : 1;
        const res: SheetViewportResponse = {
          sheet: 'A', offset: 0, limit: 32, totalRows: 1, filtered: Boolean(id), filterId: id,
          maxRow: 9, maxCol: 1, startCol: 1, colCount: 16,
          rows: [{ number: row, cells: [makeCellData(1, id || 'old', { ref: 'A' + String(row) })] }],
        };
        return res as T;
      },
    });
    const { S } = deps;
    S.sheet = 'A';
    S.indexReady = true;
    S.maxRow = S.maxCol = 1;
    const pipeline = new ViewportPipeline(deps);
    await pipeline.loadViewport(true, S.sheetEpoch, true);
    const original = S.viewportData;
    const revision = deps.tiles.revision;
    const resident = [...deps.tiles.entries.keys()];
    const paint = await pipeline.prepareFilterViewport({ filterId: 'new', matchedRows: 1, rows: null });
    assert.equal(S.viewportData, original);
    assert.equal(deps.tiles.revision, revision, 'uncommitted tiles must not evict the active viewport');
    assert.deepEqual([...deps.tiles.entries.keys()], resident);
    assert.equal(S.filtered, false);
    assert.ok(document.querySelector('.grid-cell[data-ref="A1"]'));
    S.filtered = true;
    S.filterId = 'new';
    S.filterTotal = 1;
    pipeline.invalidateViewport();
    paint();
    assert.equal(S.viewportData?.request.filterId, 'new');
    assert.ok(document.querySelector('.grid-cell[data-ref="A9"]'));
    assert.equal(reads, 2);
  } finally {
    dom.restore();
  }
});

test('named view requests use its effective freeze, hidden columns, zoom and style mode without live mutations', async () => {
  const dom = installDom({ fromIndexHtml: true });
  try {
    const calls: URLSearchParams[] = [];
    const deps = makeDefaultViewportPipelineDeps({
      api: async <T = unknown>(url: string): Promise<T> => {
        const params = new URL(url, 'http://localhost').searchParams;
        calls.push(params);
        throw new Error(`planned ${String(params.get('filterId'))}`);
      },
    });
    const { S, geometry } = deps;
    S.sheet = 'A';
    S.indexReady = true;
    S.maxRow = S.maxCol = 100;
    S.showStyles = true;
    const pipeline = new ViewportPipeline(deps);
    const grid = document.getElementById('grid') as HTMLElement;
    Object.defineProperty(grid, 'clientHeight', { value: 400 });
    Object.defineProperty(grid, 'clientWidth', { value: 780 });
    const revision = geometry.version;
    await assert.rejects(pipeline.prepareFilterViewport({ filterId: 'new', matchedRows: 8, rows: null,
      config: { freeze: { rows: 3, cols: 0 }, layout: { rows: { 1: 120 }, cols: {}, font: '',
        columnMode: 'original', columnVisibility: { 2: true } }, zoom: 175, showStyles: false,
        showFormulas: false, table: null },
    }), /planned new/);
    assert.ok(calls.length);
    assert.equal(calls[0]?.get('excludeThroughRow'), '1');
    assert.equal(calls[0].get('conditional'), '0');
    assert.ok(calls[0].get('columns')?.startsWith('1,3,4'));
    assert.equal(geometry.version, revision);
    assert.equal(S.zoom, 100);
    assert.equal(S.hiddenColumns.size, 0);
    assert.equal(S.tilesSkippedConditional, false);
    assert.equal(S.showStyles, true);
  } finally { dom.restore(); }
});
