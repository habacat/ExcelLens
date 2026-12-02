import type { MergeRange } from '../contracts/common.ts';
import { requireEl } from '../core/dom.ts';
import { usedBorderWidth } from './grid-borders.ts';
import type { RangeFrameView, SeamEdges, SeamSegment } from './range-frame.ts';
import type { WorkbookState } from './state.ts';

// Align selection outlines to the borders actually painted by grid and frozen cells.
export class SelectionSeams {
  private selectionRasterRatio = 0;
  private selectionRasterStep = 1;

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
    if (ratio !== this.selectionRasterRatio) {
      this.selectionRasterStep =
        parseFloat(getComputedStyle(layer, '::before').borderTopWidth) || 1 / ratio;
      this.selectionRasterRatio = ratio;
    }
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
            width = usedBorderWidth(cell, side, colBand.col, styles);
            inside = leading && width > 0;
            if (position > 0 && position === view.frozenHeight) {
              const paneId = colBand.col <= pinned.cols ? 'freezeCorner' : 'freezeTop';
              width = usedBorderWidth(requireEl(paneId), 'Bottom', 0, styles) || width;
            }
            if (leading && !width) {
              width = usedBorderWidth(requireEl('columnHeaders'), 'Bottom', 0, styles);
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
            width = usedBorderWidth(cell, side, rowBand.row, styles);
            inside = leading && width > 0;
            if (position > 0 && position === view.frozenWidth) {
              const paneId = rowBand.row <= pinned.rows ? 'freezeCorner' : 'freezeLeft';
              width = usedBorderWidth(requireEl(paneId), 'Right', 0, styles) || width;
            }
            if (leading && !width) {
              const header = S.renderedRows.get(rowBand.visual)?.firstElementChild;
              width = usedBorderWidth(header, 'Right', 0, styles);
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
