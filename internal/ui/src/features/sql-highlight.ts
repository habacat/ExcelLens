/**
 * SQL lexer, safe DOM syntax highlighter, SQL pretty-formatter, table/alias
 * extractor, and editor line helpers for the ExcelLens SQL Workbench.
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

export interface SQLTextEdit {
  readonly value: string;
  readonly selectionStart: number;
  readonly selectionEnd: number;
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

export function tokenizeSQL(sql: string): SQLToken[] {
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

const JOIN_MODIFIERS = new Set<string>(['INNER', 'LEFT', 'RIGHT', 'FULL', 'CROSS', 'OUTER']);

const MAJOR_CLAUSES = new Set<string>([
  'SELECT',
  'FROM',
  'WHERE',
  'HAVING',
  'LIMIT',
  'OFFSET',
  'FETCH',
  'VALUES',
  'SET',
  'UPDATE',
  'DELETE',
  'INSERT',
  'DESCRIBE',
  'EXPLAIN',
  'WITH',
  'EXCEPT',
  'INTERSECT',
]);

/**
 * Formats SQL cleanly with uppercase keywords/functions, structured clause
 * line breaks, and 2-space indentation while preserving literals & comments.
 */
export function formatSQL(sql: string): string {
  const trimmed = sql.trim();
  if (!trimmed) return '';

  const tokens = tokenizeSQL(trimmed).filter((t) => t.kind !== 'whitespace');
  if (tokens.length === 0) return '';

  const out: string[] = [];
  let depth = 0;
  let inSelectList = false;
  const betweenDepths: number[] = [];
  let selectCommas = 0;

  // Pre-scan SELECT list comma count at top level so short 1-2 column selects stay crisp.
  let topDepth = 0;
  let countingSelect = false;
  for (const tok of tokens) {
    if (tok.value === '(') topDepth++;
    else if (tok.value === ')') topDepth = Math.max(0, topDepth - 1);
    if (topDepth === 0) {
      const upper = tok.kind === 'keyword' ? tok.value.toUpperCase() : '';
      if (upper === 'SELECT') countingSelect = true;
      else if (upper === 'FROM' || upper === 'UNION' || tok.value === ';') countingSelect = false;
      else if (countingSelect && tok.value === ',') selectCommas++;
    }
  }
  const multilineSelect = selectCommas >= 2 || trimmed.length > 76;

  const indentStr = (extra = 0): string => '  '.repeat(Math.max(0, depth + extra));
  const pushNewline = (extra = 0): void => {
    while (out.length > 0 && /^[ \t]+$/.test(out[out.length - 1] ?? '')) out.pop();
    if (out.length > 0 && !out[out.length - 1]?.endsWith('\n')) {
      out.push('\n');
    }
    const ind = indentStr(extra);
    if (ind) out.push(ind);
  };
  const needsSpaceBefore = (
    prev: SQLToken | undefined,
    prevIndex: number,
    cur: SQLToken,
  ): boolean => {
    if (!prev || out.length === 0) return false;
    const last = out[out.length - 1] ?? '';
    if (last.endsWith('\n') || last.endsWith(' ') || last === '(') return false;
    if (cur.value === ',' || cur.value === ';' || cur.value === ')' || cur.value === '.') {
      return false;
    }
    if (prev.value === '.' || prev.value === '(') return false;
    if (cur.value === '(' && prev.kind === 'function') {
      return false;
    }
    // Unary minus/plus after operator, open paren, comma, or keyword (e.g. WHERE x > -10)
    if (
      (prev.value === '-' || prev.value === '+') &&
      (cur.kind === 'number' || cur.kind === 'identifier' || cur.kind === 'quoted')
    ) {
      const beforeSign = prevIndex > 0 ? tokens[prevIndex - 1] : undefined;
      if (
        !beforeSign ||
        beforeSign.kind === 'operator' ||
        beforeSign.kind === 'keyword' ||
        beforeSign.value === '(' ||
        beforeSign.value === ','
      ) {
        return false;
      }
    }
    return true;
  };

  for (let i = 0; i < tokens.length; i++) {
    const tok = tokens[i];
    if (!tok) continue;
    const prev = i > 0 ? tokens[i - 1] : undefined;
    const next = tokens[i + 1];
    const upper = tok.kind === 'keyword' || tok.kind === 'function' ? tok.value.toUpperCase() : '';

    if (tok.kind === 'comment') {
      const lastOut = out[out.length - 1] ?? '';
      if (out.length > 0 && !lastOut.endsWith('\n') && !/^[ \t]+$/.test(lastOut)) {
        out.push(' ');
      }
      out.push(tok.value);
      if (tok.value.startsWith('--')) pushNewline(inSelectList ? 1 : 0);
      continue;
    }

    if (tok.value === ';') {
      while (out.length > 0 && /^[ \t]+$/.test(out[out.length - 1] ?? '')) out.pop();
      out.push(';');
      inSelectList = false;
      betweenDepths.length = 0;
      if (next) {
        out.push('\n');
        pushNewline(0);
      }
      continue;
    }

    if (tok.value === '(') {
      if (needsSpaceBefore(prev, i - 1, tok)) out.push(' ');
      out.push('(');
      depth++;
      continue;
    }

    if (tok.value === ')') {
      depth = Math.max(0, depth - 1);
      while (betweenDepths.length > 0 && (betweenDepths[betweenDepths.length - 1] ?? -1) > depth) {
        betweenDepths.pop();
      }
      while (out.length > 0 && /^[ \t]+$/.test(out[out.length - 1] ?? '')) out.pop();
      out.push(')');
      continue;
    }

    if (tok.kind === 'keyword') {
      // Compound keywords: GROUP BY, ORDER BY, UNION ALL, LEFT/RIGHT/INNER/FULL/CROSS [OUTER] JOIN, INSERT INTO, DELETE FROM
      if (depth === 0 && (upper === 'GROUP' || upper === 'ORDER') && next?.value.toUpperCase() === 'BY') {
        inSelectList = false;
        betweenDepths.length = 0;
        if (out.length > 0) pushNewline(0);
        out.push(`${upper} BY`);
        i++;
        continue;
      }

      if (depth === 0 && upper === 'UNION') {
        inSelectList = false;
        betweenDepths.length = 0;
        if (out.length > 0) pushNewline(0);
        if (next?.value.toUpperCase() === 'ALL') {
          out.push('UNION ALL');
          i++;
        } else {
          out.push('UNION');
        }
        pushNewline(0);
        continue;
      }

      if (depth === 0 && JOIN_MODIFIERS.has(upper)) {
        const nextUpper = next?.value.toUpperCase() ?? '';
        const afterNextUpper = tokens[i + 2]?.value.toUpperCase() ?? '';
        if (nextUpper === 'JOIN') {
          inSelectList = false;
          betweenDepths.length = 0;
          if (out.length > 0) pushNewline(0);
          out.push(`${upper} JOIN`);
          i++;
          continue;
        }
        if (nextUpper === 'OUTER' && afterNextUpper === 'JOIN') {
          inSelectList = false;
          betweenDepths.length = 0;
          if (out.length > 0) pushNewline(0);
          out.push(`${upper} OUTER JOIN`);
          i += 2;
          continue;
        }
      }

      if (depth === 0 && upper === 'JOIN') {
        inSelectList = false;
        betweenDepths.length = 0;
        if (out.length > 0) pushNewline(0);
        out.push('JOIN');
        continue;
      }

      if (depth === 0 && upper === 'INSERT' && next?.value.toUpperCase() === 'INTO') {
        inSelectList = false;
        betweenDepths.length = 0;
        if (out.length > 0) pushNewline(0);
        out.push('INSERT INTO');
        i++;
        continue;
      }

      if (depth === 0 && upper === 'DELETE' && next?.value.toUpperCase() === 'FROM') {
        inSelectList = false;
        betweenDepths.length = 0;
        if (out.length > 0) pushNewline(0);
        out.push('DELETE FROM');
        i++;
        continue;
      }

      if (depth === 0 && MAJOR_CLAUSES.has(upper)) {
        betweenDepths.length = 0;
        if (out.length > 0) pushNewline(0);
        out.push(upper);
        inSelectList = upper === 'SELECT';
        if (upper === 'SELECT' && multilineSelect) {
          const peek = next?.value.toUpperCase();
          if (peek !== 'DISTINCT' && peek !== 'ALL') {
            pushNewline(1);
          }
        }
        continue;
      }

      if (depth === 0 && inSelectList && (upper === 'DISTINCT' || upper === 'ALL')) {
        out.push(' ', upper);
        if (multilineSelect) pushNewline(1);
        continue;
      }

      if (upper === 'BETWEEN') {
        betweenDepths.push(depth);
      }

      if (upper === 'AND' && betweenDepths.at(-1) === depth) {
        betweenDepths.pop();
        if (needsSpaceBefore(prev, i - 1, tok)) out.push(' ');
        out.push('AND');
        continue;
      }

      if (depth === 0 && (upper === 'AND' || upper === 'OR')) {
        pushNewline(1);
        out.push(upper);
        continue;
      }

      if (needsSpaceBefore(prev, i - 1, tok)) out.push(' ');
      out.push(upper);
      continue;
    }

    if (tok.kind === 'function') {
      if (needsSpaceBefore(prev, i - 1, tok)) out.push(' ');
      out.push(upper);
      continue;
    }

    if (tok.value === ',') {
      out.push(',');
      if (depth === 0 && inSelectList && multilineSelect) {
        pushNewline(1);
      } else {
        out.push(' ');
      }
      continue;
    }

    if (needsSpaceBefore(prev, i - 1, tok)) out.push(' ');
    out.push(tok.value);
  }

  return out
    .join('')
    .replace(/[ \t]+\n/g, '\n')
    .trim();
}

export function extractActiveStatement(
  sql: string,
  selectionStart: number,
  selectionEnd: number,
): { readonly sql: string; readonly selected: boolean } {
  const start = Math.min(selectionStart, selectionEnd);
  const end = Math.max(selectionStart, selectionEnd);
  if (end > start) {
    const picked = sql.slice(start, end).trim();
    if (picked) {
      return { sql: picked, selected: true };
    }
  }
  return { sql: sql.trim(), selected: false };
}

export function toggleCommentLines(
  value: string,
  selectionStart: number,
  selectionEnd: number,
): SQLTextEdit {
  const start = Math.min(selectionStart, selectionEnd);
  const end = Math.max(selectionStart, selectionEnd);
  const lineStart = value.lastIndexOf('\n', Math.max(0, start - 1)) + 1;
  const lineEndRaw = value.indexOf('\n', end);
  const lineEnd = lineEndRaw < 0 ? value.length : lineEndRaw;
  const block = value.slice(lineStart, lineEnd);
  const lines = block.split('\n');
  const allCommented = lines.every((line) => /^\s*--/.test(line) || line.trim() === '');

  const updated = lines.map((line) => {
    if (allCommented) {
      return line.replace(/^(\s*)--\s?/, '$1');
    }
    return line.trim() === '' ? line : `-- ${line}`;
  });
  const nextBlock = updated.join('\n');
  const nextValue = value.slice(0, lineStart) + nextBlock + value.slice(lineEnd);
  return {
    value: nextValue,
    selectionStart: lineStart,
    selectionEnd: lineStart + nextBlock.length,
  };
}

export function indentLines(
  value: string,
  selectionStart: number,
  selectionEnd: number,
  outdent: boolean,
): SQLTextEdit {
  const start = Math.min(selectionStart, selectionEnd);
  const end = Math.max(selectionStart, selectionEnd);

  if (!outdent && start === end) {
    const nextValue = value.slice(0, start) + '  ' + value.slice(end);
    return { value: nextValue, selectionStart: start + 2, selectionEnd: start + 2 };
  }

  const lineStart = value.lastIndexOf('\n', Math.max(0, start - 1)) + 1;
  const lineEndRaw = value.indexOf('\n', end);
  const lineEnd = lineEndRaw < 0 ? value.length : lineEndRaw;
  const lines = value.slice(lineStart, lineEnd).split('\n');

  const updated = lines.map((line) => {
    if (outdent) {
      if (line.startsWith('  ')) return line.slice(2);
      if (line.startsWith('\t') || line.startsWith(' ')) return line.slice(1);
      return line;
    }
    return `  ${line}`;
  });
  const nextBlock = updated.join('\n');
  const nextValue = value.slice(0, lineStart) + nextBlock + value.slice(lineEnd);
  return {
    value: nextValue,
    selectionStart: lineStart,
    selectionEnd: lineStart + nextBlock.length,
  };
}

export function cursorLineColumn(
  value: string,
  offset: number,
): { readonly line: number; readonly column: number } {
  const clamped = Math.max(0, Math.min(offset, value.length));
  let line = 1;
  let lastBreak = -1;
  for (let i = 0; i < clamped; i++) {
    if (value[i] === '\n') {
      line++;
      lastBreak = i;
    }
  }
  return { line, column: clamped - lastBreak };
}

export function isSelectStatement(sql: string): boolean {
  for (const tok of tokenizeSQL(sql)) {
    if (tok.kind === 'whitespace' || tok.kind === 'comment') continue;
    return tok.kind === 'keyword' && tok.value.toUpperCase() === 'SELECT';
  }
  return false;
}

export function parseSQLErrorByteOffset(message: string): number | null {
  const match = /\bat byte (\d+)\b/i.exec(message);
  if (!match?.[1]) return null;
  const value = Number(match[1]);
  return Number.isSafeInteger(value) && value >= 1 ? value : null;
}

export function utf8ByteOffsetToCharIndex(text: string, byteOffset: number): number {
  const targetBytes = Math.max(0, byteOffset - 1);
  if (targetBytes === 0 || text.length === 0) return 0;
  let bytes = 0;
  let idx = 0;
  while (idx < text.length) {
    if (bytes >= targetBytes) return idx;
    const cp = text.codePointAt(idx);
    if (cp === undefined) break;
    const utf8Len = cp <= 0x7f ? 1 : cp <= 0x7ff ? 2 : cp <= 0xffff ? 3 : 4;
    const utf16Len = cp > 0xffff ? 2 : 1;
    bytes += utf8Len;
    idx += utf16Len;
  }
  return text.length;
}
