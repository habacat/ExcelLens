import { test } from 'node:test';
import assert from 'node:assert/strict';
import type {
  AnalysisCell,
  AnalysisField,
  AnalysisMetric,
  AnalysisReport,
  AnalysisResult,
  AnalysisTransform,
  ComparedValue,
  DashboardConfig,
} from '../contracts/analysis.ts';
import { installDom } from '../test-helpers/dom-mock.ts';
import {
  AnalysisDashboardController,
  type AnalysisDashboardState,
} from './dashboard.ts';
import { WorkspaceQueryControls } from './workspace-query-controls.ts';
import { FormulaBuilderModal } from './formula-builder.ts';
import { AnalysisPivotView, type EditableAnalysisQuery } from './pivot-view.ts';
import { QueryEditor } from './query-editor.ts';
import { AnalysisResultCache, type WorkspaceAnalysisQuery } from './results.ts';
import { ANALYSIS_TEMPLATES } from './templates.ts';
import { AnalysisTree, AnalysisTreeRenderer } from './tree.ts';

function cell(v: number) {
  return { display: String(v), exact: String(v), count: 1 };
}

function makeQuery(overrides: Partial<EditableAnalysisQuery> = {}): EditableAnalysisQuery {
  return {
    source: 'wb:Sales',
    headerRow: 1,
    rows: ['C1'],
    columns: [],
    value: 'C2',
    aggregate: 'sum',
    metrics: [{ field: 'C2', aggregate: 'sum', name: '' }],
    filters: [],
    filterLogic: '',
    having: [],
    transforms: [],
    sort: 'value_desc',
    sortMetric: 0,
    columnSort: '',
    top: 30,
    precision: 2,
    chart: 'bar',
    chartMetric: 0,
    layout: '',
    ...overrides,
  };
}

test('FormulaBuilderModal builds expr transforms, aggregate formula metrics, and visual numeric buckets', () => {
  const dom = installDom({ fromIndexHtml: true });
  try {
    const dialog = document.getElementById('analysisFormulaDialog');
    assert.ok(dialog);
    // Stub showModal / close for jsdom/mock DOM
    Object.assign(dialog, {
      open: false,
      showModal() {
        Reflect.set(dialog, 'open', true);
      },
      close() {
        Reflect.set(dialog, 'open', false);
      },
    });

    const fields: readonly AnalysisField[] = [
      { id: 'C1', name: 'Region', column: 1, numeric: false },
      { id: 'C2', name: 'Revenue', column: 2, numeric: true },
      { id: 'C3', name: 'Cost', column: 3, numeric: true },
    ];
    const modal = new FormulaBuilderModal();
    const appliedTransforms: AnalysisTransform[] = [];
    const appliedMetrics: AnalysisMetric[] = [];

    // 1. Row calculated column (expr)
    modal.open({
      mode: 'expr',
      fields,
      onApplyTransform: (tr) => appliedTransforms.push(tr),
      onApplyMetric: (m) => appliedMetrics.push(m),
    });
    const body = document.getElementById('analysisFormulaBody');
    assert.ok(body);
    const nameInput = body.querySelector<HTMLInputElement>('input');
    const exprArea = body.querySelector<HTMLTextAreaElement>('textarea');
    assert.ok(nameInput && exprArea);
    nameInput.value = 'Profit';
    nameInput.dispatchEvent(new Event('input'));
    exprArea.value = '[C2] - [C3]';
    exprArea.dispatchEvent(new Event('input'));
    document.getElementById('analysisFormulaApply')?.click();

    assert.equal(appliedTransforms.length, 1);
    const firstTransform = appliedTransforms[0];
    assert.ok(firstTransform);
    assert.equal(firstTransform.op, 'expr');
    assert.equal(firstTransform.name, 'Profit');
    assert.equal(firstTransform.arg, '[C2] - [C3]');

    // 2. Aggregate calculated indicator (metric)
    modal.open({
      mode: 'metric',
      fields,
      onApplyTransform: (tr) => appliedTransforms.push(tr),
      onApplyMetric: (m) => appliedMetrics.push(m),
    });
    const mName = body.querySelector<HTMLInputElement>('input');
    const mArea = body.querySelector<HTMLTextAreaElement>('textarea');
    assert.ok(mName && mArea);
    mName.value = 'Gross Margin';
    mName.dispatchEvent(new Event('input'));
    mArea.value = '(SUM([C2]) - SUM([C3])) / SUM([C2])';
    mArea.dispatchEvent(new Event('input'));
    document.getElementById('analysisFormulaApply')?.click();

    assert.equal(appliedMetrics.length, 1);
    const firstMetric = appliedMetrics[0];
    assert.ok(firstMetric);
    assert.equal(firstMetric.aggregate, 'formula');
    assert.equal(firstMetric.name, 'Gross Margin');
    assert.equal(firstMetric.formula, '(SUM([C2]) - SUM([C3])) / SUM([C2])');

    // 3. Visual numeric bucketing (bucket)
    modal.open({
      mode: 'bucket',
      fields,
      onApplyTransform: (tr) => appliedTransforms.push(tr),
      onApplyMetric: (m) => appliedMetrics.push(m),
    });
    const bInputs = body.querySelectorAll<HTMLInputElement>('.analysis-bucket-row input');
    assert.ok(bInputs.length >= 6);
    const label0 = bInputs[1];
    const label1 = bInputs[3];
    const label2 = bInputs[5];
    assert.ok(label0 && label1 && label2);
    label0.value = 'Low';
    label0.dispatchEvent(new Event('input'));
    label1.value = 'Mid';
    label1.dispatchEvent(new Event('input'));
    label2.value = 'High';
    label2.dispatchEvent(new Event('input'));
    const bName = body.querySelector<HTMLInputElement>('.analysis-formula-field input');
    if (bName) {
      bName.value = 'Order Tier';
      bName.dispatchEvent(new Event('input'));
    }
    document.getElementById('analysisFormulaApply')?.click();

    assert.equal(appliedTransforms.length, 2);
    const secondTransform = appliedTransforms[1];
    assert.ok(secondTransform);
    assert.equal(secondTransform.op, 'bucket');
    assert.equal(secondTransform.arg, '<100:Low;100..500:Mid;>500:High');
  } finally {
    dom.restore();
  }
});

test('QueryEditor splits dimensions/measures, toggles roles, supports HAVING and notifies mutations', () => {
  const dom = installDom({ fromIndexHtml: true });
  try {
    const query = makeQuery({ rows: [], metrics: [] });
    const fields: readonly AnalysisField[] = [
      { id: 'C1', name: 'Region', column: 1, numeric: false },
      { id: 'C2', name: 'Revenue', column: 2, numeric: true },
    ];
    let mutations = 0;
    const editor = new QueryEditor(
      { fields, query },
      () => undefined,
      async () => undefined,
      { onMutate: () => mutations++ },
    );

    editor.renderFields();
    editor.renderBuilder();

    const groups = document.querySelectorAll('#analysisFields .analysis-field-group-head');
    assert.equal(groups.length, 2, 'fields must be split into Dimensions and Measures');

    // Quick-add Region to rows & Revenue to values
    const wrappers = [...document.querySelectorAll<HTMLElement>('#analysisFields .analysis-field-wrapper')];
    const c1Wrap = wrappers.find((w) => w.querySelector('[data-field="C1"]'));
    assert.ok(c1Wrap);
    const dimQuickBtns = c1Wrap.querySelectorAll<HTMLButtonElement>('.analysis-field-quick-btn');
    assert.ok(dimQuickBtns.length >= 5);
    dimQuickBtns[0]?.click(); // add to rows
    assert.deepEqual([...query.rows], ['C1']);
    assert.ok(mutations >= 1);

    // Toggle C2 role from measure -> dimension using the ⇄ button
    const c2Wrap = [...document.querySelectorAll<HTMLElement>('#analysisFields .analysis-field-wrapper')].find(
      (w) => w.querySelector('[data-field="C2"]'),
    );
    assert.ok(c2Wrap);
    const toggleRoleBtn = c2Wrap.querySelectorAll<HTMLButtonElement>('.analysis-field-quick-btn')[4];
    assert.ok(toggleRoleBtn);
    toggleRoleBtn.click();
    const afterGroups = document.querySelectorAll('#analysisFields .analysis-field-group-head');
    assert.equal(afterGroups.length, 1, 'all fields should now sit under Dimensions');

    // Add HAVING post-aggregation rule
    editor.addHavingRule();
    assert.ok(query.having);
    assert.equal(query.having.length, 1);
    const firstHaving = query.having[0];
    assert.ok(firstHaving);
    assert.equal(firstHaving.field, 'M0');
    assert.equal(document.querySelectorAll('#analysisHavingList .analysis-rule').length, 1);
  } finally {
    dom.restore();
  }
});

test('removing a measure keeps filters and sort bound to the surviving measure', () => {
  const dom = installDom({ fromIndexHtml: true });
  try {
    const query = makeQuery({
      metrics: [{ field: 'C1', aggregate: 'count' }, { field: 'C2', aggregate: 'sum' }],
      sortMetric: 1, chartMetric: 1,
      having: [{ field: 'M0', op: 'gt', value: '1' }, { field: 'M1', op: 'lt', value: '200' }],
    });
    const editor = new QueryEditor({ fields: [], query }, () => undefined, async () => undefined);
    editor.renderBuilder();
    const remove = document.querySelector<HTMLButtonElement>('#analysisValuesZone .analysis-chip-remove');
    assert.ok(remove);
    remove.click();
    assert.deepEqual(query.having, [{ field: 'M0', op: 'lt', value: '200' }]);
    assert.deepEqual([query.sortMetric, query.chartMetric, query.value], [0, 0, 'C2']);
  } finally {
    dom.restore();
  }
});

test('AnalysisPivotView renders 2-row cross-tab headers, conditional bars/heat/sign styles, search, and sort callbacks', () => {
  const dom = installDom({ fromIndexHtml: true });
  try {
    const query = makeQuery({
      rows: ['C1'],
      columns: ['C4'],
      metrics: [
        { field: 'C2', aggregate: 'sum', name: 'Revenue' },
        { field: 'C3', aggregate: 'sum', name: 'Profit' },
      ],
    });
    const result: AnalysisResult = {
      rowFields: ['C1'],
      columnField: 'C4',
      columnKeys: ['Q1', 'Q2'],
      metrics: query.metrics,
      rows: [
        {
          keys: ['North'],
          values: [cell(100), cell(200)],
          total: cell(300),
          metricValues: [
            [cell(100), cell(-20)],
            [cell(200), cell(60)],
          ],
          metricTotals: [cell(300), cell(40)],
          count: 4,
        },
        {
          keys: ['South'],
          values: [cell(50), cell(150)],
          total: cell(200),
          metricValues: [
            [cell(50), cell(10)],
            [cell(150), cell(-15)],
          ],
          metricTotals: [cell(200), cell(-5)],
          count: 3,
        },
      ],
      totals: [cell(150), cell(350)],
      metricColumnTotals: [
        [cell(150), cell(-10)],
        [cell(350), cell(45)],
      ],
      metricGrand: [cell(500), cell(35)],
      grand: cell(500),
      scanned: 7,
      included: 7,
      invalidNumbers: 0,
      missingFormulaCaches: 0,
      aggregation: 'sum',
    };

    const sortCalls: { sort: string; metric?: number }[] = [];
    const stubApi = (async () => ({})) as never;
    const tree = new AnalysisTree({
      api: stubApi,
      context: () => ({ bookKey: 'fp', book: 'book.xlsx', opened: true }),
      limits: { nodes: 8, bytes: 100_000, pageRows: 20, active: 2 },
    });
    const treeRenderer = new AnalysisTreeRenderer();
    const view = new AnalysisPivotView({
      state: {
        opened: true,
        tab: 'pivot',
        fingerprint: 'fp',
        book: 'book.xlsx',
        openSerial: 1,
        reportOpenSerial: 1,
        reportPending: 0,
        jobID: 'j1',
        activeReportID: '',
        chartBusy: false,
        pivotLimit: 150,
        workspace: { workbook: 'book.xlsx', sheets: [] },
        query,
        activeResult: result,
        activeResultQuery: query,
        activeResultFields: [
          { id: 'C1', name: 'Region', column: 1, numeric: false },
          { id: 'C2', name: 'Revenue', column: 2, numeric: true },
          { id: 'C3', name: 'Profit', column: 3, numeric: true },
          { id: 'C4', name: 'Quarter', column: 4, numeric: false },
        ],
        chartCapture: null,
        drillQuery: null,
        drillJob: '',
        drillKeys: [],
        drillColumn: '',
        drillColumnSelected: undefined,
        drillOffset: 0,
        drillAbort: null,
      },
      api: (async () => ({})) as never,
      toast: () => undefined,
      setText: () => undefined,
      tree,
      treeRenderer,
      issuePanel: null,
      snapshots: null,
      navigateComposition: async () => undefined,
      navigateSheet: async () => undefined,
      navigateWorkbook: () => undefined,
      close: () => undefined,
      onSortChange: (sort, sortMetric) => sortCalls.push({ sort, metric: sortMetric }),
    });

    // 1. Grouped 2-row cross-tab headers + data bars
    view.pivotStyle = 'bars';
    view.renderPivot();
    const table = document.getElementById('analysisPivotTable');
    assert.ok(table);
    assert.equal(table.querySelectorAll('thead tr').length, 2, 'cross-tab multi-metric needs 2-row header');
    assert.ok(table.querySelectorAll('tbody td.has-data-bar').length > 0);
    assert.ok(table.querySelectorAll('tbody td.has-data-bar.is-neg').length > 0);

    // 2. Sign style
    view.pivotStyle = 'sign';
    view.renderPivot();
    assert.ok(table.querySelectorAll('tbody td.is-pos-val').length > 0);
    assert.ok(table.querySelectorAll('tbody td.is-neg-val').length > 0);

    // 3. Instant client-side row search
    view.pivotSearch = 'north';
    view.renderPivot();
    assert.equal(table.querySelectorAll('tbody tr').length, 1);

    // 4. Clickable header sort button invokes onSortChange
    const sortBtn = table.querySelector<HTMLButtonElement>('thead button.analysis-th-sort');
    assert.ok(sortBtn);
    sortBtn.click();
    assert.equal(sortCalls.length, 1);
  } finally {
    dom.restore();
  }
});

test('AnalysisDashboardController supports multi-widget views without requery, global slicers, cross-chart linkage, presentation mode, and SVG template icons', async () => {
  const dom = installDom({ fromIndexHtml: true });
  try {
    const root = document.getElementById('analysisRoot');
    assert.ok(root);
    const reports: readonly AnalysisReport[] = [
      {
        id: 'R1',
        name: 'Sales by Region',
        updated: '2026-12-02T00:00:00Z',
        query: makeQuery({ rows: ['C1'], value: 'C2', aggregate: 'sum', chart: 'bar' }),
      },
      {
        id: 'R2',
        name: 'Sales by Category',
        updated: '2026-12-02T00:00:00Z',
        query: makeQuery({ rows: ['C3'], value: 'C2', aggregate: 'sum', chart: 'donut' }),
      },
    ];
    const fields: readonly AnalysisField[] = [
      { id: 'C1', name: 'Region', column: 1, numeric: false },
      { id: 'C2', name: 'Amount', column: 2, numeric: true },
      { id: 'C3', name: 'Category', column: 3, numeric: false },
    ];
    const state: AnalysisDashboardState = {
      opened: true,
      tab: 'dashboard',
      fingerprint: 'fp-bi',
      book: 'sales.xlsx',
      openSerial: 1,
      source: 'wb:Sales',
      activeReportID: '',
      workspace: {
        sheets: [],
        reports,
        dashboardOrder: null,
        dashboardConfig: {
          linkage: true,
          slicers: [{ id: 'S1', label: 'Region', field: 'Region', mode: 'search' }],
          widgets: [],
        },
        sourceSheets: [{ name: 'Sales' }],
        workbook: 'sales.xlsx',
        fingerprint: 'fp-bi',
      },
      dashboardObserver: null,
      reportCache: new AnalysisResultCache(),
      fields,
      query: makeQuery(),
      activeResultQuery: null,
      templateCategory: 'all',
      templateText: '',
    };

    const executedQueries: WorkspaceAnalysisQuery[] = [];
    const postedConfigs: DashboardConfig[] = [];
    const fakeResult: AnalysisResult = {
      rowFields: ['C1'],
      columnKeys: [],
      rows: [
        { keys: ['East'], values: [], total: cell(420), count: 3 },
        { keys: ['West'], values: [], total: cell(180), count: 2 },
      ],
      totals: [],
      grand: cell(600),
      scanned: 5,
      included: 5,
      invalidNumbers: 0,
      missingFormulaCaches: 0,
      aggregation: 'sum',
    };

    // Disable IntersectionObserver so cards load eagerly in unit test
    const prevIO: unknown = Reflect.get(globalThis, 'IntersectionObserver');
    Reflect.set(globalThis, 'IntersectionObserver', undefined);
    try {
      const controller = new AnalysisDashboardController({
        root,
        state,
        templates: ANALYSIS_TEMPLATES,
        post: async (url, payload) => {
          if (url === '/api/analysis/dashboard/config') {
            const p = payload as { config?: DashboardConfig };
            if (p.config) postedConfigs.push(p.config);
          }
          return { saved: true };
        },
        toast: () => undefined,
        askText: async () => null,
        refreshWorkspace: async () => true,
        openReport: async () => undefined,
        executeQuery: async (q) => {
          executedQueries.push(q);
          return { result: fakeResult, job: `job-${executedQueries.length}`, sourceFields: fields, query: q, current: () => true };
        },
        effectiveMetrics: (q) => q?.metrics ?? [{ field: q?.value ?? '', aggregate: q?.aggregate ?? 'sum' }],
        activateResult: () => false,
        renderResult: () => undefined,
        drill: async () => undefined,
        openResultImage: () => undefined,
        allFields: () => fields,
        setTab: () => undefined,
        queryBase: (src) => makeQuery({ source: src }),
        renderFields: () => undefined,
        renderBuilder: () => undefined,
        run: async () => undefined,
      });

      controller.bindToolbar();
      controller.renderDashboard();
      await new Promise((r) => setTimeout(r, 20));

      assert.equal(executedQueries.length, 2, 'both reports execute once');
      const cardR1 = document.querySelector<HTMLElement>('.analysis-dashboard-card[data-report-id="R1"]');
      assert.ok(cardR1);

      // 1. Switching viewMode to KPI & width to 3 reuses cached snapshot (no extra query!)
      const viewSel = cardR1.querySelector<HTMLSelectElement>('select[data-card-view]');
      const widthSel = cardR1.querySelector<HTMLSelectElement>('select[data-card-width]');
      assert.ok(viewSel && widthSel);
      viewSel.value = 'kpi';
      viewSel.dispatchEvent(new Event('change'));
      assert.ok(cardR1.querySelector('.analysis-kpi-hero'));
      assert.equal(executedQueries.length, 2, 'switching to KPI must not re-query');

      widthSel.value = '3';
      widthSel.dispatchEvent(new Event('change'));
      assert.equal(cardR1.dataset.colSpan, '3');
      await new Promise((r) => setTimeout(r, 0));
      assert.ok(postedConfigs.some((c) => c.widgets?.some((w) => w.reportId === 'R1' && w.colSpan === 3)));

      // 2. Clicking a KPI breakdown item triggers cross-chart linkage on Card B!
      const kpiBtn = cardR1.querySelector<HTMLButtonElement>('.analysis-kpi-mini');
      assert.ok(kpiBtn);
      kpiBtn.click();
      await new Promise((r) => setTimeout(r, 20));

      const banner = document.getElementById('analysisDashboardLinkageBanner');
      assert.ok(banner && !banner.hidden);
      assert.ok(
        executedQueries.some(
          (q) =>
            q.rows[0] === 'C3' &&
            q.dashboardFilters?.some((f) => f.field === 'C1' && f.op === 'eq' && f.value === 'East'),
        ),
        'Card R2 must receive linkage filter C1 = East',
      );
      assert.equal(reports[1]?.query.filters?.length ?? 0, 0, 'saved report query must stay unmutated');

      // Clear linkage via banner button
      banner.querySelector<HTMLButtonElement>('button')?.click();
      await new Promise((r) => setTimeout(r, 20));
      assert.equal(banner.hidden, true);

      // 3. Global slicer input injects runtime contains filter without mutating report.query
      const slicerInput = document.querySelector<HTMLInputElement>('#analysisDashboardSlicers input');
      assert.ok(slicerInput);
      slicerInput.value = 'East';
      slicerInput.dispatchEvent(new Event('change'));
      await new Promise((r) => setTimeout(r, 20));
      assert.ok(
        executedQueries.some((q) =>
          q.dashboardFilters?.some((f) => f.field === 'Region' && f.op === 'contains' && f.value === 'East'),
        ),
        'slicer must inject contains filter on C1',
      );

      // 4. Presentation mode toggles .is-presenting
      controller.togglePresent(true);
      assert.equal(root.classList.contains('is-presenting'), true);
      controller.togglePresent(false);
      assert.equal(root.classList.contains('is-presenting'), false);

      // 5. Built-in templates render SVG <use> icons instead of raw text
      controller.renderTemplates();
      assert.ok(document.querySelector('#analysisTemplateGrid .analysis-template-ico svg use'));
      controller.resetRuntimeState();
    } finally {
      Reflect.set(globalThis, 'IntersectionObserver', prevIO);
    }
  } finally {
    dom.restore();
  }
});

test('auto-run checks both the owning draft and the checkbox when its timer fires', (t) => {
  const dom = installDom({ fromIndexHtml: true });
  t.mock.timers.enable({ apis: ['setTimeout'] });
  try {
    const auto = document.getElementById('analysisAutoRun');
    assert.ok(auto instanceof HTMLInputElement);
    auto.checked = true;
    const state = { query: makeQuery(), opened: true, tab: 'pivot', fields: [], fieldsReady: true, fieldsLoading: false, activeResult: null };
    const editor = new QueryEditor(state, () => {}, () => Promise.resolve());
    let runs = 0;
    const controls = new WorkspaceQueryControls(state, editor, () => {}, () => { runs++; return Promise.resolve(); });
    controls.changed();
    state.query = makeQuery();
    t.mock.timers.tick(400);
    assert.equal(runs, 0);
    controls.changed();
    auto.checked = false;
    t.mock.timers.tick(400);
    assert.equal(runs, 0);
    auto.checked = true;
    controls.changed();
    controls.changed();
    t.mock.timers.tick(400);
    assert.equal(runs, 1);
  } finally {
    dom.restore();
  }
});

test('pivot alert style highlights exact threshold matches, renders synthetic Other rows non-drillable, and binds TopOther toggle', () => {
  const dom = installDom({ fromIndexHtml: true });
  try {
    const query = makeQuery({ top: 2, topOther: true, rows: ['C1'], columns: [] });
    const result: AnalysisResult = {
      rowFields: ['C1'],
      columnKeys: [''],
      metrics: query.metrics,
      rows: [
        { keys: ['East'], values: [cell(250)], total: cell(250), metricValues: [[cell(250)]], metricTotals: [cell(250)], count: 2 },
        { keys: ['West'], values: [cell(80)], total: cell(80), metricValues: [[cell(80)]], metricTotals: [cell(80)], count: 1 },
        { keys: ['其他'], values: [cell(300)], total: cell(300), metricValues: [[cell(300)]], metricTotals: [cell(300)], count: 3, isOther: true, otherCount: 3 },
      ],
      totals: [cell(630)],
      metricColumnTotals: [[cell(630)]],
      metricGrand: [cell(630)],
      grand: cell(630),
      scanned: 6,
      included: 6,
      invalidNumbers: 0,
      missingFormulaCaches: 0,
      aggregation: 'sum',
    };
    const stubApi = (async () => ({})) as never;
    const tree = new AnalysisTree({
      api: stubApi,
      context: () => ({ bookKey: 'fp', book: 'book.xlsx', opened: true }),
      limits: { nodes: 8, bytes: 100_000, pageRows: 20, active: 2 },
    });
    const view = new AnalysisPivotView({
      state: {
        opened: true,
        tab: 'pivot',
        fingerprint: 'fp',
        book: 'book.xlsx',
        openSerial: 1,
        reportOpenSerial: 1,
        reportPending: 0,
        jobID: 'j1',
        activeReportID: '',
        chartBusy: false,
        pivotLimit: 100,
        workspace: { workbook: 'book.xlsx', sheets: [] },
        query,
        activeResult: result,
        activeResultQuery: query,
        activeResultFields: [
          { id: 'C1', name: 'Region', column: 1 },
          { id: 'C2', name: 'Revenue', column: 2, numeric: true },
        ],
        chartCapture: null,
        drillQuery: null,
        drillJob: '',
        drillKeys: [],
        drillColumn: '',
        drillColumnSelected: undefined,
        drillOffset: 0,
        drillAbort: null,
      },
      api: stubApi,
      toast: () => {},
      setText: () => {},
      tree,
      treeRenderer: new AnalysisTreeRenderer(),
      issuePanel: null,
      snapshots: null,
      navigateComposition: async () => {},
      navigateSheet: async () => {},
      navigateWorkbook: () => {},
      close: () => {},
    });
    view.bindViewControls(document.body);
    view.renderPivot();

    // Synthetic Other row gets .is-other-row, merged count caption, and no drill button.
    const otherTr = document.querySelector('#analysisPivotTable tbody tr.is-other-row');
    assert.ok(otherTr);
    assert.ok(otherTr.textContent.includes('3'));
    assert.equal(otherTr.querySelectorAll('button.analysis-drill-link').length, 0);

    // Switch conditional style to 'alert' with threshold >= 200.
    const styleGroup = document.getElementById('analysisPivotStyle');
    assert.ok(styleGroup);
    const alertBtn = document.createElement('button');
    alertBtn.type = 'button';
    alertBtn.dataset.pivotStyle = 'alert';
    styleGroup.append(alertBtn);
    alertBtn.click();
    const alertBar = document.getElementById('analysisPivotAlertBar');
    assert.ok(alertBar && !alertBar.hidden);
    const opSel = document.getElementById('analysisPivotAlertOp');
    const valInput = document.getElementById('analysisPivotAlertValue');
    assert.ok(opSel instanceof HTMLSelectElement && valInput instanceof HTMLInputElement);
    opSel.value = 'gte';
    opSel.dispatchEvent(new Event('change'));
    valInput.value = '200';
    valInput.dispatchEvent(new Event('input'));
    assert.equal(document.querySelectorAll('#analysisPivotTable tbody td.has-alert-cell').length, 2);

    // TopOther checkbox disables and clears when Top becomes 0 or layout switches to tree.
    const state = { query, opened: true, tab: 'pivot', fields: [], fieldsReady: true, fieldsLoading: false, activeResult: null };
    const editor = new QueryEditor(state, () => {}, () => Promise.resolve());
    const controls = new WorkspaceQueryControls(state, editor, () => {}, () => Promise.resolve());
    controls.bind(document.body);
    editor.renderBuilder();
    const topOther = document.getElementById('analysisTopOther');
    const topInput = document.getElementById('analysisTop');
    assert.ok(topOther instanceof HTMLInputElement && topInput instanceof HTMLInputElement);
    assert.equal(topOther.checked, true);
    assert.equal(topOther.disabled, false);
    topInput.value = '0';
    topInput.dispatchEvent(new Event('change'));
    assert.equal(query.topOther, false);
    assert.equal(topOther.disabled, true);
  } finally {
    dom.restore();
  }
});

test('pivot alert style uses exact numeric comparison for huge integers, high-precision decimals, rationals, percentages, and equality boundaries', () => {
  const dom = installDom({ fromIndexHtml: true });
  try {
    const query = makeQuery({ rows: ['C1'], columns: [] });
    const makeExactCell = (exact: string, display: string = exact): AnalysisCell => ({
      exact,
      display,
      count: 1,
    });
    const makePctCell = (
      exact: string,
      display: string,
      status?: ComparedValue['status'],
    ): AnalysisCell => ({
      exact: '100',
      display: '100',
      count: 1,
      comparison: {
        mode: 'percent_grand',
        exact: status ? '' : exact,
        display,
        percent: true,
        ...(status ? { status } : {}),
      },
    });
    const rowsData: readonly (readonly [string, AnalysisCell])[] = [
      ['BigEq', makeExactCell('9007199254740992')],
      ['BigPlus1', makeExactCell('9007199254740993')],
      ['Overflow400', makeExactCell(`1${'0'.repeat(400)}`, '1.00e+400')],
      ['DecEq', makeExactCell('0.1')],
      ['DecPlusEps', makeExactCell('0.10000000000000000001', '0.10')],
      ['Third', makeExactCell('1/3', '0.33')],
      ['PctQuarter', makePctCell('1/4', '25.00%')],
      ['PctThird', makePctCell('1/3', '33.33%')],
      ['ZeroDenom', makePctCell('', '分母为0', 'zero_denominator')],
    ];
    const result: AnalysisResult = {
      rowFields: ['C1'],
      columnKeys: [''],
      metrics: query.metrics,
      rows: rowsData.map(([name, c]) => ({
        keys: [name],
        values: [c],
        total: c,
        metricValues: [[c]],
        metricTotals: [c],
        count: 1,
      })),
      totals: [makeExactCell('0')],
      metricColumnTotals: [[makeExactCell('0')]],
      metricGrand: [makeExactCell('0')],
      grand: makeExactCell('0'),
      scanned: rowsData.length,
      included: rowsData.length,
      invalidNumbers: 0,
      missingFormulaCaches: 0,
      aggregation: 'sum',
    };
    const stubApi = (async () => ({})) as never;
    const tree = new AnalysisTree({
      api: stubApi,
      context: () => ({ bookKey: 'fp', book: 'book.xlsx', opened: true }),
      limits: { nodes: 8, bytes: 100_000, pageRows: 20, active: 2 },
    });
    const view = new AnalysisPivotView({
      state: {
        opened: true,
        tab: 'pivot',
        fingerprint: 'fp',
        book: 'book.xlsx',
        openSerial: 1,
        reportOpenSerial: 1,
        reportPending: 0,
        jobID: 'j2',
        activeReportID: '',
        chartBusy: false,
        pivotLimit: 100,
        workspace: { workbook: 'book.xlsx', sheets: [] },
        query,
        activeResult: result,
        activeResultQuery: query,
        activeResultFields: [
          { id: 'C1', name: 'Case', column: 1 },
          { id: 'C2', name: 'Value', column: 2, numeric: true },
        ],
        chartCapture: null,
        drillQuery: null,
        drillJob: '',
        drillKeys: [],
        drillColumn: '',
        drillColumnSelected: undefined,
        drillOffset: 0,
        drillAbort: null,
      },
      api: stubApi,
      toast: () => {},
      setText: () => {},
      tree,
      treeRenderer: new AnalysisTreeRenderer(),
      issuePanel: null,
      snapshots: null,
      navigateComposition: async () => {},
      navigateSheet: async () => {},
      navigateWorkbook: () => {},
      close: () => {},
    });
    view.bindViewControls(document.body);
    view.pivotStyle = 'alert';

    const alertedKeys = (op: 'gt' | 'gte' | 'lt' | 'lte', threshold: string): string[] => {
      view.pivotAlertOp = op;
      view.pivotAlertValue = threshold;
      view.renderPivot();
      return Array.from(document.querySelectorAll('#analysisPivotTable tbody tr'))
        .filter((tr) => tr.querySelector('td.has-alert-cell') !== null)
        .map((tr) => tr.querySelector('td.analysis-dim-col')?.textContent ?? '');
    };

    // Super-long integer boundary: 9007199254740993 > 9007199254740992 (float64 falsely treated them as equal!),
    // AND 1e400 (beyond float64 max) is still alerted accurately.
    assert.deepEqual(alertedKeys('gt', '9007199254740992'), ['BigPlus1', 'Overflow400']);
    assert.deepEqual(alertedKeys('gte', '9007199254740992'), ['BigEq', 'BigPlus1', 'Overflow400']);

    // High-precision decimal boundary: 0.10000000000000000001 > 0.1, while 0.1 itself is excluded for 'gt'.
    assert.deepEqual(alertedKeys('lte', '0.1'), ['DecEq']);
    assert.deepEqual(alertedKeys('lt', '0.10000000000000000001'), ['DecEq']);

    // Rational boundary: 1/3 > 0.3333333333333333, and 1/3 == 2/6 == 100/3%.
    assert.deepEqual(alertedKeys('gt', '0.3333333333333333'), [
      'BigEq',
      'BigPlus1',
      'Overflow400',
      'Third',
      'PctThird',
    ]);
    assert.deepEqual(alertedKeys('lte', '1/3'), ['DecEq', 'DecPlusEps', 'Third', 'PctQuarter', 'PctThird']);
    assert.deepEqual(alertedKeys('lt', '100/3%'), ['DecEq', 'DecPlusEps', 'PctQuarter']);

    // Percentage boundary: 25% == 1/4 exact equality (ZeroDenom never alerted).
    assert.deepEqual(alertedKeys('lt', '25%'), ['DecEq', 'DecPlusEps']);
    assert.deepEqual(alertedKeys('lte', '25%'), ['DecEq', 'DecPlusEps', 'PctQuarter']);
    assert.deepEqual(alertedKeys('gt', '33.33%'), ['BigEq', 'BigPlus1', 'Overflow400', 'Third', 'PctThird']);
  } finally {
    dom.restore();
  }
});
