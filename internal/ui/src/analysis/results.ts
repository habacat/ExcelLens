/**
 * A displayed result and its server task are one snapshot. Bound dashboard
 * retention without serializing and duplicating large result strings.
 */
import type {
  AnalysisCell,
  AnalysisField,
  AnalysisMetric,
  AnalysisQuery,
  AnalysisResult,
  AnalysisResultRow,
} from '../contracts/analysis.ts';
import type { ChartMode, ChartResultLike } from './charts.ts';

export interface WorkspaceAnalysisQuery extends AnalysisQuery {
  rows: string[];
  title?: string;
  sourceId?: string;
}

export interface AnalysisResultSnapshot {
  readonly book: string;
  readonly query: WorkspaceAnalysisQuery;
  readonly job: string;
  readonly result: AnalysisResult;
  readonly sourceFields?: readonly AnalysisField[];
}

export interface AnalysisResultCacheInput {
  readonly query?: WorkspaceAnalysisQuery;
  readonly job: string;
  readonly result: AnalysisResult;
  readonly sourceFields?: readonly AnalysisField[];
}

interface CacheEntry {
  readonly snapshot: AnalysisResultSnapshot;
  readonly bytes: number;
}

const EMPTY_CELL: AnalysisCell = Object.freeze({
  display: '',
  exact: '',
  count: 0,
});

function isUnknownArray(value: unknown): value is readonly unknown[] {
  return Array.isArray(value);
}

export function retainedBytes(value: unknown, limit: number): number {
  let size = 0;
  const seen = new WeakSet<object>();
  function visit(item: unknown): void {
    if (size > limit) return;
    if (typeof item === 'string') {
      size += 16 + item.length * 2;
      return;
    }
    if (!item || typeof item !== 'object') {
      size += 8;
      return;
    }
    if (seen.has(item)) return;
    seen.add(item);
    size += 64;
    if (isUnknownArray(item)) {
      size += item.length * 8;
      for (const child of item) {
        visit(child);
        if (size > limit) break;
      }
    } else {
      const record = item as Record<string, unknown>;
      for (const key of Object.keys(record)) {
        size += 16 + key.length * 2;
        visit(record[key]);
        if (size > limit) break;
      }
    }
  }
  visit(value);
  return size;
}

/**
 * Screen and image exports must select the same completed metric. Never
 * infer from builder fields that may already belong to another source.
 */
export function metricCell(
  result: AnalysisResult,
  row: AnalysisResultRow | null,
  columnIndex: number,
  metricIndex: number,
  total = false,
): AnalysisCell {
  if (row) {
    if (total) {
      return row.metricTotals?.[metricIndex] ?? (metricIndex === 0 ? row.total : EMPTY_CELL);
    }
    return (
      row.metricValues?.[columnIndex]?.[metricIndex] ??
      (metricIndex === 0 ? row.values[columnIndex] : undefined) ??
      EMPTY_CELL
    );
  }
  if (total) {
    return result.metricGrand?.[metricIndex] ?? (metricIndex === 0 ? result.grand : EMPTY_CELL);
  }
  return (
    result.metricColumnTotals?.[columnIndex]?.[metricIndex] ??
    (metricIndex === 0 ? result.totals[columnIndex] : undefined) ??
    EMPTY_CELL
  );
}

export function projectMetric(result: AnalysisResult, index: number): AnalysisResult {
  if (index === 0) return result;
  return {
    ...result,
    grand: metricCell(result, null, 0, index, true),
    totals: result.columnKeys.map((_, j) => metricCell(result, null, j, index)),
    rows: result.rows.map((row) => ({
      ...row,
      total: metricCell(result, row, 0, index, true),
      values: result.columnKeys.map((_, j) => metricCell(result, row, j, index)),
    })),
  };
}

function defaultMetricName(metric: AnalysisMetric | undefined, index: number): string {
  if (!metric) return `M${index + 1}`;
  if (metric.name?.trim()) return metric.name.trim();
  if (metric.aggregate === 'formula' && metric.formula) return metric.formula;
  return metric.field ? `${metric.field} (${metric.aggregate})` : metric.aggregate;
}

/**
 * Projects a multi-metric result into a ChartResultLike tailored for the chosen
 * chart mode (e.g., dual-axis secondary metric for combo charts, or multi-metric
 * X/Y/Size coordinates for XY scatter plots).
 */
export function projectChartResult(
  result: AnalysisResult,
  mode: ChartMode,
  metricIndex: number,
  metricNames?: readonly string[],
  drillPath: readonly string[] = [],
): ChartResultLike {
  if (drillPath.length && !result.tree) {
    result = {
      ...result,
      rows: result.rows
        .filter((row) => drillPath.every((key, i) => row.keys[i] === key))
        .map((row) => ({ ...row, keys: row.keys.slice(drillPath.length) })),
    };
  }
  const base = projectMetric(result, metricIndex);
  const metrics = result.metrics ?? [];
  const labelFor = (idx: number): string =>
    metricNames?.[idx]?.trim() || defaultMetricName(metrics[idx], idx);

  if (mode === 'combo' && metrics.length >= 2 && result.columnKeys.length <= 1) {
    const secIdx = metricIndex === 0 ? 1 : 0;
    const cells = result.rows.map((row) => metricCell(result, row, 0, secIdx, true));
    const secPercent = cells.some((c) => c.comparison?.percent === true);
    return {
      ...base,
      secondary: {
        label: labelFor(secIdx),
        percent: secPercent,
        cells,
      },
    };
  }
  if (mode === 'xy_scatter' && metrics.length >= 2) {
    const xIdx = metricIndex;
    const yIdx = metricIndex === 0 ? 1 : 0;
    const sizeIdx = metrics.length >= 3 ? [0, 1, 2].find((i) => i !== xIdx && i !== yIdx) : undefined;
    return {
      ...base,
      xy: {
        xLabel: labelFor(xIdx),
        yLabel: labelFor(yIdx),
        ...(sizeIdx !== undefined ? { sizeLabel: labelFor(sizeIdx) } : {}),
        points: result.rows.map((row) => ({
          x: metricCell(result, row, 0, xIdx, true),
          y: metricCell(result, row, 0, yIdx, true),
          ...(sizeIdx !== undefined ? { size: metricCell(result, row, 0, sizeIdx, true) } : {}),
        })),
      },
    };
  }
  return base;
}

export class AnalysisResultCache {
  private readonly maxEntries: number;
  private readonly maxBytes: number;
  private readonly entries = new Map<string, CacheEntry>();
  public bytes = 0;

  constructor(options: { readonly maxEntries?: number; readonly maxBytes?: number } = {}) {
    this.maxEntries = options.maxEntries ?? 8;
    this.maxBytes = options.maxBytes ?? 24 * 1024 * 1024;
  }

  get size(): number {
    return this.entries.size;
  }

  key(book: string, query: AnalysisQuery): string {
    return JSON.stringify([book, { ...query, rows: query.rows ?? [] }]);
  }

  clear(): void {
    this.entries.clear();
    this.bytes = 0;
  }

  remove(key: string): void {
    const old = this.entries.get(key);
    if (old) {
      this.bytes -= old.bytes;
      this.entries.delete(key);
    }
  }

  get(book: string, query: AnalysisQuery): AnalysisResultSnapshot | null {
    const key = this.key(book, query);
    const entry = this.entries.get(key);
    if (!entry) return null;
    this.entries.delete(key);
    this.entries.set(key, entry);
    return entry.snapshot;
  }

  set(book: string, query: AnalysisQuery, input: AnalysisResultCacheInput): AnalysisResultSnapshot {
    const key = this.key(book, query);
    const executed = input.query ?? query;
    const clonedQuery = structuredClone({ ...executed, rows: executed.rows ?? [] });
    const snapshot: AnalysisResultSnapshot = {
      book,
      query: clonedQuery,
      job: input.job,
      result: input.result,
      ...(input.sourceFields ? { sourceFields: input.sourceFields.map((field) => ({ ...field })) } : {}),
    };
    this.remove(key);
    const bytes = retainedBytes(snapshot, this.maxBytes) + key.length * 2 + 64;
    if (bytes > this.maxBytes || this.maxEntries < 1) return snapshot;
    while (this.entries.size >= this.maxEntries || this.bytes + bytes > this.maxBytes) {
      const oldest = this.entries.keys().next();
      if (oldest.done) break;
      this.remove(oldest.value);
    }
    this.entries.set(key, { snapshot, bytes });
    this.bytes += bytes;
    return snapshot;
  }
}
