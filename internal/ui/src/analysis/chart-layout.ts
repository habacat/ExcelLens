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
    mode !== 'pareto' &&
    mode !== 'treemap' &&
    mode !== 'waterfall' &&
    mode !== 'horizontal' &&
    mode !== 'heatmap' &&
    mode !== 'xy_scatter';
  const topPad = hasLegendTop ? (seriesCount > 4 ? 40 : 28) : 22;
  const leftPad = 62;
  const rightPad = mode === 'combo' || mode === 'pareto' ? 62 : 21;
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

export interface ScatterTrendLine {
  readonly x0: number;
  readonly y0: number;
  readonly x1: number;
  readonly y1: number;
  readonly r2: number | null;
}

/**
 * Computes the OLS linear regression in normalized [0, 1] x [0, 1] space and
 * clips the infinite line against the unit plot square via Liang-Barsky
 * intersection so steep lines preserve their exact slope instead of bending
 * toward the corners.
 */
export function scatterTrend(points: readonly { x: number; y: number }[]): ScatterTrendLine | null {
  if (points.length < 3) return null;
  const meanX = points.reduce((sum, p) => sum + p.x, 0) / points.length;
  const meanY = points.reduce((sum, p) => sum + p.y, 0) / points.length;
  let xx = 0;
  let yy = 0;
  let xy = 0;
  for (const point of points) {
    const dx = point.x - meanX;
    const dy = point.y - meanY;
    xx += dx * dx;
    yy += dy * dy;
    xy += dx * dy;
  }
  if (!Number.isFinite(xx) || xx <= 0 || !Number.isFinite(xy)) return null;
  const norm = Math.hypot(xx, xy);
  if (!Number.isFinite(norm) || norm === 0) return null;
  const vx = xx / norm;
  const vy = xy / norm;

  let tMin = Number.NEGATIVE_INFINITY;
  let tMax = Number.POSITIVE_INFINITY;
  if (vx === 0) {
    if (meanX < 0 || meanX > 1) return null;
  } else {
    tMin = Math.max(tMin, -meanX / vx);
    tMax = Math.min(tMax, (1 - meanX) / vx);
  }
  if (vy === 0) {
    if (meanY < 0 || meanY > 1) return null;
  } else if (vy > 0) {
    tMin = Math.max(tMin, -meanY / vy);
    tMax = Math.min(tMax, (1 - meanY) / vy);
  } else {
    tMin = Math.max(tMin, (1 - meanY) / vy);
    tMax = Math.min(tMax, -meanY / vy);
  }
  if (!Number.isFinite(tMin) || !Number.isFinite(tMax) || tMin >= tMax) return null;

  const clamp = (value: number): number => Math.max(0, Math.min(1, value));
  return {
    x0: clamp(meanX + tMin * vx),
    y0: clamp(meanY + tMin * vy),
    x1: clamp(meanX + tMax * vx),
    y1: clamp(meanY + tMax * vy),
    r2: yy === 0 || !Number.isFinite(yy) ? null : clamp((xy * xy) / (xx * yy)),
  };
}

export interface TreemapDatum {
  readonly index: number;
  readonly value: number;
}

export interface TreemapBox {
  readonly index: number;
  readonly value: number;
  readonly share: number;
  readonly x: number;
  readonly y: number;
  readonly w: number;
  readonly h: number;
}

/**
 * Deterministic squarified treemap layout (Bruls, Huizing, van Wijk) that
 * normalizes positive magnitudes before summing so extreme finite values
 * never overflow area calculations.
 */
export function squarifyTreemap(
  items: readonly TreemapDatum[],
  bounds: { readonly x: number; readonly y: number; readonly w: number; readonly h: number },
): readonly TreemapBox[] {
  if (bounds.w <= 0 || bounds.h <= 0) return [];
  const valid = items
    .filter((item) => Number.isFinite(item.value) && item.value > 0)
    .sort((a, b) => b.value - a.value || a.index - b.index);
  if (!valid.length) return [];
  const unit = valid[0]?.value ?? 1;
  const scaled = valid.map((item) => ({ item, weight: item.value / unit }));
  const totalWeight = scaled.reduce((sum, entry) => sum + entry.weight, 0);
  if (!Number.isFinite(totalWeight) || totalWeight <= 0) return [];

  const totalArea = bounds.w * bounds.h;
  const entries = scaled.map((entry) => ({
    index: entry.item.index,
    value: entry.item.value,
    share: entry.weight / totalWeight,
    area: (entry.weight / totalWeight) * totalArea,
  }));

  const worstRatio = (rowAreas: readonly number[], side: number): number => {
    if (!rowAreas.length || side <= 0) return Number.POSITIVE_INFINITY;
    let sum = 0;
    let minA = Number.POSITIVE_INFINITY;
    let maxA = 0;
    for (const a of rowAreas) {
      sum += a;
      if (a < minA) minA = a;
      if (a > maxA) maxA = a;
    }
    if (sum <= 0 || minA <= 0) return Number.POSITIVE_INFINITY;
    const s2 = side * side;
    const sum2 = sum * sum;
    return Math.max((s2 * maxA) / sum2, sum2 / (s2 * minA));
  };

  const out: TreemapBox[] = [];
  let rx = bounds.x;
  let ry = bounds.y;
  let rw = bounds.w;
  let rh = bounds.h;
  let cursor = 0;

  while (cursor < entries.length && rw > 0 && rh > 0) {
    const horizontal = rw >= rh;
    const side = horizontal ? rh : rw;
    const row: typeof entries = [];
    const rowAreas: number[] = [];

    while (cursor < entries.length) {
      const candidate = entries[cursor];
      if (!candidate) break;
      const nextAreas = [...rowAreas, candidate.area];
      if (row.length === 0 || worstRatio(nextAreas, side) <= worstRatio(rowAreas, side)) {
        row.push(candidate);
        rowAreas.push(candidate.area);
        cursor++;
      } else {
        break;
      }
    }

    const rowSum = rowAreas.reduce((s, a) => s + a, 0);
    const thickness = side > 0 ? rowSum / side : 0;
    if (horizontal) {
      const stripW = cursor >= entries.length ? rw : Math.min(rw, thickness);
      let cy = ry;
      row.forEach((entry, idx) => {
        const remaining = ry + rh - cy;
        const tileH = idx === row.length - 1 ? remaining : rowSum > 0 ? (entry.area / rowSum) * rh : 0;
        out.push({
          index: entry.index,
          value: entry.value,
          share: entry.share,
          x: rx,
          y: cy,
          w: Math.max(0, stripW),
          h: Math.max(0, tileH),
        });
        cy += tileH;
      });
      rx += stripW;
      rw = Math.max(0, rw - stripW);
    } else {
      const stripH = cursor >= entries.length ? rh : Math.min(rh, thickness);
      let cx = rx;
      row.forEach((entry, idx) => {
        const remaining = rx + rw - cx;
        const tileW = idx === row.length - 1 ? remaining : rowSum > 0 ? (entry.area / rowSum) * rw : 0;
        out.push({
          index: entry.index,
          value: entry.value,
          share: entry.share,
          x: cx,
          y: ry,
          w: Math.max(0, tileW),
          h: Math.max(0, stripH),
        });
        cx += tileW;
      });
      ry += stripH;
      rh = Math.max(0, rh - stripH);
    }
  }
  return out;
}
