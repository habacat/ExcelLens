// Shared exact arithmetic for typed results and analysis displays.
export const MAX_EXACT_TEXT = 8192;
const MAX_EXPONENT = 4096;

export interface ExactRational {
  readonly n: bigint;
  readonly d: bigint;
  readonly negative: boolean;
}

/**
 * Parses an exact finite decimal, scientific notation, or integer rational
 * (`p/q`) into an arbitrary-precision BigInt rational without passing through
 * IEEE 754 floating point. Zero is normalized to `{ n: 0n, d: 1n, negative: false }`.
 */
export function parseExactRational(raw: string): ExactRational | null {
  const trimmed = raw.trim();
  if (!trimmed || trimmed.length > MAX_EXACT_TEXT) return null;
  let n: bigint;
  let d: bigint;
  if (trimmed.includes('/')) {
    const parts = trimmed.split('/');
    const numStr = parts[0];
    const denStr = parts[1];
    if (
      parts.length !== 2 ||
      numStr === undefined ||
      denStr === undefined ||
      !/^[+-]?\d+$/.test(numStr) ||
      !/^[+-]?\d+$/.test(denStr)
    ) {
      return null;
    }
    n = BigInt(numStr);
    d = BigInt(denStr);
    if (d === 0n) return null;
    if (d < 0n) {
      n = -n;
      d = -d;
    }
  } else {
    const match = /^([+-]?)(?:(\d+)(?:\.(\d*))?|\.(\d+))(?:[eE]([+-]?\d+))?$/.exec(trimmed);
    if (!match) return null;
    const fraction = match[3] ?? match[4] ?? '';
    const exponent = Number(match[5] || 0) - fraction.length;
    if (!Number.isSafeInteger(exponent) || Math.abs(exponent) > MAX_EXPONENT) return null;
    n = BigInt((match[1] ?? '') + (match[2] ?? '0') + fraction);
    d = 1n;
    if (exponent >= 0) {
      n *= 10n ** BigInt(exponent);
    } else {
      d = 10n ** BigInt(-exponent);
    }
  }
  if (n === 0n) {
    return { n: 0n, d: 1n, negative: false };
  }
  const negative = n < 0n;
  if (negative) n = -n;
  return { n, d, negative };
}

/** Exact sign-aware ordering of two arbitrary-precision rationals (-1 | 0 | 1). */
export function compareExactRationals(a: ExactRational, b: ExactRational): -1 | 0 | 1 {
  const aSign = a.n === 0n ? 0 : a.negative ? -1 : 1;
  const bSign = b.n === 0n ? 0 : b.negative ? -1 : 1;
  if (aSign !== bSign) return aSign < bSign ? -1 : 1;
  if (aSign === 0) return 0;
  const lhs = a.n * b.d;
  const rhs = b.n * a.d;
  if (lhs === rhs) return 0;
  const mag = lhs < rhs ? -1 : 1;
  return aSign > 0 ? mag : (mag === 1 ? -1 : 1);
}
