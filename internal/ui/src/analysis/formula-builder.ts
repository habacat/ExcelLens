/**
 * Interactive Formula & Calculated Field Builder modal supporting:
 * 1) Row-level calculated columns (`expr` transform)
 * 2) Aggregate-level calculated indicators (`formula` metric, e.g. SUM([A])/SUM([B]))
 * 3) Visual numeric bucketing (`bucket` transform)
 */
import { t as localize } from '../core/i18n.ts';
import type { AnalysisMetric, AnalysisTransform } from '../contracts/analysis.ts';
import { byId, queryButton, requireEl } from '../core/dom.ts';
import type { DashboardFieldChoice } from './dashboard.ts';

export type FormulaBuilderMode = 'expr' | 'metric' | 'bucket';

export interface FormulaBuilderOpenOptions {
  readonly mode: FormulaBuilderMode;
  readonly fields: readonly DashboardFieldChoice[];
  readonly editTransform?: AnalysisTransform;
  readonly editMetric?: AnalysisMetric;
  readonly onApplyTransform: (transform: AnalysisTransform, isEdit: boolean) => void;
  readonly onApplyMetric: (metric: AnalysisMetric, isEdit: boolean) => void;
}

interface BucketDraftRow {
  op: '<' | '<=' | '..' | '>=' | '>' | '=' | 'else';
  value: string;
  label: string;
}

const ROW_FUNCTIONS: readonly (readonly [string, string])[] = Object.freeze([
  ['IF(, , )', 'IF(cond, a, b)'],
  ['ROUND(, 2)', 'ROUND(x, n)'],
  ['ABS()', 'ABS(x)'],
  ['COALESCE(, 0)', 'COALESCE(a, b)'],
  ['MIN(, )', 'MIN(a, b)'],
  ['MAX(, )', 'MAX(a, b)'],
  ['NUM()', 'NUM(text)'],
  ['TEXT()', 'TEXT(x)'],
  ['CONCAT(, )', 'CONCAT(a, b)'],
  ['TRIM()', 'TRIM(s)'],
  ['LEFT(, 4)', 'LEFT(s, n)'],
  ['MID(, 1, 4)', 'MID(s, start, len)'],
  ['CONTAINS(, "")', 'CONTAINS(s, sub)'],
  ['ISBLANK()', 'ISBLANK(x)'],
]);

const AGG_FUNCTIONS: readonly (readonly [string, string])[] = Object.freeze([
  ['SUM()', 'SUM([F])'],
  ['AVG()', 'AVG([F])'],
  ['COUNT()', 'COUNT()'],
  ['COUNTD()', 'COUNTD([F])'],
  ['MEDIAN()', 'MEDIAN([F])'],
  ['STDDEV()', 'STDDEV([F])'],
  ['MIN()', 'MIN([F])'],
  ['MAX()', 'MAX([F])'],
  ['IF(, , )', 'IF(cond, a, b)'],
  ['ROUND(, 4)', 'ROUND(x, n)'],
  ['ABS()', 'ABS(x)'],
  ['COALESCE(, 0)', 'COALESCE(a, 0)'],
]);

function insertAtCursor(area: HTMLTextAreaElement, snippet: string): void {
  const start = area.selectionStart;
  const end = area.selectionEnd;
  const before = area.value.slice(0, start);
  const after = area.value.slice(end);
  area.value = `${before}${snippet}${after}`;
  const paren = snippet.indexOf('(');
  const caret = paren >= 0 && snippet.endsWith(')') ? start + paren + 1 : start + snippet.length;
  area.focus();
  area.setSelectionRange(caret, caret);
}

function parseBucketDraft(spec: string): BucketDraftRow[] {
  const rows: BucketDraftRow[] = [];
  for (const part of spec.split(';')) {
    const trimmed = part.trim();
    if (!trimmed) continue;
    const colon = trimmed.indexOf(':');
    if (colon <= 0) continue;
    const cond = trimmed.slice(0, colon).trim();
    const label = trimmed.slice(colon + 1).trim();
    if (cond.toLowerCase() === 'else' || cond === '*') {
      rows.push({ op: 'else', value: '', label });
    } else if (cond.includes('..')) {
      rows.push({ op: '..', value: cond, label });
    } else if (cond.startsWith('<=')) {
      rows.push({ op: '<=', value: cond.slice(2).trim(), label });
    } else if (cond.startsWith('>=')) {
      rows.push({ op: '>=', value: cond.slice(2).trim(), label });
    } else if (cond.startsWith('<')) {
      rows.push({ op: '<', value: cond.slice(1).trim(), label });
    } else if (cond.startsWith('>')) {
      rows.push({ op: '>', value: cond.slice(1).trim(), label });
    } else if (cond.startsWith('=')) {
      rows.push({ op: '=', value: cond.slice(1).trim(), label });
    }
  }
  return rows.length
    ? rows
    : [
        { op: '<', value: '100', label: '' },
        { op: '..', value: '100..500', label: '' },
        { op: '>', value: '500', label: '' },
      ];
}

function serializeBucketDraft(rows: readonly BucketDraftRow[]): string {
  const out: string[] = [];
  for (const r of rows) {
    const label = r.label.trim();
    if (!label) continue;
    if (r.op === 'else') {
      out.push(`else:${label}`);
    } else if (r.op === '..') {
      if (r.value.trim()) out.push(`${r.value.trim()}:${label}`);
    } else if (r.value.trim()) {
      out.push(`${r.op}${r.value.trim()}:${label}`);
    }
  }
  return out.join(';');
}

export class FormulaBuilderModal {
  private mode: FormulaBuilderMode = 'expr';
  private opts: FormulaBuilderOpenOptions | null = null;
  private bound = false;
  private nameValue = '';
  private exprValue = '';
  private bucketSource = '';
  private bucketRows: BucketDraftRow[] = [];

  private dialog(): HTMLDialogElement | null {
    const el = byId('analysisFormulaDialog');
    return el instanceof HTMLDialogElement ? el : null;
  }

  private bindOnce(): void {
    if (this.bound) return;
    const dlg = this.dialog();
    if (!dlg) return;
    this.bound = true;
    const close = (): void => {
      if (dlg.open) dlg.close();
      this.opts = null;
    };
    queryButton('analysisFormulaClose')?.addEventListener('click', close);
    queryButton('analysisFormulaCancel')?.addEventListener('click', close);
    queryButton('analysisFormulaApply')?.addEventListener('click', () => this.apply());
    const tabs = byId('analysisFormulaTabs');
    tabs?.addEventListener('click', (e: MouseEvent) => {
      const target = e.target instanceof Element ? e.target.closest<HTMLButtonElement>('button[data-formula-tab]') : null;
      const tab = target?.dataset.formulaTab;
      if (tab === 'expr' || tab === 'metric' || tab === 'bucket') {
        this.mode = tab;
        this.render();
      }
    });
  }

  open(options: FormulaBuilderOpenOptions): void {
    this.bindOnce();
    const dlg = this.dialog();
    if (!dlg) return;
    this.opts = options;
    this.mode = options.mode;
    if (options.editTransform) {
      this.nameValue = options.editTransform.name;
      this.exprValue = options.editTransform.arg ?? '';
      this.bucketSource = options.editTransform.source;
      this.bucketRows =
        options.editTransform.op === 'bucket'
          ? parseBucketDraft(options.editTransform.arg ?? '')
          : parseBucketDraft('');
    } else if (options.editMetric) {
      this.nameValue = options.editMetric.name ?? '';
      this.exprValue = options.editMetric.formula ?? '';
      this.bucketSource = options.fields.find((f) => f.numeric)?.id ?? options.fields[0]?.id ?? '';
      this.bucketRows = parseBucketDraft('');
    } else {
      this.nameValue = '';
      this.exprValue = '';
      this.bucketSource = options.fields.find((f) => f.numeric)?.id ?? options.fields[0]?.id ?? '';
      this.bucketRows = parseBucketDraft('');
    }
    this.setError('');
    this.render();
    if (!dlg.open) dlg.showModal();
  }

  private setError(msg: string): void {
    const err = byId('analysisFormulaError');
    if (err) err.textContent = msg;
  }

  private render(): void {
    const opts = this.opts;
    if (!opts) return;
    const tabs = byId('analysisFormulaTabs');
    if (tabs) {
      for (const btn of tabs.querySelectorAll<HTMLButtonElement>('button[data-formula-tab]')) {
        const active = btn.dataset.formulaTab === this.mode;
        btn.classList.toggle('is-active', active);
        btn.setAttribute('aria-selected', String(active));
      }
    }
    const body = requireEl('analysisFormulaBody');
    body.replaceChildren();
    this.setError('');

    const nameLabel = document.createElement('label');
    nameLabel.className = 'analysis-formula-field';
    const nameSpan = document.createElement('span');
    nameSpan.textContent =
      this.mode === 'metric'
        ? localize('ui.queryEditor.metricAlias')
        : localize('ui.queryEditor.newColumnName');
    const nameInput = document.createElement('input');
    nameInput.className = 'analysis-control';
    nameInput.value = this.nameValue;
    nameInput.maxLength = 80;
    nameInput.oninput = (): void => {
      this.nameValue = nameInput.value;
    };
    nameLabel.append(nameSpan, nameInput);
    body.append(nameLabel);

    if (this.mode === 'bucket') {
      const srcLabel = document.createElement('label');
      srcLabel.className = 'analysis-formula-field';
      const srcSpan = document.createElement('span');
      srcSpan.textContent = localize('ui.formulaBuilder.sourceField');
      const srcSelect = document.createElement('select');
      srcSelect.className = 'analysis-control';
      for (const f of opts.fields) {
        srcSelect.append(new Option(`${f.name} (${f.id})`, f.id));
      }
      if (this.bucketSource) srcSelect.value = this.bucketSource;
      srcSelect.onchange = (): void => {
        this.bucketSource = srcSelect.value;
      };
      srcLabel.append(srcSpan, srcSelect);
      body.append(srcLabel);

      const list = document.createElement('div');
      list.className = 'analysis-bucket-list';
      this.bucketRows.forEach((rule, idx) => {
        const row = document.createElement('div');
        row.className = 'analysis-bucket-row';
        const opSel = document.createElement('select');
        opSel.className = 'analysis-control';
        for (const op of ['<', '<=', '..', '>=', '>', '=', 'else'] as const) {
          opSel.append(new Option(op === 'else' ? 'else' : op, op));
        }
        opSel.value = rule.op;
        const valInput = document.createElement('input');
        valInput.className = 'analysis-control';
        valInput.placeholder = localize('ui.formulaBuilder.bucketRuleHint');
        valInput.value = rule.value;
        valInput.disabled = rule.op === 'else';
        opSel.onchange = (): void => {
          rule.op = opSel.value as BucketDraftRow['op'];
          valInput.disabled = rule.op === 'else';
        };
        valInput.oninput = (): void => {
          rule.value = valInput.value;
        };
        const lblInput = document.createElement('input');
        lblInput.className = 'analysis-control';
        lblInput.placeholder = localize('ui.formulaBuilder.bucketLabelHint');
        lblInput.value = rule.label;
        lblInput.oninput = (): void => {
          rule.label = lblInput.value;
        };
        const del = document.createElement('button');
        del.type = 'button';
        del.className = 'analysis-rule-remove';
        del.textContent = '×';
        del.onclick = (): void => {
          this.bucketRows.splice(idx, 1);
          this.render();
        };
        row.append(opSel, valInput, lblInput, del);
        list.append(row);
      });
      const addBtn = document.createElement('button');
      addBtn.type = 'button';
      addBtn.className = 'analysis-quiet-button';
      addBtn.textContent = `+ ${localize('ui.formulaBuilder.addBucketRow')}`;
      addBtn.onclick = (): void => {
        this.bucketRows.push({ op: 'else', value: '', label: '' });
        this.render();
      };
      body.append(list, addBtn);
      return;
    }

    const area = document.createElement('textarea');
    area.className = 'analysis-formula-editor';
    area.rows = 4;
    area.maxLength = 512;
    area.value = this.exprValue;
    area.placeholder =
      this.mode === 'metric'
        ? localize('ui.formulaBuilder.metricPlaceholder')
        : localize('ui.formulaBuilder.exprPlaceholder');
    area.oninput = (): void => {
      this.exprValue = area.value;
    };
    body.append(area);

    const fieldHead = document.createElement('div');
    fieldHead.className = 'analysis-formula-subhead';
    fieldHead.textContent = localize('ui.formula.insertField');
    const fieldChips = document.createElement('div');
    fieldChips.className = 'analysis-formula-chips';
    for (const f of opts.fields) {
      const chip = document.createElement('button');
      chip.type = 'button';
      chip.className = 'analysis-formula-chip';
      chip.textContent = f.name;
      chip.title = `[${f.id}]`;
      chip.onclick = (): void => {
        const snippet = this.mode === 'metric' ? `SUM([${f.id}])` : `[${f.id}]`;
        insertAtCursor(area, snippet);
        this.exprValue = area.value;
      };
      fieldChips.append(chip);
    }

    const funcHead = document.createElement('div');
    funcHead.className = 'analysis-formula-subhead';
    funcHead.textContent = localize('ui.formula.insertFunc');
    const funcChips = document.createElement('div');
    funcChips.className = 'analysis-formula-chips';
    const funcs = this.mode === 'metric' ? AGG_FUNCTIONS : ROW_FUNCTIONS;
    for (const [snippet, caption] of funcs) {
      const chip = document.createElement('button');
      chip.type = 'button';
      chip.className = 'analysis-formula-chip is-func';
      chip.textContent = caption;
      chip.onclick = (): void => {
        insertAtCursor(area, snippet);
        this.exprValue = area.value;
      };
      funcChips.append(chip);
    }
    body.append(fieldHead, fieldChips, funcHead, funcChips);
  }

  private apply(): void {
    const opts = this.opts;
    if (!opts) return;
    const name = this.nameValue.trim();
    if (!name) {
      this.setError(localize('ui.formulaBuilder.nameRequired'));
      return;
    }
    if (this.mode === 'metric') {
      const formula = this.exprValue.trim();
      if (!formula) {
        this.setError(localize('ui.formulaBuilder.exprRequired'));
        return;
      }
      opts.onApplyMetric(
        {
          ...(opts.editMetric ?? {}),
          field: '',
          aggregate: 'formula',
          name,
          formula,
        },
        Boolean(opts.editMetric),
      );
      this.dialog()?.close();
      this.opts = null;
      return;
    }
    if (this.mode === 'bucket') {
      const arg = serializeBucketDraft(this.bucketRows);
      if (!arg) {
        this.setError(localize('ui.formulaBuilder.exprRequired'));
        return;
      }
      const id = opts.editTransform?.id || `D_bk_${Date.now().toString(36).slice(-4)}`;
      opts.onApplyTransform(
        {
          id,
          name,
          source: this.bucketSource || opts.fields[0]?.id || '',
          op: 'bucket',
          arg,
        },
        Boolean(opts.editTransform),
      );
      this.dialog()?.close();
      this.opts = null;
      return;
    }
    const expr = this.exprValue.trim();
    if (!expr) {
      this.setError(localize('ui.formulaBuilder.exprRequired'));
      return;
    }
    const id = opts.editTransform?.id || `D_fx_${Date.now().toString(36).slice(-4)}`;
    opts.onApplyTransform(
      {
        id,
        name,
        source: '',
        op: 'expr',
        arg: expr,
      },
      Boolean(opts.editTransform),
    );
    this.dialog()?.close();
    this.opts = null;
  }
}
