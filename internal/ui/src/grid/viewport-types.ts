/**
 * Shared leaf types, constants, and cell-equality helpers for the grid viewport
 * rendering pipeline. Depends only on contracts, core, and lower grid modules.
 */
import type { ApiClient, MergeRange, SelectionArea, ToastTone } from '../contracts/common.ts';
import type { CellData } from '../contracts/workbook.ts';
import type { FileFormatsRegistry } from '../core/formats.ts';
import type { ColumnLayoutItem } from './cell-view.ts';
import { sameConditional } from './conditional.ts';
import type { FrozenPanes } from './freeze.ts';
import type { Geometry } from './geometry.ts';
import type { Pictures } from './images.ts';
import type { MergedCells } from './merges.ts';
import type { SelectionHighlight } from './multi-selection.ts';
import type { FrameArea } from './range-frame.ts';
import { sameRichText } from './richtext.ts';
import type { ColumnSelectionSpan, GridCellElement, WorkbookState } from './state.ts';
import type { TileCache } from './viewport-cache.ts';
import type { ScrollMotion, VirtualScroll } from './virtual-scroll.ts';

export const HEADER_BASE = 27;
export const DOM_MARGIN_BUDGET = 2600;
export const PREFETCH_CELL_BUDGET = 12000;
export const TEXT_SPILL_LOOKAHEAD = 12;
export const MAX_ROWS_PER_REQUEST = 150;
export const MAX_COLS_PER_REQUEST = 80;
export const VIEWPORT_CACHE_BUDGET = 24 * 1024 * 1024;

/** Column layout used by the row mount loop: source column plus its letter and absolute offset. */
export interface GridColumnLayout extends ColumnLayoutItem {
  readonly letter: string;
  readonly left: number;
}

export interface FinishedCellTemplate {
  readonly node: GridCellElement;
  readonly metadata: {
    readonly _xlColumnLeft?: number;
    readonly _xlColumnWidth?: number;
    readonly _xlPaintKey?: string;
    readonly _xlRichAllowed?: boolean;
    readonly _xlRowPresentationNotice?: string;
    readonly _xlborderRight?: string;
    readonly _xlborderBottom?: string;
    readonly _xlOuterLeft?: string;
    readonly _xlOuterTop?: string;
    readonly _xlNextCol?: number;
  };
}

export interface VisibleRectInfo {
  readonly left: number;
  readonly top: number;
  readonly right: number;
  readonly bottom: number;
  readonly pane: 'body' | 'corner' | 'top' | 'left';
  viewport?: {
    readonly left: number;
    readonly top: number;
    readonly right: number;
    readonly bottom: number;
  };
}

export interface ReferenceOverlayArea {
  readonly row1: number;
  readonly row2: number;
  readonly col1: number;
  readonly col2: number;
  readonly visual1?: number;
  readonly visual2?: number;
  readonly color?: string;
}

export interface ViewportPipelinePanels {
  readonly editCopy?: {
    readonly data?: { readonly document?: { readonly revision?: string | number } } | null;
    readonly grid: {
      readonly active: boolean;
      project(sheet: string, ref: string, source: CellData | undefined): CellData | null | undefined;
      schedulePosition(): void;
      readonly ranges: {
        paintCut(node: GridCellElement, sheet: string, row: number, col: number): void;
      };
      readonly entry: {
        areas(sheet: string): readonly ReferenceOverlayArea[];
      };
      readonly fillHandle?: { readonly area?: ReferenceOverlayArea | null } | null;
    };
  } | null;
  readonly traceUI?: { refreshPulse(): void } | null;
  readonly bookmarkCenter?: {
    readonly keys?: ReadonlySet<string>;
    has(sheet: string, ref: string): boolean;
  } | null;
  readonly formulaInspector?: {
    readonly active?: boolean;
    decorateCell(cell: Element, row: number, col: number, sheet: string): void;
  } | null;
  readonly selectionInspector?: {
    readonly hits?: ReadonlySet<string>;
    decorateCell(cell: Element, ref: string, sheet: string): void;
  } | null;
  readonly selectionQuick?: { changed(): void } | null;
  readonly transposeCenter?: { changed(): void } | null;
  readonly cellExplanation?: { changed(): void } | null;
  readonly profileCenter?: { changed(): void } | null;
  readonly pictures?: Pictures | null;
}

export interface ViewportPipelineDeps {
  readonly S: WorkbookState;
  readonly api: ApiClient;
  readonly fileFormats: FileFormatsRegistry;
  readonly geometry: Geometry;
  readonly mergedCells: MergedCells;
  readonly virtualScroll: VirtualScroll;
  readonly motion: ScrollMotion;
  readonly tiles: TileCache;
  readonly toast: (message: string, tone?: ToastTone) => void;
  readonly colName: (col: number) => string;
  readonly sourceRowLimit: () => number;
  readonly sourceColLimit: () => number;
  readonly getFrozenPanes: () => FrozenPanes;
  readonly selectedColumnSpan: () => ColumnSelectionSpan | null;
  readonly paintColumnSelection: () => void;
  readonly selectColumnSpan: (anchor: number, end: number) => void;
  readonly captureColumnSelection: () => void;
  readonly crosshairCell: () => { readonly row: number; readonly col: number } | null;
  readonly selectionHighlight: (areas?: readonly SelectionArea[]) => SelectionHighlight;
  readonly isPrecedent: (row: number, col: number) => boolean;
  readonly isSearchMatch: (sheet: string, ref: string) => boolean;
  readonly updateSearchNavButtons: () => void;
  readonly syncFilteredSelection: (through: number) => void;
  readonly syncTableColumnHeaders: () => void;
  readonly decorateTableColumnHeader: (head: HTMLElement, col: number) => boolean;
  readonly finishSheetSwitch: (epoch: number, ready?: boolean) => void;
  readonly startConditionalStats: (
    sheetName: string,
    epoch: number,
    options?: { readonly refreshOnReady?: boolean },
  ) => Promise<void>;
  readonly visibleReferenceAreas?: (
    refs: readonly ReferenceOverlayArea[],
    filtered: boolean,
    pinnedRows: number,
    rowNumberByVisual: ReadonlyMap<number, number>,
    activeMerge: (row: number, col: number) => MergeRange | null,
  ) => readonly FrameArea[];
  readonly panels: ViewportPipelinePanels;
}

export function sameRenderedCell(
  a: CellData | null | undefined,
  b: CellData | null | undefined,
): boolean {
  if (a === b) return true;
  if (!a || !b) return !a && !b;
  return (
    a.display === b.display &&
    a.raw === b.raw &&
    a.type === b.type &&
    a.sourceType === b.sourceType &&
    a.style === b.style &&
    a.displayNumFmt === b.displayNumFmt &&
    a.shortDate === b.shortDate &&
    a.currency === b.currency &&
    a.formula === b.formula &&
    a.hasFormula === b.hasFormula &&
    a.valueColor === b.valueColor &&
    sameRichText(a.richText, b.richText) &&
    sameConditional(a.conditional, b.conditional) &&
    a.presentationOnly === b.presentationOnly &&
    a.cacheMissing === b.cacheMissing &&
    a.hyperlink?.kind === b.hyperlink?.kind &&
    a.hyperlink?.sheet === b.hyperlink?.sheet &&
    a.hyperlink?.ref === b.hyperlink?.ref &&
    a.hyperlink?.url === b.hyperlink?.url &&
    a.hyperlink?.tooltip === b.hyperlink?.tooltip &&
    a.hyperlink?.display === b.hyperlink?.display
  );
}
