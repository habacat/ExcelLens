/**
 * Shared SQL Workbench types, wire-response contracts (`@httpResponse`),
 * constants, and pure helper utilities.
 */
import type { ApiClient } from '../contracts/common.ts';
import type { EditChange, EditKey, EditStructure } from '../contracts/edit.ts';
import type { DBConfig } from '../contracts/features.ts';
import { t } from '../core/i18n.ts';
import type { SQLSchemaColumn, SQLSchemaSheet } from './sql-autocomplete.ts';
import type { SQLPlan } from './sql-plan-view.ts';
import type { SQLRow, SQLSelectedCell } from './sql-result-grid.ts';

/** @httpResponse SQLDownloadResponse */
export interface SQLDownloadResponse {
  readonly downloadUrl: string;
}

/** @httpResponse SheetSQLResponse */
export interface SheetSQLResponse {
  readonly snapshot?: string;
  readonly executedAt?: string;
  readonly plan?: SQLPlan;
  readonly sourceId?: string;
  readonly resultBook?: string;
  readonly resultSheet?: string;
  readonly columns: readonly string[];
  readonly rows: readonly SQLRow[];
  readonly more: boolean;
  readonly notice?: string;
  readonly orderRequired?: boolean;
  readonly missing?: number;
  readonly matched?: number;
  readonly command?: string;
  readonly structure?: EditStructure;
  readonly changes?: readonly EditChange[];
}

export interface SQLView {
  readonly name: string;
  readonly sheet: string;
  readonly sql: string;
  readonly header: number;
}

/** @httpResponse SQLViewsResponse */
export interface SQLViewsResponse {
  readonly views: readonly SQLView[];
}

/** @httpResponse SQLSchemaResponse */
export interface SQLSchemaResponse {
  readonly sheet: string;
  readonly header: number;
  readonly totalRows: number;
  readonly totalColumns: number;
  readonly truncated?: boolean;
  readonly sheets: readonly SQLSchemaSheet[];
  readonly columns: readonly SQLSchemaColumn[];
}

export interface SQLSource {
  readonly book: string;
  readonly sheet: string;
  readonly columns: number;
  readonly sheets: readonly string[];
  readonly document?: EditKey;
  readonly revision?: string;
}

export interface LiveTable {
  readonly schema: string;
  readonly name: string;
}

export interface SQLPanelOptions {
  readonly api: ApiClient;
  readonly source: () => SQLSource | null;
  readonly analyze: (
    source: string,
    chart: boolean,
    book: string,
    newBook: boolean,
  ) => Promise<void>;
  readonly apply: (preview: SheetSQLResponse) => Promise<boolean | undefined>;
  readonly locate: (sheet: string, row: number) => void;
  readonly onOpenChange?: (open: boolean, keepBackgroundReleased?: boolean) => void;
}

export type SideTabName = 'objects' | 'views' | 'history';
export type OutputTabName = 'results' | 'plan' | 'messages';
export type StatusTone = 'idle' | 'running' | 'ok' | 'warn' | 'error';

export interface QueryTab {
  readonly id: number;
  title: string;
  sql: string;
  header: number;
  lastRanHeader: number;
  resultSource: SQLSource | null;
  page: number;
  more: boolean;
  reusable: boolean;
  dirty: boolean;
  data: SheetSQLResponse | null;
  preview: SheetSQLResponse | null;
  elapsedMs: number | undefined;
  outputTab: OutputTabName;
  filterText: string;
  lastRanSql: string;
  selectedCell: SQLSelectedCell | null;
  errorLine: number | null;
  statusText: string;
  statusTone: StatusTone;
}

export interface HistoryEntry {
  readonly sql: string;
  readonly ok: boolean;
  readonly rows: number;
  readonly elapsedMs: number;
  readonly time: string;
  readonly error?: string;
}

export interface MessageLocation {
  readonly tabId: number;
  readonly line: number;
  readonly column: number;
  readonly charIndex: number;
}

export interface MessageAction {
  readonly label: string;
  readonly tabId: number;
  readonly sql: string;
  readonly generation: number;
}

export interface MessageEntry {
  readonly tone: StatusTone;
  readonly time: string;
  readonly text: string;
  readonly detail?: string;
  readonly location?: MessageLocation;
  readonly action?: MessageAction;
}

export interface LiveContext {
  readonly connection: DBConfig;
  readonly table: LiveTable;
  readonly tables: readonly LiveTable[];
  readonly book: string;
}

export const DEFAULT_QUERY = 'SELECT * FROM sheet LIMIT 500';
export const MAX_TABS = 12;
export const MAX_HISTORY = 30;
export const MAX_MESSAGES = 100;

const SVG_NS = 'http://www.w3.org/2000/svg';

export function liveTableName(tbl: LiveTable): string {
  return tbl.schema ? `${tbl.schema}.${tbl.name}` : tbl.name;
}

export function makeSvgIcon(symbolId: string, extraClass = ''): SVGSVGElement {
  const svg = document.createElementNS(SVG_NS, 'svg');
  svg.setAttribute('class', extraClass ? `icon ${extraClass}` : 'icon');
  svg.setAttribute('aria-hidden', 'true');
  svg.setAttribute('focusable', 'false');
  const use = document.createElementNS(SVG_NS, 'use');
  use.setAttribute('href', `#${symbolId}`);
  svg.append(use);
  return svg;
}

export function nowTimeStamp(): string {
  const d = new Date();
  const pad = (n: number): string => String(n).padStart(2, '0');
  return `${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
}

export function typeBadgeInfo(type: string | undefined): { readonly code: string; readonly title: string } {
  switch (type) {
    case 'number':
      return { code: '#', title: t('ui.sql.typeNumber') };
    case 'text':
      return { code: 'Aa', title: t('ui.sql.typeText') };
    case 'boolean':
      return { code: 'T/F', title: t('ui.sql.typeBoolean') };
    case 'date':
      return { code: 'D', title: t('ui.sql.typeDate') };
    case 'mixed':
      return { code: '*', title: t('ui.sql.typeMixed') };
    default:
      return { code: '', title: '' };
  }
}
