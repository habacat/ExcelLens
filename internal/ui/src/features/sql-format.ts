/**
 * SQL pretty-formatter, statement/line editing helpers, and UTF-8 error offset
 * converters for the ExcelLens SQL Workbench.
 */
import { tokenizeSQL, type SQLToken } from './sql-highlight.ts';

export interface SQLTextEdit {
  readonly value: string;
  readonly selectionStart: number;
  readonly selectionEnd: number;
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
