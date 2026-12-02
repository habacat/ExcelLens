import type { ChartPaintResult } from './chart-types.ts';
import type { ChartPainter } from './chart-painter.ts';
import { REF_COLOR, SECONDARY_COLOR } from './chart-painter.ts';
import { squarifyTreemap } from './chart-layout.ts';
import { formatAnalysisNumber } from './numbers.ts';
import { t as localize } from '../core/i18n.ts';

function annotatePositiveScope(
  painter: ChartPainter,
  fullTotalWeight: number,
  plottedTotalWeight: number,
): void {
  const { w, h, result, plan, text } = painter;
  const { allRows, allSeries, points, values, positive, pie } = plan;
  const seriesSuffix = allSeries.length > 1 ? ` ${localize('ui.charts.series')}` : '';
  const truncatedSuffix = result?.truncated ? localize('ui.charts.categoriesHaveCaptured') : '';
  if (positive.length > pie.length) {
    const coverage =
      fullTotalWeight > 0 ? Math.min(100, (plottedTotalWeight / fullTotalWeight) * 100).toFixed(1) : '0.0';
    painter.scope =
      localize('ui.charts.paretoScopeDenominator', {
        plotted: pie.length,
        positive: positive.length,
        total: allRows.length,
        coverage,
      }) +
      seriesSuffix +
      truncatedSuffix;
  } else if (result?.truncated) {
    painter.scope =
      localize('ui.charts.paretoScopeTruncatedResult', { positive: positive.length }) + seriesSuffix;
  } else if (positive.length < allRows.length || allSeries.length > 1) {
    painter.scope =
      localize('ui.charts.plotPositiveValueCategoriesTotal', {
        count: pie.length,
        count2: allRows.length,
      }) + seriesSuffix;
  } else {
    painter.scope = '';
  }
  if (
    points.some((_, i) => {
      const first = values[i]?.[0];
      return first !== null && first !== undefined && first < 0;
    })
  ) {
    text(w * 0.49, h - 18, localize('ui.charts.negativeNumbersPieChartOnly'), '#b16f72', 'center', '10px "Segoe UI"');
  }
}

/**
 * FineBI-style Pareto (80/20 ABC analysis) chart: descending positive bars on
 * the left axis paired with a cumulative share curve (0%-100%) on the right
 * axis and an 80% threshold guide line.
 *
 * Categories are sorted across all valid positive rows before applying the
 * plotting cap, and shares always use the full valid positive sum of the
 * current result as denominator so capped views never falsely reach 100%.
 */
export function paintPareto(painter: ChartPainter): ChartPaintResult['status'] {
  const {
    ctx, w, h, paper, plan, numberSettings, showLabels, unitFmt,
    text, line, dashedLine, label, interactive, color, rowColor,
    measureLeftMargin, plot, ph,
  } = painter;
  const data = plan.pie;
  if (!data.length) {
    text(w / 2, h / 2, localize('ui.charts.currentCategoryNoValidPositive'), '#a9b5be');
    return 'ok';
  }
  const unit = plan.positiveUnit ?? data[0]?.v ?? 1;
  const weights = data.map((d) => d.v / unit);
  const plottedTotalWeight = plan.plottedPositiveWeight ?? weights.reduce((s, v) => s + v, 0);
  const fullTotalWeight = plan.positiveTotalWeight ?? plottedTotalWeight;
  if (!Number.isFinite(fullTotalWeight) || fullTotalWeight <= 0 || !Number.isFinite(plottedTotalWeight) || plottedTotalWeight <= 0) {
    text(w / 2, h / 2, localize('ui.charts.valueExceedsChartRangeView'), '#b16f72');
    return 'range';
  }
  const maxVal = data[0]?.v ?? 1;
  const highScale = Number.isFinite(maxVal * 1.1) ? 1.1 : 1;
  const high = maxVal * highScale;
  if (!Number.isFinite(high) || high <= 0) {
    text(w / 2, h / 2, localize('ui.charts.valueExceedsChartRangeView'), '#b16f72');
    return 'range';
  }

  const leftEdge = measureLeftMargin(0, high, unitFmt);
  const rightEdge = Math.max(leftEdge + 40, plot.right);
  const pWidth = Math.max(10, rightEdge - leftEdge);
  const pTop = plot.top;
  const pBottom = plot.bottom;
  const projectWeight = (weight: number): number => pBottom - (weight / highScale) * ph;
  const projectPct = (pct: number): number => pBottom - (pct / 100) * ph;

  // Gridlines, left value ticks, and right cumulative percentage ticks
  for (let i = 0; i <= 4; i++) {
    const frac = i / 4;
    const yy = pBottom - frac * ph;
    line(leftEdge, yy, rightEdge, yy);
    text(leftEdge - 8, yy + 3, unitFmt(high * frac), '#92a0ac', 'right', '11px "Segoe UI"', leftEdge - 12);
    text(rightEdge + 8, yy + 3, `${Math.round(frac * 100)}%`, SECONDARY_COLOR, 'left', '10px "Segoe UI"');
  }

  // 80% ABC threshold line
  const y80 = projectPct(80);
  dashedLine(leftEdge, y80, rightEdge, y80, REF_COLOR, 5, 4, 1.25);
  ctx.font = '10px "Segoe UI"';
  const badgeW = ctx.measureText('80%').width + 8;
  ctx.fillStyle = paper;
  ctx.fillRect(rightEdge - badgeW - 2, y80 - 13, badgeW, 12);
  text(rightEdge - 6, y80 - 3, '80%', REF_COLOR, 'right', '10px "Segoe UI"');

  const count = data.length;
  const step = pWidth / count;
  const barW = Math.max(4, Math.min(44, step * 0.62));
  const labelEvery = Math.max(1, Math.ceil(count / Math.max(3, Math.floor(pWidth / 64))));
  const curve: { readonly cx: number; readonly cy: number; readonly cumPct: number }[] = [];
  let runningWeight = 0;

  for (let k = 0; k < count; k++) {
    const entry = data[k];
    const weight = weights[k] ?? 0;
    if (!entry) continue;
    const point = plan.points[entry.i];
    if (!point) continue;
    runningWeight += weight;
    const sharePct = (weight / fullTotalWeight) * 100;
    const cumPct = Math.min(100, (runningWeight / fullTotalWeight) * 100);
    const cx = leftEdge + (k + 0.5) * step;
    const barTop = projectWeight(weight);
    const barH = Math.max(1, pBottom - barTop);

    ctx.fillStyle = rowColor(color(0), point);
    ctx.fillRect(cx - barW / 2, barTop, barW, barH);

    const valDisplay = formatAnalysisNumber(point.values[0], numberSettings);
    const tipText = `${label(point)} · ${valDisplay} (${sharePct.toFixed(1)}% · ${localize('ui.charts.paretoCumulative')} ${cumPct.toFixed(1)}%)`;
    interactive(cx - step * 0.45, Math.min(barTop, projectPct(cumPct)) - 4, step * 0.9, pBottom - Math.min(barTop, projectPct(cumPct)) + 4, entry.i, 0, tipText);

    if (k % labelEvery === 0 || count <= 8) {
      text(cx, pBottom + 15, label(point).slice(0, 10), '#758591', 'center', '10px "Segoe UI"', Math.max(24, step * labelEvery - 4));
    }
    curve.push({ cx, cy: projectPct(cumPct), cumPct });
  }

  // Cumulative percentage curve
  if (curve.length) {
    ctx.beginPath();
    curve.forEach((pt, idx) => {
      if (idx === 0) ctx.moveTo(pt.cx, pt.cy);
      else ctx.lineTo(pt.cx, pt.cy);
    });
    ctx.strokeStyle = SECONDARY_COLOR;
    ctx.lineWidth = 2.1;
    ctx.stroke();

    for (let k = 0; k < curve.length; k++) {
      const pt = curve[k];
      if (!pt) continue;
      ctx.beginPath();
      ctx.arc(pt.cx, pt.cy, 3.2, 0, Math.PI * 2);
      ctx.fillStyle = SECONDARY_COLOR;
      ctx.fill();
      if (showLabels && (k % labelEvery === 0 || count <= 10)) {
        const ly = Math.max(pTop + 10, pt.cy - 7);
        text(pt.cx, ly, `${pt.cumPct.toFixed(0)}%`, SECONDARY_COLOR, 'center', '10px "Segoe UI"');
      }
    }
  }

  annotatePositiveScope(painter, fullTotalWeight, plottedTotalWeight);
  return 'ok';
}

/**
 * FineBI-style squarified treemap for multi-category structural proportions.
 *
 * Categories are sorted across all valid positive rows before applying the
 * plotting cap, and reported shares use the full valid positive sum of the
 * current result as denominator while explicitly reporting plotted coverage.
 */
export function paintTreemap(painter: ChartPainter): ChartPaintResult['status'] {
  const {
    ctx, w, h, plan, numberSettings, showLabels,
    text, label, interactive, color, rowColor,
  } = painter;
  const data = plan.pie;
  if (!data.length) {
    text(w / 2, h / 2, localize('ui.charts.currentCategoryNoValidPositive'), '#a9b5be');
    return 'ok';
  }
  const unit = plan.positiveUnit ?? data[0]?.v ?? 1;
  const plottedTotalWeight =
    plan.plottedPositiveWeight ?? data.reduce((s, d) => s + d.v / unit, 0);
  const fullTotalWeight = plan.positiveTotalWeight ?? plottedTotalWeight;
  if (!Number.isFinite(fullTotalWeight) || fullTotalWeight <= 0 || !Number.isFinite(plottedTotalWeight) || plottedTotalWeight <= 0) {
    text(w / 2, h / 2, localize('ui.charts.valueExceedsChartRangeView'), '#b16f72');
    return 'range';
  }
  const padX = 14;
  const padTop = 14;
  const padBottom = 30;
  const boxes = squarifyTreemap(
    data.map((d) => ({ index: d.i, value: d.v })),
    { x: padX, y: padTop, w: Math.max(20, w - padX * 2), h: Math.max(20, h - padTop - padBottom) },
  );
  if (!boxes.length) {
    text(w / 2, h / 2, localize('ui.charts.valueExceedsChartRangeView'), '#b16f72');
    return 'range';
  }

  boxes.forEach((box, rank) => {
    const point = plan.points[box.index];
    if (!point) return;
    const gap = box.w > 8 && box.h > 8 ? 1.5 : 0.5;
    const x = box.x + gap;
    const y = box.y + gap;
    const bw = Math.max(1, box.w - gap * 2);
    const bh = Math.max(1, box.h - gap * 2);

    ctx.fillStyle = rowColor(color(rank), point);
    ctx.fillRect(x, y, bw, bh);

    const name = label(point);
    const valDisplay = formatAnalysisNumber(point.values[0], numberSettings);
    const fullShare = box.value / unit / fullTotalWeight;
    const pctText = `${(fullShare * 100).toFixed(1)}%`;
    const tipText = `${name} · ${valDisplay} (${pctText})`;
    interactive(x, y, bw, bh, box.index, 0, tipText);

    if (bw >= 44 && bh >= 22) {
      const innerW = bw - 10;
      const showSub = bh >= 40 || (showLabels && bh >= 34);
      const titleY = showSub ? y + Math.min(20, bh * 0.42) : y + bh / 2 + 4;
      text(x + bw / 2, titleY, name.slice(0, 18), '#fff', 'center', 'bold 11px "Segoe UI"', innerW);
      if (showSub) {
        const subText = bw >= 86 ? `${valDisplay} · ${pctText}` : pctText;
        text(x + bw / 2, titleY + 15, subText, '#ffffff', 'center', '10px "Segoe UI"', innerW);
      }
    }
  });

  annotatePositiveScope(painter, fullTotalWeight, plottedTotalWeight);
  return 'ok';
}
