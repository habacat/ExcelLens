/**
 * Full-viewport Navicat-grade SQL Workbench controller.
 * Manages multi-tab query editors, syntax highlighting, smart autocomplete,
 * collapsible Object Explorer / Saved Views / History sidebar, resizable
 * splitters, Navicat-style result grid, visual Execution Plan, and Messages log.
 */
import type { ApiClient } from '../contracts/common.ts';
import type { EditChange, EditKey, EditStructure } from '../contracts/edit.ts';
import type { DBConfig } from '../contracts/features.ts';
import {
  browserClipboard,
  queryDialog,
  requireButton,
  requireEl,
  requireInput,
  requireSelect,
  requireTextArea,
} from '../core/dom.ts';
import { errorMessage } from '../core/display-format.ts';
import { interfaceLocale, t } from '../core/i18n.ts';
import {
  decodeSQLDownloadResponse,
  decodeSheetSQLResponse,
  decodeSQLSchemaResponse,
  decodeSQLViewsResponse,
} from '../core/http-decoders.generated.ts';
import {
  cursorLineColumn,
  extractActiveStatement,
  formatSQL,
  indentLines,
  isSelectStatement,
  parseSQLErrorByteOffset,
  quoteAlways,
  quoteIdentifier,
  renderHighlightedSQL,
  toggleCommentLines,
  utf8ByteOffsetToCharIndex,
} from './sql-highlight.ts';
import {
  SQLAutocomplete,
  type SQLCompletionContext,
  type SQLSchemaColumn,
  type SQLSchemaSheet,
} from './sql-autocomplete.ts';
import {
  formatNativePlan,
  planBadgeSummary,
  renderSQLPlan,
  type SQLPlan,
} from './sql-plan-view.ts';
import {
  SQLResultGrid,
  type SQLRow,
  type SQLSelectedCell,
} from './sql-result-grid.ts';

/** @httpResponse SQLDownloadResponse */
export interface SQLDownloadResponse {
  readonly downloadUrl: string;
}

/** @httpResponse SheetSQLResponse */
export interface SheetSQLResponse {
  readonly snapshot?: string;
  readonly executedAt?: string;
  readonly plan?: SQLPlan;
  readonly sourceId?: string;
  readonly resultBook?: string;
  readonly resultSheet?: string;
  readonly columns: readonly string[];
  readonly rows: readonly SQLRow[];
  readonly more: boolean;
  readonly notice?: string;
  readonly orderRequired?: boolean;
  readonly missing?: number;
  readonly matched?: number;
  readonly command?: string;
  readonly structure?: EditStructure;
  readonly changes?: readonly EditChange[];
}

interface SQLView {
  readonly name: string;
  readonly sheet: string;
  readonly sql: string;
  readonly header: number;
}

/** @httpResponse SQLViewsResponse */
export interface SQLViewsResponse {
  readonly views: readonly SQLView[];
}

/** @httpResponse SQLSchemaResponse */
export interface SQLSchemaResponse {
  readonly sheet: string;
  readonly header: number;
  readonly totalRows: number;
  readonly totalColumns: number;
  readonly truncated?: boolean;
  readonly sheets: readonly SQLSchemaSheet[];
  readonly columns: readonly SQLSchemaColumn[];
}

export interface SQLSource {
  readonly book: string;
  readonly sheet: string;
  readonly columns: number;
  readonly sheets: readonly string[];
  readonly document?: EditKey;
  readonly revision?: string;
}

export interface LiveTable {
  readonly schema: string;
  readonly name: string;
}

export interface SQLPanelOptions {
  readonly api: ApiClient;
  readonly source: () => SQLSource | null;
  readonly analyze: (
    source: string,
    chart: boolean,
    book: string,
    newBook: boolean,
  ) => Promise<void>;
  readonly apply: (preview: SheetSQLResponse) => Promise<boolean | undefined>;
  readonly locate: (sheet: string, row: number) => void;
  readonly onOpenChange?: (open: boolean, keepBackgroundReleased?: boolean) => void;
}

type SideTabName = 'objects' | 'views' | 'history';
type OutputTabName = 'results' | 'plan' | 'messages';
type StatusTone = 'idle' | 'running' | 'ok' | 'warn' | 'error';

interface QueryTab {
  readonly id: number;
  title: string;
  sql: string;
  header: number;
  lastRanHeader: number;
  resultSource: SQLSource | null;
  page: number;
  more: boolean;
  reusable: boolean;
  dirty: boolean;
  data: SheetSQLResponse | null;
  preview: SheetSQLResponse | null;
  elapsedMs: number | undefined;
  outputTab: OutputTabName;
  filterText: string;
  lastRanSql: string;
  selectedCell: SQLSelectedCell | null;
  errorLine: number | null;
  statusText: string;
  statusTone: StatusTone;
}

interface HistoryEntry {
  readonly sql: string;
  readonly ok: boolean;
  readonly rows: number;
  readonly elapsedMs: number;
  readonly time: string;
  readonly error?: string;
}

interface MessageLocation {
  readonly tabId: number;
  readonly line: number;
  readonly column: number;
  readonly charIndex: number;
}

interface MessageEntry {
  readonly tone: StatusTone;
  readonly time: string;
  readonly text: string;
  readonly detail?: string;
  readonly location?: MessageLocation;
}

interface LiveContext {
  readonly connection: DBConfig;
  readonly table: LiveTable;
  readonly tables: readonly LiveTable[];
  readonly book: string;
}

const DEFAULT_QUERY = 'SELECT * FROM sheet LIMIT 500';
const MAX_TABS = 12;
const MAX_HISTORY = 30;
const MAX_MESSAGES = 100;
const SVG_NS = 'http://www.w3.org/2000/svg';

function liveTableName(tbl: LiveTable): string {
  return tbl.schema ? `${tbl.schema}.${tbl.name}` : tbl.name;
}

function makeSvgIcon(symbolId: string, extraClass = ''): SVGSVGElement {
  const svg = document.createElementNS(SVG_NS, 'svg');
  svg.setAttribute('class', extraClass ? `icon ${extraClass}` : 'icon');
  svg.setAttribute('aria-hidden', 'true');
  svg.setAttribute('focusable', 'false');
  const use = document.createElementNS(SVG_NS, 'use');
  use.setAttribute('href', `#${symbolId}`);
  svg.append(use);
  return svg;
}

function nowTimeStamp(): string {
  const d = new Date();
  const pad = (n: number): string => String(n).padStart(2, '0');
  return `${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
}

function typeBadgeInfo(type: string | undefined): { readonly code: string; readonly title: string } {
  switch (type) {
    case 'number':
      return { code: '#', title: t('ui.sql.typeNumber') };
    case 'text':
      return { code: 'Aa', title: t('ui.sql.typeText') };
    case 'boolean':
      return { code: 'T/F', title: t('ui.sql.typeBoolean') };
    case 'date':
      return { code: 'D', title: t('ui.sql.typeDate') };
    case 'mixed':
      return { code: '*', title: t('ui.sql.typeMixed') };
    default:
      return { code: '', title: '' };
  }
}

export class SQLPanel {
  private readonly root = requireEl('sqlWorkbench');
  private readonly bodyLayout = requireEl('sqlBodyLayout');
  private readonly editor = requireTextArea('sqlInput');
  private readonly highlightLayer = requireEl('sqlHighlightLayer');
  private readonly lineNumbers = requireEl('sqlLineNumbers');
  private readonly headerInput = requireInput('sqlHeader');
  private readonly resultFilter = requireInput('sqlResultFilter');

  private readonly opts: SQLPanelOptions;
  private readonly grid: SQLResultGrid;
  private readonly autocomplete: SQLAutocomplete;

  private openState = false;
  private hiddenReleased = false;
  private local: SQLSource | null = null;
  private live: LiveContext | null = null;
  private active: AbortController | null = null;
  private activeTabRunningId: number | null = null;
  private activeTabId = 0;
  private nextTabId = 1;
  private tabs: QueryTab[] = [];
  private sideTab: SideTabName = 'objects';

  private views: readonly SQLView[] = [];
  private pendingDeleteView: string | null = null;
  private history: HistoryEntry[] = [];
  private messages: MessageEntry[] = [];
  private unreadErrors = 0;

  private schemaSheets: SQLSchemaSheet[] = [];
  private readonly schemaCache = new Map<string, SQLSchemaResponse>();
  private readonly schemaLoading = new Set<string>();
  private readonly schemaErrors = new Set<string>();
  private readonly expandedTables = new Set<string>();
  private readonly columnsBySheet = new Map<string, readonly SQLSchemaColumn[]>();
  private fields: readonly string[] = [];

  private applied = false;
  private generation = 0;
  private viewRequest = 0;
  private sidebarCollapsed = false;
  private activeLineCount = 0;
  private activeCursorLine = 1;
  private resizeCleanup: (() => void) | null = null;
  private readonly onDocumentKeyDown: (event: KeyboardEvent) => void;

  constructor(opts: SQLPanelOptions) {
    this.opts = opts;

    this.grid = new SQLResultGrid({
      host: requireEl('sqlResults'),
      onLocateRow: (rowNumber) => {
        if (!this.current() || !this.local) return;
        const sheet = this.local.sheet;
        this.close();
        this.opts.locate(sheet, rowNumber);
      },
      onSortColumn: (columnName) => {
        if (!this.live) return;
        this.setEditorSQL(`SELECT * FROM sheet ORDER BY ${quoteAlways(columnName)}`);
        void this.run(0);
      },
      onSelectCell: (cell) => {
        const tab = this.currentTab();
        if (tab) tab.selectedCell = cell;
        this.renderCellInspector(cell);
      },
      onCopy: (msg) => {
        this.setStatus(msg, 'ok');
      },
    });

    this.autocomplete = new SQLAutocomplete({
      textarea: this.editor,
      popup: requireEl('sqlAutocomplete'),
      getContext: () => this.buildCompletionContext(),
      onApply: () => {
        this.handleEditorChange();
        this.editor.focus();
      },
    });

    this.onDocumentKeyDown = (event: KeyboardEvent): void => {
      if (!this.openState) return;
      if (event.key !== 'Escape') return;
      if (document.querySelector('dialog[open]')) return;
      if (this.autocomplete.isOpen()) {
        event.preventDefault();
        this.autocomplete.dismiss();
        return;
      }
      event.preventDefault();
      this.close();
    };
    document.addEventListener('keydown', this.onDocumentKeyDown);

    this.bindControls();
    this.bindEditor();
    this.bindSplitters();
  }

  isOpen(): boolean {
    return this.openState;
  }

  openLocal(): void {
    const source = this.opts.source();
    if (!source || this.openState) return;
    this.local = source;
    this.live = null;
    this.show(source.sheet);
    void this.manageViews('list');
  }

  openLive(connection: DBConfig, table: LiveTable, tables: readonly LiveTable[]): void {
    if (this.openState) return;
    const databaseDialog = queryDialog('databaseDialog');
    if (databaseDialog?.open) {
      databaseDialog.close();
    }
    this.live = { connection, table, tables, book: this.opts.source()?.book ?? '' };
    this.local = null;
    this.show(liveTableName(table));
  }

  close(options?: { readonly keepBackgroundReleased?: boolean }): void {
    if (!this.openState) return;
    this.openState = false;
    this.hiddenReleased = false;
    this.generation++;
    this.active?.abort();
    this.active = null;
    this.activeTabRunningId = null;
    this.resizeCleanup?.();
    this.resizeCleanup = null;
    this.autocomplete.dismiss();
    this.root.hidden = true;
    document.body.classList.remove('sql-workbench-mode');
    // Clear credentials and session data cleanly on close.
    this.local = null;
    this.live = null;
    this.fields = [];
    for (const tab of this.tabs) this.releaseSnapshot(tab.data?.snapshot);
    this.tabs = [];
    this.activeTabId = 0;
    this.pendingDeleteView = null;
    this.schemaCache.clear();
    this.schemaLoading.clear();
    this.schemaErrors.clear();
    this.expandedTables.clear();
    this.columnsBySheet.clear();
    this.schemaSheets = [];
    this.grid.clear();
    this.editor.value = '';
    this.activeLineCount = 0;
    this.activeCursorLine = 1;
    this.lineNumbers.replaceChildren();
    this.highlightLayer.replaceChildren();
    this.clearViews();
    requireEl('sqlObjectTree').replaceChildren();
    requireEl('sqlPlanKpis').replaceChildren();
    requireEl('sqlPlanSteps').replaceChildren();
    requireEl('sqlNativePlan').textContent = '';
    requireEl('sqlTabList').replaceChildren();
    requireEl('sqlViewsList').replaceChildren();
    this.opts.onOpenChange?.(false, options?.keepBackgroundReleased);
  }

  reset(): void {
    if (this.openState) {
      this.close();
    }
    this.history = [];
    this.messages = [];
    this.unreadErrors = 0;
    this.renderHistory();
    this.renderMessages();
  }

  releaseHiddenResources(): void {
    if (this.openState) {
      this.grid.clear();
      this.highlightLayer.replaceChildren();
      this.hiddenReleased = true;
      return;
    }
    this.grid.clear();
    this.schemaCache.clear();
    this.columnsBySheet.clear();
    requireEl('sqlObjectTree').replaceChildren();
    this.highlightLayer.replaceChildren();
  }

  restoreVisibleResources(): void {
    if (!this.openState || !this.hiddenReleased) return;
    this.hiddenReleased = false;
    this.syncHighlight();
    const tab = this.currentTab();
    if (tab?.data) {
      this.renderResultGridForTab(tab);
    }
  }

  private bindControls(): void {
    requireButton('sheetSqlBtn').addEventListener('click', () => this.openLocal());
    requireButton('sqlClose').addEventListener('click', () => this.close());

    requireButton('sqlSidebarToggle').addEventListener('click', () => {
      this.sidebarCollapsed = !this.sidebarCollapsed;
      this.bodyLayout.classList.toggle('is-sidebar-collapsed', this.sidebarCollapsed);
      requireButton('sqlSidebarToggle').setAttribute('aria-pressed', String(!this.sidebarCollapsed));
    });

    requireButton('sqlNewTab').addEventListener('click', () => {
      this.addTab();
    });

    // Left sidebar segmented tabs
    for (const btn of requireEl('sqlSideTabs').querySelectorAll<HTMLButtonElement>('[data-sql-side-tab]')) {
      btn.addEventListener('click', () => {
        const name = btn.dataset.sqlSideTab;
        if (name === 'objects' || name === 'views' || name === 'history') {
          this.selectSideTab(name);
        }
      });
    }

    requireInput('sqlObjectFilter').addEventListener('input', () => {
      this.renderObjectTree();
    });

    requireButton('sqlRefreshSchema').addEventListener('click', () => {
      this.schemaCache.clear();
      this.schemaErrors.clear();
      this.columnsBySheet.clear();
      for (const name of this.expandedTables) {
        void this.loadSchema(name, true);
      }
      const activeName = this.activeTableName();
      if (activeName && !this.expandedTables.has(activeName)) {
        void this.loadSchema(activeName, true);
      }
      this.renderObjectTree();
    });

    requireButton('sqlSave').addEventListener('click', () => {
      void this.manageViews('save');
    });
    requireInput('sqlName').addEventListener('keydown', (event) => {
      if (event.key === 'Enter') {
        event.preventDefault();
        void this.manageViews('save');
      }
    });

    requireButton('sqlClearHistory').addEventListener('click', () => {
      this.history = [];
      this.renderHistory();
    });

    // Editor toolbar buttons
    requireButton('sqlRun').addEventListener('click', () => {
      void this.run(0, false);
    });
    requireButton('sqlFreeze').addEventListener('click', () => {
      const tab = this.currentTab();
      if (tab && this.live) void this.run(0, false, tab.lastRanSql, true);
    });
    requireButton('sqlRunSelected').addEventListener('click', () => {
      void this.run(0, true);
    });
    requireButton('sqlStop').addEventListener('click', () => {
      this.active?.abort();
    });
    requireButton('sqlFormat').addEventListener('click', () => {
      this.formatCurrentSQL();
    });
    requireButton('sqlClearEditor').addEventListener('click', () => {
      this.setEditorSQL('');
      this.editor.focus();
    });
    requireButton('sqlApply').addEventListener('click', () => {
      void this.apply();
    });

    requireSelect('sqlExample').addEventListener('change', () => {
      this.applyExample();
    });

    this.headerInput.addEventListener('input', () => {
      const tab = this.currentTab();
      if (tab) {
        const parsed = this.headerInput.valueAsNumber;
        if (Number.isFinite(parsed) && parsed >= 1) {
          tab.header = Math.floor(parsed);
        }
      }
      this.markCurrentTabDirty();
    });

    this.headerInput.addEventListener('change', () => {
      if (!this.local) return;
      this.columnsBySheet.clear();
      const activeName = this.activeTableName();
      if (activeName) {
        void this.loadSchema(activeName, true);
      }
    });

    // Output tabs
    for (const btn of requireEl('sqlOutputTabs').querySelectorAll<HTMLButtonElement>('[data-sql-out-tab]')) {
      btn.addEventListener('click', () => {
        const name = btn.dataset.sqlOutTab;
        if (name === 'results' || name === 'plan' || name === 'messages') {
          this.selectOutputTab(name);
        }
      });
    }

    // Output actions
    this.resultFilter.addEventListener('input', () => {
      const tab = this.currentTab();
      if (tab) tab.filterText = this.resultFilter.value;
      const summary = this.grid.applyFilter(this.resultFilter.value);
      this.syncPageInfo(summary);
    });

    requireButton('sqlPrev').addEventListener('click', () => {
      const tab = this.currentTab();
      if (tab && tab.page > 0) {
        void this.run(tab.page - 1, false, tab.lastRanSql);
      }
    });
    requireButton('sqlNext').addEventListener('click', () => {
      const tab = this.currentTab();
      if (tab?.more) {
        void this.run(tab.page + 1, false, tab.lastRanSql);
      }
    });
    requireButton('sqlCopyTsv').addEventListener('click', () => {
      void this.grid.copyTableTSV();
    });
    requireButton('sqlExport').addEventListener('click', () => {
      void this.useResult('xlsx');
    });
    requireButton('sqlAnalyze').addEventListener('click', () => {
      void this.useResult('analysis');
    });
    requireButton('sqlChart').addEventListener('click', () => {
      void this.useResult('chart');
    });

    // Cell inspector actions
    requireButton('sqlCellCopy').addEventListener('click', () => {
      void this.grid.copySelectedValue();
    });
    requireButton('sqlCellClose').addEventListener('click', () => {
      this.grid.clearSelection();
    });

    // Plan actions
    requireButton('sqlDatabasePlan').addEventListener('click', () => {
      void this.explain();
    });
    requireButton('sqlCopyPlan').addEventListener('click', () => {
      const planText = requireEl('sqlNativePlan').textContent;
      if (!planText) return;
      const clip = browserClipboard();
      if (clip) {
        void clip.writeText(planText).then(() => {
          this.setStatus(t('ui.sql.copied'), 'ok');
        });
      }
    });

    // Messages actions
    requireButton('sqlMessagesClear').addEventListener('click', () => {
      this.messages = [];
      this.unreadErrors = 0;
      this.renderMessages();
      this.syncOutputBadges();
    });
  }

  private bindEditor(): void {
    this.editor.addEventListener('input', () => {
      this.handleEditorChange();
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
        void this.run(0, extracted.selected);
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

  private bindSplitters(): void {
    const sidebarHandle = requireEl('sqlSidebarHandle');
    sidebarHandle.addEventListener('pointerdown', (event: PointerEvent) => {
      if (this.sidebarCollapsed) return;
      event.preventDefault();
      this.resizeCleanup?.();
      const sidebar = requireEl('sqlSidebar');
      const startX = event.clientX;
      const startWidth = sidebar.getBoundingClientRect().width || 260;
      document.body.classList.add('sql-is-resizing-col');
      sidebarHandle.classList.add('is-dragging');

      const onMove = (moveEvent: PointerEvent): void => {
        const next = Math.max(180, Math.min(440, Math.round(startWidth + (moveEvent.clientX - startX))));
        this.root.style.setProperty('--sql-sidebar-width', `${next}px`);
      };
      const cleanup = (): void => {
        document.body.classList.remove('sql-is-resizing-col');
        sidebarHandle.classList.remove('is-dragging');
        window.removeEventListener('pointermove', onMove);
        window.removeEventListener('pointerup', cleanup);
        window.removeEventListener('pointercancel', cleanup);
        if (this.resizeCleanup === cleanup) this.resizeCleanup = null;
      };
      this.resizeCleanup = cleanup;
      window.addEventListener('pointermove', onMove);
      window.addEventListener('pointerup', cleanup);
      window.addEventListener('pointercancel', cleanup);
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
      document.body.classList.add('sql-is-resizing-row');
      splitHandle.classList.add('is-dragging');

      const onMove = (moveEvent: PointerEvent): void => {
        const minH = 120;
        const maxH = Math.max(minH, Math.round(totalH * 0.74));
        const next = Math.max(minH, Math.min(maxH, Math.round(startH + (moveEvent.clientY - startY))));
        this.root.style.setProperty('--sql-editor-height', `${next}px`);
      };
      const cleanup = (): void => {
        document.body.classList.remove('sql-is-resizing-row');
        splitHandle.classList.remove('is-dragging');
        window.removeEventListener('pointermove', onMove);
        window.removeEventListener('pointerup', cleanup);
        window.removeEventListener('pointercancel', cleanup);
        if (this.resizeCleanup === cleanup) this.resizeCleanup = null;
      };
      this.resizeCleanup = cleanup;
      window.addEventListener('pointermove', onMove);
      window.addEventListener('pointerup', cleanup);
      window.addEventListener('pointercancel', cleanup);
    });
    splitHandle.addEventListener('dblclick', () => {
      this.root.style.removeProperty('--sql-editor-height');
    });
  }

  private show(label: string): void {
    this.generation++;
    this.openState = true;
    this.hiddenReleased = false;
    this.activeTabRunningId = null;
    this.applied = false;
    this.fields = [];
    this.nextTabId = 1;
    this.tabs = [];
    this.pendingDeleteView = null;
    this.unreadErrors = 0;
    this.schemaCache.clear();
    this.schemaLoading.clear();
    this.schemaErrors.clear();
    this.expandedTables.clear();
    this.columnsBySheet.clear();
    this.clearViews();

    // Populate initial table list before lazy schema fetches complete
    if (this.local) {
      this.schemaSheets = this.local.sheets.map((name) => ({ name }));
    } else if (this.live) {
      this.schemaSheets = this.live.tables.map((tbl) => ({
        name: liveTableName(tbl),
      }));
    } else {
      this.schemaSheets = [];
    }

    requireEl('sqlSource').textContent = label;
    requireEl('sqlSource').title = label;

    const closeBtn = requireButton('sqlClose');
    const closeLabel = this.opts.source() ? t('ui.sql.backToSheet') : t('ui.common.close');
    closeBtn.title = closeLabel;
    const closeSpan = closeBtn.querySelector('span');
    if (closeSpan) closeSpan.textContent = closeLabel;
    else closeBtn.textContent = closeLabel;

    const modeBadge = requireEl('sqlModeBadge');
    if (this.live) {
      modeBadge.textContent = t('ui.sql.liveMode');
      modeBadge.dataset.mode = 'live';
    } else if (this.local?.document) {
      modeBadge.textContent = t('ui.sql.editMode');
      modeBadge.dataset.mode = 'edit';
    } else {
      modeBadge.textContent = t('ui.sql.localMode');
      modeBadge.dataset.mode = 'local';
    }

    requireEl('sqlHeaderLabel').hidden = !this.local;
    requireButton('sqlSideTabViews').hidden = !this.local;
    if (!this.local && this.sideTab === 'views') {
      this.sideTab = 'objects';
    }
    this.selectSideTab(this.sideTab);

    // Toggle example menu options based on available tables & edit mode
    const multiTable = (this.local?.sheets.length ?? this.live?.tables.length ?? 0) >= 2;
    for (const option of requireSelect('sqlExample').options) {
      if (['join', 'leftJoin', 'rightJoin', 'union'].includes(option.value)) {
        option.hidden = !multiTable;
      }
      if (['insert', 'update', 'delete'].includes(option.value)) {
        option.hidden = !this.local?.document;
      }
    }

    requireInput('sqlResultName').value = t('ui.sql.resultName');
    requireInput('sqlObjectFilter').value = '';

    // Create initial tab
    const initialSQL = this.local && this.local.columns > 128 ? 'DESCRIBE sheet' : DEFAULT_QUERY;
    this.createTabObject(initialSQL);
    this.renderTabs();
    this.restoreActiveTab();

    // Expand active table in Object Explorer and fetch its schema
    const activeName = this.activeTableName();
    if (activeName) {
      this.expandedTables.add(activeName);
      void this.loadSchema(activeName, false);
    }
    this.renderObjectTree();
    this.renderHistory();
    this.renderMessages();

    this.root.hidden = false;
    document.body.classList.add('sql-workbench-mode');
    this.opts.onOpenChange?.(true);
    this.editor.focus();
    void this.run(0, false);
  }

  private activeTableName(): string {
    if (this.local) return this.local.sheet;
    if (this.live) {
      return liveTableName(this.live.table);
    }
    return '';
  }

  private createTabObject(initialSQL = ''): QueryTab {
    const id = this.nextTabId++;
    const tab: QueryTab = {
      id,
      title: t('ui.sql.tabTitle', { index: id }),
      sql: initialSQL,
      header: 1,
      lastRanHeader: 1,
      resultSource: null,
      page: 0,
      more: false,
      reusable: false,
      dirty: false,
      data: null,
      preview: null,
      elapsedMs: undefined,
      outputTab: 'results',
      filterText: '',
      lastRanSql: initialSQL,
      selectedCell: null,
      errorLine: null,
      statusText: '',
      statusTone: 'idle',
    };
    this.tabs.push(tab);
    this.activeTabId = id;
    return tab;
  }

  private currentTab(): QueryTab | null {
    return this.tabs.find((tab) => tab.id === this.activeTabId) ?? null;
  }

  private addTab(initialSQL = ''): void {
    if (this.tabs.length >= MAX_TABS) return;
    const prevHeader = this.currentTab()?.header ?? 1;
    this.captureCurrentTabInputs();
    this.createTabObject(initialSQL);
    this.renderTabs();
    this.restoreActiveTab();
    if (this.local && (this.currentTab()?.header ?? 1) !== prevHeader) {
      this.syncSchemaForCurrentHeader();
    }
    this.editor.focus();
  }

  private switchTab(tabId: number): void {
    if (tabId === this.activeTabId) return;
    const prevHeader = this.currentTab()?.header ?? 1;
    this.captureCurrentTabInputs();
    this.activeTabId = tabId;
    this.autocomplete.dismiss();
    this.renderTabs();
    this.restoreActiveTab();
    if (this.local && (this.currentTab()?.header ?? 1) !== prevHeader) {
      this.syncSchemaForCurrentHeader();
    }
    this.editor.focus();
  }

  private releaseSnapshot(snapshot?: string): void {
    if (snapshot) {
      void this.opts.api('/api/database/query', {
        method: 'POST',
        body: JSON.stringify({ snapshot, output: 'release' }),
      }, decodeSheetSQLResponse).catch(() => undefined);
    }
  }

  private closeTab(tabId: number): void {
    const idx = this.tabs.findIndex((tab) => tab.id === tabId);
    if (idx < 0) return;
    this.releaseSnapshot(this.tabs[idx]?.data?.snapshot);
    if (this.active && this.activeTabRunningId === tabId) {
      this.active.abort();
    }
    const prevHeader = this.currentTab()?.header ?? 1;
    if (this.tabs.length === 1) {
      // Reset the lone remaining tab rather than closing the workbench.
      const only = this.tabs[0];
      if (!only) return;
      only.sql = '';
      only.lastRanHeader = only.header;
      only.page = 0;
      only.more = false;
      only.reusable = false;
      only.dirty = false;
      only.data = null;
      only.preview = null;
      only.elapsedMs = undefined;
      only.filterText = '';
      only.lastRanSql = '';
      only.selectedCell = null;
      only.errorLine = null;
      only.statusText = '';
      only.statusTone = 'idle';
      this.renderTabs();
      this.restoreActiveTab();
      return;
    }
    this.tabs.splice(idx, 1);
    if (this.activeTabId === tabId) {
      const neighbor = this.tabs[Math.min(idx, this.tabs.length - 1)];
      if (neighbor) this.activeTabId = neighbor.id;
    }
    this.renderTabs();
    this.restoreActiveTab();
    if (this.local && (this.currentTab()?.header ?? 1) !== prevHeader) {
      this.syncSchemaForCurrentHeader();
    }
  }

  private captureCurrentTabInputs(): void {
    const tab = this.currentTab();
    if (!tab) return;
    tab.sql = this.editor.value;
    const h = this.headerInput.valueAsNumber;
    if (Number.isFinite(h) && h >= 1) tab.header = Math.floor(h);
    tab.filterText = this.resultFilter.value;
  }

  private restoreActiveTab(): void {
    const tab = this.currentTab();
    if (!tab) return;
    this.hiddenReleased = false;
    this.editor.value = tab.sql;
    this.headerInput.value = String(tab.header);
    this.resultFilter.value = tab.filterText;
    this.syncHighlight();
    this.updateCursorStatus();

    if (tab.data) {
      this.renderResultGridForTab(tab);
    } else {
      this.grid.renderEmpty(t('ui.sql.runPrompt'));
      this.renderCellInspector(null);
    }

    this.renderPlanForTab(tab);
    this.selectOutputTab(tab.outputTab);
    requireEl('sqlStatus').textContent = tab.statusText;
    requireEl('sqlStatusDot').dataset.tone = tab.statusTone;
    this.syncOutputBadges();
    this.syncControls();
  }

  private renderTabs(): void {
    const host = requireEl('sqlTabList');
    const frag = document.createDocumentFragment();
    for (const tab of this.tabs) {
      const isActive = tab.id === this.activeTabId;
      const item = document.createElement('div');
      item.className = isActive ? 'sql-tab is-active' : 'sql-tab';
      item.setAttribute('role', 'tab');
      item.setAttribute('aria-selected', String(isActive));
      item.tabIndex = isActive ? 0 : -1;
      item.addEventListener('click', (event) => {
        if (event.target instanceof Element && event.target.closest('.sql-tab-close')) return;
        this.switchTab(tab.id);
      });

      const labelBtn = document.createElement('button');
      labelBtn.type = 'button';
      labelBtn.className = 'sql-tab-label';
      labelBtn.textContent = tab.title;

      item.append(labelBtn);
      if (tab.dirty) {
        const dot = document.createElement('span');
        dot.className = 'sql-tab-dirty';
        dot.setAttribute('aria-hidden', 'true');
        item.append(dot);
      }

      const closeBtn = document.createElement('button');
      closeBtn.type = 'button';
      closeBtn.className = 'sql-tab-close';
      closeBtn.title = t('ui.sql.closeTab');
      closeBtn.setAttribute('aria-label', t('ui.sql.closeTab'));
      closeBtn.append(makeSvgIcon('i-x', 'icon-small'));
      closeBtn.addEventListener('click', (event) => {
        event.stopPropagation();
        this.closeTab(tab.id);
      });
      item.append(closeBtn);
      frag.append(item);
    }
    host.replaceChildren(frag);
    requireButton('sqlNewTab').disabled = this.tabs.length >= MAX_TABS;
  }

  private selectSideTab(name: SideTabName): void {
    this.sideTab = name;
    for (const btn of requireEl('sqlSideTabs').querySelectorAll<HTMLButtonElement>('[data-sql-side-tab]')) {
      const on = btn.dataset.sqlSideTab === name;
      btn.classList.toggle('is-active', on);
      btn.setAttribute('aria-selected', String(on));
    }
    requireEl('sqlObjectsPanel').hidden = name !== 'objects';
    requireEl('sqlViewTools').hidden = name !== 'views' || !this.local;
    requireEl('sqlHistoryPanel').hidden = name !== 'history';
  }

  private selectOutputTab(name: OutputTabName): void {
    const tab = this.currentTab();
    if (tab) tab.outputTab = name;
    if (name === 'messages') {
      this.unreadErrors = 0;
    }
    for (const btn of requireEl('sqlOutputTabs').querySelectorAll<HTMLButtonElement>('[data-sql-out-tab]')) {
      const on = btn.dataset.sqlOutTab === name;
      btn.classList.toggle('is-active', on);
      btn.setAttribute('aria-selected', String(on));
    }
    requireEl('sqlResultsPanel').hidden = name !== 'results';
    requireEl('sqlPlanPanel').hidden = name !== 'plan';
    requireEl('sqlMessagesPanel').hidden = name !== 'messages';
    requireEl('sqlOutputActions').hidden = name !== 'results';
    this.syncOutputBadges();
  }

  private handleEditorChange(): void {
    const tab = this.currentTab();
    if (tab) {
      tab.sql = this.editor.value;
      tab.errorLine = null;
    }
    this.syncHighlight();
    this.updateCursorStatus();
    this.markCurrentTabDirty();
  }

  private markCurrentTabDirty(): void {
    const tab = this.currentTab();
    if (!tab) return;
    // Non-destructive edit: preserve existing result table for reference while
    // invalidating edit-apply preview and export/analyze reuse until re-run.
    const hadResults = tab.data !== null;
    tab.dirty =
      hadResults &&
      (tab.sql.trim() !== tab.lastRanSql.trim() ||
        (Boolean(this.local) && tab.header !== tab.lastRanHeader));
    if (tab.dirty || !hadResults) {
      tab.reusable = false;
      tab.preview = null;
    }
    this.renderTabs();
    this.syncControls();
  }

  private setEditorSQL(sql: string): void {
    this.editor.value = sql;
    this.editor.setSelectionRange(sql.length, sql.length);
    this.handleEditorChange();
  }

  private applyEditorEdit(value: string, start: number, end: number): void {
    this.editor.value = value;
    this.editor.setSelectionRange(start, end);
    this.handleEditorChange();
  }

  private formatCurrentSQL(): void {
    const formatted = formatSQL(this.editor.value);
    if (!formatted || formatted === this.editor.value) return;
    this.setEditorSQL(formatted);
    this.editor.focus();
  }

  private insertAtCursor(text: string): void {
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

  private syncHighlight(): void {
    const sql = this.editor.value;
    this.highlightLayer.replaceChildren(renderHighlightedSQL(sql));
    this.highlightLayer.scrollTop = this.editor.scrollTop;
    this.highlightLayer.scrollLeft = this.editor.scrollLeft;

    const lineCount = sql ? sql.split('\n').length : 1;
    const errorLine = this.currentTab()?.errorLine ?? null;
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
      this.syncErrorLine();
    }
    this.lineNumbers.scrollTop = this.editor.scrollTop;
  }

  private syncErrorLine(): void {
    const errorLine = this.currentTab()?.errorLine ?? null;
    const children = this.lineNumbers.children;
    for (let i = 0; i < children.length; i++) {
      const node = children[i];
      if (node instanceof HTMLElement) {
        node.classList.toggle('is-error', errorLine !== null && i + 1 === errorLine);
      }
    }
  }

  private updateCursorStatus(): void {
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
    requireButton('sqlRunSelected').disabled =
      selLen === 0 || Boolean(this.active) || this.applied;
  }

  private applyExample(): void {
    const select = requireSelect('sqlExample');
    const kind = select.value;
    select.value = '';
    if (!kind) return;

    const activeCols = this.columnsBySheet.get(this.activeTableName());
    const firstColName = activeCols?.[0]?.name || this.fields[0] || (this.live ? 'id' : 'C1');
    const col = this.live ? quoteAlways(firstColName) : quoteIdentifier(firstColName);
    const live = this.live;
    const otherLive = live?.tables.find(
      (table) => table.schema !== live.table.schema || table.name !== live.table.name,
    );
    const otherRaw =
      this.local?.sheets.find((name) => name !== this.local?.sheet) ??
      (otherLive ? liveTableName(otherLive) : '');
    const other = quoteIdentifier(otherRaw);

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
    const sql = examples[kind];
    if (sql) {
      this.setEditorSQL(sql);
      this.editor.focus();
    }
  }

  private current(l = this.local): boolean {
    if (!this.openState) return false;
    if (this.live) return true;
    const s = this.opts.source();
    return (
      Boolean(s) &&
      Boolean(l) &&
      s?.book === l?.book &&
      s?.sheet === l?.sheet &&
      s?.document?.id === l?.document?.id &&
      s?.document?.binding === l?.document?.binding &&
      s?.revision === l?.revision
    );
  }

  private setStatus(value: string, tone: StatusTone = 'idle', targetTab?: QueryTab | null): void {
    const tab = targetTab ?? this.currentTab();
    if (tab) {
      tab.statusText = value;
      tab.statusTone = tone;
    }
    if (!targetTab || targetTab === this.currentTab()) {
      requireEl('sqlStatus').textContent = value;
      const dot = requireEl('sqlStatusDot');
      dot.dataset.tone = tone;
    }
  }

  private pushMessage(
    tone: StatusTone,
    text: string,
    detail?: string,
    location?: MessageLocation,
  ): void {
    this.messages.unshift({ tone, time: nowTimeStamp(), text, detail, location });
    if (this.messages.length > MAX_MESSAGES) {
      this.messages.length = MAX_MESSAGES;
    }
    if (tone === 'error' && this.currentTab()?.outputTab !== 'messages') {
      this.unreadErrors++;
    }
    this.renderMessages();
    this.syncOutputBadges();
  }

  private pushHistory(entry: HistoryEntry): void {
    this.history.unshift(entry);
    if (this.history.length > MAX_HISTORY) {
      this.history.length = MAX_HISTORY;
    }
    this.renderHistory();
  }

  private syncControls(): void {
    const tab = this.currentTab();
    const busy = Boolean(this.active) || this.applied;
    const hasRows = (tab?.data?.rows.length ?? 0) > 0;
    const hasSelection = Math.abs(this.editor.selectionEnd - this.editor.selectionStart) > 0;

    this.editor.readOnly = this.applied;
    requireEl('sqlResults').setAttribute('aria-busy', String(busy));

    const freeze = requireButton('sqlFreeze');
    freeze.hidden = !this.live || tab?.data?.command !== 'SELECT' || Boolean(tab.data.snapshot);
    freeze.disabled = busy || Boolean(tab?.dirty);
    requireButton('sqlRun').disabled = busy;
    requireButton('sqlRunSelected').disabled = busy || !hasSelection;
    requireButton('sqlStop').hidden = !this.active;
    requireButton('sqlFormat').disabled = busy;
    requireButton('sqlClearEditor').disabled = busy;

    requireButton('sqlPrev').disabled = busy || !tab || tab.page === 0;
    requireButton('sqlNext').disabled = busy || !tab?.more;

    requireButton('sqlCopyTsv').disabled = busy || !hasRows;
    requireButton('sqlExport').disabled = busy || !tab?.reusable;

    requireEl('sqlReuse').hidden = !tab?.reusable;
    requireButton('sqlAnalyze').disabled = busy || !tab?.reusable;
    requireButton('sqlChart').disabled = busy || !tab?.reusable;

    requireButton('sqlApply').hidden = !tab?.preview;
    requireButton('sqlApply').disabled = busy;

    requireButton('sqlDatabasePlan').disabled = busy;
    requireButton('sqlSave').disabled =
      busy || !this.local || !isSelectStatement(this.editor.value);

    requireEl('sqlStalePill').hidden = !tab?.dirty;
    this.syncPageInfo();
  }

  private syncPageInfo(filtered?: { readonly visible: number; readonly total: number }): void {
    const el = requireEl('sqlPageInfo');
    const tab = this.currentTab();
    if (!tab?.data) {
      el.textContent = '';
      return;
    }
    const count = tab.data.rows.length;
    if (filtered && this.resultFilter.value.trim()) {
      el.textContent = t('ui.sql.pageFiltered', {
        visible: filtered.visible,
        total: filtered.total,
      });
    } else {
      el.textContent = t('ui.sql.pageSummary', {
        page: tab.page + 1,
        count,
      });
    }
  }

  private syncOutputBadges(): void {
    const tab = this.currentTab();
    const resBadge = requireEl('sqlResultsBadge');
    if (tab?.data) {
      resBadge.textContent = String(tab.data.rows.length);
      resBadge.hidden = false;
    } else {
      resBadge.hidden = true;
    }

    const planBadge = requireEl('sqlPlanBadge');
    const summary = planBadgeSummary(tab?.data?.plan);
    if (summary) {
      planBadge.textContent = summary.text;
      planBadge.dataset.tone = summary.tone;
      planBadge.hidden = false;
    } else {
      planBadge.hidden = true;
    }

    const msgBadge = requireEl('sqlMessagesBadge');
    if (this.messages.length > 0) {
      msgBadge.textContent = String(this.messages.length);
      msgBadge.dataset.tone = this.unreadErrors > 0 ? 'error' : 'neutral';
      msgBadge.hidden = false;
    } else {
      msgBadge.hidden = true;
    }
  }

  private renderResultGridForTab(tab: QueryTab): void {
    const data = tab.data;
    if (!data) {
      this.grid.clear();
      return;
    }
    const showRowNumber =
      Boolean(this.local) &&
      data.command === 'SELECT' &&
      data.rows.some((r) => Boolean(r.number));
    const sortableHeaders = Boolean(this.live) && tab.lastRanSql.trim() === DEFAULT_QUERY;
    this.grid.render({
      columns: data.columns,
      rows: data.rows,
      showRowNumber,
      sortableHeaders,
    });
    if (tab.filterText) {
      const summary = this.grid.applyFilter(tab.filterText);
      this.syncPageInfo(summary);
    } else {
      this.syncPageInfo();
    }
    this.renderCellInspector(null);
  }

  private renderPlanForTab(tab: QueryTab): void {
    renderSQLPlan(
      {
        kpisHost: requireEl('sqlPlanKpis'),
        stepsHost: requireEl('sqlPlanSteps'),
        emptyHost: requireEl('sqlPlanEmpty'),
        contentHost: requireEl('sqlPlanContent'),
        nativeWrap: requireEl('sqlNativePlanWrap'),
        nativePre: requireEl('sqlNativePlan'),
        explainButton: requireButton('sqlDatabasePlan'),
        copyPlanButton: requireButton('sqlCopyPlan'),
      },
      tab.data?.plan,
      tab.elapsedMs,
    );
  }

  private renderCellInspector(cell: SQLSelectedCell | null): void {
    const bar = requireEl('sqlCellInspector');
    if (!cell) {
      bar.hidden = true;
      return;
    }
    bar.hidden = false;
    requireEl('sqlCellCol').textContent = cell.columnName;
    const valEl = requireEl('sqlCellVal');
    if (cell.isMissingFormula) {
      valEl.textContent = t('ui.sql.missing');
      valEl.className = 'sql-cell-val is-warn';
    } else if (cell.value === null) {
      valEl.textContent = 'NULL';
      valEl.className = 'sql-cell-val is-null';
    } else {
      valEl.textContent = cell.value;
      valEl.className = 'sql-cell-val';
    }
  }

  private async run(page: number, selectedOnly = false, explicitSQL?: string, freeze = false): Promise<void> {
    const tab = this.currentTab();
    if (!tab || this.applied || page < 0) return;

    const editorValue = this.editor.value;
    let queryText: string;
    let baseCharOffset: number;
    if (explicitSQL !== undefined) {
      queryText = explicitSQL;
      const found = editorValue.indexOf(explicitSQL);
      baseCharOffset = found >= 0 ? found : 0;
    } else if (selectedOnly) {
      const extracted = extractActiveStatement(
        editorValue,
        this.editor.selectionStart,
        this.editor.selectionEnd,
      );
      queryText = extracted.sql;
      if (extracted.selected) {
        const selStart = Math.min(this.editor.selectionStart, this.editor.selectionEnd);
        const selEnd = Math.max(this.editor.selectionStart, this.editor.selectionEnd);
        const rawSlice = editorValue.slice(selStart, selEnd);
        baseCharOffset = selStart + (rawSlice.length - rawSlice.trimStart().length);
      } else {
        baseCharOffset = editorValue.length - editorValue.trimStart().length;
      }
    } else {
      queryText = editorValue.trim();
      baseCharOffset = editorValue.length - editorValue.trimStart().length;
    }

    if (!queryText) return;

    // A confirmed structural edit can rebind the grid to a new base file.
    if (page === 0 && explicitSQL === undefined && this.local?.document) {
      const next = this.opts.source();
      if (
        next?.document?.id === this.local.document.id &&
        next.document.binding === this.local.document.binding &&
        next.sheet === this.local.sheet
      ) {
        this.local = next;
      }
    }

    if (!this.current(explicitSQL !== undefined && !freeze ? tab.resultSource : this.local)) {
      tab.reusable = false;
      tab.preview = null;
      this.setStatus(t('ui.sql.changed'), 'warn');
      this.pushMessage('warn', t('ui.sql.changed'));
      this.syncControls();
      return;
    }

    if (this.local && !this.headerInput.reportValidity()) return;

    const runSource = this.local;
    const runHeader = explicitSQL !== undefined && !freeze ? tab.lastRanHeader : this.local
      ? Math.floor(this.headerInput.valueAsNumber || tab.header || 1)
      : tab.header;

    this.active?.abort();
    const controller = new AbortController();
    this.active = controller;
    this.activeTabRunningId = tab.id;
    tab.reusable = false;
    tab.preview = null;
    tab.more = false;
    tab.dirty = false;
    tab.errorLine = null;
    this.syncErrorLine();
    this.syncControls();
    this.setStatus(t('ui.sql.running'), 'running');

    const started = performance.now();
    try {
      const snapshot = explicitSQL !== undefined && !freeze ? tab.data?.snapshot : undefined;
      const body = this.live
        ? snapshot
          ? { snapshot }
          : { ...this.live, keepPreview: true, ...(freeze ? { output: 'capture' } : {}) }
        : {
            book: this.local?.book,
            sheet: this.local?.sheet,
            document: this.local?.document,
            revision: this.local?.revision,
            header: runHeader,
          };

      const data = await this.opts.api(
        this.live ? '/api/database/query' : '/api/sheet/sql',
        {
          method: 'POST',
          body: JSON.stringify({ ...body, sql: queryText, page }),
          signal: controller.signal,
        },
        decodeSheetSQLResponse,
      );

      if (this.active !== controller || controller.signal.aborted || !this.tabs.includes(tab)) return;
      if (!this.current()) throw new Error(t('ui.sql.changed'));

      const elapsed = Math.round(performance.now() - started);
      tab.page = page;
      tab.more = data.more && !data.orderRequired;
      if (tab.data?.snapshot !== data.snapshot) this.releaseSnapshot(tab.data?.snapshot);
      tab.data = data;
      tab.elapsedMs = elapsed;
      tab.lastRanSql = queryText;
      tab.lastRanHeader = runHeader;
      tab.resultSource = runSource;
      tab.dirty =
        tab.sql.trim() !== queryText.trim() ||
        (Boolean(this.local) && tab.header !== runHeader);
      tab.reusable = data.command === 'SELECT' && !data.missing && (!this.live || Boolean(data.snapshot));
      tab.filterText = '';
      if (this.currentTab() === tab) {
        this.resultFilter.value = '';
      }

      const isWritePreview = Boolean(
        data.command && ['INSERT', 'UPDATE', 'DELETE'].includes(data.command),
      );
      if (isWritePreview) {
        tab.preview = data.matched ? data : null;
        const msg = t('ui.sql.preview', { count: data.matched ?? 0 });
        this.setStatus(msg, 'warn', tab);
        this.pushMessage('warn', msg, queryText);
      } else {
        if (queryText === DEFAULT_QUERY) this.fields = data.columns;
        const info = t('ui.sql.ready', {
          page: page + 1,
          rows: data.rows.length,
          ms: elapsed,
        });
        const extras = [
          data.missing ? t('ui.sql.missing') : '',
          data.notice,
          data.executedAt ? new Date(data.executedAt).toLocaleString() : '',
          this.live && data.command === 'SELECT' && !data.snapshot ? t('ui.sql.freezeForReuse') : '',
          data.orderRequired ? t('ui.sql.order') : '',
        ].filter(Boolean);
        const full = [info, ...extras].join(' · ');
        const tone: StatusTone = data.missing || data.notice || data.orderRequired ? 'warn' : 'ok';
        this.setStatus(full, tone, tab);
        this.pushMessage(tone, full, queryText);
      }

      if (page === 0) {
        this.pushHistory({
          sql: queryText,
          ok: true,
          rows: data.rows.length,
          elapsedMs: elapsed,
          time: nowTimeStamp(),
        });
      }

      if (this.currentTab() === tab) {
        this.renderResultGridForTab(tab);
        this.renderPlanForTab(tab);
        this.renderTabs();
        this.syncOutputBadges();
      }
    } catch (error: unknown) {
      if (this.active !== controller) return;
      const elapsed = Math.round(performance.now() - started);
      if (controller.signal.aborted) {
        this.setStatus(t('ui.common.cancel'), 'idle', tab);
        this.pushMessage('idle', t('ui.common.cancel'), queryText);
      } else {
        const msg = errorMessage(error);
        let location: MessageLocation | undefined;
        const byteOffset = parseSQLErrorByteOffset(msg);
        if (byteOffset !== null) {
          const relCharIdx = utf8ByteOffsetToCharIndex(queryText, byteOffset);
          const sourceText = this.currentTab() === tab ? this.editor.value : tab.sql;
          const absCharIdx = Math.min(sourceText.length, baseCharOffset + relCharIdx);
          const pos = cursorLineColumn(sourceText, absCharIdx);
          tab.errorLine = pos.line;
          location = {
            tabId: tab.id,
            line: pos.line,
            column: pos.column,
            charIndex: absCharIdx,
          };
          if (this.currentTab() === tab) {
            this.syncErrorLine();
          }
        }
        this.setStatus(msg, 'error', tab);
        this.pushMessage('error', msg, queryText, location);
        if (page === 0) {
          this.pushHistory({
            sql: queryText,
            ok: false,
            rows: 0,
            elapsedMs: elapsed,
            time: nowTimeStamp(),
            error: msg,
          });
        }
        // Surface error clearly in Messages tab if there are no results displayed yet.
        if (this.currentTab() === tab && !tab.data) {
          this.selectOutputTab('messages');
        }
      }
    } finally {
      if (this.active === controller) {
        this.active = null;
        this.activeTabRunningId = null;
        this.syncControls();
      }
    }
  }

  private async explain(): Promise<void> {
    const tab = this.currentTab();
    if (!tab || !this.live || this.active || !this.current()) return;
    const controller = new AbortController();
    this.active = controller;
    this.activeTabRunningId = tab.id;
    this.syncControls();
    this.setStatus(t('ui.sql.running'), 'running');
    try {
      const result = await this.opts.api(
        '/api/database/query',
        {
          method: 'POST',
          signal: controller.signal,
          body: JSON.stringify({
            ...this.live,
            sql: tab.lastRanSql || this.editor.value,
            page: tab.page,
            output: 'plan',
          }),
        },
        decodeSheetSQLResponse,
      );
      if (
        this.active === controller &&
        !controller.signal.aborted &&
        this.tabs.includes(tab) &&
        result.plan
      ) {
        const prev = tab.data;
        if (prev) {
          tab.data = { ...prev, plan: { ...result.plan, ...prev.plan, ...(result.plan.native ? { native: result.plan.native } : {}) } };
        }
        if (this.currentTab() === tab) {
          this.renderPlanForTab(tab);
          this.syncOutputBadges();
        }
        const native = formatNativePlan(result.plan.native ?? '');
        this.setStatus(t('ui.sql.plan'), 'ok');
        this.pushMessage('ok', t('ui.sql.planNativeTitle'), native.slice(0, 120));
      }
    } catch (error: unknown) {
      if (this.active === controller) {
        const msg = controller.signal.aborted ? t('ui.common.cancel') : errorMessage(error);
        this.setStatus(msg, controller.signal.aborted ? 'idle' : 'error');
        if (!controller.signal.aborted) this.pushMessage('error', msg);
      }
    } finally {
      if (this.active === controller) {
        this.active = null;
        this.activeTabRunningId = null;
        this.syncControls();
      }
    }
  }

  private async useResult(action: 'analysis' | 'chart' | 'xlsx'): Promise<void> {
    const tab = this.currentTab();
    const local = tab?.resultSource;
    if (!tab || (!local && !this.live) || !tab.reusable || this.active || this.applied) return;
    if (!this.current(local ?? null)) {
      tab.reusable = false;
      this.setStatus(t('ui.sql.changed'), 'warn');
      this.syncControls();
      return;
    }

    const controller = new AbortController();
    this.active = controller;
    this.activeTabRunningId = tab.id;
    this.syncControls();
    this.setStatus(t('ui.sql.running'), 'running');
    const sqlText = tab.lastRanSql || this.editor.value;
    const options = {
      method: 'POST',
      signal: controller.signal,
      body: JSON.stringify({
        ...(this.live ? { snapshot: tab.data?.snapshot, book: this.live.book } : {
          book: local?.book,
          sheet: local?.sheet,
          document: local?.document,
          revision: local?.revision,
        }),
        sql: sqlText,
        header: tab.lastRanHeader || this.headerInput.valueAsNumber,
        output: action === 'xlsx' ? 'xlsx-download' : 'analysis',
        name: requireInput('sqlResultName').value.trim(),
      }),
    };
    const url = this.live ? '/api/database/query' : '/api/sheet/sql';
    try {
      if (action === 'xlsx') {
        const result = await this.opts.api(url, options, decodeSQLDownloadResponse);
        if (this.active !== controller || !this.current(local ?? null)) return;
        const a = document.createElement('a');
        a.href = result.downloadUrl;
        a.download = 'ExcelLens-SQL.xlsx';
        a.click();
        this.setStatus(t('ui.sql.exportDone'), 'ok');
        this.pushMessage('ok', t('ui.sql.exportDone'));
      } else {
        const result = await this.opts.api(url, options, decodeSheetSQLResponse);
        if (this.active !== controller || !this.current(local ?? null)) return;
        const source = result.resultSheet
          ? `wb:${result.resultSheet}`
          : result.sourceId
            ? `scratch:${result.sourceId}`
            : '';
        if (!source) throw new Error(t('ui.sql.changed'));
        const book = result.resultBook ?? local?.book ?? this.live?.book ?? '';
        this.close({ keepBackgroundReleased: true });
        await this.opts.analyze(source, action === 'chart', book, Boolean(result.resultBook));
      }
    } catch (error: unknown) {
      if (this.active === controller) {
        const msg = controller.signal.aborted ? t('ui.common.cancel') : errorMessage(error);
        this.setStatus(msg, controller.signal.aborted ? 'idle' : 'error');
        if (!controller.signal.aborted) this.pushMessage('error', msg);
      }
    } finally {
      if (this.active === controller) {
        this.active = null;
        this.activeTabRunningId = null;
        this.syncControls();
      }
    }
  }

  private async apply(): Promise<void> {
    const tab = this.currentTab();
    const preview = tab?.preview;
    if (!tab || !preview || !this.local?.document || this.applied) return;
    if (!this.current(tab.resultSource)) {
      tab.preview = null;
      this.setStatus(t('ui.sql.changed'), 'warn');
      this.syncControls();
      return;
    }

    const generation = this.generation;
    tab.preview = null;
    this.applied = true;
    this.syncControls();
    try {
      const ok = await this.opts.apply(preview);
      if (generation !== this.generation) return;
      if (!ok) throw new Error(t('ui.sql.changed'));
      const next = this.opts.source();
      if (next?.document?.id === this.local.document.id && next.sheet === this.local.sheet) {
        this.local = next;
      }
      tab.data = null;
      tab.reusable = false;
      tab.dirty = false;
      this.grid.clear();
      this.setStatus(t('ui.sql.applied'), 'ok');
      this.pushMessage('ok', t('ui.sql.applied'));
    } catch (error: unknown) {
      if (generation === this.generation) {
        const msg = errorMessage(error);
        this.setStatus(msg, 'error');
        this.pushMessage('error', msg);
      }
    } finally {
      if (generation === this.generation) {
        this.applied = false;
        this.syncControls();
      }
    }
  }

  // ── Schema Object Explorer ────────────────────────────────────────────────

  private syncSchemaForCurrentHeader(): void {
    if (!this.local) return;
    this.columnsBySheet.clear();
    for (const sheet of this.schemaSheets) {
      const cached = this.schemaCache.get(this.schemaCacheKey(sheet.name));
      if (cached) {
        this.columnsBySheet.set(sheet.name, cached.columns);
      }
    }
    const activeName = this.activeTableName();
    if (activeName && !this.columnsBySheet.has(activeName)) {
      void this.loadSchema(activeName, false);
    }
    for (const name of this.expandedTables) {
      if (!this.columnsBySheet.has(name)) {
        void this.loadSchema(name, false);
      }
    }
    this.renderObjectTree();
  }

  private schemaCacheKey(tableName: string): string {
    if (this.live) return `live|${tableName}`;
    const h = this.headerInput.valueAsNumber || 1;
    return `${this.local?.book ?? ''}|${this.local?.revision ?? ''}|${tableName}|${h}`;
  }

  private async loadSchema(tableName: string, force: boolean): Promise<void> {
    const key = this.schemaCacheKey(tableName);
    if (!force && (this.schemaCache.has(key) || this.schemaLoading.has(key))) return;
    const gen = this.generation;
    this.schemaLoading.add(key);
    this.schemaErrors.delete(key);
    this.renderObjectTree();

    try {
      let resp: SQLSchemaResponse;
      if (this.live) {
        const matched = this.live.tables.find(
          (tbl) => liveTableName(tbl) === tableName || tbl.name === tableName,
        );
        const target = matched ?? this.live.table;
        resp = await this.opts.api(
          '/api/database/query',
          {
            method: 'POST',
            body: JSON.stringify({
              ...this.live,
              table: target,
              output: 'schema',
            }),
          },
          decodeSQLSchemaResponse,
        );
      } else if (this.local) {
        resp = await this.opts.api(
          '/api/sheet/sql/schema',
          {
            method: 'POST',
            body: JSON.stringify({
              book: this.local.book,
              sheet: tableName,
              document: this.local.document,
              revision: this.local.revision,
              header: this.headerInput.valueAsNumber || 1,
            }),
          },
          decodeSQLSchemaResponse,
        );
      } else {
        return;
      }

      if (gen !== this.generation || !this.openState) return;
      this.schemaCache.set(key, resp);
      this.columnsBySheet.set(tableName, resp.columns);
      if (resp.sheets.length > 0) {
        this.mergeSchemaSheets(resp.sheets);
      }
    } catch {
      if (gen === this.generation && this.openState) {
        this.schemaErrors.add(key);
      }
    } finally {
      this.schemaLoading.delete(key);
      if (gen === this.generation && this.openState) {
        this.renderObjectTree();
      }
    }
  }

  private mergeSchemaSheets(incoming: readonly SQLSchemaSheet[]): void {
    const byName = new Map<string, SQLSchemaSheet>();
    for (const item of this.schemaSheets) {
      byName.set(item.name, item);
    }
    for (const item of incoming) {
      const prev = byName.get(item.name);
      byName.set(item.name, prev ? { ...prev, ...item } : item);
    }
    this.schemaSheets = [...byName.values()];
  }

  private buildCompletionContext(): SQLCompletionContext {
    return {
      activeSheet: this.activeTableName(),
      sheets: this.schemaSheets,
      columnsBySheet: this.columnsBySheet,
      isLive: Boolean(this.live),
    };
  }

  private renderObjectTree(): void {
    const host = requireEl('sqlObjectTree');
    const filter = requireInput('sqlObjectFilter').value.trim().toLocaleLowerCase();
    const activeName = this.activeTableName();
    const frag = document.createDocumentFragment();
    let visibleTables = 0;

    for (const sheet of this.schemaSheets) {
      const key = this.schemaCacheKey(sheet.name);
      const schema = this.schemaCache.get(key);
      const loading = this.schemaLoading.has(key);
      const failed = this.schemaErrors.has(key);
      const isCurrent = sheet.name === activeName;

      const sheetMatches = !filter || sheet.name.toLocaleLowerCase().includes(filter);
      const matchingCols = (schema?.columns ?? []).filter((col) => {
        if (!filter || sheetMatches) return true;
        return (
          col.name.toLocaleLowerCase().includes(filter) ||
          col.code.toLocaleLowerCase().includes(filter)
        );
      });

      if (!sheetMatches && matchingCols.length === 0) continue;
      visibleTables++;

      const expanded = this.expandedTables.has(sheet.name) || (Boolean(filter) && matchingCols.length > 0);

      const group = document.createElement('div');
      group.className = isCurrent ? 'sql-tree-table is-active-table' : 'sql-tree-table';
      group.setAttribute('role', 'treeitem');
      group.setAttribute('aria-expanded', String(expanded));

      const row = document.createElement('div');
      row.className = 'sql-tree-row';

      const toggleBtn = document.createElement('button');
      toggleBtn.type = 'button';
      toggleBtn.className = 'sql-tree-toggle';
      toggleBtn.append(makeSvgIcon(expanded ? 'i-chevron-down' : 'i-chevron-right', 'icon-small'));
      toggleBtn.append(makeSvgIcon('i-header', 'icon-small sql-tree-tbl-icon'));

      const nameSpan = document.createElement('span');
      nameSpan.className = 'sql-tree-name';
      nameSpan.textContent = sheet.name;
      nameSpan.title = sheet.name;
      toggleBtn.append(nameSpan);

      const rowsCount = schema?.totalRows ?? sheet.rows;
      const colsCount = schema?.totalColumns ?? sheet.columns;
      if (rowsCount !== undefined || colsCount !== undefined) {
        const meta = document.createElement('span');
        meta.className = 'sql-tree-meta';
        meta.textContent =
          rowsCount !== undefined && colsCount !== undefined
            ? `${rowsCount.toLocaleString(interfaceLocale())}×${colsCount}`
            : rowsCount !== undefined
              ? rowsCount.toLocaleString(interfaceLocale())
              : `${colsCount ?? 0}C`;
        toggleBtn.append(meta);
      }

      toggleBtn.addEventListener('click', () => {
        if (this.expandedTables.has(sheet.name)) {
          this.expandedTables.delete(sheet.name);
        } else {
          this.expandedTables.add(sheet.name);
          void this.loadSchema(sheet.name, false);
        }
        this.renderObjectTree();
      });

      toggleBtn.addEventListener('dblclick', (event) => {
        event.preventDefault();
        const ref = isCurrent ? 'sheet' : quoteIdentifier(sheet.name);
        this.insertAtCursor(ref);
      });

      const actions = document.createElement('div');
      actions.className = 'sql-tree-actions';

      const previewBtn = document.createElement('button');
      previewBtn.type = 'button';
      previewBtn.className = 'sql-tree-act';
      previewBtn.title = t('ui.sql.previewTable');
      previewBtn.setAttribute('aria-label', t('ui.sql.previewTable'));
      previewBtn.append(makeSvgIcon('i-play', 'icon-small'));
      previewBtn.addEventListener('click', (event) => {
        event.stopPropagation();
        const target = isCurrent ? 'sheet' : quoteIdentifier(sheet.name);
        this.setEditorSQL(`SELECT * FROM ${target} LIMIT 100`);
        void this.run(0, false);
      });
      actions.append(previewBtn);

      if (!isCurrent) {
        const joinBtn = document.createElement('button');
        joinBtn.type = 'button';
        joinBtn.className = 'sql-tree-act';
        joinBtn.title = t('ui.sql.insertJoin');
        joinBtn.setAttribute('aria-label', t('ui.sql.insertJoin'));
        joinBtn.append(makeSvgIcon('i-link', 'icon-small'));
        joinBtn.addEventListener('click', (event) => {
          event.stopPropagation();
          const activeCols = this.columnsBySheet.get(activeName);
          const colRef = activeCols?.[0]?.name
            ? quoteIdentifier(activeCols[0].name)
            : this.live
              ? 'id'
              : 'C1';
          this.insertAtCursor(
            `\nLEFT JOIN ${quoteIdentifier(sheet.name)} AS r ON l.${colRef} = r.${colRef}`,
          );
        });
        actions.append(joinBtn);
      }

      row.append(toggleBtn, actions);
      group.append(row);

      if (expanded) {
        const colList = document.createElement('div');
        colList.className = 'sql-tree-cols';
        colList.setAttribute('role', 'group');

        if (loading && !schema) {
          const note = document.createElement('div');
          note.className = 'sql-tree-note';
          note.textContent = t('ui.sql.loadingSchema');
          colList.append(note);
        } else if (failed && !schema) {
          const note = document.createElement('div');
          note.className = 'sql-tree-note is-error';
          note.textContent = t('ui.sql.schemaError');
          colList.append(note);
        } else {
          // Virtual _row column for local sheets
          if (this.local && (!filter || '_row'.includes(filter) || sheetMatches)) {
            const vRow = document.createElement('button');
            vRow.type = 'button';
            vRow.className = 'sql-tree-col is-virtual';
            const codeEl = document.createElement('span');
            codeEl.className = 'sql-col-code';
            codeEl.textContent = '_row';
            const labelEl = document.createElement('span');
            labelEl.className = 'sql-col-name';
            labelEl.textContent = t('ui.sql.rowVirtualCol');
            vRow.append(codeEl, labelEl);
            vRow.addEventListener('dblclick', () => this.insertAtCursor('_row'));
            colList.append(vRow);
          }

          for (const col of matchingCols) {
            const colBtn = document.createElement('button');
            colBtn.type = 'button';
            colBtn.className = col.duplicate ? 'sql-tree-col is-duplicate' : 'sql-tree-col';
            colBtn.title = col.duplicate
              ? `${col.name} (${col.code}) · ${t('ui.sql.duplicateCol')}`
              : col.code && col.code !== col.name
                ? `${col.name} (${col.code})`
                : col.name;

            if (col.code && this.local) {
              const codeEl = document.createElement('span');
              codeEl.className = 'sql-col-code';
              codeEl.textContent = col.code;
              colBtn.append(codeEl);
            }

            const nameEl = document.createElement('span');
            nameEl.className = 'sql-col-name';
            nameEl.textContent = col.name || col.code;
            colBtn.append(nameEl);

            if (col.duplicate) {
              const dupDot = document.createElement('span');
              dupDot.className = 'sql-col-dup-dot';
              dupDot.setAttribute('aria-hidden', 'true');
              colBtn.append(dupDot);
            }

            const badge = typeBadgeInfo(col.type);
            if (badge.code) {
              const typeEl = document.createElement('span');
              typeEl.className = `sql-col-type is-${col.type ?? 'mixed'}`;
              typeEl.textContent = badge.code;
              typeEl.title = badge.title;
              colBtn.append(typeEl);
            }

            colBtn.addEventListener('dblclick', () => {
              const preferred = col.duplicate && col.code ? col.code : col.name || col.code;
              this.insertAtCursor(quoteIdentifier(preferred));
            });

            colList.append(colBtn);
          }
        }
        group.append(colList);
      }
      frag.append(group);
    }

    if (visibleTables === 0) {
      const empty = document.createElement('div');
      empty.className = 'sql-side-empty';
      empty.textContent = t('ui.sql.noObjects');
      frag.append(empty);
    }
    host.replaceChildren(frag);
  }

  // ── Saved Views ───────────────────────────────────────────────────────────

  private clearViews(): void {
    this.views = [];
    this.pendingDeleteView = null;
    requireInput('sqlName').value = '';
    this.renderViews();
  }

  private renderViews(): void {
    const host = requireEl('sqlViewsList');
    const frag = document.createDocumentFragment();
    if (this.views.length === 0) {
      const empty = document.createElement('div');
      empty.className = 'sql-side-empty';
      empty.textContent = t('ui.sql.noViews');
      frag.append(empty);
      host.replaceChildren(frag);
      return;
    }

    for (const view of this.views) {
      const item = document.createElement('div');
      item.className = 'sql-view-item';

      const loadBtn = document.createElement('button');
      loadBtn.type = 'button';
      loadBtn.className = 'sql-view-load';

      const nameEl = document.createElement('strong');
      nameEl.className = 'sql-view-name';
      nameEl.textContent = view.name;

      const sqlEl = document.createElement('span');
      sqlEl.className = 'sql-view-preview';
      sqlEl.textContent = view.sql.replace(/\s+/g, ' ').trim();

      loadBtn.append(nameEl, sqlEl);
      loadBtn.addEventListener('click', () => {
        this.pendingDeleteView = null;
        const tab = this.currentTab();
        const prevHeader = tab?.header ?? 1;
        this.headerInput.value = String(view.header);
        if (tab) tab.header = view.header;
        requireInput('sqlName').value = view.name;
        this.setEditorSQL(view.sql);
        if (this.local && view.header !== prevHeader) {
          this.syncSchemaForCurrentHeader();
        }
        this.editor.focus();
      });

      const actions = document.createElement('div');
      actions.className = 'sql-view-actions';

      if (this.pendingDeleteView === view.name) {
        const confirmBtn = document.createElement('button');
        confirmBtn.type = 'button';
        confirmBtn.className = 'sql-view-confirm';
        confirmBtn.title = t('ui.sql.confirmDelete');
        confirmBtn.setAttribute('aria-label', t('ui.sql.confirmDelete'));
        confirmBtn.append(makeSvgIcon('i-check', 'icon-small'));
        confirmBtn.addEventListener('click', (event) => {
          event.stopPropagation();
          this.pendingDeleteView = null;
          void this.manageViews('delete', view.name);
        });

        const cancelBtn = document.createElement('button');
        cancelBtn.type = 'button';
        cancelBtn.className = 'sql-view-cancel';
        cancelBtn.title = t('ui.common.cancel');
        cancelBtn.setAttribute('aria-label', t('ui.common.cancel'));
        cancelBtn.append(makeSvgIcon('i-x', 'icon-small'));
        cancelBtn.addEventListener('click', (event) => {
          event.stopPropagation();
          this.pendingDeleteView = null;
          this.renderViews();
        });
        actions.append(confirmBtn, cancelBtn);
      } else {
        const delBtn = document.createElement('button');
        delBtn.type = 'button';
        delBtn.className = 'sql-view-del';
        delBtn.title = t('ui.sql.remove');
        delBtn.setAttribute('aria-label', t('ui.sql.remove'));
        delBtn.append(makeSvgIcon('i-trash', 'icon-small'));
        delBtn.addEventListener('click', (event) => {
          event.stopPropagation();
          this.pendingDeleteView = view.name;
          this.renderViews();
        });
        actions.append(delBtn);
      }

      item.append(loadBtn, actions);
      frag.append(item);
    }

    host.replaceChildren(frag);
  }

  private async manageViews(action: 'save' | 'delete' | 'list', deleteName?: string): Promise<void> {
    const l = this.local;
    if (!l || !this.current()) return;
    if (action === 'save' && !this.headerInput.reportValidity()) return;
    const request = ++this.viewRequest;
    const name = action === 'delete' ? (deleteName ?? '') : requireInput('sqlName').value.trim();
    if (action !== 'list' && !name) {
      requireInput('sqlName').focus();
      return;
    }

    try {
      const data = await this.opts.api(
        '/api/sheet/sql/views',
        {
          method: 'POST',
          body: JSON.stringify({
            book: l.book,
            action,
            view: {
              name,
              sheet: l.sheet,
              sql: this.editor.value,
              header: this.headerInput.valueAsNumber,
            },
          }),
        },
        decodeSQLViewsResponse,
      );
      if (request !== this.viewRequest || l !== this.local || !this.current()) return;
      this.views = data.views;
      this.renderViews();
      if (action === 'save') {
        const msg = t('ui.sql.viewSaved', { name });
        this.setStatus(msg, 'ok');
        this.pushMessage('ok', msg);
      } else if (action === 'delete') {
        const msg = t('ui.sql.viewDeleted', { name });
        this.setStatus(msg, 'ok');
        this.pushMessage('ok', msg);
      }
    } catch (error: unknown) {
      if (request === this.viewRequest && l === this.local) {
        const msg = errorMessage(error);
        this.setStatus(msg, 'error');
        this.pushMessage('error', msg);
      }
    }
  }

  // ── Query History & Messages Log ──────────────────────────────────────────

  private renderHistory(): void {
    const host = requireEl('sqlHistoryList');
    const frag = document.createDocumentFragment();
    if (this.history.length === 0) {
      const empty = document.createElement('div');
      empty.className = 'sql-side-empty';
      empty.textContent = t('ui.sql.noHistory');
      frag.append(empty);
      host.replaceChildren(frag);
      return;
    }

    for (const entry of this.history) {
      const btn = document.createElement('button');
      btn.type = 'button';
      btn.className = 'sql-history-item';

      const top = document.createElement('div');
      top.className = 'sql-history-head';

      const dot = document.createElement('span');
      dot.className = entry.ok ? 'sql-hist-dot is-ok' : 'sql-hist-dot is-error';

      const time = document.createElement('span');
      time.className = 'sql-hist-time';
      time.textContent = entry.time;

      const meta = document.createElement('span');
      meta.className = 'sql-hist-meta';
      meta.textContent = entry.ok
        ? `${entry.rows} · ${entry.elapsedMs} ms`
        : `${entry.elapsedMs} ms`;

      top.append(dot, time, meta);

      const sqlLine = document.createElement('div');
      sqlLine.className = 'sql-history-sql';
      sqlLine.textContent = entry.sql.replace(/\s+/g, ' ').trim();

      btn.append(top, sqlLine);
      btn.addEventListener('click', () => {
        this.setEditorSQL(entry.sql);
        this.editor.focus();
      });
      btn.addEventListener('dblclick', () => {
        this.setEditorSQL(entry.sql);
        void this.run(0, false);
      });
      frag.append(btn);
    }

    host.replaceChildren(frag);
  }

  private jumpToMessageLocation(loc: MessageLocation): void {
    if (this.tabs.some((tab) => tab.id === loc.tabId) && this.activeTabId !== loc.tabId) {
      this.switchTab(loc.tabId);
    }
    const idx = Math.max(0, Math.min(this.editor.value.length, loc.charIndex));
    this.editor.focus();
    this.editor.setSelectionRange(idx, idx);
    const targetTop = Math.max(0, (loc.line - 2) * 21);
    this.editor.scrollTop = targetTop;
    this.highlightLayer.scrollTop = targetTop;
    this.lineNumbers.scrollTop = targetTop;
    this.updateCursorStatus();
  }

  private renderMessages(): void {
    const host = requireEl('sqlMessagesList');
    const frag = document.createDocumentFragment();
    if (this.messages.length === 0) {
      const empty = document.createElement('div');
      empty.className = 'sql-results-empty';
      empty.textContent = t('ui.sql.noMessages');
      frag.append(empty);
      host.replaceChildren(frag);
      return;
    }

    for (const msg of this.messages) {
      const row = document.createElement('div');
      row.className = `sql-msg-row is-${msg.tone}`;

      const time = document.createElement('span');
      time.className = 'sql-msg-time';
      time.textContent = msg.time;

      const dot = document.createElement('span');
      dot.className = `sql-msg-dot is-${msg.tone}`;

      const body = document.createElement('div');
      body.className = 'sql-msg-body';

      const text = document.createElement('div');
      text.className = 'sql-msg-text';
      text.textContent = msg.text;

      if (msg.location) {
        const loc = msg.location;
        const head = document.createElement('div');
        head.className = 'sql-msg-head';

        const jumpBtn = document.createElement('button');
        jumpBtn.type = 'button';
        jumpBtn.className = 'sql-msg-loc';
        jumpBtn.textContent = `L${loc.line}:C${loc.column}`;
        jumpBtn.title = t('ui.sql.jumpError');
        jumpBtn.addEventListener('click', () => {
          this.jumpToMessageLocation(loc);
        });

        head.append(text, jumpBtn);
        body.append(head);
      } else {
        body.append(text);
      }

      if (msg.detail) {
        const detail = document.createElement('code');
        detail.className = 'sql-msg-sql';
        detail.textContent = msg.detail.replace(/\s+/g, ' ').trim();
        body.append(detail);
      }

      row.append(time, dot, body);
      frag.append(row);
    }

    host.replaceChildren(frag);
  }
}
