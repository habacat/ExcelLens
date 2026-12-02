import type { AnalysisField, AnalysisMetric, AnalysisResult, AnalysisSortOrder, AnalysisTransform } from '../contracts/analysis.ts';
import type { ToastFn } from '../contracts/common.ts';
import { byId, queryButton, requireButton, requireInput, requireSelect } from '../core/dom.ts';
import { t as localize } from '../core/i18n.ts';
import { FormulaBuilderModal, type FormulaBuilderMode } from './formula-builder.ts';
import { effectiveMetrics, type EditableAnalysisQuery } from './pivot-view.ts';
import { type QueryEditor, parseAggregateKind } from './query-editor.ts';

const VALID_ZONES = new Set<string>(['rows', 'columns', 'values']);
const VALID_SORTS = new Set<string>(['', 'value_desc', 'value_asc', 'label_asc', 'label_desc']);

function parseSortOrder(raw: string): AnalysisSortOrder {
  return VALID_SORTS.has(raw) ? (raw as AnalysisSortOrder) : 'value_desc';
}

interface DraftState {
  readonly opened: boolean;
  readonly tab: string;
  readonly fieldsReady: boolean;
  readonly fieldsLoading: boolean;
  readonly activeResult: AnalysisResult | null;
  readonly fields: readonly AnalysisField[];
  readonly query: EditableAnalysisQuery | null;
}

// Edits the current query draft. Scheduling and applying modal edits both
// check that the workspace still owns that draft.
export class WorkspaceQueryControls {
  private readonly formulaBuilder = new FormulaBuilderModal();
  private autoRunTimer: ReturnType<typeof setTimeout> | undefined;
  private readonly state: DraftState;
  private readonly queryEditor: QueryEditor;
  private readonly toast: ToastFn;
  private readonly runQuery: () => Promise<void>;

  constructor(state: DraftState, editor: QueryEditor, toast: ToastFn, runQuery: () => Promise<void>) {
    this.state = state;
    this.queryEditor = editor;
    this.toast = toast;
    this.runQuery = runQuery;
  }

  cancelAutoRun(): void {
    if (this.autoRunTimer !== undefined) clearTimeout(this.autoRunTimer);
    this.autoRunTimer = undefined;
  }

  markDirty(dirty: boolean): void {
    const badge = byId('analysisDirtyBadge');
    if (badge) badge.hidden = !dirty || !this.state.activeResult;
    const runBtn = queryButton('analysisRun');
    if (runBtn) runBtn.classList.toggle('is-dirty', dirty && Boolean(this.state.activeResult));
  }

  changed(): void {
    this.markDirty(true);
    this.cancelAutoRun();
    const auto = byId('analysisAutoRun');
    if (!(auto instanceof HTMLInputElement) || !auto.checked) return;
    if (!this.state.opened || !this.state.fieldsReady || this.state.fieldsLoading) return;
    const draft = this.state.query;
    this.autoRunTimer = setTimeout(() => {
      this.autoRunTimer = undefined;
      if (!auto.checked || !this.state.opened || this.state.tab !== 'pivot' ||
          !this.state.fieldsReady || this.state.fieldsLoading || !draft || this.state.query !== draft) return;
      const measures = effectiveMetrics(draft);
      const validMeasures = measures.every(
        (m) =>
          m.aggregate === 'count' ||
          (m.aggregate === 'formula' ? Boolean(m.formula?.trim()) : Boolean(m.field)),
      );
      const hasContent =
        draft.rows.length > 0 ||
        draft.columns.length > 0 ||
        measures.some((m) => m.aggregate !== 'count' || Boolean(m.field));
      if (validMeasures && hasContent) {
        void this.runQuery();
      }
    }, 360);
  }

  openFormula(
    mode: FormulaBuilderMode,
    options: { readonly editTransform?: AnalysisTransform; readonly editMetric?: AnalysisMetric } = {},
  ): void {
    const q = this.state.query;
    if (!q) return;
    this.formulaBuilder.open({
      mode,
      fields: this.queryEditor.allFields(),
      editTransform: options.editTransform,
      editMetric: options.editMetric,
      onApplyTransform: (transform, isEdit) => {
        if (!this.state.opened || this.state.query !== q) return;
        if (isEdit && options.editTransform) {
          options.editTransform.name = transform.name;
          options.editTransform.source = transform.source;
          options.editTransform.op = transform.op;
          options.editTransform.arg = transform.arg;
        } else {
          if (q.transforms.length >= 12) {
            this.toast(localize('ui.workspace.upCalculationColumns'), 'warning');
            return;
          }
          q.transforms.push(transform);
        }
        this.queryEditor.renderFields();
        this.queryEditor.renderBuilder();
        this.changed();
      },
      onApplyMetric: (metric, isEdit) => {
        if (!this.state.opened || this.state.query !== q) return;
        if (isEdit && options.editMetric) {
          options.editMetric.name = metric.name;
          options.editMetric.formula = metric.formula;
          options.editMetric.aggregate = 'formula';
          options.editMetric.field = '';
        } else {
          if (!q.metrics.length && q.value) {
            q.metrics.push({ field: q.value, aggregate: q.aggregate, name: '' });
          }
          if (q.metrics.length >= 6) {
            this.toast(localize('ui.queryEditor.upIndicatorsPerAnalysis'), 'warning');
            return;
          }
          q.metrics.push(metric);
        }
        const first = q.metrics[0];
        if (first) {
          q.value = first.aggregate === 'formula' ? '' : first.field || '';
          q.aggregate = first.aggregate;
        }
        this.queryEditor.renderBuilder();
        this.changed();
      },
    });
  }

  private addTransform(op: 'date' | 'trim'): void {
    const { query, fields } = this.state;
    const field = fields[0];
    if (!field || !query) return;
    if (query.transforms.length >= 12) {
      this.toast(localize('ui.workspace.upCalculationColumns'), 'warning');
      return;
    }
    query.transforms.push({
      id: `D_${Date.now().toString(36)}_${query.transforms.length}`,
      name: op === 'date' ? localize('ui.workspace.conversionDate')
        : localize('ui.workspace.calculateColumn', { count: query.transforms.length + 1 }),
      source: field.id,
      op,
      arg: op === 'date' ? 'auto' : '',
    });
    this.queryEditor.renderFields();
    this.queryEditor.renderBuilder();
    this.changed();
  }

  bind(root: HTMLElement): void {
    requireInput('analysisFieldSearch').addEventListener('input', () => this.queryEditor.renderFields());
    root.querySelectorAll<HTMLElement>('[data-analysis-zone]').forEach((zone) => {
      zone.addEventListener('dragover', (e: DragEvent) => {
        e.preventDefault();
        zone.classList.add('drag-over');
      });
      zone.addEventListener('dragleave', () => zone.classList.remove('drag-over'));
      zone.addEventListener('drop', (e: DragEvent) => {
        e.preventDefault();
        zone.classList.remove('drag-over');
        const id = e.dataTransfer?.getData('text/plain') ?? '';
        const targetZone = zone.dataset.analysisZone ?? '';
        if (id && VALID_ZONES.has(targetZone)) {
          this.queryEditor.addField(id, targetZone as 'rows' | 'columns' | 'values');
        }
      });
    });

    requireSelect('analysisLayout').addEventListener('change', () => {
      if (this.state.query) {
        this.state.query.layout = requireSelect('analysisLayout').value === 'tree' ? 'tree' : '';
        if (this.state.query.layout === 'tree') this.state.query.topOther = false;
        this.queryEditor.renderBuilder();
        this.changed();
      }
    });
    requireSelect('analysisAggregate').addEventListener('change', () => {
      const q = this.state.query;
      if (!q) return;
      q.aggregate = parseAggregateKind(requireSelect('analysisAggregate').value);
      const first = q.metrics[0];
      if (first) first.aggregate = q.aggregate;
      this.changed();
    });
    requireSelect('analysisSort').addEventListener('change', () => {
      if (this.state.query) {
        this.state.query.sort = parseSortOrder(requireSelect('analysisSort').value);
        this.changed();
      }
    });
    const colSortSelect = byId('analysisColumnSort');
    if (colSortSelect instanceof HTMLSelectElement) {
      colSortSelect.addEventListener('change', () => {
        if (this.state.query) {
          this.state.query.columnSort = parseSortOrder(colSortSelect.value);
          this.changed();
        }
      });
    }
    const fltLogicSelect = byId('analysisFilterLogic');
    if (fltLogicSelect instanceof HTMLSelectElement) {
      fltLogicSelect.addEventListener('change', () => {
        if (this.state.query) {
          this.state.query.filterLogic = fltLogicSelect.value === 'or' ? 'or' : '';
          this.changed();
        }
      });
    }
    requireInput('analysisTop').addEventListener('change', () => {
      if (this.state.query) {
        this.state.query.top = Number(requireInput('analysisTop').value);
        if (this.state.query.top <= 0) this.state.query.topOther = false;
        this.queryEditor.renderBuilder();
        this.changed();
      }
    });
    const topOtherEl = byId('analysisTopOther');
    if (topOtherEl instanceof HTMLInputElement) {
      topOtherEl.addEventListener('change', () => {
        if (this.state.query) {
          this.state.query.topOther = topOtherEl.checked && this.state.query.top > 0 && this.state.query.layout !== 'tree';
          this.changed();
        }
      });
    }
    requireInput('analysisPrecision').addEventListener('change', () => {
      if (this.state.query) {
        this.state.query.precision = Number(requireInput('analysisPrecision').value);
        this.changed();
      }
    });

    queryButton('analysisFormulaRowBtn')?.addEventListener('click', () => {
      this.openFormula('expr');
    });
    queryButton('analysisFormulaMetricBtn')?.addEventListener('click', () => {
      this.openFormula('metric');
    });
    queryButton('analysisAddHaving')?.addEventListener('click', () => {
      this.queryEditor.addHavingRule();
    });
    requireButton('analysisAddMetric').addEventListener('click', () => this.queryEditor.addMetric(''));
    requireButton('analysisAddFilter').addEventListener('click', () => {
      const firstField = this.state.fields[0];
      const q = this.state.query;
      if (!firstField || !q) return;
      if (q.filters.length >= 8) {
        this.toast(localize('ui.workspace.maximumFilteringCriteria'), 'warning');
        return;
      }
      q.filters.push({ field: firstField.id, op: 'eq', value: '' });
      this.queryEditor.renderRules();
      this.changed();
    });
    requireButton('analysisAddConversion').addEventListener('click', () => this.addTransform('date'));
    requireButton('analysisAddTransform').addEventListener('click', () => this.addTransform('trim'));
  }
}
