/**
 * Full-viewport Navicat-grade SQL Workbench controller facade.
 * Orchestrates multi-tab query lifecycle, execution/freeze/pagination/export,
 * result grid, execution plan, and delegates Object Explorer, Editor Pane,
 * Saved Views, and Activity Log to dedicated sub-modules.
 */
import type { DBConfig } from '../contracts/features.ts';
import {
  browserClipboard,
  queryDialog,
  requireButton,
  requireEl,
  requireInput,
  requireSelect,
} from '../core/dom.ts';
import { errorMessage } from '../core/display-format.ts';
import { t } from '../core/i18n.ts';
import {
  decodeSQLDownloadResponse,
  decodeSheetSQLResponse,
} from '../core/http-decoders.generated.ts';
import {
  cursorLineColumn,
  extractActiveStatement,
  isSelectStatement,
  parseSQLErrorByteOffset,
  utf8ByteOffsetToCharIndex,
} from './sql-format.ts';
import { clearTokenizeCache, quoteAlways } from './sql-highlight.ts';
import {
  formatNativePlan,
  planBadgeSummary,
  renderSQLPlan,
} from './sql-plan-view.ts';
import {
  SQLResultGrid,
  type SQLSelectedCell,
} from './sql-result-grid.ts';
import {
  buildExampleSQL,
  SQLEditorPane,
} from './sql-editor-pane.ts';
import { SQLObjectExplorer } from './sql-object-explorer.ts';
import {
  SQLActivityLog,
  SQLViewsPanel,
} from './sql-sidebar-panels.ts';
import {
  DEFAULT_QUERY,
  MAX_TABS,
  liveTableName,
  makeSvgIcon,
  nowTimeStamp,
  type LiveContext,
  type LiveTable,
  type MessageAction,
  type MessageLocation,
  type OutputTabName,
  type QueryTab,
  type SQLPanelOptions,
  type SQLSource,
  type SideTabName,
  type StatusTone,
} from './sql-types.ts';

export type {
  LiveTable,
  SQLDownloadResponse,
  SQLPanelOptions,
  SQLSchemaResponse,
  SQLSource,
  SQLViewsResponse,
  SheetSQLResponse,
} from './sql-types.ts';

export class SQLPanel {
  private readonly root = requireEl('sqlWorkbench');
  private readonly bodyLayout = requireEl('sqlBodyLayout');
  private readonly headerInput = requireInput('sqlHeader');
  private readonly resultFilter = requireInput('sqlResultFilter');

  private readonly opts: SQLPanelOptions;
  private readonly grid: SQLResultGrid;
  private readonly objectExplorer: SQLObjectExplorer;
  private readonly editorPane: SQLEditorPane;
  private readonly viewsPanel: SQLViewsPanel;
  private readonly activityLog: SQLActivityLog;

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

  private fields: readonly string[] = [];
  private applied = false;
  private generation = 0;
  private sidebarCollapsed = false;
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
        this.editorPane.setEditorSQL(`SELECT * FROM sheet ORDER BY ${quoteAlways(columnName)}`);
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

    this.objectExplorer = new SQLObjectExplorer({
      api: opts.api,
      getLocal: () => this.local,
      getLive: () => this.live,
      getHeaderRow: () => this.headerInput.valueAsNumber || 1,
      getGeneration: () => this.generation,
      isOpen: () => this.openState,
      activeTableName: () => this.activeTableName(),
      onInsert: (text) => this.editorPane.insertAtCursor(text),
      onPreviewTable: (sql) => {
        this.editorPane.setEditorSQL(sql);
        void this.run(0, false);
      },
    });

    this.editorPane = new SQLEditorPane({
      getCompletionContext: () => this.objectExplorer.buildCompletionContext(),
      getErrorLine: () => this.currentTab()?.errorLine ?? null,
      isBusy: () => Boolean(this.active) || this.applied,
      isSidebarCollapsed: () => this.sidebarCollapsed,
      onChange: () => {
        const tab = this.currentTab();
        if (tab) {
          tab.sql = this.editorPane.value;
          tab.errorLine = null;
        }
        this.markCurrentTabDirty();
      },
      onRun: (selectedOnly) => {
        void this.run(0, selectedOnly);
      },
    });

    this.viewsPanel = new SQLViewsPanel({
      api: opts.api,
      getLocal: () => this.local,
      isCurrent: () => this.current(),
      getEditorSQL: () => this.editorPane.value,
      getHeaderInput: () => this.headerInput,
      onLoadView: (view) => {
        const tab = this.currentTab();
        const prevHeader = tab?.header ?? 1;
        this.headerInput.value = String(view.header);
        if (tab) tab.header = view.header;
        this.editorPane.setEditorSQL(view.sql);
        if (this.local && view.header !== prevHeader) {
          this.objectExplorer.syncSchemaForHeader();
        }
        this.editorPane.focus();
      },
      onStatus: (msg, tone) => {
        this.setStatus(msg, tone);
        this.activityLog.pushMessage(tone, msg);
      },
    });

    this.activityLog = new SQLActivityLog({
      isMessagesTabActive: () => this.currentTab()?.outputTab === 'messages',
      isActionValid: (action) => this.isMessageActionValid(action),
      onBadgesChange: () => this.syncOutputBadges(),
      onSelectHistory: (sql, runNow) => {
        this.editorPane.setEditorSQL(sql);
        if (runNow) {
          void this.run(0, false);
        } else {
          this.editorPane.focus();
        }
      },
      onJumpToLocation: (loc) => this.jumpToMessageLocation(loc),
      onMessageAction: (action) => this.runMessageAction(action),
    });

    this.onDocumentKeyDown = (event: KeyboardEvent): void => {
      if (!this.openState) return;
      if (event.key !== 'Escape') return;
      if (document.querySelector('dialog[open]')) return;
      if (this.editorPane.isAutocompleteOpen()) {
        event.preventDefault();
        this.editorPane.dismissAutocomplete();
        return;
      }
      event.preventDefault();
      this.close();
    };
    document.addEventListener('keydown', this.onDocumentKeyDown);

    this.bindControls();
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
    void this.viewsPanel.manage('list');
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
    this.root.hidden = true;
    document.body.classList.remove('sql-workbench-mode');
    // Clear credentials and session data cleanly on close.
    this.local = null;
    this.live = null;
    this.fields = [];
    for (const tab of this.tabs) this.releaseSnapshot(tab.data?.snapshot);
    this.tabs = [];
    this.activeTabId = 0;
    this.objectExplorer.clear();
    this.grid.clear();
    this.editorPane.clear();
    clearTokenizeCache();
    this.activityLog.clearActions();
    this.viewsPanel.resetForClose();
    requireEl('sqlPlanKpis').replaceChildren();
    requireEl('sqlPlanSteps').replaceChildren();
    requireEl('sqlNativePlan').textContent = '';
    requireEl('sqlTabList').replaceChildren();
    this.opts.onOpenChange?.(false, options?.keepBackgroundReleased);
  }

  reset(): void {
    if (this.openState) {
      this.close();
    }
    this.activityLog.reset();
  }

  releaseHiddenResources(): void {
    clearTokenizeCache();
    if (this.openState) {
      this.grid.clear();
      this.editorPane.releaseHighlight();
      this.hiddenReleased = true;
      return;
    }
    this.grid.clear();
    this.objectExplorer.releaseHidden();
    this.editorPane.releaseHighlight();
  }

  restoreVisibleResources(): void {
    if (!this.openState || !this.hiddenReleased) return;
    this.hiddenReleased = false;
    this.editorPane.restoreHighlight();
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

    for (const btn of requireEl('sqlSideTabs').querySelectorAll<HTMLButtonElement>('[data-sql-side-tab]')) {
      btn.addEventListener('click', () => {
        const name = btn.dataset.sqlSideTab;
        if (name === 'objects' || name === 'views' || name === 'history') {
          this.selectSideTab(name);
        }
      });
    }

    // Editor toolbar buttons
    requireButton('sqlRun').addEventListener('click', () => {
      void this.run(0, false);
    });
    requireButton('sqlFreeze').addEventListener('click', () => {
      const tab = this.currentTab();
      if (!tab || !this.live) return;
      const useLastRan =
        !tab.dirty && tab.data?.command === 'SELECT' && !tab.data.snapshot && Boolean(tab.lastRanSql);
      void this.run(0, false, useLastRan ? tab.lastRanSql : undefined, true);
    });
    requireButton('sqlRunSelected').addEventListener('click', () => {
      void this.run(0, true);
    });
    requireButton('sqlStop').addEventListener('click', () => {
      this.active?.abort();
    });
    requireButton('sqlFormat').addEventListener('click', () => {
      this.editorPane.formatCurrentSQL();
    });
    requireButton('sqlClearEditor').addEventListener('click', () => {
      this.editorPane.setEditorSQL('');
      this.editorPane.focus();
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
      this.objectExplorer.reloadActiveHeader();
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
    this.activityLog.markMessagesRead();
    this.viewsPanel.clear();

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

    // Create initial tab
    const initialSQL = this.local && this.local.columns > 128 ? 'DESCRIBE sheet' : DEFAULT_QUERY;
    this.createTabObject(initialSQL);
    this.renderTabs();
    this.restoreActiveTab();

    this.objectExplorer.initForOpen();
    this.activityLog.renderHistory();
    this.activityLog.renderMessages();

    this.root.hidden = false;
    document.body.classList.add('sql-workbench-mode');
    this.opts.onOpenChange?.(true);
    this.editorPane.focus();
    void this.run(0, false);
  }

  private activeTableName(): string {
    if (this.local) return this.local.sheet;
    if (this.live) return liveTableName(this.live.table);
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
      this.objectExplorer.syncSchemaForHeader();
    }
    this.editorPane.focus();
  }

  private switchTab(tabId: number): void {
    if (tabId === this.activeTabId) return;
    const prevHeader = this.currentTab()?.header ?? 1;
    this.captureCurrentTabInputs();
    this.activeTabId = tabId;
    this.editorPane.dismissAutocomplete();
    this.renderTabs();
    this.restoreActiveTab();
    if (this.local && (this.currentTab()?.header ?? 1) !== prevHeader) {
      this.objectExplorer.syncSchemaForHeader();
    }
    this.editorPane.focus();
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
      this.activityLog.clearActions(tabId);
      this.renderTabs();
      this.restoreActiveTab();
      return;
    }
    this.tabs.splice(idx, 1);
    if (this.activeTabId === tabId) {
      const neighbor = this.tabs[Math.min(idx, this.tabs.length - 1)];
      if (neighbor) this.activeTabId = neighbor.id;
    }
    this.activityLog.clearActions(tabId);
    this.renderTabs();
    this.restoreActiveTab();
    if (this.local && (this.currentTab()?.header ?? 1) !== prevHeader) {
      this.objectExplorer.syncSchemaForHeader();
    }
  }

  private captureCurrentTabInputs(): void {
    const tab = this.currentTab();
    if (!tab) return;
    tab.sql = this.editorPane.value;
    const h = this.headerInput.valueAsNumber;
    if (Number.isFinite(h) && h >= 1) tab.header = Math.floor(h);
    tab.filterText = this.resultFilter.value;
  }

  private restoreActiveTab(): void {
    const tab = this.currentTab();
    if (!tab) return;
    this.hiddenReleased = false;
    this.headerInput.value = String(tab.header);
    this.resultFilter.value = tab.filterText;
    this.editorPane.restoreSQL(tab.sql);
    if (tab.preview && !this.current(tab.resultSource)) {
      tab.preview = null;
    }
    this.syncTabCapabilities(tab);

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
      this.activityLog.markMessagesRead();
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

  private syncTabCapabilities(tab: QueryTab): void {
    tab.more = Boolean(tab.data && tab.data.more && !tab.data.orderRequired);
    tab.reusable = Boolean(
      tab.data &&
        !tab.dirty &&
        tab.data.command === 'SELECT' &&
        !tab.data.missing &&
        (!this.live || tab.data.snapshot) &&
        (this.live || this.current(tab.resultSource)),
    );
  }

  private markCurrentTabDirty(): void {
    const tab = this.currentTab();
    if (!tab) return;
    // Non-destructive edit: preserve existing result table for reference while
    // invalidating edit-apply preview and export/analyze reuse until re-run.
    const hadResults = tab.data !== null;
    const prevDirty = tab.dirty;
    tab.dirty =
      hadResults &&
      (tab.sql.trim() !== tab.lastRanSql.trim() ||
        (Boolean(this.local) && tab.header !== tab.lastRanHeader));
    if (tab.dirty || !hadResults) {
      tab.reusable = false;
      tab.preview = null;
    } else {
      this.syncTabCapabilities(tab);
    }
    if (tab.dirty !== prevDirty) {
      this.renderTabs();
    }
    this.syncControls();
  }

  private applyExample(): void {
    const select = requireSelect('sqlExample');
    const kind = select.value;
    select.value = '';
    if (!kind) return;

    const activeCols = this.objectExplorer.getColumns(this.activeTableName());
    const firstColumnName = activeCols?.[0]?.name || this.fields[0] || (this.live ? 'id' : 'C1');
    const live = this.live;
    const otherLive = live?.tables.find(
      (table) => table.schema !== live.table.schema || table.name !== live.table.name,
    );
    const otherTableName =
      this.local?.sheets.find((name) => name !== this.local?.sheet) ??
      (otherLive ? liveTableName(otherLive) : '');

    const sql = buildExampleSQL({
      kind,
      firstColumnName,
      otherTableName,
      isLive: Boolean(this.live),
    });
    if (sql) {
      this.editorPane.setEditorSQL(sql);
      this.editorPane.focus();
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

  private syncControls(): void {
    const tab = this.currentTab();
    const busy = Boolean(this.active) || this.applied;
    const hasRows = (tab?.data?.rows.length ?? 0) > 0;
    const hasSelection = this.editorPane.hasSelection();

    this.editorPane.setReadOnly(this.applied);
    requireEl('sqlResults').setAttribute('aria-busy', String(busy));

    const freeze = requireButton('sqlFreeze');
    const currentFrozen = Boolean(tab?.data?.snapshot && !tab.dirty);
    const freezeTarget =
      !tab?.dirty && tab?.data?.command === 'SELECT' && !tab.data.snapshot && tab.lastRanSql
        ? tab.lastRanSql
        : this.editorPane.value;
    freeze.hidden = !this.live || currentFrozen;
    freeze.disabled = busy || !isSelectStatement(freezeTarget);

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
      busy || !this.local || !isSelectStatement(this.editorPane.value);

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
    const msgCount = this.activityLog.getMessageCount();
    if (msgCount > 0) {
      msgBadge.textContent = String(msgCount);
      msgBadge.dataset.tone = this.activityLog.getUnreadErrorCount() > 0 ? 'error' : 'neutral';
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

  private jumpToMessageLocation(loc: MessageLocation): void {
    if (this.tabs.some((tab) => tab.id === loc.tabId) && this.activeTabId !== loc.tabId) {
      this.switchTab(loc.tabId);
    }
    this.editorPane.jumpToLocation(loc.line, loc.charIndex);
  }

  private isMessageActionValid(action: MessageAction): boolean {
    return (
      this.openState &&
      Boolean(this.live) &&
      action.generation === this.generation &&
      this.tabs.some((tab) => tab.id === action.tabId)
    );
  }

  private runMessageAction(action: MessageAction): void {
    if (
      this.active ||
      this.applied ||
      !this.live ||
      action.generation !== this.generation ||
      !this.activityLog.hasAction(action)
    ) {
      return;
    }
    const target = this.tabs.find((tab) => tab.id === action.tabId);
    if (!target) return;
    if (this.activeTabId !== target.id) {
      this.switchTab(target.id);
    }
    void this.run(0, false, action.sql, true);
  }

  private async run(page: number, selectedOnly = false, explicitSQL?: string, freeze = false): Promise<void> {
    const tab = this.currentTab();
    if (!tab || this.applied || page < 0) return;

    const editorValue = this.editorPane.value;
    let queryText: string;
    let baseCharOffset: number;
    if (explicitSQL !== undefined) {
      queryText = explicitSQL;
      const found = editorValue.indexOf(explicitSQL);
      baseCharOffset = found >= 0 ? found : 0;
    } else if (selectedOnly) {
      const extracted = extractActiveStatement(
        editorValue,
        this.editorPane.selectionStart,
        this.editorPane.selectionEnd,
      );
      queryText = extracted.sql;
      if (extracted.selected) {
        const selStart = Math.min(this.editorPane.selectionStart, this.editorPane.selectionEnd);
        const selEnd = Math.max(this.editorPane.selectionStart, this.editorPane.selectionEnd);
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
      this.activityLog.pushMessage('warn', t('ui.sql.changed'));
      this.syncControls();
      return;
    }

    if (this.local && !this.headerInput.reportValidity()) return;

    const runSource = this.local;
    const runHeader = explicitSQL !== undefined && !freeze ? tab.lastRanHeader : this.local
      ? Math.floor(this.headerInput.valueAsNumber || tab.header || 1)
      : tab.header;

    if (this.active) {
      const prevRunning =
        this.activeTabRunningId !== null && this.activeTabRunningId !== tab.id
          ? this.tabs.find((item) => item.id === this.activeTabRunningId)
          : undefined;
      this.active.abort();
      if (prevRunning) {
        this.syncTabCapabilities(prevRunning);
        this.setStatus(t('ui.common.cancel'), 'idle', prevRunning);
      }
    }
    const controller = new AbortController();
    this.active = controller;
    this.activeTabRunningId = tab.id;
    tab.reusable = false;
    tab.preview = null;
    tab.more = false;
    tab.errorLine = null;
    this.editorPane.syncErrorLine();
    this.syncControls();
    this.setStatus(t('ui.sql.running'), 'running');

    const started = performance.now();
    try {
      const snapshot = explicitSQL !== undefined && !freeze ? tab.data?.snapshot : undefined;
      const body = this.live
        ? snapshot
          ? { snapshot }
          : { ...this.live, ...(freeze ? { output: 'capture' } : { keepPreview: true }) }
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

      const releaseOrphanSnapshot = (): void => {
        if (data.snapshot && data.snapshot !== tab.data?.snapshot) {
          this.releaseSnapshot(data.snapshot);
        }
      };
      if (this.active !== controller || !this.tabs.includes(tab)) {
        releaseOrphanSnapshot();
        return;
      }
      if (controller.signal.aborted) {
        releaseOrphanSnapshot();
        this.syncTabCapabilities(tab);
        this.setStatus(t('ui.common.cancel'), 'idle', tab);
        this.activityLog.pushMessage('idle', t('ui.common.cancel'), queryText);
        return;
      }
      if (!this.current()) {
        releaseOrphanSnapshot();
        throw new Error(t('ui.sql.changed'));
      }

      const elapsed = Math.round(performance.now() - started);
      const prevDirty = tab.dirty;
      tab.page = page;
      if (tab.data?.snapshot !== data.snapshot) this.releaseSnapshot(tab.data?.snapshot);
      tab.data = data;
      tab.elapsedMs = elapsed;
      tab.lastRanSql = queryText;
      tab.lastRanHeader = runHeader;
      tab.resultSource = runSource;
      tab.dirty =
        tab.sql.trim() !== queryText.trim() ||
        (Boolean(this.local) && tab.header !== runHeader);
      this.syncTabCapabilities(tab);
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
        this.activityLog.pushMessage('warn', msg, queryText);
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
        this.activityLog.pushMessage(tone, full, queryText);
      }

      if (page === 0) {
        this.activityLog.pushHistory({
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
        if (tab.outputTab === 'messages') {
          this.selectOutputTab('results');
        }
        this.renderTabs();
        this.syncOutputBadges();
      } else if (tab.dirty !== prevDirty) {
        this.renderTabs();
      }
    } catch (error: unknown) {
      if (this.active !== controller) return;
      const elapsed = Math.round(performance.now() - started);
      const prevDirty = tab.dirty;
      tab.dirty =
        tab.data !== null &&
        (tab.sql.trim() !== tab.lastRanSql.trim() ||
          (Boolean(this.local) && tab.header !== tab.lastRanHeader));
      this.syncTabCapabilities(tab);
      if (tab.dirty !== prevDirty) {
        this.renderTabs();
      }
      if (controller.signal.aborted) {
        this.setStatus(t('ui.common.cancel'), 'idle', tab);
        this.activityLog.pushMessage('idle', t('ui.common.cancel'), queryText);
      } else {
        const msg = errorMessage(error);
        let location: MessageLocation | undefined;
        const byteOffset = parseSQLErrorByteOffset(msg);
        if (byteOffset !== null) {
          const relCharIdx = utf8ByteOffsetToCharIndex(queryText, byteOffset);
          const sourceText = this.currentTab() === tab ? this.editorPane.value : tab.sql;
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
            this.editorPane.syncErrorLine();
          }
        }
        const action: MessageAction | undefined =
          this.live &&
          error instanceof Error &&
          'code' in error &&
          error.code === 'service.databaseQuery.previewMemoryBudgetExceeded' &&
          isSelectStatement(queryText)
            ? { label: t('ui.sql.freezeQuery'), tabId: tab.id, sql: queryText, generation: this.generation }
            : undefined;
        this.setStatus(msg, 'error', tab);
        this.activityLog.pushMessage('error', msg, queryText, location, action);
        if (page === 0) {
          this.activityLog.pushHistory({
            sql: queryText,
            ok: false,
            rows: 0,
            elapsedMs: elapsed,
            time: nowTimeStamp(),
            error: msg,
          });
        }
        // Surface error clearly in Messages tab when no results exist yet or an action is offered.
        if (this.currentTab() === tab && (!tab.data || Boolean(action))) {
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
            sql: tab.lastRanSql || this.editorPane.value,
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
        this.activityLog.pushMessage('ok', t('ui.sql.planNativeTitle'), native.slice(0, 120));
      }
    } catch (error: unknown) {
      if (this.active === controller) {
        const msg = controller.signal.aborted ? t('ui.common.cancel') : errorMessage(error);
        this.setStatus(msg, controller.signal.aborted ? 'idle' : 'error');
        if (!controller.signal.aborted) this.activityLog.pushMessage('error', msg);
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
    const sqlText = tab.lastRanSql || this.editorPane.value;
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
        this.activityLog.pushMessage('ok', t('ui.sql.exportDone'));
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
        if (!controller.signal.aborted) this.activityLog.pushMessage('error', msg);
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
      for (const item of this.tabs) {
        if (item !== tab) {
          item.preview = null;
          this.syncTabCapabilities(item);
        }
      }
      this.objectExplorer.refresh();
      if (this.currentTab() === tab) {
        this.grid.clear();
        this.renderCellInspector(null);
        this.renderPlanForTab(tab);
        this.syncOutputBadges();
      }
      this.setStatus(t('ui.sql.applied'), 'ok', tab);
      this.activityLog.pushMessage('ok', t('ui.sql.applied'));
    } catch (error: unknown) {
      if (generation === this.generation) {
        const msg = errorMessage(error);
        this.setStatus(msg, 'error', tab);
        this.activityLog.pushMessage('error', msg);
      }
    } finally {
      if (generation === this.generation) {
        this.applied = false;
        this.syncControls();
      }
    }
  }
}
