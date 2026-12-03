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
const HIDDEN_RELEASE_DELAY_MS = 10_000;
let boundDocument: Document | undefined;
let observer: ResizeObserver | undefined;
let observersSuspended = false;
let externalVisibilityControl = false;
let resizeFrame = 0;
let hiddenReleaseTimer: ReturnType<typeof setTimeout> | undefined;

interface CachedChartTheme {
  readonly doc: Document;
  readonly key: string;
  readonly theme: ChartTheme;
}

interface PendingChartRepaint {
  readonly canvas: HTMLCanvasElement;
  readonly saved: ChartRenderSnapshot;
  readonly bounds: DOMRect;
}

let cachedChartTheme: CachedChartTheme | null = null;

function chartThemeCacheKey(doc: Document): string {
  const root = doc.documentElement;
  return `${root.hasAttribute('data-reading-preset') ? '1' : '0'}|${root.dataset.readingPreset ?? ''}|${root.dataset.readingTone ?? ''}|${root.dataset.theme ?? ''}|${root.style.colorScheme}`;
}

export function invalidateChartThemeCache(): void {
  cachedChartTheme = null;
}

export function chartThemeFor(canvas: Element): ChartTheme {
  const doc = canvas.ownerDocument;
  const key = chartThemeCacheKey(doc);
  if (cachedChartTheme?.doc === doc && cachedChartTheme.key === key) {
    return cachedChartTheme.theme;
  }
  const style = getComputedStyle(doc.documentElement);
  const get = (prop: string, fallback: string): string => style.getPropertyValue(prop).trim() || fallback;
  const theme: ChartTheme = {
    themed: doc.documentElement.hasAttribute('data-reading-preset'),
    paper: get('--surface', '#fff'),
    ink: get('--ink', '#2c4852'),
    muted: get('--muted', '#768a97'),
    grid: get('--line-soft', '#e8eef1'),
    error: get('--danger', '#b16f72'),
  };
  cachedChartTheme = { doc, key, theme };
  return theme;
}

function hasHiddenAncestor(el: Element): boolean {
  let cur: Element | null = el;
  while (cur) {
    if (cur instanceof HTMLElement && cur.hidden) return true;
    cur = cur.parentElement;
  }
  return false;
}

function clearHiddenReleaseTimer(): void {
  if (hiddenReleaseTimer !== undefined) {
    clearTimeout(hiddenReleaseTimer);
    hiddenReleaseTimer = undefined;
  }
}

export function releaseCanvas(
  canvas: HTMLCanvasElement | null | undefined,
  options: { readonly forgetSnapshot?: boolean } = {},
): void {
  if (!canvas) return;
  const saved = rendered.get(canvas);
  if (saved?.hoverFrame && typeof cancelAnimationFrame === 'function') {
    cancelAnimationFrame(saved.hoverFrame);
    saved.hoverFrame = 0;
  }
  canvas.onclick = null;
  canvas.onmousemove = null;
  canvas.onmouseleave = null;
  const tip = canvas.parentElement?.querySelector<HTMLElement>('.analysis-chart-tooltip') ?? null;
  if (tip) tip.hidden = true;
  canvas.width = 0;
  canvas.height = 0;
  if (options.forgetSnapshot) {
    rendered.delete(canvas);
  }
}

export function releaseActiveCanvases(root?: ParentNode | null): void {
  if (typeof document === 'undefined') return;
  const scope = root ?? document.getElementById('analysisRoot');
  if (!scope) return;
  for (const canvas of scope.querySelectorAll<HTMLCanvasElement>('canvas')) {
    releaseCanvas(canvas);
  }
}

export function repaintCanvas(canvas: HTMLCanvasElement | null | undefined): boolean {
  if (!canvas || (typeof document !== 'undefined' && document.hidden)) return false;
  const saved = rendered.get(canvas);
  if (!saved || !canvas.getClientRects().length || hasHiddenAncestor(canvas)) return false;
  drawChart(canvas, saved.result, saved.mode, saved.onPick, saved.options);
  return true;
}

export function repaintActiveCharts(): void {
  if (typeof document === 'undefined' || document.hidden) return;
  const root = document.getElementById('analysisRoot');
  if (!root || root.hidden) return;
  // Phase 1 (READS): inspect visibility, bounding rects, and theme before any canvas writes.
  const pending: PendingChartRepaint[] = [];
  for (const canvas of root.querySelectorAll<HTMLCanvasElement>('canvas')) {
    const saved = rendered.get(canvas);
    if (!saved || hasHiddenAncestor(canvas) || !canvas.getClientRects().length) continue;
    pending.push({ canvas, saved, bounds: canvas.getBoundingClientRect() });
  }
  const first = pending[0];
  if (!first) return;
  const theme = chartThemeFor(first.canvas);
  // Phase 2 (WRITES): resize backing stores and repaint all charts without interleaved layout reads.
  for (const item of pending) {
    drawChartWithLayout(
      item.canvas,
      item.saved.result,
      item.saved.mode,
      item.saved.onPick,
      item.saved.options,
      item.bounds,
      theme,
    );
  }
}

function handleReadingChange(): void {
  invalidateChartThemeCache();
  repaintActiveCharts();
}

function handleVisibilityChange(): void {
  if (typeof document === 'undefined' || externalVisibilityControl) return;
  clearHiddenReleaseTimer();
  if (document.hidden) {
    hiddenReleaseTimer = setTimeout(() => {
      hiddenReleaseTimer = undefined;
      if (typeof document !== 'undefined' && document.hidden) {
        releaseActiveCanvases();
      }
    }, HIDDEN_RELEASE_DELAY_MS);
  } else if (!observersSuspended) {
    repaintActiveCharts();
  }
}

export function setExternalVisibilityControl(external: boolean): void {
  externalVisibilityControl = external;
  clearHiddenReleaseTimer();
  if (!boundDocument) return;
  boundDocument.removeEventListener('visibilitychange', handleVisibilityChange);
  if (!external) {
    boundDocument.addEventListener('visibilitychange', handleVisibilityChange);
  }
}

export function resizeCharts(): void {
  if (observersSuspended || resizeFrame) return;
  resizeFrame = requestAnimationFrame(() => {
    resizeFrame = 0;
    repaintActiveCharts();
  });
}

export function suspendObservers(): void {
  observersSuspended = true;
  observer?.disconnect();
  observer = undefined;
  if (resizeFrame && typeof cancelAnimationFrame === 'function') cancelAnimationFrame(resizeFrame);
  resizeFrame = 0;
  clearHiddenReleaseTimer();
}

export function resumeObservers(): void {
  observersSuspended = false;
  if (typeof document === 'undefined') return;
  if (boundDocument !== document) {
    initChartsListeners();
    return;
  }
  if (!observer && typeof ResizeObserver !== 'undefined') {
    observer = new ResizeObserver(resizeCharts);
    for (const panel of document.querySelectorAll('#analysisRoot .analysis-panel')) {
      observer.observe(panel);
    }
  }
}

export function resetChartListeners(): void {
  observersSuspended = false;
  externalVisibilityControl = false;
  invalidateChartThemeCache();
  clearHiddenReleaseTimer();
  observer?.disconnect();
  observer = undefined;
  boundDocument?.removeEventListener('visibilitychange', handleVisibilityChange);
  boundDocument?.removeEventListener('excellens:readingchange', handleReadingChange);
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
  const external = externalVisibilityControl;
  resetChartListeners();
  externalVisibilityControl = external;
  boundDocument = document;
  if (typeof ResizeObserver !== 'undefined') {
    observer = new ResizeObserver(resizeCharts);
    for (const panel of document.querySelectorAll('#analysisRoot .analysis-panel')) {
      observer.observe(panel);
    }
  }
  if (!externalVisibilityControl) {
    document.addEventListener('visibilitychange', handleVisibilityChange);
  }
  document.addEventListener('excellens:readingchange', handleReadingChange);
  document.addEventListener('excellens:analysisnumberchange', repaintActiveCharts);
}

function drawChartWithLayout(
  canvas: HTMLCanvasElement,
  result: ChartResultLike | null | undefined,
  mode: string,
  onPick: ChartPickHandler | undefined,
  options: ChartRenderOptions | undefined,
  bounds: DOMRect,
  theme: ChartTheme,
): (e: MouseEvent) => ChartHitBox | null {
  initChartsListeners();
  if (!observersSuspended && !observer && typeof ResizeObserver !== 'undefined') {
    resumeObservers();
  }
  const validMode: ChartMode = isChartMode(mode) ? mode : 'bar';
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
  const w = Math.max(140, Math.floor(bounds.width));
  const h = Math.max(140, Math.floor(bounds.height));
  const width = Math.floor(w * dpr), height = Math.floor(h * dpr);
  if (canvas.width !== width) canvas.width = width;
  if (canvas.height !== height) canvas.height = height;
  const ctx = canvas.getContext('2d', { alpha: false });
  if (!ctx) return () => null;
  ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
  canvas.onclick = null;
  canvas.onmousemove = null;
  canvas.onmouseleave = null;
  canvas.style.cursor = 'crosshair';
  const tip = canvas.parentElement?.querySelector<HTMLElement>('.analysis-chart-tooltip') ?? null;
  if (tip) tip.hidden = true;

  ctx.save();
  const drawing = paintChart(ctx, w, h, result, validMode, theme, numberSettings, options);
  ctx.restore();
  if (drawing.status !== 'ok') return () => null;
  return bindChartInteraction(canvas, w, h, drawing, tip, entry, onPick, (index) => {
    if (options?.onLegendToggle) return options.onLegendToggle(index);
    const hiddenSeries = new Set(options?.hiddenSeries);
    if (!hiddenSeries.delete(index)) hiddenSeries.add(index);
    drawChart(canvas, result, validMode, onPick, { ...options, hiddenSeries });
  });
}

export function drawChart(
  canvas: HTMLCanvasElement | null | undefined,
  result: ChartResultLike | null | undefined,
  mode = 'bar',
  onPick?: ChartPickHandler,
  options?: ChartRenderOptions,
): (e: MouseEvent) => ChartHitBox | null {
  if (!canvas) return () => null;
  const theme = chartThemeFor(canvas);
  const bounds = canvas.getBoundingClientRect();
  return drawChartWithLayout(canvas, result, mode, onPick, options, bounds, theme);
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
  const width = Math.floor(w * dpr), height = Math.floor(h * dpr);
  if (canvas.width !== width) canvas.width = width;
  if (canvas.height !== height) canvas.height = height;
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
  releaseCanvas,
  releaseActiveCanvases,
  repaintCanvas,
  repaint: repaintActiveCharts,
  suspendObservers,
  resumeObservers,
  setExternalVisibilityControl,
});
