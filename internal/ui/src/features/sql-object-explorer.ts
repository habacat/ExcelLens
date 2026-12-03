/**
 * Schema Object Explorer sidebar for the ExcelLens SQL Workbench.
 * Lazily fetches sheet/database table schemas, caches columns per header row,
 * feeds completion context to autocomplete, and renders the filterable tree.
 */
import type { ApiClient } from '../contracts/common.ts';
import { requireButton, requireEl, requireInput } from '../core/dom.ts';
import { interfaceLocale, t } from '../core/i18n.ts';
import { decodeSQLSchemaResponse } from '../core/http-decoders.generated.ts';
import type {
  SQLCompletionContext,
  SQLSchemaColumn,
  SQLSchemaSheet,
} from './sql-autocomplete.ts';
import { quoteIdentifier } from './sql-highlight.ts';
import {
  liveTableName,
  makeSvgIcon,
  typeBadgeInfo,
  type LiveContext,
  type SQLSchemaResponse,
  type SQLSource,
} from './sql-types.ts';

export interface SQLObjectExplorerOptions {
  readonly api: ApiClient;
  readonly getLocal: () => SQLSource | null;
  readonly getLive: () => LiveContext | null;
  readonly getHeaderRow: () => number;
  readonly getGeneration: () => number;
  readonly isOpen: () => boolean;
  readonly activeTableName: () => string;
  readonly onInsert: (text: string) => void;
  readonly onPreviewTable: (sql: string) => void;
}

export class SQLObjectExplorer {
  private readonly opts: SQLObjectExplorerOptions;
  private schemaSheets: SQLSchemaSheet[] = [];
  private readonly schemaCache = new Map<string, SQLSchemaResponse>();
  private readonly schemaLoading = new Set<string>();
  private readonly schemaErrors = new Set<string>();
  private readonly expandedTables = new Set<string>();
  private readonly columnsBySheet = new Map<string, readonly SQLSchemaColumn[]>();

  constructor(opts: SQLObjectExplorerOptions) {
    this.opts = opts;

    requireInput('sqlObjectFilter').addEventListener('input', () => {
      this.renderObjectTree();
    });

    requireButton('sqlRefreshSchema').addEventListener('click', () => {
      this.refresh();
    });
  }

  initForOpen(): void {
    this.schemaCache.clear();
    this.schemaLoading.clear();
    this.schemaErrors.clear();
    this.expandedTables.clear();
    this.columnsBySheet.clear();

    const local = this.opts.getLocal();
    const live = this.opts.getLive();
    if (local) {
      this.schemaSheets = local.sheets.map((name) => ({ name }));
    } else if (live) {
      this.schemaSheets = live.tables.map((tbl) => ({
        name: liveTableName(tbl),
      }));
    } else {
      this.schemaSheets = [];
    }

    requireInput('sqlObjectFilter').value = '';

    const activeName = this.opts.activeTableName();
    if (activeName) {
      this.expandedTables.add(activeName);
      void this.loadSchema(activeName, false);
    }
    this.renderObjectTree();
  }

  clear(): void {
    this.schemaCache.clear();
    this.schemaLoading.clear();
    this.schemaErrors.clear();
    this.expandedTables.clear();
    this.columnsBySheet.clear();
    this.schemaSheets = [];
    requireEl('sqlObjectTree').replaceChildren();
  }

  releaseHidden(): void {
    this.schemaCache.clear();
    this.columnsBySheet.clear();
    requireEl('sqlObjectTree').replaceChildren();
  }

  refresh(): void {
    this.schemaCache.clear();
    this.schemaErrors.clear();
    this.columnsBySheet.clear();
    for (const name of this.expandedTables) {
      void this.loadSchema(name, true);
    }
    const activeName = this.opts.activeTableName();
    if (activeName && !this.expandedTables.has(activeName)) {
      void this.loadSchema(activeName, true);
    }
    this.renderObjectTree();
  }

  reloadActiveHeader(): void {
    if (!this.opts.getLocal()) return;
    this.columnsBySheet.clear();
    const activeName = this.opts.activeTableName();
    if (activeName) {
      void this.loadSchema(activeName, true);
    }
  }

  syncSchemaForHeader(): void {
    if (!this.opts.getLocal()) return;
    this.columnsBySheet.clear();
    for (const sheet of this.schemaSheets) {
      const cached = this.schemaCache.get(this.schemaCacheKey(sheet.name));
      if (cached) {
        this.columnsBySheet.set(sheet.name, cached.columns);
      }
    }
    const activeName = this.opts.activeTableName();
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

  getColumns(tableName: string): readonly SQLSchemaColumn[] | undefined {
    return this.columnsBySheet.get(tableName);
  }

  buildCompletionContext(): SQLCompletionContext {
    return {
      activeSheet: this.opts.activeTableName(),
      sheets: this.schemaSheets,
      columnsBySheet: this.columnsBySheet,
      isLive: Boolean(this.opts.getLive()),
    };
  }

  private schemaCacheKey(tableName: string): string {
    if (this.opts.getLive()) return `live|${tableName}`;
    const local = this.opts.getLocal();
    const h = this.opts.getHeaderRow();
    return `${local?.book ?? ''}|${local?.revision ?? ''}|${tableName}|${h}`;
  }

  async loadSchema(tableName: string, force: boolean): Promise<void> {
    const key = this.schemaCacheKey(tableName);
    if (!force && (this.schemaCache.has(key) || this.schemaLoading.has(key))) return;
    const gen = this.opts.getGeneration();
    this.schemaLoading.add(key);
    this.schemaErrors.delete(key);
    this.renderObjectTree();

    try {
      let resp: SQLSchemaResponse;
      const live = this.opts.getLive();
      const local = this.opts.getLocal();
      if (live) {
        const matched = live.tables.find(
          (tbl) => liveTableName(tbl) === tableName || tbl.name === tableName,
        );
        const target = matched ?? live.table;
        resp = await this.opts.api(
          '/api/database/query',
          {
            method: 'POST',
            body: JSON.stringify({
              ...live,
              table: target,
              output: 'schema',
            }),
          },
          decodeSQLSchemaResponse,
        );
      } else if (local) {
        resp = await this.opts.api(
          '/api/sheet/sql/schema',
          {
            method: 'POST',
            body: JSON.stringify({
              book: local.book,
              sheet: tableName,
              document: local.document,
              revision: local.revision,
              header: this.opts.getHeaderRow(),
            }),
          },
          decodeSQLSchemaResponse,
        );
      } else {
        return;
      }

      if (gen !== this.opts.getGeneration() || !this.opts.isOpen()) return;
      this.schemaCache.set(key, resp);
      this.columnsBySheet.set(tableName, resp.columns);
      if (resp.sheets.length > 0) {
        this.mergeSchemaSheets(resp.sheets);
      }
    } catch {
      if (gen === this.opts.getGeneration() && this.opts.isOpen()) {
        this.schemaErrors.add(key);
      }
    } finally {
      this.schemaLoading.delete(key);
      if (gen === this.opts.getGeneration() && this.opts.isOpen()) {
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

  renderObjectTree(): void {
    const host = requireEl('sqlObjectTree');
    const filter = requireInput('sqlObjectFilter').value.trim().toLocaleLowerCase();
    const activeName = this.opts.activeTableName();
    const local = this.opts.getLocal();
    const live = this.opts.getLive();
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
        this.opts.onInsert(ref);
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
        this.opts.onPreviewTable(`SELECT * FROM ${target} LIMIT 100`);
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
            : live
              ? 'id'
              : 'C1';
          this.opts.onInsert(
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
          if (local && (!filter || '_row'.includes(filter) || sheetMatches)) {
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
            vRow.addEventListener('dblclick', () => this.opts.onInsert('_row'));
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

            if (col.code && local) {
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
              this.opts.onInsert(quoteIdentifier(preferred));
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
}
