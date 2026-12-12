import { test } from 'node:test';
import assert from 'node:assert/strict';
import type { AutoFilterRule } from '../contracts/workbook.ts';
import { installDom } from '../test-helpers/dom-mock.ts';
import { AutoFilterDropdown } from './autofilter.ts';
import { createInitialWorkbookState } from './state.ts';
import { requireButton, requireEl, requireInput } from '../core/dom.ts';

type SearchOptions = (params: URLSearchParams) => Promise<{ values: string[]; truncated?: boolean; indices?: number[] }>;

function setup(values: readonly string[], truncated: boolean, rule?: AutoFilterRule, search?: SearchOptions, ids?: ReadonlyMap<string, string>) {
  const dom = installDom({ fromIndexHtml: true });
  // The DOM fixture creates the template IDs as siblings. Restore the real
  // popover ancestry for outside-click detection and the Enter key handler.
  requireEl('autoFilterPopover').append(
    requireInput('autoFilterFind'), requireButton('autoFilterAdvanced'), requireButton('autoFilterMore'),
  );
  const rules = new Map<number, AutoFilterRule>(rule ? [[1, rule]] : []);
  const state = createInitialWorkbookState(1_048_576, 16_384);
  state.sheet = 'Data';
  state.indexReady = true;
  state.autoFilter = {
    row: 1,
    startCol: 1,
    endCol: 1,
    rules,
    sortColumn: 0,
    descending: false,
  };
  let applied = 0;
  const dropdown = new AutoFilterDropdown({
    state,
    api: async <T = unknown>(url: string) => {
      const params = new URL(url, 'http://localhost').searchParams;
      const result = search && params.has('q') ? await search(params) : { values, truncated };
      const res: unknown = {
        values: result.values.map((value) => ({ value, count: 1, valueId: ids?.get(value) })),
        truncated: result.truncated ?? false,
        setId: ids ? 'complete' : undefined,
        indices: 'indices' in result ? result.indices : undefined,
      };
      return res as T;
    },
    colName: () => 'A',
    toast: () => undefined,
    onApply: async ({ draft }) => {
      assert.ok(draft && draft !== state.autoFilter);
      state.autoFilter = draft;
      applied++;
    },
  });
  const anchor = document.createElement('button');
  return {
    dropdown,
    state,
    get rules() { return state.autoFilter?.rules ?? rules; },
    anchor,
    get applied(): number {
      return applied;
    },
    restore: () => {
      dropdown.hide();
      dom.restore();
    },
  };
}

function typeQuery(text: string, flush = false): void {
  const input = requireInput('autoFilterFind');
  input.value = text;
  input.dispatchEvent(new Event('input'));
  if (flush) {
    input.focus();
    document.dispatchEvent(Object.assign(new Event('keydown', { cancelable: true }), { key: 'Enter' }));
  }
}

function labels(): string[] {
  return [...requireEl('autoFilterOptions').querySelectorAll('.auto-filter-value')].map((item) => item.textContent);
}

const nextTurn = (): Promise<void> => new Promise((resolve) => setTimeout(resolve, 0));

test('ordinary search is literal, clearing restores the draft and empty hits cannot apply', async () => {
  const h = setup(['A OR B', 'a', 'b'], false, { column: 1, operator: 'in', values: ['a'] });
  try {
    await h.dropdown.open(1, h.anchor);
    typeQuery('a or B');
    assert.deepEqual(labels(), ['A OR B']);
    typeQuery('absent');
    assert.equal(requireButton('autoFilterApply').disabled, true);
    await h.dropdown.apply();
    assert.equal(h.applied, 0);
    typeQuery('');
    await h.dropdown.apply();
    assert.equal(h.applied, 0);
    assert.deepEqual(h.rules.get(1)?.values, ['a']);
  } finally {
    h.restore();
  }
});

test('advanced queries preserve case, coalesce edits and never apply invalid or pending input', async () => {
  const queries: string[] = [];
  const h = setup(['ABC', 'abc'], false, undefined, async (params) => {
    assert.equal(params.get('advanced'), '1');
    const q = params.get('q') ?? '';
    queries.push(q);
    if (q === '(') throw new Error('Missing )');
    return { values: ['ABC'] };
  });
  try {
    await h.dropdown.open(1, h.anchor);
    requireButton('autoFilterAdvanced').click();
    typeQuery('(', true);
    await nextTurn();
    assert.match(requireEl('autoFilterSummary').textContent, /Missing/);
    await h.dropdown.apply();
    assert.equal(h.applied, 0);
    typeQuery('~"^A"');
    typeQuery('~"^ABC$"', true);
    await h.dropdown.apply();
    assert.equal(h.applied, 0);
    await nextTurn();
    assert.deepEqual(queries, ['(', '~"^ABC$"']);
    assert.deepEqual(labels(), ['ABC']);
    await h.dropdown.apply();
    assert.deepEqual(h.rules.get(1), { column: 1, operator: 'inExact', values: ['ABC'] });
    assert.equal(h.applied, 1);
  } finally {
    h.restore();
  }
});

test('bounded lists search the entire column, drop stale results and require explicit selection on overflow', async () => {
  let release!: (result: { values: string[] }) => void;
  const slow = new Promise<{ values: string[] }>((resolve) => { release = resolve; });
  const h = setup(['early'], true, undefined, async (params) => {
    assert.equal(params.has('advanced'), false);
    const query = params.get('q');
    if (query === 'slow') return slow;
    return { values: ['late'], truncated: query === 'many' };
  });
  try {
    await h.dropdown.open(1, h.anchor);
    typeQuery('slow', true);
    typeQuery('many', true);
    await nextTurn();
    assert.equal(requireButton('autoFilterApply').disabled, true);
    assert.equal(requireInput('autoFilterAll').disabled, true);
    typeQuery('late', true);
    await nextTurn();
    release({ values: ['stale'] });
    await nextTurn();
    assert.deepEqual(labels(), ['late']);
    await h.dropdown.apply();
    assert.deepEqual(h.rules.get(1)?.values, ['late']);
  } finally {
    h.restore();
  }
});

test('all initially listed values can be a proper subset of the full column', async () => {
  const h = setup(['ID-1', 'ID-2'], true, undefined, async () => ({ values: ['ID-1', 'ID-2'] }));
  try {
    await h.dropdown.open(1, h.anchor);
    typeQuery('ID-', true);
    await nextTurn();
    await h.dropdown.apply();
    assert.deepEqual(h.rules.get(1)?.values, ['ID-1', 'ID-2']);
    assert.equal(h.applied, 1);
  } finally {
    h.restore();
  }
});

test('a workbook replacement with the same sheet name cannot publish or apply a late query', async () => {
  const h = setup(['before'], true, undefined, async () => ({ values: ['after'] }));
  try {
    await h.dropdown.open(1, h.anchor);
    typeQuery('after', true);
    h.state.workbookKey = 'replacement';
    await nextTurn();
    assert.deepEqual(labels(), []);
    await h.dropdown.apply();
    assert.equal(h.applied, 0);
  } finally {
    h.restore();
  }
});

test('confirming an incomplete list preserves the active whitelist and does not repeat the scan', async () => {
  const rule: AutoFilterRule = { column: 1, operator: 'in', values: ['a', 'b'] };
  const h = setup(['a', 'b'], true, rule);
  try {
    await h.dropdown.open(1, h.anchor);
    await h.dropdown.apply();
    assert.equal(h.rules.get(1), rule);
    assert.equal(h.applied, 0);
    await h.dropdown.open(1, h.anchor);
    await h.dropdown.clearColumn();
    assert.equal(h.rules.size, 0);
    assert.equal(h.applied, 1);
  } finally {
    h.restore();
  }
});

test('equal-sized selections containing unlisted values are not mistaken for selecting every value', async () => {
  const h = setup(['a', 'b'], false, { column: 1, operator: 'in', values: ['a', 'unlisted'] });
  try {
    await h.dropdown.open(1, h.anchor);
    const list = document.getElementById('autoFilterOptions');
    assert.ok(list);
    const items = [...list.querySelectorAll('label.auto-filter-item')];
    const findBox = (label: string): HTMLInputElement | undefined => {
      const item = items.find((el) => el.querySelector('.auto-filter-value')?.textContent === label);
      const input = item?.querySelector<HTMLInputElement>('input[type="checkbox"]');
      return input ?? undefined;
    };
    const boxA = findBox('a');
    const boxB = findBox('b');
    assert.ok(boxA && boxB);
    boxA.checked = false;
    boxA.dispatchEvent(new Event('change'));
    boxB.checked = true;
    boxB.dispatchEvent(new Event('change'));
    await h.dropdown.apply();
    assert.deepEqual([...(h.rules.get(1)?.values ?? [])], ['unlisted', 'b']);
    assert.equal(h.applied, 1);
  } finally {
    h.restore();
  }
});

test('an explicitly changed complete selection may clear a rule, while an incomplete one remains a whitelist', async () => {
  for (const truncated of [false, true]) {
    const h = setup(['a', 'b'], truncated, { column: 1, operator: 'in', values: ['a'] });
    try {
      await h.dropdown.open(1, h.anchor);
      const list = document.getElementById('autoFilterOptions');
      const items = [...(list?.querySelectorAll('label.auto-filter-item') ?? [])];
      const itemB = items.find((el) => el.querySelector('.auto-filter-value')?.textContent === 'b');
      const boxB = itemB?.querySelector<HTMLInputElement>('input[type="checkbox"]');
      assert.ok(boxB);
      boxB.checked = true;
      boxB.dispatchEvent(new Event('change'));
      await h.dropdown.apply();
      assert.equal(h.rules.has(1), truncated);
      assert.equal(h.applied, 1);
    } finally {
      h.restore();
    }
  }
});

test('large worksheets can use the header sort without discarding predicates', async () => {
  const rule: AutoFilterRule = { column: 1, operator: 'in', values: ['a'] };
  const h = setup(['a', 'b'], false, rule);
  try {
    h.state.largeData = true;
    await h.dropdown.open(1, h.anchor);
    await h.dropdown.sort(true);
    assert.equal(h.applied, 1);
    assert.equal(h.state.autoFilter?.sortColumn, 1);
    assert.equal(h.state.autoFilter.descending, true);
    assert.equal(h.rules.get(1), rule);
  } finally {
    h.restore();
  }
});

test('pressing Enter on a button inside the autofilter dropdown does not hijack into apply', async () => {
  const h = setup(['a', 'b'], false);
  try {
    await h.dropdown.open(1, h.anchor);
    const moreBtn = document.getElementById('autoFilterMore');
    assert.ok(moreBtn instanceof HTMLButtonElement);
    moreBtn.focus();
    const ev = Object.assign(new Event('keydown', { cancelable: true, bubbles: true }), {
      key: 'Enter',
    });
    document.dispatchEvent(ev);
    assert.equal(ev.defaultPrevented, false);
    assert.equal(h.applied, 0);
  } finally {
    h.restore();
  }
});

test('complete and partial lists use the same Unicode literal search for dotted I and Greek sigma', async () => {
  for (const truncated of [false, true]) {
    const hits = new Map([['İ', 'I'], ['σ', 'ΟΣ'], ['k', 'K']]);
    const h = setup([...hits.values()], truncated, undefined, async (params) => {
      const query = params.get('q') ?? '';
      assert.equal(params.has('advanced'), false);
      return { values: [hits.get(query) ?? 'unexpected query'] };
    });
    try {
      await h.dropdown.open(1, h.anchor);
      for (const [query, expected] of hits) {
        typeQuery(query, true);
        await nextTurn();
        assert.deepEqual(labels(), [expected]);
      }
    } finally {
      h.restore();
    }
  }
});

test('server positions precede locale sorting and long checklist labels never enter the submitted rule', async () => {
  const text = 'ZΟΣ' + 'x'.repeat(5000);
  const id = 'a'.repeat(43);
  const literal = '#' + id;
  const h = setup([text, 'B', literal], false, undefined, async (params) => {
    assert.equal(params.get('setId'), 'complete');
    return { values: [], indices: [0, 2] };
  }, new Map([[text, id]]));
  try {
    await h.dropdown.open(1, h.anchor);
    typeQuery('σ', true);
    await nextTurn();
    assert.deepEqual(new Set(labels()), new Set([text, literal]));
    await h.dropdown.apply();
    assert.deepEqual(h.rules.get(1), { column: 1, operator: 'in', values: [literal], valueIds: [id] });
    await h.dropdown.open(1, h.anchor);
    const rows = requireEl('autoFilterOptions').querySelectorAll('label.auto-filter-item');
    for (const row of rows) {
      assert.equal(row.querySelector<HTMLInputElement>('input')?.checked, row.querySelector('.auto-filter-value')?.textContent !== 'B');
    }
    await h.dropdown.apply();
    assert.equal(h.applied, 1);
  } finally {
    h.restore();
  }
});
