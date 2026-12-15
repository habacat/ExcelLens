import { test } from 'node:test';
import assert from 'node:assert/strict';
import type { ApiRequestOptions } from '../contracts/common.ts';
import type { AutoFilterState, RowViewState } from '../contracts/workbook.ts';
import { installDom } from '../test-helpers/dom-mock.ts';
import {
  makeDefaultSheetControllerDeps,
  makeRowViewState,
  SheetController,
} from '../test-helpers/grid-fixture.ts';
import { setGridClientSize } from './freeze.ts';
import { RowVisibility } from './row-visibility.ts';
import { createInitialWorkbookState } from './state.ts';

const tick = (): Promise<void> =>
  new Promise((resolve) => {
    setImmediate(resolve);
  });

function deferred<T = void>() {
  let resolve: (value: T | PromiseLike<T>) => void = () => undefined;
  const promise = new Promise<T>((yes) => {
    resolve = yes;
  });
  return { promise, resolve };
}

function setupCommitHarness() {
  const dom = installDom({ fromIndexHtml: true });
  const calls: { readonly url: string; readonly body: unknown }[] = [];
  const cleared: string[] = [];
  const installed: string[] = [];
  const selected: string[] = [];
  const cardResets: (string | undefined)[] = [];
  const quickResets: (string | undefined)[] = [];
  const detailResets: (string | undefined)[] = [];

  const S = createInitialWorkbookState(1_048_576, 16_384);
  S.sheet = 'A';
  S.sheetEpoch = 1;
  S.workbookKey = 'book';
  S.filterRequest = 1;
  S.filterId = 'old';
  S.filterJob = 'query';
  S.filterTotal = 3;
  S.filtered = true;
  S.rowView = makeRowViewState({ id: 'old-view', filterId: 'old', totalRows: 3 });
  S.rowVisibility = new RowVisibility(100);
  S.filterTotalsBySheet.set('A', 3);
  S.filtersBySheet.set('A', 'old');
  S.pendingFilterSpec = {
    sheet: 'A',
    rules: [{ column: 1, operator: 'contains', value: 'pending' }],
    options: {},
  };

  let prepareFilterImpl: (
    filterId: string,
    options: { readonly guard?: () => boolean; readonly signal?: AbortSignal },
  ) => Promise<RowViewState> = async (filterId) => {
    rowViews.serial++;
    return makeRowViewState({ id: 'prepared', filterId, totalRows: 2 });
  };
  const rowViews = {
    busy: false,
    serial: 0,
    cache: new Map(),
    cancel: () => undefined,
    prepare: async () => makeRowViewState(),
    prepareFilter: (
      filterId: string,
      options: { readonly guard?: () => boolean; readonly signal?: AbortSignal },
    ) => prepareFilterImpl(filterId, options),
    build: async () => makeRowViewState(),
    validate: () => undefined,
    install: (data: RowViewState) => {
      assert.equal(data.filterId, S.filterId);
      S.rowView = data;
      installed.push(data.id);
    },
    cleanup: (id: string) => {
      cleared.push(id);
    },
  };

  let apiImpl: (url: string, options?: ApiRequestOptions) => Promise<unknown> = async (
    url,
    options,
  ) => {
    calls.push({
      url,
      body: typeof options?.body === 'string' ? JSON.parse(options.body) : undefined,
    });
    return url.startsWith('/api/filter/status')
      ? { status: 'done', filterId: 'new', matchedRows: 2 }
      : {};
  };
  let loadViewportImpl: () => Promise<void> = async () => undefined;

  const deps = makeDefaultSheetControllerDeps({
    S,
    api: async <T = unknown>(url: string, options?: ApiRequestOptions): Promise<T> =>
      (await apiImpl(url, options)) as T,
    loadViewport: () => loadViewportImpl(),
    prepareFilterViewport: async () => {
      await loadViewportImpl();
      return () => undefined;
    },
    selectInitialCell: () => {
      selected.push('initial');
    },
    navigateToCell: async () => {
      selected.push('navigation');
      return true;
    },
    panels: {
      searchPanel: {
        leavePages: () => undefined,
        buildHits: () => undefined,
        applyHighlightClasses: () => undefined,
        displaySummary: () => undefined,
        renderResults: () => undefined,
        syncMode: () => undefined,
        poll: async () => undefined,
      },
      exportCenter: { adoptRecovered: () => false },
      rowViews,
      recordCardCenter: {
        resetBook: () => cardResets.push(S.rowView?.id),
        controls: () => undefined,
      },
      selectionQuick: {
        resetBook: () => quickResets.push(S.rowView?.id),
        changed: () => undefined,
      },
      cellExplanation: {
        resetBook: () => detailResets.push(S.rowView?.id),
        changed: () => undefined,
      },
      transposeCenter: { resetBook: () => undefined, changed: () => undefined },
      profileCenter: { resetBook: () => undefined, changed: () => undefined },
    },
  });
  const controller = new SheetController(deps);
  controller.refreshAutoFilterHeaders = () => undefined;

  return {
    S,
    controller,
    rowViews,
    deps,
    calls,
    cleared,
    installed,
    selected,
    cardResets,
    quickResets,
    detailResets,
    setPrepareFilter: (fn: typeof prepareFilterImpl) => {
      prepareFilterImpl = fn;
    },
    setApi: (fn: typeof apiImpl) => {
      apiImpl = fn;
    },
    setLoadViewport: (fn: () => Promise<void>) => {
      loadViewportImpl = fn;
    },
    restore: () => dom.restore(),
  };
}

test('cancelling a filter while its visible projection is pending retains the confirmed view and rules', async () => {
  const h = setupCommitHarness();
  try {
    const pending = deferred<RowViewState>();
    let signal: AbortSignal | undefined;
    h.setPrepareFilter(async (_filterId, options) => {
      h.rowViews.serial++;
      signal = options.signal;
      return pending.promise;
    });
    const poll = h.controller.pollFilter('query');
    await tick();
    await h.controller.cancelFilter('query');
    assert.equal(signal?.aborted, true);
    pending.resolve(makeRowViewState({ id: 'late', filterId: 'new', totalRows: 2 }));
    assert.equal(await poll, false);
    assert.equal(h.S.filterId, 'old');
    assert.equal(h.S.rowView?.id, 'old-view');
    assert.equal(h.S.lastRulesBySheet.size, 0);
    assert.deepEqual(h.installed, []);
    assert.deepEqual(h.cleared, ['late']);
    assert.deepEqual(h.cardResets, []);
  } finally {
    h.restore();
  }
});

test('an obsolete filter intention cannot adopt a response even if the projection transport ignores cancellation', async () => {
  for (const reason of ['request', 'source', 'projection'] as const) {
    const h = setupCommitHarness();
    try {
      const pending = deferred<RowViewState>();
      h.setPrepareFilter(async () => {
        h.rowViews.serial++;
        return pending.promise;
      });
      const applying = h.controller.adoptFilterResult({ filterId: 'new', matchedRows: 2 });
      await tick();
      if (reason === 'request') h.S.filterRequest++;
      else if (reason === 'source') h.S.sheetEpoch++;
      else h.rowViews.serial++;
      pending.resolve(makeRowViewState({ id: 'late', filterId: 'new', totalRows: 2 }));
      assert.equal(await applying, false);
      assert.equal(h.S.filterId, 'old');
      assert.deepEqual(h.installed, []);
      assert.deepEqual(h.cleared, ['late']);
      assert.equal(
        h.calls.some((x) => x.url === '/api/filter/clear'),
        false,
      );
    } finally {
      h.restore();
    }
  }
});

test('a delayed clear cannot remove a newly selected filter or overwrite its selection', async () => {
  const h = setupCommitHarness();
  try {
    const pending = deferred();
    h.S.filterJob = null;
    h.setLoadViewport(() => pending.promise);
    const clearing = h.controller.clearFilter();
    await tick();
    h.S.filterRequest++;
    h.S.filterId = 'latest';
    h.S.filtersBySheet.set('A', 'latest');
    h.S.rowView = makeRowViewState({ id: 'latest-view', filterId: 'latest' });
    pending.resolve();
    assert.equal(await clearing, false);
    assert.equal(h.calls.some((x) => x.url === '/api/filter/clear'), false);
    assert.equal(h.S.filterId, 'latest');
    assert.equal(h.S.filtersBySheet.get('A'), 'latest');
    assert.equal(h.S.rowView.id, 'latest-view');
    assert.deepEqual(h.selected, []);
    assert.deepEqual(h.cleared, ['prepared']);
  } finally {
    h.restore();
  }
});

test('a row-view commit that finishes loading late cannot select or navigate over a newer view', async () => {
  const h = setupCommitHarness();
  try {
    const pending = deferred();
    h.S.filtered = false;
    h.S.filterId = '';
    h.S.selected = {
      sheet: 'A',
      row: 1,
      col: 1,
      ref: 'A1',
      raw: '',
      display: '',
      hasFormula: false,
    };
    h.setLoadViewport(() => pending.promise);
    const committing = h.controller.commitRowView(makeRowViewState({ id: 'commit', filterId: '' }));
    await tick();
    h.S.rowView = makeRowViewState({ id: 'latest', filterId: '' });
    pending.resolve();
    assert.equal(await committing, false);
    assert.deepEqual(h.selected, []);
    assert.deepEqual(h.cardResets, ['old-view']);
    assert.deepEqual(h.quickResets, ['old-view']);
    assert.deepEqual(h.detailResets, ['old-view']);
  } finally {
    h.restore();
  }
});

test('a successful adoption updates the view before selecting while later viewport responses stay guarded', async () => {
  const h = setupCommitHarness();
  try {
    h.S.filterJob = null;
    assert.equal(await h.controller.adoptFilterResult({ filterId: 'new', matchedRows: 2 }), true);
    assert.equal(h.S.filterId, 'new');
    assert.equal(h.S.rowView?.id, 'prepared');
    assert.equal(h.S.filterTotal, 2);
    assert.deepEqual(h.selected, ['initial']);
    assert.deepEqual(h.cleared, []);
    assert.deepEqual(h.cardResets, ['old-view']);
    assert.deepEqual(h.quickResets, ['old-view']);
    assert.deepEqual(h.detailResets, ['old-view']);
  } finally {
    h.restore();
  }
});

function confirmedFilter(h: ReturnType<typeof setupCommitHarness>): AutoFilterState {
  const old = { column: 1, operator: 'in', value: '', values: ['confirmed'] };
  const table: AutoFilterState = {
    row: 1, startCol: 1, endCol: 2, rules: new Map([[1, old]]), sortColumn: 0, descending: false,
  };
  h.S.filterJob = null;
  h.S.pendingFilterSpec = null;
  h.S.autoFilter = table;
  h.S.autoFiltersBySheet.set('A', table);
  h.S.lastRulesBySheet.set('A', [old]);
  h.S.sortKeysBySheet.set('A', [{ column: 2, descending: true }]);
  h.S.queryHeaderBySheet.set('A', 1);
  return table;
}

test('a rejected recoverable two-column checklist leaves the confirmed predicates, sort and rows intact', async () => {
  const h = setupCommitHarness();
  try {
    const table = confirmedFilter(h);
    const ids = Array.from({ length: 2000 }, (_, i) => String(i).padStart(43, 'a'));
    const draft = { ...table, rules: new Map([1, 2].map((column) => [
      column, { column, operator: 'in', valueIds: ids },
    ])) };
    let request = '';
    h.setApi(async (url, options) => {
      if (url === '/api/filter/start' && typeof options?.body === 'string') request = options.body;
      throw new Error('checkpoint capacity');
    });
    await h.controller.applyAutoFilter({ draft, recoverable: true });
    assert.ok(request.length > 128 * 1024);
    assert.match(request, /"recoverable":true/);
    assert.equal(h.S.autoFilter, table);
    assert.equal(h.S.autoFiltersBySheet.get('A'), table);
    assert.deepEqual(h.controller.currentQueryRules(), [table.rules.get(1)]);
    assert.equal(h.S.sortKeysBySheet.get('A')?.[0]?.column, 2);
    assert.equal(h.S.filterId, 'old');
    assert.equal(h.S.rowView?.id, 'old-view');
    assert.equal(h.S.pendingFilterSpec, null);
    assert.equal(h.S.filterJob, null);
  } finally {
    h.restore();
  }
});

test('filter predicates and sort change only with a ready first viewport, including failure and cancellation', async () => {
  for (const result of ['error', 'cancel', 'viewport', 'success'] as const) {
    const h = setupCommitHarness();
    try {
      const table = confirmedFilter(h);
      const draft = { ...table, sortColumn: 1, descending: true };
      const screen = deferred();
      const released: string[] = [];
      h.setApi(async (url, options) => {
        if (url.endsWith('/start')) return { jobId: 'next' };
        if (url.endsWith('/clear') && typeof options?.body === 'string') {
          released.push((JSON.parse(options.body) as { id: string }).id);
        }
        if (result === 'error') return { status: 'error', error: 'busy' };
        return { status: 'done', filterId: 'new', matchedRows: 2 };
      });
      h.setLoadViewport(async () => {
        await screen.promise;
        if (result === 'viewport') throw new Error('unavailable first tile');
      });
      const pending = h.controller.applyAutoFilter({ draft, preserveRules: true, replaceSort: true });
      await tick();
      assert.equal(h.S.autoFilter, table);
      assert.equal(h.S.filterId, 'old');
      assert.equal(h.S.rowView?.id, 'old-view');
      assert.deepEqual(released, []);
      if (result === 'cancel') await h.controller.cancelFilter('next');
      screen.resolve();
      await pending;
      assert.equal(h.S.pendingFilterSpec, null);
      assert.equal(h.S.filterJob, null);
      const success = result === 'success';
      assert.equal(h.S.filterId, success ? 'new' : 'old');
      assert.equal(h.S.autoFilter, success ? draft : table);
      assert.equal(h.S.autoFiltersBySheet.get('A'), h.S.autoFilter);
      assert.equal(h.S.rowView.id, success ? 'prepared' : 'old-view');
      assert.equal(h.S.sortKeysBySheet.has('A'), !success);
      assert.equal(h.S.queryHeaderBySheet.get('A'), 1);
      assert.deepEqual(released, result === 'error' ? [] : [success ? 'old' : 'new']);
    } finally {
      h.restore();
    }
  }
});

test('a failed clear keeps the old filter available, and a retry clears all its settings', async () => {
  const h = setupCommitHarness();
  try {
    const table = confirmedFilter(h);
    h.setLoadViewport(async () => { throw new Error('first tile failed'); });
    assert.equal(await h.controller.clearFilter(), false);
    assert.equal(h.S.autoFilter, table);
    assert.equal(h.S.rowView?.id, 'old-view');
    assert.equal(h.S.filtersBySheet.get('A'), 'old');
    assert.deepEqual(h.calls, []);
    h.setLoadViewport(async () => undefined);
    assert.equal(await h.controller.clearFilter(), true);
    assert.equal(h.S.autoFilter.rules.size, 0);
    assert.equal(h.S.filtered, false);
    assert.equal(h.S.lastRulesBySheet.has('A'), false);
    assert.equal(h.S.sortKeysBySheet.has('A'), false);
    assert.equal(h.S.queryHeaderBySheet.has('A'), false);
    assert.deepEqual(h.calls, [{ url: '/api/filter/clear', body: { id: 'old' } }]);
  } finally {
    h.restore();
  }
});

test('editing another checklist preserves both bounds of a committed advanced predicate', async () => {
  const h = setupCommitHarness();
  try {
    const table = confirmedFilter(h);
    const bounds = [
      { column: 1, operator: 'gt', value: '10' },
      { column: 1, operator: 'lt', value: '20' },
    ];
    h.S.lastRulesBySheet.set('A', bounds);
    const draft = { ...table, rules: new Map(table.rules) };
    draft.rules.set(2, { column: 2, operator: 'in', values: ['keep'] });
    h.setApi(async (url) => url.endsWith('/start')
      ? { jobId: 'next' }
      : { status: 'done', filterId: 'new', matchedRows: 2 });
    await h.controller.applyAutoFilter({ draft, changedColumn: 2 });
    assert.deepEqual(h.controller.currentQueryRules(), [
      ...bounds, { column: 2, operator: 'in', value: '', values: ['keep'] },
    ]);
  } finally {
    h.restore();
  }
});


test('sorting and clearing sort preserve the committed range, including advanced filters with no header', async () => {
  for (const header of [1, 0]) {
    const h = setupCommitHarness();
    try {
      confirmedFilter(h);
      if (!header) {
        h.S.autoFilter = null;
        h.S.queryHeaderBySheet.delete('A');
      }
      const sent: number[] = [];
      h.setApi(async (url, options) => {
        if (url.endsWith('/start') && typeof options?.body === 'string') {
          sent.push((JSON.parse(options.body) as {headerRow: number}).headerRow);
          return { jobId: 'next' };
        }
        return { status: 'done', filterId: 'new', matchedRows: 2 };
      });
      await h.controller.submitSort([{ column: 2, descending: false }], 3, false);
      await h.controller.submitSort([], 0, false);
      assert.deepEqual(sent, [header, header]);
    } finally { h.restore(); }
  }
});

function savedLayout(sheet: string): Parameters<SheetController['applyNamedView']>[0] {
  return { view: {
    id: 'saved', name: 'view', ruleVersion: 1, created: '', updated: '',
    source: { fingerprint: 'book', format: 'xlsx', name: 'f', sheet, sheetPath: '', headerRow: 0, columns: 3, fields: [] },
    query: { headerRow: 0, rules: [], sortKeys: [] },
    config: { layout: { rows: { 2: 55 }, cols: { 1: 44 }, font: '', columnMode: 'original', columnVisibility: { 2: true } },
      freeze: { rows: 2, cols: 1 }, zoom: 135, showStyles: false, showFormulas: true, table: null },
  } };
}

test('a cross-sheet failure restores its origin only while it owns the navigation', async () => {
  for (const next of ['none', 'sheet', 'layout', 'request', 'row', 'range', 'columns', 'reselect', 'format'] as const) {
    const h = setupCommitHarness();
    try {
      h.S.opened = h.S.indexReady = true;
      h.S.filterJob = null;
      h.controller.selectSheet = async (sheet, _ref, _trace, guard) => {
        if (guard && !guard()) return undefined;
        h.S.sheet = sheet;
        h.S.sheetEpoch++;
        h.deps.selectCell(null, 1, 1, 'A1', 1);
        h.S.rangeAnchor = { row: 1, col: 1, visual: 1 };
        return true;
      };
      h.setLoadViewport(async () => {
        if (next === 'sheet') { h.S.sheet = 'C'; h.S.sheetEpoch++; }
        if (next === 'layout') h.S.zoom = 150;
        if (next === 'request') h.S.filterRequest++;
        if (next === 'row') h.rowViews.serial++;
        if (next === 'range') h.S.range = { row1: 1, row2: 5, col1: 1, col2: 2, visual1: 1, visual2: 5 };
        if (next === 'columns') h.S.columnSelection = { start: 2, end: 3 };
        if (next === 'reselect') h.S.rangeAnchor = { row: 1, col: 1, visual: 1 };
        if (next === 'format') {
          h.S.viewportRequest++;
          h.deps.selectCell(null, 1, 1, 'A1', 1);
        }
        throw new Error('offline');
      });
      const applying = h.controller.applyNamedView(savedLayout('B'), null, () => true);
      if (next === 'sheet' || next === 'request' || next === 'row') assert.equal(await applying, false);
      else await assert.rejects(applying);
      assert.equal(h.S.sheet, next === 'none' || next === 'format' ? 'A' : next === 'sheet' ? 'C' : 'B');
      assert.deepEqual(h.cleared, ['view-1']);
    } finally { h.restore(); }
  }
});

test('a scrollbar resize replans a named first screen while preserving the original read error on failure', async () => {
  for (const fail of [false, true]) {
    const h = setupCommitHarness();
    try {
      const grid = document.getElementById('grid');
      assert.ok(grid);
      setGridClientSize(grid, 1600, 921);
      const paints: number[] = [];
      let attempts = 0;
      const controller = new SheetController({ ...h.deps, prepareFilterViewport: async () => {
        const attempt = ++attempts;
        setGridClientSize(grid, 1600, 929);
        if (fail) throw new Error('tile unavailable');
        return () => { paints.push(attempt); };
      } });
      const applying = controller.adoptFilterResult(null, 'A', null, { config: savedLayout('A').view.config });
      if (fail) {
        await assert.rejects(applying, /tile unavailable/);
        assert.equal(attempts, 1);
        assert.deepEqual(paints, []);
        assert.equal(h.S.filterId, 'old');
      } else {
        assert.equal(await applying, true);
        assert.deepEqual(paints, [2]);
      }
    } finally { h.restore(); }
  }
});

test('a failed named view never publishes its layout or clears the previous view cache', async () => {
  const h = setupCommitHarness();
  try {
    const table = confirmedFilter(h);
    h.S.opened = h.S.indexReady = true;
    h.S.sheetViewsBytes = 111;
    const screen = deferred();
    h.setLoadViewport(async () => { await screen.promise; throw new Error('tile unavailable'); });
    const before = () => [h.S.zoom, h.S.freeze, h.S.rowSizes, h.S.columnWidths, h.S.columnOverrides,
      h.S.showStyles, h.S.showFormulas, h.S.sheetLayout, h.S.sheetViewsBytes, h.S.filterId];
    const original = before();
    const applying = h.controller.applyNamedView(savedLayout('A'), null, () => true);
    const checked = assert.rejects(applying, /tile unavailable/);
    await tick();
    const pending = before();
    screen.resolve();
    await checked;
    assert.deepEqual(pending, original);
    assert.deepEqual(before(), original);
    assert.equal(h.S.autoFilter, table);
    assert.deepEqual(h.cleared, ['view-1']);
  } finally { h.restore(); }
});

test('freeze and geometry changes during preparation discard the obsolete first screen before commit', async () => {
  const h = setupCommitHarness();
  try {
    const attempts: number[] = [];
    const paints: number[] = [];
    const controller = new SheetController({ ...h.deps, prepareFilterViewport: async () => {
      const n = attempts.push(h.S.freeze.rows);
      if (n === 1) { h.S.freeze = { rows: 3, cols: 0 }; h.S.viewportRequest++; }
      if (n === 2) h.deps.geometry.cols.set(1, 60);
      return () => { paints.push(n); };
    } });
    assert.equal(await controller.adoptFilterResult({ filterId: 'new', matchedRows: 2 }), true);
    assert.deepEqual(attempts, [0, 3, 3]);
    assert.deepEqual(paints, [3]);
    assert.deepEqual(h.installed, ['prepared']);
  } finally { h.restore(); }
});
