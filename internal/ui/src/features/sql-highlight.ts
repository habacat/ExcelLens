/**
 * SQL lexer, safe DOM syntax highlighter, identifier quoting helpers,
 * and table/alias extractor for the ExcelLens SQL Workbench.
 */

export type SQLTokenKind =
  | 'keyword'
  | 'function'
  | 'identifier'
  | 'quoted'
  | 'string'
  | 'number'
  | 'operator'
  | 'comment'
  | 'punctuation'
  | 'param'
  | 'whitespace';

export interface SQLToken {
  readonly kind: SQLTokenKind;
  readonly value: string;
  readonly start: number;
  readonly end: number;
}

export interface SQLTableRef {
  readonly table: string;
  readonly alias: string;
  readonly position: number;
}

export const SQL_KEYWORDS: readonly string[] = [
  'ALL',
  'ALTER',
  'AND',
  'AS',
  'ASC',
  'BETWEEN',
  'BY',
  'CASE',
  'CAST',
  'CHECK',
  'COLUMNS',
  'CREATE',
  'CROSS',
  'DEFAULT',
  'DELETE',
  'DESC',
  'DESCRIBE',
  'DISTINCT',
  'DROP',
  'ELSE',
  'END',
  'ESCAPE',
  'EXCEPT',
  'EXISTS',
  'EXPLAIN',
  'FALSE',
  'FETCH',
  'FIRST',
  'FOREIGN',
  'FROM',
  'FULL',
  'GROUP',
  'HAVING',
  'ILIKE',
  'IN',
  'INDEX',
  'INNER',
  'INSERT',
  'INTERSECT',
  'INTO',
  'IS',
  'JOIN',
  'KEY',
  'LAST',
  'LEFT',
  'LIKE',
  'LIMIT',
  'NEXT',
  'NOT',
  'NULL',
  'NULLS',
  'OFFSET',
  'ON',
  'ONLY',
  'OR',
  'ORDER',
  'OUTER',
  'OVER',
  'PARTITION',
  'PRIMARY',
  'RECURSIVE',
  'REFERENCES',
  'RIGHT',
  'ROWS',
  'SELECT',
  'SET',
  'SHOW',
  'TABLE',
  'TABLES',
  'THEN',
  'TOP',
  'TRUE',
  'UNION',
  'UNIQUE',
  'UPDATE',
  'USING',
  'VALUES',
  'VIEW',
  'WHEN',
  'WHERE',
  'WINDOW',
  'WITH',
];

export const SQL_FUNCTIONS: readonly string[] = [
  'ABS',
  'AVG',
  'CAST',
  'CEIL',
  'CEILING',
  'CHAR_LENGTH',
  'COALESCE',
  'CONCAT',
  'CONCAT_WS',
  'CONVERT',
  'COUNT',
  'CURRENT_DATE',
  'CURRENT_TIMESTAMP',
  'DATE',
  'DATETIME',
  'DAY',
  'DENSE_RANK',
  'EXTRACT',
  'FIRST_VALUE',
  'FLOOR',
  'GROUP_CONCAT',
  'IFNULL',
  'IIF',
  'INSTR',
  'LAG',
  'LAST_VALUE',
  'LEAD',
  'LEFT',
  'LEN',
  'LENGTH',
  'LOWER',
  'LTRIM',
  'MAX',
  'MIN',
  'MOD',
  'MONTH',
  'NOW',
  'NULLIF',
  'POWER',
  'RANK',
  'REPLACE',
  'RIGHT',
  'ROUND',
  'ROW_NUMBER',
  'RTRIM',
  'SPLIT_PART',
  'SQRT',
  'STRFTIME',
  'STRING_AGG',
  'SUBSTR',
  'SUBSTRING',
  'SUM',
  'TIME',
  'TRIM',
  'TYPEOF',
  'UPPER',
  'YEAR',
];

const KEYWORD_SET = new Set<string>(SQL_KEYWORDS);
const FUNCTION_SET = new Set<string>(SQL_FUNCTIONS);
const NON_FUNCTION_KEYWORDS = new Set<string>([
  'ALL',
  'AND',
  'AS',
  'BETWEEN',
  'CASE',
  'DISTINCT',
  'ELSE',
  'EXCEPT',
  'EXISTS',
  'FROM',
  'GROUP',
  'HAVING',
  'IN',
  'INTERSECT',
  'INTO',
  'IS',
  'JOIN',
  'LIKE',
  'NOT',
  'ON',
  'OR',
  'ORDER',
  'SELECT',
  'SET',
  'THEN',
  'UNION',
  'USING',
  'VALUES',
  'WHEN',
  'WHERE',
  'WITH',
]);

const ALIAS_STOP_KEYWORDS = new Set<string>([
  'CROSS',
  'EXCEPT',
  'FETCH',
  'FROM',
  'FULL',
  'GROUP',
  'HAVING',
  'INNER',
  'INTERSECT',
  'JOIN',
  'LEFT',
  'LIMIT',
  'OFFSET',
  'ON',
  'ORDER',
  'OUTER',
  'RIGHT',
  'SELECT',
  'SET',
  'UNION',
  'USING',
  'VALUES',
  'WHERE',
  'WINDOW',
]);

const SIMPLE_IDENT_RE = /^[A-Za-z_][A-Za-z0-9_]*$/;

export function quoteAlways(name: string): string {
  return `"${name.replaceAll('"', '""')}"`;
}

export function quoteIdentifier(name: string): string {
  if (!name) return '""';
  if (SIMPLE_IDENT_RE.test(name) && !KEYWORD_SET.has(name.toUpperCase())) {
    return name;
  }
  return quoteAlways(name);
}

export function unquoteIdentifier(raw: string): string {
  if (raw.length >= 2) {
    const first = raw[0];
    const last = raw[raw.length - 1];
    if (first === '"' && last === '"') {
      return raw.slice(1, -1).replaceAll('""', '"');
    }
    if (first === '`' && last === '`') {
      return raw.slice(1, -1).replaceAll('``', '`');
    }
    if (first === '[' && last === ']') {
      return raw.slice(1, -1).replaceAll(']]', ']');
    }
  }
  return raw;
}

function isDigit(code: number): boolean {
  return code >= 48 && code <= 57;
}

function isWhitespace(ch: string): boolean {
  return ch === ' ' || ch === '\t' || ch === '\n' || ch === '\r' || ch === '\f';
}

function isWordStart(ch: string): boolean {
  const code = ch.charCodeAt(0);
  if ((code >= 65 && code <= 90) || (code >= 97 && code <= 122) || code === 95 || code === 36) {
    return true;
  }
  if (code < 0x80) return false;
  if (code >= 0x2000 && code <= 0x206f) return false;
  if (code >= 0x3000 && code <= 0x303f) return false;
  if (
    (code >= 0xff00 && code <= 0xff0f) ||
    (code >= 0xff1a && code <= 0xff20) ||
    (code >= 0xff3b && code <= 0xff40) ||
    (code >= 0xff5b && code <= 0xff65) ||
    (code >= 0xffe0 && code <= 0xffef)
  ) {
    return false;
  }
  return true;
}

function isWordContinue(ch: string): boolean {
  const code = ch.charCodeAt(0);
  if (isDigit(code)) return true;
  return isWordStart(ch);
}

function nextNonSpaceChar(sql: string, from: number): string {
  let i = from;
  while (i < sql.length) {
    const ch = sql[i] ?? '';
    if (!isWhitespace(ch)) return ch;
    i++;
  }
  return '';
}

const MAX_MEMOIZE_SQL_CHARS = 65536;

let lastTokenizeInput: string | null = null;
let lastTokenizeResult: readonly SQLToken[] = [];

export function clearTokenizeCache(): void {
  lastTokenizeInput = null;
  lastTokenizeResult = [];
}

export function tokenizeSQL(sql: string): readonly SQLToken[] {
  if (sql.length <= MAX_MEMOIZE_SQL_CHARS && sql === lastTokenizeInput) {
    return lastTokenizeResult;
  }

  const tokens: SQLToken[] = [];
  const len = sql.length;
  let i = 0;

  while (i < len) {
    const ch = sql[i] ?? '';
    const next = i + 1 < len ? (sql[i + 1] ?? '') : '';

    // Whitespace
    if (isWhitespace(ch)) {
      const start = i;
      i++;
      while (i < len && isWhitespace(sql[i] ?? '')) i++;
      tokens.push({ kind: 'whitespace', value: sql.slice(start, i), start, end: i });
      continue;
    }

    // Line comment: -- ...
    if (ch === '-' && next === '-') {
      const start = i;
      i += 2;
      while (i < len && sql[i] !== '\n') i++;
      tokens.push({ kind: 'comment', value: sql.slice(start, i), start, end: i });
      continue;
    }

    // Block comment: /* ... */
    if (ch === '/' && next === '*') {
      const start = i;
      i += 2;
      while (i < len) {
        if (sql[i] === '*' && sql[i + 1] === '/') {
          i += 2;
          break;
        }
        i++;
      }
      tokens.push({ kind: 'comment', value: sql.slice(start, i), start, end: i });
      continue;
    }

    // Single-quoted string literal
    if (ch === "'") {
      const start = i;
      i++;
      while (i < len) {
        if (sql[i] === "'") {
          if (sql[i + 1] === "'") {
            i += 2;
            continue;
          }
          i++;
          break;
        }
        i++;
      }
      tokens.push({ kind: 'string', value: sql.slice(start, i), start, end: i });
      continue;
    }

    // Quoted identifiers: "...", `...`, [...]
    if (ch === '"' || ch === '`' || ch === '[') {
      const close = ch === '[' ? ']' : ch;
      const start = i;
      i++;
      while (i < len) {
        if (sql[i] === close) {
          if (sql[i + 1] === close) {
            i += 2;
            continue;
          }
          i++;
          break;
        }
        i++;
      }
      tokens.push({ kind: 'quoted', value: sql.slice(start, i), start, end: i });
      continue;
    }

    // Numeric literal
    const code = ch.charCodeAt(0);
    if (isDigit(code) || (ch === '.' && next !== '' && isDigit(next.charCodeAt(0)))) {
      const start = i;
      let hasDot = ch === '.';
      i++;
      while (i < len) {
        const cur = sql[i] ?? '';
        const curCode = cur.charCodeAt(0);
        if (isDigit(curCode)) {
          i++;
        } else if (cur === '.' && !hasDot) {
          hasDot = true;
          i++;
        } else if ((cur === 'e' || cur === 'E') && i > start) {
          const signOrDigit = sql[i + 1] ?? '';
          if (
            (signOrDigit !== '' && isDigit(signOrDigit.charCodeAt(0))) ||
            ((signOrDigit === '+' || signOrDigit === '-') &&
              i + 2 < len &&
              isDigit((sql[i + 2] ?? '').charCodeAt(0)))
          ) {
            i += signOrDigit === '+' || signOrDigit === '-' ? 2 : 1;
            while (i < len && isDigit((sql[i] ?? '').charCodeAt(0))) i++;
          }
          break;
        } else {
          break;
        }
      }
      tokens.push({ kind: 'number', value: sql.slice(start, i), start, end: i });
      continue;
    }

    // Word (keyword, function, special virtual column, or identifier)
    if (isWordStart(ch)) {
      const start = i;
      i++;
      while (i < len && isWordContinue(sql[i] ?? '')) i++;
      const value = sql.slice(start, i);
      const upper = value.toUpperCase();
      let kind: SQLTokenKind = 'identifier';
      if (upper === '_ROW') {
        kind = 'param';
      } else if (
        FUNCTION_SET.has(upper) &&
        !NON_FUNCTION_KEYWORDS.has(upper) &&
        nextNonSpaceChar(sql, i) === '('
      ) {
        kind = 'function';
      } else if (KEYWORD_SET.has(upper)) {
        kind = 'keyword';
      }
      tokens.push({ kind, value, start, end: i });
      continue;
    }

    // Multi-char operators
    const pair = ch + next;
    if (
      pair === '<>' ||
      pair === '!=' ||
      pair === '<=' ||
      pair === '>=' ||
      pair === '||' ||
      pair === '::' ||
      pair === '->'
    ) {
      const triple = pair === '->' && sql[i + 2] === '>' ? '->>' : '';
      if (triple) {
        tokens.push({ kind: 'operator', value: triple, start: i, end: i + 3 });
        i += 3;
      } else {
        tokens.push({ kind: 'operator', value: pair, start: i, end: i + 2 });
        i += 2;
      }
      continue;
    }

    // Single-char operators
    if ('=<>+-*/%~&|^!'.includes(ch)) {
      tokens.push({ kind: 'operator', value: ch, start: i, end: i + 1 });
      i++;
      continue;
    }

    // Punctuation
    tokens.push({ kind: 'punctuation', value: ch, start: i, end: i + 1 });
    i++;
  }

  if (sql.length <= MAX_MEMOIZE_SQL_CHARS) {
    lastTokenizeInput = sql;
    lastTokenizeResult = tokens;
  }
  return tokens;
}

/**
 * Builds a DOM DocumentFragment with syntax-highlighted spans using textContent
 * only (never innerHTML), preventing any HTML injection.
 */
export function renderHighlightedSQL(sql: string, doc: Document = document): DocumentFragment {
  const fragment = doc.createDocumentFragment();
  if (!sql) {
    fragment.append(doc.createTextNode(' '));
    return fragment;
  }
  const tokens = tokenizeSQL(sql);
  for (const tok of tokens) {
    if (tok.kind === 'whitespace' || tok.kind === 'identifier') {
      fragment.append(doc.createTextNode(tok.value));
    } else {
      const span = doc.createElement('span');
      span.className = `sql-tok-${tok.kind}`;
      span.textContent = tok.value;
      fragment.append(span);
    }
  }
  // Ensure trailing newline takes full line height in the synchronized <pre>.
  if (sql.endsWith('\n')) {
    fragment.append(doc.createTextNode(' '));
  }
  return fragment;
}

function isIdentKind(kind: SQLTokenKind): boolean {
  return kind === 'identifier' || kind === 'quoted' || kind === 'param';
}

/**
 * Parses FROM / JOIN / UPDATE / DELETE / INSERT table references and aliases
 * from a SQL query for context-aware autocomplete.
 */
export function parseTableAliases(sql: string): SQLTableRef[] {
  const raw = tokenizeSQL(sql).filter((t) => t.kind !== 'whitespace' && t.kind !== 'comment');
  const refs: SQLTableRef[] = [];

  const captureTable = (startIdx: number): number => {
    const first = raw[startIdx];
    if (!first) return startIdx;
    // Skip subquery FROM (SELECT ...)
    if (first.value === '(') return startIdx;
    if (!isIdentKind(first.kind) && first.kind !== 'keyword') return startIdx;

    let idx = startIdx;
    let tableName = unquoteIdentifier(first.value);

    // Handle schema.table qualification (e.g., public.orders)
    const part = raw[idx + 2];
    if (raw[idx + 1]?.value === '.' && part && isIdentKind(part.kind)) {
      tableName = `${tableName}.${unquoteIdentifier(part.value)}`;
      idx += 2;
    }

    let alias = tableName.includes('.') ? (tableName.split('.').at(-1) ?? tableName) : tableName;
    const after = raw[idx + 1];
    if (after?.kind === 'keyword' && after.value.toUpperCase() === 'AS') {
      const aliasTok = raw[idx + 2];
      if (aliasTok && isIdentKind(aliasTok.kind)) {
        alias = unquoteIdentifier(aliasTok.value);
        idx += 2;
      }
    } else if (
      after &&
      isIdentKind(after.kind) &&
      !ALIAS_STOP_KEYWORDS.has(after.value.toUpperCase())
    ) {
      alias = unquoteIdentifier(after.value);
      idx += 1;
    }

    refs.push({ table: tableName, alias, position: first.start });
    return idx;
  };

  for (let i = 0; i < raw.length; i++) {
    const tok = raw[i];
    if (tok?.kind !== 'keyword') continue;
    const kw = tok.value.toUpperCase();
    if (kw === 'FROM') {
      let nextIdx = captureTable(i + 1);
      // Handle comma-separated tables: FROM a AS x, b AS y
      while (raw[nextIdx + 1]?.value === ',') {
        nextIdx = captureTable(nextIdx + 2);
      }
      i = nextIdx;
    } else if (kw === 'JOIN' || kw === 'UPDATE' || kw === 'INTO') {
      i = captureTable(i + 1);
    }
  }

  return refs;
}
