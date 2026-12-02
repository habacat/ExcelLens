/**
 * Focused Pivot / Metrics / Chart / Tree / Drill-down rendering view and
 * shared query/metric formatting helpers for the Analysis workspace.
 */
import { joinClauses, t as localize } from '../core/i18n.ts';
import type {
  AnalysisAggregateKind,
  AnalysisCell,
  AnalysisField,
  AnalysisFilter,
  AnalysisMetric,
  AnalysisQuery,
  AnalysisResult,
  AnalysisSortOrder,
  AnalysisTransform,
  AnalysisWorkspaceResponse,
  DrillRow,
} from '../contracts/analysis.ts';
import type { ApiClient, ToastFn } from '../contracts/common.ts';
import { errorMessage, escapeHtml, icon } from '../core/display-format.ts';
import {
  browserClipboard,
  byId,
  queryButton,
  requireButton,
  requireEl,
  requireSelect,
} from '../core/dom.ts';
import { openChartExport, revalidateChartExport } from './chart-export.ts';
import type { ChartViewSettings } from './chart-export-model.ts';
import { recommendCharts } from './chart-recommend.ts';
import {
  resizeCharts,
  chartNumber,
  drawChart,
  isChartMode,
  type ChartMode,
  type ChartReferenceLine,
  type ChartRenderOptions,
  type ChartResultLike,
} from './charts.ts';
import { comparisonLabel, comparisonScope, comparisonTitle } from './comparisons.ts';
import type { AnalysisIssues } from './issues.ts';
import { formatAnalysisNumber } from './numbers.ts';
import {
  metricCell,
  projectChartResult,
  type AnalysisResultSnapshot,
  type WorkspaceAnalysisQuery,
} from './results.ts';
import type { SnapshotsController } from './snapshots.ts';
import { sourceScopeCaption } from './sources.ts';
import type { AnalysisTree, AnalysisTreeRenderer } from './tree.ts';
import { decodeDrillResult } from '../core/http-decoders.generated.ts';

export const AGGREGATIONS: readonly (readonly [AnalysisAggregateKind, string])[] = Object.freeze([
  ['sum', localize('ui.common.sum')] as const,
  ['count', localize('ui.common.count')] as const,
  ['average', localize('ui.common.average')] as const,
  ['min', localize('ui.common.minimum')] as const,
  ['max', localize('ui.common.maximum')] as const,
  ['distinct', localize('ui.pivotView.deductionDuplicateCounts')] as const,
  ['median', localize('ui.queryEditor.aggMedian')] as const,
  ['p25', localize('ui.queryEditor.aggP25')] as const,
  ['p75', localize('ui.queryEditor.aggP75')] as const,
  ['p90', localize('ui.queryEditor.aggP90')] as const,
  ['p95', localize('ui.queryEditor.aggP95')] as const,
  ['stddev', localize('ui.queryEditor.aggStddev')] as const,
  ['formula', localize('ui.queryEditor.aggFormula')] as const,
]);

export type PivotConditionalStyle = 'none' | 'bars' | 'heat' | 'sign';

export interface EditableAnalysisQuery extends WorkspaceAnalysisQuery {
  source: string;
  headerRow: number;
  rows: string[];
  columns: string[];
  value: string;
  aggregate: AnalysisAggregateKind;
  metrics: AnalysisMetric[];
  filters: AnalysisFilter[];
  filterLogic?: '' | 'and' | 'or';
  having?: AnalysisFilter[];
  transforms: AnalysisTransform[];
  sort: AnalysisSortOrder;
  sortMetric?: number;
  columnSort?: AnalysisSortOrder;
  top: number;
  precision: number;
  chart: string;
  chartMetric: number;
  layout: '' | 'tree';
}

export type RestorableAnalysisQuery = Partial<Omit<WorkspaceAnalysisQuery, 'rows'>> & {
  readonly rows?: readonly string[] | null;
  readonly source: string;
};

export interface ChartCaptureState {
  readonly current: () => boolean;
  readonly snapshot: AnalysisResultSnapshot;
  readonly canvas: HTMLCanvasElement;
  readonly projected: ChartResultLike;
  readonly view?: ChartViewSettings;
  readonly mode: ChartMode;
  readonly metric: number;
}

export interface AnalysisPivotViewState {
  opened: boolean;
  tab: string;
  fingerprint: string;
  book: string;
  openSerial: number;
  reportOpenSerial: number;
  reportPending: number;
  jobID: string;
  activeReportID: string;
  chartBusy: boolean;
  pivotLimit: number;
  workspace: Pick<AnalysisWorkspaceResponse, 'workbook' | 'sheets'> | null;
  query: EditableAnalysisQuery | null;
  activeResult: AnalysisResult | null;
  activeResultQuery: EditableAnalysisQuery | null;
  activeResultFields: AnalysisField[];
  chartCapture: ChartCaptureState | null;
  drillQuery: EditableAnalysisQuery | null;
  drillJob: string;
  drillKeys: string[];
  drillColumn: string;
  drillColumnSelected: boolean | undefined;
  drillOffset: number;
  drillAbort: AbortController | null;
}

export interface AnalysisPivotViewDeps {
  readonly state: AnalysisPivotViewState;
  readonly api: ApiClient;
  readonly toast: ToastFn;
  readonly setText: (id: string, text: string) => void;
  readonly tree: AnalysisTree;
  readonly treeRenderer: AnalysisTreeRenderer;
  readonly issuePanel: AnalysisIssues | null;
  readonly snapshots: SnapshotsController | null;
  readonly navigateComposition: (
    record: DrillRow,
    column: number | undefined,
    job?: string,
  ) => Promise<void>;
  readonly navigateSheet: (id: string, row: number, column: number) => Promise<void>;
  readonly navigateWorkbook: (sheet: string, ref: string) => void;
  readonly close: () => void;
  readonly drawChart?: typeof drawChart;
  readonly openChartExport?: typeof openChartExport;
  readonly revalidateChartExport?: typeof revalidateChartExport;
  readonly onSortChange?: (sort: AnalysisSortOrder, sortMetric?: number) => void;
}

const VALID_AGGREGATES = new Set<string>([
  'sum',
  'count',
  'average',
  'min',
  'max',
  'distinct',
  'median',
  'p25',
  'p75',
  'p90',
  'p95',
  'stddev',
  'formula',
]);
const VALID_SORTS = new Set<string>(['', 'value_desc', 'value_asc', 'label_asc', 'label_desc']);

function parseAggregateOrDefault(value: string | undefined): AnalysisAggregateKind {
  if (value && VALID_AGGREGATES.has(value)) return value as AnalysisAggregateKind;
  return 'count';
}

function parseSortOrDefault(value: string | undefined): AnalysisSortOrder {
  if (value && VALID_SORTS.has(value)) return value as AnalysisSortOrder;
  return 'value_desc';
}

function requireCanvas(id: string): HTMLCanvasElement {
  const node = requireEl(id);
  if (!(node instanceof HTMLCanvasElement)) {
    throw new Error(`Expected HTMLCanvasElement for #${id}`);
  }
  return node;
}

function isAbortError(error: unknown): boolean {
  return error instanceof Error && error.name === 'AbortError';
}

export function formatCountNumber(n: unknown): string {
  const num = Number(n);
  if (!Number.isFinite(num)) {
    if (n === null || n === undefined) return '—';
    return typeof n === 'string' || typeof n === 'number' || typeof n === 'boolean'
      ? String(n)
      : '—';
  }
  const text = String(num);
  return formatAnalysisNumber({ exact: text, display: text });
}

export function effectiveMetrics(
  q: Pick<AnalysisQuery, 'metrics' | 'value' | 'aggregate'> | null | undefined,
): [AnalysisMetric, ...AnalysisMetric[]] {
  const metrics = q?.metrics;
  if (metrics?.length) {
    const [first, ...rest] = metrics;
    if (first) return [first, ...rest];
  }
  return [{ field: q?.value || '', aggregate: q?.aggregate ?? 'count', name: '' }];
}

export function metricLabel(m: AnalysisMetric, lookup: (id: string) => string): string {
  const aggLabel = AGGREGATIONS.find((a) => a[0] === m.aggregate)?.[1] ?? m.aggregate;
  const base =
    m.name ||
    (m.aggregate === 'formula'
      ? m.formula?.trim() || aggLabel
      : `${m.field ? lookup(m.field) : localize('ui.common.numberRecords')} · ${aggLabel}`);
  return m.comparison ? `${base} · ${comparisonLabel(m)}` : base;
}

export function queryScopeCaption(q: Pick<AnalysisQuery, 'composition' | 'sourceScope'>): string {
  return q.composition
    ? localize('ui.common.sourceCount', { count: q.composition.inputs.length })
    : sourceScopeCaption(q.sourceScope);
}

export function restoreReportQuery(query: RestorableAnalysisQuery): EditableAnalysisQuery {
  const raw = structuredClone(query);
  const rows = [...(raw.rows ?? [])];
  const columns = Array.isArray(raw.columns) ? [...raw.columns] : [];
  const metrics = Array.isArray(raw.metrics) ? raw.metrics.map((m) => ({ ...m })) : [];
  const filters = Array.isArray(raw.filters) ? raw.filters.map((f) => ({ ...f })) : [];
  const having = Array.isArray(raw.having) ? raw.having.map((f) => ({ ...f })) : [];
  const transforms = Array.isArray(raw.transforms) ? raw.transforms.map((t) => ({ ...t })) : [];
  // Go omits zero-valued scalar settings. A saved precision/top of zero
  // must survive restoration instead of adopting new-query defaults.
  return {
    ...raw,
    source: raw.source,
    rows,
    columns,
    metrics,
    filters,
    filterLogic: raw.filterLogic === 'or' ? 'or' : raw.filterLogic === 'and' ? 'and' : '',
    having,
    transforms,
    value: raw.value ?? '',
    aggregate: parseAggregateOrDefault(raw.aggregate),
    top: raw.top ?? 0,
    precision: raw.precision ?? 0,
    headerRow: raw.composition ? 0 : raw.headerRow || 1,
    chart: raw.chart || 'bar',
    chartMetric: raw.chartMetric ?? 0,
    sort: parseSortOrDefault(raw.sort),
    sortMetric: raw.sortMetric ?? 0,
    columnSort: raw.columnSort && VALID_SORTS.has(raw.columnSort) ? raw.columnSort : '',
    layout: raw.layout === 'tree' ? 'tree' : '',
  };
}

export class AnalysisPivotView {
  private readonly d: AnalysisPivotViewDeps;
  public pivotStyle: PivotConditionalStyle = 'none';
  public pivotSearch = '';
  public chartDrillPath: string[] = [];

  constructor(deps: AnalysisPivotViewDeps) {
    this.d = deps;
  }

  bindViewControls(root: HTMLElement): void {
    // Studio UI chrome controls
    const wsMenu = byId('analysisWorkspaceMenu');
    if (wsMenu instanceof HTMLDetailsElement) {
      wsMenu.querySelectorAll('button').forEach((btn) => {
        btn.addEventListener('click', () => {
          wsMenu.open = false;
        });
      });
    }
    queryButton('analysisToggleSidebar')?.addEventListener('click', () => {
      root.querySelector('.analysis-layout')?.classList.toggle('is-sidebar-collapsed');
      resizeCharts();
    });
    const viewModeGroup = byId('analysisViewMode');
    viewModeGroup?.addEventListener('click', (e: MouseEvent) => {
      const btn =
        e.target instanceof Element
          ? e.target.closest<HTMLButtonElement>('button[data-view-mode]')
          : null;
      const mode = btn?.dataset.viewMode;
      if (mode !== 'split' && mode !== 'chart' && mode !== 'table') return;
      viewModeGroup.querySelectorAll<HTMLButtonElement>('button[data-view-mode]').forEach((b) => {
        b.classList.toggle('is-active', b.dataset.viewMode === mode);
      });
      const chartCard = byId('analysisChartCard');
      const tableCard = byId('analysisTableCard');
      if (chartCard) chartCard.hidden = mode === 'table';
      if (tableCard) tableCard.hidden = mode === 'chart';
      const panel = root.querySelector<HTMLElement>('[data-analysis-panel="pivot"]');
      if (panel) panel.dataset.viewMode = mode;
      if (mode !== 'table') resizeCharts();
    });
    const chartLabelsToggle = byId('analysisChartLabelsToggle');
    if (chartLabelsToggle instanceof HTMLInputElement) {
      chartLabelsToggle.addEventListener('change', () => this.renderChart());
    }
    const refModeSel = byId('analysisChartRefMode');
    const refValInput = byId('analysisChartRefValue');
    if (refModeSel instanceof HTMLSelectElement) {
      refModeSel.addEventListener('change', () => {
        if (refValInput instanceof HTMLInputElement) {
          refValInput.hidden = refModeSel.value !== 'fixed';
        }
        this.renderChart();
      });
    }
    if (refValInput instanceof HTMLInputElement) {
      refValInput.addEventListener('change', () => this.renderChart());
    }
    const pivotSearch = byId('analysisPivotSearch');
    if (pivotSearch instanceof HTMLInputElement) {
      pivotSearch.addEventListener('input', () => {
        this.pivotSearch = pivotSearch.value;
        this.renderPivot();
      });
    }
    const pivotStyleGroup = byId('analysisPivotStyle');
    pivotStyleGroup?.addEventListener('click', (e: MouseEvent) => {
      const btn =
        e.target instanceof Element
          ? e.target.closest<HTMLButtonElement>('button[data-pivot-style]')
          : null;
      const st = btn?.dataset.pivotStyle;
      if (st !== 'none' && st !== 'bars' && st !== 'heat' && st !== 'sign') return;
      this.pivotStyle = st;
      pivotStyleGroup
        .querySelectorAll<HTMLButtonElement>('button[data-pivot-style]')
        .forEach((b) => b.classList.toggle('is-active', b.dataset.pivotStyle === st));
      this.renderPivot();
    });
    queryButton('analysisPivotCopy')?.addEventListener('click', () => {
      void this.copyPivotTable();
    });

    requireButton('analysisChartImage').addEventListener('click', () =>
      this.exportChartImage(),
    );
    requireSelect('analysisChartSelect').addEventListener('change', () =>
      this.setChartMode(),
    );
    requireSelect('analysisChartMetric').addEventListener('change', () => {
      const idx = Number(requireSelect('analysisChartMetric').value) || 0;
      if (this.d.state.query) this.d.state.query.chartMetric = idx;
      if (this.d.state.activeResultQuery) this.d.state.activeResultQuery.chartMetric = idx;
      this.renderChart();
    });
  }

  resultFieldName(id: string | undefined): string {
    if (!id) return localize('ui.common.numberRecords');
    const { state } = this.d;
    return (
      state.activeResultQuery?.transforms.find((field) => field.id === id)?.name ||
      state.activeResultFields.find((field) => field.id === id)?.name ||
      id
    );
  }

  resultMetricCaption(m: AnalysisMetric): string {
    return metricLabel(m, (id) => this.resultFieldName(id));
  }

  bindTreeResult(): void {
    const { state, tree } = this.d;
    if (!state.activeResult || !state.activeResultQuery) {
      tree.setRoot(null);
      return;
    }
    tree.setRoot({
      bookKey: state.fingerprint,
      book: state.book,
      job: state.jobID,
      query: state.activeResultQuery,
      result: state.activeResult,
    });
  }

  clearResultDisplay(): void {
    const { state, setText, tree, snapshots } = this.d;
    snapshots?.changed();
    this.chartDrillPath = [];
    const drillBar = byId('analysisChartDrillBar');
    if (drillBar) drillBar.hidden = true;
    const copyBtn = queryButton('analysisPivotCopy');
    if (copyBtn) copyBtn.disabled = true;
    const snapshotSave = queryButton('analysisSnapshotSave');
    if (snapshotSave) snapshotSave.disabled = true;
    state.chartCapture = null;
    revalidateChartExport();
    requireButton('analysisChartImage').disabled = true;
    tree.reset();
    requireEl('analysisTreeTools').hidden = true;
    requireEl('analysisMetrics').hidden = true;
    requireEl('analysisPivotTable').replaceChildren();
    drawChart(requireCanvas('analysisChart'), null);
    requireEl('analysisChartHint').hidden = false;
    setText('analysisReportTitle', localize('ui.common.p'));
    setText('analysisReportSubtitle', localize('ui.pivotView.dragFieldsFromLeftOr'));
    setText('analysisChartSummary', '');
    setText('analysisTableSummary', localize('ui.pivotView.noAnalysisRunYet'));
    for (const id of [
      'analysisSaveReport',
      'analysisMaterialize',
      'analysisMaterializeDetails',
      'analysisExport',
    ] as const) {
      requireButton(id).disabled = true;
    }
  }

  openResultImage(
    snapshot: AnalysisResultSnapshot,
    canvas: HTMLCanvasElement,
    expectedResult: ChartResultLike,
    mode: ChartMode,
    index: number,
    title: string,
    current: () => boolean,
    view?: ChartViewSettings,
  ): void {
    const { state, toast } = this.d;
    const q = snapshot.query;
    const fields = snapshot.sourceFields ?? [];
    const lookup = (id: string): string =>
      q.transforms?.find((f) => f.id === id)?.name ||
      fields.find((f) => f.id === id)?.name ||
      id ||
      localize('ui.common.numberRecords');
    const measures = effectiveMetrics(q);
    const metric = measures[index] ?? measures[0];
    const percent = expectedResult.rows.some((row) =>
      row.values.some((cell) => cell.comparison?.percent === true),
    );
    const sourceName =
      q.composition?.name ||
      (q.source.startsWith('wb:')
        ? q.source.slice(3)
        : (state.workspace?.sheets.find((sheet) => `scratch:${sheet.id}` === q.source)?.name ??
          localize('ui.pivotView.analyzeWorksheet')));
    const caption = byId('analysisSourceCaption')?.textContent ?? '';
    (this.d.openChartExport ?? openChartExport)({
      kind: 'analysis',
      ...view,
      canvas,
      expectedResult,
      mode,
      metricIndex: index,
      result: snapshot.result,
      query: q,
      fields,
      origin: {
        workbookKey: state.fingerprint,
        book: state.book,
        job: snapshot.job,
        source: q.source,
      },
      title,
      source: `${state.workspace?.workbook || caption || localize('ui.common.currentWorkbook')} / ${sourceName}`,
      scope: `${queryScopeCaption(q)}${q.filters?.length || q.dashboardFilters?.length ? ` ${localize('ui.pivotView.filtered')}` : ''}`,
      metric: metricLabel(metric, lookup),
      unit: percent
        ? localize('ui.pivotView.percentage')
        : metric.aggregate === 'count' || metric.aggregate === 'distinct'
          ? localize('ui.pivotView.individual')
          : localize('ui.pivotView.originalUnits'),
      current,
      notify: toast,
    });
  }

  renderMetrics(result: AnalysisResult, q: WorkspaceAnalysisQuery): void {
    const stats: (readonly [string, string, string, string])[] = effectiveMetrics(q)
      .slice(0, 6)
      .map((m, i) => {
        const cell = metricCell(result, null, 0, i, true);
        return [
          this.resultMetricCaption(m),
          formatAnalysisNumber(cell),
          `${result.tree ? localize('ui.pivotView.summaryThisLayer') : localize('ui.pivotView.fullSummary')} · ${i + 1}`,
          comparisonTitle(cell),
        ] as const;
      });
    stats.push(
      [localize('ui.pivotView.participatingRecords'), formatCountNumber(result.included), localize('ui.pivotView.actualInclusionStatistics'), String(result.included)],
      [
        result.tree ? localize('ui.pivotView.firstLevelClassification') : localize('ui.pivotView.numberCategories'),
        formatCountNumber(result.rows.length),
        localize('ui.pivotView.perspectiveResultRow'),
        String(result.rows.length),
      ],
    );
    const el = requireEl('analysisMetrics');
    el.replaceChildren();
    for (const [name, value, note, exact] of stats) {
      const box = document.createElement('div');
      box.className = 'analysis-metric';
      box.innerHTML = `<div class="analysis-metric-label">${escapeHtml(name)}</div><div class="analysis-metric-value" title="${escapeHtml(exact)}">${escapeHtml(value)}</div><div class="analysis-metric-note">${escapeHtml(note)}</div>`;
      el.append(box);
    }
    el.hidden = false;
  }

  renderResult(result: AnalysisResult, q: WorkspaceAnalysisQuery): void {
    const { state, setText, toast, issuePanel } = this.d;
    issuePanel?.setSnapshot({ book: state.fingerprint, job: state.jobID, query: q, result });
    const measures = effectiveMetrics(q);
    setText('analysisReportTitle', q.title || localize('ui.common.p'));
    setText(
      'analysisReportSubtitle',
      `${queryScopeCaption(q)} · ${result.tree ? `${localize('ui.pivotView.expandLevels')} ` : ''}${q.rows.map((id) => this.resultFieldName(id)).join(' / ') || localize('ui.pivotView.allRecordsRecorded')} · ${measures.map((m) => this.resultMetricCaption(m)).join(' / ')}`,
    );
    this.renderMetrics(result, q);
    const alerts: string[] = [];
    if (result.invalidNumbers) {
      alerts.push(localize('ui.pivotView.nonNumericFieldsWereNot', { formatCountNumber: formatCountNumber(result.invalidNumbers) }));
    }
    if (result.invalidConversions) {
      alerts.push(
        localize('ui.pivotView.duringScanningValuesFailedBe', { formatCountNumber: formatCountNumber(result.invalidConversions) }),
      );
    }
    if (result.missingFormulaCaches) {
      alerts.push(localize('ui.pivotView.formulaLacksCachedValuesRuled', { formatCountNumber: formatCountNumber(result.missingFormulaCaches) }));
    }
    if (result.truncated) alerts.push(localize('ui.pivotView.onlyTopNItemsDisplayed'));
    const cmpScope = comparisonScope(q);
    if (cmpScope) alerts.push(cmpScope);
    setText('analysisChartSummary', joinClauses(alerts) || localize('ui.pivotView.clickOnChartsOrPivot'));
    setText(
      'analysisTableSummary',
      localize('ui.pivotView.categoriesRecords', { count: formatCountNumber(result.rows.length), formatCountNumber: formatCountNumber(result.included) }),
    );
    const saveBtn = requireButton('analysisSaveReport');
    const matBtn = requireButton('analysisMaterialize');
    const matDetailBtn = requireButton('analysisMaterializeDetails');
    const expBtn = requireButton('analysisExport');
    saveBtn.disabled = false;
    matBtn.disabled = false;
    matDetailBtn.disabled = false;
    expBtn.disabled = false;
    saveBtn.textContent = state.activeReportID ? localize('ui.pivotView.updateReports') : localize('ui.pivotView.saveReport');
    matBtn.textContent = result.tree ? localize('ui.pivotView.firstLevelEditingTable') : localize('ui.pivotView.generatingEditedTable');
    expBtn.textContent = result.tree ? localize('ui.pivotView.firstLayerExport') : localize('ui.pivotView.exportResults');
    setText(
      'analysisTableHint',
      result.tree ? localize('ui.pivotView.arrowsExpandGroupingAllowingView') : localize('ui.pivotView.clickOnValueViewCorresponding'),
    );

    const chartMetric = requireSelect('analysisChartMetric');
    const chartLabel = requireEl('analysisChartMetricLabel');
    chartMetric.replaceChildren();
    measures.forEach((m, i) => {
      chartMetric.append(new Option(this.resultMetricCaption(m), String(i)));
    });
    chartMetric.value = String(Math.min(measures.length - 1, Math.max(0, Number(q.chartMetric) || 0)));
    chartMetric.hidden = chartLabel.hidden = measures.length <= 1;
    const copyBtn = queryButton('analysisPivotCopy');
    if (copyBtn) copyBtn.disabled = false;
    this.chartDrillPath = [];
    requireEl('analysisChartHint').hidden = Boolean(result.rows.length);
    this.renderPivot();
    this.renderChart();
    if (result.invalidNumbers || result.missingFormulaCaches || result.invalidConversions) {
      toast(localize('ui.pivotView.thereItemsThatNeedVerification'), 'warning');
    }
  }

  renderPivot(rowLimit = 150): void {
    const { state, setText, tree, treeRenderer } = this.d;
    const result = state.activeResult;
    const q = state.activeResultQuery;
    const table = requireEl('analysisPivotTable');
    if (!result || !q) {
      table.replaceChildren();
      return;
    }
    state.pivotLimit = rowLimit;
    requireEl('analysisTreeTools').hidden = !result.tree;
    if (result.tree) {
      this.bindTreeResult();
      const page = treeRenderer.render(table, tree, {
        fieldName: (id) => this.resultFieldName(id),
        metricName: (m) => this.resultMetricCaption(m),
        metricCell,
        drill: (keys, colKey, offset, columnSelected) => {
          void this.drill(keys, colKey, offset, columnSelected);
        },
        formatNumber: formatAnalysisNumber,
      });
      requireButton('analysisTreePrevious').disabled = tree.page === 0;
      requireButton('analysisTreeNext').disabled = !page.more;
      setText(
        'analysisTreePage',
        page.last ? localize('ui.pivotView.row', { formatCountNumber: formatCountNumber(page.first), formatCountNumber2: formatCountNumber(page.last) }) : localize('ui.pivotView.noGroupingAvailable'),
      );
      setText(
        'analysisTableSummary',
        localize('ui.pivotView.groupsRecords', { count: formatCountNumber(result.rows.length), formatCountNumber: formatCountNumber(result.included) }),
      );
      return;
    }

    table.replaceChildren();
    table.removeAttribute('role');
    table.removeAttribute('aria-label');
    const measures = effectiveMetrics(q);
    const withColumns = Boolean(q.columns.length);
    const dimCount = Math.max(1, q.rows.length);
    const dimHeaders: string[] = q.rows.length
      ? q.rows.map((id) => this.resultFieldName(id))
      : [localize('ui.common.classification')];
    const totalCols =
      dimCount + (withColumns ? (result.columnKeys.length + 1) * measures.length : measures.length);

    const head = document.createElement('thead');
    const makeSortBtn = (
      text: string,
      active: boolean,
      dir: 'asc' | 'desc' | '',
      onClick: () => void,
    ): HTMLButtonElement => {
      const b = document.createElement('button');
      b.type = 'button';
      b.className = `analysis-th-sort${active ? ' is-active' : ''}`;
      b.textContent = dir === 'asc' ? `${text} ↑` : dir === 'desc' ? `${text} ↓` : text;
      b.onclick = onClick;
      return b;
    };

    const groupedHeader = withColumns && measures.length > 1;
    const headerRow = document.createElement('tr');
    dimHeaders.forEach((name, idx) => {
      const th = document.createElement('th');
      th.className = 'analysis-dim-col';
      if (groupedHeader) th.rowSpan = 2;
      if (idx === 0 && this.d.onSortChange) {
        const isLabel = q.sort === 'label_asc' || q.sort === 'label_desc';
        const dir = q.sort === 'label_asc' ? 'asc' : q.sort === 'label_desc' ? 'desc' : '';
        th.append(
          makeSortBtn(name, isLabel, dir, () => {
            this.d.onSortChange?.(q.sort === 'label_asc' ? 'label_desc' : 'label_asc');
          }),
        );
      } else {
        th.textContent = name;
      }
      headerRow.append(th);
    });

    const subHeaderRow = groupedHeader ? document.createElement('tr') : null;
    if (withColumns) {
      for (const k of result.columnKeys) {
        const colLabel = k || localize('ui.common.empty');
        if (groupedHeader && subHeaderRow) {
          const groupTh = document.createElement('th');
          groupTh.colSpan = measures.length;
          groupTh.className = 'analysis-col-group';
          groupTh.textContent = colLabel;
          headerRow.append(groupTh);
          for (const m of measures) {
            const sub = document.createElement('th');
            sub.className = 'analysis-number';
            sub.textContent = this.resultMetricCaption(m);
            subHeaderRow.append(sub);
          }
        } else {
          for (const m of measures) {
            const th = document.createElement('th');
            th.className = 'analysis-number';
            th.textContent = `${colLabel} · ${this.resultMetricCaption(m)}`;
            headerRow.append(th);
          }
        }
      }
      if (groupedHeader && subHeaderRow) {
        const totGroupTh = document.createElement('th');
        totGroupTh.colSpan = measures.length;
        totGroupTh.className = 'analysis-col-group';
        totGroupTh.textContent = localize('ui.pivotView.totalAmount');
        headerRow.append(totGroupTh);
      }
      measures.forEach((m, mIdx) => {
        const th = document.createElement('th');
        th.className = 'analysis-number';
        const label = groupedHeader
          ? this.resultMetricCaption(m)
          : localize('ui.pivotView.total', { resultMetricCaption: this.resultMetricCaption(m) });
        if (this.d.onSortChange) {
          const isActive =
            (q.sort === 'value_desc' || q.sort === 'value_asc' || !q.sort) &&
            (q.sortMetric ?? 0) === mIdx;
          const dir = isActive ? (q.sort === 'value_asc' ? 'asc' : 'desc') : '';
          th.append(
            makeSortBtn(label, isActive, dir, () => {
              const next: AnalysisSortOrder =
                isActive && q.sort !== 'value_asc' ? 'value_asc' : 'value_desc';
              this.d.onSortChange?.(next, mIdx);
            }),
          );
        } else {
          th.textContent = label;
        }
        (subHeaderRow ?? headerRow).append(th);
      });
    } else {
      measures.forEach((m, mIdx) => {
        const th = document.createElement('th');
        th.className = 'analysis-number';
        const label = this.resultMetricCaption(m);
        if (this.d.onSortChange) {
          const isActive =
            (q.sort === 'value_desc' || q.sort === 'value_asc' || !q.sort) &&
            (q.sortMetric ?? 0) === mIdx;
          const dir = isActive ? (q.sort === 'value_asc' ? 'asc' : 'desc') : '';
          th.append(
            makeSortBtn(label, isActive, dir, () => {
              const next: AnalysisSortOrder =
                isActive && q.sort !== 'value_asc' ? 'value_asc' : 'value_desc';
              this.d.onSortChange?.(next, mIdx);
            }),
          );
        } else {
          th.textContent = label;
        }
        headerRow.append(th);
      });
    }
    head.append(headerRow);
    if (subHeaderRow) head.append(subHeaderRow);
    table.append(head);

    const search = this.pivotSearch.trim().toLocaleLowerCase();
    const filteredRows = search
      ? result.rows.filter((row) =>
          row.keys.some((k) => (k || localize('ui.common.empty')).toLocaleLowerCase().includes(search)),
        )
      : result.rows;
    if (search) {
      setText(
        'analysisTableSummary',
        localize('ui.pivotView.filteredRowsCount', {
          shown: formatCountNumber(filteredRows.length),
          total: formatCountNumber(result.rows.length),
        }),
      );
    } else {
      setText(
        'analysisTableSummary',
        localize('ui.pivotView.categoriesRecords', {
          count: formatCountNumber(result.rows.length),
          formatCountNumber: formatCountNumber(result.included),
        }),
      );
    }

    const visible = filteredRows.slice(0, rowLimit);
    // Precompute per-metric maxAbs strictly from exact rational numbers for conditional styling
    const metricMaxAbs = measures.map((_, mIdx) => {
      let maxAbs = 0;
      if (this.pivotStyle === 'bars' || this.pivotStyle === 'heat') {
        for (const row of visible) {
          if (withColumns) {
            for (let j = 0; j < result.columnKeys.length; j++) {
              const v = chartNumber(metricCell(result, row, j, mIdx));
              if (v !== null && Number.isFinite(v)) maxAbs = Math.max(maxAbs, Math.abs(v));
            }
          }
          const tv = chartNumber(metricCell(result, row, 0, mIdx, true));
          if (tv !== null && Number.isFinite(tv)) maxAbs = Math.max(maxAbs, Math.abs(tv));
        }
      }
      return maxAbs;
    });

    const body = document.createElement('tbody');
    const addValue = (
      tr: HTMLTableRowElement,
      cell: AnalysisCell,
      keys: readonly string[],
      colKey: string,
      clickable: boolean,
      metricIdx: number,
      allowStyle: boolean,
    ): void => {
      const td = document.createElement('td');
      td.className = 'analysis-number';
      td.title = comparisonTitle(cell);
      if (allowStyle && this.pivotStyle !== 'none') {
        const num = chartNumber(cell);
        if (num !== null && Number.isFinite(num)) {
          const maxAbs = metricMaxAbs[metricIdx] ?? 0;
          if (this.pivotStyle === 'bars' && maxAbs > 0) {
            const pct = Math.max(2, Math.min(100, (Math.abs(num) / maxAbs) * 100));
            td.classList.add('has-data-bar');
            if (num < 0) td.classList.add('is-neg');
            td.style.setProperty('--bar-pct', `${pct.toFixed(1)}%`);
          } else if (this.pivotStyle === 'heat' && maxAbs > 0) {
            const alpha = Math.max(0.06, Math.min(0.42, (Math.abs(num) / maxAbs) * 0.42));
            td.classList.add('has-heat-cell');
            if (num < 0) td.classList.add('is-neg');
            td.style.setProperty('--heat-alpha', alpha.toFixed(3));
          } else if (this.pivotStyle === 'sign') {
            if (num > 0) td.classList.add('is-pos-val');
            else if (num < 0) td.classList.add('is-neg-val');
          }
        }
      }
      if (clickable && cell.exact !== '') {
        const btn = document.createElement('button');
        btn.type = 'button';
        btn.className = 'analysis-drill-link';
        btn.textContent = formatAnalysisNumber(cell);
        btn.title = localize('ui.pivotView.viewCurrentGroupSourceDetails', { title: td.title });
        btn.onclick = (): void => {
          void this.drill(keys, colKey, 0);
        };
        td.append(btn);
      } else {
        td.textContent = formatAnalysisNumber(cell);
      }
      tr.append(td);
    };

    for (const row of visible) {
      const tr = document.createElement('tr');
      const keys = q.rows.length ? row.keys : [localize('ui.common.all')];
      for (const k of keys) {
        const td = document.createElement('td');
        td.className = 'analysis-dim-col';
        td.textContent = k || localize('ui.common.empty');
        tr.append(td);
      }
      if (withColumns) {
        result.columnKeys.forEach((colKey, j) => {
          measures.forEach((_, k) => {
            addValue(tr, metricCell(result, row, j, k), row.keys, colKey, true, k, true);
          });
        });
      }
      measures.forEach((_, k) => {
        addValue(tr, metricCell(result, row, 0, k, true), row.keys, '', !withColumns, k, true);
      });
      body.append(tr);
    }
    table.append(body);

    const foot = document.createElement('tfoot');
    const footer = document.createElement('tr');
    for (let i = 0; i < dimCount; i++) {
      const td = document.createElement('td');
      td.className = 'analysis-dim-col';
      td.textContent = i === 0 ? localize('ui.pivotView.totalAmount') : '';
      footer.append(td);
    }
    if (withColumns) {
      result.columnKeys.forEach((_, j) => {
        measures.forEach((_, k) => {
          addValue(footer, metricCell(result, null, j, k), [], '', false, k, false);
        });
      });
    }
    measures.forEach((_, k) => {
      addValue(footer, metricCell(result, null, 0, k, true), [], '', false, k, false);
    });
    foot.append(footer);
    table.append(foot);

    if (filteredRows.length > rowLimit) {
      const extra = document.createElement('tr');
      const cell = document.createElement('td');
      cell.colSpan = totalCols;
      const button = document.createElement('button');
      button.type = 'button';
      button.className = 'analysis-quiet-button';
      button.textContent = localize('ui.pivotView.continueDisplayingThereStillRows', {
        formatCountNumber: formatCountNumber(filteredRows.length - rowLimit),
      });
      button.onclick = (): void => this.renderPivot(Math.min(filteredRows.length, rowLimit + 150));
      cell.append(button);
      extra.append(cell);
      body.append(extra);
    }
  }

  async copyPivotTable(): Promise<void> {
    const table = byId('analysisPivotTable');
    if (!table) return;
    const rows: string[][] = [];
    for (const tr of table.querySelectorAll('tr')) {
      const cells = [...tr.querySelectorAll('th, td')].map((el) =>
        (el.textContent || '').replace(/[\t\r\n]+/g, ' ').trim(),
      );
      if (cells.length) rows.push(cells);
    }
    if (!rows.length) return;
    const tsv = rows.map((r) => r.join('\t')).join('\n');
    const clip = browserClipboard();
    if (!clip) {
      this.d.toast(localize('ui.pivotView.tableCopied'), 'info');
      return;
    }
    try {
      await clip.writeText(tsv);
      this.d.toast(localize('ui.pivotView.tableCopied'), 'success');
    } catch (err: unknown) {
      this.d.toast(errorMessage(err), 'error');
    }
  }

  private chartStyleOptions(): ChartRenderOptions {
    const labelsEl = byId('analysisChartLabelsToggle');
    const showLabels = labelsEl instanceof HTMLInputElement && labelsEl.checked;
    const refModeEl = byId('analysisChartRefMode');
    const refValEl = byId('analysisChartRefValue');
    const rawRef = refModeEl instanceof HTMLSelectElement ? refModeEl.value : '';
    let referenceLine: ChartReferenceLine | null = null;
    if (rawRef === 'mean' || rawRef === 'median' || rawRef === 'fixed') {
      referenceLine = {
        mode: rawRef,
        ...(rawRef === 'fixed' && refValEl instanceof HTMLInputElement
          ? { value: refValEl.value.trim() }
          : {}),
      };
    }
    return { showLabels, referenceLine };
  }

  private renderChartPicker(q: EditableAnalysisQuery, result: AnalysisResult, activeMode: ChartMode): void {
    const host = byId('analysisChartPicker');
    if (!host) return;
    const select = requireSelect('analysisChartSelect');
    const optionTitles = new Map<string, string>();
    for (const opt of select.options) {
      optionTitles.set(opt.value, opt.textContent || opt.value);
    }
    const recs = recommendCharts(q, result);
    host.replaceChildren();
    for (const rec of recs) {
      const btn = document.createElement('button');
      btn.type = 'button';
      btn.className = `analysis-chart-pick-btn${rec.mode === activeMode ? ' is-active' : ''}${rec.recommended ? ' is-recommended' : ''}`;
      btn.disabled = !rec.supported && rec.mode !== activeMode;
      const name = optionTitles.get(rec.mode) ?? rec.mode;
      btn.title = rec.recommended
        ? `${name} (${localize('ui.charts.recommended')})`
        : name;
      btn.setAttribute('aria-label', btn.title);
      btn.setAttribute('aria-pressed', String(rec.mode === activeMode));
      btn.innerHTML = `${icon(`chart-${rec.mode}`, 'icon icon-small')}${rec.recommended ? '<span class="analysis-rec-dot" aria-hidden="true"></span>' : ''}`;
      btn.onclick = (): void => {
        select.value = rec.mode;
        this.setChartMode();
      };
      host.append(btn);
    }
  }

  private renderChartDrillBar(q: EditableAnalysisQuery, result: AnalysisResult): void {
    const bar = byId('analysisChartDrillBar');
    if (!bar) return;
    if (q.rows.length < 2 || result.tree) {
      bar.hidden = true;
      bar.replaceChildren();
      return;
    }
    bar.hidden = false;
    bar.replaceChildren();

    const tag = document.createElement('span');
    tag.className = 'analysis-drill-bar-tag';
    tag.textContent = `${localize('ui.pivotView.drillIntoLevel')}:`;
    bar.append(tag);

    const allBtn = document.createElement('button');
    allBtn.type = 'button';
    allBtn.className = `analysis-crumb-btn${this.chartDrillPath.length === 0 ? ' is-current' : ''}`;
    allBtn.textContent = localize('ui.pivotView.drillBreadcrumbAll');
    allBtn.onclick = (): void => {
      if (this.chartDrillPath.length) {
        this.chartDrillPath = [];
        this.renderChart();
      }
    };
    bar.append(allBtn);

    this.chartDrillPath.forEach((seg, idx) => {
      const sep = document.createElement('span');
      sep.className = 'analysis-crumb-sep';
      sep.textContent = '›';
      const btn = document.createElement('button');
      btn.type = 'button';
      btn.className = `analysis-crumb-btn${idx === this.chartDrillPath.length - 1 ? ' is-current' : ''}`;
      btn.textContent = seg || localize('ui.common.empty');
      btn.onclick = (): void => {
        this.chartDrillPath = this.chartDrillPath.slice(0, idx + 1);
        this.renderChart();
      };
      bar.append(sep, btn);
    });

    if (this.chartDrillPath.length > 0) {
      const detailBtn = document.createElement('button');
      detailBtn.type = 'button';
      detailBtn.className = 'analysis-quiet-button analysis-crumb-detail';
      detailBtn.textContent = localize('ui.pivotView.viewSourceDetails');
      detailBtn.onclick = (): void => {
        void this.drill(this.chartDrillPath, '', 0, false);
      };
      bar.append(detailBtn);
    }
  }

  renderChart(): void {
    const { state, snapshots } = this.d;
    const result = state.activeResult;
    const q = state.activeResultQuery;
    if (!state.opened || state.tab !== 'pivot' || !result || !q) return;
    const book = state.fingerprint;
    const path = state.book;
    const opened = state.openSerial;
    const job = state.jobID;
    const metricSelect = requireSelect('analysisChartMetric');
    const chartSelect = requireSelect('analysisChartSelect');
    const measures = effectiveMetrics(q);
    const metric = Math.max(
      0,
      Math.min(measures.length - 1, Number(metricSelect.value) || 0),
    );
    const rawMode = chartSelect.value;
    const mode: ChartMode = isChartMode(rawMode) ? rawMode : 'bar';
    this.renderChartPicker(q, result, mode);
    this.renderChartDrillBar(q, result);

    const current = (): boolean =>
      state.opened &&
      state.tab === 'pivot' &&
      state.activeResult === result &&
      state.activeResultQuery === q &&
      state.fingerprint === book &&
      state.book === path &&
      state.openSerial === opened &&
      state.jobID === job &&
      !state.chartBusy &&
      state.reportPending !== state.reportOpenSerial &&
      chartSelect.value === rawMode &&
      (Number(metricSelect.value) || 0) === metric;
    state.chartCapture = null;
    requireButton('analysisChartImage').disabled = true;
    const snapSave = queryButton('analysisSnapshotSave');
    if (snapSave) snapSave.disabled = true;
    (this.d.revalidateChartExport ?? revalidateChartExport)();
    requestAnimationFrame(() => {
      if (!current()) return;
      const metricNames = measures.map((m) => this.resultMetricCaption(m));
      const drillPath = [...this.chartDrillPath];
      const chartPlot = projectChartResult(result, mode, metric, metricNames, drillPath);
      const styleOptions = this.chartStyleOptions();
      const canvas = requireCanvas('analysisChart');
      (this.d.drawChart ?? drawChart)(
        canvas,
        chartPlot,
        mode,
        (keys, colKey) => {
          const fullKeys =
            this.chartDrillPath.length > 0 ? [...this.chartDrillPath, ...keys] : [...keys];
          if (!result.tree && q.rows.length >= 2 && this.chartDrillPath.length < q.rows.length - 1 && fullKeys.length > this.chartDrillPath.length) {
            this.chartDrillPath = fullKeys.slice(0, this.chartDrillPath.length + 1);
            this.renderChart();
            return;
          }
          void this.drill(fullKeys, colKey, 0, Boolean(q.columns.length));
        },
        styleOptions,
      );
      state.chartCapture = {
        current,
        snapshot: { book, query: q, result, job, sourceFields: state.activeResultFields },
        canvas,
        projected: chartPlot,
        view: { drillPath, metricNames },
        mode,
        metric,
      };
      requireButton('analysisChartImage').disabled = false;
      const saveButton = queryButton('analysisSnapshotSave');
      if (saveButton) saveButton.disabled = false;
      snapshots?.changed();
    });
  }

  exportChartImage(): void {
    const c = this.d.state.chartCapture;
    if (c?.current()) {
      this.openResultImage(
        c.snapshot,
        c.canvas,
        c.projected,
        c.mode,
        c.metric,
        c.snapshot.query.title || localize('ui.common.p'),
        c.current,
        c.view,
      );
    }
  }

  setChartMode(): void {
    const { state } = this.d;
    const mode = requireSelect('analysisChartSelect').value;
    if (state.query) state.query.chart = mode;
    if (state.activeResultQuery) state.activeResultQuery.chart = mode;
    this.renderChart();
  }

  async drill(
    keys: readonly string[],
    colKey: string,
    offset = 0,
    columnSelected?: boolean,
  ): Promise<void> {
    const {
      state,
      api,
      toast,
      setText,
      navigateComposition,
      navigateSheet,
      navigateWorkbook,
      close,
    } = this.d;
    const q = state.activeResultQuery;
    if (!q) return;
    state.drillAbort?.abort();
    const controller = new AbortController();
    state.drillAbort = controller;
    const jobId = state.jobID;
    const book = state.fingerprint;
    const pathBook = state.book;
    const current = (): boolean =>
      state.opened &&
      !controller.signal.aborted &&
      state.drillAbort === controller &&
      state.activeResultQuery === q &&
      state.jobID === jobId &&
      book === state.fingerprint &&
      pathBook === state.book;
    const drawer = requireEl('analysisDrill');
    const isDrawerVisible = (): boolean => !drawer.hidden;
    drawer.hidden = false;
    state.drillQuery = q;
    state.drillJob = jobId;
    state.drillKeys = [...keys];
    state.drillColumn = colKey;
    state.drillColumnSelected = columnSelected;
    state.drillOffset = offset;
    setText('analysisDrillTitle', `${keys.join(' / ') || localize('ui.pivotView.allRecordsRecorded')}${colKey ? ` · ${colKey}` : ''}`);
    setText('analysisDrillInfo', localize('ui.pivotView.readingSourceData'));
    setText('analysisDrillTable', '');
    setText('analysisDrillPaging', '');
    try {
      const data = await api('/api/analysis/drill', {
        method: 'POST',
        body: JSON.stringify({
          query: q,
          jobId,
          keys,
          columnKey: colKey,
          ...(columnSelected !== undefined ? { columnSelected } : {}),
          offset,
          limit: 100,
        }),
        signal: controller.signal,
      }, decodeDrillResult);
      if (!current() || !isDrawerVisible()) return;
      const rows = data.rows ?? [];
      setText(
        'analysisDrillInfo',
        localize('ui.pivotView.scannedRows', { formatCountNumber: formatCountNumber(data.scanned), detail: rows.length ? localize('ui.pivotView.displayThItem', { offset: offset + 1, count: offset + rows.length }) : localize('ui.pivotView.noMatchingDetails') }),
      );
      const wrap = requireEl('analysisDrillTable');
      const table = document.createElement('table');
      const head = document.createElement('thead');
      const hr = document.createElement('tr');
      for (const title of [
        ...(q.composition ? [localize('ui.pivotView.sourceFiles'), localize('ui.pivotView.sourceTable')] : []),
        localize('ui.pivotView.originalLineNumber'),
        ...data.fields.map((x) => x.name),
      ]) {
        const th = document.createElement('th');
        th.textContent = title;
        hr.append(th);
      }
      head.append(hr);
      table.append(head);

      const body = document.createElement('tbody');
      for (const row of rows) {
        const tr = document.createElement('tr');
        const pos = document.createElement('td');
        const position = document.createElement('button');
        position.type = 'button';
        position.className = 'analysis-source-row analysis-drill-link';
        position.textContent = String(row.row);
        position.title = localize('ui.pivotView.transferSourceRow');
        pos.append(position);
        if (q.composition) {
          for (const text of [row.origin?.file, row.origin?.sheet]) {
            const td = document.createElement('td');
            td.className = 'composition-origin';
            td.textContent = text || '';
            tr.append(td);
          }
        }
        position.onclick = (): void => {
          if (q.composition) {
            void navigateComposition(
              row,
              row.origin?.columns.find((column) => column > 0),
              jobId,
            );
          } else if (q.source.startsWith('wb:')) {
            close();
            navigateWorkbook(q.source.slice(3), `A${row.row}`);
          } else {
            void navigateSheet(q.source.slice(8), row.row, 1).catch((error: unknown) => {
              toast(errorMessage(error), 'error');
            });
          }
        };
        tr.append(pos);
        row.cells.forEach((v, i) => {
          const td = document.createElement('td');
          td.title = v;
          const fieldCol = data.fields[i]?.column;
          const originCol =
            q.composition && fieldCol !== undefined && fieldCol > 0
              ? row.origin?.columns[fieldCol - 1]
              : undefined;
          if (originCol !== undefined && originCol > 0) {
            const jump = document.createElement('button');
            jump.type = 'button';
            jump.className = 'analysis-source-row analysis-drill-link';
            jump.textContent = v;
            jump.onclick = (): void => {
              void navigateComposition(row, originCol, jobId);
            };
            td.append(jump);
          } else {
            td.textContent = v;
          }
          tr.append(td);
        });
        body.append(tr);
      }
      table.append(body);
      wrap.replaceChildren(table);

      const paging = requireEl('analysisDrillPaging');
      const prev = document.createElement('button');
      prev.type = 'button';
      prev.textContent = localize('ui.common.previousPage');
      prev.disabled = offset === 0;
      prev.onclick = (): void => {
        void this.drill(keys, colKey, Math.max(0, offset - 100), columnSelected);
      };
      paging.append(prev);
      const next = document.createElement('button');
      next.type = 'button';
      next.textContent = localize('ui.common.nextPage');
      next.disabled = !data.hasMore;
      next.onclick = (): void => {
        void this.drill(keys, colKey, offset + 100, columnSelected);
      };
      paging.append(next);
    } catch (err: unknown) {
      if (current() && isDrawerVisible() && !isAbortError(err)) {
        const msg = errorMessage(err);
        setText('analysisDrillInfo', msg);
        toast(localize('ui.pivotView.detailReadingFailed', { msg }), 'error');
      }
    }
  }
}
