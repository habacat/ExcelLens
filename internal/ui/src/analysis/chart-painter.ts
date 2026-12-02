import type { AnalysisDisplayOptions, AnalysisResultRow } from '../contracts/analysis.ts';
import { joinClauses, t as localize } from '../core/i18n.ts';
import { formatAnalysisNumber, getAnalysisNumberOptions } from './numbers.ts';
import type { ChartDrawContext, ChartHitBox, ChartRenderOptions, ChartResultLike, ChartTheme } from './chart-types.ts';
import { prepareChart } from './chart-data.ts';
import { chartPlotBounds, chartValueRange, resolveRefValue } from './chart-layout.ts';

export const PALETTE: readonly string[] = [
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

export const SECONDARY_COLOR = '#d19a59';
export const POSITIVE_COLOR = '#287b78';
export const NEGATIVE_COLOR = '#c67e7f';
export const TOTAL_COLOR = '#4b6b84';
export const REF_COLOR = '#c78535';

export function hexToRgba(hex: string, alpha: number): string {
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

export function createChartPainter(
  ctx: ChartDrawContext,
  w: number,
  h: number,
  result: ChartResultLike | null | undefined,
  mode = 'bar',
  theme: Partial<ChartTheme> = {},
  numberSettings: AnalysisDisplayOptions = getAnalysisNumberOptions(),
  options: ChartRenderOptions = {},
) {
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

  const { allRows, allSeries, points, series, values, percent } = plan;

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

  const label = (row: Pick<AnalysisResultRow, 'keys' | 'isOther' | 'otherCount'>): string =>
    row.isOther
      ? row.otherCount
        ? localize('ui.pivotView.otherCategoryCount', { count: row.otherCount })
        : localize('ui.pivotView.otherCategory')
      : row.keys.length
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
  const activeSeriesIndices = series
    .map((_, j) => j)
    .filter((j) => !hiddenSeries?.has(j));

  const visibleSamples: number[] = [];
  for (const row of values) {
    for (const j of activeSeriesIndices) {
      const v = row[j];
      if (v !== null && v !== undefined && Number.isFinite(v)) visibleSamples.push(v);
    }
  }
  const refLine = resolveRefValue(options.referenceLine, visibleSamples);

  const vRange = (indices: readonly number[] = activeSeriesIndices) =>
    chartValueRange(plan, indices, refLine?.value);

  const range = vRange();
  // Dynamic left margin based on widest tick label while maintaining >= 62px minimum
  const measureLeftMargin = (lo: number, hi: number, formatter: (v: number) => string): number => {
    ctx.font = '11px "Segoe UI"';
    let maxW = 0;
    for (let i = 0; i <= 4; i++) {
      const vv = lo * (1 - i / 4) + hi * (i / 4);
      const tw = ctx.measureText(formatter(vv)).width;
      if (tw > maxW) maxW = tw;
    }
    return Math.max(62, Math.min(112, Math.ceil(maxW) + 18));
  };

  const { plot, pw, ph, rightPad } = chartPlotBounds(w, h, plan.mode, series.length);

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

  return {
    ctx, w, h, result, plan, numberSettings, themed, paper,
    muted, grid, showLabels, hiddenSeries, highlightKey, fmt, unitFmt,
    hit, text, line, dashedLine, label, seriesLabel, interactive,
    color, rowColor, activeSeriesIndices, refLine, vRange, range, measureLeftMargin,
    plot, pw, ph, rightPad, drawRefLineHorizontal, drawLegend, scope,
  };
}

export type ChartPainter = ReturnType<typeof createChartPainter>;
