import { test } from 'node:test';
import { paintChart } from './chart-paint.ts';
import { chartHitAt } from './chart-interaction.ts';
import { describeChart } from './chart-data.ts';
import { scatterTrend, squarifyTreemap } from './chart-layout.ts';
import assert from 'node:assert/strict';
import type { AnalysisCell } from '../contracts/analysis.ts';
import { installDom } from '../test-helpers/dom-mock.ts';
import {
  drawChart,
  drawSparkline,
  repaintActiveCharts,
  resetChartListeners,
  resizeCharts,
  type ChartResultLike,
} from './charts.ts';
import {
  DEFAULT_ANALYSIS_NUMBER_OPTIONS,
  setAnalysisNumberOptions,
} from './numbers.ts';

interface PaintedRect {
  readonly color: string;
  readonly x: number;
  readonly y: number;
  readonly w: number;
  readonly h: number;
}

interface PaintedText {
  readonly value: string;
  readonly color: string;
}

interface PaintedPath {
  readonly color: string;
  readonly points: readonly (readonly ['move' | 'line', number, number])[];
}

interface MockResizeObserverInstance {
  readonly callback: ResizeObserverCallback;
  readonly observed: Element[];
  observe(panel: Element): void;
  unobserve(): void;
  disconnect(): void;
}

function makeCell(exact: string, display: string = exact): AnalysisCell {
  return { exact, display, count: exact ? 1 : 0 };
}

function resultOf(values: readonly string[]): ChartResultLike {
  return {
    columnKeys: ['金额'],
    rows: values.map((exact, i) => ({
      keys: [String(i)],
      values: [{ exact, display: '0', count: exact ? 1 : 0 }],
    })),
  };
}

function setup({ observe = false }: { readonly observe?: boolean } = {}) {
  const dom = installDom();
  resetChartListeners();
  setAnalysisNumberOptions(DEFAULT_ANALYSIS_NUMBER_OPTIONS);

  let themed = false;
  const paint: string[] = [];
  const text: PaintedText[] = [];
  const lines: string[] = [];
  const variables: Record<string, string> = {};
  const rects: PaintedRect[] = [];
  const paths: PaintedPath[] = [];
  const arcs: (readonly number[])[] = [];
  let current: (readonly ['move' | 'line', number, number])[] = [];

  const context = {
    fillStyle: '',
    strokeStyle: '',
    lineWidth: 1,
    font: '11px "Segoe UI"',
    textAlign: 'left' as CanvasTextAlign,
    setTransform() {},
    clearRect() {},
    save() {},
    restore() {},
    translate() {},
    fillRect(x: number, y: number, w: number, h: number) {
      paint.push(this.fillStyle);
      rects.push({ color: this.fillStyle, x, y, w, h });
    },
    fillText(value: string) {
      text.push({ value, color: this.fillStyle });
    },
    measureText(value: string) {
      return { width: value.length * 7 };
    },
    beginPath() {
      current = [];
    },
    moveTo(x: number, y: number) {
      current.push(['move', x, y]);
    },
    lineTo(x: number, y: number) {
      current.push(['line', x, y]);
    },
    stroke() {
      lines.push(this.strokeStyle);
      paths.push({ color: this.strokeStyle, points: current });
    },
    arc(x: number, y: number, r: number, start: number, end: number) {
      arcs.push([x, y, r, start, end]);
    },
    closePath() {},
    fill() {},
  };

  const root = document.createElement('div');
  root.id = 'analysisRoot';
  const panel = document.createElement('div');
  panel.className = 'analysis-panel';
  const wrap = document.createElement('div');
  const tip = document.createElement('div');
  tip.className = 'analysis-chart-tooltip';
  tip.hidden = true;
  tip.getBoundingClientRect = () =>
    ({
      x: 0,
      y: 0,
      left: 0,
      top: 0,
      right: 220,
      bottom: 40,
      width: 220,
      height: 40,
      toJSON() {
        return this;
      },
    }) satisfies DOMRect;
  const canvas = document.createElement('canvas');
  wrap.append(canvas, tip);
  panel.append(wrap);
  root.append(panel);
  document.body.append(root);

  const defaultRect = (): DOMRect => ({
    x: 0,
    y: 0,
    left: 0,
    top: 0,
    right: 640,
    bottom: 300,
    width: 640,
    height: 300,
    toJSON() {
      return this;
    },
  });
  wrap.getBoundingClientRect = defaultRect;
  canvas.getBoundingClientRect = defaultRect;
  let visibleRects = true;
  Object.defineProperty(canvas, 'getClientRects', {
    value: () => (visibleRects ? [defaultRect()] : []),
    configurable: true,
    writable: true,
  });
  Object.defineProperty(canvas, 'getContext', {
    value: () => context,
    configurable: true,
    writable: true,
  });

  const frames: FrameRequestCallback[] = [];
  const observers: MockResizeObserverInstance[] = [];

  Object.defineProperty(globalThis, 'requestAnimationFrame', {
    value: (fn: FrameRequestCallback): number => {
      frames.push(fn);
      return frames.length;
    },
    configurable: true,
    writable: true,
  });
  Object.defineProperty(window, 'requestAnimationFrame', {
    value: globalThis.requestAnimationFrame,
    configurable: true,
    writable: true,
  });
  Object.defineProperty(globalThis, 'getComputedStyle', {
    value: () => ({
      getPropertyValue: (name: string) => variables[name] ?? '',
    }),
    configurable: true,
    writable: true,
  });
  Object.defineProperty(window, 'getComputedStyle', {
    value: globalThis.getComputedStyle,
    configurable: true,
    writable: true,
  });

  if (observe) {
    class MockObserver implements MockResizeObserverInstance {
      readonly callback: ResizeObserverCallback;
      readonly observed: Element[] = [];
      constructor(cb: ResizeObserverCallback) {
        this.callback = cb;
        observers.push(this);
      }
      observe(el: Element): void {
        this.observed.push(el);
      }
      unobserve(): void {}
      disconnect(): void {}
    }
    Object.defineProperty(globalThis, 'ResizeObserver', {
      value: MockObserver,
      configurable: true,
      writable: true,
    });
    Object.defineProperty(window, 'ResizeObserver', {
      value: MockObserver,
      configurable: true,
      writable: true,
    });
  } else {
    Object.defineProperty(globalThis, 'ResizeObserver', {
      value: undefined,
      configurable: true,
      writable: true,
    });
    Object.defineProperty(window, 'ResizeObserver', {
      value: undefined,
      configurable: true,
      writable: true,
    });
  }

  const origHasAttribute = document.documentElement.hasAttribute.bind(document.documentElement);
  document.documentElement.hasAttribute = (name: string): boolean => {
    if (name === 'data-reading-preset') return themed;
    return origHasAttribute(name);
  };

  const result: ChartResultLike = {
    columnKeys: ['金额'],
    rows: [{ keys: ['样本'], values: [makeCell('10')] }],
  };
  const original = JSON.stringify(result);

  return {
    canvas,
    panel,
    result,
    original,
    paint,
    text,
    lines,
    variables,
    rects,
    paths,
    arcs,
    tip,
    frames,
    observers,
    setVisibleRects: (v: boolean) => {
      visibleRects = v;
    },
    changeTheme: (value: boolean) => {
      themed = value;
      document.dispatchEvent(new Event('excellens:readingchange'));
    },
    changeNumbers: (options: typeof DEFAULT_ANALYSIS_NUMBER_OPTIONS) => {
      setAnalysisNumberOptions(options);
      document.dispatchEvent(new Event('excellens:analysisnumberchange'));
    },
    restore: () => {
      resetChartListeners();
      setAnalysisNumberOptions(DEFAULT_ANALYSIS_NUMBER_OPTIONS);
      dom.restore();
    },
  };
}

test('snapshot mini trends preserve gaps and use a shared normalized range without overflowing the canvas', () => {
  const h = setup();
  try {
    const domain = [makeCell('-1e308'), makeCell('1e308')];
    drawSparkline(h.canvas, [makeCell('-1e308'), null, makeCell('1e308')], domain);
    const path = h.paths.at(-1);
    assert.ok(path);
    assert.equal(path.points.length, 2);
    assert.ok(path.points.every((p) => p[0] === 'move'));
    assert.ok(path.points.every((p) => Number.isFinite(p[1]) && Number.isFinite(p[2])));
    assert.equal(h.arcs.length, 2, 'isolated finite points must remain visible across gaps');

    drawSparkline(h.canvas, [makeCell('1/3')], [makeCell('1/3'), makeCell('2/3')]);
    const arcsAfter: readonly (readonly number[])[] = h.arcs;
    assert.ok(arcsAfter.length > 0);
    assert.equal(h.text.length, 0);
  } finally {
    h.restore();
  }
});

test('snapshot mini trends show a range failure for underflow or overflow instead of fabricating zero', () => {
  const h = setup();
  try {
    drawSparkline(h.canvas, [{ exact: '1e999', display: '99', count: 1 }]);
    assert.ok(h.text.some((t) => t.value.includes('绘图范围')));
    assert.equal(h.paths.length, 0);
  } finally {
    h.restore();
  }
});

test('panel and window resizing coalesce one repaint, adapt backing pixels and preserve exact results and drill keys', () => {
  const h = setup({ observe: true });
  try {
    const picked: (readonly string[])[] = [];
    drawChart(h.canvas, h.result, 'bar', (keys) => picked.push(keys));
    assert.equal(h.observers.length, 1);
    assert.deepEqual(h.observers[0]?.observed, [h.panel]);

    h.paint.length = 0;
    h.rects.length = 0;
    Object.defineProperty(window, 'devicePixelRatio', { value: 2, configurable: true, writable: true });
    h.canvas.getBoundingClientRect = () => ({
      x: 0,
      y: 0,
      left: 0,
      top: 0,
      right: 320,
      bottom: 200,
      width: 320,
      height: 200,
      toJSON() {
        return this;
      },
    });
    const observer = h.observers[0];
    assert.ok(observer);
    for (let i = 0; i < 20; i++) {
      resizeCharts();
      observer.callback([], observer);
    }
    assert.equal(h.frames.length, 1);
    assert.equal(h.paint.length, 0);
    h.frames.shift()?.(0);
    assert.equal(h.canvas.width, 640);
    assert.equal(h.canvas.height, 400);
    assert.equal(h.paint.length, 2);

    const bar = h.rects.find((r) => r.color === '#287b78');
    assert.ok(bar);
    const clickEv = new Event('click') as PointerEvent;
    Object.defineProperty(clickEv, 'clientX', { value: bar.x + bar.w / 2 });
    Object.defineProperty(clickEv, 'clientY', { value: bar.y + bar.h / 2 });
    h.canvas.onclick?.(clickEv);
    assert.deepEqual(picked, [['样本']]);
    assert.equal(JSON.stringify(h.result), h.original);

    h.setVisibleRects(false);
    h.paint.length = 0;
    observer.callback([], observer);
    h.frames.shift()?.(0);
    assert.equal(h.paint.length, 0);
    assert.equal(h.canvas.width, 640);
  } finally {
    h.restore();
  }
});

test('comparison charts plot exact derived ratios with percentage axes and never turn undefined ratios into zero', () => {
  const h = setup();
  try {
    const selected: (readonly string[])[] = [];
    const result: ChartResultLike = {
      columnKeys: ['金额'],
      rows: [
        {
          keys: ['A'],
          values: [
            {
              exact: '9007199254740993.31',
              display: '9007199254740993.31',
              count: 1,
              comparison: {
                mode: 'percent_grand',
                exact: '1/4',
                display: '25.00%',
                percent: true,
                numerator: '1',
                denominator: '4',
              },
            },
          ],
        },
        {
          keys: ['B'],
          values: [
            {
              exact: '0',
              display: '0.00',
              count: 1,
              comparison: {
                mode: 'percent_grand',
                exact: '',
                display: '分母为0',
                status: 'zero_denominator',
                percent: true,
              },
            },
          ],
        },
        {
          keys: ['C'],
          values: [
            {
              exact: '9',
              display: '9.00',
              count: 1,
              comparison: {
                mode: 'percent_grand',
                exact: '3/4',
                display: '75.00%',
                percent: true,
                numerator: '3',
                denominator: '4',
              },
            },
          ],
        },
      ],
    };
    const original = JSON.stringify(result);
    drawChart(h.canvas, result, 'line', (keys) => selected.push(keys));
    assert.equal(h.arcs.length, 2);
    assert.ok(h.text.some((item) => item.value.endsWith("%")));
    assert.ok(!h.text.some((item) => item.value.includes('9.01e+15')));

    const firstArc = h.arcs[0];
    assert.ok(firstArc);
    const ev = new Event('mousemove') as PointerEvent;
    Object.defineProperty(ev, 'clientX', { value: firstArc[0] });
    Object.defineProperty(ev, 'clientY', { value: firstArc[1] });
    h.canvas.onmousemove?.(ev);
    assert.match(h.tip.textContent, /25.00%/);
    assert.match(h.tip.textContent, /精确比值：1\/4/);
    assert.match(h.tip.textContent, /本分组原始聚合：9007199254740993.31/);
    h.canvas.onclick?.(ev);
    assert.equal(selected[0]?.[0], 'A');
    assert.equal(JSON.stringify(result), original);
  } finally {
    h.restore();
  }
});

test('existing charts repaint paper and labels on preset changes and restore the original palette without changing results', () => {
  const h = setup();
  try {
    drawChart(h.canvas, h.result);
    assert.equal(h.paint[0], '#fff');
    assert.ok(h.text.some((t) => t.color === '#92a0ac'));
    assert.ok(h.lines.includes('#e8eef1'));

    Object.assign(h.variables, {
      '--surface': '#2e333a',
      '--ink': '#dce2e8',
      '--muted': '#abb5bf',
      '--line-soft': '#39424c',
    });
    h.paint.length = 0;
    h.text.length = 0;
    h.lines.length = 0;
    h.changeTheme(true);
    assert.equal(h.paint[0], '#2e333a');
    assert.ok(h.text.every((t) => t.color === '#abb5bf'));
    assert.ok(h.lines.every((c) => c === '#39424c'));
    assert.ok(h.paint.includes('#287b78'), 'series colors must remain distinct from page chrome');

    h.paint.length = 0;
    h.text.length = 0;
    h.lines.length = 0;
    for (const k of Object.keys(h.variables)) Reflect.deleteProperty(h.variables, k);
    h.changeTheme(false);
    assert.equal(h.paint[0], '#fff');
    assert.ok(h.text.some((t) => t.color === '#92a0ac'));
    assert.equal(JSON.stringify(h.result), h.original);
  } finally {
    h.restore();
  }
});

test('a hidden chart retains its drawable data but theme changes do not resize it', () => {
  const h = setup();
  try {
    drawChart(h.canvas, h.result);
    h.setVisibleRects(false);
    h.paint.length = 0;
    h.changeTheme(true);
    assert.deepEqual(h.paint, []);
    assert.equal(h.canvas.width, 640);
    assert.equal(h.canvas.height, 300);
  } finally {
    h.restore();
  }
});

test('fractions draw from exact values; missing data leaves holes in bars, points and line segments', () => {
  const h = setup();
  try {
    const result = resultOf(['1/3', '', '2/3']);
    drawChart(h.canvas, result, 'bar');
    const bars = h.rects.filter((x) => x.color === '#287b78');
    assert.equal(bars.length, 2);
    assert.ok(bars[0] && bars[1] && Math.abs(bars[1].h / bars[0].h - 2) < 1e-12);

    drawChart(h.canvas, result, 'line');
    assert.equal(h.arcs.length, 2);
    const strokes = h.paths.filter((x) => x.color === '#287b78');
    assert.equal(strokes.length, 2);
    assert.ok(strokes.every((p) => p.points.length === 1 && p.points[0]?.[0] === 'move'));

    const pick = drawChart(h.canvas, result, 'scatter');
    assert.ok(pick);
    const ev = new Event('mousemove') as MouseEvent;
    Object.defineProperty(ev, 'clientX', { value: 340 });
    Object.defineProperty(ev, 'clientY', { value: 150 });
    assert.equal(pick(ev), null);
    assert.equal(result.rows[0]?.values[0]?.exact, '1/3');
  } finally {
    h.restore();
  }
});

test('tiny negative values keep their scale; long rational components are approximated without Infinity divided by Infinity', () => {
  const h = setup();
  try {
    drawChart(h.canvas, resultOf(['-0.0000000000001']), 'bar');
    const bar = h.rects.find((x) => x.color === '#287b78');
    assert.ok(bar && bar.h > 200);
    assert.ok(h.text.some((t) => t.value.includes('e-13')));

    h.rects.length = 0;
    drawChart(h.canvas, resultOf([`1${'0'.repeat(400)}/3${'0'.repeat(400)}`]), 'bar');
    assert.ok(h.rects.some((x) => x.color === '#287b78' && x.h > 200));
  } finally {
    h.restore();
  }
});

test('unrepresentable values refuse drawing and remove old interactions; missing heatmap cells remain blank', () => {
  const h = setup();
  try {
    drawChart(h.canvas, h.result);
    h.rects.length = 0;
    drawChart(h.canvas, resultOf(['1e400']));
    assert.equal(h.canvas.onclick, null);
    assert.ok(h.text.some((t) => t.value.includes('超出图表范围')));
    assert.equal(h.rects.length, 1);

    h.rects.length = 0;
    drawChart(
      h.canvas,
      {
        columnKeys: ['a', 'b'],
        rows: [{ keys: ['一'], values: [makeCell(''), makeCell('0')] }],
      },
      'heatmap',
    );
    assert.equal(h.rects.length, 2, 'only background and the real zero are painted');
  } finally {
    h.restore();
  }
});

test('limited donut totals and chart series show their actual plotted scope', () => {
  const h = setup();
  try {
    const result: ChartResultLike = {
      ...resultOf(Array<string>(25).fill('1')),
      columnKeys: ['金额', '数量'],
    };
    drawChart(h.canvas, result, 'donut');
    assert.ok(h.text.some((t) => t.value === '已绘制合计'));
    assert.ok(h.text.some((t) => t.value.includes('16 个正值分类') && t.value.includes('第1系列')));
    assert.ok(!h.text.some((t) => t.value === '汇总合计'));

    h.text.length = 0;
    drawChart(h.canvas, result, 'horizontal');
    assert.ok(h.text.some((t) => t.value.includes('24/25') && t.value.includes('1/2')));
  } finally {
    h.restore();
  }
});

test('empty groups, literal labels and totals stay distinct; exact tooltips repaint preferences without changing drill keys', () => {
  const h = setup();
  try {
    const value = makeCell('9007199254741015.11');
    const result: ChartResultLike = {
      columnField: 'C2',
      columnKeys: ['', '（空白）'],
      rows: [[''], ['（空白）'], []].map((keys) => ({
        keys,
        values: [value, makeCell('1', '1.00')],
      })),
    };
    const before = JSON.stringify(result);
    const picked: { readonly keys: readonly string[]; readonly column: string }[] = [];
    drawChart(h.canvas, result, 'bar', (keys, column) => picked.push({ keys, column }));
    for (const label of ['空白值', '（空白）', '总计', '空白列']) {
      assert.ok(
        h.text.some((t) => t.value === label),
        label,
      );
    }

    const bar = h.rects.find((rect) => rect.color === '#287b78');
    assert.ok(bar);
    const ev = new Event('mousemove') as PointerEvent;
    Object.defineProperty(ev, 'clientX', { value: bar.x + bar.w / 2 });
    Object.defineProperty(ev, 'clientY', { value: bar.y + bar.h / 2 });
    h.canvas.onmousemove?.(ev);
    assert.ok(h.tip.textContent.startsWith('空白值 · 空白列：9.01e+15'));
    assert.ok(h.tip.textContent.includes(value.exact));
    h.canvas.onclick?.(ev);
    assert.deepEqual(picked, [{ keys: [''], column: '' }]);

    h.changeNumbers({ ...DEFAULT_ANALYSIS_NUMBER_OPTIONS, scientific: false });
    h.canvas.onmousemove?.(ev);
    assert.ok(h.tip.textContent.includes('9,007,199,254,741,015.11'));
    assert.equal(JSON.stringify(result), before);
    h.canvas.onclick?.(ev);
    assert.deepEqual(picked[1], { keys: [''], column: '' });
  } finally {
    h.restore();
  }
});

test('scatter axes and trend stay finite across opposite extreme values', () => {
  const h = setup();
  try {
    const rows = ['-1e308', '0', '1e308'].map(value => ({
      keys: [value], values: [makeCell(value), makeCell(value)],
    }));
    drawChart(h.canvas, { rows, columnKeys: ['x', 'y'] }, 'xy_scatter');
    assert.equal(h.arcs.length, 3);
    assert.ok(h.arcs.every(arc => arc.every(Number.isFinite)));
    assert.ok(h.text.some(t => t.value.includes('1.000')));
  } finally {
    h.restore();
  }
});

test('percent coordinates that overflow remain unrepresentable in the drawing description', () => {
  const cell: AnalysisCell = {
    ...makeCell('1'), comparison: { mode: 'percent_grand', exact: '1e308', display: '', status: '', percent: true },
  };
  const chart = { rows: [{ keys: [], values: [cell] }], columnKeys: ['value'] };
  assert.equal(describeChart(chart, 'bar').unrepresentable, true);
  assert.equal(describeChart({ ...chart, xy: { xLabel: 'x', yLabel: 'y', points: [{ x: cell, y: cell }] } }, 'xy_scatter').unrepresentable, true);
});

test('donut holes exclude the wedge and later legend boxes take pointer precedence', () => {
  const wedge = { pie: true, cx: 0, cy: 0, r: 10, inner: 3, from: Math.PI, to: Math.PI * 1.5, row: 0, col: 0 } as const;
  const legend = { legend: true, x: -6, y: -6, w: 2, h: 2, seriesIndex: 1 } as const;
  assert.equal(chartHitAt([wedge], -1, -1), null);
  assert.equal(chartHitAt([wedge], -5, -5), wedge);
  assert.equal(chartHitAt([wedge, legend], -5, -5), legend);
});

test('all combo series can be hidden and restored through their legends', () => {
  const h = setup();
  try {
    const ctx = h.canvas.getContext('2d');
    assert.ok(ctx);
    const data = { columnKeys: ['bars', 'line'], rows: [{ keys: ['one'], values: [makeCell('1'), makeCell('2')] }] };
    for (const mode of ['bar', 'combo']) {
      const hidden = paintChart(ctx, 480, 300, data, mode, {}, undefined, { hiddenSeries: new Set([0, 1]) });
      assert.deepEqual(hidden.hit.flatMap(b => b.legend ? [b.seriesIndex] : []), [0, 1]);
      assert.ok(hidden.hit.every(b => b.legend));
      const visible = paintChart(ctx, 480, 300, data, mode, {}, undefined, { hiddenSeries: new Set([0]) });
      assert.deepEqual(visible.hit.filter(b => !b.legend).map(b => b.col), [1]);
    }
  } finally {
    h.restore();
  }
});

test('scatterTrend clips regression line against plot rectangle without distorting slope', () => {
  // Four normalized points whose exact OLS slope is 15/13 (~1.15384615), passing through (0.5, 0.5).
  // Clamping y(0) and y(1) independently used to distort the rendered slope to 1.0.
  const four = [
    { x: 0.2, y: 0.1 },
    { x: 0.3, y: 0.35 },
    { x: 0.7, y: 0.65 },
    { x: 0.8, y: 0.9 },
  ];
  const expectedSlope = 15 / 13;
  const line = scatterTrend(four);
  assert.ok(line);
  assert.ok(Math.abs(line.y0 - 0) < 1e-12);
  assert.ok(Math.abs(line.y1 - 1) < 1e-12);
  assert.ok(Math.abs(line.x0 - 1 / 15) < 1e-12);
  assert.ok(Math.abs(line.x1 - 14 / 15) < 1e-12);
  const drawnSlope = (line.y1 - line.y0) / (line.x1 - line.x0);
  assert.ok(Math.abs(drawnSlope - expectedSlope) < 1e-12, `slope ${drawnSlope} != ${expectedSlope}`);

  // Steep negative slope (-2 through (0.5, 0.5)) clips top/bottom at x = 0.25 and x = 0.75.
  const neg = scatterTrend([
    { x: 0.3, y: 0.9 },
    { x: 0.5, y: 0.5 },
    { x: 0.7, y: 0.1 },
  ]);
  assert.ok(neg);
  assert.ok(Math.abs(neg.x0 - 0.25) < 1e-12 && Math.abs(neg.y0 - 1) < 1e-12);
  assert.ok(Math.abs(neg.x1 - 0.75) < 1e-12 && Math.abs(neg.y1 - 0) < 1e-12);

  // One-sided clip: enters bottom edge at x = 0.4 and exits right edge at y = 0.8 (slope = 4/3).
  const oneSide = scatterTrend([
    { x: 0.55, y: 0.2 },
    { x: 0.7, y: 0.4 },
    { x: 0.85, y: 0.6 },
  ]);
  assert.ok(oneSide);
  assert.ok(Math.abs(oneSide.x0 - 0.4) < 1e-12 && Math.abs(oneSide.y0 - 0) < 1e-12);
  assert.ok(Math.abs(oneSide.x1 - 1) < 1e-12 && Math.abs(oneSide.y1 - 0.8) < 1e-12);

  // Horizontal line preserves constant y across [0, 1] and leaves r2 null.
  const flat = scatterTrend([
    { x: 0.1, y: 0.3 },
    { x: 0.5, y: 0.3 },
    { x: 0.9, y: 0.3 },
  ]);
  assert.ok(flat);
  assert.deepEqual(flat, { x0: 0, y0: 0.3, x1: 1, y1: 0.3, r2: null });

  // Out-of-bounds regression line missing [0, 1]^2 returns null.
  assert.equal(
    scatterTrend([
      { x: 2, y: 2 },
      { x: 3, y: 2 },
      { x: 4, y: 2 },
    ]),
    null,
  );
});

test('squarifyTreemap conserves area without overlap and survives extreme 1e308 magnitudes', () => {
  const bounds = { x: 10, y: 20, w: 400, h: 200 };
  const boxes = squarifyTreemap(
    [
      { index: 0, value: 1e308 },
      { index: 1, value: 5e307 },
      { index: 2, value: 3e307 },
      { index: 3, value: 2e307 },
    ],
    bounds,
  );
  assert.equal(boxes.length, 4);
  const totalArea = boxes.reduce((sum, b) => sum + b.w * b.h, 0);
  assert.ok(Math.abs(totalArea - bounds.w * bounds.h) < 1e-6);
  for (let i = 0; i < boxes.length; i++) {
    const a = boxes[i];
    if (!a) throw new Error('missing treemap box');
    assert.ok(a.x >= bounds.x - 1e-9 && a.y >= bounds.y - 1e-9);
    assert.ok(a.x + a.w <= bounds.x + bounds.w + 1e-9 && a.y + a.h <= bounds.y + bounds.h + 1e-9);
    for (let j = i + 1; j < boxes.length; j++) {
      const b = boxes[j];
      if (!b) throw new Error('missing treemap box');
      const overlapX: number = Math.min(a.x + a.w, b.x + b.w) - Math.max(a.x, b.x);
      const overlapY: number = Math.min(a.y + a.h, b.y + b.h) - Math.max(a.y, b.y);
      assert.equal(overlapX <= 1e-9 || overlapY <= 1e-9, true, 'treemap tiles must not overlap');
    }
  }
});

test('pareto and treemap render interactive shapes and block false drill clicks on synthetic Other rows', () => {
  const h = setup();
  try {
    const picked: (readonly string[])[] = [];
    const data: ChartResultLike = {
      columnKeys: ['金额'],
      rows: [
        { keys: ['A'], values: [makeCell('500')] },
        { keys: ['B'], values: [makeCell('300')] },
        { keys: ['C'], values: [makeCell('120')] },
        { keys: ['其他'], values: [makeCell('80')], isOther: true, otherCount: 4 },
      ],
    };
    const ctx = h.canvas.getContext('2d');
    assert.ok(ctx);

    const pareto = paintChart(ctx, 640, 300, data, 'pareto', {}, undefined, { showLabels: true });
    assert.equal(pareto.status, 'ok');
    assert.equal(pareto.hit.length, 4);
    assert.ok(h.text.some((t) => t.value === '80%'));
    assert.ok(h.text.some((t) => t.value === '100%'));

    drawChart(h.canvas, data, 'treemap', (keys) => picked.push(keys));
    const drawn = paintChart(ctx, 640, 300, data, 'treemap', {}, undefined, { showLabels: true });
    assert.equal(drawn.status, 'ok');
    assert.equal(drawn.hit.length, 4);
    const otherHit = drawn.hit.find((box) => !box.pie && !box.legend && box.row === 3);
    assert.ok(otherHit && !otherHit.pie && !otherHit.legend);
    assert.ok(otherHit.tipText?.includes('4'));

    // Clicking the synthetic Other tile must not trigger false source drill-through.
    const ev = new Event('click') as PointerEvent;
    Object.defineProperty(ev, 'clientX', { value: otherHit.x + otherHit.w / 2 });
    Object.defineProperty(ev, 'clientY', { value: otherHit.y + otherHit.h / 2 });
    h.canvas.onclick?.(ev);
    assert.deepEqual(picked, []);

    // Clicking a regular category tile still drills normally.
    const firstHit = drawn.hit.find((box) => !box.pie && !box.legend && box.row === 0);
    assert.ok(firstHit && !firstHit.pie && !firstHit.legend);
    const evFirst = new Event('click') as PointerEvent;
    Object.defineProperty(evFirst, 'clientX', { value: firstHit.x + firstHit.w / 2 });
    Object.defineProperty(evFirst, 'clientY', { value: firstHit.y + firstHit.h / 2 });
    h.canvas.onclick?.(evFirst);
    assert.deepEqual(picked, [['A']]);
  } finally {
    h.restore();
  }
});

test('pareto and treemap sort all valid positive categories before applying capacity cap and use full-positive denominator', () => {
  const h = setup();
  try {
    // 50 categories in ascending / unsorted order:
    // - indices 0..4 are negative/zero (must be excluded without consuming the plotting cap)
    // - indices 5..47 have values 10..430 (step 10)
    // - index 48 = 9007199254740992, index 49 = 9007199254740993 (exact order beyond float64)
    // Using a second clean integer dataset first for exact closed-form denominator assertions.
    const rows = Array.from({ length: 50 }, (_, i) => {
      const val = i < 4 ? -(i + 1) * 10 : i === 4 ? 0 : (i - 4) * 10; // 45 positive rows: 10, 20, ..., 450
      return { keys: [`Cat-${String(i).padStart(2, '0')}`], values: [makeCell(String(val))] };
    });
    // Independent oracle: 45 valid positive values = 10 * (1 + 2 + ... + 45) = 10 * 1035 = 10350.
    const fullPositiveSum = 10350;
    // Top 24 positive values = 450, 440, ..., 220 (indices 49 down to 26), sum = 24 * (450 + 220) / 2 = 8040.
    const top24Sum = 8040;
    const expectedParetoCoverage = top24Sum / fullPositiveSum; // 8040 / 10350 ≈ 0.77681159
    // Top 36 positive values = 450, 440, ..., 100 (indices 49 down to 14), sum = 36 * (450 + 100) / 2 = 9900.
    const top36Sum = 9900;
    const expectedTreemapCoverage = top36Sum / fullPositiveSum; // 9900 / 10350 ≈ 0.95652174

    const data: ChartResultLike = { columnKeys: ['金额'], rows };
    const ctx = h.canvas.getContext('2d');
    assert.ok(ctx);

    // 1. Pareto sorts all 45 positive categories FIRST (highest at index 49), then takes top 24.
    const pDesc = describeChart(data, 'pareto');
    assert.equal(pDesc.totalRows, 50);
    assert.equal(pDesc.consideredRows, 50);
    assert.equal(pDesc.positiveRows, 45);
    assert.equal(pDesc.negativeExcluded, true);
    assert.equal(pDesc.denominatorScope, 'all_positive_in_result');
    assert.equal(pDesc.rowIndices.length, 24);
    assert.equal(pDesc.rowIndices[0], 49);
    assert.equal(pDesc.rowIndices[23], 26);
    assert.ok(Math.abs((pDesc.plottedPositiveShare ?? 0) - expectedParetoCoverage) < 1e-12);

    const picked: (readonly string[])[] = [];
    drawChart(h.canvas, data, 'pareto', (keys) => picked.push(keys));
    h.text.length = 0;
    const pareto = paintChart(ctx, 800, 360, data, 'pareto', {}, undefined, { showLabels: true });
    assert.equal(pareto.status, 'ok');
    assert.equal(pareto.hit.length, 24);
    const bar0 = pareto.hit[0];
    const barLast = pareto.hit[23];
    assert.ok(bar0 && !bar0.pie && !bar0.legend && bar0.row === 49);
    assert.ok(barLast && !barLast.pie && !barLast.legend && barLast.row === 26);
    // Bar 0 share = 450 / 10350 = 4.3478% (NOT 450 / 8040 = 5.6%!), final cumulative = 77.7% (NOT 100.0%!).
    assert.ok(bar0.tipText?.includes('4.3%'), bar0.tipText);
    assert.ok(barLast.tipText?.includes('77.7%'), barLast.tipText);
    assert.ok(!barLast.tipText?.includes('100.0%'), barLast.tipText);
    // Scope annotation explicitly communicates full-positive denominator and 77.7% plotted share.
    assert.ok(h.text.some((t) => t.value.includes('45') && t.value.includes('24') && t.value.includes('77.7%')));
    // Clicking bar 0 drills into the real original row #49 ('Cat-49').
    const clickEv = new Event('click') as PointerEvent;
    Object.defineProperty(clickEv, 'clientX', { value: bar0.x + bar0.w / 2 });
    Object.defineProperty(clickEv, 'clientY', { value: bar0.y + bar0.h / 2 });
    h.canvas.onclick?.(clickEv);
    assert.deepEqual(picked, [['Cat-49']]);

    // 2. Treemap sorts all 45 positive categories FIRST, then takes top 36 and reports full-positive shares.
    const tDesc = describeChart(data, 'treemap');
    assert.equal(tDesc.consideredRows, 50);
    assert.equal(tDesc.positiveRows, 45);
    assert.equal(tDesc.rowIndices.length, 36);
    assert.equal(tDesc.rowIndices[0], 49);
    assert.equal(tDesc.rowIndices[35], 14);
    assert.ok(Math.abs((tDesc.plottedPositiveShare ?? 0) - expectedTreemapCoverage) < 1e-12);

    h.text.length = 0;
    const treemap = paintChart(ctx, 800, 400, data, 'treemap', {}, undefined, { showLabels: true });
    assert.equal(treemap.status, 'ok');
    assert.equal(treemap.hit.length, 36);
    const tile0 = treemap.hit[0];
    assert.ok(tile0 && !tile0.pie && !tile0.legend && tile0.row === 49);
    assert.ok(tile0.tipText?.includes('4.3%'), tile0.tipText);
    assert.ok(h.text.some((t) => t.value.includes('45') && t.value.includes('36') && t.value.includes('95.7%')));

    // 3. Exact tie-breaking & ordering beyond float64 precision (9007199254740993 before 9007199254740992).
    const bigRows = [
      ...Array.from({ length: 30 }, (_, i) => ({
        keys: [`Small-${i}`],
        values: [makeCell(String(i + 1))],
      })),
      { keys: ['BigLow'], values: [makeCell('9007199254740992')] },
      { keys: ['BigHigh'], values: [makeCell('9007199254740993')] },
    ];
    const bigDesc = describeChart({ columnKeys: ['金额'], rows: bigRows }, 'pareto');
    assert.equal(bigDesc.rowIndices[0], 31);
    assert.equal(bigDesc.rowIndices[1], 30);

    // 4. Truncated backend result with <= 24 rows explicitly marks truncated_result_positive scope.
    const truncData: ChartResultLike = {
      columnKeys: ['金额'],
      truncated: true,
      rows: [
        { keys: ['A'], values: [makeCell('60')] },
        { keys: ['B'], values: [makeCell('40')] },
      ],
    };
    const truncDesc = describeChart(truncData, 'pareto');
    assert.equal(truncDesc.denominatorScope, 'truncated_result_positive');
    assert.equal(truncDesc.plottedPositiveShare, 1);
    h.text.length = 0;
    paintChart(ctx, 640, 300, truncData, 'pareto');
    assert.ok(h.text.some((t) => t.value.includes('非全量合计') && t.value.includes('2')));
  } finally {
    h.restore();
  }
});

test('repaintActiveCharts batches all layout reads before canvas writes and caches theme across charts', () => {
  const h = setup();
  try {
    const second = document.createElement('canvas');
    second.width = 0;
    second.height = 0;
    second.getContext = h.canvas.getContext.bind(h.canvas);
    second.getBoundingClientRect = h.canvas.getBoundingClientRect.bind(h.canvas);
    second.getClientRects = h.canvas.getClientRects.bind(h.canvas);
    h.panel.append(second);

    drawChart(h.canvas, h.result);
    drawChart(second, h.result);

    const events: string[] = [];
    const origGetComputedStyle = globalThis.getComputedStyle;
    let styleCalls = 0;
    globalThis.getComputedStyle = (el: Element, pseudo?: string | null) => {
      styleCalls++;
      events.push('style');
      return origGetComputedStyle(el, pseudo);
    };

    for (const [label, target] of [
      ['c1', h.canvas],
      ['c2', second],
    ] as const) {
      const origRect = target.getBoundingClientRect.bind(target);
      target.getBoundingClientRect = () => {
        events.push(`read:${label}`);
        return origRect();
      };
      let w = 0;
      Object.defineProperty(target, 'width', {
        get: () => w,
        set: (next: number) => {
          events.push(`write:${label}`);
          w = next;
        },
        configurable: true,
      });
    }

    try {
      repaintActiveCharts();
      const firstWrite = events.findIndex((entry) => entry.startsWith('write:'));
      const lastRead = events.reduce(
        (max, entry, idx) => (entry.startsWith('read:') || entry === 'style' ? idx : max),
        -1,
      );
      assert.ok(firstWrite > 0 && lastRead >= 0);
      assert.ok(
        lastRead < firstWrite,
        `expected all reads before writes, got ${events.join(', ')}`,
      );
      assert.equal(styleCalls, 0, 'theme cache should be reused without calling getComputedStyle');

      h.changeTheme(true);
      assert.equal(styleCalls, 1, 'theme change invalidates cache once across both charts');
    } finally {
      globalThis.getComputedStyle = origGetComputedStyle;
    }
  } finally {
    h.restore();
  }
});
