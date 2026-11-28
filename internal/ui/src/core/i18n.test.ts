import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test from 'node:test';
import {
  initializeLocalization,
  interfaceLocale,
  joinClauses,
  joinColumns,
  joinList,
  joinSentences,
  labelPair,
  parseMessageCatalog,
  t,
  th,
  withParen,
} from './i18n.ts';
import { formatBytes } from './display-format.ts';

test('translations interpolate named arguments and escape HTML without re-interpolating source values', () => {
  initializeLocalization('ru', { 'ui.workspace.restoreConfirmationPrompt': '«{word}»' });
  assert.equal(interfaceLocale(), 'ru');
  assert.equal(t('ui.workspace.restoreConfirmationPrompt', { word: '<& {word}' }), '«<& {word}»');
  assert.equal(th('ui.workspace.restoreConfirmationPrompt', { word: '<& {word}' }), '«&lt;&amp; {word}»');
});

function useCatalog(locale: string): void {
  const contents = readFileSync(new URL('../../../i18n/catalogs/' + locale + '.json', import.meta.url), 'utf8');
  initializeLocalization(locale, parseMessageCatalog(contents));
}

test('selection count uses the spreadsheet meaning in all catalog languages', () => {
  for (const [locale, expected] of [
    ['zh-Hans', '2 处选区'],
    ['zh-Hant', '已選取 2 個範圍'],
    ['en', '2 selected ranges'],
    ['ja', '2 個の範囲を選択中'],
    ['ko', '범위 2개 선택됨'],
    ['ru', 'Выбраны 2 диапазона'],
  ] as const) {
    useCatalog(locale);
    assert.equal(t('ui.selection.rangeCount', { count: 2 }), expected, locale);
  }
});

test('integer counts select whole phrases using the number and grammatical role of cells', () => {
  useCatalog('ru');
  for (const [count, expected] of [
    [0, 'Не сохранено 0 ячеек'],
    [1, 'Не сохранена 1 ячейка'],
    [2, 'Не сохранены 2 ячейки'],
    [5, 'Не сохранено 5 ячеек'],
    [11, 'Не сохранено 11 ячеек'],
    [14, 'Не сохранено 14 ячеек'],
    [21, 'Не сохранена 21 ячейка'],
    [22, 'Не сохранены 22 ячейки'],
    [25, 'Не сохранено 25 ячеек'],
    [1001, 'Не сохранена 1\u00a0001 ячейка'],
  ] as const) {
    assert.equal(t('ui.sheets.cellsNotSaved', { count }), expected);
  }
  assert.equal(
    t('ui.clipboardPanels.pastedCellsCanBeUndone', { count: 1 }),
    'Данные вставлены в 1 ячейку. Вставку можно отменить.',
  );
  assert.equal(th('ui.editCopy.batchCellCount', { ref: '<A1>', ref2: 'B1&', count: 2 }), '&lt;A1&gt; → B1&amp; · 2 ячейки');
  assert.equal(t('ui.recent.minutesAgo', { value: 21 }), '21 минуту назад');
  assert.equal(t('ui.recent.minutesAgo', { value: 12 }), '12 минут назад');
  assert.equal(t('ui.common.recordCount', { count: 1 }), '1 запись');
  useCatalog('en');
  assert.equal(t('ui.sheets.cellsNotSaved', { count: 1 }), '1 unsaved cell');
  assert.equal(t('ui.sheets.cellsNotSaved', { count: 2 }), '2 unsaved cells');
  assert.equal(t('ui.recent.minutesAgo', { value: 1 }), '1 minute ago');
  assert.equal(t('ui.common.recordCount', { count: 2 }), '2 records');
});

test('browser catalog rejects a plural message without its fallback form', () => {
  assert.throws(
    () => parseMessageCatalog('{"ui.selection.rangeCount":{"plural":"count","forms":{"one":"{count} range"}}}'),
    /Invalid interface message ui\.selection\.rangeCount/,
  );
});

test('expanded plural catalogs and locale-aware punctuation helpers adapt to the active locale', () => {
  useCatalog('en');
  assert.equal(t('ui.selectionStats.grid', { upper: 1 }), '1 cell');
  assert.equal(t('ui.selectionStats.grid', { upper: 1024 }), '1,024 cells');
  assert.equal(t('ui.export.filtersAppliedRows', { filteredRows: 1 }), 'Filtered: 1 row');
  assert.equal(t('ui.export.filtersAppliedRows', { filteredRows: 5 }), 'Filtered: 5 rows');
  assert.equal(joinClauses(['First', '', 'Second']), 'First; Second');
  assert.equal(joinList(['A', 'B']), 'A, B');
  assert.equal(joinSentences(['Done.', 'Next']), 'Done. Next');
  assert.equal(withParen('Margin', 'mm'), 'Margin (mm)');
  assert.equal(labelPair('Source', 'Sheet1'), 'Source: Sheet1');
  assert.equal(joinColumns(['Left', 'Right']), 'Left · Right');
  assert.equal(formatBytes(1536), '1.5 KB');

  useCatalog('ru');
  assert.equal(t('ui.selectionStats.grid', { upper: 1 }), '1 ячейка');
  assert.equal(t('ui.selectionStats.grid', { upper: 2 }), '2 ячейки');
  assert.equal(t('ui.selectionStats.grid', { upper: 5 }), '5 ячеек');
  assert.equal(t('ui.export.filtersAppliedRows', { filteredRows: 1 }), 'Отфильтрована 1 строка');
  assert.equal(t('ui.export.filtersAppliedRows', { filteredRows: 22 }), 'Отфильтрованы 22 строки');
  assert.equal(t('ui.export.filtersAppliedRows', { filteredRows: 11 }), 'Отфильтровано 11 строк');
  assert.equal(formatBytes(1536), '1,5 KB');

  useCatalog('zh-Hans');
  assert.equal(joinClauses(['甲', '乙']), '甲；乙');
  assert.equal(joinList(['甲', '乙']), '甲、乙');
  assert.equal(withParen('边距', 'mm'), '边距（mm）');
  assert.equal(labelPair('来源', '表1'), '来源：表1');
  assert.equal(joinColumns(['左', '右']), '左　右');
  assert.equal(formatBytes(1536), '1.5 KB');
});
