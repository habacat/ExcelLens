/**
 * Interactive BI Dashboard (lazy-loaded multi-widget cards, global slicers,
 * cross-chart linkage, drag-and-drop ordering, presentation mode) and
 * Metadata-driven Template Gallery controller.
 */
import { t as localize } from '../core/i18n.ts';
import type {
  AnalysisAggregateKind,
  AnalysisField,
  AnalysisFilter,
  AnalysisMetric,
  AnalysisReport,
  AnalysisResult,
  AnalysisTransformOp,
  AnalysisWorkspaceResponse,
  DashboardConfig,
  DashboardSlicerConfig,
  DashboardWidgetConfig,
  SourceScope,
} from '../contracts/analysis.ts';
import type { PostClient, ToastFn } from '../contracts/common.ts';
import { errorMessage, escapeHtml, icon } from '../core/display-format.ts';
import { byId, requireEl } from '../core/dom.ts';
import type { ChartViewSettings } from './chart-export-model.ts';
import { revalidateChartExport } from './chart-export.ts';
import {
  CHART_MODES,
  drawChart,
  isChartMode,
  releaseCanvas,
  resizeCharts,
  type ChartMode,
  type ChartRenderOptions,
  type ChartResultLike,
} from './charts.ts';
import { formatAnalysisNumber } from './numbers.ts';
import {
  metricCell,
  projectChartResult,
  projectMetric,
  type AnalysisResultCache,
  type AnalysisResultSnapshot,
  type WorkspaceAnalysisQuery,
} from './results.ts';
import { templateCategoryLabel, type AnalysisTemplate } from './templates.ts';

export interface MutableAnalysisWorkspace {
  readonly sheets: AnalysisWorkspaceResponse['sheets'];
  readonly reports: AnalysisWorkspaceResponse['reports'];
  dashboardOrder: readonly string[] | null;
  dashboardConfig?: DashboardConfig | null;
  readonly sourceSheets: AnalysisWorkspaceResponse['sourceSheets'];
  readonly workbook: string;
  readonly fingerprint: string;
}

export interface DashboardFieldChoice {
  readonly id: string;
  readonly name: string;
  readonly numeric?: boolean;
}

export interface ExecutedAnalysisQuery {
  readonly result: AnalysisResult;
  readonly job: string;
  readonly sourceFields?: readonly AnalysisField[];
  readonly query?: WorkspaceAnalysisQuery;
  readonly current: () => boolean;
}

export interface AnalysisDashboardState {
  opened: boolean;
  tab: string;
  fingerprint: string;
  book: string;
  openSerial: number;
  source: string;
  activeReportID: string;
  workspace: MutableAnalysisWorkspace | null;
  dashboardObserver: IntersectionObserver | null;
  reportCache: AnalysisResultCache;
  fields: readonly AnalysisField[];
  query: WorkspaceAnalysisQuery | null;
  activeResultQuery: WorkspaceAnalysisQuery | null;
  templateCategory: string;
  templateText: string;
}

export interface AnalysisDashboardDeps {
  readonly root: HTMLElement;
  readonly state: AnalysisDashboardState;
  readonly templates: readonly AnalysisTemplate[];
  readonly post: PostClient;
  readonly toast: ToastFn;
  readonly askText: (title: string, initial?: string, hint?: string) => Promise<string | null>;
  readonly refreshWorkspace: () => Promise<boolean | undefined>;
  readonly openReport: (report: AnalysisReport) => Promise<void>;
  readonly executeQuery: (
    query: WorkspaceAnalysisQuery,
    options?: { readonly signal?: AbortSignal },
  ) => Promise<ExecutedAnalysisQuery>;
  readonly effectiveMetrics: (
    query: Pick<WorkspaceAnalysisQuery, 'metrics' | 'value' | 'aggregate'> | null | undefined,
  ) => readonly AnalysisMetric[];
  readonly activateResult: (snapshot: AnalysisResultSnapshot) => boolean;
  readonly renderResult: (result: AnalysisResult, query: WorkspaceAnalysisQuery) => void;
  readonly drill: (
    keys: readonly string[],
    colKey: string,
    offset?: number,
    columnSelected?: boolean,
  ) => Promise<void>;
  readonly openResultImage: (
    snapshot: AnalysisResultSnapshot,
    canvas: HTMLCanvasElement,
    expectedResult: ChartResultLike,
    mode: ChartMode,
    index: number,
    title: string,
    current: () => boolean,
    view?: ChartViewSettings,
  ) => void;
  readonly allFields: () => readonly DashboardFieldChoice[];
  readonly setTab: (tab: 'pivot' | 'dashboard' | 'sheets' | 'templates') => Promise<void> | void;
  readonly queryBase: (source: string) => WorkspaceAnalysisQuery;
  readonly renderFields: () => void;
  readonly renderBuilder: () => void;
  readonly run: () => Promise<void>;
}

interface DashboardChartToken {
  readonly snapshot: AnalysisResultSnapshot;
  readonly mode: ChartMode;
  readonly metric: number;
}

interface LinkageFilterState {
  readonly reportId: string;
  readonly source: string;
  readonly field: string;
  readonly fieldLabel: string;
  readonly value: string;
}

interface RenderedCardHandle {
  readonly card: HTMLElement;
  readonly plot: HTMLElement;
  readonly renderBody: () => void;
}

type DashboardCardViewMode = 'chart' | 'table' | 'kpi';
type DashboardSlicerMode = 'search' | 'in' | 'range';

interface ReadonlyDashboardConfig {
  readonly widgets?: readonly DashboardWidgetConfig[];
  readonly slicers?: readonly DashboardSlicerConfig[];
  readonly linkage?: boolean;
}

const EMPTY_DASHBOARD_CONFIG: ReadonlyDashboardConfig = Object.freeze({
  widgets: Object.freeze([]),
  slicers: Object.freeze([]),
  linkage: false,
});

const MAX_DASHBOARD_SLICERS = 12;
const MAX_CARD_TABLE_ROWS = 30;
const ICON_ID_PATTERN = /^[a-z0-9-]+$/i;

function isAbortError(error: unknown): boolean {
  return error instanceof Error && error.name === 'AbortError';
}

function cloneJson<T>(value: T): T {
  return JSON.parse(JSON.stringify(value)) as T;
}

function normalizeViewMode(mode: string | undefined): DashboardCardViewMode {
  return mode === 'table' || mode === 'kpi' ? mode : 'chart';
}

function normalizeColSpan(span: number | undefined): 1 | 2 | 3 {
  return span === 1 || span === 3 ? span : 2;
}

function normalizeSlicerMode(mode: string | undefined): DashboardSlicerMode {
  return mode === 'in' || mode === 'range' ? mode : 'search';
}

function chartModeLabels(): ReadonlyMap<string, string> {
  const map = new Map<string, string>();
  const select = byId('analysisChartSelect');
  if (select instanceof HTMLSelectElement) {
    for (const opt of select.options) {
      map.set(opt.value, opt.textContent || opt.value);
    }
  }
  return map;
}

function metricDisplayName(
  metric: AnalysisMetric | undefined,
  index: number,
  fields: readonly AnalysisField[] | undefined,
): string {
  if (!metric) return `M${index + 1}`;
  if (metric.name?.trim()) return metric.name.trim();
  if (metric.aggregate === 'formula' && metric.formula) return metric.formula;
  const fieldName = metric.field
    ? (fields?.find((f) => f.id === metric.field)?.name ?? metric.field)
    : '';
  return fieldName ? `${fieldName} (${metric.aggregate})` : metric.aggregate;
}

function slicerToFilter(
  fieldId: string,
  mode: DashboardSlicerMode,
  rawValue: string,
): AnalysisFilter | null {
  const val = rawValue.trim();
  if (!val) return null;
  if (mode === 'in') {
    const normalized = val.replace(/，/g, ',');
    return normalized.includes(',') || normalized.includes('|')
      ? { field: fieldId, op: 'in', value: normalized }
      : { field: fieldId, op: 'eq', value: normalized };
  }
  if (mode === 'range') {
    if (val.includes('..')) {
      return { field: fieldId, op: 'between', value: val };
    }
    if (val.startsWith('>=')) return { field: fieldId, op: 'gte', value: val.slice(2).trim() };
    if (val.startsWith('<=')) return { field: fieldId, op: 'lte', value: val.slice(2).trim() };
    if (val.startsWith('>')) return { field: fieldId, op: 'gt', value: val.slice(1).trim() };
    if (val.startsWith('<')) return { field: fieldId, op: 'lt', value: val.slice(1).trim() };
    return { field: fieldId, op: 'gte', value: val };
  }
  return { field: fieldId, op: 'contains', value: val };
}

export class AnalysisDashboardController {
  private readonly d: AnalysisDashboardDeps;
  private readonly slicerValues = new Map<string, string>();
  private readonly renderedCards = new Map<string, RenderedCardHandle>();
  private readonly visibleCards = new Map<string, () => void>();
  private readonly cardAborts = new Set<AbortController>();
  private linkageFilter: LinkageFilterState | null = null;
  private configSave?: {
    book: string;
    serial: number;
    confirmed: DashboardConfig | null;
    revision: number;
    tail: Promise<void>;
  };
  private boundBookKey = '';
  private slicerTimer: ReturnType<typeof setTimeout> | undefined;
  private resizeTimer: ReturnType<typeof setTimeout> | undefined;

  constructor(deps: AnalysisDashboardDeps) {
    this.d = deps;
  }

  bindToolbar(): void {
    const linkageToggle = byId('analysisDashboardLinkage');
    if (linkageToggle instanceof HTMLInputElement) {
      linkageToggle.addEventListener('change', () => {
        const cfg = this.currentConfig();
        cfg.linkage = linkageToggle.checked;
        void this.persistConfig(cfg);
        if (!cfg.linkage && this.linkageFilter) {
          this.linkageFilter = null;
          this.renderDashboard();
        }
      });
    }

    const addSlicerBtn = byId('analysisDashboardAddSlicer');
    if (addSlicerBtn instanceof HTMLButtonElement) {
      addSlicerBtn.addEventListener('click', () => {
        void this.addSlicer();
      });
    }

    const presentBtn = byId('analysisDashboardPresent');
    if (presentBtn instanceof HTMLButtonElement) {
      presentBtn.addEventListener('click', () => {
        this.togglePresent();
      });
    }
  }

  isPresenting(): boolean {
    return this.d.root.classList.contains('is-presenting');
  }

  togglePresent(force?: boolean): void {
    const next = force ?? !this.isPresenting();
    this.d.root.classList.toggle('is-presenting', next);
    const btn = byId('analysisDashboardPresent');
    const span = btn?.querySelector('span');
    if (span) {
      span.textContent = next
        ? localize('ui.dashboard.exitPresent')
        : localize('ui.dashboard.present');
    }
    if (this.resizeTimer !== undefined) clearTimeout(this.resizeTimer);
    this.resizeTimer = setTimeout(() => {
      this.resizeTimer = undefined;
      if (this.d.state.opened && typeof requestAnimationFrame === 'function') resizeCharts();
    }, 50);
  }

  releaseCards(): void {
    this.d.state.dashboardObserver?.disconnect();
    this.d.state.dashboardObserver = null;
    for (const controller of this.cardAborts) {
      controller.abort();
    }
    this.cardAborts.clear();
    this.visibleCards.clear();
    const host = byId('analysisDashboardCards');
    if (host) {
      for (const canvas of host.querySelectorAll('canvas')) {
        releaseCanvas(canvas, { forgetSnapshot: true });
      }
      host.replaceChildren();
    }
    this.renderedCards.clear();
  }

  releaseHiddenCanvases(): void {
    for (const controller of this.cardAborts) {
      controller.abort();
    }
    this.cardAborts.clear();
    const host = byId('analysisDashboardCards');
    if (!host) return;
    for (const canvas of host.querySelectorAll('canvas')) {
      releaseCanvas(canvas);
    }
  }

  restoreVisibleCanvases(): void {
    if (!this.d.state.opened || this.d.state.tab !== 'dashboard') return;
    for (const handle of this.renderedCards.values()) {
      if (!handle.card.isConnected) continue;
      const canvas = handle.plot.querySelector('canvas');
      if (canvas && (canvas.width === 0 || canvas.height === 0)) {
        handle.renderBody();
      }
    }
    for (const [id, ensureLoaded] of this.visibleCards) {
      if (!this.renderedCards.has(id)) {
        ensureLoaded();
      }
    }
  }

  resetRuntimeState(): void {
    if (this.slicerTimer !== undefined) {
      clearTimeout(this.slicerTimer);
      this.slicerTimer = undefined;
    }
    this.slicerValues.clear();
    this.releaseCards();
    const slicers = byId('analysisDashboardSlicers');
    if (slicers) {
      slicers.hidden = true;
      slicers.replaceChildren();
    }
    const banner = byId('analysisDashboardLinkageBanner');
    if (banner) {
      banner.hidden = true;
      banner.replaceChildren();
    }
    this.linkageFilter = null;
    this.boundBookKey = '';
    if (this.isPresenting()) this.togglePresent(false);
    if (this.resizeTimer !== undefined) {
      clearTimeout(this.resizeTimer);
      this.resizeTimer = undefined;
    }
  }

  refreshDisplayedCards(): void {
    for (const handle of this.renderedCards.values()) {
      if (handle.card.isConnected) handle.renderBody();
    }
  }

  private syncBookScope(): void {
    const key = `${this.d.state.fingerprint}#${this.d.state.openSerial}`;
    if (this.boundBookKey !== key) {
      this.boundBookKey = key;
      this.slicerValues.clear();
      this.renderedCards.clear();
      this.linkageFilter = null;
    }
  }

  private readConfig(): ReadonlyDashboardConfig {
    return this.d.state.workspace?.dashboardConfig ?? EMPTY_DASHBOARD_CONFIG;
  }

  private currentConfig(): DashboardConfig {
    const raw = this.d.state.workspace?.dashboardConfig;
    return {
      widgets: raw?.widgets ? cloneJson(raw.widgets) : [],
      slicers: raw?.slicers ? cloneJson(raw.slicers) : [],
      linkage: Boolean(raw?.linkage),
    };
  }

  private widgetConfigFor(
    cfg: ReadonlyDashboardConfig,
    reportId: string,
  ): Readonly<DashboardWidgetConfig> {
    const found = cfg.widgets?.find((w) => w.reportId === reportId);
    if (found) return found;
    return { reportId, colSpan: 2, viewMode: 'chart' };
  }

  private async persistConfig(next: DashboardConfig, notify = false): Promise<void> {
    const { state, post, toast } = this.d;
    const book = state.fingerprint;
    const openSerial = state.openSerial;
    const knownReports = new Set((state.workspace?.reports ?? []).map((r) => r.id));
    const sanitized: DashboardConfig = {
      widgets: (next.widgets ?? []).filter((w) => knownReports.has(w.reportId)),
      slicers: (next.slicers ?? []).slice(0, MAX_DASHBOARD_SLICERS),
      linkage: Boolean(next.linkage),
    };
    if (!state.workspace) return;
    if (this.configSave?.book !== book || this.configSave.serial !== openSerial) {
      this.configSave = {
        book, serial: openSerial, confirmed: state.workspace.dashboardConfig ?? null,
        revision: 0, tail: Promise.resolve(),
      };
    }
    const queue = this.configSave;
    const revision = ++queue.revision;
    state.workspace.dashboardConfig = sanitized;
    const current = (): boolean => state.fingerprint === book && state.openSerial === openSerial;
    queue.tail = queue.tail.then(async () => {
      if (!current()) return;
      try {
        await post('/api/analysis/dashboard/config', { config: sanitized }, {
          headers: { 'X-ExcelLens-Workbook': book },
        });
        queue.confirmed = sanitized;
        if (current() && notify) toast(localize('ui.dashboard.configSaved'), 'success');
      } catch (e: unknown) {
        if (!current()) return;
        if (state.workspace && revision === queue.revision) {
          state.workspace.dashboardConfig = queue.confirmed;
          this.renderDashboard();
        }
        toast(errorMessage(e), 'error');
      }
    });
    await queue.tail;
    if (this.configSave === queue && revision === queue.revision) this.configSave = undefined;
  }

  private updateWidgetConfig(
    reportId: string,
    patch: Partial<Omit<DashboardWidgetConfig, 'reportId'>>,
  ): DashboardWidgetConfig {
    const cfg = this.currentConfig();
    const list = cfg.widgets ?? [];
    const idx = list.findIndex((w) => w.reportId === reportId);
    const updated: DashboardWidgetConfig = {
      ...(idx >= 0 ? list[idx] : { reportId, colSpan: 2, viewMode: 'chart' }),
      ...patch,
      reportId,
    };
    if (idx >= 0) list[idx] = updated;
    else list.push(updated);
    cfg.widgets = list;
    void this.persistConfig(cfg);
    return updated;
  }

  private async addSlicer(): Promise<void> {
    const { state, askText, allFields } = this.d;
    if ((this.readConfig().slicers?.length ?? 0) >= MAX_DASHBOARD_SLICERS) return;

    const firstRowId = state.workspace?.reports[0]?.query.rows?.[0] ?? '';
    const fields = allFields();
    const suggestedField =
      fields.find((f) => f.id === firstRowId)?.name ??
      fields.find((f) => !f.numeric)?.name ??
      fields[0]?.name ??
      '';
    const book = state.fingerprint;
    const openSerial = state.openSerial;
    const entered = await askText(
      localize('ui.dashboard.addSlicer'),
      suggestedField,
      localize('ui.dashboard.slicerPromptField'),
    );
    const clean = entered?.trim() ?? '';
    if (!clean || book !== state.fingerprint || openSerial !== state.openSerial) return;

    const cfg = this.currentConfig();
    const slicers = cfg.slicers ?? [];
    if (slicers.length >= MAX_DASHBOARD_SLICERS) return;
    const slicer: DashboardSlicerConfig = {
      id: `S_${Date.now().toString(36)}_${slicers.length}`,
      label: clean.slice(0, 60),
      field: clean.slice(0, 80),
      mode: 'search',
    };
    cfg.slicers = [...slicers, slicer];
    await this.persistConfig(cfg, true);
    this.renderSlicers();
  }

  private buildCardQuery(report: AnalysisReport): WorkspaceAnalysisQuery {
    const viewQuery = cloneJson({ ...report.query, rows: report.query.rows ?? [] });
    const filters = [...(viewQuery.dashboardFilters ?? [])];
    const cfg = this.readConfig();
    for (const slicer of cfg.slicers ?? []) {
      if (slicer.source && slicer.source !== report.query.source) continue;
      const filter = slicerToFilter(slicer.field, normalizeSlicerMode(slicer.mode), this.slicerValues.get(slicer.id) ?? '');
      if (filter) filters.push(filter);
    }
    const link = this.linkageFilter;
    if (link && cfg.linkage && report.id !== link.reportId) {
      filters.push({
        field: report.query.source === link.source && !link.field.startsWith('D_') ? link.field : link.fieldLabel,
        op: link.value === '' ? 'blank' : 'eq',
        value: link.value,
      });
    }
    if (filters.length) viewQuery.dashboardFilters = filters;
    return viewQuery;
  }

  private renderSlicers(): void {
    const cfg = this.readConfig();
    const linkageToggle = byId('analysisDashboardLinkage');
    if (linkageToggle instanceof HTMLInputElement) {
      linkageToggle.checked = Boolean(cfg.linkage);
    }

    const bar = byId('analysisDashboardSlicers');
    if (!bar) return;
    const slicers = cfg.slicers ?? [];
    if (!slicers.length) {
      bar.hidden = true;
      bar.replaceChildren();
      return;
    }
    bar.hidden = false;
    bar.replaceChildren();

    for (const slicer of slicers) {
      const chip = document.createElement('div');
      chip.className = 'analysis-slicer-chip';
      chip.dataset.slicerId = slicer.id;

      const label = document.createElement('label');
      label.textContent = slicer.label;

      const modeSel = document.createElement('select');
      modeSel.className = 'analysis-control';
      modeSel.setAttribute('aria-label', slicer.label);
      const currentMode = normalizeSlicerMode(slicer.mode);
      const modes: readonly (readonly [DashboardSlicerMode, string])[] = [
        ['search', localize('ui.common.including')],
        ['in', localize('ui.queryEditor.multipleValueMatching')],
        ['range', localize('ui.common.between')],
      ];
      for (const [val, text] of modes) {
        modeSel.append(new Option(text, val, false, val === currentMode));
      }

      const input = document.createElement('input');
      input.type = 'search';
      input.className = 'analysis-control';
      input.value = this.slicerValues.get(slicer.id) ?? '';
      input.placeholder =
        currentMode === 'range'
          ? localize('ui.dashboard.slicerRangePlaceholder')
          : localize('ui.dashboard.slicerSearchPlaceholder');
      input.setAttribute('aria-label', `${slicer.label} ${localize('ui.common.filteringValues')}`);

      const applyInput = (): void => {
        const nextVal = input.value.trim();
        if (nextVal) this.slicerValues.set(slicer.id, nextVal);
        else this.slicerValues.delete(slicer.id);
        this.renderDashboard();
      };

      input.addEventListener('input', () => {
        if (this.slicerTimer !== undefined) clearTimeout(this.slicerTimer);
        this.slicerTimer = setTimeout(() => {
          this.slicerTimer = undefined;
          applyInput();
        }, 280);
      });
      input.addEventListener('change', () => {
        if (this.slicerTimer !== undefined) {
          clearTimeout(this.slicerTimer);
          this.slicerTimer = undefined;
        }
        applyInput();
      });

      modeSel.addEventListener('change', () => {
        const nextMode = normalizeSlicerMode(modeSel.value);
        input.placeholder =
          nextMode === 'range'
            ? localize('ui.dashboard.slicerRangePlaceholder')
            : localize('ui.dashboard.slicerSearchPlaceholder');
        const nextCfg = this.currentConfig();
        const target = nextCfg.slicers?.find((s) => s.id === slicer.id);
        if (target) target.mode = nextMode;
        void this.persistConfig(nextCfg);
        if (this.slicerValues.get(slicer.id)) this.renderDashboard();
      });

      const removeBtn = document.createElement('button');
      removeBtn.type = 'button';
      removeBtn.className = 'analysis-slicer-remove';
      removeBtn.textContent = '×';
      removeBtn.title = localize('ui.common.remove');
      removeBtn.setAttribute('aria-label', `${localize('ui.common.remove')} ${slicer.label}`);
      removeBtn.onclick = (): void => {
        const nextCfg = this.currentConfig();
        nextCfg.slicers = (nextCfg.slicers ?? []).filter((s) => s.id !== slicer.id);
        const hadValue = this.slicerValues.delete(slicer.id);
        void this.persistConfig(nextCfg);
        this.renderSlicers();
        if (hadValue) this.renderDashboard();
      };

      chip.append(label, modeSel, input, removeBtn);
      bar.append(chip);
    }
  }

  private renderLinkageBanner(): void {
    const banner = byId('analysisDashboardLinkageBanner');
    if (!banner) return;
    const link = this.linkageFilter;
    if (!link) {
      banner.hidden = true;
      banner.replaceChildren();
      return;
    }
    banner.hidden = false;
    banner.replaceChildren();

    const text = document.createElement('span');
    text.textContent = localize('ui.dashboard.linkageBanner', {
      field: link.fieldLabel,
      value: link.value || localize('ui.common.empty'),
    });

    const clearBtn = document.createElement('button');
    clearBtn.type = 'button';
    clearBtn.className = 'analysis-quiet-button';
    clearBtn.textContent = localize('ui.dashboard.clearLinkage');
    clearBtn.onclick = (): void => {
      this.linkageFilter = null;
      this.renderDashboard();
    };

    banner.append(text, clearBtn);
  }

  private handleCardInteraction(
    report: AnalysisReport,
    snapshot: AnalysisResultSnapshot,
    keys: readonly string[],
    col: string,
  ): void {
    const { state, activateResult, renderResult, drill } = this.d;
    const cfg = this.readConfig();
    if (cfg.linkage && keys.length > 0 && report.query.rows?.length) {
      const rowField = report.query.rows[0] ?? '';
      const val = keys[0] ?? '';
      if (
        this.linkageFilter?.reportId === report.id &&
        this.linkageFilter.value === val
      ) {
        this.linkageFilter = null;
      } else {
        const fieldLabel =
          report.query.transforms?.find((tr) => tr.id === rowField)?.name ??
          snapshot.sourceFields?.find((f) => f.id === rowField)?.name ??
          state.fields.find((f) => f.id === rowField)?.name ??
          rowField;
        this.linkageFilter = {
          reportId: report.id,
          source: report.query.source,
          field: rowField,
          fieldLabel,
          value: val,
        };
      }
      this.renderDashboard();
      return;
    }

    if (activateResult(snapshot) && state.activeResultQuery) {
      renderResult(snapshot.result, state.activeResultQuery);
      void drill(keys, col, 0, Boolean(state.activeResultQuery.columns?.length));
    }
  }

  private renderCardKpi(
    plot: HTMLElement,
    report: AnalysisReport,
    snapshot: AnalysisResultSnapshot,
    metric: number,
  ): void {
    const { effectiveMetrics } = this.d;
    const measures = effectiveMetrics(snapshot.query);
    const projected = projectMetric(snapshot.result, metric);
    const stage = document.createElement('div');
    stage.className = 'analysis-kpi-stage';

    const hero = document.createElement('div');
    hero.className = 'analysis-kpi-hero';
    const grandVal = formatAnalysisNumber(projected.grand) || projected.grand.display || '—';
    hero.textContent = grandVal;
    hero.title = projected.grand.exact || grandVal;

    const sub = document.createElement('div');
    sub.className = 'analysis-kpi-sub';
    const caption = metricDisplayName(measures[metric], metric, snapshot.sourceFields);
    const countText = String(snapshot.result.included);
    const extraMeasures = measures
      .slice(0, 4)
      .map((m, idx) => {
        if (idx === metric) return '';
        const c = metricCell(snapshot.result, null, 0, idx, true);
        return `${metricDisplayName(m, idx, snapshot.sourceFields)} ${formatAnalysisNumber(c) || c.display || '—'}`;
      })
      .filter(Boolean);
    sub.textContent = [
      `${caption} · ${formatAnalysisNumber({ display: countText, exact: countText })}`,
      ...extraMeasures,
    ].join(' · ');

    stage.append(hero, sub);

    const grid = document.createElement('div');
    grid.className = 'analysis-kpi-grid';
    if (projected.rows.length) {
      for (const row of projected.rows.slice(0, 4)) {
        const item = document.createElement('button');
        item.type = 'button';
        item.className = 'analysis-kpi-mini';
        item.style.border = '0';
        item.style.background = 'transparent';
        item.style.padding = '0';
        item.style.textAlign = 'left';
        item.style.cursor = 'pointer';
        const label = document.createElement('span');
        label.textContent = row.isOther
          ? row.otherCount
            ? localize('ui.pivotView.otherCategoryCount', { count: row.otherCount })
            : localize('ui.pivotView.otherCategory')
          : row.keys.join(' / ') || localize('ui.common.empty');
        const val = document.createElement('strong');
        val.textContent = formatAnalysisNumber(row.total) || row.total.display || '—';
        if (row.isOther) {
          item.style.cursor = 'default';
        } else {
          item.onclick = (): void => this.handleCardInteraction(report, snapshot, row.keys, '');
        }
        item.append(label, val);
        grid.append(item);
      }
    } else if (measures.length > 1) {
      measures.slice(0, 4).forEach((m, idx) => {
        const item = document.createElement('div');
        item.className = 'analysis-kpi-mini';
        const label = document.createElement('span');
        label.textContent = metricDisplayName(m, idx, snapshot.sourceFields);
        const val = document.createElement('strong');
        const cell = metricCell(snapshot.result, null, 0, idx, true);
        val.textContent = formatAnalysisNumber(cell) || cell.display || '—';
        item.append(label, val);
        grid.append(item);
      });
    }
    if (grid.childElementCount) stage.append(grid);
    plot.replaceChildren(stage);
  }

  private renderCardTable(
    plot: HTMLElement,
    report: AnalysisReport,
    snapshot: AnalysisResultSnapshot,
    metric: number,
  ): void {
    const { effectiveMetrics } = this.d;
    const measures = effectiveMetrics(snapshot.query);
    const projected = projectMetric(snapshot.result, metric);
    const wrap = document.createElement('div');
    wrap.className = 'analysis-card-table-wrap';
    const table = document.createElement('table');

    const thead = document.createElement('thead');
    const headRow = document.createElement('tr');
    const dimTitle =
      (snapshot.result.rowFields ?? [])
        .map((id) => snapshot.sourceFields?.find((f) => f.id === id)?.name ?? id)
        .join(' / ') || localize('ui.common.categories');
    const thDim = document.createElement('th');
    thDim.textContent = dimTitle;
    headRow.append(thDim);

    const hasColumns = Boolean(projected.columnField) || projected.columnKeys.length > 1;
    const colKeys = hasColumns ? projected.columnKeys.slice(0, 4) : [];
    const shownMeasures = !hasColumns && measures.length > 1 ? measures.slice(0, 4) : null;
    if (hasColumns) {
      for (const key of colKeys) {
        const th = document.createElement('th');
        th.className = 'analysis-number';
        th.textContent = key || localize('ui.common.empty');
        headRow.append(th);
      }
      const thTotal = document.createElement('th');
      thTotal.className = 'analysis-number';
      thTotal.textContent = localize('ui.common.total');
      headRow.append(thTotal);
    } else if (shownMeasures) {
      shownMeasures.forEach((m, idx) => {
        const th = document.createElement('th');
        th.className = 'analysis-number';
        th.textContent = metricDisplayName(m, idx, snapshot.sourceFields);
        headRow.append(th);
      });
    } else {
      const thTotal = document.createElement('th');
      thTotal.className = 'analysis-number';
      thTotal.textContent = metricDisplayName(measures[metric], metric, snapshot.sourceFields);
      headRow.append(thTotal);
    }
    thead.append(headRow);
    table.append(thead);

    const tbody = document.createElement('tbody');
    const sourceRows = snapshot.result.rows.slice(0, MAX_CARD_TABLE_ROWS);
    sourceRows.forEach((origRow, rIdx) => {
      const projRow = projected.rows[rIdx] ?? origRow;
      const tr = document.createElement('tr');
      if (projRow.isOther) tr.classList.add('is-other-row');
      else tr.style.cursor = 'pointer';
      const tdKey = document.createElement('td');
      tdKey.textContent = projRow.isOther
        ? projRow.otherCount
          ? localize('ui.pivotView.otherCategoryCount', { count: projRow.otherCount })
          : localize('ui.pivotView.otherCategory')
        : projRow.keys.join(' / ') || localize('ui.common.empty');
      tr.append(tdKey);

      if (hasColumns) {
        colKeys.forEach((colKey, j) => {
          const td = document.createElement('td');
          td.className = 'analysis-number';
          const cell = projRow.values[j];
          td.textContent = cell ? (formatAnalysisNumber(cell) || cell.display || '') : '';
          if (!projRow.isOther) {
            td.onclick = (e: MouseEvent): void => {
              e.stopPropagation();
              this.handleCardInteraction(report, snapshot, projRow.keys, colKey);
            };
          }
          tr.append(td);
        });
        const tdTotal = document.createElement('td');
        tdTotal.className = 'analysis-number';
        tdTotal.textContent = formatAnalysisNumber(projRow.total) || projRow.total.display || '';
        tr.append(tdTotal);
      } else if (shownMeasures) {
        shownMeasures.forEach((_, idx) => {
          const td = document.createElement('td');
          td.className = 'analysis-number';
          const cell = metricCell(snapshot.result, origRow, 0, idx, true);
          td.textContent = formatAnalysisNumber(cell) || cell.display || '';
          tr.append(td);
        });
      } else {
        const tdTotal = document.createElement('td');
        tdTotal.className = 'analysis-number';
        tdTotal.textContent = formatAnalysisNumber(projRow.total) || projRow.total.display || '';
        tr.append(tdTotal);
      }
      if (!projRow.isOther) {
        tr.onclick = (): void => this.handleCardInteraction(report, snapshot, projRow.keys, '');
      }
      tbody.append(tr);
    });
    table.append(tbody);

    const tfoot = document.createElement('tfoot');
    const footRow = document.createElement('tr');
    const tdFootLabel = document.createElement('td');
    tdFootLabel.textContent = localize('ui.common.total');
    tdFootLabel.style.fontWeight = '600';
    footRow.append(tdFootLabel);
    if (hasColumns) {
      colKeys.forEach((_, j) => {
        const td = document.createElement('td');
        td.className = 'analysis-number';
        td.style.fontWeight = '600';
        const cell = projected.totals[j];
        td.textContent = cell ? (formatAnalysisNumber(cell) || cell.display || '') : '';
        footRow.append(td);
      });
      const tdGrand = document.createElement('td');
      tdGrand.className = 'analysis-number';
      tdGrand.style.fontWeight = '600';
      tdGrand.textContent = formatAnalysisNumber(projected.grand) || projected.grand.display || '';
      footRow.append(tdGrand);
    } else if (shownMeasures) {
      shownMeasures.forEach((_, idx) => {
        const td = document.createElement('td');
        td.className = 'analysis-number';
        td.style.fontWeight = '600';
        const cell = metricCell(snapshot.result, null, 0, idx, true);
        td.textContent = formatAnalysisNumber(cell) || cell.display || '';
        footRow.append(td);
      });
    } else {
      const tdGrand = document.createElement('td');
      tdGrand.className = 'analysis-number';
      tdGrand.style.fontWeight = '600';
      tdGrand.textContent = formatAnalysisNumber(projected.grand) || projected.grand.display || '';
      footRow.append(tdGrand);
    }
    tfoot.append(footRow);
    table.append(tfoot);

    wrap.append(table);
    plot.replaceChildren(wrap);
  }

  renderDashboard(): void {
    const {
      root,
      state,
      post,
      toast,
      askText,
      refreshWorkspace,
      openReport,
      executeQuery,
      effectiveMetrics,
      openResultImage,
    } = this.d;
    if (!state.opened) return;
    this.syncBookScope();
    this.renderSlicers();
    this.renderLinkageBanner();

    const book = state.fingerprint;
    const pathBook = state.book;
    const opened = state.openSerial;
    const host = requireEl('analysisDashboardCards');
    this.releaseCards();
    revalidateChartExport();

    const reports = [...(state.workspace?.reports ?? [])].reverse();
    const savedOrder = state.workspace?.dashboardOrder ?? [];
    if (savedOrder.length) {
      reports.sort((a, b) => {
        const ai = savedOrder.indexOf(a.id);
        const bi = savedOrder.indexOf(b.id);
        return ai < 0 && bi < 0 ? 0 : ai < 0 ? 1 : bi < 0 ? -1 : ai - bi;
      });
    }

    // Render all report shells, but only query charts as they approach the
    // viewport. A large dashboard must not sequentially rescan 80 workbooks.
    if (!reports.length) {
      const el = document.createElement('div');
      el.className = 'analysis-empty';
      el.textContent = localize('ui.dashboard.thereNoReportsYetClick');
      host.append(el);
      return;
    }

    const visibility = new WeakMap<Element, (near: boolean) => void>();
    const contentScroll = root.querySelector('.analysis-main');
    let lazyObserver: IntersectionObserver | null = null;
    if (typeof IntersectionObserver !== 'undefined') {
      const observer = new IntersectionObserver(
        (entries) => {
          for (const entry of entries) {
            visibility.get(entry.target)?.(entry.isIntersecting);
          }
        },
        { root: contentScroll, rootMargin: '200px' },
      );
      lazyObserver = observer;
    }
    state.dashboardObserver = lazyObserver;

    if (state.tab !== 'dashboard') return;
    const cfg = this.readConfig();
    const modeLabels = chartModeLabels();

    for (const report of reports) {
      const widget = this.widgetConfigFor(cfg, report.id);
      let activeViewMode: DashboardCardViewMode = normalizeViewMode(widget.viewMode);
      let activeColSpan: 1 | 2 | 3 = normalizeColSpan(widget.colSpan);
      let activeChartType: string = widget.chartType || report.query.chart || 'bar';

      const card = document.createElement('div');
      card.className = 'analysis-dashboard-card';
      if (this.linkageFilter?.reportId === report.id) {
        card.classList.add('is-linkage-source');
      }
      card.dataset.reportId = report.id;
      card.dataset.colSpan = String(activeColSpan);
      card.draggable = true;
      card.title = localize('ui.dashboard.dragAdjustDashboardOrder');

      const head = document.createElement('div');
      head.className = 'analysis-dashboard-card-head';

      const h3 = document.createElement('h3');
      h3.innerHTML = `<span class="analysis-dashboard-grip" aria-hidden="true"><svg class="icon icon-small" aria-hidden="true" focusable="false"><use href="#i-grip"/></svg></span><span>${escapeHtml(report.name)}</span>`;

      const actions = document.createElement('div');
      actions.className = 'analysis-dashboard-actions';

      const viewSel = document.createElement('select');
      viewSel.dataset.cardView = '1';
      viewSel.setAttribute('aria-label', localize('ui.common.type'));
      viewSel.append(
        new Option(localize('ui.dashboard.cardModeChart'), 'chart', false, activeViewMode === 'chart'),
        new Option(localize('ui.dashboard.cardModeTable'), 'table', false, activeViewMode === 'table'),
        new Option(localize('ui.dashboard.cardModeKpi'), 'kpi', false, activeViewMode === 'kpi'),
      );

      const widthSel = document.createElement('select');
      widthSel.dataset.cardWidth = '1';
      widthSel.setAttribute('aria-label', localize('ui.dashboard.cardWidth2'));
      widthSel.append(
        new Option(localize('ui.dashboard.cardWidth1'), '1', false, activeColSpan === 1),
        new Option(localize('ui.dashboard.cardWidth2'), '2', false, activeColSpan === 2),
        new Option(localize('ui.dashboard.cardWidth3'), '3', false, activeColSpan === 3),
      );

      const chartSel = document.createElement('select');
      chartSel.dataset.cardChart = '1';
      chartSel.hidden = activeViewMode !== 'chart';
      chartSel.setAttribute('aria-label', localize('ui.dashboard.cardModeChart'));
      const resolvedInitChart = isChartMode(activeChartType) ? activeChartType : 'bar';
      for (const m of CHART_MODES) {
        chartSel.append(new Option(modeLabels.get(m) ?? m, m, false, m === resolvedInitChart));
      }

      const imageButton = document.createElement('button');
      imageButton.type = 'button';
      imageButton.dataset.reportImage = '1';
      imageButton.disabled = true;
      imageButton.title = localize('ui.dashboard.exportingLoadedChartsPreciseAttachments');
      imageButton.textContent = localize('ui.dashboard.images');

      const openButton = document.createElement('button');
      openButton.type = 'button';
      openButton.dataset.reportOpen = '1';
      openButton.textContent = localize('ui.dashboard.open');
      openButton.onclick = (): void => {
        void openReport(report);
      };

      const removeButton = document.createElement('button');
      removeButton.type = 'button';
      removeButton.className = 'analysis-dashboard-remove';
      removeButton.dataset.reportRemove = '1';
      removeButton.title = localize('ui.dashboard.deleteReport');
      removeButton.setAttribute('aria-label', localize('ui.dashboard.deleteReport98c7fb0'));
      removeButton.textContent = '×';
      removeButton.onclick = (): void => {
        void (async () => {
          const curBook = state.fingerprint;
          const curSerial = state.openSerial;
          const typed = await askText(
            localize('ui.dashboard.deleteAnalysisReport'),
            '',
            localize('ui.dashboard.enterConfirm', { name: report.name }),
          );
          if (typed !== report.name || curBook !== state.fingerprint || curSerial !== state.openSerial) {
            return;
          }
          try {
            await post('/api/analysis/delete', { kind: 'report', id: report.id });
            if (curBook !== state.fingerprint || curSerial !== state.openSerial) return;
            if (this.linkageFilter?.reportId === report.id) this.linkageFilter = null;
            await refreshWorkspace();
            toast(localize('ui.dashboard.reportDeleted'), 'success');
          } catch (e: unknown) {
            if (curBook === state.fingerprint && curSerial === state.openSerial) {
              toast(errorMessage(e), 'error');
            }
          }
        })();
      };

      actions.append(viewSel, widthSel, chartSel, imageButton, openButton, removeButton);
      head.append(h3, actions);

      const plot = document.createElement('div');
      plot.className = 'analysis-dashboard-plot';
      const info = document.createElement('span');
      info.className = 'analysis-card-loading';
      info.textContent = localize('ui.dashboard.loadWhenScrollingVisibleArea');
      plot.append(info);

      card.append(head, plot);
      host.append(card);

      card.addEventListener('dragstart', (event: DragEvent) => {
        if (
          event.target instanceof Element &&
          event.target.closest('button, select, input, table')
        ) {
          event.preventDefault();
          return;
        }
        event.dataTransfer?.setData('text/plain', report.id);
        if (event.dataTransfer) event.dataTransfer.effectAllowed = 'move';
        card.classList.add('is-dragging');
      });
      card.addEventListener('dragend', () => {
        host.querySelectorAll('.analysis-dashboard-card').forEach((c) => {
          c.classList.remove('is-dragging', 'is-drop-target');
        });
      });
      card.addEventListener('dragover', (event: DragEvent) => {
        event.preventDefault();
        card.classList.add('is-drop-target');
      });
      card.addEventListener('dragleave', () => card.classList.remove('is-drop-target'));
      card.addEventListener('drop', (event: DragEvent) => {
        event.preventDefault();
        card.classList.remove('is-drop-target');
        const draggedID = event.dataTransfer?.getData('text/plain') ?? '';
        const selected = draggedID
          ? host.querySelector<HTMLElement>(
              `.analysis-dashboard-card[data-report-id="${CSS.escape(draggedID)}"]`,
            )
          : null;
        if (!selected || selected === card) return;
        const bounds = card.getBoundingClientRect();
        host.insertBefore(
          selected,
          event.clientX < bounds.left + bounds.width / 2 ? card : card.nextSibling,
        );
        const ids = [...host.querySelectorAll<HTMLElement>('.analysis-dashboard-card')]
          .map((el) => el.dataset.reportId ?? '')
          .filter(Boolean);
        const curBook = state.fingerprint;
        const curSerial = state.openSerial;
        void post('/api/analysis/dashboard/order', { ids })
          .then(() => {
            if (curBook !== state.fingerprint || curSerial !== state.openSerial) return;
            if (state.workspace) state.workspace.dashboardOrder = ids;
            toast(localize('ui.dashboard.dashboardOrderSaved'), 'success');
          })
          .catch((e: unknown) => {
            if (curBook !== state.fingerprint || curSerial !== state.openSerial) return;
            toast(localize('ui.dashboard.sortingSavingFailed', { errorMessage: errorMessage(e) }), 'error');
            this.renderDashboard();
          });
      });

      let chartLoad = 0;
      let chartImageToken: DashboardChartToken | null = null;
      let activeSnapshot: AnalysisResultSnapshot | null = null;
      let cardAbort: AbortController | null = null;

      const isCardConnected = (): boolean => card.isConnected;
      const isDashboardTab = (): boolean => state.tab === 'dashboard';

      let near = !lazyObserver;
      const isNear = (): boolean => near;
      let loading = false;
      const abortCardLoad = (): void => {
        if (!cardAbort) return;
        const controller = cardAbort;
        cardAbort = null;
        this.cardAborts.delete(controller);
        controller.abort();
      };

      const renderLoadedBody = (): void => {
        const snap = activeSnapshot;
        if (!near || !snap || !isCardConnected() || !isDashboardTab()) return;
        const measures = effectiveMetrics(snap.query);
        const metric = Math.min(
          Math.max(0, measures.length - 1),
          Math.max(0, Number(snap.query.chartMetric) || 0),
        );
        chartSel.hidden = activeViewMode !== 'chart';

        if (activeViewMode === 'kpi') {
          for (const oldCanvas of plot.querySelectorAll('canvas')) {
            releaseCanvas(oldCanvas, { forgetSnapshot: true });
          }
          chartImageToken = null;
          imageButton.disabled = true;
          this.renderCardKpi(plot, report, snap, metric);
          revalidateChartExport();
          return;
        }
        if (activeViewMode === 'table') {
          for (const oldCanvas of plot.querySelectorAll('canvas')) {
            releaseCanvas(oldCanvas, { forgetSnapshot: true });
          }
          chartImageToken = null;
          imageButton.disabled = true;
          this.renderCardTable(plot, report, snap, metric);
          revalidateChartExport();
          return;
        }

        const canvas = plot.querySelector('canvas') ?? document.createElement('canvas');
        const tooltip = plot.querySelector<HTMLElement>('.analysis-chart-tooltip') ?? document.createElement('div');
        tooltip.className = 'analysis-chart-tooltip';
        tooltip.hidden = true;
        if (canvas.parentElement !== plot) plot.replaceChildren(canvas, tooltip);

        const mode: ChartMode = isChartMode(activeChartType) ? activeChartType : 'bar';
        const metricNames = measures.map((m, idx) => metricDisplayName(m, idx, snap.sourceFields));
        const chartPlot = projectChartResult(snap.result, mode, metric, metricNames);
        const latestWidget = this.widgetConfigFor(this.readConfig(), report.id);
        const renderOptions: ChartRenderOptions = {
          ...(latestWidget.showLabels ? { showLabels: true } : {}),
          ...(latestWidget.referenceLine ? { referenceLine: latestWidget.referenceLine } : {}),
          ...(this.linkageFilter?.reportId === report.id
            ? { highlightKey: this.linkageFilter.value }
            : {}),
        };
        const token: DashboardChartToken = { snapshot: snap, mode, metric };
        drawChart(
          canvas,
          chartPlot,
          mode,
          (keys, col) => this.handleCardInteraction(report, snap, keys, col),
          renderOptions,
        );
        chartImageToken = token;
        revalidateChartExport();
        const current = (): boolean =>
          state.opened &&
          isDashboardTab() &&
          isCardConnected() &&
          book === state.fingerprint &&
          pathBook === state.book &&
          opened === state.openSerial &&
          chartImageToken === token;
        imageButton.disabled = false;
        imageButton.onclick = (): void => {
          if (current()) {
            openResultImage(snap, canvas, chartPlot, mode, metric, report.name, current, { metricNames });
          }
        };
      };

      viewSel.addEventListener('change', () => {
        activeViewMode = normalizeViewMode(viewSel.value);
        chartSel.hidden = activeViewMode !== 'chart';
        this.updateWidgetConfig(report.id, { viewMode: activeViewMode });
        if (activeSnapshot) renderLoadedBody();
      });

      widthSel.addEventListener('change', () => {
        activeColSpan = normalizeColSpan(Number(widthSel.value));
        card.dataset.colSpan = String(activeColSpan);
        this.updateWidgetConfig(report.id, { colSpan: activeColSpan });
        if (activeViewMode === 'chart' && typeof requestAnimationFrame === 'function') {
          requestAnimationFrame(() => resizeCharts());
        }
      });

      chartSel.addEventListener('change', () => {
        if (!isChartMode(chartSel.value)) return;
        activeChartType = chartSel.value;
        this.updateWidgetConfig(report.id, { chartType: activeChartType });
        if (activeSnapshot && activeViewMode === 'chart') renderLoadedBody();
      });

      const loadCard = async (): Promise<void> => {
        if (!isCardConnected() || !isDashboardTab() || !near) {
          loading = false;
          return;
        }
        const load = ++chartLoad;
        abortCardLoad();
        const controller = new AbortController();
        cardAbort = controller;
        this.cardAborts.add(controller);
        const viewQuery = this.buildCardQuery(report);
        chartImageToken = null;
        imageButton.disabled = true;
        revalidateChartExport();
        info.classList.remove('analysis-card-error');
        info.textContent = localize('ui.dashboard.calculating');
        try {
          let snapshot = state.reportCache.get(book, viewQuery);
          if (!snapshot) {
            const fetched = await executeQuery(viewQuery, { signal: controller.signal });
            if (controller.signal.aborted || !fetched.current() || !isCardConnected()) return;
            snapshot = state.reportCache.set(book, viewQuery, fetched);
          }
          if (
            !controller.signal.aborted &&
            isNear() &&
            isCardConnected() &&
            isDashboardTab() &&
            book === state.fingerprint &&
            pathBook === state.book &&
            opened === state.openSerial &&
            load === chartLoad
          ) {
            activeSnapshot = snapshot;
            this.renderedCards.set(report.id, {
              card,
              plot,
              renderBody: renderLoadedBody,
            });
            info.remove();
            renderLoadedBody();
          }
        } catch (e: unknown) {
          if (
            !controller.signal.aborted &&
            !isAbortError(e) &&
            isNear() &&
            isCardConnected() &&
            load === chartLoad
          ) {
            info.textContent = localize('ui.dashboard.unableUpdate', { errorMessage: errorMessage(e) });
            info.classList.add('analysis-card-error');
          }
        } finally {
          if (cardAbort === controller) {
            cardAbort = null;
          }
          this.cardAborts.delete(controller);
          if (load === chartLoad) {
            loading = false;
          }
        }
      };

      const ensureLoaded = (): void => {
        if (!near || !isCardConnected() || !isDashboardTab()) return;
        if (activeSnapshot) {
          renderLoadedBody();
        } else if (!loading) {
          loading = true;
          void loadCard();
        }
      };

      const teardownCard = (): void => {
        ++chartLoad;
        abortCardLoad();
        loading = false;
        this.renderedCards.delete(report.id);
        this.visibleCards.delete(report.id);
        activeSnapshot = null;
        info.classList.remove('analysis-card-error');
        info.textContent = localize('ui.dashboard.loadWhenScrollingVisibleArea');
        for (const canvas of plot.querySelectorAll('canvas')) {
          releaseCanvas(canvas, { forgetSnapshot: true });
        }
        plot.replaceChildren(info);
        imageButton.onclick = null;
        chartImageToken = null;
        imageButton.disabled = true;
        revalidateChartExport();
      };

      visibility.set(card, (visible) => {
        if (near === visible) return;
        near = visible;
        if (!near) {
          teardownCard();
        } else {
          this.visibleCards.set(report.id, ensureLoaded);
          ensureLoaded();
        }
      });
      if (lazyObserver) {
        lazyObserver.observe(card);
      } else {
        this.visibleCards.set(report.id, ensureLoaded);
        ensureLoaded();
      }
    }
  }

  findMatch(hints: readonly string[], exclude: readonly string[] = []): DashboardFieldChoice | null {
    const all = this.d.allFields().filter((f) => !exclude.includes(f.id));
    for (const hint of hints) {
      const lower = hint.toLocaleLowerCase();
      const match = all.find((f) => f.name.toLocaleLowerCase().includes(lower));
      if (match) return match;
    }
    return null;
  }

  renderTemplates(): void {
    const { state, templates } = this.d;
    const categories = ['all', ...new Set(templates.map((t) => t.category))];
    const cats = requireEl('analysisTemplateCategories');
    cats.replaceChildren();
    for (const name of categories) {
      const btn = document.createElement('button');
      btn.type = 'button';
      btn.textContent = name === 'all' ? localize('ui.common.all') : templateCategoryLabel(name);
      btn.className = name === state.templateCategory ? 'is-active' : '';
      btn.onclick = (): void => {
        state.templateCategory = name;
        this.renderTemplates();
      };
      cats.append(btn);
    }

    const container = requireEl('analysisTemplateGrid');
    container.replaceChildren();
    const search = state.templateText.toLocaleLowerCase();
    for (const t of templates) {
      if (
        (state.templateCategory !== 'all' && t.category !== state.templateCategory) ||
        (search && !`${t.title} ${t.description}`.toLocaleLowerCase().includes(search))
      ) {
        continue;
      }
      const card = document.createElement('button');
      card.type = 'button';
      card.className = 'analysis-template-card';
      const ico = ICON_ID_PATTERN.test(t.icon) ? icon(t.icon, 'icon') : escapeHtml(t.icon);
      card.innerHTML = `<span class="analysis-template-ico">${ico}</span><strong>${escapeHtml(t.title)}</strong><small>${escapeHtml(t.description)}</small>`;
      card.onclick = (): void => this.applyTemplate(t);
      container.append(card);
    }
  }

  applyTemplate(template: AnalysisTemplate): void {
    const { state, toast, setTab, queryBase, renderFields, renderBuilder, run } = this.d;
    if (!state.fields.length) {
      toast(localize('ui.dashboard.selectWorksheetContainingDataFirst'), 'warning');
      void setTab('pivot');
      return;
    }
    state.activeReportID = '';
    const q = queryBase(state.source);
    q.layout = state.query?.layout || '';
    if (state.query?.sourceScope) {
      q.sourceScope = cloneJson<SourceScope>(state.query.sourceScope);
    }
    const main = this.findMatch(template.row);
    // No silent substitution of an unrelated numerical column. Audit and
    // financial templates must never produce a plausible but wrong report.
    const metric = this.findMatch(template.value, main ? [main.id] : []);
    if (main) q.rows = [main.id];
    const column = this.findMatch(template.col, q.rows);
    if (column) q.columns = [column.id];
    const aggregate: AnalysisAggregateKind = template.aggregate;
    q.value = aggregate === 'count' ? '' : (metric?.id ?? '');
    q.aggregate = aggregate;
    const ready = Boolean(main) && (q.aggregate === 'count' || Boolean(metric));
    q.chart = template.chart;
    q.top = template.top || 30;
    q.title = template.title;
    if (
      main &&
      template.dateGrouping &&
      /日期|时间|日|月|年/.test(main.name)
    ) {
      const fieldID = 'D_template_date';
      const op: AnalysisTransformOp = template.dateGrouping;
      q.transforms = [
        {
          id: fieldID,
          name: op === 'year' ? localize('ui.dashboard.years') : localize('ui.dashboard.monthYear'),
          source: main.id,
          op,
          arg: '',
        },
      ];
      q.rows = [fieldID];
    }
    state.query = q;
    void setTab('pivot');
    renderFields();
    renderBuilder();
    if (ready) {
      void run();
    } else {
      toast(
        localize('ui.dashboard.templateLoadedNoMatchFound', {
          detail: !main
            ? localize('ui.dashboard.categoryField')
            : !metric
              ? localize('ui.dashboard.valueMetrics')
              : localize('ui.dashboard.requiredFields'),
        }),
        'warning',
      );
    }
  }
}
