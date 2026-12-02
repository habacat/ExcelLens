/**
 * Pure query normalization, metric caption formatting, and report restoration
 * helpers shared across the Analysis workspace, pivot view, and query editor.
 */
import { t as localize } from '../core/i18n.ts';
import type {
  AnalysisAggregateKind,
  AnalysisFilter,
  AnalysisMetric,
  AnalysisQuery,
  AnalysisSortOrder,
  AnalysisTransform,
} from '../contracts/analysis.ts';
import { comparisonLabel } from './comparisons.ts';
import { formatAnalysisNumber } from './numbers.ts';
import type { WorkspaceAnalysisQuery } from './results.ts';
import { sourceScopeCaption } from './sources.ts';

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

export type PivotConditionalStyle = 'none' | 'bars' | 'heat' | 'sign' | 'alert';
export type PivotAlertOp = 'gt' | 'gte' | 'lt' | 'lte';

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
  topOther?: boolean;
  precision: number;
  chart: string;
  chartMetric: number;
  layout: '' | 'tree';
}

export type RestorableAnalysisQuery = Partial<Omit<WorkspaceAnalysisQuery, 'rows'>> & {
  readonly rows?: readonly string[] | null;
  readonly source: string;
};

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
    topOther: Boolean(raw.topOther),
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
