/**
 * Saved SQL Views panel and Query History / Messages activity log for the
 * ExcelLens SQL Workbench.
 */
import type { ApiClient } from '../contracts/common.ts';
import { errorMessage } from '../core/display-format.ts';
import { requireButton, requireEl, requireInput } from '../core/dom.ts';
import { decodeSQLViewsResponse } from '../core/http-decoders.generated.ts';
import { t } from '../core/i18n.ts';
import {
  MAX_HISTORY,
  MAX_MESSAGES,
  makeSvgIcon,
  nowTimeStamp,
  type HistoryEntry,
  type MessageAction,
  type MessageEntry,
  type MessageLocation,
  type SQLSource,
  type SQLView,
  type StatusTone,
} from './sql-types.ts';

export interface SQLViewsPanelOptions {
  readonly api: ApiClient;
  readonly getLocal: () => SQLSource | null;
  readonly isCurrent: () => boolean;
  readonly getEditorSQL: () => string;
  readonly getHeaderInput: () => HTMLInputElement;
  readonly onLoadView: (view: SQLView) => void;
  readonly onStatus: (message: string, tone: StatusTone) => void;
}

export class SQLViewsPanel {
  private readonly opts: SQLViewsPanelOptions;
  private views: readonly SQLView[] = [];
  private pendingDeleteView: string | null = null;
  private viewRequest = 0;

  constructor(opts: SQLViewsPanelOptions) {
    this.opts = opts;

    requireButton('sqlSave').addEventListener('click', () => {
      void this.manage('save');
    });
    requireInput('sqlName').addEventListener('keydown', (event) => {
      if (event.key === 'Enter') {
        event.preventDefault();
        void this.manage('save');
      }
    });
  }

  clear(): void {
    this.views = [];
    this.pendingDeleteView = null;
    requireInput('sqlName').value = '';
    this.render();
  }

  resetForClose(): void {
    this.views = [];
    this.pendingDeleteView = null;
    requireInput('sqlName').value = '';
    requireEl('sqlViewsList').replaceChildren();
  }

  async manage(action: 'save' | 'delete' | 'list', deleteName?: string): Promise<void> {
    const l = this.opts.getLocal();
    if (!l || !this.opts.isCurrent()) return;
    const headerInput = this.opts.getHeaderInput();
    if (action === 'save' && !headerInput.reportValidity()) return;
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
              sql: this.opts.getEditorSQL(),
              header: headerInput.valueAsNumber,
            },
          }),
        },
        decodeSQLViewsResponse,
      );
      if (request !== this.viewRequest || l !== this.opts.getLocal() || !this.opts.isCurrent()) {
        return;
      }
      this.views = data.views;
      this.render();
      if (action === 'save') {
        this.opts.onStatus(t('ui.sql.viewSaved', { name }), 'ok');
      } else if (action === 'delete') {
        this.opts.onStatus(t('ui.sql.viewDeleted', { name }), 'ok');
      }
    } catch (error: unknown) {
      if (request === this.viewRequest && l === this.opts.getLocal()) {
        this.opts.onStatus(errorMessage(error), 'error');
      }
    }
  }

  render(): void {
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
        requireInput('sqlName').value = view.name;
        this.opts.onLoadView(view);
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
          void this.manage('delete', view.name);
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
          this.render();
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
          this.render();
        });
        actions.append(delBtn);
      }

      item.append(loadBtn, actions);
      frag.append(item);
    }

    host.replaceChildren(frag);
  }
}

export interface SQLActivityLogOptions {
  readonly isMessagesTabActive: () => boolean;
  readonly isActionValid?: (action: MessageAction) => boolean;
  readonly onBadgesChange: () => void;
  readonly onSelectHistory: (sql: string, run: boolean) => void;
  readonly onJumpToLocation: (loc: MessageLocation) => void;
  readonly onMessageAction: (action: MessageAction) => void;
}

export class SQLActivityLog {
  private readonly opts: SQLActivityLogOptions;
  private history: HistoryEntry[] = [];
  private messages: MessageEntry[] = [];
  private unreadErrors = 0;

  constructor(opts: SQLActivityLogOptions) {
    this.opts = opts;

    requireButton('sqlClearHistory').addEventListener('click', () => {
      this.history = [];
      this.renderHistory();
    });

    requireButton('sqlMessagesClear').addEventListener('click', () => {
      this.messages = [];
      this.unreadErrors = 0;
      this.renderMessages();
      this.opts.onBadgesChange();
    });
  }

  getMessageCount(): number {
    return this.messages.length;
  }

  getUnreadErrorCount(): number {
    return this.unreadErrors;
  }

  markMessagesRead(): void {
    this.unreadErrors = 0;
  }

  reset(): void {
    this.history = [];
    this.messages = [];
    this.unreadErrors = 0;
    this.renderHistory();
    this.renderMessages();
  }

  hasAction(action: MessageAction): boolean {
    return this.messages.some((msg) => msg.action === action);
  }

  clearActions(tabId?: number): void {
    let changed = false;
    for (let i = 0; i < this.messages.length; i++) {
      const msg = this.messages[i];
      if (!msg?.action || (tabId !== undefined && msg.action.tabId !== tabId)) continue;
      changed = true;
      this.messages[i] = {
        tone: msg.tone,
        time: msg.time,
        text: msg.text,
        detail: msg.detail,
        location: msg.location,
      };
    }
    if (changed) {
      this.renderMessages();
    }
  }

  pushHistory(entry: HistoryEntry): void {
    this.history.unshift(entry);
    if (this.history.length > MAX_HISTORY) {
      this.history.length = MAX_HISTORY;
    }
    this.renderHistory();
  }

  pushMessage(
    tone: StatusTone,
    text: string,
    detail?: string,
    location?: MessageLocation,
    action?: MessageAction,
  ): void {
    this.messages.unshift({ tone, time: nowTimeStamp(), text, detail, location, action });
    if (this.messages.length > MAX_MESSAGES) {
      this.messages.length = MAX_MESSAGES;
    }
    if (tone === 'error' && !this.opts.isMessagesTabActive()) {
      this.unreadErrors++;
    }
    this.renderMessages();
    this.opts.onBadgesChange();
  }

  renderHistory(): void {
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
        this.opts.onSelectHistory(entry.sql, false);
      });
      btn.addEventListener('dblclick', () => {
        this.opts.onSelectHistory(entry.sql, true);
      });
      frag.append(btn);
    }

    host.replaceChildren(frag);
  }

  renderMessages(): void {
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

      const validAction =
        msg.action && (!this.opts.isActionValid || this.opts.isActionValid(msg.action))
          ? msg.action
          : undefined;

      if (msg.location || validAction) {
        const head = document.createElement('div');
        head.className = 'sql-msg-head';
        head.append(text);

        if (msg.location) {
          const loc = msg.location;
          const jumpBtn = document.createElement('button');
          jumpBtn.type = 'button';
          jumpBtn.className = 'sql-msg-loc';
          jumpBtn.textContent = `L${loc.line}:C${loc.column}`;
          jumpBtn.title = t('ui.sql.jumpError');
          jumpBtn.addEventListener('click', () => {
            this.opts.onJumpToLocation(loc);
          });
          head.append(jumpBtn);
        }

        if (validAction) {
          const actionBtn = document.createElement('button');
          actionBtn.type = 'button';
          actionBtn.className = 'sql-msg-action';
          actionBtn.textContent = validAction.label;
          actionBtn.addEventListener('click', () => {
            this.opts.onMessageAction(validAction);
          });
          head.append(actionBtn);
        }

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
