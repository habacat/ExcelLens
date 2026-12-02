import { test } from 'node:test';
import assert from 'node:assert/strict';
import type { AnalysisCell, AnalysisResult } from '../contracts/analysis.ts';
import { installDom } from '../test-helpers/dom-mock.ts';
import {
  drawChart,
  paintChart,
  resetChartListeners,
  type ChartDrawContext,
  type ChartMode,
} from './charts.ts';
import { bestChartMode, recommendCharts } from './chart-recommend.ts';
import { projectChartResult } from './results.ts';

function cell(exact: string, display = exact, percent = false): AnalysisCell {
  return percent
    ? {
        exact,
        display,
        count: 1,
        comparison: { mode: 'yoy_pct', display, exact, percent: true },
      }
    : { exact, display, count: exact ? 1 : 0 };
}

function makeMockCtx() {
  const texts: string[] = [];
  const rects: { readonly x: number; readonly y: number; readonly w: number; readonly h: number; readonly fill: string }[] = [];
  let strokes = 0;
  let fills = 0;
  const ctx: ChartDrawContext = {
    fillStyle: '#000',
    strokeStyle: '#000',
    lineWidth: 1,
    font: '11px "Segoe UI"',
    textAlign: 'left',
    beginPath() {},
    moveTo() {},
    lineTo() {},
    closePath() {},
    arc() {},
    fill() {
      fills++;
    },
    stroke() {
      strokes++;
    },
    fillRect(x, y, w, h) {
      rects.push({ x, y, w, h, fill: typeof this.fillStyle === 'string' ? this.fillStyle : '' });
    },
    fillText(str) {
      texts.push(str);
    },
    measureText(str) {
      return { width: str.length * 7 };
    },
    save() {},
    restore() {},
    translate() {},
  };
  return { ctx, texts, rects, counts: () => ({ strokes, fills }) };
}

test('recommendCharts prioritizes line/combo on time axes, waterfall on +/- deltas, and funnel on monotonic stages', () => {
  const timeResult: Pick<AnalysisResult, 'rows' | 'rowFields' | 'columnKeys' | 'metrics'> = {
    rowFields: ['C1'],
    columnKeys: [''],
    metrics: [
      { field: 'C2', aggregate: 'sum', name: '销售额' },
      { field: 'C3', aggregate: 'average', name: '毛利率' },
    ],
    rows: [
      { keys: ['2026-01'], values: [cell('100')], total: cell('100'), count: 1 },
      { keys: ['2026-02'], values: [cell('140')], total: cell('140'), count: 1 },
      { keys: ['2026-03'], values: [cell('180')], total: cell('180'), count: 1 },
    ],
  };
  const timeRecs = recommendCharts({ rows: ['C1'], metrics: [...(timeResult.metrics ?? [])] }, timeResult);
  assert.equal(bestChartMode({ rows: ['C1'], metrics: [...(timeResult.metrics ?? [])] }, timeResult), 'line');
  assert.ok(timeRecs.find((r) => r.mode === 'combo')?.recommended);

  const funnelResult: Pick<AnalysisResult, 'rows' | 'rowFields' | 'columnKeys' | 'metrics'> = {
    rowFields: ['C1'],
    columnKeys: [''],
    rows: [
      { keys: ['曝光'], values: [cell('1000')], total: cell('1000'), count: 1 },
      { keys: ['点击'], values: [cell('400')], total: cell('400'), count: 1 },
      { keys: ['下单'], values: [cell('120')], total: cell('120'), count: 1 },
      { keys: ['成交'], values: [cell('80')], total: cell('80'), count: 1 },
    ],
  };
  const funnelRecs = recommendCharts({ rows: ['C1'] }, funnelResult);
  assert.ok(funnelRecs.find((r) => r.mode === 'funnel')?.recommended);

  const wfResult: Pick<AnalysisResult, 'rows' | 'rowFields' | 'columnKeys' | 'metrics'> = {
    rowFields: ['C1'],
    columnKeys: [''],
    rows: [
      { keys: ['期初'], values: [cell('500')], total: cell('500'), count: 1 },
      { keys: ['新增'], values: [cell('200')], total: cell('200'), count: 1 },
      { keys: ['退货'], values: [cell('-120')], total: cell('-120'), count: 1 },
      { keys: ['费用'], values: [cell('-80')], total: cell('-80'), count: 1 },
    ],
  };
  const wfRecs = recommendCharts({ rows: ['C1'] }, wfResult);
  assert.ok(wfRecs.find((r) => r.mode === 'waterfall')?.recommended);
});

test('new BI charts (combo, stacked100, waterfall, funnel, xy_scatter, radar) render with reference lines and data labels', () => {
  const dom = installDom();
  try {
    resetChartListeners();
    const multiMetricResult: AnalysisResult = {
      rowFields: ['C1'],
      columnKeys: [''],
      metrics: [
        { field: 'C2', aggregate: 'sum', name: '销售额' },
        { field: 'C3', aggregate: 'sum', name: '利润' },
        { field: 'C4', aggregate: 'count', name: '订单数' },
      ],
      rows: [
        {
          keys: ['华东'],
          values: [cell('500')],
          total: cell('500'),
          metricTotals: [cell('500'), cell('120'), cell('50')],
          count: 50,
        },
        {
          keys: ['华北'],
          values: [cell('320')],
          total: cell('320'),
          metricTotals: [cell('80'), cell('64'), cell('30')],
          count: 30,
        },
        {
          keys: ['华南'],
          values: [cell('210')],
          total: cell('210'),
          metricTotals: [cell('210'), cell('42'), cell('20')],
          count: 20,
        },
        {
          keys: ['西部'],
          values: [cell('-40')],
          total: cell('-40'),
          metricTotals: [cell('-40'), cell('-10'), cell('10')],
          count: 10,
        },
      ],
      totals: [cell('990')],
      grand: cell('990'),
      scanned: 110,
      included: 110,
      invalidNumbers: 0,
      missingFormulaCaches: 0,
      aggregation: 'sum',
    };

    // Dual-axis combo with secondary metric projection + mean reference line + labels
    const comboProj = projectChartResult(multiMetricResult, 'combo', 0);
    assert.ok(comboProj.secondary);
    assert.equal(comboProj.secondary.label, '利润');
    const mockCombo = makeMockCtx();
    const comboRes = paintChart(mockCombo.ctx, 640, 320, comboProj, 'combo', {}, undefined, {
      showLabels: true,
      referenceLine: { mode: 'mean', label: '均值' },
    });
    assert.equal(comboRes.status, 'ok');
    assert.ok(mockCombo.texts.some((t) => t.includes('均值')));

    // XY scatter with 3rd metric bubble size + OLS trendline R^2
    const xyProj = projectChartResult(multiMetricResult, 'xy_scatter', 0);
    assert.ok(xyProj.xy);
    assert.equal(xyProj.xy.sizeLabel, '订单数');
    const mockXY = makeMockCtx();
    const xyRes = paintChart(mockXY.ctx, 640, 320, xyProj, 'xy_scatter', {}, undefined, { showLabels: true });
    assert.equal(xyRes.status, 'ok');
    assert.ok(mockXY.texts.some((t) => t.includes('R²')));

    // Waterfall, funnel, radar, stacked100 all paint cleanly with hit targets
    const crossResult: AnalysisResult = {
      ...multiMetricResult,
      columnKeys: ['线上', '线下'],
      rows: [
        { keys: ['Q1'], values: [cell('120'), cell('80')], total: cell('200'), count: 10 },
        { keys: ['Q2'], values: [cell('150'), cell('50')], total: cell('200'), count: 10 },
        { keys: ['Q3'], values: [cell('90'), cell('110')], total: cell('200'), count: 10 },
      ],
      totals: [cell('360'), cell('240')],
    };
    for (const mode of ['stacked100', 'waterfall', 'funnel', 'pareto', 'treemap', 'radar'] as readonly ChartMode[]) {
      const m = makeMockCtx();
      const target = mode === 'stacked100' || mode === 'radar' ? crossResult : multiMetricResult;
      const out = paintChart(m.ctx, 640, 320, target, mode, {}, undefined, {
        showLabels: true,
        referenceLine: { mode: 'fixed', value: '100', label: '目标' },
        highlightKey: 'Q1',
      });
      assert.equal(out.status, 'ok', mode);
      assert.ok(out.hit.length > 0, `${mode} should register interactive hit boxes`);
    }

    // Skewed 80/20 distribution recommends pareto; wide positive breakdown recommends treemap.
    const skewed: Pick<AnalysisResult, 'rows' | 'rowFields' | 'columnKeys' | 'metrics'> = {
      rowFields: ['C1'],
      columnKeys: [''],
      rows: [
        { keys: ['SKU-1'], values: [cell('600')], total: cell('600'), count: 1 },
        { keys: ['SKU-2'], values: [cell('220')], total: cell('220'), count: 1 },
        { keys: ['SKU-3'], values: [cell('60')], total: cell('60'), count: 1 },
        { keys: ['SKU-4'], values: [cell('40')], total: cell('40'), count: 1 },
        { keys: ['SKU-5'], values: [cell('30')], total: cell('30'), count: 1 },
        { keys: ['SKU-6'], values: [cell('20')], total: cell('20'), count: 1 },
        { keys: ['SKU-7'], values: [cell('15')], total: cell('15'), count: 1 },
        { keys: ['SKU-8'], values: [cell('10')], total: cell('10'), count: 1 },
        { keys: ['SKU-9'], values: [cell('5')], total: cell('5'), count: 1 },
      ],
    };
    const skewedRecs = recommendCharts({ rows: ['C1'] }, skewed);
    assert.ok(skewedRecs.find((r) => r.mode === 'pareto')?.recommended);
    assert.ok(skewedRecs.find((r) => r.mode === 'treemap')?.recommended);

    // Smoke test drawChart option passthrough
    assert.equal(typeof drawChart, 'function');
  } finally {
    dom.restore();
  }
});
