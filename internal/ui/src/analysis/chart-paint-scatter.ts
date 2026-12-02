import type { ChartPaintResult } from './chart-types.ts';
import type { ChartPainter } from './chart-painter.ts';
import { REF_COLOR, hexToRgba } from './chart-painter.ts';
import { scatterAxis, scatterTrend } from './chart-layout.ts';
import { resolveXYPoints } from './chart-data.ts';
import { formatAnalysisNumber } from './numbers.ts';
import { t as localize } from '../core/i18n.ts';

export function paintScatter(painter: ChartPainter): ChartPaintResult['status'] {
  const {
    ctx, w, h, result, plan, numberSettings, showLabels,
    highlightKey, fmt, text, line, dashedLine, label, interactive,
    color, measureLeftMargin,
  } = painter;
  const { points } = plan;
  const xy = resolveXYPoints(result, plan);
  if (xy.invalid) {
    text(w / 2, h / 2, localize('ui.charts.valueExceedsChartRangeView'), '#b16f72');
    return 'range';
  }
  if (!xy.items.length) {
    text(w / 2, h / 2, localize('ui.charts.xyNeedTwoMeasures'), '#a9b5be');
    return 'ok';
  }
  const xAxis = scatterAxis(xy.items.map(point => point.x));
  const yAxis = scatterAxis(xy.items.map(point => point.y));
  const maxS = Math.max(...xy.items.map(point => point.size ?? 0));
  const xyLeft = measureLeftMargin(yAxis.tick(0), yAxis.tick(1), fmt);
  const xyPlot = { left: xyLeft, right: w - 24, top: 24, bottom: h - 46 };
  const xpw = Math.max(10, xyPlot.right - xyPlot.left);
  const yph = Math.max(10, xyPlot.bottom - xyPlot.top);
  const px = (v: number): number => xyPlot.left + xAxis.position(v) * xpw;
  const py = (v: number): number => xyPlot.bottom - yAxis.position(v) * yph;

  for (let i = 0; i <= 4; i++) {
    const yv = yAxis.tick(i / 4);
    const yy = py(yv);
    line(xyPlot.left, yy, xyPlot.right, yy);
    text(xyPlot.left - 8, yy + 3, fmt(yv), '#92a0ac', 'right', '11px "Segoe UI"', xyPlot.left - 12);
    const xv = xAxis.tick(i / 4);
    const xx = px(xv);
    line(xx, xyPlot.top, xx, xyPlot.bottom);
    text(xx, xyPlot.bottom + 15, fmt(xv), '#82939f', 'center', '10px "Segoe UI"');
  }
  // Axis names
  text((xyPlot.left + xyPlot.right) / 2, h - 6, xy.xLabel.slice(0, 28), '#516675', 'center', '10px "Segoe UI"');
  text(xyPlot.left, 13, xy.yLabel.slice(0, 28), '#516675', 'left', '10px "Segoe UI"');

  const trend = scatterTrend(xy.items.map(point => ({ x: xAxis.position(point.x), y: yAxis.position(point.y) })));
  if (trend) {
    dashedLine(
      xyPlot.left + trend.x0 * xpw,
      xyPlot.bottom - trend.y0 * yph,
      xyPlot.left + trend.x1 * xpw,
      xyPlot.bottom - trend.y1 * yph,
      REF_COLOR,
      5,
      4,
      1.4,
    );
    if (trend.r2 !== null) {
      text(xyPlot.right, 13, localize('ui.charts.trendR2', { value: trend.r2.toFixed(3) }), REF_COLOR, 'right', '10px "Segoe UI"');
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
  return 'ok';
}
