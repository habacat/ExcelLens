/**
 * SQL code editor pane: textarea, synchronized syntax-highlight overlay
 * (rAF-coalesced on typing), line-number gutter with active & error lines,
 * keyboard shortcuts, autocomplete host, example SQL generator, and splitters.
 */
import { requireButton, requireEl, requireTextArea } from '../core/dom.ts';
import { t } from '../core/i18n.ts';
import { SQLAutocomplete, type SQLCompletionContext } from './sql-autocomplete.ts';
import {
  cursorLineColumn,
  extractActiveStatement,
  formatSQL,
  indentLines,
  toggleCommentLines,
} from './sql-format.ts';
import { quoteAlways, quoteIdentifier, renderHighlightedSQL } from './sql-highlight.ts';
import { DEFAULT_QUERY } from './sql-types.ts';

export interface ExampleSQLInput {
  readonly kind: string;
  readonly firstColumnName: string;
  readonly otherTableName: string;
  readonly isLive: boolean;
}

export function buildExampleSQL(input: ExampleSQLInput): string | undefined {
  const col = input.isLive
    ? quoteAlways(input.firstColumnName)
    : quoteIdentifier(input.firstColumnName);
  const other = quoteIdentifier(input.otherTableName);

  const examples: Readonly<Record<string, string>> = {
    select: DEFAULT_QUERY,
    describe: 'DESCRIBE sheet',
    filter: `SELECT *\nFROM sheet\nWHERE ${col} IS NOT NULL\nORDER BY ${col}\nLIMIT 500`,
    group: `SELECT ${col}, COUNT(*) AS n\nFROM sheet\nGROUP BY ${col}\nORDER BY n DESC`,
    distinct: `SELECT DISTINCT ${col}\nFROM sheet\nORDER BY ${col}`,
    join: `SELECT l.${col}, r.${col}\nFROM sheet AS l\nINNER JOIN ${other} AS r ON l.${col} = r.${col}\nLIMIT 500`,
    leftJoin: `SELECT l.${col}, r.${col}\nFROM sheet AS l\nLEFT JOIN ${other} AS r ON l.${col} = r.${col}\nLIMIT 500`,
    rightJoin: `SELECT l.${col}, r.${col}\nFROM sheet AS l\nRIGHT JOIN ${other} AS r ON l.${col} = r.${col}\nLIMIT 500`,
    union: `SELECT ${col}\nFROM sheet\nUNION ALL\nSELECT ${col}\nFROM ${other}`,
    update: "UPDATE sheet\nSET C1 = 'sample'\nWHERE _row = 2",
    insert: "INSERT INTO sheet (C1)\nVALUES ('sample')",
    delete: 'DELETE FROM sheet\nWHERE _row = 2',
  };
  return examples[input.kind];
}

export interface SQLEditorPaneOptions {
  readonly getCompletionContext: () => SQLCompletionContext;
  readonly getErrorLine: () => number | null;
  readonly isBusy: () => boolean;
  readonly isSidebarCollapsed: () => boolean;
  readonly onChange: () => void;
  readonly onRun: (selectedOnly: boolean) => void;
}

export class SQLEditorPane {
  private readonly root = requireEl('sqlWorkbench');
  private readonly editor = requireTextArea('sqlInput');
  private readonly highlightLayer = requireEl('sqlHighlightLayer');
  private readonly lineNumbers = requireEl('sqlLineNumbers');
  private readonly autocomplete: SQLAutocomplete;
  private readonly opts: SQLEditorPaneOptions;

  private activeLineCount = 0;
  private activeCursorLine = 1;
  private highlightRafId: number | null = null;
  private resizeCleanup: (() => void) | null = null;

  constructor(opts: SQLEditorPaneOptions) {
    this.opts = opts;

    this.autocomplete = new SQLAutocomplete({
      textarea: this.editor,
      popup: requireEl('sqlAutocomplete'),
      getContext: () => this.opts.getCompletionContext(),
      onApply: () => {
        this.notifyChanged(true);
        this.editor.focus();
      },
    });

    this.bindEditor();
    this.bindWorkbenchSplitters();
  }

  get value(): string {
    return this.editor.value;
  }

  get selectionStart(): number {
    return this.editor.selectionStart;
  }

  get selectionEnd(): number {
    return this.editor.selectionEnd;
  }

  hasSelection(): boolean {
    return Math.abs(this.editor.selectionEnd - this.editor.selectionStart) > 0;
  }

  setReadOnly(readOnly: boolean): void {
    this.editor.readOnly = readOnly;
  }

  focus(): void {
    this.editor.focus();
  }

  isAutocompleteOpen(): boolean {
    return this.autocomplete.isOpen();
  }

  dismissAutocomplete(): void {
    this.autocomplete.dismiss();
  }

  restoreSQL(sql: string): void {
    this.editor.value = sql;
    this.syncHighlight();
    this.updateCursorStatus();
  }

  setEditorSQL(sql: string): void {
    this.editor.value = sql;
    this.editor.setSelectionRange(sql.length, sql.length);
    this.notifyChanged(true);
  }

  applyEditorEdit(value: string, start: number, end: number): void {
    this.editor.value = value;
    this.editor.setSelectionRange(start, end);
    this.notifyChanged(true);
  }

  formatCurrentSQL(): void {
    const formatted = formatSQL(this.editor.value);
    if (!formatted || formatted === this.editor.value) return;
    this.setEditorSQL(formatted);
    this.editor.focus();
  }

  insertAtCursor(text: string): void {
    const start = this.editor.selectionStart;
    const end = this.editor.selectionEnd;
    const value = this.editor.value;
    const beforeChar = start > 0 ? (value[start - 1] ?? '') : '';
    const needLeadSpace =
      beforeChar !== '' &&
      !/[\s(.,=<>+\-/*]/.test(beforeChar) &&
      !text.startsWith(' ') &&
      !text.startsWith('.');
    const insertion = needLeadSpace ? ` ${text}` : text;
    const nextValue = value.slice(0, start) + insertion + value.slice(end);
    const nextPos = start + insertion.length;
    this.applyEditorEdit(nextValue, nextPos, nextPos);
    this.editor.focus();
  }

  jumpToLocation(line: number, charIndex: number): void {
    const idx = Math.max(0, Math.min(this.editor.value.length, charIndex));
    this.editor.focus();
    this.editor.setSelectionRange(idx, idx);
    const targetTop = Math.max(0, (line - 2) * 21);
    this.editor.scrollTop = targetTop;
    this.highlightLayer.scrollTop = targetTop;
    this.lineNumbers.scrollTop = targetTop;
    this.updateCursorStatus();
  }

  releaseHighlight(): void {
    this.cancelHighlightFrame();
    this.highlightLayer.replaceChildren();
  }

  restoreHighlight(): void {
    this.syncHighlight();
  }

  clear(): void {
    this.cancelHighlightFrame();
    this.resizeCleanup?.();
    this.resizeCleanup = null;
    this.autocomplete.dismiss();
    this.editor.value = '';
    this.activeLineCount = 0;
    this.activeCursorLine = 1;
    this.lineNumbers.replaceChildren();
    this.highlightLayer.replaceChildren();
  }

  syncHighlight(): void {
    this.cancelHighlightFrame();
    const sql = this.editor.value;
    this.highlightLayer.replaceChildren(renderHighlightedSQL(sql));
    this.highlightLayer.scrollTop = this.editor.scrollTop;
    this.highlightLayer.scrollLeft = this.editor.scrollLeft;

    const lineCount = sql ? sql.split('\n').length : 1;
    const errorLine = this.opts.getErrorLine();
    if (lineCount !== this.activeLineCount) {
      this.activeLineCount = lineCount;
      const frag = document.createDocumentFragment();
      for (let i = 1; i <= lineCount; i++) {
        const div = document.createElement('div');
        div.className = 'sql-ln';
        if (i === this.activeCursorLine) div.classList.add('is-current');
        if (i === errorLine) div.classList.add('is-error');
        div.textContent = String(i);
        frag.append(div);
      }
      this.lineNumbers.replaceChildren(frag);
    } else {
      this.applyErrorLineClasses(errorLine);
    }
    this.lineNumbers.scrollTop = this.editor.scrollTop;
  }

  syncErrorLine(): void {
    if (this.highlightRafId !== null) {
      this.syncHighlight();
      return;
    }
    this.applyErrorLineClasses(this.opts.getErrorLine());
  }

  updateCursorStatus(): void {
    const start = this.editor.selectionStart;
    const end = this.editor.selectionEnd;
    const pos = cursorLineColumn(this.editor.value, start);
    requireEl('sqlCursorInfo').textContent = t('ui.sql.cursorPos', {
      line: pos.line,
      col: pos.column,
    });

    if (pos.line !== this.activeCursorLine) {
      const prev = this.lineNumbers.children[this.activeCursorLine - 1];
      if (prev instanceof HTMLElement) prev.classList.remove('is-current');
      this.activeCursorLine = pos.line;
      const next = this.lineNumbers.children[pos.line - 1];
      if (next instanceof HTMLElement) next.classList.add('is-current');
    }

    const selLen = Math.abs(end - start);
    const selEl = requireEl('sqlSelectionInfo');
    selEl.hidden = selLen === 0;
    if (selLen > 0) {
      selEl.textContent = t('ui.sql.selectedChars', { count: selLen });
    }
    requireButton('sqlRunSelected').disabled = selLen === 0 || this.opts.isBusy();
  }

  private notifyChanged(immediateHighlight: boolean): void {
    this.opts.onChange();
    if (immediateHighlight) {
      this.syncHighlight();
    } else {
      this.scheduleHighlight();
    }
    this.updateCursorStatus();
  }

  private scheduleHighlight(): void {
    if (this.highlightRafId !== null) return;
    if (typeof requestAnimationFrame === 'function') {
      this.highlightRafId = requestAnimationFrame(() => {
        this.highlightRafId = null;
        this.syncHighlight();
      });
    } else {
      this.syncHighlight();
    }
  }

  private cancelHighlightFrame(): void {
    if (this.highlightRafId !== null) {
      if (typeof cancelAnimationFrame === 'function') {
        cancelAnimationFrame(this.highlightRafId);
      }
      this.highlightRafId = null;
    }
  }

  private applyErrorLineClasses(errorLine: number | null): void {
    const children = this.lineNumbers.children;
    for (let i = 0; i < children.length; i++) {
      const node = children[i];
      if (node instanceof HTMLElement) {
        node.classList.toggle('is-error', errorLine !== null && i + 1 === errorLine);
      }
    }
  }

  private bindEditor(): void {
    this.editor.addEventListener('input', () => {
      this.notifyChanged(false);
      this.autocomplete.trigger(false);
    });

    this.editor.addEventListener('scroll', () => {
      this.highlightLayer.scrollTop = this.editor.scrollTop;
      this.highlightLayer.scrollLeft = this.editor.scrollLeft;
      this.lineNumbers.scrollTop = this.editor.scrollTop;
      if (this.autocomplete.isOpen()) this.autocomplete.dismiss();
    });

    const syncCursor = (): void => {
      this.updateCursorStatus();
    };
    this.editor.addEventListener('click', () => {
      this.autocomplete.dismiss();
      syncCursor();
    });
    this.editor.addEventListener('keyup', syncCursor);
    this.editor.addEventListener('select', syncCursor);
    this.editor.addEventListener('blur', () => {
      this.autocomplete.dismiss();
    });

    this.editor.addEventListener('keydown', (event: KeyboardEvent) => {
      if (this.autocomplete.handleKeyDown(event)) return;

      const mod = event.ctrlKey || event.metaKey;
      if (mod && event.key === 'Enter') {
        event.preventDefault();
        const extracted = extractActiveStatement(
          this.editor.value,
          this.editor.selectionStart,
          this.editor.selectionEnd,
        );
        this.opts.onRun(extracted.selected);
        return;
      }

      if (mod && event.shiftKey && event.key.toLowerCase() === 'f') {
        event.preventDefault();
        this.formatCurrentSQL();
        return;
      }

      if (mod && event.key === '/') {
        event.preventDefault();
        const edit = toggleCommentLines(
          this.editor.value,
          this.editor.selectionStart,
          this.editor.selectionEnd,
        );
        this.applyEditorEdit(edit.value, edit.selectionStart, edit.selectionEnd);
        return;
      }

      if (event.key === 'Tab' && !mod && !event.altKey) {
        event.preventDefault();
        const edit = indentLines(
          this.editor.value,
          this.editor.selectionStart,
          this.editor.selectionEnd,
          event.shiftKey,
        );
        this.applyEditorEdit(edit.value, edit.selectionStart, edit.selectionEnd);
      }
    });
  }

  private bindWorkbenchSplitters(): void {
    const sidebarHandle = requireEl('sqlSidebarHandle');
    sidebarHandle.addEventListener('pointerdown', (event: PointerEvent) => {
      if (this.opts.isSidebarCollapsed()) return;
      event.preventDefault();
      this.resizeCleanup?.();
      const sidebar = requireEl('sqlSidebar');
      const startX = event.clientX;
      const startWidth = sidebar.getBoundingClientRect().width || 260;
      let latestX = startX;
      let rafId: number | null = null;
      document.body.classList.add('sql-is-resizing-col');
      sidebarHandle.classList.add('is-dragging');

      const applyWidth = (): void => {
        rafId = null;
        const next = Math.max(180, Math.min(440, Math.round(startWidth + (latestX - startX))));
        this.root.style.setProperty('--sql-sidebar-width', `${next}px`);
      };
      const onMove = (moveEvent: PointerEvent): void => {
        latestX = moveEvent.clientX;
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
          if (typeof cancelAnimationFrame === 'function') cancelAnimationFrame(rafId);
          rafId = null;
        }
        if (commit && hadPending) applyWidth();
        document.body.classList.remove('sql-is-resizing-col');
        sidebarHandle.classList.remove('is-dragging');
        window.removeEventListener('pointermove', onMove);
        window.removeEventListener('pointerup', onUp);
        window.removeEventListener('pointercancel', onCancel);
        window.removeEventListener('blur', onCancel);
        if (this.resizeCleanup === cleanup) this.resizeCleanup = null;
      };
      const onUp = (): void => finish(true);
      const onCancel = (): void => finish(false);
      const cleanup = (): void => finish(false);
      this.resizeCleanup = cleanup;
      window.addEventListener('pointermove', onMove);
      window.addEventListener('pointerup', onUp);
      window.addEventListener('pointercancel', onCancel);
      window.addEventListener('blur', onCancel);
    });
    sidebarHandle.addEventListener('dblclick', () => {
      this.root.style.removeProperty('--sql-sidebar-width');
    });

    const splitHandle = requireEl('sqlSplitHandle');
    splitHandle.addEventListener('pointerdown', (event: PointerEvent) => {
      event.preventDefault();
      this.resizeCleanup?.();
      const main = requireEl('sqlMain');
      const editorPane = requireEl('sqlEditorPane');
      const startY = event.clientY;
      const startH = editorPane.getBoundingClientRect().height || 240;
      const totalH = main.getBoundingClientRect().height || 640;
      let latestY = startY;
      let rafId: number | null = null;
      document.body.classList.add('sql-is-resizing-row');
      splitHandle.classList.add('is-dragging');

      const applyHeight = (): void => {
        rafId = null;
        const minH = 120;
        const maxH = Math.max(minH, Math.round(totalH * 0.74));
        const next = Math.max(minH, Math.min(maxH, Math.round(startH + (latestY - startY))));
        this.root.style.setProperty('--sql-editor-height', `${next}px`);
      };
      const onMove = (moveEvent: PointerEvent): void => {
        latestY = moveEvent.clientY;
        if (rafId !== null) return;
        if (typeof requestAnimationFrame === 'function') {
          rafId = requestAnimationFrame(applyHeight);
        } else {
          applyHeight();
        }
      };
      const finish = (commit: boolean): void => {
        const hadPending = rafId !== null;
        if (rafId !== null) {
          if (typeof cancelAnimationFrame === 'function') cancelAnimationFrame(rafId);
          rafId = null;
        }
        if (commit && hadPending) applyHeight();
        document.body.classList.remove('sql-is-resizing-row');
        splitHandle.classList.remove('is-dragging');
        window.removeEventListener('pointermove', onMove);
        window.removeEventListener('pointerup', onUp);
        window.removeEventListener('pointercancel', onCancel);
        window.removeEventListener('blur', onCancel);
        if (this.resizeCleanup === cleanup) this.resizeCleanup = null;
      };
      const onUp = (): void => finish(true);
      const onCancel = (): void => finish(false);
      const cleanup = (): void => finish(false);
      this.resizeCleanup = cleanup;
      window.addEventListener('pointermove', onMove);
      window.addEventListener('pointerup', onUp);
      window.addEventListener('pointercancel', onCancel);
      window.addEventListener('blur', onCancel);
    });
    splitHandle.addEventListener('dblclick', () => {
      this.root.style.removeProperty('--sql-editor-height');
    });
  }
}
