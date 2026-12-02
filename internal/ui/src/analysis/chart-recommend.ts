/**
 * FineBI-inspired smart chart recommendation engine.
 * Evaluates row/column cardinality, time-series shapes, metric counts, and
 * value signs to recommend the clearest visual encodings for the current query.
 */
import type { AnalysisQuery, AnalysisResult } from '../contracts/analysis.ts';
import { CHART_MODES, type ChartMode } from './chart-types.ts';
import { chartNumber } from './chart-data.ts';

export interface ChartRecommendation {
  readonly mode: ChartMode;
  readonly recommended: boolean;
  readonly supported: boolean;
  readonly score: number;
}

const TIME_PATTERN =
  /^(?:\d{4}(?:[-/](?:0?[1-9]|1[0-2])(?:[-/](?:0?[1-9]|[12]\d|3[01]))?)?|\d{4}-Q[1-4]|\d{4}-W\d{2}|\d{4}年\d{1,2}月)$/i;

const TIME_TRANSFORMS = new Set([
  'year',
  'quarter',
  'month',
  'yearmonth',
  'week',
  'day',
  'hour',
  'date',
  'datetime',
]);

function looksLikeTimeAxis(
  query: Pick<AnalysisQuery, 'rows' | 'transforms'> | null | undefined,
  result: Pick<AnalysisResult, 'rows' | 'rowFields'> | null | undefined,
): boolean {
  const rowFields = query?.rows ?? result?.rowFields ?? [];
  const lastField = rowFields[rowFields.length - 1];
  if (lastField && query?.transforms?.some((t) => t.id === lastField && TIME_TRANSFORMS.has(t.op))) {
    return true;
  }
  const rows = result?.rows ?? [];
  if (rows.length < 2) return false;
  let checked = 0;
  let matched = 0;
  for (const row of rows.slice(0, 16)) {
    const key = row.keys[row.keys.length - 1]?.trim() ?? '';
    if (!key) continue;
    checked++;
    if (TIME_PATTERN.test(key)) matched++;
  }
  return checked >= 2 && matched / checked >= 0.75;
}

export function recommendCharts(
  query: Pick<AnalysisQuery, 'rows' | 'columns' | 'metrics' | 'transforms'> | null | undefined,
  result: Pick<AnalysisResult, 'rows' | 'rowFields' | 'columnKeys' | 'metrics'> | null | undefined,
): readonly ChartRecommendation[] {
  const rowCount = result?.rows.length ?? 0;
  const seriesCount = result?.columnKeys.length ?? 0;
  const metricCount = Math.max(query?.metrics?.length ?? 0, result?.metrics?.length ?? 0, 1);
  const isTime = looksLikeTimeAxis(query, result);

  let hasPositive = false;
  let hasNegative = false;
  let monotonicDown = rowCount >= 3 && rowCount <= 10;
  let prevVal = Number.POSITIVE_INFINITY;
  const positiveVals: number[] = [];
  for (const row of (result?.rows ?? []).slice(0, 24)) {
    const v = chartNumber(row.values[0] ?? row.total);
    if (v === null || !Number.isFinite(v)) continue;
    if (v > 0) {
      hasPositive = true;
      positiveVals.push(v);
    }
    if (v < 0) hasNegative = true;
    if (v <= 0 || v > prevVal) monotonicDown = false;
    prevVal = v;
  }
  let paretoSkewed = false;
  if (positiveVals.length >= 4) {
    const sorted = [...positiveVals].sort((a, b) => b - a);
    const scale = sorted[0] ?? 1;
    const total = sorted.reduce((s, v) => s + v / scale, 0);
    const headCount = Math.max(1, Math.ceil(sorted.length * 0.3));
    const headSum = sorted.slice(0, headCount).reduce((s, v) => s + v / scale, 0);
    paretoSkewed = total > 0 && headSum / total >= 0.6;
  }

  const scores = new Map<ChartMode, number>();
  const supported = new Map<ChartMode, boolean>();
  for (const mode of CHART_MODES) {
    scores.set(mode, 10);
    supported.set(mode, rowCount > 0);
  }

  // Suitability rules
  supported.set('donut', hasPositive);
  supported.set('pie', hasPositive);
  supported.set('funnel', hasPositive && rowCount >= 2);
  supported.set('pareto', hasPositive && positiveVals.length >= 3);
  supported.set('treemap', hasPositive && positiveVals.length >= 2);
  supported.set('stacked', rowCount > 0 && seriesCount >= 2);
  supported.set('stacked100', rowCount > 0 && seriesCount >= 2);
  supported.set('heatmap', rowCount >= 2 && seriesCount >= 2);
  supported.set('combo', rowCount >= 2 && (metricCount >= 2 || seriesCount >= 2));
  supported.set('xy_scatter', rowCount >= 2 && (metricCount >= 2 || seriesCount >= 2));
  supported.set('radar', rowCount >= 3 && rowCount <= 12);
  supported.set('waterfall', rowCount >= 2);

  // Scoring heuristics modeled after FineBI smart chart recommendations
  if (isTime) {
    scores.set('line', 95);
    scores.set('area', 85);
    scores.set('bar', 78);
    if (metricCount >= 2 || seriesCount >= 2) scores.set('combo', 92);
  } else {
    scores.set('bar', 90);
    if (rowCount > 8) scores.set('horizontal', 86);
    if (seriesCount === 1 && hasPositive && !hasNegative && rowCount >= 2 && rowCount <= 7) {
      scores.set('donut', 84);
      scores.set('pie', 72);
    }
    if (seriesCount === 1 && hasPositive && !hasNegative && rowCount >= 5) {
      scores.set('treemap', rowCount >= 8 ? 87 : 79);
    }
    if (seriesCount === 1 && paretoSkewed && !hasNegative) {
      scores.set('pareto', 88);
    }
  }

  if (seriesCount >= 2) {
    scores.set('stacked', 88);
    scores.set('stacked100', 80);
    scores.set('heatmap', rowCount >= 3 ? 82 : 65);
    if (rowCount >= 3 && rowCount <= 8) scores.set('radar', 74);
  }

  if (metricCount >= 2) {
    scores.set('combo', Math.max(scores.get('combo') ?? 0, 93));
    scores.set('xy_scatter', 83);
  }

  if (hasNegative && hasPositive && seriesCount <= 1 && rowCount >= 3 && rowCount <= 16) {
    scores.set('waterfall', 88);
  }

  if (monotonicDown && seriesCount <= 1 && !isTime) {
    scores.set('funnel', 84);
  }

  // Pick top 3 supported modes as recommended
  const ranked = [...CHART_MODES]
    .filter((m) => supported.get(m))
    .sort((a, b) => (scores.get(b) ?? 0) - (scores.get(a) ?? 0));
  const topRecommended = new Set<ChartMode>(ranked.slice(0, 3));

  return CHART_MODES.map((mode) => ({
    mode,
    recommended: topRecommended.has(mode),
    supported: Boolean(supported.get(mode)),
    score: scores.get(mode) ?? 0,
  }));
}

export function bestChartMode(
  query: Pick<AnalysisQuery, 'rows' | 'columns' | 'metrics' | 'transforms'> | null | undefined,
  result: Pick<AnalysisResult, 'rows' | 'rowFields' | 'columnKeys' | 'metrics'> | null | undefined,
): ChartMode {
  const recs = recommendCharts(query, result);
  let best: ChartRecommendation | null = null;
  for (const r of recs) {
    if (!r.supported) continue;
    if (!best || r.score > best.score) best = r;
  }
  return best?.mode ?? 'bar';
}
