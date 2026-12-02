import type { ApiClient } from '../contracts/common.ts';
import type { EditChange, EditKey, EditStructure } from '../contracts/edit.ts';
import type { DBConfig } from '../contracts/features.ts';
import {
  requireButton,
  requireDialog,
  requireEl,
  requireInput,
  requireSelect,
  requireTextArea,
} from '../core/dom.ts';
import { errorMessage } from '../core/display-format.ts';
import { t } from '../core/i18n.ts';
import { decodeSheetSQLResponse, decodeSQLViewsResponse } from '../core/http-decoders.generated.ts';

interface SQLRow {
  readonly uncached?: readonly number[];
  readonly values: readonly (string | null)[];
  readonly number?: number;
}
/** @httpResponse SheetSQLResponse */
export interface SheetSQLResponse {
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
export interface SQLSource {
  readonly book: string;
  readonly sheet: string;
  readonly columns: number;
  readonly document?: EditKey;
  readonly revision?: string;
}
interface LiveTable {
  readonly schema: string;
  readonly name: string;
}
interface Options {
  readonly api: ApiClient;
  readonly source: () => SQLSource | null;
  readonly apply: (preview: SheetSQLResponse) => Promise<boolean | undefined>;
  readonly locate: (sheet: string, row: number) => void;
}

const defaultQuery = 'SELECT * FROM sheet LIMIT 500';
const quote = (s: string): string => '"' + s.replaceAll('"', '""') + '"';

export class SQLPanel {
  private readonly dialog = requireDialog('sqlDialog');
  private readonly editor = requireTextArea('sqlInput');
  private local: SQLSource | null = null;
  private live: { connection: DBConfig; table: LiveTable } | null = null;
  private active: AbortController | null = null;
  private preview: SheetSQLResponse | null = null;
  private views: readonly SQLView[] = [];
  private page = 0;
  private more = false;
  private fields: readonly string[] = [];
  private applied = false;
  private generation = 0;
  private viewRequest = 0;

  private readonly opts: Options;

  constructor(opts: Options) {
    this.opts = opts;
    requireButton('sheetSqlBtn').addEventListener('click', () => this.openLocal());
    requireButton('sqlClose').addEventListener('click', () => this.dialog.close());
    requireButton('sqlRun').addEventListener('click', () => {
      void this.run(0);
    });
    requireButton('sqlPrev').addEventListener('click', () => {
      void this.run(this.page - 1);
    });
    requireButton('sqlNext').addEventListener('click', () => {
      void this.run(this.page + 1);
    });
    requireButton('sqlStop').addEventListener('click', () => this.active?.abort());
    requireButton('sqlApply').addEventListener('click', () => {
      void this.apply();
    });
    requireButton('sqlSave').addEventListener('click', () => {
      void this.manageViews('save');
    });
    requireButton('sqlDelete').addEventListener('click', () => {
      void this.manageViews('delete');
    });
    requireSelect('sqlViews').addEventListener('change', () => {
      const v = this.views.find((item) => item.name === requireSelect('sqlViews').value);
      if (v) {
        this.editor.value = v.sql;
        requireInput('sqlHeader').value = String(v.header);
        requireInput('sqlName').value = v.name;
        this.invalidate();
      }
    });
    requireSelect('sqlExample').addEventListener('change', () => {
      const select = requireSelect('sqlExample');
      const col = this.live ? quote(this.fields[0] ?? 'id') : 'C1';
      const examples: Record<string, string> = {
        select: defaultQuery,
        describe: 'DESCRIBE sheet',
        filter: `SELECT * FROM sheet WHERE ${col} IS NOT NULL ORDER BY ${col}`,
        group: `SELECT ${col}, COUNT(*) AS n FROM sheet GROUP BY ${col} ORDER BY n DESC`,
        update: "UPDATE sheet SET C1 = 'sample' WHERE _row = 2",
        insert: "INSERT INTO sheet (C1) VALUES ('sample')",
        delete: 'DELETE FROM sheet WHERE _row = 2',
      };
      const sql = examples[select.value];
      select.value = '';
      if (sql) {
        this.editor.value = sql;
        this.invalidate();
        this.editor.focus();
      }
    });
    this.editor.addEventListener('input', () => this.invalidate());
    requireInput('sqlHeader').addEventListener('input', () => this.invalidate());
    this.editor.addEventListener('keydown', (e) => {
      if ((e.ctrlKey || e.metaKey) && e.key === 'Enter') {
        e.preventDefault();
        void this.run(0);
      }
    });
    this.dialog.addEventListener('close', () => {
      // A close event can be delivered after the dialog has already reopened.
      if (this.dialog.open) return;
      this.generation++;
      this.active?.abort();
      this.active = null;
      this.local = null;
      this.live = null;
      this.preview = null;
      this.fields = [];
      this.editor.value = '';
      requireEl('sqlResults').replaceChildren();
      this.clearViews();
    });
  }
  openLocal(): void {
    const source = this.opts.source();
    if (!source || this.dialog.open) return;
    this.local = source;
    this.live = null;
    this.show(source.sheet);
    void this.manageViews('list');
  }
  openLive(connection: DBConfig, table: LiveTable): void {
    if (this.dialog.open) return;
    this.live = { connection, table };
    this.local = null;
    this.show(table.schema + '.' + table.name);
  }
  private show(label: string): void {
    this.generation++;
    this.applied = false;
    this.fields = [];
    this.clearViews();
    this.editor.value = this.local && this.local.columns > 128 ? 'DESCRIBE sheet' : defaultQuery;
    requireEl('sqlSource').textContent = this.local?.document
      ? label + ' · ' + t('ui.sql.editMode')
      : label;
    requireInput('sqlHeader').value = '1';
    requireEl('sqlHeaderLabel').hidden = !this.local;
    requireEl('sqlViewTools').hidden = !this.local;
    for (const option of requireSelect('sqlExample').options) {
      if (['insert', 'update', 'delete'].includes(option.value))
        option.hidden = !this.local?.document;
    }
    this.dialog.showModal();
    this.invalidate();
    this.editor.focus();
    void this.run(0);
  }
  private clearViews(): void {
    this.views = [];
    requireSelect('sqlViews').replaceChildren();
    requireInput('sqlName').value = '';
  }
  private current(): boolean {
    if (!this.dialog.open) return false;
    if (this.live) return true;
    const s = this.opts.source(),
      l = this.local;
    return (
      !!s &&
      !!l &&
      s.book === l.book &&
      s.sheet === l.sheet &&
      s.document?.id === l.document?.id &&
      s.revision === l.revision
    );
  }
  private invalidate(): void {
    this.active?.abort();
    this.active = null;
    this.preview = null;
    this.page = 0;
    this.more = false;
    requireEl('sqlResults').replaceChildren();
    this.status('');
    this.controls();
  }
  private status(value: string): void {
    requireEl('sqlStatus').textContent = value;
  }
  private controls(): void {
    const busy = !!this.active || this.applied;
    this.editor.readOnly = this.applied;
    requireEl('sqlResults').setAttribute('aria-busy', String(busy));
    requireButton('sqlRun').disabled = busy;
    requireButton('sqlStop').hidden = !this.active;
    requireButton('sqlPrev').disabled = busy || this.page === 0;
    requireButton('sqlNext').disabled = busy || !this.more;
    requireButton('sqlApply').hidden = !this.preview;
    requireButton('sqlApply').disabled = busy;
    requireButton('sqlSave').disabled =
      busy || !this.local || !/^\s*select\b/i.test(this.editor.value);
  }
  private async run(page: number): Promise<void> {
    if (this.applied || page < 0) return;
    // A confirmed structural edit can rebind the grid to a new base file.
    // An explicit run starts a new preview for the same editing document.
    if (page === 0 && this.local?.document) {
      const next = this.opts.source();
      if (
        next?.document?.id === this.local.document.id &&
        next.document.binding === this.local.document.binding &&
        next.sheet === this.local.sheet
      ) {
        this.local = next;
      }
    }
    if (!this.current()) {
      this.invalidate();
      this.status(t('ui.sql.changed'));
      return;
    }
    if (this.local && !requireInput('sqlHeader').reportValidity()) return;
    this.active?.abort();
    const c = new AbortController();
    this.active = c;
    this.preview = null;
    this.more = false;
    this.controls();
    requireEl('sqlResults').replaceChildren();
    this.status(t('ui.sql.running'));
    const started = performance.now();
    try {
      const body = this.live
        ? { ...this.live }
        : {
            book: this.local?.book,
            sheet: this.local?.sheet,
            document: this.local?.document,
            revision: this.local?.revision,
            header: requireInput('sqlHeader').valueAsNumber,
          };
      const data = await this.opts.api(
        this.live ? '/api/database/query' : '/api/sheet/sql',
        {
          method: 'POST',
          body: JSON.stringify({ ...body, sql: this.editor.value, page }),
          signal: c.signal,
        },
        decodeSheetSQLResponse,
      );
      if (this.active !== c || c.signal.aborted) return;
      if (!this.current()) throw Error(t('ui.sql.changed'));
      this.page = page;
      this.more = data.more && !data.orderRequired;
      this.render(data);
      if (data.command && ['INSERT', 'UPDATE', 'DELETE'].includes(data.command)) {
        this.preview = data.matched ? data : null;
        this.status(t('ui.sql.preview', { count: data.matched ?? 0 }));
      } else {
        if (this.editor.value === defaultQuery) this.fields = data.columns;
        const info = t('ui.sql.ready', {
          page: page + 1,
          rows: data.rows.length,
          ms: Math.round(performance.now() - started),
        });
        this.status(
          [
            info,
            data.missing ? t('ui.sql.missing') : '',
            data.notice,
            data.orderRequired ? t('ui.sql.order') : '',
          ]
            .filter(Boolean)
            .join(' · '),
        );
      }
    } catch (e) {
      if (this.active === c)
        this.status(c.signal.aborted ? t('ui.common.cancel') : errorMessage(e));
    } finally {
      if (this.active === c) {
        this.active = null;
        this.controls();
      }
    }
  }
  private render(data: SheetSQLResponse): void {
    const host = requireEl('sqlResults');
    if (!data.rows.length) {
      host.textContent = t('ui.sql.empty');
      return;
    }
    const table = document.createElement('table');
    const head = table.createTHead().insertRow();
    const coordinates =
      !!this.local && data.command === 'SELECT' && data.rows.some((r) => !!r.number);
    for (const name of coordinates ? ['_row', ...data.columns] : data.columns) {
      const th = document.createElement('th');
      th.scope = 'col';
      if (this.live && this.editor.value === defaultQuery) {
        const sort = document.createElement('button');
        sort.type = 'button';
        sort.textContent = name;
        sort.title = t('ui.sql.sortColumn', { name });
        sort.addEventListener('click', () => {
          this.editor.value = 'SELECT * FROM sheet ORDER BY ' + quote(name);
          this.invalidate();
          void this.run(0);
        });
        th.append(sort);
      } else {
        th.textContent = name;
      }
      head.append(th);
    }
    const body = table.createTBody();
    for (const row of data.rows) {
      const tr = body.insertRow();
      if (coordinates && row.number) {
        const n = row.number;
        const btn = document.createElement('button');
        btn.type = 'button';
        btn.textContent = String(n);
        btn.addEventListener('click', () => {
          if (!this.current() || !this.local) return;
          const sheet = this.local.sheet;
          this.dialog.close();
          this.opts.locate(sheet, n);
        });
        tr.insertCell().append(btn);
      }
      for (const [column, v] of row.values.entries()) {
        const td = tr.insertCell();
        td.textContent = row.uncached?.includes(column) ? t('ui.sql.missing') : (v ?? 'NULL');
        if (v === null) td.className = 'sql-null';
      }
    }
    host.replaceChildren(table);
  }
  private async apply(): Promise<void> {
    const p = this.preview;
    if (!p || !this.local?.document || this.applied) return;
    if (!this.current()) {
      this.invalidate();
      this.status(t('ui.sql.changed'));
      return;
    }
    const generation = this.generation;
    this.preview = null;
    this.applied = true;
    this.controls();
    try {
      const ok = await this.opts.apply(p);
      if (generation !== this.generation) return;
      if (!ok) throw Error(t('ui.sql.changed'));
      const next = this.opts.source();
      if (next?.document?.id === this.local.document.id && next.sheet === this.local.sheet) {
        this.local = next;
      }
      this.invalidate();
      this.status(t('ui.sql.applied'));
    } catch (e) {
      if (generation === this.generation) this.status(errorMessage(e));
    } finally {
      if (generation === this.generation) {
        this.applied = false;
        this.controls();
      }
    }
  }
  private async manageViews(action: 'save' | 'delete' | 'list'): Promise<void> {
    const l = this.local;
    if (!l || !this.current()) return;
    if (action === 'save' && !requireInput('sqlHeader').reportValidity()) return;
    const request = ++this.viewRequest;
    const name =
      action === 'delete' ? requireSelect('sqlViews').value : requireInput('sqlName').value.trim();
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
              header: requireInput('sqlHeader').valueAsNumber,
            },
          }),
        },
        decodeSQLViewsResponse,
      );
      if (request !== this.viewRequest || l !== this.local || !this.current()) return;
      this.views = data.views;
      const select = requireSelect('sqlViews');
      select.replaceChildren(
        new Option(t('ui.sql.view'), ''),
        ...data.views.map((v) => new Option(v.name, v.name)),
      );
      if (action === 'save') select.value = name;
    } catch (e) {
      if (request === this.viewRequest && l === this.local) this.status(errorMessage(e));
    }
  }
}
