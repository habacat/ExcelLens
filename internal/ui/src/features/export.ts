/**
 * ExcelLens Export Center. A bounded progress API controls a streaming Go job.
 * No workbook cell data is copied into the browser to build the export.
 */
import { interfaceLocale, t as localize } from '../core/i18n.ts';
import type { ActivityHandle, ApiClient, HttpError, ToastFn } from '../contracts/common.ts';
import type { SourceCapabilities } from '../contracts/formats.ts';
import { beginActivity } from '../core/activity.ts';
import { errorMessage, formatBytes } from '../core/display-format.ts';
import {
  requireAnchor,
  requireButton,
  requireDialog,
  requireEl,
  requireInput,
  requireSelect,
  safeSameOriginUrl,
} from '../core/dom.ts';
import type { ClipboardSnapshot, ExportCenterClipboardBridge } from '../grid/grid-clipboard.ts';
import { MultiSelection, type SelectionEndpoints } from '../grid/multi-selection.ts';
import type { WorkbookState } from '../grid/state.ts';
import {
  decodeExportStartResponse,
  decodeExportStatusResponse,
  decodeReconcileReportOpenResponse,
} from '../core/http-decoders.generated.ts';

const CONTROL_IDS = [
  'exportScope',
  'exportFormat',
  'exportMode',
  'exportStyles',
  'exportBOM',
  'exportCSVGuard',
  'exportHidden',
  'exportRecoverable',
] as const;

interface GeneratedExportSpec {
  readonly path: string;
  readonly payload: Record<string, unknown> | FormData;
  readonly label: string;
}

interface ExportBeginRequest {
  readonly ticket: number;
  readonly book: string;
  readonly ctrl: AbortController;
}

/** @httpResponse ExportStartResponse */
export interface ExportStartResponse {
  readonly jobId: string;
}

/** @httpResponse ReconcileReportOpenResponse */
export interface ReconcileReportOpenResponse {
  readonly url: string;
}

export interface RecoveredExportStart {
  readonly jobId: string;
  readonly operation?: string;
}

export interface RecoveredExportItem {
  readonly book: string;
  readonly workbookKey: string;
  readonly file: string;
  readonly sheet?: string;
  readonly mode?: string;
  readonly scope?: string;
}

export interface ExportCenterTimers {
  setTimeout(fn: () => void, ms: number): ReturnType<typeof setTimeout> | number;
  clearTimeout(id: ReturnType<typeof setTimeout> | number): void;
}

export interface ExportCenterOptions {
  readonly state: WorkbookState;
  readonly api: ApiClient;
  readonly toast: ToastFn;
  readonly colName: (col: number) => string;
  readonly openDialog: (id: string) => void;
  readonly excludeThroughRow?: () => number;
  readonly sourceCapabilities?: () => Pick<SourceCapabilities, 'styled'>;
  readonly timers?: ExportCenterTimers;
}

function getHttpStatus(error: unknown): number | undefined {
  if (typeof error === 'object' && error !== null && 'status' in error) {
    const status = (error as HttpError).status;
    if (typeof status === 'number') return status;
  }
  return undefined;
}

function selectedOption(id: string): boolean {
  const option = requireInput(id);
  return !option.disabled && option.checked;
}

function exportAdvisory(scope: string, format: string, mode: string, excludesSheets: boolean): string {
  const notes: string[] = [];
  if (scope === 'filtered') notes.push(localize('ui.export.exportAllFilteredMatchingRows'));
  if (scope === 'visible') notes.push(localize('ui.export.exportCurrentlyVisibleRowsIncluding'));
  if (format === 'xlsx') {
    if (scope !== 'sheet' && scope !== 'all') {
      notes.push(localize('ui.export.avoidFormulaReferenceErrorsThis'));
    } else if (mode === 'formula' && excludesSheets) {
      notes.push(localize('ui.export.whenExportingOnlySingleWorksheet'));
    }
  }
  if (format === 'html') notes.push(localize('ui.export.htmlContainsOnlyBasicStyles'));
  return notes.join(' ');
}

export class ExportCenter implements ExportCenterClipboardBridge {
  public job = '';
  public running = false;
  public busy = false;
  public serial = 0;

  private readonly s: WorkbookState;
  private readonly api: ApiClient;
  private readonly toast: ToastFn;
  private readonly colName: (col: number) => string;
  private readonly openDialog: (id: string) => void;
  private readonly excludeThroughRow: () => number;
  private readonly sourceCapabilities: () => Pick<SourceCapabilities, 'styled'>;
  private readonly timers: ExportCenterTimers;

  private timer: ReturnType<typeof setTimeout> | number | undefined;
  private failures = 0;
  public snapshot = '';
  public resultSource = '';
  private pending: AbortController | null = null;
  private copySelection: ClipboardSnapshot | null = null;
  private activity: ActivityHandle | null = null;
  public generated: GeneratedExportSpec | null = null;

  constructor(options: ExportCenterOptions) {
    this.s = options.state;
    this.api = options.api;
    this.toast = options.toast;
    this.colName = options.colName;
    this.openDialog = options.openDialog;
    this.excludeThroughRow = options.excludeThroughRow ?? (() => 0);
    this.sourceCapabilities = options.sourceCapabilities ?? (() => ({ styled: false }));
    this.timers = options.timers ?? {
      setTimeout: (fn, ms) => setTimeout(fn, ms),
      clearTimeout: (id) => clearTimeout(id),
    };

    for (const id of CONTROL_IDS) {
      requireEl(id).addEventListener('change', () => this.refresh());
    }
    requireButton('exportViewReport').addEventListener('click', () => {
      void this.openReport();
    });
    requireButton('exportStartBtn').addEventListener('click', () => {
      void this.start();
    });
    requireButton('exportCancelBtn').addEventListener('click', () => {
      void this.cancel();
    });
    requireButton('exportFolderBtn').addEventListener('click', () => {
      void this.folder();
    });
    requireButton('exportRetryBtn').addEventListener('click', () => {
      this.failures = 0;
      void this.poll();
    });
  }

  async openReport(): Promise<void> {
    const job = this.job;
    const serial = this.serial;
    const popup = window.open('about:blank', '_blank');
    if (!popup) {
      this.toast(localize('ui.export.allowDetailsTabBeOpened'), 'warning');
      return;
    }
    popup.opener = null;
    try {
      const data = await this.api('/api/reconcile/report/open', {
        method: 'POST',
        body: JSON.stringify({ id: job }),
      }, decodeReconcileReportOpenResponse);
      if (job !== this.job || serial !== this.serial) {
        popup.close();
        return;
      }
      popup.location.assign(safeSameOriginUrl(data.url));
    } catch (error: unknown) {
      popup.close();
      this.toast(errorMessage(error), 'error');
    }
  }

  clearResult(): void {
    requireButton('exportViewReport').hidden = true;
    requireEl('exportResult').hidden = true;
    const download = requireAnchor('exportDownload');
    download.removeAttribute('href');
    download.removeAttribute('download');
    requireEl('exportFileDetails').textContent = '';
    requireEl('exportSnapshot').textContent = '';
  }

  resetBook(): void {
    this.copySelection = null;
    this.activity?.end();
    this.activity = null;
    if (this.job && this.running) void this.cancelOwned(this.job);
    ++this.serial;
    if (this.timer !== undefined) {
      this.timers.clearTimeout(this.timer);
      this.timer = undefined;
    }
    this.pending?.abort();
    this.pending = null;
    this.job = '';
    this.running = false;
    this.busy = false;
    this.snapshot = '';
    this.resultSource = '';
    this.failures = 0;
    this.generated = null;
    this.clearResult();
    requireEl('exportProgress').hidden = true;
    requireButton('exportCancelBtn').hidden = true;
    requireButton('exportRetryBtn').hidden = true;
    requireDialog('exportDialog').close();
  }

  range(): SelectionEndpoints {
    if (this.copySelection) {
      const { start, end, visualStart, visualEnd } = this.copySelection;
      return { start, end, visualStart, visualEnd };
    }
    const area = MultiSelection.areas(this.s, true).at(-1);
    return area ? MultiSelection.points(area, this.colName) : { start: 'A1', end: 'A1' };
  }

  open(scope = '', selection: ClipboardSnapshot | null = null): void {
    if (!this.s.opened || !this.s.sheet) {
      this.toast(localize('ui.export.openWorkbookFirst'), 'warning');
      return;
    }
    const hasRange =
      this.s.range !== null &&
      (this.s.range.row1 !== this.s.range.row2 || this.s.range.col1 !== this.s.range.col2);
    if (!this.running && !this.busy) {
      this.generated = null;
      this.copySelection = selection;
      requireSelect('exportScope').value = scope || (hasRange ? 'selection' : 'sheet');
    }
    this.refresh();
    this.openDialog('exportDialog');
  }

  private rangeLabel(scope: string, sheetCount: number): string {
    const sheet = this.s.sheet ?? '';
    switch (scope) {
      case 'all':
        return localize('ui.export.worksheet', { count: sheetCount });
      case 'filtered': {
        const filteredRows = this.s.filterTotalsBySheet.get(sheet) ?? this.s.filterTotal;
        return localize('ui.export.filtersAppliedRows', { filteredRows });
      }
      case 'visible':
        return localize('ui.export.currentlyVisibleRows', { sheet });
      case 'selection': {
        const { start, end } = this.range();
        return `${sheet} · ${start === end ? start : `${start}:${end}`}`;
      }
      default:
        return `${sheet} · ${this.s.dimension || localize('ui.export.usedAreas')}`;
    }
  }

  refresh(): void {
    const locked = this.running || this.busy;
    const snapshotOnly = locked || Boolean(this.generated);
    const start = requireButton('exportStartBtn');
    start.disabled = locked;
    start.hidden = locked;
    start.textContent = this.generated ? localize('ui.export.reExport') : localize('ui.export.startingExportProcess');
    requireEl('exportFields').hidden = snapshotOnly;
    requireEl('exportProgressChoice').hidden = snapshotOnly;
    for (const id of CONTROL_IDS) {
      const control = requireEl(id);
      if (control instanceof HTMLSelectElement || control instanceof HTMLInputElement) {
        control.disabled = snapshotOnly;
      }
    }
    if (snapshotOnly) {
      requireEl('exportRangeLabel').textContent = this.snapshot;
      requireEl('exportOptions').hidden = true;
      requireEl('exportAdvisory').textContent = '';
      return;
    }

    const scopeEl = requireSelect('exportScope');
    const formatEl = requireSelect('exportFormat');
    const modeEl = requireSelect('exportMode');
    for (const option of scopeEl.options) {
      option.disabled = (option.value === 'filtered' && !(this.s.filtered && this.s.filterId)) ||
        (option.value === 'visible' && !this.s.rowView);
      if (option.disabled && option.value === scopeEl.value) scopeEl.value = 'sheet';
    }
    const scope = scopeEl.value;
    const all = scope === 'all';
    for (const option of formatEl.options) {
      option.disabled = all && option.value !== 'xlsx' && option.value !== 'zipcsv';
      if (option.disabled && option.value === formatEl.value) formatEl.value = 'zipcsv';
    }
    const format = formatEl.value;
    const formulaUnsafe = format === 'xlsx' && scope !== 'sheet' && !all;
    for (const option of modeEl.options) {
      if (option.value === 'formula') option.disabled = formulaUnsafe;
    }
    if (formulaUnsafe && modeEl.value === 'formula') modeEl.value = 'values';

    const total = this.s.sheets.length;
    const visible = all ? this.s.sheets.filter((sheet) => !sheet.state || sheet.state === 'visible').length : total;
    const csv = format === 'csv' || format === 'zipcsv';
    const available = {
      exportStyles: (format === 'xlsx' || format === 'html') && this.sourceCapabilities().styled,
      exportBOM: csv,
      exportCSVGuard: csv || format === 'tsv',
      exportHidden: all && visible < total,
    };
    for (const [id, enabled] of Object.entries(available)) {
      const option = requireInput(id);
      option.disabled = !enabled;
      option.hidden = !enabled;
    }
    requireEl('exportOptions').hidden = !Object.values(available).some(Boolean);
    const count = all ? (selectedOption('exportHidden') ? total : visible) : 1;
    requireEl('exportRangeLabel').textContent = this.rangeLabel(scope, count);
    requireEl('exportAdvisory').textContent = exportAdvisory(scope, format, modeEl.value, count < total);
  }

  async start(): Promise<void> {
    if (this.running || this.busy) return;
    if (this.generated) {
      await this.begin(this.generated.path, this.generated.payload, this.generated.label);
      return;
    }
    const scope = requireSelect('exportScope').value;
    if (scope === 'selection' && this.copySelection && !this.copySelection.current()) {
      this.toast(localize('ui.export.selectionChangedReselectExportRange'), 'warning');
      return;
    }
    if (scope === 'selection' && this.s.multiRanges.length) {
      this.toast(localize('ui.export.keepContiguousAreaWhenExporting'), 'warning');
      return;
    }
    const range = this.range();
    const payload: Record<string, unknown> = {
      scope,
      sheet: this.s.sheet,
      workbookKey: this.s.workbookKey,
      ...range,
      filterId: this.s.filtered ? this.s.filterId : '',
      excludeThroughRow: this.s.filtered || this.s.rowView ? this.excludeThroughRow() : 0,
      format: requireSelect('exportFormat').value,
      mode: requireSelect('exportMode').value,
      styles: selectedOption('exportStyles'),
      recoverable: selectedOption('exportRecoverable'),
      bom: selectedOption('exportBOM'),
      protectCSV: selectedOption('exportCSVGuard'),
      includeHidden: selectedOption('exportHidden'),
    };
    if (this.s.rowView && ['selection', 'filtered', 'visible'].includes(scope)) {
      payload.viewId = this.s.rowView.id;
    }
    if (this.s.book) payload.book = this.s.book;
    const ticket = ++this.serial;
    const book = this.s.workbookKey;
    const ctrl = new AbortController();
    this.pending = ctrl;
    await this.begin(
      '/api/export/start',
      payload,
      requireEl('exportRangeLabel').textContent,
      { ticket, book, ctrl },
    );
  }

  async startGenerated(
    path: string,
    payload: Record<string, unknown> | FormData,
    label: string,
  ): Promise<boolean> {
    if (this.running || this.busy) {
      this.toast(localize('ui.export.thereAlreadyExportsProcessComplete'), 'warning');
      this.openDialog('exportDialog');
      return false;
    }
    this.generated = { path, payload, label };
    const formatValue =
      !(payload instanceof FormData) && typeof payload.format === 'string' && payload.format
        ? payload.format
        : 'csv';
    requireSelect('exportFormat').value = formatValue;
    requireSelect('exportScope').value = 'sheet';
    requireSelect('exportMode').value = 'values';
    this.snapshot = label;
    this.refresh();
    this.openDialog('exportDialog');
    await this.begin(path, payload, label);
    return true;
  }

  private prepareProgress(): void {
    this.clearResult();
    const progress = requireEl('exportProgress');
    progress.hidden = false;
    delete progress.dataset.failed;
    requireEl('exportBar').style.width = '0%';
    requireEl('exportPercent').textContent = '';
    requireEl('exportDetails').textContent = '';
    requireEl('exportStage').textContent = localize('ui.export.processing');
    requireButton('exportRetryBtn').hidden = true;
    requireButton('exportCancelBtn').hidden = true;
  }

  private showFailure(message: string): void {
    requireEl('exportProgress').dataset.failed = 'true';
    requireEl('exportStage').textContent = message;
  }

  async begin(
    path: string,
    payload: Record<string, unknown> | FormData,
    label: string,
    request?: ExportBeginRequest,
  ): Promise<void> {
    const { ticket, book, ctrl } = request ?? {
      ticket: ++this.serial,
      book: this.s.workbookKey,
      ctrl: new AbortController(),
    };
    this.pending = ctrl;
    const current = (): boolean =>
      ticket === this.serial && book === this.s.workbookKey && !ctrl.signal.aborted;
    const activity = beginActivity(localize('ui.common.generatingExportFileProgress'), { slot: 'exportActivity' });
    this.activity = activity;
    this.snapshot = label;
    this.failures = 0;
    this.busy = true;
    this.prepareProgress();
    this.refresh();
    // Sheet, visible-row and range labels already contain the source sheet.
    // All-sheets output must never be attributed to the active sheet.
    const includeSheet = !(payload instanceof FormData) && (this.generated !== null || payload.scope === 'filtered');
    const sheet = includeSheet && typeof payload.sheet === 'string' ? payload.sheet : '';
    this.resultSource = [this.s.fileName, sheet, label].filter(Boolean).join(' · ');
    try {
      const upload = payload instanceof FormData;
      const started = await this.api(
        path,
        upload
          ? { method: 'POST', body: payload, signal: ctrl.signal }
          : {
              method: 'POST',
              headers: { 'Content-Type': 'application/json' },
              body: JSON.stringify(payload),
            },
        decodeExportStartResponse,
      );
      if (!current()) {
        void this.cancelOwned(started.jobId);
        return;
      }
      this.job = started.jobId;
      this.running = true;
      requireButton('exportCancelBtn').hidden = false;
      await this.poll();
    } catch (e: unknown) {
      if (current()) {
        this.showFailure(localize('ui.export.exportFailed', { msg: errorMessage(e) }));
      }
    } finally {
      if (!this.running || ticket !== this.serial) activity?.end();
      if (ticket === this.serial) {
        this.busy = false;
        this.refresh();
        if (this.pending === ctrl) this.pending = null;
      }
    }
  }

  async cancelOwned(id: string): Promise<void> {
    if (!id) return;
    try {
      await this.api('/api/export/cancel', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ id }),
      });
    } catch {
      // The task may have completed or been removed by a source switch.
    }
  }

  adoptRecovered(start: RecoveredExportStart, item: RecoveredExportItem): boolean {
    if (
      this.running ||
      this.busy ||
      item.book !== this.s.book ||
      item.workbookKey !== this.s.workbookKey
    ) {
      return false;
    }
    ++this.serial;
    this.pending?.abort();
    if (this.timer !== undefined) {
      this.timers.clearTimeout(this.timer);
      this.timer = undefined;
    }
    this.generated = null;
    this.failures = 0;
    this.job = start.jobId;
    this.running = true;
    this.snapshot = `${item.file}${item.sheet ? ` · ${item.sheet}` : ''}`;
    this.resultSource = this.snapshot;
    this.activity = beginActivity(localize('ui.common.generatingExportFileProgress'), { slot: 'exportActivity' });
    if (item.mode) requireSelect('exportFormat').value = item.mode;
    if (item.scope) requireSelect('exportScope').value = item.scope;
    requireInput('exportRecoverable').checked = true;
    this.prepareProgress();
    requireButton('exportCancelBtn').hidden = false;
    this.refresh();
    this.openDialog('exportDialog');
    void this.poll();
    return true;
  }

  async poll(): Promise<void> {
    if (!this.job || !this.running) return;
    if (this.timer !== undefined) {
      this.timers.clearTimeout(this.timer);
      this.timer = undefined;
    }
    this.pending?.abort();
    const ctrl = new AbortController();
    this.pending = ctrl;
    const ticket = this.serial;
    const job = this.job;
    const book = this.s.workbookKey;
    const current = (): boolean =>
      ticket === this.serial &&
      job === this.job &&
      book === this.s.workbookKey &&
      !ctrl.signal.aborted;
    try {
      const pollStarted = performance.now();
      const data = await this.api(
        `/api/export/status?id=${encodeURIComponent(job)}&wait=1`,
        { signal: ctrl.signal },
        decodeExportStatusResponse,
      );
      if (!current()) return;
      if (data.id !== job || (data.status === 'done' && !data.downloadUrl)) {
        throw new Error(localize('ui.export.invalidStatus'));
      }
      const downloadUrl = data.status === 'done' ? safeSameOriginUrl(data.downloadUrl ?? '') : '';
      this.failures = 0;
      delete requireEl('exportProgress').dataset.failed;
      requireButton('exportRetryBtn').hidden = true;
      this.activity ??= beginActivity(localize('ui.common.generatingExportFileProgress'), { slot: 'exportActivity' });
      this.activity?.job({
        doneRows: data.doneRows,
        totalRows: data.totalRows,
        progress: data.progress,
        stage: data.stage,
      });
      const done = data.doneRows || 0;
      const total = data.totalRows || 0;
      const pct = Math.max(0, Math.min(100, data.progress || 0));
      requireEl('exportBar').style.width = `${pct}%`;
      requireEl('exportStage').textContent = data.stage || localize('ui.export.processing');
      requireEl('exportPercent').textContent = `${pct.toFixed(1)}%`;
      requireEl('exportDetails').textContent = localize('ui.export.rowsUsedSeconds', { done: done.toLocaleString(interfaceLocale()), total: total.toLocaleString(interfaceLocale()), elapsedMs: ((data.elapsedMs || 0) / 1000).toFixed(1) });
      if (data.status === 'done') {
        this.running = false;
        requireButton('exportCancelBtn').hidden = true;
        requireEl('exportProgress').hidden = true;
        requireEl('exportResult').hidden = false;
        requireButton('exportViewReport').hidden = !data.auditReport;
        const download = requireAnchor('exportDownload');
        download.href = downloadUrl;
        download.setAttribute('download', data.fileName || 'ExcelLens-export');
        requireEl('exportFileDetails').textContent =
          `${data.fileName} · ${this.formatBytes(data.size)}`;
        requireEl('exportSnapshot').textContent = this.resultSource
          ? localize('ui.export.source', { resultSource: this.resultSource })
          : '';
        this.refresh();
        return;
      }
      if (data.status === 'failed' || data.status === 'cancelled') {
        this.running = false;
        requireButton('exportCancelBtn').hidden = true;
        if (data.status === 'cancelled') {
          requireEl('exportStage').textContent = localize('ui.export.exportCanceled');
        } else {
          this.showFailure(localize('ui.export.exportFailed', { msg: data.error || localize('ui.export.unknownError') }));
        }
        this.refresh();
        return;
      }
      const delay = performance.now() - pollStarted < 50 ? 340 : 0;
      this.timer = this.timers.setTimeout(() => {
        void this.poll();
      }, delay);
    } catch (err: unknown) {
      if (!current()) return;
      if (getHttpStatus(err) === 404) {
        this.running = false;
        requireButton('exportCancelBtn').hidden = true;
        requireButton('exportRetryBtn').hidden = true;
        this.showFailure(localize('ui.export.exportTaskBecomeInvalidRe'));
        this.refresh();
        return;
      }
      this.showFailure(localize('ui.export.failedReadStatus', { detail: errorMessage(err) }));
      requireButton('exportRetryBtn').hidden = false;
      // A transport failure says nothing about the server job's completion.
      // Keep cancellation and the task identity, with bounded automatic retries.
      if (++this.failures <= 3) {
        this.timer = this.timers.setTimeout(
          () => {
            void this.poll();
          },
          Math.min(8000, 1000 * 2 ** (this.failures - 1)),
        );
      }
      this.refresh();
    } finally {
      if (ticket === this.serial && (!this.running || this.failures > 3)) {
        this.activity?.end();
        this.activity = null;
      }
      if (this.pending === ctrl) this.pending = null;
    }
  }

  formatBytes(value: unknown): string {
    return formatBytes(value);
  }

  async cancel(): Promise<void> {
    if (!this.job || !this.running) return;
    const ticket = this.serial;
    const job = this.job;
    const active = (): boolean => ticket === this.serial && job === this.job && this.running;
    try {
      await this.api('/api/export/cancel', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ id: job }),
      });
      if (active()) {
        requireEl('exportStage').textContent = localize('ui.export.canceling');
        this.failures = 0;
        void this.poll();
      }
    } catch (e: unknown) {
      if (active()) {
        this.toast(errorMessage(e), 'error');
      }
    }
  }

  async folder(): Promise<void> {
    try {
      await this.api('/api/export/folder', { method: 'POST' });
    } catch (e: unknown) {
      this.toast(errorMessage(e), 'error');
    }
  }
}
