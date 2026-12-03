import type { MergeRange } from '../contracts/common.ts';
import { requireEl } from '../core/dom.ts';
import {
  snapBorderWidth,
  usedBorderWidth,
  type BorderWidthMetrics,
} from './grid-borders.ts';
import type { RangeFrameView, SeamEdges, SeamSegment } from './range-frame.ts';
import type { GridCellElement, WorkbookState } from './state.ts';

// Align selection outlines to the borders actually painted by grid and frozen cells.
export class SelectionSeams {
  private cachedThemeKey = '';
  private hasCssEngine = false;
  private selectionRasterStep = 1;
  private defaultSeamWidth = 0;
  private columnHeaderBottomWidth = 0;
  private freezeTopBottomWidth = 0;
  private freezeCornerBottomWidth = 0;
  private freezeLeftRightWidth = 0;
  private freezeCornerRightWidth = 0;

  measure(
    S: WorkbookState,
    frozenCells: ReadonlyMap<string, Element>,
    colName: (column: number) => string,
    rowVisible: (row: number) => boolean,
    activeMerge: (row: number, col: number) => MergeRange | null,
    view: RangeFrameView,
    pinned: { readonly rows: number; readonly cols: number },
  ): (x1: number, x2: number, y1: number, y2: number) => SeamEdges {
    const rowBands = new Map<
      number,
      { readonly row: number; readonly visual: number; readonly from: number; readonly to: number }
    >();
    const columns = new Set<number>();
    const styles = new WeakMap<Element, CSSStyleDeclaration>();
    const ratio = window.devicePixelRatio || 1;
    const layer = requireEl('rangeFrames');
    const root = document.documentElement;
    const themeKey = `${ratio}|${root.dataset.readingPreset ?? ''}|${root.dataset.readingTone ?? ''}`;
    if (themeKey !== this.cachedThemeKey) {
      const probeBefore = parseFloat(getComputedStyle(layer, '::before').borderTopWidth);
      this.hasCssEngine = Number.isFinite(probeBefore) && probeBefore > 0;
      this.selectionRasterStep = this.hasCssEngine ? probeBefore : 1 / ratio;
      this.defaultSeamWidth = this.hasCssEngine
        ? snapBorderWidth(0.4, this.selectionRasterStep)
        : 0;
      this.columnHeaderBottomWidth =
        parseFloat(getComputedStyle(requireEl('columnHeaders')).borderBottomWidth) || 0;
      this.freezeTopBottomWidth =
        parseFloat(getComputedStyle(requireEl('freezeTop')).borderBottomWidth) || 0;
      this.freezeCornerBottomWidth =
        parseFloat(getComputedStyle(requireEl('freezeCorner')).borderBottomWidth) || 0;
      this.freezeLeftRightWidth =
        parseFloat(getComputedStyle(requireEl('freezeLeft')).borderRightWidth) || 0;
      this.freezeCornerRightWidth =
        parseFloat(getComputedStyle(requireEl('freezeCorner')).borderRightWidth) || 0;
      this.cachedThemeKey = themeKey;
    }
    const metrics: BorderWidthMetrics = {
      defaultSeam: this.defaultSeamWidth,
      noGridlines: S.showStyles && !S.sourceGridLines,
      rasterStep: this.hasCssEngine ? this.selectionRasterStep : 0,
    };
    const raster =
      Math.abs(this.selectionRasterStep * ratio - 1) > 0.001
        ? { step: this.selectionRasterStep, origin: layer.getBoundingClientRect() }
        : undefined;
    const addRow = (row: number, visual: number): void => {
      const [from, to] = view.rowBounds(row, visual);
      if (to > from) rowBands.set(from, { row, visual, from, to });
    };
    for (const [visual, node] of S.renderedRows) addRow(Number(node.dataset.row), visual);
    for (let row = 1; row <= pinned.rows; row++) if (rowVisible(row)) addRow(row, row);
    const first = S.renderedRows.values().next().value;
    for (const col of first?._xlCells?.keys() ?? []) columns.add(col);
    for (let col = 1; col <= pinned.cols; col++) columns.add(col);
    const rows = [...rowBands.values()].sort((a, b) => a.from - b.from);
    const cols = [...columns]
      .sort((a, b) => a - b)
      .map((col) => ({ col, from: view.colLeft(col), to: view.colLeft(col + 1) }))
      .filter((c) => c.to > c.from);
    const owner = (
      band: { readonly row: number; readonly visual: number },
      col: number,
    ): Element | undefined => {
      const merge = activeMerge(band.row, col);
      const r = merge?.row ?? band.row;
      const c = merge?.col ?? col;
      const frozen = r <= pinned.rows || c <= pinned.cols;
      return (
        (frozen ? frozenCells.get(`${colName(c)}${r}`) : undefined) ??
        S.renderedRows.get(merge ? r : band.visual)?._xlCells?.get(c)
      );
    };
    const edge = (
      horizontal: boolean,
      position: number,
      start: number,
      end: number,
    ): SeamSegment[] => {
      const leading = position === 0;
      const segments: { readonly from: number; to: number; readonly offset: number }[] = [];
      if (horizontal) {
        const rowBand = rows.find((b) => (leading ? b.from === 0 : b.to === position));
        for (const colBand of cols) {
          if (colBand.to <= start || colBand.from >= end) continue;
          let width = 0;
          let inside = false;
          if (rowBand) {
            const cell = owner(rowBand, colBand.col);
            const side = leading ? 'Top' : 'Bottom';
            width = usedBorderWidth(cell, side, colBand.col, styles, metrics);
            inside = leading && width > 0;
            if (position > 0 && position === view.frozenHeight) {
              const freezeWidth =
                colBand.col <= pinned.cols
                  ? this.freezeCornerBottomWidth
                  : this.freezeTopBottomWidth;
              width = freezeWidth || width;
            }
            if (leading && !width) {
              width = this.columnHeaderBottomWidth;
            }
          }
          const offset = (inside ? width : -width) / 2;
          const from = Math.max(start, colBand.from);
          const to = Math.min(end, colBand.to);
          const last = segments.at(-1);
          if (last?.to === from && last.offset === offset) last.to = to;
          else segments.push({ from, to, offset });
        }
      } else {
        const colBand = cols.find((b) => (leading ? b.from === 0 : b.to === position));
        for (const rowBand of rows) {
          if (rowBand.to <= start || rowBand.from >= end) continue;
          let width = 0;
          let inside = false;
          if (colBand) {
            const cell = owner(rowBand, colBand.col);
            const side = leading ? 'Left' : 'Right';
            width = usedBorderWidth(cell, side, rowBand.row, styles, metrics);
            inside = leading && width > 0;
            if (position > 0 && position === view.frozenWidth) {
              const freezeWidth =
                rowBand.row <= pinned.rows
                  ? this.freezeCornerRightWidth
                  : this.freezeLeftRightWidth;
              width = freezeWidth || width;
            }
            if (leading && !width) {
              const header = S.renderedRows.get(rowBand.visual)?.firstElementChild;
              if (header) {
                const headerCell = header as GridCellElement;
                width =
                  headerCell._xlborderRight !== undefined ||
                  headerCell._xlborderRightParts?.parentNode === header ||
                  !this.hasCssEngine
                    ? usedBorderWidth(header, 'Right', 0, styles, metrics)
                    : this.defaultSeamWidth;
              }
            }
          }
          const offset = (inside ? width : -width) / 2;
          const from = Math.max(start, rowBand.from);
          const to = Math.min(end, rowBand.to);
          const last = segments.at(-1);
          if (last?.to === from && last.offset === offset) last.to = to;
          else segments.push({ from, to, offset });
        }
      }
      return segments;
    };
    return (x1, x2, y1, y2) => ({
      raster,
      top: edge(true, y1, x1, x2),
      bottom: edge(true, y2, x1, x2),
      left: edge(false, x1, y1, y2),
      right: edge(false, x2, y1, y2),
    });
  }
}
