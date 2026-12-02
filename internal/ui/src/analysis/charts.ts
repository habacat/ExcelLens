/**
 * Browser canvas lifecycle. Image export uses the same painter and projection.
 */
import type { AnalysisCell } from '../contracts/analysis.ts';
import { t as localize } from '../core/i18n.ts';
import { getAnalysisNumberOptions } from './numbers.ts';
import { chartNumber, describeChart, prepareChart } from './chart-data.ts';
import { bindChartInteraction } from './chart-interaction.ts';
import { paintChart } from './chart-paint.ts';
import { PALETTE } from './chart-painter.ts';
import {
  CHART_MODES, isChartMode, type ChartMode, type ChartResultLike, type ChartPickHandler,
  type ChartHitBox, type ChartRenderOptions, type ChartRenderSnapshot, type ChartTheme,
} from './chart-types.ts';

export * from './chart-types.ts';
export { chartNumber, describeChart, prepareChart } from './chart-data.ts';
export { paintChart } from './chart-paint.ts';

const rendered = new WeakMap<HTMLCanvasElement, ChartRenderSnapshot>();
let boundDocument: Document | undefined;
let observer: ResizeObserver | undefined;
let resizeFrame = 0;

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
  observer?.disconnect();
  observer = undefined;
  boundDocument?.removeEventListener('excellens:readingchange', repaintActiveCharts);
  boundDocument?.removeEventListener('excellens:analysisnumberchange', repaintActiveCharts);
  boundDocument = undefined;
  if (resizeFrame && typeof cancelAnimationFrame === 'function') cancelAnimationFrame(resizeFrame);
  resizeFrame = 0;
}

/**
 * Bind ResizeObserver and theme/number-format listeners once in browser environments.
 */
export function initChartsListeners(): void {
  if (typeof document === 'undefined' || boundDocument === document) return;
  resetChartListeners();
  boundDocument = document;
  if (typeof ResizeObserver !== 'undefined') {
    observer = new ResizeObserver(resizeCharts);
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

  const drawing = paintChart(ctx, w, h, result, validMode, theme, numberSettings, options);
  if (drawing.status !== 'ok') return () => null;
  return bindChartInteraction(canvas, w, h, drawing, tip, entry, onPick, (index) => {
    if (options?.onLegendToggle) return options.onLegendToggle(index);
    const hiddenSeries = new Set(options?.hiddenSeries);
    if (!hiddenSeries.delete(index)) hiddenSeries.add(index);
    drawChart(canvas, result, validMode, onPick, { ...options, hiddenSeries });
  });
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
