import { test } from 'node:test';
import assert from 'node:assert/strict';
import { installDom, readIndexHtml } from '../test-helpers/dom-mock.ts';
import type { HttpError } from '../contracts/common.ts';
import {
  clearTokenizeCache,
  parseTableAliases,
  quoteIdentifier,
  renderHighlightedSQL,
  tokenizeSQL,
  unquoteIdentifier,
} from './sql-highlight.ts';
import {
  cursorLineColumn,
  extractActiveStatement,
  formatSQL,
  indentLines,
  isSelectStatement,
  parseSQLErrorByteOffset,
  toggleCommentLines,
  utf8ByteOffsetToCharIndex,
} from './sql-format.ts';
import {
  AUTOCOMPLETE_FUNCTIONS,
  AUTOCOMPLETE_KEYWORDS,
  computeCompletions,
  SQLAutocomplete,
  type SQLCompletionContext,
} from './sql-autocomplete.ts';
import {
  compareSQLCellValues,
  computeColumnWidths,
  formatTSV,
  isNumericCellText,
  SQLResultGrid,
  type SQLRow,
  type SQLSelectedCell,
} from './sql-result-grid.ts';
import {
  classifyAccess,
  formatNativePlan,
  planBadgeSummary,
  renderSQLPlan,
  type SQLPlan,
} from './sql-plan-view.ts';
import { SQLPanel } from './sheet-sql.ts';
import { FormulaInspector } from './formula-inspector.ts';
import { createInitialWorkbookState } from '../grid/state.ts';

// ── sql-highlight.ts ────────────────────────────────────────────────────────

test('tokenizeSQL classifies keywords, functions, strings, comments, numbers, operators and _row', () => {
  const sql =
    "SELECT _row, SUM(amount) AS \"Total Amt\", 'it''s <ok>' -- note\nFROM sheet WHERE amount >= -12.5 /* block */";
  const tokens = tokenizeSQL(sql).filter((tok) => tok.kind !== 'whitespace');

  const pairs = tokens.map((tok) => `${tok.kind}:${tok.value}`);
  assert.ok(pairs.includes('keyword:SELECT'));
  assert.ok(pairs.includes('param:_row'));
  assert.ok(pairs.includes('function:SUM'));
  assert.ok(pairs.includes('identifier:amount'));
  assert.ok(pairs.includes('quoted:"Total Amt"'));
  assert.ok(pairs.includes('string:\'it\'\'s <ok>\''));
  assert.ok(pairs.includes('comment:-- note'));
  assert.ok(pairs.includes('operator:>='));
  assert.ok(pairs.includes('number:12.5'));
  assert.ok(pairs.includes('comment:/* block */'));
});

test('renderHighlightedSQL renders pure text nodes without HTML injection and preserves trailing newline', () => {
  const dom = installDom();
  try {
    const hostile = "SELECT '<script>alert(1)</script>' FROM sheet\n";
    const pre = document.createElement('pre');
    pre.append(renderHighlightedSQL(hostile));

    assert.equal(pre.querySelector('script'), null);
    assert.equal(pre.textContent, `${hostile} `);
    const spans = Array.from(pre.querySelectorAll('span'));
    assert.ok(spans.some((s) => s.className === 'sql-tok-keyword' && s.textContent === 'SELECT'));
    assert.ok(
      spans.some(
        (s) => s.className === 'sql-tok-string' && s.textContent === "'<script>alert(1)</script>'",
      ),
    );
  } finally {
    dom.restore();
  }
});

test('parseTableAliases resolves FROM, JOIN, AS aliases, implicit aliases, quoted names and schema.table', () => {
  const sql = `
    SELECT l.id, r.branch
    FROM "Sales 2024" AS l
    LEFT JOIN Labels r ON l.id = r.id
    INNER JOIN public.regions AS reg ON r.region_id = reg.id
    WHERE l.amount > 0
  `;
  const refs = parseTableAliases(sql);
  assert.deepEqual(
    refs.map((r) => ({ table: r.table, alias: r.alias })),
    [
      { table: 'Sales 2024', alias: 'l' },
      { table: 'Labels', alias: 'r' },
      { table: 'public.regions', alias: 'reg' },
    ],
  );
});

test('formatSQL formats clauses, uppercases keywords/functions, preserves BETWEEN AND and unary signs', () => {
  const raw =
    "select l.org, sum(l.amount) as total, count(*) as n from Ledger as l left join Labels as r on l.id = r.id where l.amount between 10 and 100 and l.delta > -5 group by l.org having count(*) > 1 order by total desc limit 50";
  const formatted = formatSQL(raw);

  assert.match(formatted, /^SELECT\n {2}l\.org,\n {2}SUM\(l\.amount\) AS total,\n {2}COUNT\(\*\) AS n/m);
  assert.match(formatted, /\nFROM Ledger AS l\nLEFT JOIN Labels AS r ON l\.id = r\.id/);
  assert.match(formatted, /\nWHERE l\.amount BETWEEN 10 AND 100\n {2}AND l\.delta > -5/);
  assert.match(formatted, /\nGROUP BY l\.org\nHAVING COUNT\(\*\) > 1\nORDER BY total DESC\nLIMIT 50$/);
});

test('quoteIdentifier, unquoteIdentifier and editor line helpers behave accurately', () => {
  assert.equal(quoteIdentifier('amount'), 'amount');
  assert.equal(quoteIdentifier('C1'), 'C1');
  assert.equal(quoteIdentifier('order'), '"order"');
  assert.equal(quoteIdentifier('部门 名称'), '"部门 名称"');
  assert.equal(quoteIdentifier('a"b'), '"a""b"');
  assert.equal(unquoteIdentifier('"a""b"'), 'a"b');

  assert.deepEqual(extractActiveStatement('SELECT 1;\nSELECT 2;', 10, 19), {
    sql: 'SELECT 2;',
    selected: true,
  });
  assert.deepEqual(extractActiveStatement('  SELECT 1  ', 2, 2), {
    sql: 'SELECT 1',
    selected: false,
  });

  const commented = toggleCommentLines('SELECT *\nFROM sheet', 0, 19);
  assert.equal(commented.value, '-- SELECT *\n-- FROM sheet');
  const uncommented = toggleCommentLines(commented.value, 0, commented.value.length);
  assert.equal(uncommented.value, 'SELECT *\nFROM sheet');

  const indented = indentLines('SELECT *\nFROM sheet', 0, 19, false);
  assert.equal(indented.value, '  SELECT *\n  FROM sheet');
  const outdented = indentLines(indented.value, 0, indented.value.length, true);
  assert.equal(outdented.value, 'SELECT *\nFROM sheet');

  assert.deepEqual(cursorLineColumn('SELECT *\nFROM sheet', 14), { line: 2, column: 6 });
});

// ── sql-autocomplete.ts ─────────────────────────────────────────────────────

function sampleCompletionContext(): SQLCompletionContext {
  return {
    activeSheet: 'Ledger',
    isLive: false,
    sheets: [
      { name: 'Ledger', rows: 205, columns: 4 },
      { name: 'Labels', rows: 3, columns: 2 },
      { name: 'Sales 2024', rows: 50, columns: 5 },
    ],
    columnsBySheet: new Map([
      [
        'Ledger',
        [
          { position: 1, code: 'C1', name: 'org', type: 'text' },
          { position: 2, code: 'C2', name: 'id', type: 'text' },
          { position: 3, code: 'C3', name: 'amount', type: 'number' },
          { position: 4, code: 'C4', name: 'amount', duplicate: true, type: 'number' },
        ],
      ],
      [
        'Labels',
        [
          { position: 1, code: 'C1', name: 'id', type: 'text' },
          { position: 2, code: 'C2', name: 'branch name', type: 'text' },
        ],
      ],
    ]),
  };
}

test('computeCompletions resolves alias-qualified columns for JOIN aliases and handles duplicate headers', () => {
  const ctx = sampleCompletionContext();
  const sql = 'SELECT l. FROM Ledger AS l LEFT JOIN Labels AS r ON l.id = r.';

  const leftResult = computeCompletions(sql, 'SELECT l.'.length, ctx);
  assert.ok(leftResult);
  assert.ok(leftResult.items.some((item) => item.label === 'org' && item.insertText === 'org'));
  assert.ok(leftResult.items.some((item) => item.label === 'amount' && item.insertText === 'C4'));
  assert.ok(leftResult.items.some((item) => item.label === '_row'));
  assert.ok(!leftResult.items.some((item) => item.label === 'branch name'));

  const rightResult = computeCompletions(sql, sql.length, ctx);
  assert.ok(rightResult);
  assert.ok(
    rightResult.items.some(
      (item) => item.label === 'branch name' && item.insertText === '"branch name"',
    ),
  );
  assert.ok(!rightResult.items.some((item) => item.label === 'org'));
});

test('computeCompletions suggests sheets after FROM/JOIN and suppresses inside strings & comments', () => {
  const ctx = sampleCompletionContext();

  const fromRes = computeCompletions('SELECT * FROM Sa', 'SELECT * FROM Sa'.length, ctx);
  assert.ok(fromRes);
  assert.equal(fromRes.items[0]?.label, 'Sales 2024');
  assert.equal(fromRes.items[0].insertText, '"Sales 2024"');

  assert.equal(computeCompletions("SELECT 'am", "SELECT 'am".length, ctx), null);
  assert.equal(computeCompletions('SELECT * -- am', 'SELECT * -- am'.length, ctx), null);
});

test('SQLAutocomplete keyboard navigation inserts selected completion at cursor', () => {
  const dom = installDom();
  try {
    const textarea = document.createElement('textarea');
    const popup = document.createElement('div');
    popup.hidden = true;
    document.body.append(textarea, popup);

    let applied = 0;
    const ac = new SQLAutocomplete({
      textarea,
      popup,
      getContext: sampleCompletionContext,
      onApply: () => {
        applied++;
      },
    });

    textarea.value = 'SELECT am';
    textarea.setSelectionRange(9, 9);
    ac.trigger(false);
    assert.equal(ac.isOpen(), true);

    const enter = Object.assign(new Event('keydown', { cancelable: true }), {
      key: 'Enter',
      code: 'Enter',
      ctrlKey: false,
      metaKey: false,
      shiftKey: false,
      altKey: false,
    }) as KeyboardEvent;
    assert.equal(ac.handleKeyDown(enter), true);
    assert.equal(applied, 1);
    assert.equal(textarea.value, 'SELECT amount');
    assert.equal(ac.isOpen(), false);
  } finally {
    dom.restore();
  }
});

// ── sql-result-grid.ts ──────────────────────────────────────────────────────

test('isNumericCellText keeps leading-zero identifiers as text while matching real numbers', () => {
  assert.equal(isNumericCellText('0'), true);
  assert.equal(isNumericCellText('-42.75'), true);
  assert.equal(isNumericCellText('9007199254740993.125'), true);
  assert.equal(isNumericCellText('1.2e-4'), true);
  assert.equal(isNumericCellText('001'), false);
  assert.equal(isNumericCellText('00101'), false);
  assert.equal(isNumericCellText('abc'), false);
  assert.equal(isNumericCellText(''), false);
});

test('SQL page sorting preserves source types and exact order across permutations', () => {
  const cmp = (a: string, b: string): number => compareSQLCellValues(a, b, 'asc');
  for (const input of [['2', '10', '11a'], ['11a', '2', '10'], ['10', '11a', '2']]) {
    assert.deepEqual(input.sort(cmp), ['2', '10', '11a']);
  }
  assert.ok(cmp('9.007199254740992e15', '9.007199254740993e15') < 0);
  assert.ok(cmp('1/3', '1/2') < 0);
  assert.equal(cmp('-0.0', '0.0'), 0);
  assert.ok(cmp('9'.repeat(41), '1' + '0'.repeat(41)) < 0);
  assert.ok(compareSQLCellValues('2', '10', 'asc', 't', 't') > 0);
  assert.ok(compareSQLCellValues('(1,000)', '-2', 'asc', 'a', 'n') < 0);
  assert.ok(compareSQLCellValues('001', '10', 'asc', 't', 'n') > 0);
  assert.ok(compareSQLCellValues('2026-01-01', '001', 'asc', 'd', 't') < 0);
  assert.ok(compareSQLCellValues('#REF!', 'FFFF', 'asc', 'e', 'x') < 0);
});

test('seeded SQL page orders agree with independent type ranks and exact cross products', () => {
  interface Sample {
    kind: string;
    raw: string | null;
    rank: number;
    n: bigint;
    d: bigint;
    text: string;
  }
  const examples: Sample[] = [];
  let seed = 271828;
  const pick = (n: number): number => {
    seed = (Math.imul(seed, 1664525) + 1013904223) >>> 0;
    return seed % n;
  };
  for (let i = 0; i < 180; i++) {
    const x = BigInt(pick(2_000_000)) - 1_000_000n;
    const power = pick(48);
    const den = BigInt(1 + pick(23));
    const kind = i % 8;
    if (kind < 3) {
      const raw = kind === 0 ? String(x) + 'e' + String(power) : kind === 1 ? String(x) + '/' + String(den) : '(' + String(x < 0n ? -x : x) + ')';
      const n = kind === 0 ? x * 10n ** BigInt(power) : kind === 1 ? x : x < 0n ? x : -x;
      examples.push({ kind: kind === 2 ? 'a' : 'n', raw, rank: 0, n, d: kind === 1 ? den : 1n, text: '' });
    } else {
      const types = ['b', 'd', 't', 'e', 'x'] as const;
      const k = types[kind - 3] ?? 't';
      const text = k === 'b' ? String(pick(2)) : String(pick(250)).padStart(4, '0');
      examples.push({ kind: k, raw: text, rank: kind - 2, n: 0n, d: 1n, text });
    }
  }
  examples.push({ kind: '0', raw: null, rank: 6, n: 0n, d: 1n, text: '' });
  const reference = (a: Sample, b: Sample): number => {
    if (a.rank !== b.rank) return Math.sign(a.rank - b.rank);
    if (a.rank !== 0) return a.text < b.text ? -1 : a.text > b.text ? 1 : 0;
    const diff = a.n * b.d - b.n * a.d;
    return diff < 0n ? -1 : diff > 0n ? 1 : 0;
  };
  for (const direction of ['asc', 'desc'] as const) {
    const sign = direction === 'asc' ? 1 : -1;
    const actual = (a: Sample, b: Sample): number => compareSQLCellValues(a.raw, b.raw, direction, a.kind, b.kind);
    for (const a of examples) for (const b of examples) {
      assert.equal(Math.sign(actual(a, b)) || 0, (sign * reference(a, b)) || 0);
    }
    assert.deepEqual([...examples].sort(actual), [...examples].sort((a, b) => sign * reference(a, b)));
  }
});

test('computeColumnWidths and formatTSV size columns properly and sanitize tabs/newlines', () => {
  const rows: readonly SQLRow[] = [
    { number: 2, values: ['A', '001', '9007199254740993.125', null] },
    { number: 3, values: ['华东区域总部\t备注', '002', '12\n34', ''] },
  ];
  const widths = computeColumnWidths(['org', 'id', 'amount', 'note'], rows, true);
  assert.equal(widths.length, 5);
  assert.ok((widths[0] ?? 0) >= 58 && (widths[0] ?? 0) <= 96);
  for (const w of widths.slice(1)) {
    assert.ok(w >= 76 && w <= 320);
  }

  const tsv = formatTSV(['org', 'id', 'amount', 'note'], rows, true);
  assert.equal(
    tsv,
    '_row\torg\tid\tamount\tnote\n2\tA\t001\t9007199254740993.125\t\n3\t华东区域总部 备注\t002\t12 34\t',
  );
});

test('SQLResultGrid renders distinct NULL vs empty string, missing formula, selection and in-page filter', () => {
  const dom = installDom();
  try {
    const host = document.createElement('div');
    document.body.append(host);

    let locatedRow = 0;
    let selectedCell: SQLSelectedCell | null = null;
    const grid = new SQLResultGrid({
      host,
      onLocateRow: (row) => {
        locatedRow = row;
      },
      onSelectCell: (cell) => {
        selectedCell = cell;
      },
    });

    grid.render({
      columns: ['org', 'id', 'amount', 'note'],
      showRowNumber: true,
      sortableHeaders: false,
      rows: [
        { number: 2, values: ['Alpha', '001', '125.50', null] },
        { number: 3, values: ['Beta', '002', '', ''], uncached: [2] },
      ],
    });

    // Colgroup matches 5 columns (_row + 4 fields)
    assert.equal(host.querySelectorAll('colgroup col').length, 5);

    const tbodyRows = host.querySelectorAll('tbody tr');
    assert.equal(tbodyRows.length, 2);

    // Row 1: _row jump, leading-zero text not numeric, numeric right-aligned, NULL badge
    const row1Cells = Array.from(tbodyRows[0]?.children ?? []);
    assert.equal(row1Cells[0]?.textContent, '2');
    assert.equal(row1Cells[2]?.classList.contains('is-numeric'), false);
    assert.equal(row1Cells[3]?.classList.contains('is-numeric'), true);
    assert.equal(row1Cells[4]?.classList.contains('sql-null'), true);
    assert.equal(row1Cells[4].textContent, 'NULL');

    // Row 2: uncached formula badge vs empty string (distinct from NULL!)
    const row2Cells = Array.from(tbodyRows[1]?.children ?? []);
    assert.equal(row2Cells[3]?.classList.contains('sql-missing'), true);
    assert.equal(row2Cells[4]?.classList.contains('sql-null'), false);
    assert.equal(row2Cells[4].textContent, '');

    // Clicking _row jump button triggers locate callback
    const jumpBtn = row1Cells[0].querySelector('button');
    assert.ok(jumpBtn);
    jumpBtn.click();
    assert.equal(locatedRow, 2);

    // Clicking data cell updates selection
    const amtCell = row1Cells[3];
    assert.ok(amtCell instanceof HTMLElement);
    amtCell.click();
    assert.ok(selectedCell);
    assert.equal((selectedCell as SQLSelectedCell).columnName, 'amount');
    assert.equal((selectedCell as SQLSelectedCell).value, '125.50');

    // In-page quick filter hides non-matching rows
    const filterSummary = grid.applyFilter('beta');
    assert.deepEqual(filterSummary, { visible: 1, total: 2 });
    const firstRow = tbodyRows[0];
    const secondRow = tbodyRows[1];
    assert.ok(firstRow instanceof HTMLElement && secondRow instanceof HTMLElement);
    assert.equal(firstRow.hidden, true);
    assert.equal(secondRow.hidden, false);

    grid.dispose();
  } finally {
    dom.restore();
  }
});

// ── sql-plan-view.ts ────────────────────────────────────────────────────────

test('classifyAccess, formatNativePlan, planBadgeSummary and renderSQLPlan render rich execution plan', () => {
  const dom = installDom();
  try {
    assert.equal(classifyAccess('index-row'), 'index');
    assert.equal(classifyAccess('index-range'), 'index');
    assert.equal(classifyAccess('database'), 'database');
    assert.equal(classifyAccess('scan'), 'scan');

    assert.equal(formatNativePlan('{"Node Type":"Seq Scan"}'), '{\n  "Node Type": "Seq Scan"\n}');
    assert.equal(formatNativePlan('SCAN TABLE ledger'), 'SCAN TABLE ledger');

    const plan: SQLPlan = {
      canExplain: true,
      native: '{"Plan":{"Node Type":"Index Scan"}}',
      reads: [
        {
          sheet: 'Ledger',
          access: 'index-range',
          columns: [1, 3],
          columnNames: ['org', 'amount'],
          totalColumns: 12,
          totalRows: 1000,
          scanned: 120,
        },
        {
          sheet: 'Labels',
          access: 'scan',
          columns: [1, 2],
          columnNames: ['id', 'branch'],
          totalColumns: 2,
          totalRows: 10,
          scanned: 10,
        },
      ],
      operators: ['hash-right-join', 'aggregate', 'having', 'distinct', 'sort-groups'],
      matched: 95,
      returned: 20,
      buildRows: 10,
      elapsedMs: 14,
    };

    const badge = planBadgeSummary(plan);
    assert.ok(badge);
    assert.equal(badge.tone, 'scan');
    assert.ok(badge.text.length > 0 && badge.text !== 'SCAN');

    const targets = {
      kpisHost: document.createElement('div'),
      stepsHost: document.createElement('ul'),
      emptyHost: document.createElement('div'),
      contentHost: document.createElement('div'),
      nativeWrap: document.createElement('div'),
      nativePre: document.createElement('pre'),
      explainButton: document.createElement('button'),
      copyPlanButton: document.createElement('button'),
    };

    renderSQLPlan(targets, plan);

    assert.equal(targets.emptyHost.hidden, true);
    assert.equal(targets.contentHost.hidden, false);
    assert.equal(targets.kpisHost.children.length, 5);
    assert.equal(targets.stepsHost.children.length, 7); // 2 reads + 5 operators
    assert.ok(targets.stepsHost.textContent.includes('C1 · org'));
    assert.ok(targets.stepsHost.textContent.includes('C3 · amount'));
    assert.equal(targets.explainButton.hidden, true);
    assert.equal(targets.nativePre.hidden, false);
    assert.match(targets.nativePre.textContent, /"Node Type": "Index Scan"/);
    renderSQLPlan(targets, {
      reads: [], operators: ['union-all', 'sort-top'],
      branches: ['Jan', 'Feb'].map((source) => ({
        sources: [source], reads: [], operators: ['aggregate'], executed: true, returned: 2, elapsedMs: 1,
      })),
    });
    const union = targets.stepsHost.querySelector('[data-operator="union-all"]');
    assert.equal(union?.querySelectorAll('[data-operator="aggregate"]').length, 2);
  } finally {
    dom.restore();
  }
});

// ── index.html & toolbar invariants ─────────────────────────────────────────

test('index.html places #sheetSqlBtn in #ribbonData with #i-sql icon and replaces #sqlDialog with #sqlWorkbench', () => {
  const html = readIndexHtml();
  assert.ok(!html.includes('id="sqlDialog"'), 'legacy #sqlDialog must be removed');
  assert.ok(html.includes('<section id="sqlWorkbench"'), 'full-viewport #sqlWorkbench section must exist');
  assert.ok(html.includes('<symbol id="i-sql"'), 'SVG #i-sql symbol must be defined');
  assert.ok(
    html.includes('<link rel="stylesheet" href="/assets/sql-workbench.css">'),
    'sql-workbench.css link must be registered',
  );

  // Verify #sheetSqlBtn is inside #ribbonData with #i-sql and not in #ribbonHome
  const homeStart = html.indexOf('id="ribbonHome"');
  const dataStart = html.indexOf('id="ribbonData"');
  const formulaStart = html.indexOf('id="ribbonFormula"');
  const btnIndex = html.indexOf('id="sheetSqlBtn"');
  assert.ok(homeStart > 0 && dataStart > homeStart && formulaStart > dataStart);
  assert.ok(btnIndex > dataStart && btnIndex < formulaStart, '#sheetSqlBtn must live in #ribbonData');
  const btnSnippet = html.slice(btnIndex, html.indexOf('</button>', btnIndex));
  assert.ok(btnSnippet.includes('href="#i-sql"'), '#sheetSqlBtn must include #i-sql SVG icon');
  assert.ok(btnSnippet.includes('aria-controls="sqlWorkbench"'));
});

// ── Round-2 review fixes & Navicat polish regressions ───────────────────────

test('formatSQL handles trailing line comments, parenthesized BETWEEN, INSERT parens, unary quoted minus, and CJK punctuation', () => {
  // Trailing -- comment before major clause must not inject a blank line
  const withComment = formatSQL('SELECT a -- keep\nFROM sheet');
  assert.equal(withComment, 'SELECT a -- keep\nFROM sheet');
  assert.ok(!withComment.includes('\n\n'));

  // Parenthesized (a BETWEEN 1 AND 2) AND b = 3 breaks before outer AND
  const nestedBetween = formatSQL('SELECT * FROM sheet WHERE (a BETWEEN 1 AND 2) AND b = 3');
  assert.match(nestedBetween, /WHERE \(a BETWEEN 1 AND 2\)\n {2}AND b = 3$/);

  // INSERT INTO sheet (C1) keeps a space before ( while SUM(amount) stays tight
  const insertFmt = formatSQL("insert into sheet (C1) values ('sample')");
  assert.equal(insertFmt, "INSERT INTO sheet (C1)\nVALUES ('sample')");
  assert.match(formatSQL('select sum(amount) from sheet'), /SUM\(amount\)/);

  // Unary minus before quoted identifier stays attached
  assert.match(formatSQL('SELECT * FROM sheet WHERE x > -"offset"'), /x > -"offset"/);

  // CJK fullwidth punctuation never fuses with identifiers
  const tokens = tokenizeSQL('SELECT 金额，部门 FROM sheet').filter((tok) => tok.kind !== 'whitespace');
  assert.deepEqual(
    tokens.map((tok) => `${tok.kind}:${tok.value}`),
    ['keyword:SELECT', 'identifier:金额', 'punctuation:，', 'identifier:部门', 'keyword:FROM', 'identifier:sheet'],
  );
});

test('isSelectStatement ignores leading comments and error byte offset maps UTF-8 bytes (ASCII, CJK, emoji) to exact line/column', () => {
  assert.equal(isSelectStatement('-- monthly\n/* v2 */ SELECT * FROM sheet'), true);
  assert.equal(isSelectStatement('/* SELECT */ UPDATE sheet SET C1 = 1 WHERE _row = 2'), false);
  assert.equal(isSelectStatement('   -- only comment'), false);

  assert.equal(parseSQLErrorByteOffset('SQL at byte 15: expected FROM'), 15);
  assert.equal(parseSQLErrorByteOffset('connection refused'), null);

  // "SELECT 金额\nFROM " -> "SELECT " (7) + "金额" (6 bytes) + "\n" (1) = 14 bytes -> 'F' is at 1-based byte 15
  const cjkSql = 'SELECT 金额\nFROM sheet';
  const cjkIdx = utf8ByteOffsetToCharIndex(cjkSql, 15);
  assert.equal(cjkSql[cjkIdx], 'F');
  assert.deepEqual(cursorLineColumn(cjkSql, cjkIdx), { line: 2, column: 1 });

  // Emoji surrogate pair (4 UTF-8 bytes, 2 UTF-16 code units): "SELECT '😀' X"
  // "SELECT '" (8) + '😀' (4) + "' " (2) = 14 -> 'X' is at 1-based byte 15, UTF-16 index 12
  const emojiSql = "SELECT '😀' X";
  const emojiIdx = utf8ByteOffsetToCharIndex(emojiSql, 15);
  assert.equal(emojiSql[emojiIdx], 'X');
  assert.deepEqual(cursorLineColumn(emojiSql, emojiIdx), { line: 1, column: 13 });

  // EOF byte offset clamps cleanly to text.length
  assert.equal(utf8ByteOffsetToCharIndex('SELECT 1', 99), 8);
});

test('computeCompletions restricts dialect tokens, localizes C-code types, handles escaped quotes & multi-schema live tables', () => {
  assert.deepEqual(AUTOCOMPLETE_FUNCTIONS, ['COUNT', 'SUM', 'AVG', 'MIN', 'MAX']);
  assert.ok(!AUTOCOMPLETE_KEYWORDS.includes('WINDOW'));
  assert.ok(!AUTOCOMPLETE_KEYWORDS.includes('CASE'));

  const ctx = sampleCompletionContext();
  // Unsupported functions/keywords must not be suggested
  const coal = computeCompletions('SELECT COAL', 'SELECT COAL'.length, ctx);
  assert.equal(coal, null);
  const win = computeCompletions('SELECT WINDO', 'SELECT WINDO'.length, ctx);
  assert.equal(win, null);

  // COUNT snippets appear
  const cnt = computeCompletions('SELECT COUN', 'SELECT COUN'.length, ctx);
  assert.ok(cnt);
  assert.ok(cnt.items.some((item) => item.insertText === 'COUNT(*)'));
  assert.ok(cnt.items.some((item) => item.insertText === 'COUNT(DISTINCT )' && item.cursorOffset === -1));

  // C1/C2 completion uses localized type label (not raw "number"/"text")
  const c3 = computeCompletions('SELECT C3', 'SELECT C3'.length, ctx);
  assert.ok(c3);
  const c3Item = c3.items.find((item) => item.label === 'C3');
  assert.ok(c3Item);
  assert.ok(!c3Item.detail.includes('number'), 'C3 detail must use localized type label');
  assert.ok(c3Item.detail.includes('数值'));

  // Escaped double quotes in qualified dot completion
  const quotedCtx: SQLCompletionContext = {
    activeSheet: 'Sales "2024"',
    isLive: false,
    sheets: [{ name: 'Sales "2024"' }],
    columnsBySheet: new Map([
      ['Sales "2024"', [{ position: 1, code: 'C1', name: 'total_rev', type: 'number' }]],
    ]),
  };
  const quotedSql = 'SELECT "Sales ""2024""".tot';
  const quotedRes = computeCompletions(quotedSql, quotedSql.length, quotedCtx);
  assert.ok(quotedRes);
  assert.equal(quotedRes.items[0]?.label, 'total_rev');

  // Live multi-schema disambiguation: exact schema.table matches, ambiguous short name returns null
  const liveCtx: SQLCompletionContext = {
    activeSheet: 'sales.orders',
    isLive: true,
    sheets: [{ name: 'sales.orders' }, { name: 'archive.orders' }, { name: 'public.users' }],
    columnsBySheet: new Map([
      ['sales.orders', [{ position: 1, code: 'C1', name: 'order_id' }]],
      ['archive.orders', [{ position: 1, code: 'C1', name: 'archived_at' }]],
      ['public.users', [{ position: 1, code: 'C1', name: 'email' }]],
    ]),
  };
  const exactLive = computeCompletions('SELECT "archive.orders".', 'SELECT "archive.orders".'.length, liveCtx);
  assert.ok(exactLive);
  assert.equal(exactLive.items[0]?.label, 'archived_at');

  const ambigLive = computeCompletions('SELECT orders.', 'SELECT orders.'.length, liveCtx);
  assert.equal(ambigLive, null);

  const unambigLive = computeCompletions('SELECT users.', 'SELECT users.'.length, liveCtx);
  assert.ok(unambigLive);
  assert.equal(unambigLive.items[0]?.label, 'email');
});

test('SQLAutocomplete positions relative to getBoundingClientRect deltas and clamps against workbench height', () => {
  const dom = installDom();
  try {
    const workbench = document.createElement('section');
    workbench.id = 'sqlWorkbench';
    const surface = document.createElement('div');
    const stack = document.createElement('div');
    const textarea = document.createElement('textarea');
    const popup = document.createElement('div');
    popup.hidden = true;
    stack.append(textarea);
    surface.append(stack, popup);
    workbench.append(surface);
    document.body.append(workbench);

    const makeRect = (left: number, top: number, width: number, height: number): DOMRect => ({
      x: left,
      y: top,
      left,
      top,
      right: left + width,
      bottom: top + height,
      width,
      height,
      toJSON() {
        return this;
      },
    });
    // Simulate 42px line number gutter: textarea.offsetLeft is 0 inside .sql-code-stack,
    // while bounding rect is 42px right of .sql-editor-surface.
    workbench.getBoundingClientRect = () => makeRect(0, 0, 1280, 800);
    surface.getBoundingClientRect = () => makeRect(264, 116, 1016, 180);
    textarea.getBoundingClientRect = () => makeRect(306, 116, 974, 180);
    Object.defineProperty(surface, 'clientWidth', { value: 1016, configurable: true });
    Object.defineProperty(surface, 'clientHeight', { value: 180, configurable: true });
    Object.defineProperty(textarea, 'offsetLeft', { value: 0, configurable: true });
    Object.defineProperty(textarea, 'offsetTop', { value: 0, configurable: true });
    Object.defineProperty(popup, 'offsetParent', { value: surface, configurable: true });
    Object.defineProperty(popup, 'offsetWidth', { value: 280, configurable: true });
    Object.defineProperty(popup, 'offsetHeight', { value: 160, configurable: true });

    const ac = new SQLAutocomplete({
      textarea,
      popup,
      getContext: sampleCompletionContext,
      onApply: () => undefined,
    });

    // Line 7 inside 180px-tall editor surface: plenty of room inside 800px workbench below,
    // so popup must align past 42px gutter and stay below caret instead of clamping to 0.
    textarea.value = 'SELECT\n  org,\n  id,\n  amount\nFROM sheet\nWHERE\n  am';
    textarea.setSelectionRange(textarea.value.length, textarea.value.length);
    ac.trigger(false);
    assert.equal(ac.isOpen(), true);
    const leftPx = parseInt(popup.style.left, 10);
    const topPx = parseInt(popup.style.top, 10);
    assert.ok(leftPx > 56, `expected popup left (${leftPx}) to include 42px gutter + padding + caret`);
    assert.ok(topPx > 140, `expected popup top (${topPx}) below line 7 rather than over-clamped to editor surface height`);

    // Near bottom of 800px workbench -> flips cleanly above caret
    surface.getBoundingClientRect = () => makeRect(264, 580, 1016, 180);
    textarea.getBoundingClientRect = () => makeRect(306, 580, 974, 180);
    ac.trigger(false);
    const flippedTop = parseInt(popup.style.top, 10);
    assert.ok(flippedTop < topPx - 100, `expected popup to flip above caret near workbench bottom (${flippedTop})`);
  } finally {
    dom.restore();
  }
});

test('SQLResultGrid supports client-side quick-sort cycle, filter-aware TSV copy, and selection-safe Ctrl+C', async () => {
  const dom = installDom();
  const prevClipboard: unknown = Reflect.get(navigator, 'clipboard');
  const prevGetSel: unknown = Reflect.get(window, 'getSelection');
  try {
    const host = document.createElement('div');
    document.body.append(host);

    const copied: string[] = [];
    const copyNotices: string[] = [];
    Object.defineProperty(navigator, 'clipboard', {
      value: {
        writeText: async (text: string) => {
          copied.push(text);
        },
      },
      configurable: true,
    });

    const grid = new SQLResultGrid({
      host,
      onCopy: (msg) => {
        copyNotices.push(msg);
      },
    });

    // Exact BigInt/decimal comparator checks
    assert.ok(compareSQLCellValues('9007199254740992.5', '9007199254740993.125', 'asc') < 0);
    assert.ok(compareSQLCellValues(null, '1', 'asc') > 0, 'NULL sorts last on ASC');
    assert.ok(compareSQLCellValues(null, '1', 'desc') < 0, 'NULL sorts first on DESC');
    assert.ok(compareSQLCellValues('002', '010', 'asc') < 0, 'leading-zero codes compare as text');

    grid.render({
      columns: ['name', 'amount'],
      showRowNumber: false,
      sortableHeaders: false,
      rows: [
        { values: ['Beta', '9007199254740993.125'] },
        { values: ['Alpha', null] },
        { values: ['Gamma', '9007199254740992.5'] },
      ],
    });

    const sortBtns = host.querySelectorAll<HTMLButtonElement>('th .sql-th-local-sort');
    assert.equal(sortBtns.length, 2);
    const amountBtn = sortBtns[1];
    assert.ok(amountBtn);

    // 1st click: ASC (9007199254740992.5, 9007199254740993.125, NULL)
    amountBtn.click();
    const ascNames = Array.from(host.querySelectorAll('tbody tr')).map((tr) => tr.children[0]?.textContent);
    assert.deepEqual(ascNames, ['Gamma', 'Beta', 'Alpha']);
    assert.equal(host.querySelectorAll('th')[1]?.getAttribute('aria-sort'), 'ascending');

    // 2nd click: DESC (NULL, 9007199254740993.125, 9007199254740992.5)
    amountBtn.click();
    const descNames = Array.from(host.querySelectorAll('tbody tr')).map((tr) => tr.children[0]?.textContent);
    assert.deepEqual(descNames, ['Alpha', 'Beta', 'Gamma']);
    assert.equal(host.querySelectorAll('th')[1]?.getAttribute('aria-sort'), 'descending');

    // 3rd click: original order restored
    amountBtn.click();
    const origNames = Array.from(host.querySelectorAll('tbody tr')).map((tr) => tr.children[0]?.textContent);
    assert.deepEqual(origNames, ['Beta', 'Alpha', 'Gamma']);
    assert.equal(host.querySelectorAll('th')[1]?.getAttribute('aria-sort'), 'none');

    // Filter-aware TSV copy exports only visible rows
    grid.applyFilter('beta');
    assert.equal(await grid.copyTableTSV(), true);
    assert.equal(copied.at(-1), 'name\tamount\nBeta\t9007199254740993.125');
    assert.match(copyNotices.at(-1) ?? '', /1/);

    // Selection-safe Ctrl+C: when browser text selection is active, grid does NOT hijack copy
    grid.applyFilter('');
    const firstTd = host.querySelector<HTMLElement>('tbody td');
    assert.ok(firstTd);
    firstTd.click();
    const beforeCopyCount = copied.length;
    Reflect.set(window, 'getSelection', () => ({ toString: () => 'partial text' }));
    const ctrlC = Object.assign(new Event('keydown', { cancelable: true }), {
      key: 'c',
      ctrlKey: true,
      metaKey: false,
    }) as KeyboardEvent;
    host.dispatchEvent(ctrlC);
    assert.equal(ctrlC.defaultPrevented, false);
    assert.equal(copied.length, beforeCopyCount);

    // Without browser selection, Ctrl+C copies selected cell
    Reflect.set(window, 'getSelection', () => ({ toString: () => '' }));
    const ctrlC2 = Object.assign(new Event('keydown', { cancelable: true }), {
      key: 'c',
      ctrlKey: true,
      metaKey: false,
    }) as KeyboardEvent;
    host.dispatchEvent(ctrlC2);
    assert.equal(ctrlC2.defaultPrevented, true);
    await new Promise((r) => setTimeout(r, 0));
    assert.equal(copied.at(-1), 'Beta');

    grid.dispose();
  } finally {
    Object.defineProperty(navigator, 'clipboard', { value: prevClipboard, configurable: true });
    Reflect.set(window, 'getSelection', prevGetSel);
    dom.restore();
  }
});

test('SQLPlan live database query surfaces database badge and omits misleading zero scanned KPI', () => {
  const dom = installDom();
  try {
    const livePlan: SQLPlan = {
      canExplain: true,
      reads: [],
      operators: ['database'],
      returned: 25,
      elapsedMs: 18,
    };

    const badge = planBadgeSummary(livePlan);
    assert.ok(badge);
    assert.equal(badge.tone, 'database');
    assert.ok(badge.text.length > 0);

    const targets = {
      kpisHost: document.createElement('div'),
      stepsHost: document.createElement('ul'),
      emptyHost: document.createElement('div'),
      contentHost: document.createElement('div'),
      nativeWrap: document.createElement('div'),
      nativePre: document.createElement('pre'),
      explainButton: document.createElement('button'),
      copyPlanButton: document.createElement('button'),
    };
    renderSQLPlan(targets, livePlan);
    // Only returned + elapsed KPIs (NO scanned: 0 KPI)
    assert.equal(targets.kpisHost.children.length, 2);
    assert.ok(!targets.kpisHost.textContent.includes('扫描行数'));
    assert.equal(targets.explainButton.hidden, false);
  } finally {
    dom.restore();
  }
});

test('SQLPanel handles live close label, syntax error gutter/caret jump, hidden-tab release/restore, and FormulaInspector NULL clear/describe', async () => {
  const dom = installDom({ fromIndexHtml: true });
  try {
    // 1. FormulaInspector clear() removes is-null-value and describe() displays NULL (not [NULL])
    const formulaEl = document.createElement('div');
    const popEl = document.createElement('div');
    const inspector = new FormulaInspector({
      state: createInitialWorkbookState(100, 20),
      element: formulaEl,
      tooltip: popEl,
      api: async <T = unknown>() => {
        const empty: unknown = {};
        return empty as T;
      },
      getCell: async () => ({ ref: 'A1', col: 1, raw: '', display: '', hasFormula: false }),
      sheetExists: () => true,
      notify: () => undefined,
      copy: () => true,
      navigate: async () => true,
    });
    const nullCell = {
      ref: 'A2',
      col: 1,
      raw: '',
      display: '[NULL]',
      type: 's',
      sourceType: 'null',
      hasFormula: false,
    };
    inspector.show(nullCell, 'S1');
    assert.equal(formulaEl.classList.contains('is-null-value'), true);
    assert.equal(formulaEl.textContent, 'NULL');
    assert.match(inspector.describe(nullCell, 'A2'), /NULL/);
    assert.ok(!inspector.describe(nullCell, 'A2').includes('[NULL]'));
    inspector.clear();
    assert.equal(formulaEl.classList.contains('is-null-value'), false);

    // 2. SQLPanel live mode with no local workbook -> #sqlClose shows 关闭, syntax error highlights gutter & jumps caret, hidden release/restore works
    let callCount = 0;
    const requests: Record<string, unknown>[] = [];
    const panel = new SQLPanel({
      api: async <T = unknown>(_url: string, init?: { readonly body?: unknown }): Promise<T> => {
        const body = typeof init?.body === 'string' ? (JSON.parse(init.body) as Record<string, unknown>) : {};
        if (body.output === 'schema') {
          const schemaResp: unknown = {
            sheet: 'public.orders',
            header: 1,
            totalRows: 10,
            totalColumns: 2,
            sheets: [{ name: 'public.orders' }, { name: 'archive.orders' }],
            columns: [{ position: 1, code: 'C1', name: 'id', type: 'number' }],
          };
          return schemaResp as T;
        }
        requests.push(body);
        callCount++;
        if (typeof body.sql === 'string' && body.sql.includes('BROKEN')) {
          throw new Error('SQL at byte 17: expected FROM');
        }
        const queryResp: unknown = {
          command: 'SELECT',
          columns: ['id'],
          rows: [{ values: [body.page === 1 ? 'frozen page two' : '42'] }],
          ...(body.output === 'capture' || body.snapshot ? { snapshot: 'frozen' } : {}),
          more: body.page !== 1,
          plan: { reads: [], operators: ['database'], returned: 1 },
        };
        return queryResp as T;
      },
      source: () => null,
      analyze: async () => undefined,
      apply: async () => true,
      locate: () => undefined,
    });

    panel.openLive(
      {
        engine: 'postgres',
        protocol: 'tcp',
        host: '127.0.0.1',
        port: 5432,
        database: 'db',
        schema: 'public',
        user: 'u',
        password: 'p',
        tls: 'disable',
        ca: '',
      },
      { schema: 'public', name: 'orders' },
      [
        { schema: 'public', name: 'orders' },
        { schema: 'archive', name: 'orders' },
      ],
    );
    await new Promise((r) => setTimeout(r, 20));
    assert.equal(document.getElementById('sqlClose')?.textContent, '关闭');
    assert.equal(document.getElementById('sqlSource')?.textContent, 'public.orders');
    assert.ok((document.getElementById('sqlResults')?.querySelectorAll('tbody tr').length ?? 0) === 1);

    assert.equal((document.getElementById('sqlExport') as HTMLButtonElement).disabled, true);
    document.getElementById('sqlFreeze')?.click();
    await new Promise((r) => setTimeout(r, 0));
    assert.equal(requests.at(-1)?.output, 'capture');
    assert.equal((document.getElementById('sqlExport') as HTMLButtonElement).disabled, false);
    document.getElementById('sqlNext')?.click();
    await new Promise((r) => setTimeout(r, 0));
    assert.equal(requests.at(-1)?.snapshot, 'frozen');
    assert.equal(requests.at(-1)?.connection, undefined);
    assert.match(document.getElementById('sqlResults')?.textContent ?? '', /frozen page two/);

    // Hidden-tab release while open clears heavy grid & highlight DOM; restore rebuilds with 0 queries
    const beforeReleaseCalls = callCount;
    panel.releaseHiddenResources();
    assert.equal(document.getElementById('sqlResults')?.childElementCount, 0);
    assert.equal(document.getElementById('sqlHighlightLayer')?.childElementCount, 0);
    panel.restoreVisibleResources();
    assert.equal(callCount, beforeReleaseCalls);
    assert.equal(document.getElementById('sqlResults')?.querySelectorAll('tbody tr').length, 1);

    // Syntax error highlights line 2 in #sqlLineNumbers and renders clickable L2:C1 jump button
    const editor = document.getElementById('sqlInput');
    assert.ok(editor instanceof HTMLTextAreaElement);
    editor.value = 'SELECT id\nBROKEN';
    editor.dispatchEvent(new Event('input'));
    document.getElementById('sqlRun')?.click();
    await new Promise((r) => setTimeout(r, 20));

    const lineNodes = document.getElementById('sqlLineNumbers')?.children ?? [];
    assert.equal(lineNodes[1]?.classList.contains('is-error'), true);
    const jumpBtn = document.getElementById('sqlMessagesList')?.querySelector<HTMLButtonElement>('.sql-msg-loc');
    assert.ok(jumpBtn);
    assert.equal(jumpBtn.textContent, 'L2:C7');
    editor.setSelectionRange(0, 0);
    jumpBtn.click();
    assert.equal(editor.selectionStart, 16);

    // Close empties workbench DOM cleanly
    panel.close();
    assert.equal(document.getElementById('sqlTabList')?.childElementCount, 0);
    assert.equal(document.getElementById('sqlLineNumbers')?.childElementCount, 0);
    assert.equal(document.getElementById('sqlObjectTree')?.childElementCount, 0);
  } finally {
    dom.restore();
  }
});

// ── R14 direct Freeze, inline Messages Freeze action, bug fixes & perf ──────

function liveTestConnection() {
  return {
    engine: 'postgres' as const,
    protocol: 'tcp',
    host: '127.0.0.1',
    port: 5432,
    database: 'db',
    schema: 'public',
    user: 'u',
    password: 'p',
    tls: 'disable',
    ca: '',
  };
}

function makeBudgetExceededError(): HttpError {
  const err: HttpError = new Error('Preview result exceeded 4 MB memory budget; freeze query to capture.');
  err.status = 422;
  err.code = 'service.databaseQuery.previewMemoryBudgetExceeded';
  return err;
}

test('R14: preview memory budget error surfaces inline .sql-msg-action and direct #sqlFreeze, capturing snapshot and switching back to results', async () => {
  const dom = installDom({ fromIndexHtml: true });
  try {
    const requests: Record<string, unknown>[] = [];
    const panel = new SQLPanel({
      api: async <T = unknown>(_url: string, init?: { readonly body?: unknown }): Promise<T> => {
        const body = typeof init?.body === 'string' ? (JSON.parse(init.body) as Record<string, unknown>) : {};
        if (body.output === 'schema') {
          const schemaResp: unknown = {
            sheet: 'public.orders',
            header: 1,
            totalRows: 100000,
            totalColumns: 2,
            sheets: [{ name: 'public.orders' }],
            columns: [{ position: 1, code: 'C1', name: 'id', type: 'number' }],
          };
          return schemaResp as T;
        }
        if (body.output === 'release') {
          const releaseResp: unknown = { columns: [], rows: [], more: false };
          return releaseResp as T;
        }
        requests.push(body);
        if (body.output !== 'capture' && !body.snapshot) {
          throw makeBudgetExceededError();
        }
        const queryResp: unknown = {
          command: 'SELECT',
          columns: ['id'],
          rows: [{ values: ['captured-row-1'] }],
          snapshot: 'snap-1',
          more: true,
          plan: { reads: [], operators: ['database'], returned: 1 },
        };
        return queryResp as T;
      },
      source: () => null,
      analyze: async () => undefined,
      apply: async () => true,
      locate: () => undefined,
    });

    // Flow A: click inline .sql-msg-action in Messages tab
    panel.openLive(
      liveTestConnection(),
      { schema: 'public', name: 'orders' },
      [{ schema: 'public', name: 'orders' }],
    );
    await new Promise((r) => setTimeout(r, 20));

    const freezeBtn = document.getElementById('sqlFreeze');
    const exportBtn = document.getElementById('sqlExport');
    const nextBtn = document.getElementById('sqlNext');
    const resultsPanel = document.getElementById('sqlResultsPanel');
    const messagesPanel = document.getElementById('sqlMessagesPanel');
    assert.ok(freezeBtn instanceof HTMLButtonElement);
    assert.ok(exportBtn instanceof HTMLButtonElement);
    assert.ok(nextBtn instanceof HTMLButtonElement);
    assert.ok(resultsPanel && messagesPanel);

    assert.equal(freezeBtn.hidden, false);
    assert.equal(freezeBtn.disabled, false);
    assert.equal(messagesPanel.hidden, false);
    assert.equal(resultsPanel.hidden, true);
    assert.equal(requests.at(-1)?.keepPreview, true);
    assert.equal(requests.at(-1)?.output, undefined);

    const actionBtn = document.getElementById('sqlMessagesList')?.querySelector<HTMLButtonElement>('.sql-msg-action');
    assert.ok(actionBtn, 'expected inline .sql-msg-action Freeze button in Messages');
    assert.ok(actionBtn.textContent.trim().length > 0);
    actionBtn.click();
    await new Promise((r) => setTimeout(r, 20));

    assert.equal(requests.at(-1)?.output, 'capture');
    assert.equal(requests.at(-1)?.keepPreview, undefined);
    assert.equal(resultsPanel.hidden, false);
    assert.equal(messagesPanel.hidden, true);
    assert.match(document.getElementById('sqlResults')?.textContent ?? '', /captured-row-1/);
    assert.equal(exportBtn.disabled, false);
    assert.equal(nextBtn.disabled, false);
    assert.equal(freezeBtn.hidden, true);

    panel.close();

    // Flow B: direct click on toolbar #sqlFreeze after first preview fails with 4 MB budget error
    panel.openLive(
      liveTestConnection(),
      { schema: 'public', name: 'orders' },
      [{ schema: 'public', name: 'orders' }],
    );
    await new Promise((r) => setTimeout(r, 20));

    assert.equal(freezeBtn.hidden, false);
    assert.equal(freezeBtn.disabled, false);
    assert.equal(messagesPanel.hidden, false);

    freezeBtn.click();
    await new Promise((r) => setTimeout(r, 20));

    assert.equal(requests.at(-1)?.output, 'capture');
    assert.equal(requests.at(-1)?.keepPreview, undefined);
    assert.equal(resultsPanel.hidden, false);
    assert.equal(messagesPanel.hidden, true);
    assert.match(document.getElementById('sqlResults')?.textContent ?? '', /captured-row-1/);
    assert.equal(exportBtn.disabled, false);
    assert.equal(nextBtn.disabled, false);
    assert.equal(freezeBtn.hidden, true);

    panel.close();
  } finally {
    dom.restore();
  }
});

test('R14: editing after frozen query preserves dirty flag across failed preview and freezes edited SQL rather than stale lastRanSql', async () => {
  const dom = installDom({ fromIndexHtml: true });
  try {
    const requests: Record<string, unknown>[] = [];
    const panel = new SQLPanel({
      api: async <T = unknown>(_url: string, init?: { readonly body?: unknown }): Promise<T> => {
        const body = typeof init?.body === 'string' ? (JSON.parse(init.body) as Record<string, unknown>) : {};
        if (body.output === 'schema') {
          const schemaResp: unknown = {
            sheet: 'public.orders',
            header: 1,
            totalRows: 100,
            totalColumns: 2,
            sheets: [{ name: 'public.orders' }],
            columns: [{ position: 1, code: 'C1', name: 'id', type: 'number' }],
          };
          return schemaResp as T;
        }
        if (body.output === 'release') {
          const releaseResp: unknown = { columns: [], rows: [], more: false };
          return releaseResp as T;
        }
        requests.push(body);
        const sql = typeof body.sql === 'string' ? body.sql : '';
        if (sql.includes('EDITED_BIG') && body.output !== 'capture') {
          throw makeBudgetExceededError();
        }
        const queryResp: unknown = {
          command: 'SELECT',
          columns: ['id'],
          rows: [{ values: [sql.includes('EDITED_BIG') ? 'edited-frozen' : 'initial-row'] }],
          ...(body.output === 'capture' || body.snapshot ? { snapshot: sql.includes('EDITED_BIG') ? 'snap-edited' : 'snap-init' } : {}),
          more: false,
          plan: { reads: [], operators: ['database'], returned: 1 },
        };
        return queryResp as T;
      },
      source: () => null,
      analyze: async () => undefined,
      apply: async () => true,
      locate: () => undefined,
    });

    panel.openLive(
      liveTestConnection(),
      { schema: 'public', name: 'orders' },
      [{ schema: 'public', name: 'orders' }],
    );
    await new Promise((r) => setTimeout(r, 20));

    const freezeBtn = document.getElementById('sqlFreeze');
    const runBtn = document.getElementById('sqlRun');
    const stalePill = document.getElementById('sqlStalePill');
    const editor = document.getElementById('sqlInput');
    assert.ok(freezeBtn instanceof HTMLButtonElement);
    assert.ok(runBtn instanceof HTMLButtonElement);
    assert.ok(stalePill);
    assert.ok(editor instanceof HTMLTextAreaElement);

    // Freeze initial query
    freezeBtn.click();
    await new Promise((r) => setTimeout(r, 20));
    assert.equal(freezeBtn.hidden, true);
    assert.equal(stalePill.hidden, true);

    // Edit SQL -> marks dirty and un-hides #sqlFreeze
    const editedSQL = 'SELECT id FROM sheet WHERE note = \'EDITED_BIG\'';
    editor.value = editedSQL;
    editor.dispatchEvent(new Event('input'));
    assert.equal(stalePill.hidden, false);
    assert.equal(freezeBtn.hidden, false);
    assert.equal(freezeBtn.disabled, false);

    // Second keystroke while already dirty does NOT rebuild tab-bar DOM
    const tabNodeBefore = document.getElementById('sqlTabList')?.firstElementChild;
    editor.value = `${editedSQL} `;
    editor.dispatchEvent(new Event('input'));
    assert.equal(document.getElementById('sqlTabList')?.firstElementChild, tabNodeBefore);

    // Run preview on edited SQL -> fails with 4 MB budget error; dirty MUST remain true!
    runBtn.click();
    await new Promise((r) => setTimeout(r, 20));
    assert.equal(stalePill.hidden, false, 'dirty flag must stay true after failed run');
    assert.equal(freezeBtn.hidden, false, '#sqlFreeze must remain visible after failed preview on edited SQL');
    assert.equal(freezeBtn.disabled, false);

    // Clicking #sqlFreeze freezes the EDITED SQL (not stale lastRanSql)
    freezeBtn.click();
    await new Promise((r) => setTimeout(r, 20));
    assert.equal(requests.at(-1)?.output, 'capture');
    assert.equal(requests.at(-1)?.keepPreview, undefined);
    assert.equal(requests.at(-1)?.sql, editedSQL);
    assert.match(document.getElementById('sqlResults')?.textContent ?? '', /edited-frozen/);
    assert.equal(stalePill.hidden, true);
    assert.equal(freezeBtn.hidden, true);

    panel.close();
  } finally {
    dom.restore();
  }
});

test('R14: live DESCRIBE sheet keeps #sqlFreeze visible and disabled', async () => {
  const dom = installDom({ fromIndexHtml: true });
  try {
    const panel = new SQLPanel({
      api: async <T = unknown>(_url: string, init?: { readonly body?: unknown }): Promise<T> => {
        const body = typeof init?.body === 'string' ? (JSON.parse(init.body) as Record<string, unknown>) : {};
        if (body.output === 'schema') {
          const schemaResp: unknown = {
            sheet: 'public.orders',
            header: 1,
            totalRows: 10,
            totalColumns: 2,
            sheets: [{ name: 'public.orders' }],
            columns: [{ position: 1, code: 'C1', name: 'id', type: 'number' }],
          };
          return schemaResp as T;
        }
        const sql = typeof body.sql === 'string' ? body.sql : '';
        const queryResp: unknown = {
          command: sql.toUpperCase().startsWith('DESCRIBE') ? 'DESCRIBE' : 'SELECT',
          columns: ['column'],
          rows: [{ values: ['id'] }],
          more: false,
          plan: { reads: [], operators: ['database'], returned: 1 },
        };
        return queryResp as T;
      },
      source: () => null,
      analyze: async () => undefined,
      apply: async () => true,
      locate: () => undefined,
    });

    panel.openLive(
      liveTestConnection(),
      { schema: 'public', name: 'orders' },
      [{ schema: 'public', name: 'orders' }],
    );
    await new Promise((r) => setTimeout(r, 20));

    const editor = document.getElementById('sqlInput');
    const freezeBtn = document.getElementById('sqlFreeze');
    const runBtn = document.getElementById('sqlRun');
    assert.ok(editor instanceof HTMLTextAreaElement);
    assert.ok(freezeBtn instanceof HTMLButtonElement);
    assert.ok(runBtn instanceof HTMLButtonElement);

    editor.value = 'DESCRIBE sheet';
    editor.dispatchEvent(new Event('input'));
    assert.equal(freezeBtn.hidden, false);
    assert.equal(freezeBtn.disabled, true);

    runBtn.click();
    await new Promise((r) => setTimeout(r, 20));
    assert.equal(freezeBtn.hidden, false);
    assert.equal(freezeBtn.disabled, true);

    panel.close();
  } finally {
    dom.restore();
  }
});

test('tokenizeSQL memoization caches identical input and sql-format.ts preserves formatting/statement parity', () => {
  const sql = 'SELECT id, SUM(amount) FROM sheet WHERE id > 10 GROUP BY id';
  const first = tokenizeSQL(sql);
  const second = tokenizeSQL(sql);
  assert.equal(first, second, 'repeated tokenizeSQL on identical SQL must return cached token array');

  const other = tokenizeSQL('DESCRIBE sheet');
  assert.notEqual(other, first);
  assert.equal(other[0]?.kind, 'keyword');
  assert.equal(other[0].value, 'DESCRIBE');

  const third = tokenizeSQL(sql);
  assert.notEqual(third, first, '1-entry cache recomputes after eviction');
  assert.deepEqual(third, first);

  clearTokenizeCache();
  const afterClear = tokenizeSQL(sql);
  assert.notEqual(afterClear, third, 'clearTokenizeCache must evict memoized tokens');
  assert.deepEqual(afterClear, third);

  const hugeSql = `SELECT '${'a'.repeat(70000)}' FROM sheet`;
  const hugeFirst = tokenizeSQL(hugeSql);
  const hugeSecond = tokenizeSQL(hugeSql);
  assert.notEqual(hugeFirst, hugeSecond, 'SQL > 65536 chars must not be memoized');

  assert.equal(isSelectStatement(sql), true);
  assert.equal(isSelectStatement('DESCRIBE sheet'), false);
  assert.match(formatSQL(sql), /^SELECT id, SUM\(amount\)\nFROM sheet\nWHERE id > 10\nGROUP BY id$/);
});

test('SQLResultGrid coalesces column resize pointermove with rAF and cleans up on pointerup/pointercancel', () => {
  const dom = installDom();
  const prevRaf = globalThis.requestAnimationFrame;
  const prevCancel = globalThis.cancelAnimationFrame;
  try {
    let nextId = 1;
    const pending = new Map<number, FrameRequestCallback>();
    const cancelled: number[] = [];
    globalThis.requestAnimationFrame = (cb: FrameRequestCallback): number => {
      const id = nextId++;
      pending.set(id, cb);
      return id;
    };
    globalThis.cancelAnimationFrame = (id: number): void => {
      pending.delete(id);
      cancelled.push(id);
    };

    const host = document.createElement('div');
    document.body.append(host);
    const grid = new SQLResultGrid({ host });
    grid.render({
      columns: ['id', 'name'],
      showRowNumber: false,
      sortableHeaders: false,
      rows: [{ values: ['1', 'Alpha'] }],
    });

    const th = host.querySelector<HTMLElement>('th');
    const resizer = host.querySelector<HTMLElement>('th .sql-col-resizer');
    const col = host.querySelector<HTMLElement>('colgroup col');
    assert.ok(th && resizer && col);
    th.getBoundingClientRect = () => ({
      x: 0,
      y: 0,
      left: 0,
      top: 0,
      right: 0,
      bottom: 0,
      width: 0,
      height: 0,
      toJSON() {
        return this;
      },
    });
    const initialWidth = parseInt(col.style.width, 10);

    resizer.dispatchEvent(Object.assign(new Event('pointerdown', { cancelable: true }), { clientX: 100 }));
    window.dispatchEvent(Object.assign(new Event('pointermove'), { clientX: 120 }));
    window.dispatchEvent(Object.assign(new Event('pointermove'), { clientX: 145 }));
    assert.equal(pending.size, 1, 'multiple pointermove events must coalesce into a single rAF');
    assert.equal(parseInt(col.style.width, 10), initialWidth, 'DOM width must wait for rAF');

    // Flush scheduled frame -> applies latest clientX (145 => +45px)
    for (const [id, cb] of [...pending.entries()]) {
      pending.delete(id);
      cb(16);
    }
    assert.equal(parseInt(col.style.width, 10), initialWidth + 45);

    // Another move followed immediately by pointercancel cancels pending rAF without applying
    window.dispatchEvent(Object.assign(new Event('pointermove'), { clientX: 200 }));
    assert.equal(pending.size, 1);
    window.dispatchEvent(new Event('pointercancel'));
    assert.equal(pending.size, 0);
    assert.equal(cancelled.length, 1);
    assert.equal(parseInt(col.style.width, 10), initialWidth + 45);

    // Another drag with pointermove then immediate pointerup cancels rAF and commits final position
    resizer.dispatchEvent(Object.assign(new Event('pointerdown', { cancelable: true }), { clientX: 100 }));
    window.dispatchEvent(Object.assign(new Event('pointermove'), { clientX: 130 }));
    assert.equal(pending.size, 1);
    window.dispatchEvent(new Event('pointerup'));
    assert.equal(pending.size, 0);
    assert.equal(parseInt(col.style.width, 10), initialWidth + 75);

    // Window blur cancels an active drag without committing pending resize
    resizer.dispatchEvent(Object.assign(new Event('pointerdown', { cancelable: true }), { clientX: 100 }));
    window.dispatchEvent(Object.assign(new Event('pointermove'), { clientX: 160 }));
    assert.equal(pending.size, 1);
    assert.equal(document.body.classList.contains('sql-is-resizing-col'), true);
    window.dispatchEvent(new Event('blur'));
    assert.equal(pending.size, 0);
    assert.equal(document.body.classList.contains('sql-is-resizing-col'), false);
    assert.equal(parseInt(col.style.width, 10), initialWidth + 75);

    grid.dispose();
  } finally {
    globalThis.requestAnimationFrame = prevRaf;
    globalThis.cancelAnimationFrame = prevCancel;
    dom.restore();
  }
});

test('stale .sql-msg-action cannot leak across live table sessions or closed tabs', async () => {
  const dom = installDom({ fromIndexHtml: true });
  try {
    const requests: { readonly table: string; readonly sql: string; readonly output?: unknown }[] = [];
    const panel = new SQLPanel({
      api: async <T = unknown>(_url: string, init?: { readonly body?: unknown }): Promise<T> => {
        const body = typeof init?.body === 'string' ? (JSON.parse(init.body) as Record<string, unknown>) : {};
        const tableObj = body.table as { readonly name?: string } | undefined;
        const tableName = tableObj?.name ?? '';
        if (body.output === 'schema') {
          const schemaResp: unknown = {
            sheet: `public.${tableName || 'table_a'}`,
            header: 1,
            totalRows: 1000,
            totalColumns: 2,
            sheets: [{ name: `public.${tableName || 'table_a'}` }],
            columns: [{ position: 1, code: 'C1', name: 'id', type: 'number' }],
          };
          return schemaResp as T;
        }
        if (body.output === 'release') {
          const releaseResp: unknown = { columns: [], rows: [], more: false };
          return releaseResp as T;
        }
        const sql = typeof body.sql === 'string' ? body.sql : '';
        requests.push({ table: tableName, sql, output: body.output });
        if (sql.includes('TRIGGER_BUDGET') && body.output !== 'capture') {
          throw makeBudgetExceededError();
        }
        const queryResp: unknown = {
          command: 'SELECT',
          columns: ['id'],
          rows: [{ values: [`${tableName}:${sql}`] }],
          ...(body.output === 'capture' ? { snapshot: `snap-${tableName}` } : {}),
          more: false,
          plan: { reads: [], operators: ['database'], returned: 1 },
        };
        return queryResp as T;
      },
      source: () => null,
      analyze: async () => undefined,
      apply: async () => true,
      locate: () => undefined,
    });

    const editor = document.getElementById('sqlInput');
    const runBtn = document.getElementById('sqlRun');
    const newTabBtn = document.getElementById('sqlNewTab');
    assert.ok(editor instanceof HTMLTextAreaElement);
    assert.ok(runBtn instanceof HTMLButtonElement);
    assert.ok(newTabBtn instanceof HTMLButtonElement);

    // (a) Table A produces a Freeze Query action -> close Table A & open Table B -> old action is neither rendered nor executable
    panel.openLive(
      liveTestConnection(),
      { schema: 'public', name: 'table_a' },
      [{ schema: 'public', name: 'table_a' }],
    );
    await new Promise((r) => setTimeout(r, 20));
    editor.value = 'SELECT id FROM sheet WHERE tag = \'TRIGGER_BUDGET\'';
    editor.dispatchEvent(new Event('input'));
    runBtn.click();
    await new Promise((r) => setTimeout(r, 20));

    const staleSessionBtn = document.getElementById('sqlMessagesList')?.querySelector<HTMLButtonElement>('.sql-msg-action');
    assert.ok(staleSessionBtn, 'expected Freeze Query action on Table A');

    panel.close();
    assert.equal(
      document.getElementById('sqlMessagesList')?.querySelector('.sql-msg-action'),
      null,
      'close() must clear stale action buttons from Messages DOM',
    );

    panel.openLive(
      liveTestConnection(),
      { schema: 'public', name: 'table_b' },
      [{ schema: 'public', name: 'table_b' }],
    );
    await new Promise((r) => setTimeout(r, 20));
    assert.equal(
      document.getElementById('sqlMessagesList')?.querySelector('.sql-msg-action'),
      null,
      'Table B session must not render Table A action button',
    );
    const reqCountBeforeStaleSessionClick = requests.length;
    staleSessionBtn.click();
    await new Promise((r) => setTimeout(r, 20));
    assert.equal(
      requests.length,
      reqCountBeforeStaleSessionClick,
      'retained Table A action button must not execute against Table B',
    );

    // (b) Tab 1 triggers budget action -> open Tab 2 -> close Tab 1 -> Tab 1 action vanishes and cannot overwrite Tab 2
    editor.value = 'SELECT id FROM sheet WHERE tag = \'TRIGGER_BUDGET\'';
    editor.dispatchEvent(new Event('input'));
    runBtn.click();
    await new Promise((r) => setTimeout(r, 20));

    const staleTab1Btn = document.getElementById('sqlMessagesList')?.querySelector<HTMLButtonElement>('.sql-msg-action');
    assert.ok(staleTab1Btn, 'expected Freeze Query action on Tab 1');

    newTabBtn.click();
    editor.value = 'SELECT id FROM sheet WHERE tab = 2';
    editor.dispatchEvent(new Event('input'));
    runBtn.click();
    await new Promise((r) => setTimeout(r, 20));
    assert.match(document.getElementById('sqlResults')?.textContent ?? '', /tab = 2/);

    const firstTabClose = document.getElementById('sqlTabList')?.querySelector<HTMLButtonElement>('.sql-tab-close');
    assert.ok(firstTabClose);
    firstTabClose.click();
    assert.equal(
      document.getElementById('sqlMessagesList')?.querySelector('.sql-msg-action'),
      null,
      'closing Tab 1 must remove its action button from Messages',
    );

    const reqCountBeforeStaleTabClick = requests.length;
    staleTab1Btn.click();
    await new Promise((r) => setTimeout(r, 20));
    assert.equal(
      requests.length,
      reqCountBeforeStaleTabClick,
      'retained closed-Tab 1 action button must not run or overwrite Tab 2',
    );
    assert.match(document.getElementById('sqlResults')?.textContent ?? '', /tab = 2/);

    panel.close();
  } finally {
    dom.restore();
  }
});

test('failed or cancelled re-runs, page-turns, and edit-back restore #sqlNext, #sqlExport, #sqlAnalyze, and #sqlChart', async () => {
  const dom = installDom({ fromIndexHtml: true });
  try {
    let failNextPage = false;
    let holdNextPage = false;
    const localSource = {
      book: 'book-1',
      sheet: 'Ledger',
      columns: 4,
      sheets: ['Ledger'],
    };

    const panel = new SQLPanel({
      api: async <T = unknown>(
        url: string,
        init?: { readonly body?: unknown; readonly signal?: AbortSignal | null },
      ): Promise<T> => {
        if (url === '/api/sheet/sql/views') {
          const viewsResp: unknown = { views: [] };
          return viewsResp as T;
        }
        const body = typeof init?.body === 'string' ? (JSON.parse(init.body) as Record<string, unknown>) : {};
        if (body.output === 'schema') {
          const schemaResp: unknown = {
            sheet: 'Ledger',
            header: 1,
            totalRows: 205,
            totalColumns: 4,
            sheets: [{ name: 'Ledger', rows: 205, columns: 4 }],
            columns: [{ position: 1, code: 'C1', name: 'id', type: 'number' }],
          };
          return schemaResp as T;
        }
        const sql = typeof body.sql === 'string' ? body.sql : '';
        if (sql.includes('INVALID_SYNTAX')) {
          throw new Error('SQL syntax error');
        }
        if (body.page === 1) {
          if (holdNextPage) {
            return await new Promise<T>((_resolve, reject) => {
              init?.signal?.addEventListener('abort', () => {
                const err = new Error('aborted');
                err.name = 'AbortError';
                reject(err);
              });
            });
          }
          if (failNextPage) {
            throw new Error('page 2 failed');
          }
        }
        const queryResp: unknown = {
          command: 'SELECT',
          columns: ['id'],
          rows: Array.from({ length: 5 }, (_, i) => ({ number: i + 2, values: [String(i + 1)] })),
          more: true,
          plan: { reads: [], operators: [], returned: 5 },
        };
        return queryResp as T;
      },
      source: () => localSource,
      analyze: async () => undefined,
      apply: async () => true,
      locate: () => undefined,
    });

    panel.openLocal();
    await new Promise((r) => setTimeout(r, 20));

    const editor = document.getElementById('sqlInput');
    const runBtn = document.getElementById('sqlRun');
    const stopBtn = document.getElementById('sqlStop');
    const nextBtn = document.getElementById('sqlNext');
    const exportBtn = document.getElementById('sqlExport');
    const analyzeBtn = document.getElementById('sqlAnalyze');
    const chartBtn = document.getElementById('sqlChart');
    const reuseWrap = document.getElementById('sqlReuse');
    assert.ok(editor instanceof HTMLTextAreaElement);
    assert.ok(runBtn instanceof HTMLButtonElement);
    assert.ok(stopBtn instanceof HTMLButtonElement);
    assert.ok(nextBtn instanceof HTMLButtonElement);
    assert.ok(exportBtn instanceof HTMLButtonElement);
    assert.ok(analyzeBtn instanceof HTMLButtonElement);
    assert.ok(chartBtn instanceof HTMLButtonElement);
    assert.ok(reuseWrap);

    const initialSQL = editor.value;
    assert.equal(nextBtn.disabled, false);
    assert.equal(exportBtn.disabled, false);
    assert.equal(analyzeBtn.disabled, false);
    assert.equal(chartBtn.disabled, false);

    // (a) Edit to invalid SQL -> run fails -> edit back to lastRanSql -> all controls re-enable
    editor.value = 'SELECT INVALID_SYNTAX FROM sheet';
    editor.dispatchEvent(new Event('input'));
    assert.equal(exportBtn.disabled, true);
    assert.equal(analyzeBtn.disabled, true);
    assert.equal(chartBtn.disabled, true);

    runBtn.click();
    await new Promise((r) => setTimeout(r, 20));
    assert.equal(nextBtn.disabled, false, 'failed re-run must preserve Page 1 #sqlNext');
    assert.equal(exportBtn.disabled, true, 'dirty tab must stay non-reusable until SQL matches lastRanSql');

    editor.value = initialSQL;
    editor.dispatchEvent(new Event('input'));
    assert.equal(nextBtn.disabled, false);
    assert.equal(exportBtn.disabled, false);
    assert.equal(analyzeBtn.disabled, false);
    assert.equal(chartBtn.disabled, false);
    assert.equal(reuseWrap.hidden, false);

    // (b1) Click #sqlNext -> cancel via #sqlStop -> Page 1 #sqlNext and #sqlExport stay enabled
    holdNextPage = true;
    nextBtn.click();
    await new Promise((r) => setTimeout(r, 5));
    assert.equal(stopBtn.hidden, false);
    stopBtn.click();
    await new Promise((r) => setTimeout(r, 20));
    holdNextPage = false;
    assert.equal(nextBtn.disabled, false, 'cancelling page-turn must restore Page 1 #sqlNext');
    assert.equal(exportBtn.disabled, false, 'cancelling page-turn must restore Page 1 #sqlExport');

    // (b2) Click #sqlNext -> fails -> Page 1 #sqlNext and #sqlExport stay enabled
    failNextPage = true;
    nextBtn.click();
    await new Promise((r) => setTimeout(r, 20));
    failNextPage = false;
    assert.equal(nextBtn.disabled, false, 'failing page-turn must restore Page 1 #sqlNext');
    assert.equal(exportBtn.disabled, false, 'failing page-turn must restore Page 1 #sqlExport');

    panel.close();
  } finally {
    dom.restore();
  }
});

test('SQLPanel apply invalidates stale preview and reusable flags on sibling tabs when revision advances', async () => {
  const dom = installDom({ fromIndexHtml: true });
  try {
    let localRevision = '1';
    const localSource = () => ({
      book: 'book-edit',
      sheet: 'Ledger',
      columns: 2,
      sheets: ['Ledger'],
      document: { id: 'doc-1', binding: 'bind-1' },
      revision: localRevision,
    });

    const panel = new SQLPanel({
      api: async <T = unknown>(
        url: string,
        init?: { readonly body?: unknown },
      ): Promise<T> => {
        if (url === '/api/sheet/sql/views') {
          const viewsResp: unknown = { views: [] };
          return viewsResp as T;
        }
        const body = typeof init?.body === 'string' ? (JSON.parse(init.body) as Record<string, unknown>) : {};
        if (body.output === 'schema') {
          const schemaResp: unknown = {
            sheet: 'Ledger',
            header: 1,
            totalRows: 3,
            totalColumns: 2,
            sheets: [{ name: 'Ledger', rows: 3, columns: 2 }],
            columns: [{ position: 1, code: 'C1', name: 'id', type: 'number' }],
          };
          return schemaResp as T;
        }
        const sql = typeof body.sql === 'string' ? body.sql : '';
        if (sql.startsWith('UPDATE')) {
          const updateResp: unknown = {
            command: 'UPDATE',
            matched: 1,
            columns: ['_row', 'id'],
            rows: [{ number: 2, values: ['2', '99'] }],
            more: false,
            plan: { reads: [], operators: [], returned: 1 },
          };
          return updateResp as T;
        }
        const queryResp: unknown = {
          command: 'SELECT',
          columns: ['id'],
          rows: [{ number: 2, values: ['1'] }],
          more: false,
          plan: { reads: [], operators: [], returned: 1 },
        };
        return queryResp as T;
      },
      source: localSource,
      analyze: async () => undefined,
      apply: async () => {
        localRevision = '2';
        return true;
      },
      locate: () => undefined,
    });

    panel.openLocal();
    await new Promise((r) => setTimeout(r, 20));

    const exportBtn = document.getElementById('sqlExport');
    const newTabBtn = document.getElementById('sqlNewTab');
    const editor = document.getElementById('sqlInput');
    const runBtn = document.getElementById('sqlRun');
    const applyBtn = document.getElementById('sqlApply');
    assert.ok(exportBtn instanceof HTMLButtonElement);
    assert.ok(newTabBtn instanceof HTMLButtonElement);
    assert.ok(editor instanceof HTMLTextAreaElement);
    assert.ok(runBtn instanceof HTMLButtonElement);
    assert.ok(applyBtn instanceof HTMLButtonElement);
    assert.equal(exportBtn.disabled, false, 'Tab 1 SELECT starts reusable at rev 1');

    newTabBtn.click();
    editor.value = 'UPDATE sheet SET id = 99 WHERE _row = 2';
    editor.dispatchEvent(new Event('input'));
    runBtn.click();
    await new Promise((r) => setTimeout(r, 20));
    assert.equal(applyBtn.hidden, false, 'Tab 2 UPDATE preview enables #sqlApply');

    applyBtn.click();
    await new Promise((r) => setTimeout(r, 20));
    assert.equal(applyBtn.hidden, true);

    const tabEls = document.querySelectorAll('#sqlTabList .sql-tab');
    assert.equal(tabEls.length, 2);
    tabEls[0]?.dispatchEvent(new Event('click', { bubbles: true }));
    assert.equal(exportBtn.disabled, true, 'Tab 1 result from rev 1 must not stay reusable at rev 2');

    panel.close();
  } finally {
    dom.restore();
  }
});
