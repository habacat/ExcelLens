/**
 * Canvas/SVG chart renderer for pivot analysis, dashboards, and snapshot trends.
 * Axes use drawing approximations; data labels and tooltips use exact cells.
 */
import { joinClauses, labelPair, t as localize, withParen } from '../core/i18n.ts';
import type {
  AnalysisCell,
  AnalysisDisplayOptions,
  AnalysisResult,
  AnalysisResultRow,
  ComparedValue,
} from '../contracts/analysis.ts';
import { comparisonTitle } from './comparisons.ts';
import { formatAnalysisNumber, getAnalysisNumberOptions } from './numbers.ts';

export type ChartMode =
  | 'bar'
  | 'horizontal'
  | 'line'
  | 'area'
  | 'combo'
  | 'stacked'
  | 'stacked100'
  | 'waterfall'
  | 'funnel'
  | 'donut'
  | 'pie'
  | 'scatter'
  | 'xy_scatter'
  | 'radar'
  | 'heatmap';

export const CHART_MODES: readonly ChartMode[] = Object.freeze([
  'bar',
  'horizontal',
  'line',
  'area',
  'combo',
  'stacked',
  'stacked100',
  'waterfall',
  'funnel',
  'donut',
  'pie',
  'scatter',
  'xy_scatter',
  'radar',
  'heatmap',
]);

export function isChartMode(value: string): value is ChartMode {
  return (CHART_MODES as readonly string[]).includes(value);
}

export interface ChartTheme {
  readonly themed: boolean;
  readonly paper: string;
  readonly ink: string;
  readonly muted: string;
  readonly grid: string;
  readonly error: string;
}

export interface ChartReferenceLine {
  readonly mode: '' | 'mean' | 'median' | 'fixed';
  readonly value?: number | string;
  readonly label?: string;
}

export interface ChartRenderOptions {
  readonly showLabels?: boolean;
  readonly referenceLine?: ChartReferenceLine | null;
  readonly hiddenSeries?: ReadonlySet<number>;
  readonly highlightKey?: string;
  readonly onLegendToggle?: (seriesIndex: number) => void;
}

export interface ChartTextMetrics {
  readonly width: number;
}

export interface ChartDrawContext {
  fillStyle: string | CanvasGradient | CanvasPattern;
  strokeStyle: string | CanvasGradient | CanvasPattern;
  lineWidth: number;
  font: string;
  textAlign: CanvasTextAlign;
  beginPath(): void;
  moveTo(x: number, y: number): void;
  lineTo(x: number, y: number): void;
  closePath(): void;
  arc(
    x: number,
    y: number,
    radius: number,
    startAngle: number,
    endAngle: number,
    counterclockwise?: boolean,
  ): void;
  fill(): void;
  stroke(): void;
  fillRect(x: number, y: number, w: number, h: number): void;
  fillText(text: string, x: number, y: number, maxWidth?: number): void;
  measureText(text: string): ChartTextMetrics;
  save(): void;
  restore(): void;
  translate(x: number, y: number): void;
}

export interface ChartSecondarySeries {
  readonly label: string;
  readonly percent?: boolean;
  readonly cells: readonly (AnalysisCell | undefined)[];
}

export interface ChartXYPointCell {
  readonly x: AnalysisCell | undefined;
  readonly y: AnalysisCell | undefined;
  readonly size?: AnalysisCell | undefined;
}

export interface ChartXYPlot {
  readonly xLabel: string;
  readonly yLabel: string;
  readonly sizeLabel?: string;
  readonly points: readonly ChartXYPointCell[];
}

export interface ChartResultLike {
  readonly columnField?: string;
  readonly columnKeys: readonly string[];
  readonly rows: readonly Pick<AnalysisResultRow, 'keys' | 'values'>[];
  readonly truncated?: boolean;
  readonly tree?: AnalysisResult['tree'];
  readonly secondary?: ChartSecondarySeries;
  readonly xy?: ChartXYPlot;
}

export interface ChartPieSliceDatum {
  readonly v: number;
  readonly i: number;
}

export interface ChartPlan {
  readonly allRows: readonly Pick<AnalysisResultRow, 'keys' | 'values'>[];
  readonly allSeries: readonly string[];
  readonly points: readonly Pick<AnalysisResultRow, 'keys' | 'values'>[];
  readonly series: readonly string[];
  readonly values: readonly (readonly (number | null)[])[];
  readonly percent: boolean;
  readonly compared: boolean;
  readonly positive: readonly ChartPieSliceDatum[];
  readonly pie: readonly ChartPieSliceDatum[];
  readonly mode: ChartMode;
}

export interface ChartDescription {
  readonly mode: ChartMode;
  readonly totalRows: number;
  readonly totalSeries: number;
  readonly consideredRows: number;
  readonly rowIndices: readonly number[];
  readonly seriesIndices: readonly number[];
  readonly drawableCells: number;
  readonly missingCells: number;
  readonly unrepresentable: boolean;
  readonly positiveOnly: boolean;
  readonly negativeExcluded: boolean;
  readonly resultTruncated: boolean;
  readonly firstTreeLevel: boolean;
  readonly percent: boolean;
}

export type ChartHitBox =
  | {
      readonly pie?: false;
      readonly legend?: false;
      readonly x: number;
      readonly y: number;
      readonly w: number;
      readonly h: number;
      readonly row: number;
      readonly col: number;
      readonly tipText?: string;
    }
  | {
      readonly pie: true;
      readonly legend?: false;
      readonly cx: number;
      readonly cy: number;
      readonly r: number;
      readonly inner: number;
      readonly from: number;
      readonly to: number;
      readonly row: number;
      readonly col: number;
      readonly tipText?: string;
    }
  | {
      readonly pie?: false;
      readonly legend: true;
      readonly x: number;
      readonly y: number;
      readonly w: number;
      readonly h: number;
      readonly seriesIndex: number;
    };

export type ChartPaintResult =
  | {
      readonly status: 'empty' | 'range';
      readonly hit: readonly ChartHitBox[];
      readonly points: readonly Pick<AnalysisResultRow, 'keys' | 'values'>[];
      readonly series: readonly string[];
    }
  | {
      readonly status: 'ok';
      readonly hit: readonly ChartHitBox[];
      readonly points: readonly Pick<AnalysisResultRow, 'keys' | 'values'>[];
      readonly series: readonly string[];
      readonly label: (row: Pick<AnalysisResultRow, 'keys'>) => string;
      readonly seriesLabel: (key: string) => string;
      readonly plan: ChartPlan;
    };

export type ChartPickHandler = (keys: readonly string[], colKey: string) => void;

export interface ChartRenderSnapshot {
  readonly result: ChartResultLike | null;
  readonly mode: ChartMode;
  readonly onPick?: ChartPickHandler;
  readonly options?: ChartRenderOptions;
  readonly theme: ChartTheme;
  readonly numberSettings: AnalysisDisplayOptions;
  hoverFrame: number;
}

const PALETTE: readonly string[] = [
  '#287b78',
  '#709cbe',
  '#d19a59',
  '#8b82b7',
  '#66a58e',
  '#c67e7f',
  '#d2b66e',
  '#777fa5',
  '#7bb0bd',
  '#ac9c87',
];

const SECONDARY_COLOR = '#d19a59';
const POSITIVE_COLOR = '#287b78';
const NEGATIVE_COLOR = '#c67e7f';
const TOTAL_COLOR = '#4b6b84';
const REF_COLOR = '#c78535';

const rendered = new WeakMap<HTMLCanvasElement, ChartRenderSnapshot>();
let listenersBound = false;
let resizeFrame = 0;

function hexToRgba(hex: string, alpha: number): string {
  const clean = hex.replace('#', '');
  const full =
    clean.length === 3
      ? clean
          .split('')
          .map((c) => c + c)
          .join('')
      : clean;
  if (full.length !== 6) return `rgba(40,123,120,${alpha})`;
  const r = Number.parseInt(full.slice(0, 2), 16);
  const g = Number.parseInt(full.slice(2, 4), 16);
  const b = Number.parseInt(full.slice(4, 6), 16);
  return `rgba(${r},${g},${b},${alpha})`;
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
    mode === 'funnel';
  const limit =
    mode === 'horizontal'
      ? 24
      : mode === 'heatmap'
        ? 28
        : mode === 'waterfall'
          ? 20
          : mode === 'funnel' || mode === 'radar'
            ? 12
            : 60;
  const points = allRows.slice(0, limit);
  const series = allSeries.slice(0, single ? 1 : 12);
  const percent = points.some((row) =>
    row.values.some((cell) => cell.comparison?.percent === true),
  );
  const compared = points.some((row) => row.values.some((cell) => Boolean(cell.comparison)));
  const values: (number | null)[][] = points.map((row) =>
    series.map((_, j) => {
      const cell = row.values[j];
      const value = chartNumber(cell);
      return value === null ? null : cell?.comparison?.percent ? value * 100 : value;
    }),
  );
  const positive: ChartPieSliceDatum[] = [];
  for (let i = 0; i < points.length; i++) {
    const v = values[i]?.[0];
    if (v !== null && v !== undefined && v > 0) {
      positive.push({ v, i });
    }
  }
  const pie = positive.slice(0, mode === 'funnel' ? 12 : 16);
  return { allRows, allSeries, points, series, values, percent, compared, positive, pie, mode };
}

function resolveXYPoints(
  result: ChartResultLike | null | undefined,
  plan: ChartPlan,
): {
  readonly xLabel: string;
  readonly yLabel: string;
  readonly sizeLabel: string;
  readonly items: readonly {
    readonly row: number;
    readonly x: number;
    readonly y: number;
    readonly size: number | null;
    readonly xCell?: AnalysisCell;
    readonly yCell?: AnalysisCell;
    readonly sizeCell?: AnalysisCell;
  }[];
  readonly invalid: boolean;
} {
  const items: {
    readonly row: number;
    readonly x: number;
    readonly y: number;
    readonly size: number | null;
    readonly xCell?: AnalysisCell;
    readonly yCell?: AnalysisCell;
    readonly sizeCell?: AnalysisCell;
  }[] = [];
  let invalid = false;
  if (result?.xy) {
    const pts = result.xy.points.slice(0, plan.points.length);
    for (let i = 0; i < pts.length; i++) {
      const p = pts[i];
      if (!p) continue;
      const xv = chartNumber(p.x);
      const yv = chartNumber(p.y);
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
          x: p.x?.comparison?.percent ? xv * 100 : xv,
          y: p.y?.comparison?.percent ? yv * 100 : yv,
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
  const isPositiveOnly = p.mode === 'pie' || p.mode === 'donut' || p.mode === 'funnel';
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
    unrepresentable = unrepresentable || xy.invalid;
  } else if (p.mode === 'radar' && p.points.length < 2) {
    drawableCells = 0;
  }
  const missingCells = rowIndices.reduce(
    (n, i) => n + (p.values[i]?.filter((v) => v === null).length ?? 0),
    0,
  );
  return {
    mode: p.mode,
    totalRows: p.allRows.length,
    totalSeries: p.allSeries.length,
    consideredRows: p.points.length,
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

export function chartThemeFor(canvas: Element): ChartTheme {
  const style = getComputedStyle(canvas);
  const get = (key: string, fallback: string): string => style.getPropertyValue(key).trim() || fallback;
  return {
    themed: document.documentElement.hasAttribute('data-reading-preset'),
    paper: get('--surface', '#fff'),
    ink: get('--ink', '#2c4852'),
    muted: get('--muted', '#768a97'),
    grid: get('--line-soft', '#e8eef1'),
    error: get('--danger', '#b16f72'),
  };
}

function resolveRefValue(
  ref: ChartReferenceLine | null | undefined,
  samples: readonly number[],
): { readonly value: number; readonly label: string } | null {
  if (!ref?.mode) return null;
  if (ref.mode === 'fixed') {
    const n = typeof ref.value === 'number' ? ref.value : Number((ref.value ?? '').trim());
    if (!Number.isFinite(n)) return null;
    return { value: n, label: ref.label?.trim() || localize('ui.charts.refTarget') };
  }
  if (!samples.length) return null;
  if (ref.mode === 'mean') {
    const mean = samples.reduce((s, v) => s + v, 0) / samples.length;
    return { value: mean, label: ref.label?.trim() || localize('ui.charts.refMean') };
  }
  const sorted = [...samples].sort((a, b) => a - b);
  const mid = Math.floor(sorted.length / 2);
  const med =
    sorted.length % 2 === 1
      ? (sorted[mid] ?? 0)
      : ((sorted[mid - 1] ?? 0) + (sorted[mid] ?? 0)) / 2;
  return { value: med, label: ref.label?.trim() || localize('ui.charts.refMedian') };
}

export function paintChart(
  ctx: ChartDrawContext,
  w: number,
  h: number,
  result: ChartResultLike | null | undefined,
  mode = 'bar',
  theme: Partial<ChartTheme> = {},
  numberSettings: AnalysisDisplayOptions = getAnalysisNumberOptions(),
  options: ChartRenderOptions = {},
): ChartPaintResult {
  const themed = theme.themed ?? false;
  const paper = theme.paper ?? '#fff';
  const ink = theme.ink ?? '#2c4852';
  const muted = theme.muted ?? '#768a97';
  const grid = theme.grid ?? '#e8eef1';
  const errorColor = theme.error ?? '#b16f72';
  const showLabels = Boolean(options.showLabels);
  const hiddenSeries = options.hiddenSeries;
  const highlightKey = options.highlightKey ?? '';

  const plan = prepareChart(result, mode);
  ctx.fillStyle = paper;
  ctx.fillRect(0, 0, w, h);

  const fmt = (v: number): string => {
    if (!Number.isFinite(v)) return '—';
    const n = Math.abs(v);
    if (n !== 0 && n < 0.01) return v.toExponential(2);
    return formatAnalysisNumber(
      {
        exact: String(v),
        display: v.toLocaleString('en-US', { useGrouping: false, maximumFractionDigits: 2 }),
      },
      numberSettings,
    );
  };

  const { allRows, allSeries, points, series, values, percent, compared } = plan;
  if (!points.length) return { status: 'empty', hit: [], points, series };

  const unitFmt = (v: number): string => fmt(v) + (percent ? '%' : '');
  const hit: ChartHitBox[] = [];

  const text = (
    x: number,
    y: number,
    str: string,
    color = '#768a97',
    align: CanvasTextAlign = 'center',
    font = '11px "Segoe UI"',
    maxWidth?: number,
  ): void => {
    ctx.font = font;
    ctx.textAlign = align;
    ctx.fillStyle = themed
      ? color === '#2c4852'
        ? ink
        : color === '#b16f72'
          ? errorColor
          : color === '#fff' || color === '#ffffff'
            ? '#ffffff'
            : color === SECONDARY_COLOR || color === REF_COLOR
              ? color
              : muted
      : color;
    if (maxWidth !== undefined && maxWidth > 0) ctx.fillText(str, x, y, maxWidth);
    else ctx.fillText(str, x, y);
  };

  const line = (a: number, b: number, c: number, d: number, color = '#e8eef1', width = 1): void => {
    ctx.beginPath();
    ctx.moveTo(a, b);
    ctx.lineTo(c, d);
    ctx.strokeStyle = themed && color === '#e8eef1' ? grid : color;
    ctx.lineWidth = width;
    ctx.stroke();
  };

  const dashedLine = (
    x1: number,
    y1: number,
    x2: number,
    y2: number,
    strokeColor: string,
    dash = 5,
    gap = 4,
    width = 1.25,
  ): void => {
    const dx = x2 - x1;
    const dy = y2 - y1;
    const dist = Math.hypot(dx, dy);
    if (!Number.isFinite(dist) || dist < 1) return;
    const ux = dx / dist;
    const uy = dy / dist;
    ctx.beginPath();
    for (let d = 0; d < dist; d += dash + gap) {
      const end = Math.min(dist, d + dash);
      ctx.moveTo(x1 + ux * d, y1 + uy * d);
      ctx.lineTo(x1 + ux * end, y1 + uy * end);
    }
    ctx.strokeStyle = strokeColor;
    ctx.lineWidth = width;
    ctx.stroke();
  };

  const label = (row: Pick<AnalysisResultRow, 'keys'>): string =>
    row.keys.length
      ? row.keys.map((key) => (key === '' ? localize('ui.charts.blankValues') : key)).join(' / ')
      : localize('ui.charts.total');
  const seriesLabel = (key: string): string =>
    key === ''
      ? result?.columnField || allSeries.length > 1
        ? localize('ui.charts.blankColumns')
        : localize('ui.charts.summary')
      : key;
  const interactive = (
    x: number,
    y: number,
    rwidth: number,
    rheight: number,
    rowIndex: number,
    colIndex: number,
    tipText?: string,
  ): void => {
    hit.push({ x, y, w: rwidth, h: rheight, row: rowIndex, col: colIndex, ...(tipText ? { tipText } : {}) });
  };
  const color = (j: number): string => PALETTE[j % PALETTE.length] ?? '#287b78';
  const rowColor = (base: string, row: Pick<AnalysisResultRow, 'keys'>): string => {
    if (!highlightKey) return base;
    const key = row.keys[0] ?? '';
    return key === highlightKey ? base : hexToRgba(base, 0.28);
  };
  const visibleSeriesIndices = series
    .map((_, j) => j)
    .filter((j) => !hiddenSeries?.has(j));
  const activeSeriesIndices = visibleSeriesIndices.length ? visibleSeriesIndices : series.map((_, j) => j);

  const visibleSamples: number[] = [];
  for (const row of values) {
    for (const j of activeSeriesIndices) {
      const v = row[j];
      if (v !== null && v !== undefined && Number.isFinite(v)) visibleSamples.push(v);
    }
  }
  const refLine = resolveRefValue(options.referenceLine, visibleSamples);

  const vRange = (includeSeries: readonly number[] = activeSeriesIndices): { readonly low: number; readonly high: number } => {
    let low = 0;
    let high = 0;
    for (const row of values) {
      if (plan.mode === 'stacked' && includeSeries.length > 1) {
        let positive = 0;
        let negative = 0;
        for (const j of includeSeries) {
          const v = row[j];
          if (v !== null && v !== undefined && Number.isFinite(v)) {
            if (v >= 0) positive += v;
            else negative += v;
          }
        }
        low = Math.min(low, negative);
        high = Math.max(high, positive);
      } else {
        for (const j of includeSeries) {
          const v = row[j];
          if (v !== null && v !== undefined && Number.isFinite(v)) {
            low = Math.min(low, v);
            high = Math.max(high, v);
          }
        }
      }
    }
    if (refLine && plan.mode !== 'stacked100' && plan.mode !== 'waterfall') {
      low = Math.min(low, refLine.value);
      high = Math.max(high, refLine.value);
    }
    if (high === low) high = low + 1;
    const gap = (high - low) * 0.08;
    return { low: low === 0 ? 0 : low - gap, high: high === 0 ? 0 : high + gap };
  };

  const range = vRange();
  if (
    plan.mode !== 'xy_scatter' &&
    (values.some((row) => row.some((v) => v !== null && Number.isNaN(v))) ||
      !Number.isFinite(range.high - range.low) ||
      range.high === range.low)
  ) {
    text(w / 2, h / 2, localize('ui.charts.valueExceedsChartRangeView'), '#b16f72');
    return { status: 'range', hit: [], points, series };
  }

  // Dynamic left margin based on widest tick label while maintaining >= 62px minimum
  const measureLeftMargin = (lo: number, hi: number, formatter: (v: number) => string): number => {
    ctx.font = '11px "Segoe UI"';
    let maxW = 0;
    for (let i = 0; i <= 4; i++) {
      const vv = lo + ((hi - lo) * i) / 4;
      const tw = ctx.measureText(formatter(vv)).width;
      if (tw > maxW) maxW = tw;
    }
    return Math.max(62, Math.min(112, Math.ceil(maxW) + 18));
  };

  const hasLegendTop =
    series.length > 1 &&
    plan.mode !== 'donut' &&
    plan.mode !== 'pie' &&
    plan.mode !== 'funnel' &&
    plan.mode !== 'waterfall' &&
    plan.mode !== 'horizontal' &&
    plan.mode !== 'heatmap' &&
    plan.mode !== 'xy_scatter';
  const topPad = hasLegendTop ? (series.length > 4 ? 40 : 28) : 22;
  const leftPad = 62;
  const rightPad = plan.mode === 'combo' ? 62 : 21;
  const plot = { left: leftPad, right: w - rightPad, top: topPad, bottom: h - 49 };
  const pw = Math.max(10, plot.right - plot.left);
  const ph = Math.max(10, plot.bottom - plot.top);

  const drawRefLineHorizontal = (
    projectY: (v: number) => number,
    formatter: (v: number) => string,
  ): void => {
    if (!refLine) return;
    const ry = projectY(refLine.value);
    if (!Number.isFinite(ry) || ry < plot.top - 4 || ry > plot.bottom + 4) return;
    dashedLine(plot.left, ry, plot.right, ry, REF_COLOR, 5, 4, 1.3);
    const badge = `${refLine.label} ${formatter(refLine.value)}`;
    const by = Math.max(plot.top + 11, ry - 4);
    ctx.font = '10px "Segoe UI"';
    const bw = Math.min(plot.right - plot.left - 8, ctx.measureText(badge).width + 10);
    ctx.fillStyle = paper;
    ctx.fillRect(plot.right - bw, by - 10, bw, 13);
    text(plot.right - 4, by, badge, REF_COLOR, 'right', '10px "Segoe UI"');
  };

  const drawLegend = (
    labels: readonly { readonly text: string; readonly color: string; readonly index: number; readonly hidden?: boolean }[],
  ): void => {
    const items = labels.slice(0, 8);
    let cursorX = plot.left;
    let cursorY = 12;
    ctx.font = '10px "Segoe UI"';
    for (const item of items) {
      const short = item.text.slice(0, 14);
      const itemW = Math.min(130, ctx.measureText(short).width + 20);
      if (cursorX + itemW > w - 12 && cursorX > plot.left) {
        cursorX = plot.left;
        cursorY += 15;
      }
      ctx.fillStyle = item.hidden ? hexToRgba(item.color, 0.25) : item.color;
      ctx.fillRect(cursorX, cursorY - 7, 8, 8);
      text(
        cursorX + 12,
        cursorY,
        short,
        item.hidden ? '#a9b5be' : '#758997',
        'left',
        '10px "Segoe UI"',
      );
      if (item.index >= 0) {
        hit.push({ legend: true, x: cursorX - 2, y: cursorY - 10, w: itemW, h: 14, seriesIndex: item.index });
      }
      cursorX += itemW + 8;
    }
  };

  let scope =
    points.length < allRows.length || series.length < allSeries.length
      ? localize('ui.charts.displayCategoriesSeries', {
          count: points.length,
          count2: allRows.length,
          count3: series.length,
          count4: allSeries.length,
        })
      : '';
  if (result?.truncated) {
    scope = joinClauses([scope, localize('ui.charts.categoriesHaveCapturedCompleteSummary', { detail: '' })]);
  }

  if (plan.mode === 'donut' || plan.mode === 'pie') {
    const positive = plan.positive;
    const data = plan.pie;
    const total = data.reduce((s, x) => s + x.v, 0);
    const cx = w * 0.42;
    const cy = h * 0.49;
    const r = Math.min(w * 0.26, h * 0.38);
    const inner = plan.mode === 'donut' ? r * 0.59 : 0;
    if (!Number.isFinite(total)) {
      text(w / 2, h / 2, localize('ui.charts.valueExceedsChartRangeView'), '#b16f72');
      return { status: 'range', hit: [], points, series };
    }
    let angle = -Math.PI / 2;
    for (let j = 0; j < data.length; j++) {
      const obj = data[j];
      if (!obj) continue;
      const point = points[obj.i];
      const end = angle + (obj.v / total) * 2 * Math.PI;
      ctx.beginPath();
      ctx.moveTo(cx + Math.cos(angle) * inner, cy + Math.sin(angle) * inner);
      ctx.arc(cx, cy, r, angle, end);
      if (inner > 0) ctx.arc(cx, cy, inner, end, angle, true);
      else ctx.lineTo(cx, cy);
      ctx.closePath();
      ctx.fillStyle = point ? rowColor(color(j), point) : color(j);
      ctx.fill();
      hit.push({ pie: true, cx, cy, r, inner, from: angle, to: end, row: obj.i, col: 0 });
      if (showLabels && end - angle > 0.24 && total > 0) {
        const midAngle = (angle + end) / 2;
        const lr = inner > 0 ? (r + inner) / 2 : r * 0.66;
        const pct = `${((obj.v / total) * 100).toFixed(1)}%`;
        text(cx + Math.cos(midAngle) * lr, cy + Math.sin(midAngle) * lr + 3, pct, '#fff', 'center', '10px "Segoe UI"');
      }
      angle = end;
    }
    if (inner > 0) {
      text(cx, cy - 3, unitFmt(total), '#2c4852', 'center', 'bold 20px "Segoe UI"', inner * 1.7);
      text(cx, cy + 14, compared ? localize('ui.charts.sumValuesPlotted') : localize('ui.charts.totalPlotted'), '#a1adb6');
    }
    data.slice(0, 9).forEach((obj, j) => {
      const point = points[obj.i];
      if (!point) return;
      ctx.fillStyle = color(j);
      ctx.fillRect(w * 0.76, 35 + j * 28, 9, 9);
      text(w * 0.76 + 15, 43 + j * 28, label(point).slice(0, 17), '#516675', 'left');
    });
    if (!data.length) text(w / 2, h / 2, localize('ui.charts.currentCategoryNoValidPositive'), '#a9b5be');
    if (positive.length > data.length || allRows.length > points.length) {
      scope =
        localize('ui.charts.plotPositiveValueCategoriesTotal', { count: data.length, count2: allRows.length }) +
        (allSeries.length > 1 ? ` ${localize('ui.charts.series')}` : '') +
        (result?.truncated ? localize('ui.charts.categoriesHaveCaptured') : '');
    }
    if (
      points.some((_, i) => {
        const first = values[i]?.[0];
        return first !== null && first !== undefined && first < 0;
      })
    ) {
      text(w * 0.49, h - 27, localize('ui.charts.negativeNumbersPieChartOnly'), '#b16f72');
    }
  } else if (plan.mode === 'funnel') {
    const data = plan.pie;
    if (!data.length) {
      text(w / 2, h / 2, localize('ui.charts.funnelNeedPositive'), '#a9b5be');
      return { status: 'ok', hit, points, series, label, seriesLabel, plan };
    }
    const maxV = Math.max(...data.map((d) => d.v)) || 1;
    const firstV = data[0]?.v || 1;
    const stageH = Math.min(44, (h - 48) / Math.max(1, data.length));
    const topY = Math.max(18, (h - stageH * data.length - 16) / 2);
    const centerX = w * 0.48;
    const maxFunnelW = Math.max(80, w * 0.48);
    for (let k = 0; k < data.length; k++) {
      const cur = data[k];
      if (!cur) continue;
      const next = data[k + 1];
      const topW = Math.max(maxFunnelW * 0.18, (cur.v / maxV) * maxFunnelW);
      const botW = next ? Math.max(maxFunnelW * 0.18, (next.v / maxV) * maxFunnelW) : topW * 0.82;
      const y0 = topY + k * stageH + 1;
      const y1 = topY + (k + 1) * stageH - 2;
      const point = points[cur.i];
      if (!point) continue;
      ctx.beginPath();
      ctx.moveTo(centerX - topW / 2, y0);
      ctx.lineTo(centerX + topW / 2, y0);
      ctx.lineTo(centerX + botW / 2, y1);
      ctx.lineTo(centerX - botW / 2, y1);
      ctx.closePath();
      ctx.fillStyle = rowColor(color(k), point);
      ctx.fill();
      const totalRate = `${((cur.v / firstV) * 100).toFixed(1)}%`;
      const prev = data[k - 1];
      const stepRate = prev && prev.v > 0 ? `${((cur.v / prev.v) * 100).toFixed(1)}%` : '100.0%';
      const valDisplay = formatAnalysisNumber(point.values[0], numberSettings);
      const tipText = `${label(point)} · ${valDisplay} (${totalRate})`;
      interactive(centerX - Math.max(topW, botW) / 2, y0, Math.max(topW, botW), y1 - y0, cur.i, 0, tipText);
      // Left stage label
      text(centerX - maxFunnelW / 2 - 10, (y0 + y1) / 2 + 4, label(point).slice(0, 14), '#516675', 'right', '11px "Segoe UI"');
      // Center value
      text(centerX, (y0 + y1) / 2 + 4, valDisplay, '#fff', 'center', 'bold 11px "Segoe UI"', Math.min(topW, botW) - 8);
      // Right conversion rate
      const rateText = k === 0 ? '100%' : `${totalRate} · ${stepRate}`;
      text(centerX + maxFunnelW / 2 + 10, (y0 + y1) / 2 + 4, rateText, '#768a97', 'left', '10px "Segoe UI"');
    }
  } else if (plan.mode === 'waterfall') {
    const steps: {
      readonly rowIdx: number;
      readonly start: number;
      readonly end: number;
      readonly delta: number;
      readonly isTotal: boolean;
      readonly title: string;
    }[] = [];
    let running = 0;
    for (let i = 0; i < points.length; i++) {
      const v = values[i]?.[0];
      if (v === null || v === undefined || !Number.isFinite(v)) continue;
      const start = steps.length === 0 ? 0 : running;
      const end = start + v;
      running = end;
      const pt = points[i];
      steps.push({ rowIdx: i, start, end, delta: v, isTotal: false, title: pt ? label(pt) : '' });
    }
    if (steps.length >= 2) {
      steps.push({
        rowIdx: -1,
        start: 0,
        end: running,
        delta: running,
        isTotal: true,
        title: localize('ui.charts.waterfallTotal'),
      });
    }
    if (!steps.length) return { status: 'empty', hit: [], points, series };
    let lo = 0;
    let hi = 0;
    for (const s of steps) {
      lo = Math.min(lo, s.start, s.end);
      hi = Math.max(hi, s.start, s.end);
    }
    if (refLine) {
      lo = Math.min(lo, refLine.value);
      hi = Math.max(hi, refLine.value);
    }
    if (hi === lo) hi = lo + 1;
    const gap = (hi - lo) * 0.1;
    const wfLow = lo === 0 ? 0 : lo - gap;
    const wfHigh = hi === 0 ? 0 : hi + gap;
    const wfLeft = measureLeftMargin(wfLow, wfHigh, unitFmt);
    const wfRight = w - 21;
    const wfW = Math.max(10, wfRight - wfLeft);
    const project = (v: number): number => plot.bottom - ((v - wfLow) / (wfHigh - wfLow)) * ph;
    for (let i = 0; i <= 4; i++) {
      const vv = wfLow + ((wfHigh - wfLow) * i) / 4;
      const y = project(vv);
      line(wfLeft, y, wfRight, y);
      text(wfLeft - 8, y + 3, unitFmt(vv), '#92a0ac', 'right', '11px "Segoe UI"', wfLeft - 12);
    }
    const slot = wfW / steps.length;
    const bw = Math.max(6, slot * 0.62);
    const stepStride = Math.max(1, Math.ceil(steps.length / 10));
    steps.forEach((s, idx) => {
      const x = wfLeft + (idx + 0.5) * slot - bw / 2;
      const y0 = project(s.start);
      const y1 = project(s.end);
      const top = Math.min(y0, y1);
      const bh = Math.max(2, Math.abs(y1 - y0));
      const baseColor = s.isTotal ? TOTAL_COLOR : idx === 0 ? PALETTE[1] ?? '#709cbe' : s.delta >= 0 ? POSITIVE_COLOR : NEGATIVE_COLOR;
      const pt = s.rowIdx >= 0 ? points[s.rowIdx] : undefined;
      ctx.fillStyle = pt ? rowColor(baseColor, pt) : baseColor;
      ctx.fillRect(x, top, bw, bh);
      if (idx + 1 < steps.length) {
        const nextX = wfLeft + (idx + 1.5) * slot - bw / 2;
        dashedLine(x + bw, y1, nextX, y1, themed ? muted : '#b0bec8', 3, 3, 1);
      }
      if (idx % stepStride === 0 || s.isTotal) {
        text(x + bw / 2, h - 21, s.title.slice(0, 10), '#82939f');
      }
      if (showLabels || steps.length <= 10) {
        const sign = !s.isTotal && idx > 0 && s.delta > 0 ? '+' : '';
        text(
          x + bw / 2,
          s.delta >= 0 ? top - 5 : top + bh + 11,
          `${sign}${unitFmt(s.delta)}`,
          '#516675',
          'center',
          '10px "Segoe UI"',
          slot * 1.1,
        );
      }
      if (s.rowIdx >= 0) {
        interactive(x, top, bw, Math.max(4, bh), s.rowIdx, 0);
      }
    });
    drawRefLineHorizontal(project, unitFmt);
  } else if (plan.mode === 'xy_scatter') {
    const xy = resolveXYPoints(result, plan);
    if (xy.invalid) {
      text(w / 2, h / 2, localize('ui.charts.valueExceedsChartRangeView'), '#b16f72');
      return { status: 'range', hit: [], points, series };
    }
    if (!xy.items.length) {
      text(w / 2, h / 2, localize('ui.charts.xyNeedTwoMeasures'), '#a9b5be');
      return { status: 'ok', hit, points, series, label, seriesLabel, plan };
    }
    let minX = xy.items[0]?.x ?? 0;
    let maxX = minX;
    let minY = xy.items[0]?.y ?? 0;
    let maxY = minY;
    let maxS = 0;
    for (const pt of xy.items) {
      minX = Math.min(minX, pt.x);
      maxX = Math.max(maxX, pt.x);
      minY = Math.min(minY, pt.y);
      maxY = Math.max(maxY, pt.y);
      if (pt.size !== null) maxS = Math.max(maxS, pt.size);
    }
    if (maxX === minX) {
      minX -= 1;
      maxX += 1;
    }
    if (maxY === minY) {
      minY -= 1;
      maxY += 1;
    }
    const padX = (maxX - minX) * 0.1;
    const padY = (maxY - minY) * 0.1;
    const xLo = minX - padX;
    const xHi = maxX + padX;
    const yLo = minY - padY;
    const yHi = maxY + padY;
    const xyLeft = measureLeftMargin(yLo, yHi, fmt);
    const xyPlot = { left: xyLeft, right: w - 24, top: 24, bottom: h - 46 };
    const xpw = Math.max(10, xyPlot.right - xyPlot.left);
    const yph = Math.max(10, xyPlot.bottom - xyPlot.top);
    const px = (v: number): number => xyPlot.left + ((v - xLo) / (xHi - xLo)) * xpw;
    const py = (v: number): number => xyPlot.bottom - ((v - yLo) / (yHi - yLo)) * yph;

    for (let i = 0; i <= 4; i++) {
      const yv = yLo + ((yHi - yLo) * i) / 4;
      const yy = py(yv);
      line(xyPlot.left, yy, xyPlot.right, yy);
      text(xyPlot.left - 8, yy + 3, fmt(yv), '#92a0ac', 'right', '11px "Segoe UI"', xyPlot.left - 12);
      const xv = xLo + ((xHi - xLo) * i) / 4;
      const xx = px(xv);
      line(xx, xyPlot.top, xx, xyPlot.bottom);
      text(xx, xyPlot.bottom + 15, fmt(xv), '#82939f', 'center', '10px "Segoe UI"');
    }
    // Axis names
    text((xyPlot.left + xyPlot.right) / 2, h - 6, xy.xLabel.slice(0, 28), '#516675', 'center', '10px "Segoe UI"');
    text(xyPlot.left, 13, xy.yLabel.slice(0, 28), '#516675', 'left', '10px "Segoe UI"');

    // OLS linear trendline when >= 3 points with non-zero X variance
    if (xy.items.length >= 3) {
      const n = xy.items.length;
      const meanX = xy.items.reduce((s, p) => s + p.x, 0) / n;
      const meanY = xy.items.reduce((s, p) => s + p.y, 0) / n;
      let sxx = 0;
      let syy = 0;
      let sxy = 0;
      for (const p of xy.items) {
        const dx = p.x - meanX;
        const dy = p.y - meanY;
        sxx += dx * dx;
        syy += dy * dy;
        sxy += dx * dy;
      }
      if (sxx > 0) {
        const slope = sxy / sxx;
        const intercept = meanY - slope * meanX;
        const yAtLo = Math.max(yLo, Math.min(yHi, slope * xLo + intercept));
        const yAtHi = Math.max(yLo, Math.min(yHi, slope * xHi + intercept));
        dashedLine(px(xLo), py(yAtLo), px(xHi), py(yAtHi), REF_COLOR, 5, 4, 1.4);
        if (syy > 0) {
          const r2 = Math.min(1, Math.max(0, (sxy * sxy) / (sxx * syy)));
          text(xyPlot.right, 13, localize('ui.charts.trendR2', { value: r2.toFixed(3) }), REF_COLOR, 'right', '10px "Segoe UI"');
        }
      }
    }

    for (let idx = 0; idx < xy.items.length; idx++) {
      const pt = xy.items[idx];
      if (!pt) continue;
      const row = points[pt.row];
      if (!row) continue;
      const cx = px(pt.x);
      const cy = py(pt.y);
      const rad = pt.size !== null && maxS > 0 ? 4 + Math.sqrt(pt.size / maxS) * 14 : 5;
      const base = color(idx % 6);
      ctx.beginPath();
      ctx.arc(cx, cy, rad, 0, Math.PI * 2);
      ctx.fillStyle = hexToRgba(base, highlightKey && (row.keys[0] ?? '') !== highlightKey ? 0.2 : 0.68);
      ctx.fill();
      ctx.strokeStyle = base;
      ctx.lineWidth = 1.4;
      ctx.stroke();
      const xStr = pt.xCell ? formatAnalysisNumber(pt.xCell, numberSettings) : fmt(pt.x);
      const yStr = pt.yCell ? formatAnalysisNumber(pt.yCell, numberSettings) : fmt(pt.y);
      const sizeStr = pt.sizeCell && xy.sizeLabel ? ` · ${xy.sizeLabel}: ${formatAnalysisNumber(pt.sizeCell, numberSettings)}` : '';
      const tipText = `${label(row)} · ${xy.xLabel}: ${xStr} · ${xy.yLabel}: ${yStr}${sizeStr}`;
      interactive(cx - rad - 3, cy - rad - 3, (rad + 3) * 2, (rad + 3) * 2, pt.row, 0, tipText);
      if (showLabels && xy.items.length <= 24) {
        text(cx, cy - rad - 4, label(row).slice(0, 10), '#516675', 'center', '10px "Segoe UI"');
      }
    }
  } else if (plan.mode === 'radar') {
    if (points.length < 2) {
      text(w / 2, h / 2, localize('ui.charts.radarNeedThreeCategories'), '#a9b5be');
      return { status: 'ok', hit, points, series, label, seriesLabel, plan };
    }
    const n = points.length;
    const cx = w * 0.5;
    const cy = h * 0.53;
    const radius = Math.max(36, Math.min(w * 0.34, h * 0.34));
    let maxVal = 0;
    for (const row of values) {
      for (const j of activeSeriesIndices) {
        const v = row[j];
        if (v !== null && v !== undefined && Number.isFinite(v)) {
          maxVal = Math.max(maxVal, Math.abs(v));
        }
      }
    }
    if (maxVal === 0) maxVal = 1;
    const vertex = (idx: number, scale: number): readonly [number, number] => {
      const a = -Math.PI / 2 + (idx / n) * Math.PI * 2;
      return [cx + Math.cos(a) * radius * scale, cy + Math.sin(a) * radius * scale];
    };
    // Concentric rings
    for (let ring = 1; ring <= 4; ring++) {
      const scale = ring / 4;
      ctx.beginPath();
      for (let i = 0; i < n; i++) {
        const [vx, vy] = vertex(i, scale);
        if (i === 0) ctx.moveTo(vx, vy);
        else ctx.lineTo(vx, vy);
      }
      ctx.closePath();
      ctx.strokeStyle = themed ? grid : '#e2eaef';
      ctx.lineWidth = 1;
      ctx.stroke();
      text(cx + 4, cy - radius * scale + 3, unitFmt(maxVal * scale), '#92a0ac', 'left', '9px "Segoe UI"');
    }
    // Spokes and axis labels
    for (let i = 0; i < n; i++) {
      const [vx, vy] = vertex(i, 1);
      line(cx, cy, vx, vy);
      const [lx, ly] = vertex(i, 1.18);
      const align: CanvasTextAlign =
        Math.abs(lx - cx) < 12 ? 'center' : lx > cx ? 'left' : 'right';
      const pt = points[i];
      if (pt) text(lx, ly + 3, label(pt).slice(0, 12), '#516675', align, '10px "Segoe UI"');
    }
    // Series polygons
    for (const j of activeSeriesIndices) {
      const col = color(j);
      ctx.beginPath();
      let started = false;
      for (let i = 0; i < n; i++) {
        const v = values[i]?.[j];
        const norm = v !== null && v !== undefined && Number.isFinite(v) ? Math.max(0, v / maxVal) : 0;
        const [vx, vy] = vertex(i, norm);
        if (!started) {
          ctx.moveTo(vx, vy);
          started = true;
        } else {
          ctx.lineTo(vx, vy);
        }
      }
      ctx.closePath();
      ctx.fillStyle = hexToRgba(col, 0.16);
      ctx.fill();
      ctx.strokeStyle = col;
      ctx.lineWidth = 2;
      ctx.stroke();
      for (let i = 0; i < n; i++) {
        const v = values[i]?.[j];
        if (v === null || v === undefined || !Number.isFinite(v)) continue;
        const [vx, vy] = vertex(i, Math.max(0, v / maxVal));
        ctx.beginPath();
        ctx.arc(vx, vy, 3, 0, Math.PI * 2);
        ctx.fillStyle = col;
        ctx.fill();
        interactive(vx - 7, vy - 7, 14, 14, i, j);
      }
    }
    if (series.length > 1) {
      drawLegend(
        series.map((s, j) => ({
          text: seriesLabel(s),
          color: color(j),
          index: j,
          hidden: hiddenSeries?.has(j),
        })),
      );
    }
  } else if (plan.mode === 'heatmap' && series.length > 1) {
    const rows = Math.min(points.length, 28);
    const cols = series.length;
    const cellW = pw / cols;
    const cellH = ph / rows;
    const finiteAbs = values
      .flat()
      .filter((v): v is number => v !== null && Number.isFinite(v))
      .map(Math.abs);
    const max = Math.max(0, ...finiteAbs) || 1;
    points.slice(0, rows).forEach((row, i) => {
      text(
        plot.left - 9,
        plot.top + (i + 0.65) * cellH,
        label(row).slice(0, 9),
        '#758591',
        'right',
        '10px "Segoe UI"',
      );
      series.forEach((_, j) => {
        const v = values[i]?.[j];
        if (v === null || v === undefined) return;
        const alpha = Math.max(0.07, Math.min(0.94, Math.abs(v) / max));
        ctx.fillStyle = v < 0 ? `rgba(194,95,94,${alpha})` : `rgba(35,128,124,${alpha})`;
        ctx.fillRect(
          plot.left + j * cellW + 1,
          plot.top + i * cellH + 1,
          Math.max(1, cellW - 2),
          Math.max(1, cellH - 2),
        );
        if (showLabels && cellW > 36 && cellH > 16) {
          text(
            plot.left + (j + 0.5) * cellW,
            plot.top + (i + 0.62) * cellH,
            formatAnalysisNumber(row.values[j], numberSettings),
            alpha > 0.55 ? '#fff' : '#2c4852',
            'center',
            '10px "Segoe UI"',
            cellW - 6,
          );
        }
        interactive(plot.left + j * cellW, plot.top + i * cellH, cellW, cellH, i, j);
      });
    });
    series.forEach((s, j) => text(plot.left + (j + 0.5) * cellW, h - 20, seriesLabel(s).slice(0, 9)));
  } else if (plan.mode === 'horizontal') {
    const count = points.length;
    const rowH = ph / Math.max(1, count);
    const left = plot.left + 45;
    const usable = Math.max(35, plot.right - left - 25);
    const project = (v: number): number => left + ((v - range.low) / (range.high - range.low)) * usable;
    points.slice(0, count).forEach((row, i) => {
      text(
        left - 9,
        plot.top + (i + 0.65) * rowH,
        label(row).slice(0, 13),
        '#758591',
        'right',
        '10px "Segoe UI"',
      );
      const y = plot.top + (i + 0.24) * rowH;
      const val = values[i]?.[0];
      if (val === null || val === undefined) return;
      const x0 = project(0);
      const x1 = project(val);
      const start = Math.min(x0, x1);
      const bar = Math.abs(x1 - x0);
      ctx.fillStyle = rowColor(val < 0 ? '#c67e7f' : color(i % 4), row);
      ctx.fillRect(start, y, bar, Math.max(2, rowH * 0.55));
      interactive(start, y, Math.max(5, bar), Math.max(4, rowH * 0.55), i, 0);
      if (w > 500 || showLabels) {
        text(
          x1 + (val < 0 ? -5 : 5),
          y + rowH * 0.44,
          formatAnalysisNumber(row.values[0], numberSettings),
          '#667985',
          val < 0 ? 'right' : 'left',
          '10px "Segoe UI"',
          Math.max(25, val < 0 ? x1 - 10 : w - x1 - 10),
        );
      }
    });
    if (refLine) {
      const rx = project(refLine.value);
      if (Number.isFinite(rx) && rx >= left && rx <= plot.right) {
        dashedLine(rx, plot.top, rx, plot.bottom, REF_COLOR, 5, 4, 1.3);
        text(rx + 4, plot.top + 10, `${refLine.label} ${unitFmt(refLine.value)}`, REF_COLOR, 'left', '10px "Segoe UI"');
      }
    }
  } else if (plan.mode === 'combo') {
    // Dual-axis combo: primary series as bars (left Y), secondary metric OR last column series as line (right Y)
    const hasSecondaryMetric = Boolean(result?.secondary && result.secondary.cells.length > 0);
    const barSeries = hasSecondaryMetric
      ? activeSeriesIndices
      : series.length > 1
        ? activeSeriesIndices.filter((j) => j < series.length - 1)
        : activeSeriesIndices;
    const lineSeriesIdx = !hasSecondaryMetric && series.length > 1 ? series.length - 1 : -1;
    const leftRange = vRange(barSeries.length ? barSeries : [0]);
    const projectLeft = (v: number): number =>
      plot.bottom - ((v - leftRange.low) / (leftRange.high - leftRange.low)) * ph;
    const zeroLeft = projectLeft(0);

    // Collect right-axis values
    const rightPercent = hasSecondaryMetric ? Boolean(result?.secondary?.percent) : percent;
    const rightVals: (number | null)[] = points.map((_, i) => {
      if (hasSecondaryMetric) {
        const cell = result?.secondary?.cells[i];
        const v = chartNumber(cell);
        return v === null ? null : cell?.comparison?.percent || rightPercent ? v * 100 : v;
      }
      return lineSeriesIdx >= 0 ? (values[i]?.[lineSeriesIdx] ?? null) : (values[i]?.[0] ?? null);
    });
    let rLo = 0;
    let rHi = 0;
    for (const v of rightVals) {
      if (v !== null && Number.isFinite(v)) {
        rLo = Math.min(rLo, v);
        rHi = Math.max(rHi, v);
      }
    }
    if (rHi === rLo) rHi = rLo + 1;
    const rGap = (rHi - rLo) * 0.1;
    const rightLow = rLo === 0 ? 0 : rLo - rGap;
    const rightHigh = rHi === 0 ? 0 : rHi + rGap;
    const projectRight = (v: number): number =>
      plot.bottom - ((v - rightLow) / (rightHigh - rightLow)) * ph;
    const rightFmt = (v: number): string => fmt(v) + (rightPercent ? '%' : '');

    for (let i = 0; i <= 4; i++) {
      const lv = leftRange.low + ((leftRange.high - leftRange.low) * i) / 4;
      const y = projectLeft(lv);
      line(plot.left, y, plot.right, y);
      text(plot.left - 8, y + 3, unitFmt(lv), '#92a0ac', 'right', '11px "Segoe UI"', plot.left - 12);
      const rv = rightLow + ((rightHigh - rightLow) * i) / 4;
      text(plot.right + 8, y + 3, rightFmt(rv), SECONDARY_COLOR, 'left', '11px "Segoe UI"', rightPad - 10);
    }

    const count = points.length;
    const slot = pw / count;
    const step = Math.max(1, Math.ceil(count / 11));
    points.forEach((row, i) => {
      if (i % step === 0) text(plot.left + (i + 0.5) * slot, h - 21, label(row).slice(0, 11), '#82939f');
    });

    // Draw primary bars
    const activeBars = barSeries.length ? barSeries : [0];
    points.forEach((row, i) => {
      activeBars.forEach((j, pos) => {
        const val = values[i]?.[j];
        if (val === null || val === undefined) return;
        const bw = (slot * 0.68) / activeBars.length;
        const x = plot.left + (i + 0.16) * slot + pos * bw;
        const y = projectLeft(val);
        const barTop = Math.min(y, zeroLeft);
        const barH = Math.max(1, Math.abs(zeroLeft - y));
        ctx.fillStyle = rowColor(color(j), row);
        ctx.fillRect(x, barTop, Math.max(2, bw - 1), barH);
        interactive(x, barTop, Math.max(2, bw), Math.max(4, barH), i, j);
        if (showLabels && count <= 16) {
          const valStr = formatAnalysisNumber(row.values[j], numberSettings);
          if (barH >= 24 && bw >= 26) {
            text(x + bw / 2, barTop + 14, valStr, '#ffffff', 'center', 'bold 9px "Segoe UI"', bw - 4);
          } else {
            text(x + bw / 2, barTop - 4, valStr, '#516675', 'center', '9px "Segoe UI"', slot);
          }
        }
      });
    });

    // Draw secondary line
    ctx.beginPath();
    let penDown = false;
    rightVals.forEach((v, i) => {
      if (v === null || !Number.isFinite(v)) {
        penDown = false;
        return;
      }
      const x = plot.left + (i + 0.5) * slot;
      const y = projectRight(v);
      if (!penDown) {
        ctx.moveTo(x, y);
        penDown = true;
      } else {
        ctx.lineTo(x, y);
      }
    });
    ctx.strokeStyle = SECONDARY_COLOR;
    ctx.lineWidth = 2.2;
    ctx.stroke();

    rightVals.forEach((v, i) => {
      if (v === null || !Number.isFinite(v)) return;
      const x = plot.left + (i + 0.5) * slot;
      const y = projectRight(v);
      ctx.beginPath();
      ctx.arc(x, y, 3.5, 0, Math.PI * 2);
      ctx.fillStyle = SECONDARY_COLOR;
      ctx.fill();
      const row = points[i];
      if (row) {
        const secCell = hasSecondaryMetric ? result?.secondary?.cells[i] : row.values[Math.max(0, lineSeriesIdx)];
        const secName = hasSecondaryMetric
          ? (result?.secondary?.label ?? '')
          : seriesLabel(series[Math.max(0, lineSeriesIdx)] ?? '');
        const tipText = `${label(row)} · ${labelPair(secName, formatAnalysisNumber(secCell, numberSettings))}`;
        interactive(x - 8, y - 8, 16, 16, i, Math.max(0, lineSeriesIdx), tipText);
        if (showLabels && count <= 16) {
          const lblStr = formatAnalysisNumber(secCell, numberSettings);
          const ly = y < plot.top + 18 ? y + 14 : y - 8;
          ctx.font = 'bold 9px "Segoe UI"';
          const tw = Math.min(slot * 1.15, ctx.measureText(lblStr).width + 6);
          ctx.fillStyle = paper;
          ctx.fillRect(x - tw / 2, ly - 9, tw, 12);
          text(x, ly, lblStr, SECONDARY_COLOR, 'center', 'bold 9px "Segoe UI"', slot * 1.1);
        }
      }
    });

    drawRefLineHorizontal(projectLeft, unitFmt);
    const legendItems = [
      ...activeBars.map((j) => ({ text: seriesLabel(series[j] ?? ''), color: color(j), index: j })),
      {
        text: hasSecondaryMetric ? (result?.secondary?.label ?? '') : seriesLabel(series[Math.max(0, lineSeriesIdx)] ?? ''),
        color: SECONDARY_COLOR,
        index: -1,
      },
    ];
    drawLegend(legendItems);
  } else {
    const isStacked100 = plan.mode === 'stacked100';
    const lo = isStacked100 ? 0 : range.low;
    const hi = isStacked100 ? 100 : range.high;
    const project = (v: number): number => plot.bottom - ((v - lo) / (hi - lo)) * ph;
    const zero = project(0);
    for (let i = 0; i <= 4; i++) {
      const vv = lo + ((hi - lo) * i) / 4;
      const y = project(vv);
      line(plot.left, y, plot.right, y);
      text(
        plot.left - 8,
        y + 3,
        isStacked100 ? `${Math.round(vv)}%` : unitFmt(vv),
        '#92a0ac',
        'right',
        '11px "Segoe UI"',
        plot.left - 12,
      );
    }
    const count = points.length;
    const slot = pw / count;
    const step = Math.max(1, Math.ceil(count / 11));
    points.forEach((row, i) => {
      if (i % step === 0) text(plot.left + (i + 0.5) * slot, h - 21, label(row).slice(0, 11), '#82939f');
    });
    if (plan.mode === 'line' || plan.mode === 'area' || plan.mode === 'scatter') {
      activeSeriesIndices.forEach((j) => {
        const seriesColor = color(j);
        const segments: number[][] = [];
        let segment: number[] = [];
        points.forEach((_, i) => {
          const val = values[i]?.[j];
          if (val === null || val === undefined) {
            if (segment.length) segments.push(segment);
            segment = [];
          } else {
            segment.push(i);
          }
        });
        if (segment.length) segments.push(segment);
        for (const indices of segments) {
          const firstIdx = indices[0];
          const lastIdx = indices.at(-1);
          if (firstIdx === undefined || lastIdx === undefined) continue;
          if (plan.mode === 'area') {
            ctx.beginPath();
            ctx.moveTo(plot.left + (firstIdx + 0.5) * slot, zero);
            for (const i of indices) {
              const val = values[i]?.[j];
              if (val !== null && val !== undefined) {
                ctx.lineTo(plot.left + (i + 0.5) * slot, project(val));
              }
            }
            ctx.lineTo(plot.left + (lastIdx + 0.5) * slot, zero);
            ctx.closePath();
            ctx.fillStyle = hexToRgba(seriesColor, 0.16);
            ctx.fill();
          }
          if (plan.mode !== 'scatter') {
            ctx.beginPath();
            indices.forEach((i, k) => {
              const val = values[i]?.[j];
              if (val === null || val === undefined) return;
              const x = plot.left + (i + 0.5) * slot;
              const y = project(val);
              if (k === 0) ctx.moveTo(x, y);
              else ctx.lineTo(x, y);
            });
            ctx.strokeStyle = seriesColor;
            ctx.lineWidth = 2;
            ctx.stroke();
          }
          for (const i of indices) {
            const val = values[i]?.[j];
            if (val === null || val === undefined) continue;
            const x = plot.left + (i + 0.5) * slot;
            const y = project(val);
            ctx.beginPath();
            ctx.arc(x, y, Math.max(2.5, Math.min(4, slot * 0.15)), 0, Math.PI * 2);
            ctx.fillStyle = seriesColor;
            ctx.fill();
            interactive(x - 8, y - 8, 16, 16, i, j);
            if (showLabels && count <= 20 && activeSeriesIndices.length <= 2) {
              const row = points[i];
              if (row) {
                text(x, y - 7, formatAnalysisNumber(row.values[j], numberSettings), '#516675', 'center', '9px "Segoe UI"');
              }
            }
          }
        }
      });
    } else if (isStacked100) {
      points.forEach((row, i) => {
        let totalAbs = 0;
        for (const j of activeSeriesIndices) {
          const val = values[i]?.[j];
          if (val !== null && val !== undefined && Number.isFinite(val)) {
            totalAbs += Math.abs(val);
          }
        }
        if (totalAbs === 0) return;
        let accPct = 0;
        const x = plot.left + (i + 0.17) * slot;
        const bw = slot * 0.67;
        for (const j of activeSeriesIndices) {
          const val = values[i]?.[j];
          if (val === null || val === undefined || !Number.isFinite(val)) continue;
          const pct = (Math.abs(val) / totalAbs) * 100;
          const yTop = project(accPct + pct);
          const yBot = project(accPct);
          const bh = Math.max(1, yBot - yTop);
          ctx.fillStyle = rowColor(color(j), row);
          ctx.fillRect(x, yTop, bw, bh);
          const sName = seriesLabel(series[j] ?? '');
          const rawDisp = formatAnalysisNumber(row.values[j], numberSettings);
          const tipText = `${label(row)} · ${labelPair(sName, `${rawDisp} (${pct.toFixed(1)}%)`)}`;
          interactive(x, yTop, bw, Math.max(3, bh), i, j, tipText);
          if (showLabels && bh > 14 && pct >= 8) {
            text(x + bw / 2, yTop + bh / 2 + 3, `${pct.toFixed(0)}%`, '#fff', 'center', '9px "Segoe UI"', bw - 4);
          }
          accPct += pct;
        }
      });
    } else {
      points.forEach((row, i) => {
        if (plan.mode === 'stacked' && activeSeriesIndices.length > 1) {
          let positive = 0;
          let negative = 0;
          activeSeriesIndices.forEach((j) => {
            const val = values[i]?.[j];
            if (val === null || val === undefined) return;
            const baseValue = val >= 0 ? positive : negative;
            const y = project(baseValue + val);
            const base = project(baseValue);
            const x = plot.left + (i + 0.17) * slot;
            ctx.fillStyle = rowColor(color(j), row);
            ctx.fillRect(x, Math.min(y, base), slot * 0.67, Math.max(1, Math.abs(base - y)));
            interactive(x, Math.min(y, base), slot * 0.67, Math.max(3, Math.abs(base - y)), i, j);
            if (val >= 0) positive += val;
            else negative += val;
          });
        } else {
          const nVis = activeSeriesIndices.length;
          activeSeriesIndices.forEach((j, pos) => {
            const val = values[i]?.[j];
            if (val === null || val === undefined) return;
            const x = plot.left + (i + 0.1 + (pos * 0.78) / nVis) * slot;
            const bw = (slot * 0.78) / nVis;
            const y = project(val);
            ctx.fillStyle = rowColor(color(j), row);
            ctx.fillRect(x, Math.min(y, zero), Math.max(2, bw), Math.max(1, Math.abs(zero - y)));
            interactive(x, Math.min(y, zero), Math.max(2, bw), Math.max(4, Math.abs(zero - y)), i, j);
            if (showLabels && count <= 20 && nVis <= 3) {
              text(
                x + bw / 2,
                val >= 0 ? Math.min(y, zero) - 4 : Math.max(y, zero) + 11,
                formatAnalysisNumber(row.values[j], numberSettings),
                '#516675',
                'center',
                '9px "Segoe UI"',
                Math.max(28, bw * 1.3),
              );
            }
          });
        }
      });
    }
    if (!isStacked100) {
      drawRefLineHorizontal(project, unitFmt);
    }
    if (series.length > 1) {
      drawLegend(
        series.map((s, j) => ({
          text: seriesLabel(s),
          color: color(j),
          index: j,
          hidden: hiddenSeries?.has(j),
        })),
      );
    }
  }
  if (scope) text(w / 2, h - 5, scope, '#768a97', 'center', '10px "Segoe UI"');
  return { status: 'ok', hit, points, series, label, seriesLabel, plan };
}

function repaintActiveCharts(): void {
  if (typeof document === 'undefined') return;
  for (const canvas of document.querySelectorAll<HTMLCanvasElement>('#analysisRoot canvas')) {
    const saved = rendered.get(canvas);
    if (saved && canvas.getClientRects().length) {
      drawChart(canvas, saved.result, saved.mode, saved.onPick, saved.options);
    }
  }
}

export function resizeCharts(): void {
  if (resizeFrame) return;
  resizeFrame = requestAnimationFrame(() => {
    resizeFrame = 0;
    repaintActiveCharts();
  });
}

export function resetChartListeners(): void {
  listenersBound = false;
  resizeFrame = 0;
}

/**
 * Bind ResizeObserver and theme/number-format listeners once in browser environments.
 */
export function initChartsListeners(): void {
  if (listenersBound || typeof document === 'undefined') return;
  listenersBound = true;
  if (typeof ResizeObserver !== 'undefined') {
    const observer = new ResizeObserver(resizeCharts);
    for (const panel of document.querySelectorAll('#analysisRoot .analysis-panel')) {
      observer.observe(panel);
    }
  }
  document.addEventListener('excellens:readingchange', repaintActiveCharts);
  document.addEventListener('excellens:analysisnumberchange', repaintActiveCharts);
}

export function drawChart(
  canvas: HTMLCanvasElement | null | undefined,
  result: ChartResultLike | null | undefined,
  mode = 'bar',
  onPick?: ChartPickHandler,
  options?: ChartRenderOptions,
): (e: MouseEvent) => ChartHitBox | null {
  if (!canvas) return () => null;
  initChartsListeners();
  const validMode: ChartMode = isChartMode(mode) ? mode : 'bar';
  const theme = chartThemeFor(canvas);
  const numberSettings = getAnalysisNumberOptions();
  const prevHover = rendered.get(canvas)?.hoverFrame;
  if (prevHover && typeof cancelAnimationFrame === 'function') {
    cancelAnimationFrame(prevHover);
  }
  const entry: ChartRenderSnapshot = {
    result: result ?? null,
    mode: validMode,
    onPick,
    options,
    theme,
    numberSettings,
    hoverFrame: 0,
  };
  rendered.set(canvas, entry);

  const dpr = Math.min(window.devicePixelRatio || 1, 2);
  const bounds = canvas.getBoundingClientRect();
  const w = Math.max(140, Math.floor(bounds.width));
  const h = Math.max(140, Math.floor(bounds.height));
  canvas.width = w * dpr;
  canvas.height = h * dpr;
  const ctx = canvas.getContext('2d', { alpha: false });
  if (!ctx) return () => null;
  ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
  canvas.onclick = null;
  canvas.onmousemove = null;
  canvas.onmouseleave = null;
  canvas.style.cursor = 'crosshair';
  const tip = canvas.parentElement?.querySelector<HTMLElement>('.analysis-chart-tooltip') ?? null;
  if (tip) tip.hidden = true;

  const drawing = paintChart(ctx, w, h, result, mode, theme, numberSettings, options);
  if (drawing.status !== 'ok') return () => null;
  const { hit, points, series, label, seriesLabel } = drawing;

  function pick(e: MouseEvent): ChartHitBox | null {
    if (!canvas) return null;
    const rect = canvas.getBoundingClientRect();
    const x = ((e.clientX - rect.left) * w) / rect.width;
    const y = ((e.clientY - rect.top) * h) / rect.height;
    for (let i = hit.length - 1; i >= 0; i--) {
      const box = hit[i];
      if (!box) continue;
      if (box.pie) {
        const dx = x - box.cx;
        const dy = y - box.cy;
        const rad = Math.hypot(dx, dy);
        const angle = Math.atan2(dy, dx);
        const aa = angle < box.from ? angle + Math.PI * 2 : angle;
        if (rad >= box.inner && rad <= box.r && aa >= box.from && aa <= box.to) return box;
      } else if (x >= box.x && x <= box.x + box.w && y >= box.y && y <= box.y + box.h) {
        return box;
      }
    }
    return null;
  }

  let lastKey = '';
  let lastEvent: MouseEvent | null = null;
  let tipWidth = 0;
  let pending = false;

  const applyHover = (e: MouseEvent): void => {
    const p = pick(e);
    const cursor = p ? 'pointer' : 'crosshair';
    if (canvas.style.cursor !== cursor) canvas.style.cursor = cursor;
    if (!tip) return;
    if (!p || p.legend) {
      if (!tip.hidden) tip.hidden = true;
      lastKey = '';
      return;
    }
    const key = `${p.row}:${p.col}:${p.tipText ?? ''}`;
    const point = points[p.row];
    const seriesName = series[p.col];
    if (!point || (seriesName === undefined && !p.tipText)) return;
    if (key !== lastKey || tip.hidden) {
      lastKey = key;
      if (p.tipText) {
        tip.textContent = p.tipText;
      } else if (seriesName !== undefined) {
        const cell = point.values[p.col];
        const display = formatAnalysisNumber(cell);
        const valueText = cell?.comparison
          ? withParen(display, comparisonTitle(cell))
          : cell?.exact && cell.exact !== display
            ? `${display}${localize('ui.charts.exactValue', { exact: cell.exact })}`
            : display;
        tip.textContent = `${label(point)} · ${labelPair(seriesLabel(seriesName), valueText)}`;
      }
      tip.hidden = false;
      tipWidth = tip.offsetWidth || tip.getBoundingClientRect().width || 0;
    }
    const rect = canvas.parentElement?.getBoundingClientRect();
    if (!rect) return;
    tip.style.left = `${Math.max(6, Math.min(rect.width - tipWidth - 6, e.clientX - rect.left + 12))}px`;
    tip.style.top = `${Math.max(6, e.clientY - rect.top - 28)}px`;
  };

  canvas.onclick = (e: MouseEvent): void => {
    const p = pick(e);
    if (!p) return;
    if (p.legend) {
      if (options?.onLegendToggle) {
        options.onLegendToggle(p.seriesIndex);
      } else {
        const nextHidden = new Set<number>(options?.hiddenSeries ?? []);
        if (nextHidden.has(p.seriesIndex)) nextHidden.delete(p.seriesIndex);
        else nextHidden.add(p.seriesIndex);
        drawChart(canvas, result, validMode, onPick, { ...options, hiddenSeries: nextHidden });
      }
      return;
    }
    const point = points[p.row];
    const seriesName = series[p.col] ?? '';
    if (point && onPick) {
      onPick(point.keys, seriesName);
    }
  };
  canvas.onmousemove = (e: MouseEvent): void => {
    lastEvent = e;
    if (!entry.hoverFrame) {
      applyHover(e);
      pending = false;
      entry.hoverFrame = requestAnimationFrame(() => {
        entry.hoverFrame = 0;
        if (pending && lastEvent) {
          pending = false;
          applyHover(lastEvent);
        }
      });
    } else {
      pending = true;
    }
  };
  canvas.onmouseleave = (): void => {
    if (entry.hoverFrame && typeof cancelAnimationFrame === 'function') {
      cancelAnimationFrame(entry.hoverFrame);
    }
    entry.hoverFrame = 0;
    pending = false;
    lastEvent = null;
    lastKey = '';
    if (tip) tip.hidden = true;
  };
  return pick;
}

/**
 * Bounded snapshot trends use the same exact-to-plot conversion. Missing
 * values break the path; unrepresentable exact values never become zero.
 */
export function drawSparkline(
  canvas: HTMLCanvasElement,
  cells: readonly (AnalysisCell | null | undefined)[],
  domain: readonly (AnalysisCell | null | undefined)[] = cells,
): void {
  const number = (c: AnalysisCell | null | undefined): number | null => (c ? chartNumber(c) : null);
  const values = cells.map(number);
  const range = domain.map(number);
  const theme = chartThemeFor(canvas);
  const box = canvas.getBoundingClientRect();
  const w = Math.max(120, Math.floor(box.width));
  const h = Math.max(32, Math.floor(box.height));
  const dpr = Math.min(window.devicePixelRatio || 1, 2);
  canvas.width = w * dpr;
  canvas.height = h * dpr;
  const ctx = canvas.getContext('2d');
  if (!ctx) return;
  ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
  ctx.clearRect(0, 0, w, h);

  const finite = range.filter((v): v is number => v !== null && Number.isFinite(v));
  const invalid =
    values.some((v) => v !== null && Number.isNaN(v)) ||
    range.some((v) => v !== null && Number.isNaN(v));
  if (invalid || !finite.length) {
    ctx.fillStyle = theme.muted;
    ctx.font = '12px "Segoe UI"';
    ctx.textAlign = 'center';
    ctx.fillText(
      invalid
        ? localize('ui.charts.valuesExceedPlottingRange')
        : localize('ui.charts.nonPlottableValues'),
      w / 2,
      h / 2 + 4,
    );
    return;
  }

  const unit = Math.max(...finite.map(Math.abs)) || 1;
  const low = Math.min(...finite.map((v) => v / unit));
  const high = Math.max(...finite.map((v) => v / unit));
  const strokeColor = PALETTE[0] ?? '#287b78';
  ctx.strokeStyle = strokeColor;
  ctx.fillStyle = strokeColor;
  ctx.lineWidth = 1.8;
  ctx.beginPath();
  let connected = false;
  values.forEach((v, i) => {
    if (v === null) {
      connected = false;
      return;
    }
    const x = 5 + (i * (w - 10)) / Math.max(1, values.length - 1);
    const y = high === low ? h / 2 : h - 5 - ((v / unit - low) / (high - low)) * (h - 10);
    if (connected) ctx.lineTo(x, y);
    else ctx.moveTo(x, y);
    connected = true;
  });
  ctx.stroke();

  values.forEach((v, i) => {
    if (v === null) return;
    const x = 5 + (i * (w - 10)) / Math.max(1, values.length - 1);
    const y = high === low ? h / 2 : h - 5 - ((v / unit - low) / (high - low)) * (h - 10);
    ctx.beginPath();
    ctx.arc(x, y, 1.6, 0, Math.PI * 2);
    ctx.fill();
  });
}

export function chartSnapshot(canvas: HTMLCanvasElement): ChartRenderSnapshot | null {
  return rendered.get(canvas) ?? null;
}

export const AnalyticsCharts = Object.freeze({
  draw: drawChart,
  paint: paintChart,
  prepare: prepareChart,
  describe: describeChart,
  themeFor: chartThemeFor,
  modes: CHART_MODES,
  sparkline: drawSparkline,
  snapshot: chartSnapshot,
  resize: resizeCharts,
});
