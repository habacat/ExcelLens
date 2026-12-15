import { test } from 'node:test';
import assert from 'node:assert/strict';
import type { ApiClient } from '../contracts/common.ts';
import { createInitialWorkbookState } from '../grid/state.ts';
import { installDom } from '../test-helpers/dom-mock.ts';
import { makeNoopApi } from '../test-helpers/grid-fixture.ts';
import { cacheQuickSearch, SearchPanel } from './search-panel.ts';

function setupSearchPanel() {
  const dom = installDom({ fromIndexHtml: true });
  const state = createInitialWorkbookState(1_048_576, 16_384);
  state.opened = true;
  state.sheet = 'Sheet1';
  state.sheets = [{ name: 'Sheet1' }];
  state.searchSession = {
    key: 'value\u0000current\u0000q\u0000Sheet1',
    sheet: 'Sheet1',
    input: 'q',
    query: 'q',
    mode: 'value',
    scope: 'current',
    full: false,
    matches: [],
    status: 'done',
    truncated: false,
    summary: '',
    selected: -1,
  };

  const navigated: string[] = [];
  const runs: number[] = [];
  const panel = new SearchPanel({
    state,
    api: makeNoopApi(),
    toast: () => undefined,

    copyText: () => true,
    navigateToCell: async (sheet, ref) => {
      navigated.push(`${sheet}!${ref}`);
    },
    runSearch: () => {
      runs.push(1);
    },
    cancelSearch: async () => undefined,
  });
  panel.bind();

  return {
    panel,
    state,
    navigated,
    runs,
    restore: () => {
      panel.resetWorkbook();
      dom.restore();
    },
  };
}

test('search panel chunks large match lists, loads more on scroll and toggles active item without full rebuild', async () => {
  const { panel, state, navigated, restore } = setupSearchPanel();
  try {
    const matches = Array.from({ length: 500 }, (_, i) => ({
      sheet: 'Sheet1',
      ref: `A${i + 1}`,
      row: i + 1,
      col: 1,
      value: `条目 ${i + 1}`,
      formula: '',
    }));
    if (state.searchSession) state.searchSession.matches = matches;
    panel.renderResults({ matches, mode: 'value', status: 'done' });

    const box = document.getElementById('searchResults');
    assert.ok(box);
    assert.equal(box.children.length, 200);
    const firstNode = box.children[0];

    // Scrolling near the bottom appends the next 200 items without recreating existing nodes.
    Object.defineProperty(box, 'clientHeight', { value: 200, configurable: true });
    Object.defineProperty(box, 'scrollHeight', { value: 800, configurable: true });
    box.scrollTop = 650;
    box.dispatchEvent(new Event('scroll'));
    assert.equal(box.children.length, 400);
    assert.equal(box.children[0], firstNode);

    // Navigating past rendered items materializes through the target and toggles active in place.
    await panel.goResult(450);
    assert.ok(box.children.length >= 451);
    assert.equal(box.children[0], firstNode);
    assert.ok(box.children[450]);
    assert.equal(box.children[450].classList.contains('active'), true);
    assert.equal(box.children[450].getAttribute('aria-selected'), 'true');
    assert.deepEqual(navigated, ['Sheet1!A451']);

    await panel.goResult(10);
    assert.equal(box.children[450].classList.contains('active'), false);
    assert.equal(box.children[10]?.classList.contains('active'), true);
  } finally {
    restore();
  }
});

test('search panel ignores Enter while IME composition is active', () => {
  const { runs, restore } = setupSearchPanel();
  try {
    const input = document.getElementById('searchInput');
    assert.ok(input);
    input.dispatchEvent(
      Object.assign(new Event('keydown', { cancelable: true }), {
        key: 'Enter',
        isComposing: true,
        keyCode: 229,
      }),
    );
    assert.equal(runs.length, 0);
    input.dispatchEvent(
      Object.assign(new Event('keydown', { cancelable: true }), {
        key: 'Enter',
        isComposing: false,
        keyCode: 13,
      }),
    );
    assert.equal(runs.length, 1);
  } finally {
    restore();
  }
});

test('search advanced field chips refresh when switching workbooks that share the same sheet name', async () => {
  const dom = installDom({ fromIndexHtml: true });
  try {
    const state = createInitialWorkbookState(1_048_576, 16_384);
    state.opened = true;
    state.workbookKey = 'book-A';
    state.sheet = 'Sheet1';
    state.sheets = [{ name: 'Sheet1' }];
    let call = 0;
    const api: ApiClient = (async (_url: string, _opts?: unknown, decode?: unknown) => {
      call++;
      const payload = {
        fields: [{ id: `C${call}`, name: call === 1 ? 'Alpha' : 'Beta', column: 1, numeric: false }],
        preview: [],
        totalRows: 10,
        headerRow: 1,
        truncatedFields: false,
      };
      return typeof decode === 'function' ? (decode as (v: unknown) => unknown)(payload) : payload;
    }) as ApiClient;
    const panel = new SearchPanel({
      state,
      api,
      toast: () => undefined,

      copyText: () => true,
      navigateToCell: async () => undefined,
      runSearch: () => undefined,
      cancelSearch: async () => undefined,
    });
    panel.bind();
    await panel.populateFields();
    const host = document.getElementById('searchAdvancedFields');
    assert.ok(host);
    assert.equal(host.textContent, 'Alpha');

    panel.resetWorkbook();
    state.workbookKey = 'book-B';
    state.sheet = 'Sheet1';
    await panel.populateFields();
    assert.equal(host.textContent, 'Beta');
    panel.resetWorkbook();
  } finally {
    dom.restore();
  }
});

test('refreshHistory ignores stale response from previous workbook after resetWorkbook', async () => {
  const dom = installDom({ fromIndexHtml: true });
  try {
    const state = createInitialWorkbookState(1_048_576, 16_384);
    state.opened = true;
    state.workbookKey = 'book-old';
    state.sheet = 'Sheet1';
    let resolveOld: ((value: unknown) => void) | undefined;
    const api: ApiClient = ((_url: string, _opts?: unknown, decode?: unknown) =>
      new Promise((resolve) => {
        resolveOld = (payload) =>
          resolve(typeof decode === 'function' ? (decode as (v: unknown) => unknown)(payload) : payload);
      })) as ApiClient;
    const panel = new SearchPanel({
      state,
      api,
      toast: () => undefined,
      copyText: () => true,
      navigateToCell: async () => undefined,
      runSearch: () => undefined,
      cancelSearch: async () => undefined,
    });
    const inflight = panel.refreshHistory();
    panel.resetWorkbook();
    state.workbookKey = 'book-new';
    resolveOld?.({
      items: [
        {
          query: 'secret-old',
          mode: 'value',
          scope: 'all',
          sheet: '',
          hits: 3,
          truncated: false,
          updated: '2026-12-06T00:00:00Z',
        },
      ],
    });
    await inflight;
    assert.deepEqual(state.serverSearchHistory, []);
    const list = document.getElementById('searchHistoryList');
    assert.equal(list?.children.length ?? 0, 0);
  } finally {
    dom.restore();
  }
});

test('advanced results show the source value and a book switch clears the expression', () => {
  const { panel, restore } = setupSearchPanel();
  try {
    const hit = { sheet: 'Data', row: 2, col: 2, ref: 'B2', value: '上海分行', formula: '' };
    assert.equal(panel.makeResultItem(hit, 0, 'advanced').querySelector('.result-snippet')?.textContent, hit.value);
    const editor = document.getElementById('searchAdvancedInput');
    assert.ok(editor instanceof HTMLTextAreaElement);
    editor.value = 'B:"上海"';
    panel.resetWorkbook();
    assert.equal(editor.value, '');
  } finally {
    restore();
  }
});

test('large quick hits have bounded previews and history while the active search keeps the full text', () => {
  const h = setupSearchPanel();
  try {
    const value = 'x'.repeat(511) + '😀' + 'y'.repeat(3 << 20) + 'needle';
    const hit = { row: 1, col: 1, ref: 'A1', value };
    const matches = [hit];
    for (const key of ['first', 'second', 'third']) cacheQuickSearch(h.state, key, matches);
    assert.deepEqual([...h.state.searchCache.keys()], ['second', 'third']);
    const item = h.panel.makeResultItem(hit, 0, 'value');
    const snippet = item.querySelector<HTMLElement>('.result-snippet');
    assert.equal(snippet?.textContent, 'x'.repeat(511) + '…');
    assert.equal(snippet.title, snippet.textContent);
    const filter = document.getElementById('searchResultFilter') as HTMLInputElement;
    filter.value = 'needle';
    h.panel.renderResults({ matches, status: 'done', mode: 'value' });
    assert.deepEqual(h.state.visibleSearchIndexes, [0]);
    assert.equal(h.state.searchCache.get('third')?.matches[0]?.value, value);
  } finally { h.restore(); }
});
