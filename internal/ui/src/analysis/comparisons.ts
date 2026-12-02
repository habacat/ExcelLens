/**
 * Presentation and explanation only; all ratios and prefixes come from the
 * exact Go aggregation result. No client arithmetic over rounded subtotals.
 */
import { joinClauses, t as localize, withParen } from '../core/i18n.ts';
import type {
  AnalysisCell,
  AnalysisMetric,
  AnalysisQuery,
  ComparedValue,
  ComparisonMode,
} from '../contracts/analysis.ts';

export const COMPARISON_MODES: readonly (readonly [ComparisonMode, string])[] = Object.freeze([
  ['', localize('ui.comparisons.originalAggregation')] as const,
  ['percent_grand', localize('ui.comparisons.totalPercentageRange')] as const,
  ['percent_row', localize('ui.comparisons.totalOccupiedRows')] as const,
  ['percent_column', localize('ui.comparisons.columnTotal')] as const,
  ['percent_parent', localize('ui.comparisons.percentParent')] as const,
  ['running_total', localize('ui.comparisons.cumulative')] as const,
  ['running_percent', localize('ui.comparisons.cumulativeProportion')] as const,
  ['rank', localize('ui.comparisons.rank')] as const,
  ['rank_asc', localize('ui.comparisons.rankAsc')] as const,
  ['dense_rank', localize('ui.comparisons.denseRank')] as const,
  ['rank_parent', localize('ui.comparisons.rankParent')] as const,
  ['rank_parent_asc', localize('ui.comparisons.rankParentAsc')] as const,
  ['diff_prev', localize('ui.comparisons.diffPrev')] as const,
  ['pct_change_prev', localize('ui.comparisons.pctChangePrev')] as const,
  ['yoy_diff', localize('ui.comparisons.yoyDiff')] as const,
  ['yoy_pct', localize('ui.comparisons.yoyPct')] as const,
  ['moving_avg', localize('ui.comparisons.movingAvg', { window: 3 })] as const,
]);

const MODE_LABELS = new Map<string, string>(COMPARISON_MODES);
const STATE_LABELS = new Map<string, string>([
  ['empty', localize('ui.comparisons.noValidValues')],
  ['empty_denominator', localize('ui.comparisons.denominatorNoValidValue')],
  ['zero_denominator', localize('ui.comparisons.denominator')],
  ['no_previous', localize('ui.comparisons.noPrevious')],
  ['not_applicable', localize('ui.comparisons.notApplicable')],
]);

export interface ComparisonCellLike {
  readonly display?: string;
  readonly exact?: string;
  readonly comparison?: ComparedValue;
}

export function isRunningComparison(
  metric: Pick<AnalysisMetric, 'comparison'> | null | undefined,
): boolean {
  return metric?.comparison === 'running_total' || metric?.comparison === 'running_percent';
}

export function isAxisComparison(
  metric: Pick<AnalysisMetric, 'comparison'> | null | undefined,
): boolean {
  const mode = metric?.comparison;
  return (
    mode === 'running_total' ||
    mode === 'running_percent' ||
    mode === 'rank' ||
    mode === 'rank_asc' ||
    mode === 'dense_rank' ||
    mode === 'diff_prev' ||
    mode === 'pct_change_prev' ||
    mode === 'yoy_diff' ||
    mode === 'yoy_pct' ||
    mode === 'moving_avg'
  );
}

export function selectedComparisonCell(
  cell: AnalysisCell | ComparisonCellLike | null | undefined,
): ComparedValue | ComparisonCellLike {
  return cell?.comparison ?? cell ?? {};
}

export function comparisonLabel(
  metric: Pick<AnalysisMetric, 'comparison' | 'comparisonAxis' | 'comparisonWindow'> | null | undefined,
): string {
  if (!metric?.comparison) return '';
  const base =
    metric.comparison === 'moving_avg'
      ? localize('ui.comparisons.movingAvg', { window: metric.comparisonWindow || 3 })
      : (MODE_LABELS.get(metric.comparison) ?? localize('ui.comparisons.unknownComparisonMethod'));
  if (isRunningComparison(metric)) {
    return `${metric.comparisonAxis === 'columns' ? localize('ui.comparisons.alongColumns') : localize('ui.comparisons.moveAlong')}${base}`;
  }
  if (isAxisComparison(metric) && metric.comparisonAxis === 'columns') {
    return `${localize('ui.comparisons.alongColumns')}${base}`;
  }
  return base;
}

export function comparisonTitle(
  cell: AnalysisCell | ComparisonCellLike | null | undefined,
): string {
  const derived = cell?.comparison;
  if (!derived) return cell?.exact ? localize('ui.comparisons.exactValue', { exact: cell.exact }) : '';
  const kind = MODE_LABELS.get(derived.mode) ?? localize('ui.comparisons.metricComparison');
  const items: string[] = [
    derived.axis
      ? withParen(kind, derived.axis === 'columns' ? localize('ui.comparisons.alongColumns') : localize('ui.comparisons.moveAlong'))
      : kind,
  ];
  if (derived.status) {
    items.push(STATE_LABELS.get(derived.status) ?? localize('ui.comparisons.comparisonResultsUnavailable'));
  } else {
    const exactBase = `${derived.percent ? localize('ui.comparisons.exactRatio') : localize('ui.comparisons.exactValue2674e22')}${derived.exact}`;
    items.push(derived.percent ? withParen(exactBase, '1=100%') : exactBase);
  }
  const exactText = cell.exact ?? '';
  items.push(localize('ui.comparisons.originalAggregationThisGroup', { detail: exactText === '' ? localize('ui.common.none') : exactText }));
  if (derived.numerator !== undefined) {
    items.push(`${derived.axis ? localize('ui.comparisons.cumulativeAggregation') : localize('ui.comparisons.numerator')}${derived.numerator || localize('ui.common.none')}`);
  }
  if (derived.denominator !== undefined) {
    items.push(localize('ui.comparisons.fullRangeDenominator', { denominator: derived.denominator || localize('ui.common.none') }));
  }
  if (derived.axis) {
    items.push(localize('ui.comparisons.detailsSourceOnlyAvailableCurrent'));
  }
  return joinClauses(items);
}

export function comparisonScope(
  query: Pick<AnalysisQuery, 'metrics' | 'layout'> | null | undefined,
): string {
  const metrics = query?.metrics ?? [];
  if (!metrics.some((metric) => Boolean(metric.comparison))) return '';
  const notes = [localize('ui.comparisons.percentageCalculationsUseFullRange')];
  if (query?.layout === 'tree') {
    notes.push(localize('ui.comparisons.eachLayerCoversParentGroup'));
  }
  if (metrics.some(isRunningComparison)) {
    notes.push(
      localize('ui.comparisons.calculateAllCategoriesChronologicalOrder'),
    );
  }
  if (
    metrics.some(
      (metric) =>
        Boolean(metric.comparison) &&
        ['average', 'distinct', 'min', 'max', 'median', 'p25', 'p75', 'p90', 'p95', 'stddev', 'formula'].includes(
          metric.aggregate,
        ),
    )
  ) {
    notes.push(localize('ui.comparisons.averageDeduplicationExtremeValuesCompared'));
  }
  return joinClauses(notes);
}

export const AnalysisComparisons = Object.freeze({
  modes: COMPARISON_MODES,
  running: isRunningComparison,
  axis: isAxisComparison,
  selected: selectedComparisonCell,
  label: comparisonLabel,
  title: comparisonTitle,
  scope: comparisonScope,
});
