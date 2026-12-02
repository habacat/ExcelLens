import type { AnalysisDisplayOptions } from '../contracts/analysis.ts';
import { t as localize } from '../core/i18n.ts';
import type { ChartDrawContext, ChartPaintResult, ChartRenderOptions, ChartResultLike, ChartTheme } from './chart-types.ts';
import { createChartPainter, type ChartPainter } from './chart-painter.ts';
import { paintPie, paintFunnel, paintWaterfall, paintRadar } from './chart-paint-category.ts';
import { paintPareto, paintTreemap } from './chart-paint-advanced.ts';
import { paintScatter } from './chart-paint-scatter.ts';
import { paintHeatmap, paintHorizontal, paintCombo, paintCartesian } from './chart-paint-cartesian.ts';

function paintSeries(painter: ChartPainter): ChartPaintResult['status'] {
  switch (painter.plan.mode) {
    case 'pie':
    case 'donut': return paintPie(painter);
    case 'funnel': return paintFunnel(painter);
    case 'waterfall': return paintWaterfall(painter);
    case 'pareto': return paintPareto(painter);
    case 'treemap': return paintTreemap(painter);
    case 'xy_scatter': return paintScatter(painter);
    case 'radar': return paintRadar(painter);
    case 'heatmap':
      if (painter.plan.series.length > 1) return paintHeatmap(painter);
      return paintCartesian(painter);
    case 'horizontal': return paintHorizontal(painter);
    case 'combo': return paintCombo(painter);
    default: return paintCartesian(painter);
  }
}

export function paintChart(
  ctx: ChartDrawContext,
  w: number,
  h: number,
  result: ChartResultLike | null | undefined,
  mode = 'bar',
  theme?: Partial<ChartTheme>,
  numberSettings?: AnalysisDisplayOptions,
  options?: ChartRenderOptions,
): ChartPaintResult {
  const painter = createChartPainter(ctx, w, h, result, mode, theme, numberSettings, options);
  const { plan, text, range, hit, label, seriesLabel } = painter;
  const { points, series, values } = plan;
  if (!points.length) return { status: 'empty', hit: [], points, series };
  if (plan.mode !== 'xy_scatter' && (values.some(row => row.some(v => v !== null && !Number.isFinite(v))) ||
      !Number.isFinite(range.high - range.low) || range.high === range.low)) {
    text(w / 2, h / 2, localize('ui.charts.valueExceedsChartRangeView'), '#b16f72');
    return { status: 'range', hit: [], points, series };
  }
  const status = paintSeries(painter);
  if (status !== 'ok') return { status, hit: [], points, series };
  if (painter.scope) text(w / 2, h - 5, painter.scope, '#768a97', 'center', '10px "Segoe UI"');
  return { status, hit, points, series, label, seriesLabel, plan };
}
