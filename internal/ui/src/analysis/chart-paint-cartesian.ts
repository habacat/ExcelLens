import type { ChartPaintResult } from './chart-types.ts';
import type { ChartPainter } from './chart-painter.ts';
import { SECONDARY_COLOR, REF_COLOR, hexToRgba } from './chart-painter.ts';
import { chartCoordinate } from './chart-data.ts';
import { formatAnalysisNumber } from './numbers.ts';
import { labelPair, t as localize } from '../core/i18n.ts';

export function paintHeatmap(painter: ChartPainter): ChartPaintResult['status'] {
  const {
    ctx, h, numberSettings, showLabels, text, label, seriesLabel,
    interactive, plot, pw, ph, plan,
  } = painter;
  const { points, series, values } = plan;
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
  return 'ok';
}

export function paintHorizontal(painter: ChartPainter): ChartPaintResult['status'] {
  const {
    ctx, w, numberSettings, showLabels, unitFmt, text, dashedLine,
    label, interactive, color, rowColor, refLine, range, plot,
    ph, plan,
  } = painter;
  const { points, values } = plan;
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
  return 'ok';
}

export function paintCombo(painter: ChartPainter): ChartPaintResult['status'] {
  const {
    hiddenSeries, paper, ctx, w, h, result, numberSettings, showLabels, fmt, unitFmt,
    text, line, label, seriesLabel, interactive, color, rowColor,
    activeSeriesIndices, vRange, plot, pw, ph, rightPad, drawRefLineHorizontal,
    drawLegend, plan,
  } = painter;
  const { points, series, values, percent } = plan;
  // Dual-axis combo: primary series as bars (left Y), secondary metric OR last column series as line (right Y)
  const hasSecondaryMetric = Boolean(result?.secondary && result.secondary.cells.length > 0);
  const barSeries = hasSecondaryMetric
    ? activeSeriesIndices
    : series.length > 1
      ? activeSeriesIndices.filter((j) => j < series.length - 1)
      : activeSeriesIndices;
  const lineSeriesIdx = !hasSecondaryMetric && series.length > 1 ? series.length - 1 : -1;
  const leftRange = vRange(barSeries);
  const projectLeft = (v: number): number =>
    plot.bottom - ((v - leftRange.low) / (leftRange.high - leftRange.low)) * ph;
  const zeroLeft = projectLeft(0);

  // Collect right-axis values
  const rightPercent = hasSecondaryMetric ? Boolean(result?.secondary?.percent) : percent;
  const lineLegendIndex = hasSecondaryMetric ? series.length : Math.max(0, lineSeriesIdx);
  const rightVals: (number | null)[] = points.map((_, i) => {
    if (hiddenSeries?.has(lineLegendIndex)) return null;
    if (hasSecondaryMetric) {
      const cell = result?.secondary?.cells[i];
      return chartCoordinate(cell, cell?.comparison?.percent || rightPercent);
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
  if (rightVals.some(v => v !== null && !Number.isFinite(v)) || !Number.isFinite(rightHigh - rightLow)) {
    text(w / 2, h / 2, localize('ui.charts.valueExceedsChartRangeView'), '#b16f72');
    return 'range';
  }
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
  points.forEach((row, i) => {
    barSeries.forEach((j, pos) => {
      const val = values[i]?.[j];
      if (val === null || val === undefined) return;
      const bw = (slot * 0.68) / barSeries.length;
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
    ...series.flatMap((key, j) => j === lineSeriesIdx ? [] : [{
      text: seriesLabel(key), color: color(j), index: j, hidden: hiddenSeries?.has(j),
    }]),
    {
      text: hasSecondaryMetric ? (result?.secondary?.label ?? '') : seriesLabel(series[Math.max(0, lineSeriesIdx)] ?? ''),
      color: SECONDARY_COLOR,
      index: lineLegendIndex,
      hidden: hiddenSeries?.has(lineLegendIndex),
    },
  ];
  drawLegend(legendItems);
  return 'ok';
}

export function paintCartesian(painter: ChartPainter): ChartPaintResult['status'] {
  const {
    ctx, h, plan, numberSettings, showLabels, hiddenSeries, unitFmt,
    text, line, label, seriesLabel, interactive, color, rowColor,
    activeSeriesIndices, range, plot, pw, ph, drawRefLineHorizontal, drawLegend,
  } = painter;
  const { points, series, values } = plan;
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
  return 'ok';
}
