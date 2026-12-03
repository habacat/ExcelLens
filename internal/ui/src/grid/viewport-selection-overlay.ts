/**
 * Selection highlight classes, range perimeter frames, crosshair tails,
 * formula-reference overlays, and visible cell-rect projection across panes.
 */
import type { MergeRange, SelectionArea } from '../contracts/common.ts';
import { byId, requireEl } from '../core/dom.ts';
import { selectionFill, type CellPresenter } from './cell-view.ts';
import { conditionalColor } from './conditional.ts';
import { readGridClientSize } from './freeze.ts';
import { MultiSelection } from './multi-selection.ts';
import {
  paintCrosshairTails,
  paintRangeFrames as paintRangeFrameBoxes,
  type FrameArea,
  type RangeFrameView,
  type SeamEdges,
} from './range-frame.ts';
import { SelectionSeams } from './selection-seams.ts';
import type { GridCellElement } from './state.ts';
import type {
  ReferenceOverlayArea,
  ViewportPipelineDeps,
  VisibleRectInfo,
} from './viewport-types.ts';

export interface ViewportSelectionOverlayDeps {
  readonly d: ViewportPipelineDeps;
  readonly cellPresenter: CellPresenter;
  readonly rowHeadWidth: () => number;
  readonly headerHeight: () => number;
  readonly getVirtualScrollTop: () => number;
  readonly sourceRowTop: (row: number) => number;
  readonly rowTop: (row: number) => number;
  readonly colLeft: (col: number) => number;
  readonly colTotal: (count: number) => number;
  readonly sheetHeight: (count: number) => number;
  readonly rowVisible: (row: number) => boolean;
  readonly activeMerge: (row: number, col: number) => MergeRange | null;
}

export class ViewportSelectionOverlay {
  private readonly o: ViewportSelectionOverlayDeps;
  private readonly selectionSeams = new SelectionSeams();

  constructor(deps: ViewportSelectionOverlayDeps) {
    this.o = deps;
  }

  paintRangeCell(
    node: GridCellElement,
    row: number,
    col: number,
    visual: number,
    list: readonly SelectionArea[] = MultiSelection.areas(this.o.d.S),
  ): void {
    const { S, panels } = this.o.d;
    if (panels.editCopy?.grid.active && S.sheet) {
      panels.editCopy.grid.ranges.paintCut(node, S.sheet, row, col);
    }
    const through = S.filtered ? S.selectedFrozenThrough || 0 : 0;
    const inside = list.some((area) =>
      MultiSelection.contains(area, row, col, visual, S.filtered, through),
    );
    if (inside) {
      const style = this.o.cellPresenter.style(node._xlModel, node._xlRowStyle) ?? {};
      const foreground =
        S.showFormulas && node._xlModel?.hasFormula
          ? '#315d8b'
          : S.showStyles
            ? conditionalColor(node._xlModel, style)
            : undefined;
      const colorKey = `${style.background ?? ''}|${foreground ?? ''}`;
      if (node._xlRangeColor !== colorKey) {
        node._xlRangeColor = colorKey;
        node.style.setProperty('--range-fill', selectionFill(style.background, foreground));
      }
    }
    if (node._xlInRange !== inside) {
      node._xlInRange = inside;
      node.classList.toggle('range-cell', inside);
    }
  }

  scheduleRangeFrames(): void {
    const { S } = this.o.d;
    if (S.rangeFrameRaf) return;
    S.rangeFrameRaf = requestAnimationFrame(() => {
      S.rangeFrameRaf = 0;
      this.paintRangeFrames();
    });
  }

  paintRangeFrames(areas: readonly SelectionArea[] = MultiSelection.areas(this.o.d.S)): void {
    const { S, crosshairCell, getFrozenPanes, visibleReferenceAreas, panels } = this.o.d;
    if (S.rangeFrameRaf) {
      cancelAnimationFrame(S.rangeFrameRaf);
      S.rangeFrameRaf = 0;
    }
    const layer = requireEl('rangeFrames');
    const visible = S.indexReady || S.previewOnly;
    const rangeAreas = areas;
    layer.parentElement?.classList.toggle('has-range', visible && rangeAreas.length > 0);
    const single = visible && !rangeAreas.length ? S.selected : null;
    const hasCrosshair = visible && (rangeAreas.length > 0 || Boolean(S.selected));
    const tails = requireEl('crosshairTails');
    tails.hidden = !hasCrosshair;
    layer.parentElement?.classList.toggle('has-cell-selection', Boolean(single));
    let frameAreas: readonly SelectionArea[] = rangeAreas;
    if (single) {
      const merge = this.o.activeMerge(single.row, single.col);
      frameAreas = [
        {
          row1: merge?.row ?? single.row,
          col1: merge?.col ?? single.col,
          row2: merge?.endRow ?? single.row,
          col2: merge?.endCol ?? single.col,
          visual1: S.selectedVisualIndex,
          visual2: S.selectedVisualIndex,
        },
      ];
    }
    const references = byId('formulaEntryFrames');
    const refs: ReferenceOverlayArea[] =
      visible && panels.editCopy?.grid.active && S.sheet
        ? [...panels.editCopy.grid.entry.areas(S.sheet)]
        : [];
    if (visible && panels.editCopy?.grid.active && panels.editCopy.grid.fillHandle?.area) {
      refs.push(panels.editCopy.grid.fillHandle.area);
    }
    if (
      !layer.childElementCount &&
      !frameAreas.length &&
      !references?.childElementCount &&
      !refs.length
    ) {
      return;
    }
    const pinned = S.indexReady ? getFrozenPanes().effective() : { rows: 0, cols: 0 };
    const grid = requireEl('grid');
    const gridSize = readGridClientSize(grid);
    const frozenHeight = this.o.sourceRowTop(pinned.rows + 1);
    let seamsFn: ((x1: number, x2: number, y1: number, y2: number) => SeamEdges) | null = null;
    const view: RangeFrameView = {
      width: gridSize.width,
      height: gridSize.height,
      left: grid.scrollLeft,
      top: this.o.getVirtualScrollTop(),
      header: this.o.headerHeight(),
      rowHead: this.o.rowHeadWidth(),
      frozenWidth: this.o.colLeft(pinned.cols + 1),
      frozenHeight,
      colLeft: (c) => this.o.colLeft(c),
      rowBounds: (row, visual = row) =>
        S.filtered && row > pinned.rows
          ? [frozenHeight + this.o.rowTop(visual), frozenHeight + this.o.rowTop(visual + 1)]
          : [this.o.sourceRowTop(row), this.o.sourceRowTop(row + 1)],
      seams: (x1, x2, y1, y2) => {
        seamsFn ??= this.selectionSeams.measure(
          S,
          getFrozenPanes().cells,
          this.o.d.colName,
          (r) => this.o.rowVisible(r),
          (r, c) => this.o.activeMerge(r, c),
          view,
          pinned,
        );
        return seamsFn(x1, x2, y1, y2);
      },
    };
    paintRangeFrameBoxes(layer, visible ? frameAreas : [], view);
    if (hasCrosshair) {
      let tailAreas: readonly SelectionArea[];
      if (single) {
        const focus = crosshairCell() ?? single;
        const visual = S.filtered ? S.selectedVisualIndex : focus.row;
        const showRow = !S.filtered || focus.row <= pinned.rows || visual > 0;
        tailAreas = [
          {
            row1: showRow ? focus.row : 0,
            row2: showRow ? focus.row : 0,
            col1: focus.col,
            col2: focus.col,
            visual1: visual,
            visual2: visual,
          },
        ];
      } else if (S.wholeRowSelected && S.selected) {
        const visual = S.filtered ? S.selectedVisualIndex : S.selected.row;
        const showRow = !S.filtered || S.selected.row <= pinned.rows || visual > 0;
        tailAreas = [
          {
            row1: showRow ? S.selected.row : 0,
            row2: showRow ? S.selected.row : 0,
            col1: 0,
            col2: 0,
            visual1: visual,
            visual2: visual,
          },
        ];
      } else {
        tailAreas = rangeAreas;
      }
      paintCrosshairTails(
        tails,
        tailAreas,
        view,
        this.o.colTotal(S.maxCol),
        this.o.sheetHeight(S.filtered ? S.filterTotal : S.maxRow),
      );
    }
    if (references && (refs.length || references.childElementCount)) {
      const shown: readonly FrameArea[] = visibleReferenceAreas
        ? visibleReferenceAreas(refs, S.filtered, pinned.rows, S.rowNumberByVisual, (r, c) =>
            this.o.activeMerge(r, c),
          )
        : refs.map((r) => ({ ...r, visual1: r.visual1 ?? 0, visual2: r.visual2 ?? 0 }));
      paintRangeFrameBoxes(references, shown, view, 2);
    }
  }

  applySelectionClasses(): void {
    const { S, mergedCells, crosshairCell, getFrozenPanes, panels } = this.o.d;
    ++S.decorVersion;
    panels.selectionQuick?.changed();
    panels.transposeCenter?.changed();
    panels.cellExplanation?.changed();
    panels.profileCenter?.changed();
    const old = S.lastHighlight;
    const areas = MultiSelection.areas(S);
    const focus = crosshairCell();
    const hl = MultiSelection.highlight(S, focus, areas);
    const selectedCol = hl.singleCol;
    const anchorCol = S.selected?.col ?? 0;
    const selectedRef = S.selected?.ref ?? '';
    const multiCol = old.hadMultiCol || hl.hasMultiCol;

    // Batch all DOM class/style writes first before painting range frames.
    for (const [visual, row] of S.renderedRows) {
      const rowNumber = Number(row.dataset.row);
      const active = hl.hasRow(rowNumber, visual);
      row.classList.toggle('active-row', active);
      row.classList.toggle('whole-row-selected', S.wholeRowSelected && rowNumber === S.selected?.row);
      const cells = row._xlCells;
      if (!cells) continue;
      if (multiCol) {
        for (const [col, cell] of cells) cell.classList.toggle('active-column', hl.hasCol(col));
      } else {
        if (old.col && old.col !== selectedCol) cells.get(old.col)?.classList.remove('active-column');
        if (selectedCol) cells.get(selectedCol)?.classList.add('active-column');
      }
      if (old.ref && old.ref !== selectedRef) {
        const previous = cells.get(old.anchorCol);
        if (previous?.dataset.ref === old.ref) previous.classList.remove('selected');
      }
      if (rowNumber === S.selected?.row) cells.get(anchorCol)?.classList.add('selected');
    }
    if (mergedCells.root && old.key !== hl.key) {
      for (const node of document.getElementsByClassName('merged-cell')) {
        if (node instanceof HTMLElement) {
          mergedCells.paintCrosshair(
            node,
            hl.mergeTarget,
            (c) => this.o.colLeft(c),
            (r) => this.o.rowTop(r),
          );
        }
      }
    }
    const frozenPanes = getFrozenPanes();
    const hasFreeze = S.freeze.rows > 0 || S.freeze.cols > 0 || frozenPanes.cells.size > 0;
    const pinnedCells = hasFreeze
      ? [...document.querySelectorAll<HTMLDivElement>('.grid-region .pinned-cell')]
      : [];
    for (const node of pinnedCells) {
      const row = Number(node.dataset.row);
      const col = Number(node.dataset.col);
      const visual = Number(node.dataset.visualIndex) || row;
      node.classList.toggle('selected', node.dataset.ref === selectedRef);
      node.classList.toggle('crosshair-row', hl.hasRow(row, visual));
      node.classList.toggle('active-column', hl.hasCol(col));
    }
    if (old.hadRange || areas.length) {
      for (const [visual, row] of S.renderedRows) {
        for (const [col, cell] of row._xlCells ?? []) {
          this.paintRangeCell(cell, Number(row.dataset.row), col, visual, areas);
        }
      }
      for (const node of pinnedCells) {
        this.paintRangeCell(
          node,
          Number(node.dataset.row),
          Number(node.dataset.col),
          Number(node.dataset.visualIndex),
          areas,
        );
      }
    }
    if (multiCol) {
      for (const node of document.querySelectorAll<HTMLElement>('.grid-region .column-head[data-col]')) {
        node.classList.toggle('active', hl.hasCol(Number(node.dataset.col)));
      }
    } else {
      if (old.col && old.col !== selectedCol) {
        for (const node of document.querySelectorAll(
          `.grid-region .column-head[data-col="${old.col}"]`,
        )) {
          node.classList.remove('active');
        }
      }
      if (selectedCol) {
        for (const node of document.querySelectorAll(
          `.grid-region .column-head[data-col="${selectedCol}"]`,
        )) {
          node.classList.add('active');
        }
      }
    }
    if (hasFreeze) {
      for (const node of document.querySelectorAll<HTMLElement>('.grid-region .pinned-row-head')) {
        const r = Number(node.dataset.row);
        node.classList.toggle('active', hl.hasRow(r, r));
      }
    }
    S.lastHighlight = {
      key: hl.key,
      col: selectedCol,
      hadMultiCol: hl.hasMultiCol,
      anchorCol,
      ref: selectedRef,
      hadRange: areas.length > 0,
    };
    this.paintRangeFrames(areas);
  }

  inSelectedRange(row: number, col: number, visualIndex = 0): boolean {
    const { S, getFrozenPanes } = this.o.d;
    const through = S.filtered ? getFrozenPanes().effective().rows : 0;
    return MultiSelection.areas(S).some((area) =>
      MultiSelection.contains(area, row, col, visualIndex, S.filtered, through),
    );
  }

  traceVisibleRect(
    node: Element,
    forEditor: true,
  ): (VisibleRectInfo & {
    readonly viewport: {
      readonly left: number;
      readonly top: number;
      readonly right: number;
      readonly bottom: number;
    };
  }) | null;
  traceVisibleRect(node: Element, forEditor?: false): VisibleRectInfo | null;
  traceVisibleRect(node: Element, forEditor = false): VisibleRectInfo | null {
    const { S, getFrozenPanes } = this.o.d;
    const grid = requireEl('grid');
    if (!S.indexReady || grid.inert) return null;
    const row = node.closest<HTMLElement & { _xlSheetEpoch?: number }>('.grid-row');
    if (row && row._xlSheetEpoch !== S.sheetEpoch) return null;
    const rect = node.getBoundingClientRect();
    if (!rect.width || !rect.height) return null;
    const g = grid.getBoundingClientRect();
    const gridSize = readGridClientSize(grid);
    const p = getFrozenPanes().effective();
    const fw = this.o.colLeft(p.cols + 1);
    const fh = this.o.sourceRowTop(p.rows + 1);
    const hh = this.o.headerHeight();
    const rh = this.o.rowHeadWidth();
    let left = g.left + rh + fw;
    let top = g.top + hh + fh;
    let right = g.left + gridSize.width;
    let bottom = g.top + gridSize.height;
    let pane: 'body' | 'corner' | 'top' | 'left' = 'body';
    if (node.closest('#freezeCorner')) {
      pane = 'corner';
      left = g.left + rh;
      top = g.top + hh;
      right = left + fw;
      bottom = top + fh;
    } else if (node.closest('#freezeTop')) {
      pane = 'top';
      top = g.top + hh;
      bottom = top + fh;
    } else if (node.closest('#freezeLeft')) {
      pane = 'left';
      left = g.left + rh;
      right = left + fw;
    }
    const visible: VisibleRectInfo = {
      left: Math.max(left, rect.left),
      top: Math.max(top, rect.top),
      right: Math.min(right, rect.right),
      bottom: Math.min(bottom, rect.bottom),
      pane,
    };
    if (visible.right <= visible.left || visible.bottom <= visible.top) return null;
    if (forEditor) {
      visible.viewport = {
        left,
        top,
        right: g.left + gridSize.width,
        bottom: g.top + gridSize.height,
      };
    }
    return visible;
  }
}
