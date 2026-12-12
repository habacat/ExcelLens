/**
 * Non-modal Excel-style column AutoFilter checklist dropdown UI.
 */
import { interfaceLocale, t as localize } from '../core/i18n.ts';
import type { ApiClient, ToastFn } from '../contracts/common.ts';
import type { AutoFilterState, DistinctValue } from '../contracts/workbook.ts';
import { errorMessage, isComposing } from '../core/display-format.ts';
import { queryInput, requireButton, requireEl, requireInput } from '../core/dom.ts';
import type { WorkbookState } from './state.ts';
import { decodeFilterDistinctResponse } from '../core/http-decoders.generated.ts';

// The prefix is local only. A literal that resembles an ID is still text.
function selectionKey(item: DistinctValue): string {
  return item.valueId ? '#' + item.valueId : '=' + item.value;
}

// In this subset Unicode lowercase is exactly ASCII lowercase. Outside it
// defer to searchtext, including contextual sigma and expanding case mappings.
const requiresUnicodeSearch = /[^\p{ASCII}\u4e00-\u9fff]/u;

export interface AutoFilterApplyOptions {
  readonly draft?: AutoFilterState;
  readonly changedColumn?: number;
  readonly replaceSort?: boolean;
  readonly preserveRules?: boolean;
  readonly recoverable?: boolean;
}

export interface AutoFilterDropdownOptions {
  readonly state: WorkbookState;
  readonly api: ApiClient;
  readonly colName: (col: number) => string;
  readonly toast: ToastFn;
  readonly onApply: (options: AutoFilterApplyOptions) => Promise<void>;
}

export class AutoFilterDropdown {
  private readonly s: WorkbookState;
  private readonly api: ApiClient;
  private readonly colName: (col: number) => string;
  private readonly toast: ToastFn;
  private readonly onApply: (options: AutoFilterApplyOptions) => Promise<void>;
  private readonly panel: HTMLElement;
  private records: DistinctValue[] = [];
  private visible: DistinctValue[] = [];
  private lower: string[] | null = null;
  private localLiteral = false;
  private setId = '';
  private sourceOrder: readonly DistinctValue[] = [];
  private baseTruncated = false;
  private beforeSearch: Set<string> | null = null;
  private advanced = false;
  private ready = false;
  private timer: number | null = null;
  private workbookKey = '';
  private epoch = 0;
  private selected = new Set<string>();
  private initialSelected: Set<string> | null = null;
  private sheet = '';
  private column = 0;
  private configAtOpen: AutoFilterState | null = null;
  private displayLimit = 180;
  private truncated = false;
  private pending: AbortController | null = null;
  private request = 0;

  constructor(options: AutoFilterDropdownOptions) {
    this.s = options.state;
    this.api = options.api;
    this.colName = options.colName;
    this.toast = options.toast;
    this.onApply = options.onApply;
    this.panel = requireEl('autoFilterPopover');
    this.bind();
  }

  get config(): AutoFilterState | null {
    return this.s.autoFilter;
  }

  isHeader(row: number, col: number): boolean {
    const c = this.config;
    if (!c) return false;
    return c.row === row && col >= c.startCol && col <= c.endCol;
  }

  hasFilter(col: number): boolean {
    return this.config?.rules.has(col) ?? false;
  }

  private bind(): void {
    document.addEventListener(
      'click',
      (e: MouseEvent) => {
        const target = e.target;
        const arrow = target instanceof Element ? target.closest('.auto-filter-button') : null;
        if (arrow instanceof HTMLElement) {
          e.preventDefault();
          e.stopPropagation();
          const col = Number(arrow.dataset.column);
          if (this.panel.hidden || this.column !== col || this.sheet !== this.s.sheet) {
            void this.open(col, arrow);
          } else {
            this.hide();
          }
          return;
        }
        if (
          !this.panel.hidden &&
          !(target instanceof Element && target.closest('#autoFilterPopover'))
        ) {
          this.hide();
        }
      },
      true,
    );
    requireButton('autoFilterClose').addEventListener('click', () => this.hide());
    requireButton('autoFilterCancel').addEventListener('click', () => this.hide());
    requireButton('autoFilterApply').addEventListener('click', () => {
      void this.apply();
    });
    requireButton('autoFilterClear').addEventListener('click', () => {
      void this.clearColumn();
    });
    requireButton('autoFilterSortAsc').addEventListener('click', () => {
      void this.sort(false);
    });
    requireButton('autoFilterSortDesc').addEventListener('click', () => {
      void this.sort(true);
    });
    const find = requireInput('autoFilterFind');
    find.addEventListener('input', (e) => {
      if ('isComposing' in e && e.isComposing) return;
      this.search();
    });
    find.addEventListener('compositionstart', () => {
      this.cancelRequest();
      this.setReady(false);
    });
    find.addEventListener('compositionend', () => this.search());
    requireButton('autoFilterAdvanced').addEventListener('click', () => {
      this.setAdvanced(!this.advanced);
      this.search();
      find.focus({ preventScroll: true });
    });
    requireEl('autoFilterSyntax').addEventListener('click', (event) => {
      if (!(event.target instanceof HTMLButtonElement)) return;
      find.value = event.target.textContent;
      requireEl('autoFilterSyntax').removeAttribute('open');
      this.search();
      find.focus({ preventScroll: true });
    });
    requireInput('autoFilterAll').addEventListener('change', (e: Event) => {
      const target = e.target;
      if (!(target instanceof HTMLInputElement)) return;
      if (!this.ready || target.disabled) return;
      if (!target.checked && !find.value.trim()) this.selected.clear();
      for (const item of this.visible) {
        if (target.checked) this.selected.add(selectionKey(item));
        else this.selected.delete(selectionKey(item));
      }
      this.renderOptions();
    });
    requireButton('autoFilterMore').addEventListener('click', () => {
      this.displayLimit = Math.min(this.visible.length, this.displayLimit + 200);
      this.renderOptions();
    });
    document.addEventListener(
      'keydown',
      (e: KeyboardEvent) => {
        if (this.panel.hidden || isComposing(e)) return;
        if (e.key === 'Escape') {
          e.preventDefault();
          this.hide();
        }
        if (
          e.key === 'Enter' &&
          this.panel.contains(document.activeElement) &&
          !(document.activeElement instanceof HTMLButtonElement) &&
          document.activeElement?.tagName !== 'SUMMARY'
        ) {
          e.preventDefault();
          if (this.timer !== null) this.runPending();
          else void this.apply();
        }
      },
      true,
    );
    window.addEventListener('resize', () => this.hide());
    requireEl('grid').addEventListener('scroll', () => this.hide(), { passive: true });
  }

  hide(): void {
    this.cancelRequest();
    this.panel.hidden = true;
    this.column = 0;
    this.configAtOpen = null;
    this.records = [];
    this.visible = [];
    this.lower = null;
    this.localLiteral = false;
    this.setId = '';
    this.sourceOrder = [];
    this.initialSelected = null;
    this.beforeSearch = null;
    this.selected = new Set();
    this.ready = false;
    requireEl('autoFilterOptions').replaceChildren();
  }

  private cancelRequest(): void {
    ++this.request;
    if (this.timer !== null) window.clearTimeout(this.timer);
    this.timer = null;
    this.pending?.abort();
    this.pending = null;
  }

  private current(): boolean {
    return !this.panel.hidden && this.configAtOpen !== null && this.configAtOpen === this.config &&
      this.s.sheet === this.sheet && this.s.sheetEpoch === this.epoch && this.s.workbookKey === this.workbookKey;
  }

  private setAdvanced(enabled: boolean): void {
    this.advanced = enabled;
    requireButton('autoFilterAdvanced').setAttribute('aria-pressed', String(enabled));
    const syntax = requireEl('autoFilterSyntax');
    syntax.hidden = !enabled;
    syntax.removeAttribute('open');
    const find = requireInput('autoFilterFind');
    find.placeholder = enabled ? localize('ui.autofilter.exampleQuery') : (find.dataset.plain ?? '');
  }

  private setReady(ready: boolean): void {
    this.ready = ready;
    requireButton('autoFilterApply').disabled = !ready || !this.selected.size;
    requireInput('autoFilterAll').disabled = !ready || !this.visible.length ||
      (this.truncated && this.beforeSearch !== null);
  }

  private search(): void {
    if (!this.current() || !this.initialSelected) return;
    this.cancelRequest();
    const find = requireInput('autoFilterFind');
    find.removeAttribute('aria-invalid');
    const text = find.value.trim();
    this.displayLimit = 180;
    if (!text) {
      this.visible = this.records;
      this.truncated = this.baseTruncated;
      if (this.beforeSearch) this.selected = this.beforeSearch;
      this.beforeSearch = null;
      this.renderOptions();
      return;
    }
    this.beforeSearch ??= this.selected;
    if (!this.advanced && this.localLiteral && !requiresUnicodeSearch.test(text)) {
      const lower = this.lower ??= this.records.map((item) => item.value.toLowerCase());
      const needle = text.toLowerCase();
      this.showMatches(this.records.filter((_, i) => lower[i]?.includes(needle)), false);
      return;
    }
    this.visible = [];
    this.setReady(false);
    requireEl('autoFilterOptions').replaceChildren();
    requireButton('autoFilterMore').hidden = true;
    requireEl('autoFilterSummary').textContent = localize('ui.common.searching39739fa');
    this.timer = window.setTimeout(() => this.runPending(), 220);
  }

  private runPending(): void {
    if (this.timer === null) return;
    window.clearTimeout(this.timer);
    this.timer = null;
    if (this.current()) void this.load(requireInput('autoFilterFind').value.trim());
  }

  private showMatches(items: DistinctValue[], truncated: boolean): void {
    this.visible = items;
    this.truncated = truncated;
    // Never imply that the first bounded subset represents all matches.
    this.selected = new Set(truncated ? [] : items.map(selectionKey));
    this.renderOptions();
  }

  private position(anchor: Element): void {
    const r = anchor.getBoundingClientRect();
    const width = this.panel.offsetWidth || 332;
    const height = Math.min(window.innerHeight - 14, 500);
    this.panel.style.left = `${Math.max(6, Math.min(window.innerWidth - width - 8, r.left))}px`;
    this.panel.style.top = `${Math.max(6, Math.min(window.innerHeight - height - 8, r.bottom + 4))}px`;
  }

  async open(col: number, anchor: Element): Promise<void> {
    const c = this.config;
    if (!this.s.indexReady || !c || !this.s.sheet || !this.isHeader(c.row, col)) return;
    this.hide();
    this.column = col;
    this.sheet = this.s.sheet;
    this.workbookKey = this.s.workbookKey;
    this.epoch = this.s.sheetEpoch;
    this.configAtOpen = c;
    this.displayLimit = 180;
    this.panel.hidden = false;
    this.position(anchor);
    requireEl('autoFilterTitle').textContent =
      c.table && c.names?.[col - 1] ? (c.names[col - 1] ?? '') : localize('ui.autofilter.columnFiltering', { colName: this.colName(col) });
    const find = requireInput('autoFilterFind');
    find.dataset.plain ??= find.placeholder;
    find.value = '';
    find.disabled = true;
    find.removeAttribute('aria-invalid');
    this.setAdvanced(false);
    requireButton('autoFilterAdvanced').disabled = true;
    requireInput('autoFilterAll').checked = false;
    requireInput('autoFilterAll').indeterminate = false;
    requireEl('autoFilterSummary').textContent = localize('ui.autofilter.readingColumnOptions');
    this.setReady(false);
    requireButton('autoFilterMore').hidden = true;
    await this.load('');
  }

  private async load(text: string): Promise<void> {
    const c = this.configAtOpen;
    if (!c || !this.current()) return;
    const ticket = ++this.request;
    const abort = new AbortController();
    this.pending = abort;
    try {
      const query = new URLSearchParams({
        sheet: this.sheet,
        column: String(this.column),
        headerRow: String(c.row),
        workbookKey: this.workbookKey,
      });
      if (text) query.set('q', text);
      if (text && this.setId) query.set('setId', this.setId);
      if (text && this.advanced) query.set('advanced', '1');
      const response = await this.api(
        `/api/filter/distinct?${query.toString()}`,
        { signal: abort.signal },
        decodeFilterDistinctResponse,
      );
      if (ticket !== this.request || abort.signal.aborted || !this.current()) return;
      this.pending = null;
      if (text && response.indices && response.setId === this.setId && this.setId) {
        const hits = new Set(response.indices.map((i) => this.sourceOrder[i]));
        if (hits.has(undefined) || hits.size !== response.indices.length) {
          throw new Error(localize('ui.autofilter.partial'));
        }
        this.showMatches(this.records.filter((item) => hits.has(item)), false);
        return;
      }
      const collator = new Intl.Collator(interfaceLocale(), { numeric: true });
      const sorted = [...(response.values ?? [])].sort((a, b) => collator.compare(a.value, b.value));
      if (text) {
        this.showMatches(sorted, response.truncated);
        return;
      }
      this.records = this.visible = sorted;
      this.sourceOrder = response.values ?? [];
      this.setId = response.setId ?? '';
      this.localLiteral = !response.truncated && sorted.every((item) => !requiresUnicodeSearch.test(item.value));
      this.baseTruncated = this.truncated = response.truncated;
      const active = c.rules.get(this.column);
      if (active?.operator === 'in' || active?.operator === 'inExact') {
        const ids = new Map(this.records.filter((item) => item.valueId).map((item) => [item.value, selectionKey(item)]));
        this.selected = new Set([
          ...(active.values ?? []).map((value) => ids.get(value) ?? '=' + value),
          ...(active.valueIds ?? []).map((id) => '#' + id),
        ]);
      } else {
        this.selected = new Set(this.records.map(selectionKey));
      }
      this.initialSelected = new Set(this.selected);
      this.renderOptions();
      requireButton('autoFilterAdvanced').disabled = false;
      requireInput('autoFilterFind').disabled = false;
      requireInput('autoFilterFind').focus({ preventScroll: true });
    } catch (err: unknown) {
      if (ticket !== this.request || abort.signal.aborted || !this.current()) return;
      this.pending = null;
      if (text) requireInput('autoFilterFind').setAttribute('aria-invalid', 'true');
      requireEl('autoFilterSummary').textContent = text ? errorMessage(err) :
        localize('ui.autofilter.readingFailed', { detail: errorMessage(err) });
      this.setReady(false);
    }
  }

  private renderOptions(): void {
    const visible = this.visible;
    const holder = requireEl('autoFilterOptions');
    const frag = document.createDocumentFragment();
    for (const item of visible.slice(0, this.displayLimit)) {
      const line = document.createElement('label');
      line.className = 'auto-filter-item';
      const check = document.createElement('input');
      check.type = 'checkbox';
      check.checked = this.selected.has(selectionKey(item));
      check.addEventListener('change', () => {
        if (!this.ready || !this.current()) return;
        if (check.checked) this.selected.add(selectionKey(item));
        else this.selected.delete(selectionKey(item));
        this.updateAllCheckbox();
      });
      const name = document.createElement('span');
      name.className = 'auto-filter-value';
      name.textContent = item.value === '' ? localize('ui.common.empty') : item.value;
      name.title = name.textContent;
      const count = document.createElement('span');
      count.className = 'auto-filter-count';
      count.textContent = String(item.count);
      line.append(check, name, count);
      frag.append(line);
    }
    holder.replaceChildren(frag);
    const more = requireButton('autoFilterMore');
    more.hidden = visible.length <= this.displayLimit;
    more.textContent = localize('ui.autofilter.showMoreItemsRemainingItems', { value: Math.max(0, visible.length - this.displayLimit) });
    this.updateAllCheckbox();
  }

  private updateAllCheckbox(): void {
    const rows = this.visible;
    let count = 0;
    for (const row of rows) if (this.selected.has(selectionKey(row))) count++;
    const all = requireInput('autoFilterAll');
    all.checked = rows.length > 0 && count === rows.length;
    all.indeterminate = count > 0 && count < rows.length;
    this.setReady(true);
    requireEl('autoFilterSummary').textContent = this.truncated
      ? localize('ui.autofilter.partial')
      : !rows.length ? localize('ui.searchPanel.noMatchingItemsFound')
      : localize('ui.autofilter.optionsSelected', { count: rows.length.toLocaleString(interfaceLocale()), size: this.selected.size.toLocaleString(interfaceLocale()) });
  }

  async apply(): Promise<void> {
    if (!this.config || !this.current() || !this.ready) return;
    const col = this.column;
    const active = this.config.rules.get(col);
    const exact = active?.operator === 'inExact' || (this.advanced && this.beforeSearch !== null);
    const unchanged =
      !(this.baseTruncated && this.beforeSearch !== null && !active) &&
      !(exact && active?.operator === 'in') &&
      this.initialSelected !== null &&
      this.selected.size === this.initialSelected.size &&
      [...this.selected].every((value) => this.initialSelected?.has(value));
    if (unchanged) {
      this.hide();
      return;
    }
    if (!this.selected.size) {
      this.toast(localize('ui.autofilter.selectAtLeastOneValue'), 'warning');
      return;
    }
    if (this.selected.size > 2500) {
      this.toast(localize('ui.autofilter.ifThereMoreThanSelected'), 'warning');
      return;
    }
    const full =
      !this.baseTruncated &&
      this.selected.size === this.records.length &&
      this.records.every((item) => this.selected.has(selectionKey(item)));
    const draft = { ...this.config, rules: new Map(this.config.rules) };
    if (full) {
      draft.rules.delete(col);
    } else {
      const values: string[] = [];
      const valueIds: string[] = [];
      for (const key of this.selected) {
        (key.startsWith('#') ? valueIds : values).push(key.slice(1));
      }
      draft.rules.set(col, {
        column: col, operator: exact ? 'inExact' : 'in',
        ...(values.length ? { values } : {}),
        ...(valueIds.length ? { valueIds } : {}),
      });
    }
    this.hide();
    await this.onApply({ draft, changedColumn: col, recoverable: Boolean(queryInput('autoFilterRecoverable')?.checked) });
  }

  async clearColumn(): Promise<void> {
    if (!this.config || !this.current()) return;
    const draft = { ...this.config, rules: new Map(this.config.rules) };
    const col = this.column;
    draft.rules.delete(col);
    this.hide();
    await this.onApply({ draft, changedColumn: col, recoverable: Boolean(queryInput('autoFilterRecoverable')?.checked) });
  }

  async sort(descending: boolean): Promise<void> {
    if (!this.config || !this.current()) return;
    const draft = { ...this.config, sortColumn: this.column, descending };
    this.hide();
    await this.onApply({
      draft,
      replaceSort: true,
      preserveRules: true,
      recoverable: Boolean(queryInput('autoFilterRecoverable')?.checked),
    });
  }
}
