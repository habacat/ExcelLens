/**
 * Standalone field statistics profile card renderer for the Analysis workspace.
 */
import { t as localize } from '../core/i18n.ts';
import type { AnalysisField, AnalysisProfileResponse } from '../contracts/analysis.ts';
import { formatCountNumber } from './pivot-query.ts';

export interface FieldProfileRenderOptions {
  readonly host: HTMLElement;
  readonly field: AnalysisField;
  readonly info: AnalysisProfileResponse;
  readonly canCluster: boolean;
  readonly onClose: () => void;
  readonly onCluster: () => void;
  readonly onAddFilterValue: (value: string) => void;
}

export function renderFieldProfileCard(options: FieldProfileRenderOptions): void {
  const { host, field, info, canCluster, onClose, onCluster, onAddFilterValue } = options;
  host.replaceChildren();

  const head = document.createElement('div');
  head.className = 'analysis-profile-head';
  const title = document.createElement('strong');
  title.textContent = field.name;
  const closeBtn = document.createElement('button');
  closeBtn.type = 'button';
  closeBtn.textContent = '×';
  closeBtn.title = localize('ui.workspace.collapseFieldStatistics');
  closeBtn.setAttribute('aria-label', localize('ui.workspace.collapseFieldStatistics'));
  closeBtn.onclick = onClose;
  head.append(title, closeBtn);
  host.append(head);

  if (canCluster) {
    const candidates = document.createElement('button');
    candidates.type = 'button';
    candidates.className = 'analysis-quiet-button';
    candidates.textContent = localize('ui.workspace.suspectedDuplication');
    candidates.dataset.clusterField = field.id;
    candidates.addEventListener('click', onCluster);
    host.append(candidates);
  }

  const stats = document.createElement('div');
  stats.className = 'analysis-profile-stat';
  const profilePairs: readonly (readonly [string, number])[] = [
    [localize('ui.workspace.totalLines'), info.rows],
    [localize('ui.workspace.nullValues'), info.empty],
    [
      localize('ui.workspace.uniqueValue', {
        detail: info.uniqueTruncated ? localize('ui.workspace.atLeast') : '',
      }),
      info.unique,
    ],
    [localize('ui.common.numericalValues'), info.numeric],
  ];
  for (const [label, value] of profilePairs) {
    const box = document.createElement('div');
    const top = document.createElement('strong');
    const bot = document.createElement('div');
    top.textContent = formatCountNumber(value);
    bot.textContent = label;
    box.append(top, bot);
    stats.append(box);
  }
  host.append(stats);

  if (info.minNumber !== '' && info.maxNumber !== '') {
    const range = document.createElement('p');
    range.className = 'analysis-profile-range';
    range.textContent = localize('ui.workspace.valueRange', {
      minNumber: info.minNumber,
      maxNumber: info.maxNumber,
    });
    host.append(range);
  }

  const caption = document.createElement('p');
  caption.className = 'analysis-profile-range';
  caption.textContent = localize('ui.workspace.commonValuesClickUseAs');
  host.append(caption);

  for (const item of info.frequent) {
    const row = document.createElement('div');
    row.className = 'analysis-profile-item';
    const select = document.createElement('button');
    select.type = 'button';
    select.textContent = item.value || localize('ui.common.empty');
    select.title = item.value;
    select.onclick = (): void => onAddFilterValue(item.value);
    const count = document.createElement('span');
    count.textContent = formatCountNumber(item.count);
    row.append(select, count);
    host.append(row);
  }

  if (info.missingFormulaCaches) {
    const warning = document.createElement('p');
    warning.textContent = localize('ui.workspace.formulasLackCachedValues', {
      formatCountNumber: formatCountNumber(info.missingFormulaCaches),
    });
    host.append(warning);
  }
}
