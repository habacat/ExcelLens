import { t as localize } from '../core/i18n.ts';
import type {
  AnalysisAggregateKind,
  AnalysisField,
  AnalysisFilterOp,
  AnalysisMetric,
  AnalysisTransform,
  AnalysisTransformOp,
  ComparisonMode,
} from '../contracts/analysis.ts';
import { icon } from '../core/display-format.ts';
import { byId, requireEl, requireInput, requireSelect } from '../core/dom.ts';
import { COMPARISON_MODES, isAxisComparison } from './comparisons.ts';
import { type DashboardFieldChoice } from './dashboard.ts';
import type { FormulaBuilderMode } from './formula-builder.ts';
import { AGGREGATIONS, metricLabel, type EditableAnalysisQuery } from './pivot-view.ts';
import type { ToastFn } from '../contracts/common.ts';

const VALID_AGGREGATES = new Set<string>([
  'sum',
  'count',
  'average',
  'min',
  'max',
  'distinct',
  'median',
  'p25',
  'p75',
  'p90',
  'p95',
  'stddev',
  'formula',
]);

const VALID_COMPARISON_MODES = new Set<string>([
  '',
  'percent_grand',
  'percent_row',
  'percent_column',
  'percent_parent',
  'running_total',
  'running_percent',
  'rank',
  'rank_asc',
  'dense_rank',
  'rank_parent',
  'rank_parent_asc',
  'diff_prev',
  'pct_change_prev',
  'yoy_diff',
  'yoy_pct',
  'moving_avg',
]);

const FILTER_OPERATIONS: readonly (readonly [AnalysisFilterOp, string])[] = Object.freeze([
  ['eq', localize('ui.common.equal')] as const,
  ['neq', localize('ui.common.notEqual')] as const,
  ['contains', localize('ui.common.including')] as const,
  ['notcontains', localize('ui.common.notIncluded')] as const,
  ['startswith', localize('ui.common.beginning')] as const,
  ['endswith', localize('ui.common.ending')] as const,
  ['gt', localize('ui.common.greaterThan')] as const,
  ['gte', localize('ui.common.greaterThanOrEqual')] as const,
  ['lt', localize('ui.common.lessThan')] as const,
  ['lte', localize('ui.common.lessThanOrEqual')] as const,
  ['between', localize('ui.queryEditor.withinRange')] as const,
  ['in', localize('ui.queryEditor.multipleValueMatching')] as const,
  ['blank', localize('ui.common.ifEmptyThenLeaveEmpty')] as const,
  ['notblank', localize('ui.common.notEmpty')] as const,
]);

const HAVING_OPERATIONS: readonly (readonly [AnalysisFilterOp, string])[] = Object.freeze([
  ['gt', localize('ui.common.greaterThan')] as const,
  ['gte', localize('ui.common.greaterThanOrEqual')] as const,
  ['lt', localize('ui.common.lessThan')] as const,
  ['lte', localize('ui.common.lessThanOrEqual')] as const,
  ['between', localize('ui.queryEditor.withinRange')] as const,
  ['eq', localize('ui.common.equal')] as const,
  ['neq', localize('ui.common.notEqual')] as const,
  ['notblank', localize('ui.common.notEmpty')] as const,
  ['blank', localize('ui.common.ifEmptyThenLeaveEmpty')] as const,
]);

const VALID_FILTER_OPS = new Set<string>(FILTER_OPERATIONS.map((x) => x[0]));

const TRANSFORM_OPERATIONS: readonly (readonly [AnalysisTransformOp, string])[] = Object.freeze([
  ['expr', localize('ui.queryEditor.opExpr')] as const,
  ['bucket', localize('ui.queryEditor.opBucket')] as const,
  ['date', localize('ui.queryEditor.convertDate')] as const,
  ['time', localize('ui.queryEditor.convertTime')] as const,
  ['datetime', localize('ui.queryEditor.transferDateTime')] as const,
  ['year', localize('ui.queryEditor.extractYears')] as const,
  ['quarter', localize('ui.queryEditor.opQuarter')] as const,
  ['yearmonth', localize('ui.queryEditor.extractMonthsYears')] as const,
  ['month', localize('ui.queryEditor.extractMonths')] as const,
  ['week', localize('ui.queryEditor.opWeek')] as const,
  ['day', localize('ui.queryEditor.opDay')] as const,
  ['weekday', localize('ui.queryEditor.opWeekday')] as const,
  ['hour', localize('ui.queryEditor.opHour')] as const,
  ['number', localize('ui.queryEditor.conversionValue')] as const,
  ['text', localize('ui.queryEditor.convertText')] as const,
  ['trim', localize('ui.queryEditor.goSpace')] as const,
  ['upper', localize('ui.queryEditor.capital')] as const,
  ['lower', localize('ui.queryEditor.lowercase')] as const,
  ['split', localize('ui.queryEditor.opSplit')] as const,
  ['substr', localize('ui.queryEditor.opSubstr')] as const,
  ['coalesce', localize('ui.queryEditor.opCoalesce')] as const,
  ['abs', localize('ui.queryEditor.absoluteValue')] as const,
  ['multiply', localize('ui.queryEditor.constantMultiplier')] as const,
  ['divide', localize('ui.queryEditor.divideConstant')] as const,
  ['prefix', localize('ui.queryEditor.addPrefix')] as const,
  ['suffix', localize('ui.queryEditor.addSuffix')] as const,
  ['replace', localize('ui.queryEditor.replaceText')] as const,
  ['length', localize('ui.queryEditor.textLength')] as const,
]);

const VALID_TRANSFORM_OPS = new Set<string>([
  ...TRANSFORM_OPERATIONS.map((x) => x[0]),
  'map_text',
]);

const NUMERIC_TRANSFORM_OPS = new Set<AnalysisTransformOp>([
  'number',
  'abs',
  'multiply',
  'divide',
  'length',
  'expr',
]);

const TEMPORAL_TRANSFORM_OPS = new Set<AnalysisTransformOp>(['date', 'time', 'datetime']);

const ARGLESS_TRANSFORM_OPS = new Set<AnalysisTransformOp>([
  'text',
  'number',
  'trim',
  'upper',
  'lower',
  'year',
  'quarter',
  'month',
  'yearmonth',
  'week',
  'day',
  'weekday',
  'hour',
  'abs',
  'length',
  'map_text',
]);

const DATE_GRANULARITIES: readonly (readonly [AnalysisTransformOp | '', string])[] = Object.freeze([
  ['', localize('ui.queryEditor.granOriginal')] as const,
  ['year', localize('ui.queryEditor.granYear')] as const,
  ['quarter', localize('ui.queryEditor.granQuarter')] as const,
  ['yearmonth', localize('ui.queryEditor.granMonth')] as const,
  ['week', localize('ui.queryEditor.granWeek')] as const,
  ['day', localize('ui.queryEditor.granDay')] as const,
]);

export function parseAggregateKind(raw: string): AnalysisAggregateKind {
  return VALID_AGGREGATES.has(raw) ? (raw as AnalysisAggregateKind) : 'count';
}

function parseComparisonMode(raw: string): ComparisonMode {
  return VALID_COMPARISON_MODES.has(raw) ? (raw as ComparisonMode) : '';
}

function parseFilterOp(raw: string): AnalysisFilterOp {
  return VALID_FILTER_OPS.has(raw) ? (raw as AnalysisFilterOp) : 'eq';
}

function parseTransformOp(raw: string): AnalysisTransformOp {
  return VALID_TRANSFORM_OPS.has(raw) ? (raw as AnalysisTransformOp) : 'trim';
}

export interface QueryEditorCallbacks {
  readonly onMutate?: () => void;
  readonly onOpenFormula?: (
    mode: FormulaBuilderMode,
    options?: { readonly editTransform?: AnalysisTransform; readonly editMetric?: AnalysisMetric },
  ) => void;
  readonly loadFrequentValues?: (
    fieldId: string,
  ) => Promise<readonly { readonly value: string; readonly count: number }[]>;
}

interface QueryEditorState {
  readonly fields: readonly AnalysisField[];
  readonly query: EditableAnalysisQuery | null;
}

export class QueryEditor {
  private readonly state: QueryEditorState;
  private readonly toast: ToastFn;
  private readonly loadFieldProfile: (field: AnalysisField) => Promise<void>;
  private readonly callbacks: QueryEditorCallbacks;
  private readonly roleOverrides = new Map<string, 'dim' | 'measure'>();
  private popoverCloser: ((e: MouseEvent) => void) | null = null;

  constructor(
    state: QueryEditorState,
    toast: ToastFn,
    loadFieldProfile: (field: AnalysisField) => Promise<void>,
    callbacks: QueryEditorCallbacks = {},
  ) {
    this.state = state;
    this.toast = toast;
    this.loadFieldProfile = loadFieldProfile;
    this.callbacks = callbacks;
  }

  private notifyMutated(): void {
    this.callbacks.onMutate?.();
  }

  public resetRoleOverrides(): void {
    this.roleOverrides.clear();
  }

  private isMeasureField(field: DashboardFieldChoice): boolean {
    const override = this.roleOverrides.get(field.id);
    if (override) return override === 'measure';
    return Boolean(field.numeric);
  }

  private fieldName(id: string | undefined): string {
    if (!id) return localize('ui.common.numberRecords');
    const f =
      this.state.query?.transforms.find((x) => x.id === id) ??
      this.state.fields.find((x) => x.id === id);
    return f?.name || id;
  }

  private metricCaption(m: AnalysisMetric): string {
    return metricLabel(m, (id) => this.fieldName(id));
  }

  private syncFirstMetric(): void {
    const q = this.state.query;
    const first = q?.metrics[0];
    if (q && first) {
      q.value = first.aggregate === 'formula' ? '' : first.field || '';
      q.aggregate = first.aggregate;
    }
    if (q?.sortMetric && q.sortMetric >= Math.max(1, q.metrics.length)) {
      q.sortMetric = 0;
    }
  }

  private moveOrRemoveMetric(q: EditableAnalysisQuery, from: number, to?: number): void {
    const previous = [...q.metrics];
    const [metric] = q.metrics.splice(from, 1);
    if (metric && to !== undefined) q.metrics.splice(to, 0, metric);
    const newIndex = (old: number): number => {
      const item = previous[old];
      return item ? q.metrics.indexOf(item) : -1;
    };
    q.sortMetric = Math.max(0, newIndex(q.sortMetric ?? 0));
    q.chartMetric = Math.max(0, newIndex(q.chartMetric));
    if (q.having) {
      q.having = q.having.flatMap((rule) => {
        const index = newIndex(Number(rule.field.slice(1)));
        return index < 0 ? [] : [{ ...rule, field: 'M' + String(index) }];
      });
    }
    if (q.metrics.length) this.syncFirstMetric();
    else {
      q.value = '';
      q.aggregate = 'count';
    }
  }

  addMetric(field: string): void {
    const q = this.state.query;
    if (!q) return;
    if (!q.metrics.length && q.value) {
      q.metrics.push({ field: q.value, aggregate: q.aggregate, name: '' });
    }
    if (q.metrics.length >= 6) {
      this.toast(localize('ui.queryEditor.upIndicatorsPerAnalysis'), 'warning');
      return;
    }
    const fields = this.allFields();
    const choice = field || fields.find((f) => this.isMeasureField(f))?.id || '';
    const choiceField = fields.find((f) => f.id === choice);
    q.metrics.push({
      field: choice,
      aggregate: choiceField && this.isMeasureField(choiceField) ? 'sum' : 'count',
      name: '',
    });
    this.syncFirstMetric();
    this.renderBuilder();
    this.notifyMutated();
  }

  addFilterForField(fieldId: string): void {
    const q = this.state.query;
    if (!q) return;
    if (q.filters.length >= 8) {
      this.toast(localize('ui.workspace.maximumFilteringCriteria'), 'warning');
      return;
    }
    q.filters.push({ field: fieldId, op: 'eq', value: '' });
    this.renderRules();
    this.notifyMutated();
  }

  addHavingRule(): void {
    const q = this.state.query;
    if (!q) return;
    const having = (q.having ??= []);
    if (having.length >= 6) {
      this.toast(localize('ui.workspace.maximumFilteringCriteria'), 'warning');
      return;
    }
    having.push({ field: 'M0', op: 'gt', value: '' });
    this.renderHaving();
    this.notifyMutated();
  }

  public renderMetricEditor(): void {
    const q = this.state.query;
    if (!q) return;
    const list = requireEl('analysisMetricEditor');
    list.replaceChildren();
    const metrics: AnalysisMetric[] = q.metrics.length
      ? q.metrics
      : [{ field: q.value || '', aggregate: q.aggregate, name: '' }];
    const adopt = (): void => {
      if (!q.metrics.length) q.metrics = metrics;
    };
    metrics.forEach((metric, i) => {
      const row = document.createElement('div');
      row.className = 'analysis-metric-row';
      if (metric.aggregate === 'formula') {
        const formulaBox = document.createElement('div');
        formulaBox.className = 'analysis-metric-formula-input';
        const formulaInput = document.createElement('input');
        formulaInput.className = 'analysis-control';
        formulaInput.value = metric.formula || '';
        formulaInput.placeholder = 'SUM([C1]) / SUM([C2])';
        formulaInput.title = metric.formula || '';
        formulaInput.onchange = (): void => {
          adopt();
          metric.formula = formulaInput.value.trim();
          this.notifyMutated();
        };
        const fxBtn = document.createElement('button');
        fxBtn.type = 'button';
        fxBtn.className = 'analysis-quiet-button';
        fxBtn.textContent = 'fx';
        fxBtn.title = localize('ui.queryEditor.calcMetric');
        fxBtn.onclick = (): void => {
          adopt();
          this.callbacks.onOpenFormula?.('metric', { editMetric: metric });
        };
        formulaBox.append(formulaInput, fxBtn);
        row.append(formulaBox);
      } else {
        const field = this.fieldSelect(metric.field || '', localize('ui.common.numberRecords'));
        field.title = localize('ui.queryEditor.fieldsInvolvedStatistics');
        field.onchange = (): void => {
          adopt();
          metric.field = field.value;
          if (i === 0) this.syncFirstMetric();
          this.renderBuilder();
          this.notifyMutated();
        };
        row.append(field);
      }

      const agg = document.createElement('select');
      agg.className = 'analysis-control';
      for (const [value, label] of AGGREGATIONS) agg.append(new Option(label, value));
      agg.value = metric.aggregate;
      agg.onchange = (): void => {
        adopt();
        metric.aggregate = parseAggregateKind(agg.value);
        if (metric.aggregate === 'formula') {
          metric.field = '';
          if (!metric.formula) {
            this.callbacks.onOpenFormula?.('metric', { editMetric: metric });
          }
        } else {
          delete metric.formula;
        }
        if (i === 0) this.syncFirstMetric();
        this.renderBuilder();
        this.notifyMutated();
      };

      const remove = document.createElement('button');
      remove.type = 'button';
      remove.textContent = '×';
      remove.title = localize('ui.queryEditor.removeMetrics');
      remove.onclick = (): void => {
        adopt();
        this.moveOrRemoveMetric(q, i);
        this.renderBuilder();
        this.notifyMutated();
      };

      const presentation = document.createElement('div');
      presentation.className = 'analysis-metric-comparison';

      const aliasLabel = document.createElement('label');
      aliasLabel.textContent = localize('ui.queryEditor.metricAlias');
      const aliasInput = document.createElement('input');
      aliasInput.className = 'analysis-control';
      aliasInput.maxLength = 80;
      aliasInput.placeholder = this.metricCaption({ ...metric, name: '' });
      aliasInput.value = metric.name || '';
      aliasInput.onchange = (): void => {
        adopt();
        metric.name = aliasInput.value.trim();
        this.renderBuilder();
        this.notifyMutated();
      };
      aliasLabel.append(aliasInput);
      presentation.append(aliasLabel);

      const compareLabel = document.createElement('label');
      compareLabel.textContent = localize('ui.queryEditor.resultDisplay');
      const compare = document.createElement('select');
      compare.className = 'analysis-control analysis-comparison-mode';
      compare.setAttribute('aria-label', localize('ui.queryEditor.metricResultDisplay', { i: i + 1 }));
      for (const [value, label] of COMPARISON_MODES) compare.append(new Option(label, value));
      compare.value = metric.comparison || '';
      compare.onchange = (): void => {
        adopt();
        metric.comparison = parseComparisonMode(compare.value);
        if (!isAxisComparison(metric)) delete metric.comparisonAxis;
        if (metric.comparison !== 'moving_avg') delete metric.comparisonWindow;
        else if (!metric.comparisonWindow) metric.comparisonWindow = 3;
        this.syncFirstMetric();
        this.renderBuilder();
        this.notifyMutated();
      };
      compareLabel.append(compare);
      presentation.append(compareLabel);

      if (isAxisComparison(metric)) {
        const axisLabel = document.createElement('label');
        axisLabel.textContent = localize('ui.queryEditor.cumulativeDirection');
        const axis = document.createElement('select');
        axis.className = 'analysis-control analysis-comparison-axis';
        axis.setAttribute('aria-label', localize('ui.queryEditor.metricCumulativeDirection', { i: i + 1 }));
        axis.append(
          new Option(localize('ui.queryEditor.alongRowSortedCategory'), 'rows'),
          new Option(localize('ui.queryEditor.sortColumnSortedColumnLabel'), 'columns'),
        );
        axis.value = metric.comparisonAxis || 'rows';
        axis.onchange = (): void => {
          adopt();
          metric.comparisonAxis = axis.value === 'columns' ? 'columns' : 'rows';
          this.notifyMutated();
        };
        axisLabel.append(axis);
        presentation.append(axisLabel);
      }

      if (metric.comparison === 'moving_avg') {
        const winLabel = document.createElement('label');
        winLabel.textContent = localize('ui.queryEditor.movingAvgWindow');
        const winInput = document.createElement('input');
        winInput.type = 'number';
        winInput.min = '2';
        winInput.max = '24';
        winInput.className = 'analysis-control';
        winInput.value = String(metric.comparisonWindow || 3);
        winInput.onchange = (): void => {
          adopt();
          const v = Math.min(24, Math.max(2, Number.parseInt(winInput.value, 10) || 3));
          metric.comparisonWindow = v;
          winInput.value = String(v);
          this.notifyMutated();
        };
        winLabel.append(winInput);
        presentation.append(winLabel);
      }

      if (metrics.length > 1) {
        const sortBtn = document.createElement('button');
        sortBtn.type = 'button';
        const activeSort = (q.sortMetric ?? 0) === i;
        sortBtn.className = `analysis-metric-sort-btn${activeSort ? ' is-active' : ''}`;
        sortBtn.textContent = localize('ui.queryEditor.sortByMetric');
        sortBtn.onclick = (): void => {
          adopt();
          q.sortMetric = i;
          if (q.sort === 'label_asc' || q.sort === 'label_desc') q.sort = 'value_desc';
          this.renderBuilder();
          this.notifyMutated();
        };
        presentation.append(sortBtn);
      }

      row.append(agg, remove, presentation);
      list.append(row);
    });
  }

  allFields(): DashboardFieldChoice[] {
    const additional: DashboardFieldChoice[] = (this.state.query?.transforms ?? []).map((t) => ({
      id: t.id,
      name: t.name,
      numeric: NUMERIC_TRANSFORM_OPS.has(t.op),
    }));
    return [...this.state.fields, ...additional];
  }

  private fieldSelect(
    value = '',
    emptyLabel = localize('ui.common.selectFields'),
    choices: readonly { readonly id: string; readonly name: string }[] = this.allFields(),
  ): HTMLSelectElement {
    const el = document.createElement('select');
    el.className = 'analysis-control';
    el.append(new Option(emptyLabel, ''));
    for (const f of choices) el.append(new Option(f.name, f.id));
    el.value = value;
    return el;
  }

  private renderFieldGroup(
    title: string,
    items: readonly DashboardFieldChoice[],
    isMeasureGroup: boolean,
  ): DocumentFragment {
    const frag = document.createDocumentFragment();
    if (!items.length) return frag;
    const head = document.createElement('div');
    head.className = `analysis-field-group-head${isMeasureGroup ? ' is-measure' : ''}`;
    head.textContent = `${title} (${items.length})`;
    frag.append(head);

    for (const field of items) {
      const wrapper = document.createElement('div');
      wrapper.className = 'analysis-field-wrapper';
      const chip = document.createElement('button');
      chip.type = 'button';
      chip.className = `analysis-field-chip${isMeasureGroup ? ' is-measure' : ' is-dim'}`;
      chip.draggable = true;
      chip.title = localize('ui.queryEditor.dragRowsColumnsOrSummary');
      chip.dataset.field = field.id;
      const type = document.createElement('span');
      type.className = 'analysis-type';
      type.textContent = field.id.startsWith('D_') ? 'fx' : isMeasureGroup ? '#' : 'Aa';
      const name = document.createElement('span');
      name.textContent = field.name;
      chip.append(type, name);
      chip.addEventListener('dragstart', (e: DragEvent) => {
        e.dataTransfer?.setData('text/plain', field.id);
        if (e.dataTransfer) e.dataTransfer.effectAllowed = 'copyMove';
      });
      chip.addEventListener('click', () => this.addField(field.id, isMeasureGroup ? 'values' : 'rows'));
      wrapper.append(chip);

      const quick = document.createElement('div');
      quick.className = 'analysis-field-quick';
      const mkQuick = (label: string, titleStr: string, handler: () => void): HTMLButtonElement => {
        const b = document.createElement('button');
        b.type = 'button';
        b.className = 'analysis-field-quick-btn';
        b.textContent = label;
        b.title = titleStr;
        b.onclick = (ev: MouseEvent): void => {
          ev.stopPropagation();
          handler();
        };
        return b;
      };
      quick.append(
        mkQuick(localize('ui.queryEditor.quickAddRow'), localize('ui.queryEditor.rowDim'), () =>
          this.addField(field.id, 'rows'),
        ),
        mkQuick(localize('ui.queryEditor.quickAddCol'), localize('ui.queryEditor.colDim'), () =>
          this.addField(field.id, 'columns'),
        ),
        mkQuick(localize('ui.queryEditor.quickAddVal'), localize('ui.queryEditor.valMetric'), () =>
          this.addField(field.id, 'values'),
        ),
        mkQuick(localize('ui.queryEditor.quickAddFilter'), localize('ui.queryEditor.filterCrit'), () =>
          this.addFilterForField(field.id),
        ),
        mkQuick(
          '⇄',
          isMeasureGroup ? localize('ui.queryEditor.toDimension') : localize('ui.queryEditor.toMeasure'),
          () => {
            this.roleOverrides.set(field.id, isMeasureGroup ? 'dim' : 'measure');
            this.renderFields();
          },
        ),
      );
      wrapper.append(quick);

      if (!field.id.startsWith('D_')) {
        const sourceField = this.state.fields.find((f) => f.id === field.id);
        if (sourceField) {
          const info = document.createElement('button');
          info.type = 'button';
          info.className = 'analysis-field-info-btn';
          info.title = localize('ui.queryEditor.viewFieldStatisticsCommonValues');
          info.setAttribute(
            'aria-label',
            localize('ui.queryEditor.viewFieldStatistics', { name: field.name }),
          );
          info.innerHTML = icon('info', 'icon icon-small');
          info.onclick = (): void => {
            void this.loadFieldProfile(sourceField);
          };
          wrapper.append(info);
        }
      }
      frag.append(wrapper);
    }
    return frag;
  }

  renderFields(): void {
    const list = requireEl('analysisFields');
    list.replaceChildren();
    const all = this.allFields();
    const countEl = byId('analysisFieldCount');
    if (countEl) countEl.textContent = String(all.length);
    const q = requireInput('analysisFieldSearch').value.trim().toLocaleLowerCase();
    const matched = all.filter(
      (field) => !q || `${field.name} ${field.id}`.toLocaleLowerCase().includes(q),
    );
    const dims = matched.filter((f) => !this.isMeasureField(f));
    const measures = matched.filter((f) => this.isMeasureField(f));
    const fragment = document.createDocumentFragment();
    fragment.append(
      this.renderFieldGroup(localize('ui.queryEditor.dimensions'), dims, false),
      this.renderFieldGroup(localize('ui.queryEditor.measures'), measures, true),
    );
    list.append(fragment);
  }

  addField(id: string, zone: 'rows' | 'columns' | 'values'): void {
    const q = this.state.query;
    const fields = this.allFields();
    if (!q || !fields.some((f) => f.id === id)) return;
    if (zone === 'rows' || zone === 'columns') {
      q.rows = q.rows.filter((x) => x !== id);
      q.columns = q.columns.filter((x) => x !== id);
    }
    if (zone === 'rows') {
      if (q.rows.length >= 3) {
        this.toast(localize('ui.queryEditor.supportsUpRowDimensions'), 'warning');
        return;
      }
      q.rows.push(id);
    }
    if (zone === 'columns') {
      q.columns = [id];
    }
    if (zone === 'values') {
      if (q.metrics.length) {
        this.addMetric(id);
        return;
      }
      q.value = id;
      const target = fields.find((f) => f.id === id);
      if (q.aggregate === 'count' && target && this.isMeasureField(target)) {
        q.aggregate = 'sum';
      }
      q.metrics = [{ field: id, aggregate: q.aggregate, name: '' }];
      this.syncFirstMetric();
    }
    this.renderBuilder();
    this.notifyMutated();
  }

  private closePopover(): void {
    const pop = byId('analysisFieldPopover');
    if (pop) {
      pop.hidden = true;
      pop.replaceChildren();
    }
    if (this.popoverCloser) {
      document.removeEventListener('mousedown', this.popoverCloser);
      this.popoverCloser = null;
    }
  }

  private openDimPopover(anchor: HTMLElement, fieldId: string, zone: 'rows' | 'columns'): void {
    const q = this.state.query;
    const pop = byId('analysisFieldPopover');
    if (!q || !pop) return;
    this.closePopover();

    const existingGran = q.transforms.find((t) => t.id === fieldId && t.id.startsWith('D_gran_'));
    const baseSourceId = existingGran ? existingGran.source : fieldId;
    const activeOp: AnalysisTransformOp | '' = existingGran ? existingGran.op : '';

    const head = document.createElement('div');
    head.className = 'analysis-pop-head';
    head.textContent = `${this.fieldName(baseSourceId)} · ${localize('ui.queryEditor.dateGranularity')}`;
    pop.append(head);

    const granWrap = document.createElement('div');
    granWrap.className = 'analysis-pop-pills';
    for (const [op, label] of DATE_GRANULARITIES) {
      const btn = document.createElement('button');
      btn.type = 'button';
      btn.className = `analysis-pop-pill${activeOp === op ? ' is-active' : ''}`;
      btn.textContent = label;
      btn.onclick = (): void => {
        if (!op) {
          // Restore base source column
          if (existingGran) {
            q[zone] = q[zone].map((x) => (x === fieldId ? baseSourceId : x));
            if (!q.rows.includes(existingGran.id) && !q.columns.includes(existingGran.id)) {
              q.transforms = q.transforms.filter((t) => t.id !== existingGran.id);
            }
          }
        } else {
          const granId = `D_gran_${baseSourceId}_${op}`;
          let step = q.transforms.find((t) => t.id === granId);
          if (!step) {
            if (q.transforms.length >= 12) {
              this.toast(localize('ui.workspace.upCalculatedColumnsRemoveSome'), 'warning');
              return;
            }
            step = {
              id: granId,
              name: `${this.fieldName(baseSourceId)}(${label})`,
              source: baseSourceId,
              op,
              arg: '',
            };
            q.transforms.push(step);
          }
          q[zone] = q[zone].map((x) => (x === fieldId ? granId : x));
          if (existingGran && existingGran.id !== granId && !q.rows.includes(existingGran.id) && !q.columns.includes(existingGran.id)) {
            q.transforms = q.transforms.filter((t) => t.id !== existingGran.id);
          }
        }
        this.closePopover();
        this.renderFields();
        this.renderBuilder();
        this.notifyMutated();
      };
      granWrap.append(btn);
    }
    pop.append(granWrap);

    const actions = document.createElement('div');
    actions.className = 'analysis-pop-actions';
    const moveBtn = document.createElement('button');
    moveBtn.type = 'button';
    moveBtn.className = 'analysis-quiet-button';
    moveBtn.textContent =
      zone === 'rows'
        ? localize('ui.queryEditor.colDim')
        : localize('ui.queryEditor.rowDim');
    moveBtn.onclick = (): void => {
      this.closePopover();
      this.addField(fieldId, zone === 'rows' ? 'columns' : 'rows');
    };
    const fltBtn = document.createElement('button');
    fltBtn.type = 'button';
    fltBtn.className = 'analysis-quiet-button';
    fltBtn.textContent = localize('ui.queryEditor.quickAddFilter');
    fltBtn.onclick = (): void => {
      this.closePopover();
      this.addFilterForField(fieldId);
    };
    actions.append(moveBtn, fltBtn);
    pop.append(actions);

    const rect = anchor.getBoundingClientRect();
    pop.style.left = `${Math.max(8, Math.min(window.innerWidth - 268, rect.left))}px`;
    pop.style.top = `${Math.min(window.innerHeight - 190, rect.bottom + 6)}px`;
    pop.hidden = false;

    this.popoverCloser = (ev: MouseEvent): void => {
      if (ev.target instanceof Node && !pop.contains(ev.target) && !anchor.contains(ev.target)) {
        this.closePopover();
      }
    };
    setTimeout(() => {
      if (this.popoverCloser) document.addEventListener('mousedown', this.popoverCloser);
    }, 0);
  }

  renderBuilder(): void {
    const q = this.state.query;
    if (!q) return;
    requireSelect('analysisLayout').value = q.layout;
    for (const zone of ['rows', 'columns', 'values'] as const) {
      const zoneId =
        zone === 'rows'
          ? 'analysisRowsZone'
          : zone === 'columns'
            ? 'analysisColumnsZone'
            : 'analysisValuesZone';
      const el = requireEl(zoneId);
      el.replaceChildren();
      const metrics = q.metrics;
      const ids: readonly string[] =
        zone === 'values'
          ? metrics.length
            ? metrics.map((m) => m.field || '')
            : q.value
              ? [q.value]
              : []
          : q[zone];
      ids.forEach((id, index) => {
        const chip = document.createElement('div');
        chip.className = `analysis-selected-chip${zone === 'values' ? ' is-metric' : ''}`;
        chip.draggable = true;
        const title = document.createElement('button');
        title.type = 'button';
        title.className = 'analysis-chip-label-btn';
        const metricItem = zone === 'values' ? metrics[index] : undefined;
        title.textContent = metricItem ? this.metricCaption(metricItem) : this.fieldName(id);
        title.title = localize('ui.queryEditor.configureField');
        if (zone === 'rows' || zone === 'columns') {
          title.addEventListener('click', () => this.openDimPopover(chip, id, zone));
        } else {
          title.addEventListener('click', () => {
            const editor = byId('analysisMetricEditor');
            editor?.scrollIntoView({ block: 'nearest' });
          });
        }
        const remove = document.createElement('button');
        remove.type = 'button';
        remove.className = 'analysis-chip-remove';
        remove.textContent = '×';
        remove.title = localize('ui.queryEditor.removeFields');
        remove.addEventListener('click', () => {
          if (zone === 'values') {
            this.moveOrRemoveMetric(q, index);
          } else {
            q[zone] = q[zone].filter((v) => v !== id);
          }
          this.renderBuilder();
          this.notifyMutated();
        });

        // Drag-to-reorder pills within rows or metrics, or move between rows <-> columns
        chip.addEventListener('dragstart', (e: DragEvent) => {
          e.dataTransfer?.setData('text/plain', id);
          e.dataTransfer?.setData('application/x-excellens-pill', JSON.stringify({ zone, index, id }));
          if (e.dataTransfer) e.dataTransfer.effectAllowed = 'move';
        });
        chip.addEventListener('dragover', (e: DragEvent) => {
          e.preventDefault();
          chip.classList.add('is-reorder-target');
        });
        chip.addEventListener('dragleave', () => chip.classList.remove('is-reorder-target'));
        chip.addEventListener('drop', (e: DragEvent) => {
          const raw = e.dataTransfer?.getData('application/x-excellens-pill');
          chip.classList.remove('is-reorder-target');
          if (!raw) return;
          try {
            const dragged = JSON.parse(raw) as { zone?: string; index?: number };
            if (dragged.zone === zone && typeof dragged.index === 'number' && Number.isInteger(dragged.index) && dragged.index >= 0 && dragged.index < ids.length && dragged.index !== index) {
              e.preventDefault();
              e.stopPropagation();
              if (zone === 'rows') {
                const [moved] = q.rows.splice(dragged.index, 1);
                if (moved !== undefined) q.rows.splice(index, 0, moved);
              } else if (zone === 'values' && q.metrics.length > 1) {
                this.moveOrRemoveMetric(q, dragged.index, index);
              }
              this.renderBuilder();
              this.notifyMutated();
            }
          } catch {
            // Fall through to zone drop handler
          }
        });

        chip.append(title, remove);
        el.append(chip);
      });
    }
    const aggSelect = requireSelect('analysisAggregate');
    aggSelect.value = q.aggregate;
    aggSelect.disabled = q.metrics.length > 1 || q.aggregate === 'formula';
    requireSelect('analysisSort').value = q.sort || 'value_desc';
    const colSort = byId('analysisColumnSort');
    if (colSort instanceof HTMLSelectElement) {
      colSort.value = q.columnSort || '';
    }
    const fltLogic = byId('analysisFilterLogic');
    if (fltLogic instanceof HTMLSelectElement) {
      fltLogic.value = q.filterLogic === 'or' ? 'or' : 'and';
    }
    requireInput('analysisTop').value = String(q.top);
    const topOtherEl = byId('analysisTopOther');
    if (topOtherEl instanceof HTMLInputElement) {
      const canMergeOther = q.top > 0 && q.layout !== 'tree';
      if (!canMergeOther) q.topOther = false;
      topOtherEl.disabled = !canMergeOther;
      topOtherEl.checked = Boolean(q.topOther) && canMergeOther;
    }
    requireInput('analysisPrecision').value = String(q.precision);
    requireSelect('analysisChartSelect').value = q.chart || 'bar';
    this.renderMetricEditor();
    this.renderRules();
    this.renderHaving();
    this.renderTransforms();
  }

  private async openFilterValuePicker(
    anchor: HTMLElement,
    fieldId: string,
    input: HTMLInputElement,
    onUpdate: (next: string) => void,
  ): Promise<void> {
    const loader = this.callbacks.loadFrequentValues;
    const pop = byId('analysisFieldPopover');
    if (!loader || !pop || !fieldId || fieldId.startsWith('D_')) return;
    this.closePopover();
    const head = document.createElement('div');
    head.className = 'analysis-pop-head';
    head.textContent = `${this.fieldName(fieldId)} · ${localize('ui.queryEditor.pickValues')}`;
    const list = document.createElement('div');
    list.className = 'analysis-pop-checklist';
    list.textContent = localize('ui.dashboard.calculating');
    pop.append(head, list);

    const rect = anchor.getBoundingClientRect();
    pop.style.left = `${Math.max(8, Math.min(window.innerWidth - 268, rect.left))}px`;
    pop.style.top = `${Math.min(window.innerHeight - 240, rect.bottom + 6)}px`;
    pop.hidden = false;

    const closer = (ev: MouseEvent): void => {
      if (ev.target instanceof Node && !pop.contains(ev.target) && !anchor.contains(ev.target)) {
        this.closePopover();
      }
    };
    this.popoverCloser = closer;
    setTimeout(() => {
      if (this.popoverCloser === closer) document.addEventListener('mousedown', closer);
    }, 0);

    try {
      const frequent = await loader(fieldId);
      if (this.popoverCloser !== closer) return;
      list.replaceChildren();
      const selected = new Set(
        input.value
          .split(input.value.includes('|') ? '|' : ',')
          .map((s) => s.trim())
          .filter(Boolean),
      );
      for (const item of frequent.slice(0, 20)) {
        const lbl = document.createElement('label');
        lbl.className = 'analysis-pop-check';
        const cb = document.createElement('input');
        cb.type = 'checkbox';
        cb.checked = selected.has(item.value);
        cb.onchange = (): void => {
          if (cb.checked) selected.add(item.value);
          else selected.delete(item.value);
          const joined = [...selected].join('|');
          input.value = joined;
          onUpdate(joined);
        };
        const txt = document.createElement('span');
        txt.textContent = item.value || localize('ui.common.empty');
        const cnt = document.createElement('small');
        cnt.textContent = String(item.count);
        lbl.append(cb, txt, cnt);
        list.append(lbl);
      }
      if (!frequent.length) {
        list.textContent = localize('ui.common.none');
      }
    } catch {
      list.textContent = localize('ui.common.none');
    }
  }

  renderRules(): void {
    const q = this.state.query;
    if (!q) return;
    const list = requireEl('analysisFilterList');
    list.replaceChildren();
    q.filters.forEach((f, i) => {
      const box = document.createElement('div');
      box.className = 'analysis-rule';
      const h = document.createElement('div');
      h.className = 'analysis-rule-header';
      const select = this.fieldSelect(f.field, localize('ui.common.field'));
      select.onchange = (): void => {
        f.field = select.value;
        this.notifyMutated();
      };
      h.append(select);
      const remove = document.createElement('button');
      remove.type = 'button';
      remove.className = 'analysis-rule-remove';
      remove.textContent = '×';
      remove.onclick = (): void => {
        q.filters.splice(i, 1);
        this.renderRules();
        this.notifyMutated();
      };
      h.append(remove);

      const controls = document.createElement('div');
      controls.className = 'analysis-rule-controls';
      const op = document.createElement('select');
      op.className = 'analysis-control';
      for (const [val, label] of FILTER_OPERATIONS) op.append(new Option(label, val));
      op.value = f.op;
      controls.append(op);

      const input = document.createElement('input');
      input.className = 'analysis-control';
      input.value = f.value || '';
      input.onchange = (): void => {
        f.value = input.value;
        this.notifyMutated();
      };
      input.oninput = (): void => {
        f.value = input.value;
      };
      const pickBtn = document.createElement('button');
      pickBtn.type = 'button';
      pickBtn.className = 'analysis-symbol-button';
      pickBtn.title = localize('ui.queryEditor.pickValues');
      pickBtn.innerHTML = icon('list', 'icon icon-small');
      pickBtn.onclick = (): void => {
        void this.openFilterValuePicker(pickBtn, f.field, input, (next) => {
          f.value = next;
          if (f.op !== 'in' && next.includes('|')) {
            f.op = 'in';
            op.value = 'in';
          }
          this.notifyMutated();
        });
      };

      const syncOp = (): void => {
        f.op = parseFilterOp(op.value);
        input.disabled = f.op === 'blank' || f.op === 'notblank';
        pickBtn.hidden = !(
          this.callbacks.loadFrequentValues &&
          (f.op === 'in' || f.op === 'eq') &&
          Boolean(f.field) &&
          !f.field.startsWith('D_')
        );
        input.placeholder =
          f.op === 'between'
            ? localize('ui.queryEditor.orDateDate')
            : f.op === 'in'
              ? localize('ui.queryEditor.multipleItemsSeparated')
              : localize('ui.queryEditor.matchValue');
      };
      op.onchange = (): void => {
        syncOp();
        this.notifyMutated();
      };
      syncOp();
      controls.append(input, pickBtn);
      box.append(h, controls);
      list.append(box);
    });
  }

  renderHaving(): void {
    const q = this.state.query;
    const list = byId('analysisHavingList');
    if (!q || !list) return;
    list.replaceChildren();
    const having = q.having ?? [];
    const metrics: readonly AnalysisMetric[] = q.metrics.length
      ? q.metrics
      : [{ field: q.value || '', aggregate: q.aggregate, name: '' }];
    having.forEach((f, i) => {
      const box = document.createElement('div');
      box.className = 'analysis-rule';
      const h = document.createElement('div');
      h.className = 'analysis-rule-header';
      const metricSel = document.createElement('select');
      metricSel.className = 'analysis-control';
      metrics.forEach((m, idx) => {
        metricSel.append(new Option(this.metricCaption(m), `M${idx}`));
      });
      metricSel.value = f.field || 'M0';
      metricSel.onchange = (): void => {
        f.field = metricSel.value;
        this.notifyMutated();
      };
      const remove = document.createElement('button');
      remove.type = 'button';
      remove.className = 'analysis-rule-remove';
      remove.textContent = '×';
      remove.onclick = (): void => {
        having.splice(i, 1);
        this.renderHaving();
        this.notifyMutated();
      };
      h.append(metricSel, remove);

      const controls = document.createElement('div');
      controls.className = 'analysis-rule-controls';
      const op = document.createElement('select');
      op.className = 'analysis-control';
      for (const [val, label] of HAVING_OPERATIONS) op.append(new Option(label, val));
      op.value = f.op;
      const input = document.createElement('input');
      input.className = 'analysis-control';
      input.value = f.value || '';
      input.disabled = f.op === 'blank' || f.op === 'notblank';
      input.placeholder =
        f.op === 'between' ? '100..500' : localize('ui.queryEditor.matchValue');
      op.onchange = (): void => {
        f.op = parseFilterOp(op.value);
        input.disabled = f.op === 'blank' || f.op === 'notblank';
        this.notifyMutated();
      };
      input.oninput = (): void => {
        f.value = input.value;
      };
      input.onchange = (): void => {
        f.value = input.value;
        this.notifyMutated();
      };
      controls.append(op, input);
      box.append(h, controls);
      list.append(box);
    });
  }

  public removeTransform(id: string): void {
    const q = this.state.query;
    if (!q) return;
    const removed = new Set([id]);
    for (const step of q.transforms) {
      if (removed.has(step.source)) removed.add(step.id);
    }
    q.transforms = q.transforms.filter((t) => !removed.has(t.id));
    q.filters = q.filters.filter((f) => !removed.has(f.field));
    q.rows = q.rows.filter((rowId) => !removed.has(rowId));
    q.columns = q.columns.filter((colId) => !removed.has(colId));
    q.metrics = q.metrics.filter((m) => !m.field || !removed.has(m.field));
    if (removed.has(q.value)) {
      q.value = '';
      q.aggregate = 'count';
    }
    this.syncFirstMetric();
    this.renderFields();
    this.renderBuilder();
    this.notifyMutated();
  }

  renderTransforms(): void {
    const q = this.state.query;
    if (!q) return;
    const list = requireEl('analysisTransformList');
    list.replaceChildren();
    q.transforms.forEach((t, i) => {
      const box = document.createElement('div');
      box.className = 'analysis-rule';
      const row = document.createElement('div');
      row.className = 'analysis-rule-header';
      const name = document.createElement('input');
      name.className = 'analysis-control';
      name.placeholder = localize('ui.queryEditor.newColumnName');
      name.value = t.name;
      name.oninput = (): void => {
        t.name = name.value || localize('ui.queryEditor.newColumn');
        this.renderFields();
      };
      row.append(name);
      if ((t.op === 'expr' || t.op === 'bucket') && this.callbacks.onOpenFormula) {
        const editBtn = document.createElement('button');
        editBtn.type = 'button';
        editBtn.className = 'analysis-quiet-button';
        editBtn.textContent = 'fx';
        editBtn.onclick = (): void => {
          this.callbacks.onOpenFormula?.(t.op === 'bucket' ? 'bucket' : 'expr', { editTransform: t });
        };
        row.append(editBtn);
      }
      const remove = document.createElement('button');
      remove.type = 'button';
      remove.className = 'analysis-rule-remove';
      remove.textContent = '×';
      remove.title = localize('ui.queryEditor.removeCalculationColumn');
      remove.onclick = (): void => this.removeTransform(t.id);
      row.append(remove);

      const temporal = TEMPORAL_TRANSFORM_OPS.has(t.op);
      const operations: (readonly [AnalysisTransformOp, string])[] = [...TRANSFORM_OPERATIONS];
      if (t.op === 'map_text') operations.push(['map_text', localize('ui.queryEditor.textMapping')]);
      const ops = document.createElement('select');
      ops.className = 'analysis-control';
      for (const [val, label] of operations) ops.append(new Option(label, val));
      ops.value = t.op;
      ops.onchange = (): void => {
        t.op = parseTransformOp(ops.value);
        delete t.mapping;
        t.arg = TEMPORAL_TRANSFORM_OPS.has(t.op) ? 'auto' : '';
        if (t.op === 'expr') t.source = '';
        this.renderFields();
        this.renderTransforms();
        this.notifyMutated();
      };

      const sourceChoices = [
        ...this.state.fields.map((f) => ({ id: f.id, name: f.name })),
        ...q.transforms.slice(0, i).map((step) => ({ id: step.id, name: step.name })),
      ];
      const source = this.fieldSelect(t.source, localize('ui.queryEditor.sourceColumn'), sourceChoices);
      source.hidden = t.op === 'expr';
      source.onchange = (): void => {
        t.source = source.value;
        this.notifyMutated();
      };

      let argControl: HTMLSelectElement | HTMLInputElement;
      if (temporal) {
        const sel = document.createElement('select');
        sel.className = 'analysis-control';
        sel.setAttribute('aria-label', localize('ui.queryEditor.dateOrTimeInputFormat'));
        const dateFormats: readonly (readonly [string, string])[] = [
          ['auto', localize('ui.queryEditor.yearAtFrontTimeAutomatically')],
          ['compact', localize('ui.queryEditor.dateYearMonthArrangedClosely')],
          ['dmy', localize('ui.queryEditor.dayMonthYear')],
          ['mdy', localize('ui.queryEditor.monthDayYear')],
        ];
        for (const [val, label] of dateFormats) sel.append(new Option(label, val));
        sel.value = t.arg || 'auto';
        sel.onchange = (): void => {
          t.arg = sel.value;
          this.notifyMutated();
        };
        argControl = sel;
      } else {
        const inp = document.createElement('input');
        inp.className = 'analysis-control';
        inp.setAttribute('aria-label', localize('ui.queryEditor.conversionParameters'));
        inp.placeholder =
          t.op === 'expr'
            ? '[C3] - [C4]'
            : t.op === 'bucket'
              ? '<100:低;100..500:中;>500:高'
              : t.op === 'split'
                ? '-=>1'
                : t.op === 'substr'
                  ? '1,4'
                  : localize('ui.queryEditor.constantFindReplace');
        inp.value = t.arg || '';
        inp.hidden = ARGLESS_TRANSFORM_OPS.has(t.op);
        inp.onchange = (): void => {
          t.arg = inp.value;
          this.notifyMutated();
        };
        inp.oninput = (): void => {
          t.arg = inp.value;
        };
        argControl = inp;
      }

      const controls = document.createElement('div');
      controls.className = 'analysis-rule-controls';
      controls.append(source, ops);
      argControl.style.marginTop = '7px';
      box.append(row, controls, argControl);
      if (temporal) {
        const note = document.createElement('small');
        note.className = 'analysis-conversion-note';
        note.textContent = localize('ui.queryEditor.convertDuringAnalysisInvalidOr');
        box.append(note);
      }
      if (t.op === 'map_text') {
        const detail = document.createElement('details');
        detail.className = 'analysis-mapping-details';
        const summary = document.createElement('summary');
        summary.textContent = localize('ui.queryEditor.textMappingViewOriginal', {
          detail: t.mapping?.length ?? 0,
        });
        const content = document.createElement('pre');
        detail.append(summary, content);
        detail.addEventListener('toggle', () => {
          if (detail.open) {
            content.textContent = (t.mapping ?? [])
              .map((entry) => `${JSON.stringify(entry.from)} → ${JSON.stringify(entry.to)}`)
              .join('\n');
          }
        });
        box.append(detail);
      }
      list.append(box);
    });
  }
}
