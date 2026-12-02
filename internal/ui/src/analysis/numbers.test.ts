import { test } from 'node:test';
import assert from 'node:assert/strict';
import {
  DEFAULT_ANALYSIS_NUMBER_OPTIONS,
  compareExactRationals,
  formatAnalysisNumber,
  getAnalysisNumberOptions,
  matchesExactThreshold,
  parseExactCellValue,
  parseExactRational,
  parseExactThreshold,
  setAnalysisNumberOptions,
  type ExactCompareOp,
  type FormattableAnalysisCell,
} from './numbers.ts';

const cell = (exact: string, display: string = exact): FormattableAnalysisCell => ({
  exact,
  display,
});

test('derived ratios and cumulative cells reuse display preferences without formatting the original aggregate', () => {
  setAnalysisNumberOptions(DEFAULT_ANALYSIS_NUMBER_OPTIONS);
  try {
    const ratio: FormattableAnalysisCell = {
      exact: '9007199254740993.31',
      display: '9007199254740993.31',
      comparison: {
        mode: 'percent_grand',
        exact: '1/3',
        display: '33.333%',
        percent: true,
      },
    };
    const before = JSON.stringify(ratio);
    assert.equal(formatAnalysisNumber(ratio), '33.333%');
    assert.equal(
      formatAnalysisNumber(ratio, {
        ...DEFAULT_ANALYSIS_NUMBER_OPTIONS,
        scientific: false,
        groupThousands: false,
      }),
      '33.333%',
    );
    assert.equal(JSON.stringify(ratio), before);

    assert.equal(
      formatAnalysisNumber({
        exact: '5',
        display: '5',
        comparison: {
          mode: 'running_total',
          exact: '1234567.89',
          display: '1234567.89',
          percent: false,
        },
      }),
      '1,234,567.89',
    );
    assert.equal(
      formatAnalysisNumber({
        comparison: {
          mode: 'percent_grand',
          exact: '100000000000',
          display: '10000000000000.00%',
          percent: true,
        },
      }),
      '1.00e+13%',
    );
    for (const display of ['分母为0', '无有效值', '分母无有效值']) {
      assert.equal(
        formatAnalysisNumber({
          exact: '0',
          display: '0.00',
          comparison: {
            mode: 'percent_grand',
            exact: '',
            display,
            percent: true,
            status: 'unavailable',
          },
        }),
        display,
      );
    }
  } finally {
    setAnalysisNumberOptions(DEFAULT_ANALYSIS_NUMBER_OPTIONS);
  }
});

test('thousands grouping preserves decimal digits beyond floating point precision and changes only the display', () => {
  setAnalysisNumberOptions(DEFAULT_ANALYSIS_NUMBER_OPTIONS);
  try {
    const options = { ...DEFAULT_ANALYSIS_NUMBER_OPTIONS, scientific: false };
    const cases: readonly (readonly [string, string])[] = [
      ['9007199254741015.11', '9,007,199,254,741,015.11'],
      ['-1234567.00', '-1,234,567.00'],
      ['+1234.5000', '+1,234.5000'],
      ['123.00', '123.00'],
      ['0.00', '0.00'],
    ];
    for (const [input, expected] of cases) {
      const value = Object.freeze(cell(input));
      assert.equal(formatAnalysisNumber(value, options), expected);
      assert.equal(value.exact, input);
      assert.equal(value.display, input);
    }
  } finally {
    setAnalysisNumberOptions(DEFAULT_ANALYSIS_NUMBER_OPTIONS);
  }
});

test('default scientific notation rounds once from exact decimals, including negatives and carry to the next exponent', () => {
  setAnalysisNumberOptions(DEFAULT_ANALYSIS_NUMBER_OPTIONS);
  try {
    const cases: readonly (readonly [string, string, string])[] = [
      ['9007199254741015.11', '9007199254741015.11', '9.01e+15'],
      ['1286742750677287.87', '1286742750677287.87', '1.29e+15'],
      ['1004999999999.999', '1005000000000.00', '1.00e+12'],
      ['1005000000000', '1005000000000.00', '1.01e+12'],
      ['-9995000000000', '-9995000000000.00', '-1.00e+13'],
      ['1.2345e+80', `1${'0'.repeat(80)}`, '1.23e+80'],
      ['999999999999.999', '1000000000000.00', '1,000,000,000,000.00'],
      ['1000000000000', '1000000000000.00', '1.00e+12'],
    ];
    for (const [exact, display, expected] of cases) {
      assert.equal(formatAnalysisNumber(cell(exact, display)), expected, exact);
    }
  } finally {
    setAnalysisNumberOptions(DEFAULT_ANALYSIS_NUMBER_OPTIONS);
  }
});

test('rational averages use exact integer arithmetic even with large numerator and denominator', () => {
  setAnalysisNumberOptions(DEFAULT_ANALYSIS_NUMBER_OPTIONS);
  try {
    const cases: readonly (readonly [string, string, string])[] = [
      ['201000000000000/200', '1005000000000.00', '1.01e+12'],
      ['200999999999999/200', '1005000000000.00', '1.00e+12'],
      ['-1000000000000000/-3', '333333333333333.33', '3.33e+14'],
      ['-1000000000000000/3', '-333333333333333.33', '-3.33e+14'],
      [`1${'0'.repeat(450)}/3${'0'.repeat(434)}`, '3333333333333333.33', '3.33e+15'],
      ['109/30', '3.63', '3.63'],
    ];
    for (const [exact, display, expected] of cases) {
      assert.equal(formatAnalysisNumber(cell(exact, display)), expected, exact);
    }
  } finally {
    setAnalysisNumberOptions(DEFAULT_ANALYSIS_NUMBER_OPTIONS);
  }
});

test('independent settings and threshold apply without rewriting cells; malformed and missing values stay truthful', () => {
  setAnalysisNumberOptions(DEFAULT_ANALYSIS_NUMBER_OPTIONS);
  try {
    const large = cell('9007199254741015.11');
    const normal = cell('1234567.89');
    setAnalysisNumberOptions({ ...DEFAULT_ANALYSIS_NUMBER_OPTIONS, groupThousands: false });
    assert.equal(formatAnalysisNumber(large), '9.01e+15');
    assert.equal(formatAnalysisNumber(normal), '1234567.89');

    setAnalysisNumberOptions({ ...DEFAULT_ANALYSIS_NUMBER_OPTIONS, scientific: false });
    assert.equal(formatAnalysisNumber(large), '9,007,199,254,741,015.11');

    setAnalysisNumberOptions({ groupThousands: false, scientific: false, scientificExponent: 9 });
    assert.equal(formatAnalysisNumber(large), large.display);

    for (const exponent of [9, 12, 15] as const) {
      const settings = { ...DEFAULT_ANALYSIS_NUMBER_OPTIONS, scientificExponent: exponent };
      assert.equal(
        formatAnalysisNumber(cell(`1e${exponent}`, `1${'0'.repeat(exponent)}.00`), settings),
        `1.00e+${exponent}`,
      );
      assert.ok(
        !formatAnalysisNumber(
          cell(`9e${exponent - 1}`, `9${'0'.repeat(exponent - 1)}.00`),
          settings,
        ).includes('e+'),
      );
    }

    for (const value of [null, {}, cell('', '')]) {
      assert.equal(formatAnalysisNumber(value), '—');
    }
    for (const exact of ['NaN', 'Infinity', '1/0', '1/2/3', '1e99999', `1${'0'.repeat(9000)}`]) {
      assert.equal(formatAnalysisNumber(cell(exact, '无法计算')), '无法计算');
    }
    assert.equal(formatAnalysisNumber(cell('', '#VALUE!')), '#VALUE!');
    assert.throws(() => setAnalysisNumberOptions({ scientific: true }));
    assert.equal(getAnalysisNumberOptions().groupThousands, false);

    const copy = { ...getAnalysisNumberOptions() };
    const mutableCopy: { groupThousands: boolean } = copy;
    mutableCopy.groupThousands = true;
    assert.equal(getAnalysisNumberOptions().groupThousands, false);
  } finally {
    setAnalysisNumberOptions(DEFAULT_ANALYSIS_NUMBER_OPTIONS);
  }
});

test('exact threshold parsing and comparison cover huge integers, high-precision decimals, rationals, percentages, equality boundaries, and order invariants', () => {
  const evalOps = (
    c: FormattableAnalysisCell,
    thresholdRaw: string,
  ): Record<ExactCompareOp, boolean> => {
    const t = parseExactThreshold(thresholdRaw);
    assert.ok(t !== null, `expected valid threshold: ${thresholdRaw}`);
    return {
      gt: matchesExactThreshold(c, 'gt', t),
      gte: matchesExactThreshold(c, 'gte', t),
      lt: matchesExactThreshold(c, 'lt', t),
      lte: matchesExactThreshold(c, 'lte', t),
    };
  };

  // 1. Super-long integers beyond IEEE 754 float64 2^53 precision and beyond float64 1e308 range.
  assert.deepEqual(evalOps(cell('9007199254740993'), '9007199254740992'), {
    gt: true,
    gte: true,
    lt: false,
    lte: false,
  });
  assert.deepEqual(evalOps(cell('9007199254740993'), '9007199254740993'), {
    gt: false,
    gte: true,
    lt: false,
    lte: true,
  });
  assert.deepEqual(evalOps(cell('-9007199254740993'), '-9007199254740992'), {
    gt: false,
    gte: false,
    lt: true,
    lte: true,
  });
  const hugeA = `1${'0'.repeat(399)}1`;
  const hugeB = `1${'0'.repeat(400)}`;
  assert.deepEqual(evalOps(cell(hugeA, '1.00e+400'), hugeB), {
    gt: true,
    gte: true,
    lt: false,
    lte: false,
  });
  assert.deepEqual(evalOps(cell(hugeB, '1.00e+400'), '1e400'), {
    gt: false,
    gte: true,
    lt: false,
    lte: true,
  });

  // 2. High-precision decimals where float64 collapses distinct values.
  assert.deepEqual(evalOps(cell('0.10000000000000000001', '0.10'), '0.1'), {
    gt: true,
    gte: true,
    lt: false,
    lte: false,
  });
  assert.deepEqual(evalOps(cell('12345678901234567.8901', '1.23e+16'), '12345678901234567.8901'), {
    gt: false,
    gte: true,
    lt: false,
    lte: true,
  });
  assert.deepEqual(evalOps(cell('1e-350', '0.00'), '0'), {
    gt: true,
    gte: true,
    lt: false,
    lte: false,
  });

  // 3. Exact rationals vs decimals and equivalent/negative fractions.
  assert.deepEqual(evalOps(cell('1/3', '0.33'), '0.3333333333333333'), {
    gt: true,
    gte: true,
    lt: false,
    lte: false,
  });
  assert.deepEqual(evalOps(cell('1/3', '0.33'), '0.3333333333333334'), {
    gt: false,
    gte: false,
    lt: true,
    lte: true,
  });
  assert.deepEqual(evalOps(cell('1/3', '0.33'), '2/6'), {
    gt: false,
    gte: true,
    lt: false,
    lte: true,
  });
  assert.deepEqual(evalOps(cell('-1/3', '-0.33'), '-0.3333333333333333'), {
    gt: false,
    gte: false,
    lt: true,
    lte: true,
  });
  assert.deepEqual(evalOps(cell('1/-3', '-0.33'), '-1/3'), {
    gt: false,
    gte: true,
    lt: false,
    lte: true,
  });
  assert.deepEqual(
    evalOps(cell('10000000000000000001/3', '3.33e+18'), '3333333333333333333.6666666666666667'),
    {
      gt: false,
      gte: false,
      lt: true,
      lte: true,
    },
  );

  // 4. Percentages (ratio storage 1 = 100%) against both % and decimal/rational thresholds.
  const pctQuarter: FormattableAnalysisCell = {
    exact: '50',
    display: '50',
    comparison: { mode: 'percent_grand', exact: '1/4', display: '25.00%', percent: true },
  };
  const pctThird: FormattableAnalysisCell = {
    exact: '100',
    display: '100',
    comparison: { mode: 'percent_grand', exact: '1/3', display: '33.33%', percent: true },
  };
  const pctNeg: FormattableAnalysisCell = {
    exact: '-25',
    display: '-25',
    comparison: { mode: 'yoy_pct', exact: '-0.125', display: '-12.50%', percent: true },
  };
  assert.deepEqual(evalOps(pctQuarter, '25%'), { gt: false, gte: true, lt: false, lte: true });
  assert.deepEqual(evalOps(pctQuarter, '0.25'), { gt: false, gte: true, lt: false, lte: true });
  assert.deepEqual(evalOps(pctQuarter, '25.00000000000000000001%'), {
    gt: false,
    gte: false,
    lt: true,
    lte: true,
  });
  assert.deepEqual(evalOps(pctThird, '33.33%'), { gt: true, gte: true, lt: false, lte: false });
  assert.deepEqual(evalOps(pctThird, '33.34%'), { gt: false, gte: false, lt: true, lte: true });
  assert.deepEqual(evalOps(pctThird, '100/3%'), { gt: false, gte: true, lt: false, lte: true });
  assert.deepEqual(evalOps(pctNeg, '-12.5%'), { gt: false, gte: true, lt: false, lte: true });

  // 5. Signed zero equality boundaries.
  for (const zeroThreshold of ['0', '-0', '+0.0', '0%', '-0%', '-0/5']) {
    assert.deepEqual(evalOps(cell('-0', '0'), zeroThreshold), {
      gt: false,
      gte: true,
      lt: false,
      lte: true,
    });
  }

  // 6. Status-flagged, blank, display-only, and malformed inputs never match.
  const unavailableCells: readonly FormattableAnalysisCell[] = [
    { exact: '', display: '200' }, // rounded display must never substitute for missing exact
    {
      exact: '100',
      display: '100',
      comparison: { mode: 'percent_grand', exact: '', display: '分母为0', status: 'zero_denominator', percent: true },
    },
    {
      exact: '100',
      display: '100',
      comparison: { mode: 'rank', exact: '', display: '—', status: 'not_applicable' },
    },
    {
      exact: '100',
      display: '100',
      comparison: { mode: 'yoy_pct', exact: '', display: '无同期', status: 'no_previous', percent: true },
    },
  ];
  const zero = parseExactThreshold('0');
  for (const badCell of unavailableCells) {
    assert.equal(parseExactCellValue(badCell), null);
    for (const op of ['gt', 'gte', 'lt', 'lte'] as const) {
      assert.equal(matchesExactThreshold(badCell, op, zero), false);
    }
  }
  for (const invalid of ['', '   ', '%', '25%%', '1/0', '1/0%', 'abc', 'NaN', 'Infinity', '1e99999']) {
    assert.equal(parseExactThreshold(invalid), null, invalid);
  }

  // 7. Strict total-order mathematical invariants (reflexivity, antisymmetry, transitivity).
  const ordered = [
    '-1e400',
    '-9007199254740993',
    '-9007199254740992',
    '-1/3',
    '-0.3333333333333333',
    '-12.5%',
    '0',
    '1e-350',
    '0.1',
    '0.10000000000000000001',
    '25%',
    '33.33%',
    '1/3',
    '33.34%',
    '9007199254740992',
    '9007199254740993',
    '1e400',
  ].map((s) => {
    const r = parseExactThreshold(s);
    assert.ok(r !== null, s);
    return r;
  });
  for (let i = 0; i < ordered.length; i++) {
    const a = ordered[i];
    assert.ok(a !== undefined);
    assert.equal(compareExactRationals(a, a), 0);
    for (let j = i + 1; j < ordered.length; j++) {
      const b = ordered[j];
      assert.ok(b !== undefined);
      assert.equal(compareExactRationals(a, b), -1);
      assert.equal(compareExactRationals(b, a), 1);
    }
  }
  assert.equal(parseExactRational(' 42 ')?.n, 42n);
});
