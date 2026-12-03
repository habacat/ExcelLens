/**
 * Presentation of aggregate cells only. Never infer numeric source types or
 * convert exact amounts to binary floating point, including for rounding.
 */
import { compareExactRationals, MAX_EXACT_TEXT, parseExactRational, type ExactRational } from '../core/exact-rational.ts';
export { compareExactRationals, parseExactRational, type ExactRational } from '../core/exact-rational.ts';
import { t as localize } from '../core/i18n.ts';
import type {
  AnalysisCell,
  AnalysisDisplayOptions,
  ComparedValue,
} from '../contracts/analysis.ts';

export interface FormattableAnalysisCell {
  readonly display?: string;
  readonly exact?: string;
  readonly status?: string;
  readonly percent?: boolean;
  readonly comparison?: ComparedValue;
}

export const DEFAULT_ANALYSIS_NUMBER_OPTIONS: Readonly<AnalysisDisplayOptions> = Object.freeze({
  groupThousands: true,
  scientific: true,
  scientificExponent: 12,
});

let currentOptions: AnalysisDisplayOptions = { ...DEFAULT_ANALYSIS_NUMBER_OPTIONS };

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

export function isValidAnalysisNumberOptions(value: unknown): value is AnalysisDisplayOptions {
  if (!isRecord(value)) return false;
  return (
    typeof value.groupThousands === 'boolean' &&
    typeof value.scientific === 'boolean' &&
    (value.scientificExponent === 9 ||
      value.scientificExponent === 12 ||
      value.scientificExponent === 15)
  );
}

export type ExactCompareOp = 'gt' | 'gte' | 'lt' | 'lte';

/**
 * Parses a user-supplied threshold value into an exact rational. Supports
 * arbitrarily long integers, high-precision decimals, scientific notation,
 * exact rationals (`p/q`), and percentage literals (`25%`, `-12.5%`, `100/3%`),
 * converting percentages strictly to ratio form (`1 = 100%`).
 */
export function parseExactThreshold(raw: string): ExactRational | null {
  const trimmed = raw.trim();
  if (!trimmed || trimmed.length > MAX_EXACT_TEXT) return null;
  if (trimmed.endsWith('%')) {
    const body = trimmed.slice(0, -1).trim();
    if (!body || body.endsWith('%')) return null;
    const parsed = parseExactRational(body);
    if (!parsed) return null;
    if (parsed.n === 0n) return { n: 0n, d: 1n, negative: false };
    return { n: parsed.n, d: parsed.d * 100n, negative: parsed.negative };
  }
  return parseExactRational(trimmed);
}

/**
 * Extracts the exact numeric value of an analysis cell (preferring the active
 * comparison value when present). Never falls back to rounded display text,
 * and returns null for empty or status-flagged cells (`zero_denominator`,
 * `not_applicable`, `no_previous`, `empty`, etc.).
 */
export function parseExactCellValue(
  cell?: AnalysisCell | ComparedValue | FormattableAnalysisCell | null,
): ExactRational | null {
  if (!cell) return null;
  const target: FormattableAnalysisCell | ComparedValue =
    'comparison' in cell && cell.comparison ? cell.comparison : cell;
  if ('status' in target && target.status) return null;
  const raw = (target.exact ?? '').trim();
  if (!raw) return null;
  return parseExactRational(raw);
}

export function matchesExactThreshold(
  cell: AnalysisCell | ComparedValue | FormattableAnalysisCell | null | undefined,
  op: ExactCompareOp,
  threshold: ExactRational | null,
): boolean {
  if (!threshold) return false;
  const value = parseExactCellValue(cell);
  if (!value) return false;
  const cmp = compareExactRationals(value, threshold);
  if (op === 'gt') return cmp > 0;
  if (op === 'gte') return cmp >= 0;
  if (op === 'lt') return cmp < 0;
  return cmp <= 0;
}

function formatScientific(raw: string, threshold: number, multiplier = 1n): string | null {
  const ratio = parseExactRational(raw);
  if (!ratio || ratio.n === 0n) return null;
  const { d, negative } = ratio;
  const n = ratio.n * multiplier;
  let exponent = n.toString().length - d.toString().length;
  if (exponent < threshold) return null;
  // Digit lengths give an upper bound of at most one power of ten.
  if (n < d * 10n ** BigInt(exponent)) exponent--;
  if (exponent < threshold) return null;
  // Three significant digits, rounded once from the exact rational value.
  const denominator = d * 10n ** BigInt(exponent - 2);
  let rounded = n / denominator;
  if ((n % denominator) * 2n >= denominator) rounded++;
  if (rounded >= 1000n) {
    rounded /= 10n;
    exponent++;
  }
  const digits = rounded.toString().padStart(3, '0');
  const firstDigit = digits[0] ?? '0';
  return `${negative ? '-' : ''}${firstDigit}.${digits.slice(1)}e+${exponent}`;
}

function groupDigits(display: string): string {
  const match = /^([+-]?)(\d+)(\.\d+)?$/.exec(display);
  const sign = match?.[1];
  const digits = match?.[2];
  if (sign === undefined || !digits || digits.length < 4) return display;
  const first = digits.length % 3 || 3;
  const rest = digits.slice(first).match(/\d{3}/g) ?? [];
  return `${sign}${[digits.slice(0, first), ...rest].join(',')}${match[3] ?? ''}`;
}

export function formatAnalysisNumber(
  cell: AnalysisCell | ComparedValue | FormattableAnalysisCell | null | undefined,
  settings: AnalysisDisplayOptions = currentOptions,
): string {
  const target: FormattableAnalysisCell | ComparedValue | null | undefined =
    cell && 'comparison' in cell && cell.comparison ? cell.comparison : cell;
  const display = target?.display ?? '';
  if (!display) return '—';
  const status = target && 'status' in target ? target.status : undefined;
  if (status) return display;
  const percent = target && 'percent' in target && target.percent === true;
  const suffix = percent ? '%' : '';
  const plain = percent && display.endsWith('%') ? display.slice(0, -1) : display;
  const activeSettings = isValidAnalysisNumberOptions(settings)
    ? settings
    : DEFAULT_ANALYSIS_NUMBER_OPTIONS;
  if (activeSettings.scientific) {
    const exactSource = target?.exact ?? plain;
    const value = formatScientific(
      exactSource,
      activeSettings.scientificExponent,
      percent ? 100n : 1n,
    );
    if (value !== null) return value + suffix;
  }
  return (activeSettings.groupThousands && plain.length <= MAX_EXACT_TEXT ? groupDigits(plain) : plain) + suffix;
}

export function getAnalysisNumberOptions(): AnalysisDisplayOptions {
  return { ...currentOptions };
}

export function setAnalysisNumberOptions(value: unknown): void {
  if (!isValidAnalysisNumberOptions(value)) {
    throw new Error(localize('ui.numbers.analysisDisplaySettingsInvalid'));
  }
  currentOptions = { ...value };
}

export const AnalysisNumbers = Object.freeze({
  defaults: DEFAULT_ANALYSIS_NUMBER_OPTIONS,
  valid: isValidAnalysisNumberOptions,
  format: formatAnalysisNumber,
  get: getAnalysisNumberOptions,
  set: setAnalysisNumberOptions,
});
