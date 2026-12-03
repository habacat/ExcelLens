/**
 * Navicat-grade SQL result grid with explicit measured column widths,
 * interactive column resizing (drag + double-click auto-fit), sticky headers
 * and `_row` gutter, distinct NULL/missing-formula badges, cell selection with
 * arrow-key navigation & Ctrl+C copy, TSV export, and instant in-page filtering.
 */
import { compareExactRationals, parseExactRational, type ExactRational } from '../core/exact-rational.ts';
import { browserClipboard } from '../core/dom.ts';
import { t } from '../core/i18n.ts';

export interface SQLRow {
  readonly kinds?: string;
  readonly uncached?: readonly number[];
  readonly values: readonly (string | null)[];
  readonly number?: number;
}

export interface SQLSelectedCell {
  readonly rowIndex: number;
  readonly colIndex: number;
  readonly columnName: string;
  readonly value: string | null;
  readonly isMissingFormula: boolean;
  readonly isRowNumber: boolean;
}

export interface SQLFilterSummary {
  readonly visible: number;
  readonly total: number;
}

export interface SQLGridRenderInput {
  readonly columns: readonly string[];
  readonly rows: readonly SQLRow[];
  readonly showRowNumber: boolean;
  readonly sortableHeaders: boolean;
}

export interface SQLResultGridOptions {
  readonly host: HTMLElement;
  readonly onLocateRow?: (rowNumber: number) => void;
  readonly onSortColumn?: (columnName: string) => void;
  readonly onSelectCell?: (cell: SQLSelectedCell | null) => void;
  readonly onCopy?: (message: string) => void;
}

const SAMPLE_ROWS = 30;
const MIN_COL_WIDTH = 52;
const MAX_COL_WIDTH = 640;
const DEFAULT_MIN_WIDTH = 76;
const DEFAULT_MAX_WIDTH = 320;
const ROW_COL_MIN_WIDTH = 58;
const ROW_COL_MAX_WIDTH = 96;

// Older responses and edit previews may omit kinds. Classify each value once
// so comparison stays transitive even for those pages.
export function isNumericCellText(value: string): boolean {
  const raw = value.trim();
  return !/^[+-]?0\d/.test(raw) && parseExactRational(raw) !== null;
}

interface SortKey {
  readonly rank: number;
  readonly text: string;
  readonly exact?: ExactRational;
}

function sortKey(value: string | null, kind?: string, missing = false): SortKey {
  if (missing) return { rank: 7, text: '' };
  if (value === null) return { rank: 6, text: '' };
  if (kind === 'n' || kind === 'a' || (kind === undefined && !/^[+-]?0\d/.test(value.trim()))) {
    let raw = value;
    if (kind === 'a') {
      raw = raw.trim().replaceAll(',', '');
      if (raw.startsWith('(') && raw.endsWith(')')) raw = '-' + raw.slice(1, -1).trim();
    }
    const exact = parseExactRational(raw);
    if (exact) return { rank: 0, text: '', exact };
  }
  if (kind === 'b') {
    return { rank: 1, text: value === '1' || value.toLowerCase() === 'true' ? '1' : '0' };
  }
  switch (kind) {
    case 'd': return { rank: 2, text: value };
    case 'e': return { rank: 4, text: value };
    case 'x': return { rank: 5, text: value };
    default: return { rank: 3, text: value };
  }
}

const textOrder = new Intl.Collator(undefined, { sensitivity: 'base' });

function compareKeys(a: SortKey, b: SortKey): number {
  if (a.rank !== b.rank) return a.rank - b.rank;
  if (a.exact && b.exact) return compareExactRationals(a.exact, b.exact);
  if (a.text === b.text) return 0;
  return textOrder.compare(a.text, b.text) || (a.text < b.text ? -1 : 1);
}

export function compareSQLCellValues(a: string | null, b: string | null, dir: 'asc' | 'desc', kindA?: string, kindB?: string): number {
  const cmp = compareKeys(sortKey(a, kindA), sortKey(b, kindB));
  return dir === 'asc' ? cmp : -cmp;
}

function hasTextSelection(): boolean {
  const win: Partial<Window> = window;
  if (typeof win.getSelection !== 'function') return false;
  return Boolean(win.getSelection()?.toString());
}

export function estimateTextWidth(text: string): number {
  let width = 0;
  const limit = Math.min(text.length, 64);
  for (let i = 0; i < limit; i++) {
    const code = text.charCodeAt(i);
    width += code > 0x7f ? 13.5 : 7.8;
  }
  return Math.ceil(width);
}

export function computeColumnWidths(
  columns: readonly string[],
  rows: readonly SQLRow[],
  showRowNumber: boolean,
): number[] {
  const widths: number[] = [];
  const sampleCount = Math.min(rows.length, SAMPLE_ROWS);

  if (showRowNumber) {
    let maxRowW = estimateTextWidth('_row') + 26;
    for (let r = 0; r < sampleCount; r++) {
      const n = rows[r]?.number;
      if (n !== undefined) {
        maxRowW = Math.max(maxRowW, estimateTextWidth(String(n)) + 26);
      }
    }
    widths.push(Math.max(ROW_COL_MIN_WIDTH, Math.min(ROW_COL_MAX_WIDTH, maxRowW)));
  }

  for (let c = 0; c < columns.length; c++) {
    const header = columns[c] ?? '';
    let maxW = estimateTextWidth(header) + 34;
    for (let r = 0; r < sampleCount; r++) {
      const row = rows[r];
      if (!row) continue;
      const val = row.values[c];
      const text = val === null || val === undefined ? 'NULL' : val;
      const measured = estimateTextWidth(text) + 26;
      if (measured > maxW) maxW = measured;
    }
    widths.push(Math.max(DEFAULT_MIN_WIDTH, Math.min(DEFAULT_MAX_WIDTH, maxW)));
  }

  return widths;
}

function sanitizeTSVCell(value: string | null | undefined): string {
  if (value === null || value === undefined) return '';
  return value.replaceAll('\r\n', ' ').replaceAll('\n', ' ').replaceAll('\r', ' ').replaceAll('\t', ' ');
}

export function formatTSV(
  columns: readonly string[],
  rows: readonly SQLRow[],
  showRowNumber: boolean,
): string {
  const header = showRowNumber ? ['_row', ...columns] : [...columns];
  const lines: string[] = [header.map(sanitizeTSVCell).join('\t')];
  for (const row of rows) {
    const cells: string[] = [];
    if (showRowNumber) {
      cells.push(row.number !== undefined ? String(row.number) : '');
    }
    for (let c = 0; c < columns.length; c++) {
      cells.push(sanitizeTSVCell(row.values[c]));
    }
    lines.push(cells.join('\t'));
  }
  return lines.join('\n');
}

export class SQLResultGrid {
  private readonly host: HTMLElement;
  private readonly onLocateRow: ((rowNumber: number) => void) | undefined;
  private readonly onSortColumn: ((columnName: string) => void) | undefined;
  private readonly onSelectCell: ((cell: SQLSelectedCell | null) => void) | undefined;
  private readonly onCopy: ((message: string) => void) | undefined;

  private columns: readonly string[] = [];
  private originalRows: readonly SQLRow[] = [];
  private rows: readonly SQLRow[] = [];
  private showRowNumber = false;
  private sortState: { readonly colIdx: number; readonly dir: 'asc' | 'desc' } | null = null;
  private filterQuery = '';
  private colElements: HTMLElement[] = [];
  private colWidths: number[] = [];
  private headerCells: HTMLElement[] = [];
  private localSortButtons: (HTMLButtonElement | undefined)[] = [];
  private localSortIndicators: (HTMLElement | undefined)[] = [];
  private tbodyEl: HTMLElement | null = null;
  private rowElements: HTMLElement[] = [];
  private rowSearchTexts: string[] = [];
  private tableEl: HTMLElement | null = null;
  private filterEmptyEl: HTMLElement | null = null;
  private selected: SQLSelectedCell | null = null;
  private selectedTd: HTMLElement | null = null;
  private selectedTr: HTMLElement | null = null;

  private readonly onKeyDown: (event: KeyboardEvent) => void;
  private activeResizeCleanup: (() => void) | null = null;

  constructor(options: SQLResultGridOptions) {
    this.host = options.host;
    this.onLocateRow = options.onLocateRow;
    this.onSortColumn = options.onSortColumn;
    this.onSelectCell = options.onSelectCell;
    this.onCopy = options.onCopy;

    this.onKeyDown = (event: KeyboardEvent): void => {
      this.handleGridKeyDown(event);
    };
    this.host.addEventListener('keydown', this.onKeyDown);
  }

  renderEmpty(message: string): void {
    this.clearState();
    const empty = document.createElement('div');
    empty.className = 'sql-results-empty';
    empty.textContent = message;
    this.host.replaceChildren(empty);
  }

  clear(): void {
    this.clearState();
    this.host.replaceChildren();
  }

  render(input: SQLGridRenderInput): void {
    this.clearState();
    this.columns = input.columns;
    this.originalRows = input.rows;
    this.rows = input.rows;
    this.showRowNumber = input.showRowNumber;

    if (input.rows.length === 0) {
      this.renderEmpty(t('ui.sql.empty'));
      return;
    }

    const displayHeaders = input.showRowNumber ? ['_row', ...input.columns] : [...input.columns];
    const widths = computeColumnWidths(input.columns, input.rows, input.showRowNumber);
    this.colWidths = widths;

    const table = document.createElement('table');
    table.className = 'sql-result-table';
    this.tableEl = table;

    const colgroup = document.createElement('colgroup');
    const colElements: HTMLElement[] = [];
    for (const width of widths) {
      const col = document.createElement('col');
      col.style.width = `${width}px`;
      colgroup.append(col);
      colElements.push(col);
    }
    this.colElements = colElements;
    table.append(colgroup);
    this.syncTableWidth();

    const thead = document.createElement('thead');
    const headRow = document.createElement('tr');
    const headerCells: HTMLElement[] = [];
    const localSortButtons: (HTMLButtonElement | undefined)[] = [];
    const localSortIndicators: (HTMLElement | undefined)[] = [];

    for (const [colIdx, name] of displayHeaders.entries()) {
      const th = document.createElement('th');
      th.scope = 'col';
      if (input.showRowNumber && colIdx === 0) {
        th.className = 'is-row-col';
      }

      const content = document.createElement('div');
      content.className = 'sql-th-inner';

      if (input.sortableHeaders && (!input.showRowNumber || colIdx > 0)) {
        const sortBtn = document.createElement('button');
        sortBtn.type = 'button';
        sortBtn.className = 'sql-th-sort';
        sortBtn.textContent = name;
        sortBtn.title = t('ui.sql.sortColumn', { name });
        sortBtn.addEventListener('click', () => {
          this.onSortColumn?.(name);
        });
        content.append(sortBtn);
        localSortButtons.push(undefined);
        localSortIndicators.push(undefined);
      } else if (!input.sortableHeaders) {
        th.setAttribute('aria-sort', 'none');
        const sortBtn = document.createElement('button');
        sortBtn.type = 'button';
        sortBtn.className = 'sql-th-local-sort';
        sortBtn.title = t('ui.sql.sortColumn', { name });

        const label = document.createElement('span');
        label.className = 'sql-th-label';
        label.textContent = name;

        const ind = document.createElement('span');
        ind.className = 'sql-th-sort-ind';
        ind.setAttribute('aria-hidden', 'true');

        sortBtn.append(label, ind);
        sortBtn.addEventListener('click', () => {
          this.toggleLocalSort(colIdx);
        });
        content.append(sortBtn);
        localSortButtons.push(sortBtn);
        localSortIndicators.push(ind);
      } else {
        const label = document.createElement('span');
        label.className = 'sql-th-label';
        label.textContent = name;
        label.title = name;
        content.append(label);
        localSortButtons.push(undefined);
        localSortIndicators.push(undefined);
      }

      const resizer = document.createElement('span');
      resizer.className = 'sql-col-resizer';
      resizer.title = t('ui.sql.autoFitColumn');
      resizer.setAttribute('aria-hidden', 'true');
      resizer.addEventListener('pointerdown', (event) => {
        this.startResize(event, colIdx, th);
      });
      resizer.addEventListener('dblclick', (event) => {
        event.stopPropagation();
        this.autoFitColumn(colIdx);
      });

      th.append(content, resizer);
      headRow.append(th);
      headerCells.push(th);
    }
    this.headerCells = headerCells;
    this.localSortButtons = localSortButtons;
    this.localSortIndicators = localSortIndicators;

    thead.append(headRow);
    table.append(thead);

    const tbody = document.createElement('tbody');
    tbody.addEventListener('click', (event) => {
      const target = event.target instanceof Element ? event.target : null;
      if (!target) return;
      const jumpBtn = target.closest<HTMLButtonElement>('.sql-row-jump');
      if (jumpBtn && tbody.contains(jumpBtn)) {
        const rowNum = Number(jumpBtn.dataset.rowNumber);
        if (Number.isFinite(rowNum)) {
          this.onLocateRow?.(rowNum);
        }
        return;
      }
      const td = target.closest<HTMLElement>('td');
      if (!td || !tbody.contains(td)) return;
      const tr = td.closest<HTMLElement>('tr');
      if (!tr) return;
      const rowIdx = Number(tr.dataset.rowIndex);
      const colIdx = Number(td.dataset.colIndex);
      if (Number.isInteger(rowIdx) && Number.isInteger(colIdx)) {
        this.selectCell(rowIdx, colIdx, tr, td);
      }
    });
    this.tbodyEl = tbody;
    this.renderBodyRows();
    table.append(tbody);

    const filterEmpty = document.createElement('div');
    filterEmpty.className = 'sql-results-empty';
    filterEmpty.textContent = t('ui.sql.noFilterMatch');
    filterEmpty.hidden = true;
    this.filterEmptyEl = filterEmpty;

    this.host.replaceChildren(table, filterEmpty);
  }

  private renderBodyRows(): void {
    const tbody = this.tbodyEl;
    if (!tbody) return;
    const frag = document.createDocumentFragment();
    const rowElements: HTMLElement[] = [];
    const rowSearchTexts: string[] = [];

    for (const [rowIdx, row] of this.rows.entries()) {
      const tr = document.createElement('tr');
      tr.dataset.rowIndex = String(rowIdx);
      const searchParts: string[] = [];

      let displayCol = 0;
      if (this.showRowNumber) {
        const td = document.createElement('td');
        td.className = 'is-row-col';
        td.dataset.colIndex = '0';
        const rowNum = row.number;
        if (rowNum !== undefined) {
          searchParts.push(String(rowNum));
          const btn = document.createElement('button');
          btn.type = 'button';
          btn.className = 'sql-row-jump';
          btn.dataset.rowNumber = String(rowNum);
          btn.textContent = String(rowNum);
          btn.title = t('ui.sql.jumpRow', { row: rowNum });
          td.append(btn);
        }
        tr.append(td);
        displayCol = 1;
      }

      for (let c = 0; c < this.columns.length; c++) {
        const td = document.createElement('td');
        const cellDisplayCol = displayCol + c;
        td.dataset.colIndex = String(cellDisplayCol);
        const val = row.values[c] ?? null;
        const missing = Boolean(row.uncached?.includes(c));

        if (missing) {
          td.className = 'sql-missing';
          const pill = document.createElement('span');
          pill.className = 'sql-missing-pill';
          pill.textContent = t('ui.sql.missing');
          td.append(pill);
          searchParts.push(t('ui.sql.missing'));
        } else if (val === null) {
          td.className = 'sql-null';
          td.dataset.null = 'true';
          const pill = document.createElement('span');
          pill.className = 'sql-null-pill';
          pill.textContent = 'NULL';
          td.append(pill);
          searchParts.push('null');
        } else {
          td.textContent = val;
          if (row.kinds ? row.kinds[c] === 'n' || row.kinds[c] === 'a' : val && isNumericCellText(val)) {
            td.className = 'is-numeric';
          }
          searchParts.push(val);
        }

        tr.append(td);
      }

      frag.append(tr);
      rowElements.push(tr);
      rowSearchTexts.push(searchParts.join('\u0000').toLocaleLowerCase());
    }

    tbody.replaceChildren(frag);
    this.rowElements = rowElements;
    this.rowSearchTexts = rowSearchTexts;
  }

  private toggleLocalSort(colIdx: number): void {
    if (this.originalRows.length === 0) return;
    if (this.sortState?.colIdx !== colIdx) {
      this.sortState = { colIdx, dir: 'asc' };
    } else if (this.sortState.dir === 'asc') {
      this.sortState = { colIdx, dir: 'desc' };
    } else {
      this.sortState = null;
    }

    if (!this.sortState) {
      this.rows = this.originalRows;
    } else {
      const { dir } = this.sortState;
      const isRowCol = this.showRowNumber && colIdx === 0;
      const dataCol = this.showRowNumber ? colIdx - 1 : colIdx;
      const keyed = this.originalRows.map((row, origIdx) => {
        const missing = !isRowCol && Boolean(row.uncached?.includes(dataCol));
        const value = isRowCol ? row.number?.toString() ?? null : row.values[dataCol] ?? null;
        const kind = isRowCol ? 'n' : row.kinds?.[dataCol];
        return { row, origIdx, key: sortKey(value, kind, missing) };
      });
      const sign = dir === 'asc' ? 1 : -1;
      keyed.sort((a, b) => sign * compareKeys(a.key, b.key) || a.origIdx - b.origIdx);
      this.rows = keyed.map((entry) => entry.row);
    }

    this.clearSelection();
    this.renderBodyRows();
    this.syncSortIndicators();
    if (this.filterQuery) {
      this.applyFilter(this.filterQuery);
    }
  }

  private syncSortIndicators(): void {
    for (let i = 0; i < this.headerCells.length; i++) {
      const th = this.headerCells[i];
      const btn = this.localSortButtons[i];
      const ind = this.localSortIndicators[i];
      const active = this.sortState?.colIdx === i ? this.sortState.dir : null;
      if (th && btn) {
        th.setAttribute('aria-sort', active === 'asc' ? 'ascending' : active === 'desc' ? 'descending' : 'none');
        btn.classList.toggle('is-sorted', active !== null);
      }
      if (ind) {
        ind.textContent = active === 'asc' ? '▲' : active === 'desc' ? '▼' : '';
      }
    }
  }

  applyFilter(query: string): SQLFilterSummary {
    this.filterQuery = query;
    const total = this.rowElements.length;
    if (total === 0) return { visible: 0, total: 0 };
    const needle = query.trim().toLocaleLowerCase();
    let visible = 0;
    for (let i = 0; i < total; i++) {
      const tr = this.rowElements[i];
      const text = this.rowSearchTexts[i] ?? '';
      if (!tr) continue;
      const matched = !needle || text.includes(needle);
      tr.hidden = !matched;
      if (matched) visible++;
    }
    if (this.filterEmptyEl) {
      this.filterEmptyEl.hidden = visible > 0;
    }
    if (this.selectedTr?.hidden) {
      this.clearSelection();
    }
    return { visible, total };
  }

  getSelectedCell(): SQLSelectedCell | null {
    return this.selected;
  }

  clearSelection(): void {
    this.selectedTd?.classList.remove('is-selected');
    this.selectedTr?.classList.remove('is-active-row');
    this.selected = null;
    this.selectedTd = null;
    this.selectedTr = null;
    this.onSelectCell?.(null);
  }

  getRowCount(): number {
    return this.rows.length;
  }

  getColumnCount(): number {
    return this.columns.length;
  }

  private visibleRows(): readonly SQLRow[] {
    if (this.rowElements.length !== this.rows.length) return this.rows;
    const out: SQLRow[] = [];
    for (let i = 0; i < this.rows.length; i++) {
      const row = this.rows[i];
      if (row && !this.rowElements[i]?.hidden) {
        out.push(row);
      }
    }
    return out;
  }

  toTSV(): string {
    return formatTSV(this.columns, this.visibleRows(), this.showRowNumber);
  }

  async copyTableTSV(): Promise<boolean> {
    const rows = this.visibleRows();
    if (rows.length === 0) return false;
    const tsv = formatTSV(this.columns, rows, this.showRowNumber);
    const ok = await writeClipboard(tsv);
    if (ok) {
      this.onCopy?.(t('ui.sql.copiedTsv', { rows: rows.length }));
    }
    return ok;
  }

  async copySelectedValue(): Promise<boolean> {
    if (!this.selected) return false;
    const text = this.selected.isMissingFormula
      ? t('ui.sql.missing')
      : (this.selected.value ?? '');
    const ok = await writeClipboard(text);
    if (ok) {
      this.onCopy?.(t('ui.sql.copied'));
    }
    return ok;
  }

  dispose(): void {
    this.activeResizeCleanup?.();
    this.activeResizeCleanup = null;
    this.host.removeEventListener('keydown', this.onKeyDown);
  }

  private clearState(): void {
    this.activeResizeCleanup?.();
    this.activeResizeCleanup = null;
    this.columns = [];
    this.originalRows = [];
    this.rows = [];
    this.showRowNumber = false;
    this.sortState = null;
    this.filterQuery = '';
    this.colElements = [];
    this.colWidths = [];
    this.headerCells = [];
    this.localSortButtons = [];
    this.localSortIndicators = [];
    this.tbodyEl = null;
    this.rowElements = [];
    this.rowSearchTexts = [];
    this.tableEl = null;
    this.filterEmptyEl = null;
    this.selected = null;
    this.selectedTd = null;
    this.selectedTr = null;
    this.onSelectCell?.(null);
  }

  private syncTableWidth(): void {
    if (!this.tableEl) return;
    const total = this.colWidths.reduce((sum, w) => sum + w, 0);
    this.tableEl.style.width = `${total}px`;
  }

  private selectCell(rowIdx: number, displayCol: number, tr: HTMLElement, td: HTMLElement): void {
    this.selectedTd?.classList.remove('is-selected');
    this.selectedTr?.classList.remove('is-active-row');

    tr.classList.add('is-active-row');
    td.classList.add('is-selected');
    this.selectedTr = tr;
    this.selectedTd = td;

    const row = this.rows[rowIdx];
    const isRowNumber = this.showRowNumber && displayCol === 0;
    const dataCol = this.showRowNumber ? displayCol - 1 : displayCol;
    const columnName = isRowNumber ? '_row' : (this.columns[dataCol] ?? '');
    const value = isRowNumber
      ? row?.number !== undefined
        ? String(row.number)
        : null
      : (row?.values[dataCol] ?? null);
    const isMissingFormula = !isRowNumber && Boolean(row?.uncached?.includes(dataCol));

    this.selected = {
      rowIndex: rowIdx,
      colIndex: displayCol,
      columnName,
      value,
      isMissingFormula,
      isRowNumber,
    };
    this.onSelectCell?.(this.selected);
  }

  private handleGridKeyDown(event: KeyboardEvent): void {
    if ((event.ctrlKey || event.metaKey) && event.key.toLowerCase() === 'c' && this.selected) {
      if (hasTextSelection()) return;
      event.preventDefault();
      void this.copySelectedValue();
      return;
    }
    if (!this.selected || this.rowElements.length === 0) return;

    const maxCol = (this.showRowNumber ? 1 : 0) + this.columns.length - 1;
    let nextRow = this.selected.rowIndex;
    let nextCol = this.selected.colIndex;

    if (event.key === 'ArrowRight') {
      nextCol = Math.min(maxCol, nextCol + 1);
    } else if (event.key === 'ArrowLeft') {
      nextCol = Math.max(0, nextCol - 1);
    } else if (event.key === 'ArrowDown') {
      nextRow = this.findVisibleRow(nextRow + 1, 1);
    } else if (event.key === 'ArrowUp') {
      nextRow = this.findVisibleRow(nextRow - 1, -1);
    } else {
      return;
    }

    event.preventDefault();
    const tr = this.rowElements[nextRow];
    const td = tr?.children[nextCol];
    if (tr && td instanceof HTMLElement) {
      this.selectCell(nextRow, nextCol, tr, td);
      if (typeof td.scrollIntoView === 'function') {
        td.scrollIntoView({ block: 'nearest', inline: 'nearest' });
      }
    }
  }

  private findVisibleRow(start: number, step: 1 | -1): number {
    let idx = start;
    while (idx >= 0 && idx < this.rowElements.length) {
      if (!this.rowElements[idx]?.hidden) return idx;
      idx += step;
    }
    return this.selected?.rowIndex ?? 0;
  }

  private startResize(event: PointerEvent, colIdx: number, th: HTMLElement): void {
    event.preventDefault();
    event.stopPropagation();
    const colEl = this.colElements[colIdx];
    const measured = th.getBoundingClientRect().width;
    const startWidth = measured > 0 ? measured : this.colWidths[colIdx];
    if (!colEl || startWidth === undefined) return;

    this.activeResizeCleanup?.();
    const startX = event.clientX;
    let latestClientX = startX;
    let rafId: number | null = null;
    document.body.classList.add('sql-is-resizing-col');

    const applyWidth = (): void => {
      rafId = null;
      const nextWidth = Math.max(
        MIN_COL_WIDTH,
        Math.min(MAX_COL_WIDTH, Math.round(startWidth + (latestClientX - startX))),
      );
      if (this.colWidths[colIdx] === nextWidth) return;
      this.colWidths[colIdx] = nextWidth;
      colEl.style.width = `${nextWidth}px`;
      this.syncTableWidth();
    };

    const onMove = (moveEvent: PointerEvent): void => {
      latestClientX = moveEvent.clientX;
      if (rafId !== null) return;
      if (typeof requestAnimationFrame === 'function') {
        rafId = requestAnimationFrame(applyWidth);
      } else {
        applyWidth();
      }
    };

    const finish = (commit: boolean): void => {
      const hadPending = rafId !== null;
      if (rafId !== null) {
        if (typeof cancelAnimationFrame === 'function') {
          cancelAnimationFrame(rafId);
        }
        rafId = null;
      }
      if (commit && hadPending) {
        applyWidth();
      }
      document.body.classList.remove('sql-is-resizing-col');
      window.removeEventListener('pointermove', onMove);
      window.removeEventListener('pointerup', onPointerUp);
      window.removeEventListener('pointercancel', onPointerCancel);
      window.removeEventListener('blur', onPointerCancel);
      if (this.activeResizeCleanup === cleanup) {
        this.activeResizeCleanup = null;
      }
    };

    const onPointerUp = (): void => finish(true);
    const onPointerCancel = (): void => finish(false);
    const cleanup = (): void => finish(false);

    this.activeResizeCleanup = cleanup;
    window.addEventListener('pointermove', onMove);
    window.addEventListener('pointerup', onPointerUp);
    window.addEventListener('pointercancel', onPointerCancel);
    window.addEventListener('blur', onPointerCancel);
  }

  private autoFitColumn(colIdx: number): void {
    const colEl = this.colElements[colIdx];
    if (!colEl) return;

    const isRowCol = this.showRowNumber && colIdx === 0;
    const dataCol = this.showRowNumber ? colIdx - 1 : colIdx;
    const headerName = isRowCol ? '_row' : (this.columns[dataCol] ?? '');
    let maxW = estimateTextWidth(headerName) + 34;

    for (const row of this.rows) {
      const text = isRowCol
        ? String(row.number ?? '')
        : (row.values[dataCol] ?? 'NULL');
      const w = estimateTextWidth(text) + 26;
      if (w > maxW) maxW = w;
    }

    const fitted = Math.max(64, Math.min(540, maxW));
    this.colWidths[colIdx] = fitted;
    colEl.style.width = `${fitted}px`;
    this.syncTableWidth();
  }
}

async function writeClipboard(text: string): Promise<boolean> {
  const clip = browserClipboard();
  if (!clip) return false;
  try {
    await clip.writeText(text);
    return true;
  } catch {
    return false;
  }
}
