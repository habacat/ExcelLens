import { interfaceLocale, t as localize } from '../core/i18n.ts';
import type { ApiClient, ToastTone } from '../contracts/common.ts';
import type { CellData } from '../contracts/workbook.ts';
import { errorMessage } from '../core/display-format.ts';
import { byId, requireButton, requireEl } from '../core/dom.ts';
import type { FileFormatsRegistry } from '../core/formats.ts';
import { createStatsRequests, type ConditionalStatsRequestQueue } from './conditional.ts';
import type { FrozenPanes } from './freeze.ts';
import type { GridNavigation } from './navigation.ts';
import type { WorkbookState } from './state.ts';
import {
  decodeConditionalStatsCancelResponse,
  decodeConditionalStatsStartResponse,
  decodeConditionalStatsStatusResponse,
} from '../core/http-decoders.generated.ts';

export interface ConditionalStatsDeps {
  readonly S: WorkbookState;
  readonly api: ApiClient;
  readonly fileFormats: FileFormatsRegistry;
  readonly toast: (message: string, tone?: ToastTone) => void;
  readonly resetGridDOM: () => void;
  readonly renderGridFromCurrentWindow: () => void;
  readonly invalidateViewport: (options?: { readonly preserveDOM?: boolean }) => void;
  readonly loadViewport: (
    force?: boolean,
    expectedEpoch?: number,
    strict?: boolean,
  ) => Promise<void>;
  readonly getCell: (sheet: string, ref: string) => Promise<CellData>;
  readonly selectCell: GridNavigation['selectCell'];
  readonly getFrozenPanes: () => FrozenPanes;
}

export class SheetConditionalStats {
  private readonly d: ConditionalStatsDeps;
  private statsRequests: ConditionalStatsRequestQueue | null = null;

  constructor(deps: ConditionalStatsDeps) {
    this.d = deps;
  }

  private getConditionalStatsRequests(): ConditionalStatsRequestQueue {
    const post = (payload: { sheet: string } | { id: string }) => ({
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
      activity: false,
    });
    this.statsRequests ??= createStatsRequests(
      sheet => this.d.api('/api/conditional-stats/start', post({ sheet }), decodeConditionalStatsStartResponse),
      id => this.d.api('/api/conditional-stats/cancel', post({ id }), decodeConditionalStatsCancelResponse),
    );
    return this.statsRequests;
  }

  updateSourceAppearance(): void {
    const { S, fileFormats } = this.d;
    const workspace = requireEl('workspace');
    workspace.classList.toggle(
      'source-sheet-view',
      S.showStyles && fileFormats.source(S.source?.format).styled,
    );
    workspace.classList.toggle('source-no-gridlines', S.showStyles && !S.sourceGridLines);
    workspace.classList.toggle('source-html-view', S.showStyles && S.source?.format === 'xls-html');
  }

  toggleOriginalFormat(): void {
    const { S, resetGridDOM, renderGridFromCurrentWindow, getFrozenPanes } = this.d;
    S.showStyles = !S.showStyles;
    this.updateSourceAppearance();
    const formatBtn = requireButton('formatBtn');
    formatBtn.classList.toggle('format-active', S.showStyles);
    formatBtn.setAttribute('aria-pressed', String(S.showStyles));
    if (!S.showStyles) {
      if (S.conditionalStatsJob) this.cancelConditionalStats(true, false);
      else this.updateConditionalStatsUI('');
    }
    resetGridDOM();
    renderGridFromCurrentWindow();
    getFrozenPanes().schedule(true);
    if (S.showStyles && S.indexReady && S.sheet) {
      const skipped = S.tilesSkippedConditional;
      if (skipped) this.refreshViewportForConditionalStats(S.sheetEpoch);
      if (S.conditionalStatsState !== 'done' && S.conditionalStatsState !== 'not_needed') {
        void this.startConditionalStats(S.sheet, S.sheetEpoch, {
          refreshOnReady: !skipped && Boolean(S.viewportData?.data.conditionalStatsPending),
        });
      }
    }
  }

  updateConditionalStatsUI(
    state: string,
    text = '',
    options: { readonly canCancel?: boolean; readonly canRetry?: boolean } = {},
  ): void {
    const { canCancel = false, canRetry = false } = options;
    const { S } = this.d;
    const box = byId('conditionalStatsStatus');
    S.conditionalStatsState = state || '';
    if (!box) return;
    const visible = Boolean(
      S.opened && S.showStyles && state && state !== 'done' && state !== 'not_needed',
    );
    box.hidden = !visible;
    box.dataset.state = state || '';
    if (!visible) return;
    requireEl('conditionalStatsText').textContent = text;
    requireEl('conditionalStatsCancel').hidden = !canCancel;
    requireEl('conditionalStatsRetry').hidden = !canRetry;
  }

  refreshViewportForConditionalStats(epoch: number): void {
    const {
      S,
      invalidateViewport,
      loadViewport,
      toast,
      getFrozenPanes,
      getCell,
      selectCell,
    } = this.d;
    if (epoch !== S.sheetEpoch || !S.indexReady || !S.sheet || !S.showStyles) return;
    S.tilesSkippedConditional = false;
    const cached = S.sheetViews.get(S.sheet);
    if (cached) {
      S.sheetViewsBytes -= cached.bytes;
      S.sheetViews.delete(S.sheet);
    }
    invalidateViewport({ preserveDOM: true });
    const frozenPanes = getFrozenPanes();
    frozenPanes.reset({ preserveDOM: true });
    loadViewport(true, epoch).catch((error: unknown) => {
      if (epoch === S.sheetEpoch && !(error instanceof Error && error.name === 'AbortError')) {
        toast(errorMessage(error), 'error');
      }
    });
    frozenPanes.schedule(true);
    const selected = S.selected;
    const request = S.viewportRequest;
    if (selected?.ref) {
      const { ref, row, col, crosshair } = selected;
      getCell(S.sheet, ref)
        .then((cell) => {
          // Refresh presentation only. A range can outlive its cell model,
          // and the same address may have been reselected in a new projection.
          if (epoch === S.sheetEpoch && request === S.viewportRequest && S.selected === selected && S.showStyles) {
            selectCell(cell, row, col, ref, S.selectedVisualIndex, true, true, crosshair);
          }
        })
        .catch(() => {
          // Ignore stale cell refresh errors.
        });
    }
  }

  cancelConditionalStats(sendCancel = true, showCancelled = false): void {
    const { S } = this.d;
    const epoch = S.sheetEpoch;
    ++S.conditionalStatsSeq;
    if (S.conditionalStatsTimer) {
      clearTimeout(S.conditionalStatsTimer);
      S.conditionalStatsTimer = 0;
    }
    const jobID =
      S.conditionalStatsJob && S.conditionalStatsJob !== 'starting'
        ? S.conditionalStatsJob
        : null;
    const hadActive = Boolean(S.conditionalStatsJob);
    S.conditionalStatsJob = null;
    let cancelPromise: Promise<unknown> = Promise.resolve();
    if (sendCancel && hadActive) {
      cancelPromise = this.getConditionalStatsRequests()
        .cancel(jobID)
        .catch(() => undefined);
    }
    if (showCancelled && S.showStyles && S.indexReady) {
      this.updateConditionalStatsUI('cancelled', localize('ui.sheetConditionalStats.conditionalStatisticsHaveCanceled'), { canRetry: true });
      void cancelPromise.then(() => {
        if (epoch === S.sheetEpoch && S.showStyles && S.conditionalStatsState === 'cancelled') {
          this.refreshViewportForConditionalStats(epoch);
        }
      });
    } else {
      this.updateConditionalStatsUI('');
    }
  }

  async startConditionalStats(
    sheetName: string,
    epoch: number,
    options: { readonly refreshOnReady?: boolean } = {},
  ): Promise<void> {
    const { refreshOnReady = false } = options;
    const { S, api } = this.d;
    if (!S.showStyles || !S.indexReady || !sheetName || epoch !== S.sheetEpoch || S.conditionalStatsJob) {
      return;
    }
    if (!this.d.fileFormats.source(S.source?.format).conditionalMetadata) {
      this.updateConditionalStatsUI('not_needed');
      return;
    }
    const seq = ++S.conditionalStatsSeq;
    S.conditionalStatsJob = 'starting';
    try {
      const start = await this.getConditionalStatsRequests().start(sheetName);
      if (seq !== S.conditionalStatsSeq || epoch !== S.sheetEpoch || !this.d.S.showStyles) {
        if (seq === S.conditionalStatsSeq) S.conditionalStatsJob = null;
        return;
      }
      if (!start.needed) {
        S.conditionalStatsJob = null;
        this.updateConditionalStatsUI('not_needed');
        if (refreshOnReady) this.refreshViewportForConditionalStats(epoch);
        return;
      }
      if (start.ready) {
        S.conditionalStatsJob = null;
        this.updateConditionalStatsUI('done');
        if (refreshOnReady) this.refreshViewportForConditionalStats(epoch);
        return;
      }
      if (start.status === 'error' || !start.jobId) {
        S.conditionalStatsJob = null;
        this.updateConditionalStatsUI(
          'error',
          start.error ? localize('ui.sheetConditionalStats.conditionalStatisticsFailed', { detail: start.error }) : localize('ui.sheetConditionalStats.failedPerformConditionalStatisticsCalculations'),
          { canRetry: true },
        );
        return;
      }
      const jobId = start.jobId;
      S.conditionalStatsJob = jobId;
      const baseLabel = start.damaged ? localize('ui.sheetConditionalStats.conditionalStatisticsBeingRebuilt') : localize('ui.sheetConditionalStats.conditionalStatisticsBeingCalculated');
      this.updateConditionalStatsUI(start.status || 'running', baseLabel, { canCancel: true });
      const poll = async (): Promise<void> => {
        if (seq !== S.conditionalStatsSeq || epoch !== S.sheetEpoch || !S.showStyles) {
          if (seq === S.conditionalStatsSeq) S.conditionalStatsJob = null;
          return;
        }
        try {
          const pollStarted = performance.now();
          const st = await api(
            `/api/conditional-stats/status?id=${encodeURIComponent(jobId)}&wait=1`,
            { activity: false },
            decodeConditionalStatsStatusResponse,
          );
          if (seq !== S.conditionalStatsSeq || epoch !== S.sheetEpoch || !this.d.S.showStyles) {
            if (seq === S.conditionalStatsSeq) S.conditionalStatsJob = null;
            return;
          }
          if (st.status === 'done') {
            S.conditionalStatsJob = null;
            this.updateConditionalStatsUI('done');
            this.refreshViewportForConditionalStats(epoch);
            return;
          }
          if (st.status === 'cancelled') {
            S.conditionalStatsJob = null;
            this.updateConditionalStatsUI('cancelled', localize('ui.sheetConditionalStats.conditionalStatisticsHaveCanceled'), { canRetry: true });
            this.refreshViewportForConditionalStats(epoch);
            return;
          }
          if (st.status === 'error') {
            S.conditionalStatsJob = null;
            this.updateConditionalStatsUI(
              'error',
              st.error ? localize('ui.sheetConditionalStats.conditionalStatisticsFailed', { detail: st.error }) : localize('ui.sheetConditionalStats.failedPerformConditionalStatisticsCalculations'),
              { canRetry: true },
            );
            this.refreshViewportForConditionalStats(epoch);
            return;
          }
          const label = st.damaged ? localize('ui.sheetConditionalStats.conditionalStatisticsBeingRebuilt') : localize('ui.sheetConditionalStats.conditionalStatisticsBeingCalculated');
          const pct =
            st.totalRows > 0
              ? ` ${Math.min(99, Math.floor((st.doneRows * 100) / st.totalRows))}%`
              : '';
          const rowsText =
            st.totalRows > 0
              ? localize('ui.sheetConditionalStats.row', { doneRows: st.doneRows.toLocaleString(interfaceLocale()), totalRows: st.totalRows.toLocaleString(interfaceLocale()) })
              : '';
          this.updateConditionalStatsUI(st.status || 'running', `${label}${pct}${rowsText}`, {
            canCancel: true,
          });
          const delay = performance.now() - pollStarted < 50 ? 280 : 0;
          S.conditionalStatsTimer = window.setTimeout(() => {
            void poll();
          }, delay);
        } catch (error: unknown) {
          if (seq !== S.conditionalStatsSeq || epoch !== S.sheetEpoch || !this.d.S.showStyles) {
            if (seq === S.conditionalStatsSeq) S.conditionalStatsJob = null;
            return;
          }
          S.conditionalStatsJob = null;
          this.updateConditionalStatsUI(
            'error',
            localize('ui.sheetConditionalStats.failedReadConditionalStatisticsStatus', { detail: errorMessage(error) }),
            { canRetry: true },
          );
        }
      };
      void poll();
    } catch (error: unknown) {
      if (seq !== S.conditionalStatsSeq || epoch !== S.sheetEpoch) return;
      S.conditionalStatsJob = null;
      if (this.d.S.showStyles) {
        this.updateConditionalStatsUI(
          'error',
          localize('ui.sheetConditionalStats.conditionalStatisticsLaunchFailed', { detail: errorMessage(error) }),
          { canRetry: true },
        );
      }
    }
  }
}
