import type { ChartPaintResult } from './chart-types.ts';
import type { ChartPainter } from './chart-painter.ts';
import { PALETTE, POSITIVE_COLOR, NEGATIVE_COLOR, TOTAL_COLOR, hexToRgba } from './chart-painter.ts';
import { formatAnalysisNumber } from './numbers.ts';
import { t as localize } from '../core/i18n.ts';

export function paintPie(painter: ChartPainter): ChartPaintResult['status'] {
  const {
    ctx, w, h, result, plan, showLabels, unitFmt,
    hit, text, label, color, rowColor,
  } = painter;
  const { allRows, allSeries, points, values, compared } = plan;
  const positive = plan.positive;
  const data = plan.pie;
  const total = data.reduce((s, x) => s + x.v, 0);
  const cx = w * 0.42;
  const cy = h * 0.49;
  const r = Math.min(w * 0.26, h * 0.38);
  const inner = plan.mode === 'donut' ? r * 0.59 : 0;
  if (!Number.isFinite(total)) {
    text(w / 2, h / 2, localize('ui.charts.valueExceedsChartRangeView'), '#b16f72');
    return 'range';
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
    painter.scope =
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
  return 'ok';
}

export function paintFunnel(painter: ChartPainter): ChartPaintResult['status'] {
  const { ctx, w, h, plan, numberSettings, text, label, interactive, color, rowColor } = painter;
  const { points } = plan;
  const data = plan.pie;
  if (!data.length) {
    text(w / 2, h / 2, localize('ui.charts.funnelNeedPositive'), '#a9b5be');
    return 'ok';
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
  return 'ok';
}

export function paintWaterfall(painter: ChartPainter): ChartPaintResult['status'] {
  const {
    ctx, w, h, themed, muted, showLabels, unitFmt,
    text, line, dashedLine, label, interactive, rowColor, refLine,
    measureLeftMargin, plot, ph, drawRefLineHorizontal, plan,
  } = painter;
  const { points, values } = plan;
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
  if (!steps.length) return 'empty';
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
  if (!Number.isFinite(wfHigh - wfLow)) {
    text(w / 2, h / 2, localize('ui.charts.valueExceedsChartRangeView'), '#b16f72');
    return 'range';
  }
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
  return 'ok';
}

export function paintRadar(painter: ChartPainter): ChartPaintResult['status'] {
  const {
    ctx, w, h, themed, grid, hiddenSeries, unitFmt,
    text, line, label, seriesLabel, interactive, color, activeSeriesIndices,
    drawLegend, plan,
  } = painter;
  const { points, series, values } = plan;
  if (points.length < 2) {
    text(w / 2, h / 2, localize('ui.charts.radarNeedThreeCategories'), '#a9b5be');
    return 'ok';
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
  return 'ok';
}
