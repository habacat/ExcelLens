/**
 * Visual SQL Execution Plan renderer and native database EXPLAIN formatter.
 * Renders KPI summary metrics, source table read cards (with access path badges,
 * scan ratio bars, and column pruning chips), and the execution operator pipeline.
 */
import { interfaceLocale, t } from '../core/i18n.ts';

export interface SQLReadStep {
  readonly sheet: string;
  readonly access: string;
  readonly columns: readonly number[];
  readonly columnNames?: readonly string[];
  readonly totalColumns?: number;
  readonly totalRows?: number;
  readonly scanned: number;
}

interface SQLPlanBranch {
  readonly sources: readonly string[];
  readonly reads: readonly SQLReadStep[];
  readonly operators: readonly string[];
  readonly executed: boolean;
  readonly returned: number;
  readonly elapsedMs: number;
}

export interface SQLPlan {
  readonly branches?: readonly SQLPlanBranch[];
  readonly canExplain?: boolean;
  readonly native?: string;
  readonly reads: readonly SQLReadStep[];
  readonly operators: readonly string[];
  readonly matched?: number;
  readonly returned?: number;
  readonly buildRows?: number;
  readonly elapsedMs?: number;
}

export type AccessTone = 'index' | 'database' | 'scan';

const MAX_COLUMN_CHIPS = 24;

export function classifyAccess(access: string): AccessTone {
  if (access.startsWith('index-')) return 'index';
  if (access === 'database') return 'database';
  return 'scan';
}

export function accessLabel(access: string): string {
  switch (access) {
    case 'database':
      return t('ui.sql.databaseExecution');
    case 'scan':
      return t('ui.sql.scan');
    case 'index-row':
      return t('ui.sql.indexRow');
    case 'index-range':
      return t('ui.sql.indexRange');
    case 'index-page':
      return t('ui.sql.indexPage');
    case 'index-count':
      return t('ui.sql.indexCount');
    default:
      return t('ui.sql.unknown');
  }
}

export function operatorLabel(op: string): string {
  switch (op) {
    case 'database':
      return t('ui.sql.databaseExecution');
    case 'predicate-pushdown':
      return t('ui.sql.predicatePushdown');
    case 'aggregate':
      return t('ui.sql.aggregate');
    case 'distinct':
      return t('ui.sql.distinctOp');
    case 'having':
      return t('ui.sql.havingOp');
    case 'sort-top':
      return t('ui.sql.sort');
    case 'sort-groups':
      return t('ui.sql.sortGroups');
    case 'hash-join':
      return t('ui.sql.join');
    case 'hash-left-join':
      return t('ui.sql.leftJoin');
    case 'hash-right-join':
      return t('ui.sql.rightJoin');
    case 'union-all':
      return t('ui.sql.union');
    default:
      return t('ui.sql.unknown');
  }
}

export function formatNativePlan(raw: string): string {
  const trimmed = raw.trim();
  if (!trimmed) return '';
  if (trimmed.startsWith('{') || trimmed.startsWith('[')) {
    try {
      const parsed: unknown = JSON.parse(trimmed);
      return JSON.stringify(parsed, null, 2);
    } catch {
      return trimmed;
    }
  }
  return trimmed;
}

const OPERATOR_ORDER: Readonly<Record<string, number>> = {
  'predicate-pushdown': 10,
  'hash-join': 20,
  'hash-left-join': 20,
  'hash-right-join': 20,
  'union-all': 30,
  aggregate: 40,
  having: 50,
  distinct: 60,
  'sort-groups': 70,
  'sort-top': 70,
  database: 80,
};

function orderOperators(ops: readonly string[]): readonly string[] {
  return ops
    .map((op, index) => ({ op, index, rank: OPERATOR_ORDER[op] ?? 99 }))
    .sort((a, b) => a.rank - b.rank || a.index - b.index)
    .map((entry) => entry.op);
}

export function planBadgeSummary(plan: SQLPlan | undefined): { readonly text: string; readonly tone: AccessTone } | null {
  if (!plan) return null;
  if (plan.reads.length === 0) {
    if (plan.operators.includes('database')) {
      return { text: accessLabel('database'), tone: 'database' };
    }
    return null;
  }
  const tones = plan.reads.map((r) => classifyAccess(r.access));
  const tone: AccessTone = tones.includes('scan')
    ? 'scan'
    : tones.includes('database')
      ? 'database'
      : 'index';
  const match = plan.reads.find((r) => classifyAccess(r.access) === tone) ?? plan.reads[0];
  if (!match) return null;
  return { text: accessLabel(match.access), tone };
}

function fmtInt(value: number): string {
  try {
    return value.toLocaleString(interfaceLocale());
  } catch {
    return String(value);
  }
}

function makeKpiCard(doc: Document, label: string, value: string): HTMLElement {
  const card = doc.createElement('div');
  card.className = 'sql-plan-kpi';

  const labelEl = doc.createElement('span');
  labelEl.className = 'sql-plan-kpi-label';
  labelEl.textContent = label;

  const valueEl = doc.createElement('strong');
  valueEl.className = 'sql-plan-kpi-value';
  valueEl.textContent = value;

  card.append(labelEl, valueEl);
  return card;
}

function makeReadCard(doc: Document, read: SQLReadStep): HTMLLIElement {
  const item = doc.createElement('li');
  item.className = 'sql-plan-read-card';

  const tone = classifyAccess(read.access);
  item.dataset.accessTone = tone;

  const header = doc.createElement('div');
  header.className = 'sql-plan-read-head';

  const name = doc.createElement('strong');
  name.className = 'sql-plan-read-sheet';
  name.textContent = read.sheet;

  const badge = doc.createElement('span');
  badge.className = `sql-plan-access is-${tone}`;
  badge.textContent = accessLabel(read.access);

  header.append(name, badge);
  item.append(header);

  // Row scan count & optional ratio progress bar
  const rowsRow = doc.createElement('div');
  rowsRow.className = 'sql-plan-read-meta';

  const rowsLabel = doc.createElement('span');
  rowsLabel.className = 'sql-plan-read-rows';
  rowsLabel.textContent =
    read.totalRows !== undefined && read.totalRows > 0
      ? t('ui.sql.planRowsRatio', {
          scanned: fmtInt(read.scanned),
          total: fmtInt(read.totalRows),
        })
      : t('ui.sql.planRowsScanned', { scanned: fmtInt(read.scanned) });
  rowsRow.append(rowsLabel);

  const usedCount = read.columns.length;
  const colSummary = doc.createElement('span');
  colSummary.className = 'sql-plan-read-prune';
  if (read.totalColumns !== undefined && read.totalColumns > 0) {
    colSummary.textContent = t('ui.sql.planColumnPrune', {
      used: usedCount,
      total: read.totalColumns,
    });
  } else if (usedCount > 0) {
    colSummary.textContent = t('ui.sql.planColumnCount', { used: usedCount });
  }
  if (colSummary.textContent) {
    rowsRow.append(colSummary);
  }
  item.append(rowsRow);

  if (read.totalRows !== undefined && read.totalRows > 0) {
    const pct = Math.max(0, Math.min(100, Math.round((read.scanned / read.totalRows) * 100)));
    const track = doc.createElement('div');
    track.className = 'sql-plan-bar-track';
    const fill = doc.createElement('span');
    fill.className = `sql-plan-bar-fill is-${tone}`;
    fill.style.width = `${pct}%`;
    track.append(fill);
    item.append(track);
  }

  // Pruned column chips (C1 · Header)
  if (read.columns.length > 0) {
    const chips = doc.createElement('div');
    chips.className = 'sql-plan-col-chips';
    const limit = Math.min(read.columns.length, MAX_COLUMN_CHIPS);
    for (let i = 0; i < limit; i++) {
      const colPos = read.columns[i];
      if (colPos === undefined) continue;
      const colName = read.columnNames?.[i];
      const chip = doc.createElement('span');
      chip.className = 'sql-plan-col-chip';
      chip.textContent = colName ? `C${colPos} · ${colName}` : `C${colPos}`;
      chips.append(chip);
    }
    if (read.columns.length > MAX_COLUMN_CHIPS) {
      const more = doc.createElement('span');
      more.className = 'sql-plan-col-chip is-more';
      more.textContent = `+${read.columns.length - MAX_COLUMN_CHIPS}`;
      chips.append(more);
    }
    item.append(chips);
  }

  return item;
}

export interface RenderPlanTargets {
  readonly kpisHost: HTMLElement;
  readonly stepsHost: HTMLElement;
  readonly emptyHost: HTMLElement;
  readonly contentHost: HTMLElement;
  readonly nativeWrap: HTMLElement;
  readonly nativePre: HTMLElement;
  readonly explainButton: HTMLButtonElement;
  readonly copyPlanButton: HTMLButtonElement;
}

export function renderSQLPlan(
  targets: RenderPlanTargets,
  plan: SQLPlan | undefined,
  clientMs?: number,
  doc: Document = document,
): void {
  targets.kpisHost.replaceChildren();
  targets.stepsHost.replaceChildren();

  const formattedNative = plan?.native ? formatNativePlan(plan.native) : '';
  targets.nativePre.textContent = formattedNative;
  targets.nativePre.hidden = !formattedNative;
  targets.copyPlanButton.hidden = !formattedNative;
  targets.explainButton.hidden = !plan?.canExplain || Boolean(formattedNative);
  targets.nativeWrap.hidden = targets.explainButton.hidden && targets.nativePre.hidden;

  if (!plan) {
    targets.emptyHost.hidden = false;
    targets.emptyHost.textContent = t('ui.sql.planEmpty');
    targets.contentHost.hidden = true;
    return;
  }

  targets.emptyHost.hidden = true;
  targets.contentHost.hidden = false;

  // 1. KPI Summary Strip
  const kpiFrag = doc.createDocumentFragment();
  if (plan.reads.length > 0) {
    const totalScanned = plan.reads.reduce((sum, step) => sum + step.scanned, 0);
    kpiFrag.append(makeKpiCard(doc, t('ui.sql.planScanned'), fmtInt(totalScanned)));
  }
  if (plan.matched !== undefined) {
    kpiFrag.append(makeKpiCard(doc, t('ui.sql.planMatched'), fmtInt(plan.matched)));
  }
  if (plan.returned !== undefined) {
    kpiFrag.append(makeKpiCard(doc, t('ui.sql.planReturned'), fmtInt(plan.returned)));
  }
  if (plan.buildRows !== undefined && plan.buildRows > 0) {
    kpiFrag.append(makeKpiCard(doc, t('ui.sql.planBuildRows'), fmtInt(plan.buildRows)));
  }
  const elapsed = plan.elapsedMs ?? clientMs;
  if (elapsed !== undefined) {
    kpiFrag.append(makeKpiCard(doc, t('ui.sql.planElapsed'), `${Math.round(elapsed)} ms`));
  }
  targets.kpisHost.append(kpiFrag);

  // 2. Visual Read & Operator Pipeline List (`#sqlPlanSteps`)
  const stepsFrag = doc.createDocumentFragment();
  const branches = plan.branches ?? [];
  if (branches.length === 0) {
    appendPlanSteps(doc, stepsFrag, plan.reads, plan.operators);
  } else {
    const union = doc.createElement('li');
    union.className = 'sql-plan-read-card';
    union.dataset.operator = 'union-all';
    const label = doc.createElement('strong');
    label.textContent = operatorLabel('union-all');
    const inputs = doc.createElement('ol');
    for (const branch of branches) {
      const item = doc.createElement('li');
      item.className = 'sql-plan-read-card';
      const title = doc.createElement('strong');
      title.textContent = 'SELECT · ' + branch.sources.join(' + ');
      const meta = doc.createElement('span');
      meta.textContent = branch.executed
        ? t('ui.sql.planReturned') + ' ' + fmtInt(branch.returned) + ' · ' + fmtInt(branch.elapsedMs) + ' ms'
        : t('ui.sql.branchSkipped');
      const children = doc.createElement('ol');
      appendPlanSteps(doc, children, branch.reads, branch.operators);
      item.append(title, meta, children);
      inputs.append(item);
    }
    union.append(label, inputs);
    stepsFrag.append(union);
    appendPlanSteps(doc, stepsFrag, [], plan.operators.filter((op) => op !== 'union-all'));
  }
  targets.stepsHost.append(stepsFrag);
}

function appendPlanSteps(doc: Document, host: HTMLElement | DocumentFragment, reads: readonly SQLReadStep[], operators: readonly string[]): void {
  for (const read of reads) {
    host.append(makeReadCard(doc, read));
  }
  const orderedOps = orderOperators(operators);
  for (let i = 0; i < orderedOps.length; i++) {
    const op = orderedOps[i];
    if (!op) continue;
    const opItem = doc.createElement('li');
    opItem.className = 'sql-plan-op-node';
    opItem.dataset.operator = op;

    const tag = doc.createElement('span');
    tag.className = 'sql-plan-op-code';
    tag.textContent = String(i + 1);

    const text = doc.createElement('span');
    text.className = 'sql-plan-op-label';
    text.textContent = operatorLabel(op);

    opItem.append(tag, text);
    host.append(opItem);
  }
}
