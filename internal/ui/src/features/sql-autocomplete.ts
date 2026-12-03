/**
 * Context-aware SQL autocomplete engine and floating listbox controller.
 * Suggests keywords, functions, workbook sheets/tables, columns, and
 * alias-qualified (`alias.column`) completions parsed from the active query.
 */
import { t } from '../core/i18n.ts';
import {
  parseTableAliases,
  quoteIdentifier,
  tokenizeSQL,
  unquoteIdentifier,
} from './sql-highlight.ts';

export interface SQLSchemaColumn {
  readonly position: number;
  readonly code: string;
  readonly name: string;
  readonly duplicate?: boolean;
  readonly type?: string;
}

export interface SQLSchemaSheet {
  readonly name: string;
  readonly rows?: number;
  readonly columns?: number;
  readonly indexed?: boolean;
}

export type SQLCompletionKind = 'column' | 'table' | 'function' | 'keyword';

export interface SQLCompletionItem {
  readonly kind: SQLCompletionKind;
  readonly label: string;
  readonly insertText: string;
  readonly detail: string;
  readonly cursorOffset?: number;
  readonly score: number;
}

export interface SQLCompletionContext {
  readonly activeSheet: string;
  readonly sheets: readonly SQLSchemaSheet[];
  readonly columnsBySheet: ReadonlyMap<string, readonly SQLSchemaColumn[]>;
  readonly isLive: boolean;
}

export interface SQLCompletionResult {
  readonly replaceStart: number;
  readonly replaceEnd: number;
  readonly items: readonly SQLCompletionItem[];
}

export const AUTOCOMPLETE_FUNCTIONS: readonly string[] = [
  'COUNT',
  'SUM',
  'AVG',
  'MIN',
  'MAX',
];

const FUNCTION_SNIPPETS: readonly {
  readonly label: string;
  readonly insertText: string;
  readonly cursorOffset?: number;
}[] = [
  { label: 'COUNT(*)', insertText: 'COUNT(*)' },
  { label: 'COUNT(DISTINCT )', insertText: 'COUNT(DISTINCT )', cursorOffset: -1 },
];

export const AUTOCOMPLETE_KEYWORDS: readonly string[] = [
  'ALL',
  'AND',
  'AS',
  'ASC',
  'BETWEEN',
  'BY',
  'DELETE',
  'DESC',
  'DESCRIBE',
  'DISTINCT',
  'FALSE',
  'FROM',
  'GROUP',
  'HAVING',
  'IN',
  'INNER',
  'INSERT',
  'INTO',
  'IS',
  'JOIN',
  'LEFT',
  'LIKE',
  'LIMIT',
  'NOT',
  'NULL',
  'OFFSET',
  'ON',
  'ORDER',
  'OUTER',
  'RIGHT',
  'SELECT',
  'SET',
  'TRUE',
  'UNION',
  'UPDATE',
  'VALUES',
  'WHERE',
];

const CLAUSE_SNIPPETS: readonly string[] = [
  'GROUP BY',
  'ORDER BY',
  'LEFT JOIN',
  'RIGHT JOIN',
  'INNER JOIN',
  'UNION ALL',
  'IS NOT NULL',
  'IS NULL',
  'NOT IN',
  'NOT BETWEEN',
  'NOT LIKE',
  'SELECT DISTINCT',
];

const TABLE_PREDECESSORS = new Set<string>(['FROM', 'JOIN', 'INTO', 'UPDATE', 'DESCRIBE']);

function isInsideProtectedToken(sql: string, cursor: number): boolean {
  const tokens = tokenizeSQL(sql);
  for (const tok of tokens) {
    if (tok.start < cursor && cursor < tok.end) {
      return tok.kind === 'string' || tok.kind === 'comment';
    }
    if (tok.end === cursor) {
      if (tok.kind === 'comment') {
        if (tok.value.startsWith('--')) return true;
        if (tok.value.startsWith('/*') && (tok.value.length < 4 || !tok.value.endsWith('*/'))) {
          return true;
        }
      }
      if (tok.kind === 'string' && (tok.value.length < 2 || !tok.value.endsWith("'"))) {
        return true;
      }
    }
    if (tok.start >= cursor) break;
  }
  return false;
}

function matchScore(candidate: string, query: string): number {
  if (!query) return 10;
  const lower = candidate.toLocaleLowerCase();
  const q = query.toLocaleLowerCase();
  if (lower === q) return 100;
  if (lower.startsWith(q)) return 80 - Math.min(20, lower.length - q.length);
  const idx = lower.indexOf(q);
  if (idx > 0) return 40 - Math.min(20, idx);
  return 0;
}

function resolveSheetColumns(
  tableOrAlias: string,
  sql: string,
  context: SQLCompletionContext,
): { readonly sheet: string; readonly columns: readonly SQLSchemaColumn[] } | null {
  const lower = tableOrAlias.toLocaleLowerCase();
  const findByName = (
    name: string,
  ): { readonly sheet: string; readonly columns: readonly SQLSchemaColumn[] } | null => {
    const target = name.toLocaleLowerCase() === 'sheet' ? context.activeSheet : name;
    const exact = context.columnsBySheet.get(target);
    if (exact) return { sheet: target, columns: exact };
    const targetLower = target.toLocaleLowerCase();
    for (const [key, cols] of context.columnsBySheet) {
      if (key.toLocaleLowerCase() === targetLower) {
        return { sheet: key, columns: cols };
      }
    }
    let shortMatch: { readonly sheet: string; readonly columns: readonly SQLSchemaColumn[] } | null = null;
    for (const [key, cols] of context.columnsBySheet) {
      // Match unqualified table name against schema.table key in live DB mode when unambiguous
      const short = key.includes('.') ? (key.split('.').at(-1) ?? key) : key;
      if (short.toLocaleLowerCase() === targetLower) {
        if (shortMatch) return null;
        shortMatch = { sheet: key, columns: cols };
      }
    }
    return shortMatch;
  };

  // First check parsed aliases (e.g. FROM Ledger AS l -> l maps to Ledger)
  const refs = parseTableAliases(sql);
  for (const ref of refs) {
    if (ref.alias.toLocaleLowerCase() === lower || ref.table.toLocaleLowerCase() === lower) {
      const found = findByName(ref.table);
      if (found) return found;
    }
  }

  return findByName(tableOrAlias);
}

function localizedColType(type: string): string {
  switch (type) {
    case 'number':
      return t('ui.sql.typeNumber');
    case 'text':
      return t('ui.sql.typeText');
    case 'boolean':
      return t('ui.sql.typeBoolean');
    case 'date':
      return t('ui.sql.typeDate');
    case 'mixed':
      return t('ui.sql.typeMixed');
    default:
      return type;
  }
}

function formatColDetail(col: SQLSchemaColumn, sheetLabel?: string): string {
  const parts: string[] = [];
  if (col.code && col.code !== col.name) parts.push(col.code);
  if (col.type) parts.push(localizedColType(col.type));
  if (sheetLabel) parts.push(sheetLabel);
  return parts.join(' · ');
}

function buildColumnItems(
  columns: readonly SQLSchemaColumn[],
  query: string,
  includeVirtualRow: boolean,
  sheetLabel: string | undefined,
  categoryBonus: number,
): SQLCompletionItem[] {
  const out: SQLCompletionItem[] = [];
  const seen = new Set<string>();

  if (includeVirtualRow) {
    const score = matchScore('_row', query);
    if (score > 0) {
      seen.add('_row');
      out.push({
        kind: 'column',
        label: '_row',
        insertText: '_row',
        detail: t('ui.sql.rowVirtualCol'),
        score: score + categoryBonus - 2,
      });
    }
  }

  for (const col of columns) {
    const displayName = col.name || col.code;
    const scoreName = matchScore(displayName, query);
    const scoreCode = col.code ? matchScore(col.code, query) : 0;
    const best = Math.max(scoreName, scoreCode);
    if (best <= 0) continue;

    // Duplicate headers should insert the unambiguous column code (C1, C2...)
    const preferred = col.duplicate && col.code ? col.code : displayName;
    const key = `${preferred.toLocaleLowerCase()}|${col.code}`;
    if (seen.has(key)) continue;
    seen.add(key);

    out.push({
      kind: 'column',
      label: displayName,
      insertText: quoteIdentifier(preferred),
      detail: formatColDetail(col, sheetLabel),
      score: best + categoryBonus,
    });

    // Also allow completing by column code directly when typing C1/C2...
    if (
      col.code &&
      col.code !== preferred &&
      query &&
      col.code.toLocaleLowerCase().startsWith(query.toLocaleLowerCase())
    ) {
      const codeKey = `code|${col.code}`;
      if (!seen.has(codeKey)) {
        seen.add(codeKey);
        const typeLabel = col.type ? localizedColType(col.type) : '';
        out.push({
          kind: 'column',
          label: col.code,
          insertText: col.code,
          detail: col.name ? `${col.name}${typeLabel ? ` · ${typeLabel}` : ''}` : typeLabel,
          score: scoreCode + categoryBonus + 1,
        });
      }
    }
  }
  return out;
}

function findPreviousMeaningfulToken(
  sql: string,
  beforePos: number,
): { readonly kind: string; readonly value: string; readonly start: number; readonly end: number } | null {
  const tokens = tokenizeSQL(sql.slice(0, beforePos));
  for (let i = tokens.length - 1; i >= 0; i--) {
    const tok = tokens[i];
    if (tok && tok.kind !== 'whitespace' && tok.kind !== 'comment') {
      return tok;
    }
  }
  return null;
}

/**
 * Computes ranked autocomplete candidates at `cursor` inside `sql`.
 * Returns `null` if no popup should be shown.
 */
export function computeCompletions(
  sql: string,
  cursor: number,
  context: SQLCompletionContext,
  explicit = false,
): SQLCompletionResult | null {
  const pos = Math.max(0, Math.min(cursor, sql.length));
  if (isInsideProtectedToken(sql, pos)) return null;

  const before = sql.slice(0, pos);

  // 1. Check for qualified dot completion: alias.partial or "table".partial (supports escaped "")
  const dotMatch = /(?:(?:"((?:[^"]|"")*)")|([A-Za-z_$\u0080-\uffff][A-Za-z0-9_$\u0080-\uffff]*))\.([A-Za-z0-9_$\u0080-\uffff]*)$/.exec(
    before,
  );
  if (dotMatch) {
    const qualifier = (dotMatch[1] ?? dotMatch[2] ?? '').replaceAll('""', '"');
    const partial = dotMatch[3] ?? '';
    const replaceStart = pos - partial.length;
    const resolved = resolveSheetColumns(qualifier, sql, context);
    if (!resolved) return null;
    const items = buildColumnItems(
      resolved.columns,
      partial,
      !context.isLive,
      undefined,
      60,
    ).sort((a, b) => b.score - a.score || a.label.localeCompare(b.label));
    if (items.length === 0) return null;
    return { replaceStart, replaceEnd: pos, items: items.slice(0, 30) };
  }

  // 2. Determine current word prefix at cursor
  const wordMatch = /([A-Za-z_$\u0080-\uffff][A-Za-z0-9_$\u0080-\uffff]*)$/.exec(before);
  const query = wordMatch?.[1] ?? '';
  const replaceStart = pos - query.length;
  if (!query && !explicit) return null;

  const prevTok = findPreviousMeaningfulToken(sql, replaceStart);
  const prevUpper = prevTok?.kind === 'keyword' ? prevTok.value.toUpperCase() : '';

  const candidates: SQLCompletionItem[] = [];

  // 3. Table-position completion (after FROM, JOIN, INTO, UPDATE, DESCRIBE)
  if (TABLE_PREDECESSORS.has(prevUpper)) {
    if (context.activeSheet) {
      const sheetScore = matchScore('sheet', query);
      if (sheetScore > 0) {
        candidates.push({
          kind: 'table',
          label: 'sheet',
          insertText: 'sheet',
          detail: context.activeSheet,
          score: sheetScore + 80,
        });
      }
    }
    for (const sheet of context.sheets) {
      const score = matchScore(sheet.name, query);
      if (score <= 0) continue;
      const stats: string[] = [];
      if (sheet.rows !== undefined) stats.push(`${sheet.rows}`);
      if (sheet.columns !== undefined) stats.push(`${sheet.columns}C`);
      candidates.push({
        kind: 'table',
        label: sheet.name,
        insertText: quoteIdentifier(sheet.name),
        detail: stats.join(' × '),
        score: score + 70,
      });
    }
    const sorted = candidates
      .sort((a, b) => b.score - a.score || a.label.localeCompare(b.label))
      .slice(0, 30);
    return sorted.length ? { replaceStart, replaceEnd: pos, items: sorted } : null;
  }

  // 4. General position: columns from referenced tables (or active sheet), aliases, functions, keywords
  const refs = parseTableAliases(sql);
  const targetTables: { readonly sheet: string; readonly label?: string; readonly cols: readonly SQLSchemaColumn[] }[] = [];
  const addedSheets = new Set<string>();

  for (const ref of refs) {
    const resolved = resolveSheetColumns(ref.table, sql, context);
    if (resolved && !addedSheets.has(resolved.sheet)) {
      addedSheets.add(resolved.sheet);
      targetTables.push({
        sheet: resolved.sheet,
        label: refs.length > 1 ? ref.alias : undefined,
        cols: resolved.columns,
      });
    }
  }
  if (targetTables.length === 0 && context.activeSheet) {
    const activeCols = context.columnsBySheet.get(context.activeSheet);
    if (activeCols) {
      targetTables.push({ sheet: context.activeSheet, cols: activeCols });
    }
  }

  const colBonus = prevTok ? 55 : 20;
  for (const [idx, target] of targetTables.entries()) {
    candidates.push(
      ...buildColumnItems(
        target.cols,
        query,
        !context.isLive && idx === 0,
        target.label,
        colBonus,
      ),
    );
  }

  // Table aliases and sheet names
  const seenTables = new Set<string>();
  for (const ref of refs) {
    const score = matchScore(ref.alias, query);
    if (score > 0 && !seenTables.has(ref.alias.toLocaleLowerCase())) {
      seenTables.add(ref.alias.toLocaleLowerCase());
      candidates.push({
        kind: 'table',
        label: ref.alias,
        insertText: quoteIdentifier(ref.alias),
        detail: ref.table,
        score: score + 45,
      });
    }
  }
  for (const sheet of context.sheets) {
    if (seenTables.has(sheet.name.toLocaleLowerCase())) continue;
    const score = matchScore(sheet.name, query);
    if (score > 0) {
      seenTables.add(sheet.name.toLocaleLowerCase());
      candidates.push({
        kind: 'table',
        label: sheet.name,
        insertText: quoteIdentifier(sheet.name),
        detail: t('ui.sql.acTable'),
        score: score + 30,
      });
    }
  }

  // Functions (dialect-accurate aggregates + COUNT snippets)
  for (const fn of AUTOCOMPLETE_FUNCTIONS) {
    const score = matchScore(fn, query);
    if (score > 0) {
      candidates.push({
        kind: 'function',
        label: `${fn}()`,
        insertText: `${fn}()`,
        detail: t('ui.sql.acFunction'),
        cursorOffset: -1,
        score: score + 35,
      });
    }
  }
  for (const snippet of FUNCTION_SNIPPETS) {
    const score = matchScore(snippet.label, query);
    if (score > 0) {
      candidates.push({
        kind: 'function',
        label: snippet.label,
        insertText: snippet.insertText,
        detail: t('ui.sql.acFunction'),
        cursorOffset: snippet.cursorOffset,
        score: score + 36,
      });
    }
  }

  // Multi-word clauses & keywords
  const kwBonus = prevTok ? 25 : 65;
  for (const snippet of CLAUSE_SNIPPETS) {
    const score = matchScore(snippet, query);
    if (score > 0) {
      candidates.push({
        kind: 'keyword',
        label: snippet,
        insertText: snippet,
        detail: t('ui.sql.acKeyword'),
        score: score + kwBonus + 2,
      });
    }
  }
  for (const kw of AUTOCOMPLETE_KEYWORDS) {
    const score = matchScore(kw, query);
    if (score > 0) {
      candidates.push({
        kind: 'keyword',
        label: kw,
        insertText: kw,
        detail: t('ui.sql.acKeyword'),
        score: score + kwBonus,
      });
    }
  }

  // Deduplicate exact label + kind pairs, preserving highest score
  const unique = new Map<string, SQLCompletionItem>();
  for (const item of candidates) {
    const key = `${item.kind}:${item.label.toLocaleLowerCase()}`;
    const existing = unique.get(key);
    if (!existing || item.score > existing.score) {
      unique.set(key, item);
    }
  }

  const ranked = [...unique.values()]
    .sort((a, b) => b.score - a.score || a.label.localeCompare(b.label))
    .slice(0, 30);

  if (ranked.length === 0) return null;
  // Avoid nagging if the only match is identical to what the user already typed
  if (!explicit && ranked.length === 1 && ranked[0]?.insertText.toLocaleLowerCase() === query.toLocaleLowerCase()) {
    return null;
  }
  return { replaceStart, replaceEnd: pos, items: ranked };
}

export interface SQLAutocompleteOptions {
  readonly textarea: HTMLTextAreaElement;
  readonly popup: HTMLElement;
  readonly getContext: () => SQLCompletionContext;
  readonly onApply: () => void;
}

function badgeLabel(kind: SQLCompletionKind): string {
  switch (kind) {
    case 'column':
      return t('ui.sql.acColumn');
    case 'table':
      return t('ui.sql.acTable');
    case 'function':
      return t('ui.sql.acFunction');
    case 'keyword':
      return t('ui.sql.acKeyword');
  }
}

export class SQLAutocomplete {
  private readonly textarea: HTMLTextAreaElement;
  private readonly popup: HTMLElement;
  private readonly getContext: () => SQLCompletionContext;
  private readonly onApply: () => void;
  private current: SQLCompletionResult | null = null;
  private activeIndex = 0;

  constructor(options: SQLAutocompleteOptions) {
    this.textarea = options.textarea;
    this.popup = options.popup;
    this.getContext = options.getContext;
    this.onApply = options.onApply;

    this.popup.addEventListener('mousedown', (event) => {
      // Keep focus inside textarea when clicking a completion item.
      event.preventDefault();
      const target = event.target instanceof Element ? event.target.closest<HTMLElement>('[data-ac-index]') : null;
      if (!target) return;
      const index = Number(target.dataset.acIndex);
      if (Number.isInteger(index)) {
        this.activeIndex = index;
        this.accept();
      }
    });
  }

  isOpen(): boolean {
    return !this.popup.hidden && this.current !== null && this.current.items.length > 0;
  }

  dismiss(): void {
    this.current = null;
    this.activeIndex = 0;
    this.popup.hidden = true;
    this.popup.replaceChildren();
    this.textarea.removeAttribute('aria-activedescendant');
  }

  trigger(explicit = false): void {
    const start = this.textarea.selectionStart;
    const end = this.textarea.selectionEnd;
    if (start !== end) {
      this.dismiss();
      return;
    }
    const result = computeCompletions(this.textarea.value, start, this.getContext(), explicit);
    if (!result || result.items.length === 0) {
      this.dismiss();
      return;
    }
    this.current = result;
    this.activeIndex = 0;
    this.render();
    this.position();
  }

  handleKeyDown(event: KeyboardEvent): boolean {
    if ((event.ctrlKey || event.metaKey) && event.code === 'Space') {
      event.preventDefault();
      this.trigger(true);
      return true;
    }
    if (!this.isOpen() || !this.current) return false;

    const count = this.current.items.length;
    if (event.key === 'ArrowDown') {
      event.preventDefault();
      this.activeIndex = (this.activeIndex + 1) % count;
      this.syncActiveItem();
      return true;
    }
    if (event.key === 'ArrowUp') {
      event.preventDefault();
      this.activeIndex = (this.activeIndex - 1 + count) % count;
      this.syncActiveItem();
      return true;
    }
    if (event.key === 'Enter' || event.key === 'Tab') {
      event.preventDefault();
      this.accept();
      return true;
    }
    if (event.key === 'Escape') {
      event.preventDefault();
      event.stopPropagation();
      this.dismiss();
      return true;
    }
    return false;
  }

  accept(): boolean {
    if (!this.current) return false;
    const item = this.current.items[this.activeIndex];
    if (!item) return false;

    const { replaceStart, replaceEnd } = this.current;
    const value = this.textarea.value;
    const nextValue = value.slice(0, replaceStart) + item.insertText + value.slice(replaceEnd);
    const nextCursor = replaceStart + item.insertText.length + (item.cursorOffset ?? 0);

    this.textarea.value = nextValue;
    this.textarea.setSelectionRange(nextCursor, nextCursor);
    this.dismiss();
    this.onApply();
    return true;
  }

  private render(): void {
    if (!this.current) return;
    const fragment = document.createDocumentFragment();
    for (const [index, item] of this.current.items.entries()) {
      const option = document.createElement('div');
      option.id = `sqlAcOpt${index}`;
      option.className = index === this.activeIndex ? 'sql-ac-item is-active' : 'sql-ac-item';
      option.setAttribute('role', 'option');
      option.setAttribute('aria-selected', String(index === this.activeIndex));
      option.dataset.acIndex = String(index);

      const badge = document.createElement('span');
      badge.className = `sql-ac-badge sql-ac-${item.kind}`;
      badge.textContent = badgeLabel(item.kind);

      const label = document.createElement('span');
      label.className = 'sql-ac-label';
      label.textContent = item.label;

      const detail = document.createElement('span');
      detail.className = 'sql-ac-detail';
      detail.textContent = item.detail;

      option.append(badge, label, detail);
      option.addEventListener('mouseenter', () => {
        if (this.activeIndex !== index) {
          this.activeIndex = index;
          this.syncActiveItem();
        }
      });
      fragment.append(option);
    }
    this.popup.replaceChildren(fragment);
    this.popup.hidden = false;
    this.textarea.setAttribute('aria-activedescendant', `sqlAcOpt${this.activeIndex}`);
  }

  private syncActiveItem(): void {
    const children = this.popup.children;
    for (let i = 0; i < children.length; i++) {
      const node = children[i];
      if (!(node instanceof HTMLElement)) continue;
      const active = i === this.activeIndex;
      node.classList.toggle('is-active', active);
      node.setAttribute('aria-selected', String(active));
      if (active && typeof node.scrollIntoView === 'function') {
        node.scrollIntoView({ block: 'nearest' });
      }
    }
    this.textarea.setAttribute('aria-activedescendant', `sqlAcOpt${this.activeIndex}`);
  }

  private position(): void {
    const parent = this.popup.offsetParent;
    if (!(parent instanceof HTMLElement)) {
      this.popup.style.left = '48px';
      this.popup.style.top = '32px';
      return;
    }
    const before = this.textarea.value.slice(0, this.textarea.selectionStart);
    const lines = before.split('\n');
    const lineIndex = lines.length - 1;
    const lastLine = lines[lineIndex] ?? '';

    const style = getComputedStyle(this.textarea);
    const lineHeight = parseFloat(style.lineHeight) || 21;
    const fontSize = parseFloat(style.fontSize) || 13;
    const padTop = parseFloat(style.paddingTop) || 10;
    const padLeft = parseFloat(style.paddingLeft) || 14;

    // Approximate visual width: CJK wide chars ~1.0em, ASCII monospace ~0.61em
    let colPx = 0;
    for (const ch of lastLine) {
      colPx += ch.charCodeAt(0) > 0x7f ? fontSize : fontSize * 0.61;
    }

    const textareaRect = this.textarea.getBoundingClientRect();
    const parentRect = parent.getBoundingClientRect();
    const offsetX = textareaRect.left - parentRect.left;
    const offsetY = textareaRect.top - parentRect.top;

    const popupWidth = this.popup.offsetWidth || 280;
    const popupHeight = Math.min(210, this.popup.offsetHeight || 210);

    const rawLeft = offsetX + padLeft + colPx - this.textarea.scrollLeft;
    const rawTop = offsetY + padTop + (lineIndex + 1) * lineHeight - this.textarea.scrollTop + 4;

    const viewportW = window.innerWidth || parent.clientWidth || 800;
    const viewportH = window.innerHeight || parent.clientHeight || 600;
    const workbench = parent.closest<HTMLElement>('#sqlWorkbench');
    const boundsRect = workbench ? workbench.getBoundingClientRect() : null;
    const boundRight = boundsRect && boundsRect.width > 0 ? boundsRect.right : viewportW;
    const boundBottom = boundsRect && boundsRect.height > 0 ? boundsRect.bottom : viewportH;
    const boundTop = boundsRect && boundsRect.height > 0 ? boundsRect.top : 0;

    const availWidth = parent.clientWidth > 0 ? parent.clientWidth : Math.max(0, boundRight - parentRect.left);
    const maxLeft = Math.max(8, Math.min(availWidth, boundRight - parentRect.left) - popupWidth - 8);
    const left = Math.max(8, Math.min(rawLeft, maxLeft));

    const absTop = parentRect.top + rawTop;
    const spaceBelow = boundBottom - absTop;
    const aboveTop = rawTop - lineHeight - popupHeight - 8;
    const absAboveTop = parentRect.top + aboveTop;
    let top: number;
    if (spaceBelow < popupHeight + 8 && absAboveTop >= boundTop + 8) {
      top = aboveTop;
    } else {
      const maxTop = Math.max(8, boundBottom - parentRect.top - popupHeight - 8);
      top = Math.max(8, Math.min(rawTop, maxTop));
    }

    this.popup.style.left = `${Math.round(left)}px`;
    this.popup.style.top = `${Math.round(top)}px`;
  }
}

export { unquoteIdentifier };
