import type { AnalysisCell, AnalysisMetric, AnalysisResult, AnalysisResultRow, ComparedValue } from '../contracts/analysis.ts';
import { t as localize } from '../core/i18n.ts';
import { isChartMode, type ChartDescription, type ChartMode, type ChartPieSliceDatum, type ChartPlan, type ChartResultLike } from './chart-types.ts';
import { compareExactRationals, parseExactCellValue } from './numbers.ts';

const EMPTY_CELL: AnalysisCell = Object.freeze({
  display: '',
  exact: '',
  count: 0,
});

/**
 * Screen and image exports must select the same completed metric. Never
 * infer from builder fields that may already belong to another source.
 */
export function metricCell(
  result: AnalysisResult,
  row: AnalysisResultRow | null,
  columnIndex: number,
  metricIndex: number,
  total = false,
): AnalysisCell {
  if (row) {
    if (total) {
      return row.metricTotals?.[metricIndex] ?? (metricIndex === 0 ? row.total : EMPTY_CELL);
    }
    return (
      row.metricValues?.[columnIndex]?.[metricIndex] ??
      (metricIndex === 0 ? row.values[columnIndex] : undefined) ??
      EMPTY_CELL
    );
  }
  if (total) {
    return result.metricGrand?.[metricIndex] ?? (metricIndex === 0 ? result.grand : EMPTY_CELL);
  }
  return (
    result.metricColumnTotals?.[columnIndex]?.[metricIndex] ??
    (metricIndex === 0 ? result.totals[columnIndex] : undefined) ??
    EMPTY_CELL
  );
}

export function projectMetric(result: AnalysisResult, index: number): AnalysisResult {
  if (index === 0) return result;
  return {
    ...result,
    grand: metricCell(result, null, 0, index, true),
    totals: result.columnKeys.map((_, j) => metricCell(result, null, j, index)),
    rows: result.rows.map((row) => ({
      ...row,
      total: metricCell(result, row, 0, index, true),
      values: result.columnKeys.map((_, j) => metricCell(result, row, j, index)),
    })),
  };
}

function defaultMetricName(metric: AnalysisMetric | undefined, index: number): string {
  if (!metric) return `M${index + 1}`;
  if (metric.name?.trim()) return metric.name.trim();
  if (metric.aggregate === 'formula' && metric.formula) return metric.formula;
  return metric.field ? `${metric.field} (${metric.aggregate})` : metric.aggregate;
}

/**
 * Projects a multi-metric result into a ChartResultLike tailored for the chosen
 * chart mode (e.g., dual-axis secondary metric for combo charts, or multi-metric
 * X/Y/Size coordinates for XY scatter plots).
 */
export function projectChartResult(
  result: AnalysisResult,
  mode: ChartMode,
  metricIndex: number,
  metricNames?: readonly string[],
  drillPath: readonly string[] = [],
): ChartResultLike {
  if (drillPath.length && !result.tree) {
    result = {
      ...result,
      rows: result.rows
        .filter((row) => drillPath.every((key, i) => row.keys[i] === key))
        .map((row) => ({ ...row, keys: row.keys.slice(drillPath.length) })),
    };
  }
  const base = projectMetric(result, metricIndex);
  const metrics = result.metrics ?? [];
  const labelFor = (idx: number): string =>
    metricNames?.[idx]?.trim() || defaultMetricName(metrics[idx], idx);

  if (mode === 'combo' && metrics.length >= 2 && result.columnKeys.length <= 1) {
    const secIdx = metricIndex === 0 ? 1 : 0;
    const cells = result.rows.map((row) => metricCell(result, row, 0, secIdx, true));
    const secPercent = cells.some((c) => c.comparison?.percent === true);
    return {
      ...base,
      secondary: {
        label: labelFor(secIdx),
        percent: secPercent,
        cells,
      },
    };
  }
  if (mode === 'xy_scatter' && metrics.length >= 2) {
    const xIdx = metricIndex;
    const yIdx = metricIndex === 0 ? 1 : 0;
    const sizeIdx = metrics.length >= 3 ? [0, 1, 2].find((i) => i !== xIdx && i !== yIdx) : undefined;
    return {
      ...base,
      xy: {
        xLabel: labelFor(xIdx),
        yLabel: labelFor(yIdx),
        ...(sizeIdx !== undefined ? { sizeLabel: labelFor(sizeIdx) } : {}),
        points: result.rows.map((row) => ({
          x: metricCell(result, row, 0, xIdx, true),
          y: metricCell(result, row, 0, yIdx, true),
          ...(sizeIdx !== undefined ? { size: metricCell(result, row, 0, sizeIdx, true) } : {}),
        })),
      },
    };
  }
  return base;
}

/**
 * Approximate ONLY for drawing. Fractions must not fall back to a rounded
 * display string, and missing/overflowed values must never become zero.
 */
export function chartNumber(
  cell?: Partial<Pick<AnalysisCell, 'display' | 'exact' | 'comparison'>> | Partial<ComparedValue> | null,
): number | null {
  if (!cell) return null;
  const target: Partial<Pick<AnalysisCell, 'display' | 'exact'>> | Partial<ComparedValue> =
    'comparison' in cell && cell.comparison ? cell.comparison : cell;
  if ('status' in target && target.status) return null;
  const raw = (target.exact ?? target.display ?? '').trim();
  if (!raw) return null;
  if (raw.includes('/')) {
    const parts = raw.split('/');
    const numPart = parts[0];
    const denPart = parts[1];
    if (
      parts.length !== 2 ||
      numPart === undefined ||
      denPart === undefined ||
      !/^[+-]?\d+$/.test(numPart) ||
      !/^[+-]?\d+$/.test(denPart)
    ) {
      return Number.NaN;
    }
    const component = (s: string): { readonly mantissa: number; readonly exponent: number } => {
      const sign = s.startsWith('-') ? -1 : 1;
      const digits = s.replace(/^[+-]/, '').replace(/^0+/, '');
      return {
        mantissa: (sign * Number(digits.slice(0, 16) || '0')) / 10 ** (Math.min(digits.length, 16) - 1),
        exponent: Math.max(0, digits.length - 1),
      };
    };
    const n = component(numPart);
    const d = component(denPart);
    if (!d.mantissa) return Number.NaN;
    if (!n.mantissa) return 0;
    const value = Number(`${String(n.mantissa / d.mantissa)}e${n.exponent - d.exponent}`);
    return Number.isFinite(value) && value !== 0 ? value : Number.NaN;
  }
  if (!/^[+-]?(?:\d+(?:\.\d*)?|\.\d+)(?:[eE][+-]?\d+)?$/.test(raw)) return Number.NaN;
  const value = Number(raw);
  const mantissaPart = raw.split(/[eE]/)[0] ?? '';
  const nonzero = /[1-9]/.test(mantissaPart);
  return Number.isFinite(value) && (value !== 0 || !nonzero) ? value : Number.NaN;
}

// A percent is stored as a ratio. Scaling its approximate chart coordinate
// can overflow even when the original conversion was finite.
export function chartCoordinate(cell: AnalysisCell | undefined, percent = cell?.comparison?.percent): number | null {
  const value = chartNumber(cell);
  if (value === null || !percent) return value;
  const scaled = value * 100;
  return Number.isFinite(scaled) ? scaled : Number.NaN;
}

export function prepareChart(
  result: ChartResultLike | null | undefined,
  mode = 'bar',
): ChartPlan {
  if (!isChartMode(mode)) throw new Error(localize('ui.charts.invalidChartType'));
  const allRows = result?.rows ?? [];
  const allSeries = result?.columnKeys ?? [];
  const single =
    mode === 'horizontal' ||
    mode === 'pie' ||
    mode === 'donut' ||
    mode === 'waterfall' ||
    mode === 'funnel' ||
    mode === 'pareto' ||
    mode === 'treemap';
  const limit =
    mode === 'horizontal' || mode === 'pareto'
      ? 24
      : mode === 'treemap'
        ? 36
        : mode === 'heatmap'
          ? 28
          : mode === 'waterfall'
            ? 20
            : mode === 'funnel' || mode === 'radar'
              ? 12
              : 60;
  const isFullRankPositive = mode === 'pareto' || mode === 'treemap';
  const points = isFullRankPositive ? allRows : allRows.slice(0, limit);
  const series = allSeries.slice(0, single ? 1 : 12);
  const percent = points.some((row) =>
    row.values.some((cell) => cell.comparison?.percent === true),
  );
  const compared = points.some((row) => row.values.some((cell) => Boolean(cell.comparison)));
  const values: (number | null)[][] = points.map((row) =>
    series.map((_, j) => chartCoordinate(row.values[j])),
  );
  const positiveRaw: ChartPieSliceDatum[] = [];
  for (let i = 0; i < points.length; i++) {
    const v = values[i]?.[0];
    if (v !== null && v !== undefined && Number.isFinite(v) && v > 0) {
      positiveRaw.push({ v, i });
    }
  }
  const positive = isFullRankPositive
    ? (() => {
        const entries = positiveRaw.map((item) => {
          const cell = points[item.i]?.values[0];
          return {
            item,
            exact: parseExactCellValue(cell),
            isPercent: cell?.comparison?.percent === true,
          };
        });
        entries.sort((a, b) => {
          if (a.exact && b.exact && a.isPercent === b.isPercent) {
            const cmp = compareExactRationals(b.exact, a.exact);
            if (cmp !== 0) return cmp;
          }
          return b.item.v - a.item.v || a.item.i - b.item.i;
        });
        return entries.map((entry) => entry.item);
      })()
    : positiveRaw;
  const pieLimit =
    mode === 'funnel' ? 12 : mode === 'pareto' ? 24 : mode === 'treemap' ? 36 : 16;
  const pie = positive.slice(0, pieLimit);
  if (isFullRankPositive && positive.length > 0) {
    const positiveUnit = positive[0]?.v ?? 1;
    const positiveTotalWeight = positive.reduce((sum, item) => sum + item.v / positiveUnit, 0);
    const plottedPositiveWeight = pie.reduce((sum, item) => sum + item.v / positiveUnit, 0);
    return {
      allRows,
      allSeries,
      points,
      series,
      values,
      percent,
      compared,
      positive,
      pie,
      mode,
      positiveUnit,
      positiveTotalWeight,
      plottedPositiveWeight,
    };
  }
  return { allRows, allSeries, points, series, values, percent, compared, positive, pie, mode };
}

interface XYPoint {
  readonly row: number;
  readonly x: number;
  readonly y: number;
  readonly size: number | null;
  readonly xCell?: AnalysisCell;
  readonly yCell?: AnalysisCell;
  readonly sizeCell?: AnalysisCell;
}

export function resolveXYPoints(
  result: ChartResultLike | null | undefined,
  plan: ChartPlan,
): {
  readonly xLabel: string;
  readonly yLabel: string;
  readonly sizeLabel: string;
  readonly items: readonly XYPoint[];
  readonly invalid: boolean;
} {
  const items: XYPoint[] = [];
  let invalid = false;
  if (result?.xy) {
    const pts = result.xy.points.slice(0, plan.points.length);
    for (let i = 0; i < pts.length; i++) {
      const p = pts[i];
      if (!p) continue;
      const xv = chartCoordinate(p.x);
      const yv = chartCoordinate(p.y);
      const sv = p.size ? chartNumber(p.size) : null;
      if (
        (xv !== null && Number.isNaN(xv)) ||
        (yv !== null && Number.isNaN(yv)) ||
        (sv !== null && Number.isNaN(sv))
      ) {
        invalid = true;
      }
      if (xv !== null && yv !== null && Number.isFinite(xv) && Number.isFinite(yv)) {
        items.push({
          row: i,
          x: xv,
          y: yv,
          size: sv !== null && Number.isFinite(sv) ? Math.abs(sv) : null,
          xCell: p.x,
          yCell: p.y,
          sizeCell: p.size,
        });
      }
    }
    return {
      xLabel: result.xy.xLabel,
      yLabel: result.xy.yLabel,
      sizeLabel: result.xy.sizeLabel ?? '',
      items,
      invalid,
    };
  }
  if (plan.series.length >= 2) {
    for (let i = 0; i < plan.points.length; i++) {
      const xv = plan.values[i]?.[0] ?? null;
      const yv = plan.values[i]?.[1] ?? null;
      const sv = plan.series.length >= 3 ? (plan.values[i]?.[2] ?? null) : null;
      if (
        (xv !== null && Number.isNaN(xv)) ||
        (yv !== null && Number.isNaN(yv)) ||
        (sv !== null && Number.isNaN(sv))
      ) {
        invalid = true;
      }
      if (xv !== null && yv !== null && Number.isFinite(xv) && Number.isFinite(yv)) {
        items.push({
          row: i,
          x: xv,
          y: yv,
          size: sv !== null && Number.isFinite(sv) ? Math.abs(sv) : null,
          xCell: plan.points[i]?.values[0],
          yCell: plan.points[i]?.values[1],
          sizeCell: plan.series.length >= 3 ? plan.points[i]?.values[2] : undefined,
        });
      }
    }
    return {
      xLabel: plan.series[0] || 'X',
      yLabel: plan.series[1] || 'Y',
      sizeLabel: plan.series[2] ?? '',
      items,
      invalid,
    };
  }
  return { xLabel: 'X', yLabel: 'Y', sizeLabel: '', items: [], invalid: false };
}

export function describeChart(
  result: ChartResultLike | null | undefined,
  mode = 'bar',
): ChartDescription {
  const p = prepareChart(result, mode);
  const isPositiveOnly =
    p.mode === 'pie' ||
    p.mode === 'donut' ||
    p.mode === 'funnel' ||
    p.mode === 'pareto' ||
    p.mode === 'treemap';
  const rowIndices = isPositiveOnly ? p.pie.map((x) => x.i) : p.points.map((_, i) => i);
  const seriesIndices = p.series.map((_, i) => i);
  let drawableCells = rowIndices.reduce(
    (n, i) => n + (p.values[i]?.filter((v): v is number => v !== null && Number.isFinite(v)).length ?? 0),
    0,
  );
  let unrepresentable = p.values.some((row) => row.some((v) => v !== null && Number.isNaN(v)));
  if (p.mode === 'xy_scatter') {
    const xy = resolveXYPoints(result, p);
    drawableCells = xy.items.length;
    unrepresentable = xy.invalid;
  } else if (p.mode === 'radar' && p.points.length < 2) {
    drawableCells = 0;
  }
  const missingCells = rowIndices.reduce(
    (n, i) => n + (p.values[i]?.filter((v) => v === null).length ?? 0),
    0,
  );
  const isFullRankPositive = p.mode === 'pareto' || p.mode === 'treemap';
  const plottedPositiveShare =
    isFullRankPositive &&
    p.positiveTotalWeight !== undefined &&
    p.positiveTotalWeight > 0 &&
    p.plottedPositiveWeight !== undefined
      ? Math.min(1, p.plottedPositiveWeight / p.positiveTotalWeight)
      : undefined;
  return {
    mode: p.mode,
    totalRows: p.allRows.length,
    totalSeries: p.allSeries.length,
    consideredRows: p.points.length,
    ...(isPositiveOnly ? { positiveRows: p.positive.length } : {}),
    ...(plottedPositiveShare !== undefined ? { plottedPositiveShare } : {}),
    ...(isFullRankPositive
      ? { denominatorScope: result?.truncated ? 'truncated_result_positive' : 'all_positive_in_result' }
      : {}),
    rowIndices,
    seriesIndices,
    drawableCells,
    missingCells,
    unrepresentable,
    positiveOnly: isPositiveOnly,
    negativeExcluded:
      isPositiveOnly &&
      p.values.some((row) => {
        const first = row[0];
        return first !== null && first !== undefined && first < 0;
      }),
    resultTruncated: Boolean(result?.truncated),
    firstTreeLevel: Boolean(result?.tree),
    percent: p.percent || p.mode === 'stacked100',
  };
}
