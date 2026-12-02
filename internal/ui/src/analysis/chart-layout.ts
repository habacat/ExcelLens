import { t as localize } from '../core/i18n.ts';
import type { ChartMode, ChartPlan, ChartReferenceLine } from './chart-types.ts';

export function resolveRefValue(
  ref: ChartReferenceLine | null | undefined,
  samples: readonly number[],
): { readonly value: number; readonly label: string } | null {
  if (!ref?.mode) return null;
  if (ref.mode === 'fixed') {
    const raw = typeof ref.value === 'string' ? ref.value.trim() : ref.value;
    if (raw === undefined || raw === '') return null;
    const n = Number(raw);
    if (!Number.isFinite(n)) return null;
    return { value: n, label: ref.label?.trim() || localize('ui.charts.refTarget') };
  }
  if (!samples.length) return null;
  if (ref.mode === 'mean') {
    const scale = Math.max(...samples.map(Math.abs)) || 1;
    const mean = (samples.reduce((s, v) => s + v / scale, 0) / samples.length) * scale;
    return { value: mean, label: ref.label?.trim() || localize('ui.charts.refMean') };
  }
  const sorted = [...samples].sort((a, b) => a - b);
  const mid = Math.floor(sorted.length / 2);
  const upper = sorted[mid] ?? 0;
  const lower = sorted[mid - 1] ?? upper;
  const med = sorted.length % 2 === 1 ? upper
    : lower < 0 && upper > 0 ? (lower + upper) / 2 : lower + (upper - lower) / 2;
  return { value: med, label: ref.label?.trim() || localize('ui.charts.refMedian') };
}

export function chartValueRange(plan: ChartPlan, includeSeries: readonly number[], reference?: number) {
  const { values } = plan;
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
  if (reference !== undefined && plan.mode !== 'stacked100' && plan.mode !== 'waterfall') {
    low = Math.min(low, reference);
    high = Math.max(high, reference);
  }
  if (high === low) high = low + 1;
  const gap = (high - low) * 0.08;
  return { low: low === 0 ? 0 : low - gap, high: high === 0 ? 0 : high + gap };
}

export function chartPlotBounds(w: number, h: number, mode: ChartMode, seriesCount: number) {
  const hasLegendTop =
    seriesCount > 1 &&
    mode !== 'donut' &&
    mode !== 'pie' &&
    mode !== 'funnel' &&
    mode !== 'waterfall' &&
    mode !== 'horizontal' &&
    mode !== 'heatmap' &&
    mode !== 'xy_scatter';
  const topPad = hasLegendTop ? (seriesCount > 4 ? 40 : 28) : 22;
  const leftPad = 62;
  const rightPad = mode === 'combo' ? 62 : 21;
  const plot = { left: leftPad, right: w - rightPad, top: topPad, bottom: h - 49 };
  const pw = Math.max(10, plot.right - plot.left);
  const ph = Math.max(10, plot.bottom - plot.top);
  return { plot, pw, ph, rightPad };
}

// Work in scaled coordinates so finite data at opposite extremes never
// overflows the axis span or the sums of squares used by the trend line.
export function scatterAxis(values: readonly number[]) {
  const unit = Math.max(...values.map(Math.abs)) || 1;
  const scaled = values.map(value => value / unit);
  const min = Math.min(...scaled);
  const max = Math.max(...scaled);
  const pad = min === max ? Math.max(0.05, Math.min(1.2, 1.2 / unit)) : (max - min) * 0.1;
  const limit = Number.MAX_VALUE / unit;
  const low = Math.max(-limit, min - pad);
  const high = Math.min(limit, max + pad);
  return {
    position: (value: number): number => (value / unit - low) / (high - low),
    tick: (fraction: number): number => ((1 - fraction) * low + fraction * high) * unit,
  };
}

export function scatterTrend(points: readonly { x: number; y: number }[]) {
  if (points.length < 3) return null;
  const meanX = points.reduce((sum, p) => sum + p.x, 0) / points.length;
  const meanY = points.reduce((sum, p) => sum + p.y, 0) / points.length;
  let xx = 0, yy = 0, xy = 0;
  for (const point of points) {
    const dx = point.x - meanX;
    const dy = point.y - meanY;
    xx += dx * dx;
    yy += dy * dy;
    xy += dx * dy;
  }
  if (xx === 0) return null;
  const slope = xy / xx;
  const clamp = (value: number): number => Math.max(0, Math.min(1, value));
  return {
    left: clamp(meanY - slope * meanX),
    right: clamp(meanY + slope * (1 - meanX)),
    r2: yy === 0 ? null : clamp((xy * xy) / (xx * yy)),
  };
}
