/**
 * Canvas fallback style-tile layer used during fast scrolling before DOM rows
 * commit. Maintains a bounded LRU canvas tile pool keyed by layout/theme state.
 */
import { t as localize } from '../core/i18n.ts';
import type { MergeRange } from '../contracts/common.ts';
import type { CellData, RowData, VisualStyle } from '../contracts/workbook.ts';
import { beginActivity } from '../core/activity.ts';
import { requireEl } from '../core/dom.ts';
import type { Geometry } from './geometry.ts';
import { paintMissingCells, type PaintMissingTheme } from './grid-backdrop.ts';
import type { GridAppearance } from './grid-appearance.ts';
import type { ViewportRequest, WorkbookState } from './state.ts';
import { isTableHeader } from './table-headers.ts';
import { viewportCoversVisible, type TileCache } from './viewport-cache.ts';
import type { ScrollMotion, VirtualScroll } from './virtual-scroll.ts';

interface CachedCanvasTile {
  readonly canvas: HTMLCanvasElement;
  readonly y: number;
  readonly minVisual: number;
  readonly maxVisual: number;
  readonly firstCol: number;
  readonly lastCol: number;
  dirty: boolean;
}

interface CanvasThemePalette extends PaintMissingTheme {
  readonly key: string;
  readonly tableHead: string;
  readonly band: string;
}

export interface ViewportFallbackEditProjector {
  readonly active: boolean;
  project(sheet: string, ref: string, cell: CellData | undefined): CellData | null | undefined;
}

export interface ViewportFallbackDeps {
  readonly state: WorkbookState;
  readonly geometry: Geometry;
  readonly motion: ScrollMotion;
  readonly virtualScroll: VirtualScroll;
  readonly tiles: TileCache;
  readonly appearance: GridAppearance;
  readonly colName: (col: number) => string;
  readonly editGrid: () => ViewportFallbackEditProjector | undefined;
  readonly rowHeadWidth: () => number;
  readonly headerHeight: () => number;
  readonly rowAtOffset: (offset: number) => number;
  readonly colAtOffset: (offset: number) => number;
  readonly sourceRowTop: (row: number) => number;
  readonly colWidth: (col: number) => number;
  readonly colLeft: (col: number) => number;
  readonly rowHeight: (row: number) => number;
  readonly rowTop: (row: number) => number;
  readonly nextVisibleRow: (row: number) => number;
  readonly rowVisible: (row: number) => boolean;
  readonly activeMerge: (row: number, col: number) => MergeRange | null;
  readonly domReady: () => boolean;
  readonly scheduleStylePaint: () => void;
}

export interface ViewportTileDirtyBounds {
  readonly displayStart: number;
  readonly displayEnd: number;
  readonly startCol: number;
  readonly endCol: number;
}

export class ViewportFallbackLayer {
  private readonly d: ViewportFallbackDeps;
  private palette: CanvasThemePalette | null = null;
  private readonly tiles = new Map<string, CachedCanvasTile>();
  private idleRelease = 0;
  private identity = '';
  private lastStyles: readonly VisualStyle[] | null = null;
  private stylesVersion = 0;

  constructor(deps: ViewportFallbackDeps) {
    this.d = deps;
  }

  private canvasTheme(): CanvasThemePalette {
    const root = document.documentElement;
    const key = root.getAttribute('data-reading-preset') ?? '';
    if (this.palette?.key === key) return this.palette;
    const css = getComputedStyle(root);
    const color = (name: string): string => css.getPropertyValue(name).trim();
    const paper = color('--grid-paper');
    const surface = color('--grid-head');
    this.palette = {
      key,
      paper,
      surface,
      neutral: `color-mix(in srgb, ${paper} 50%, ${surface})`,
      line: color('--grid-line-color'),
      muted: color('--grid-head-ink'),
      tableHead: color('--grid-accent-soft'),
      band: color('--grid-band'),
      dark: root.getAttribute('data-reading-tone') === 'dark',
    };
    return this.palette;
  }

  markDirty(bounds: ViewportTileDirtyBounds): void {
    for (const tile of this.tiles.values()) {
      if (
        bounds.displayEnd >= tile.minVisual &&
        bounds.displayStart <= tile.maxVisual &&
        bounds.endCol >= tile.firstCol &&
        bounds.startCol <= tile.lastCol
      ) {
        tile.dirty = true;
      }
    }
  }

  private releaseTiles(host: HTMLElement): void {
    clearTimeout(this.idleRelease);
    this.idleRelease = 0;
    for (const { canvas } of this.tiles.values()) canvas.width = 0;
    this.tiles.clear();
    host.replaceChildren();
    this.identity = '';
  }

  paint(req: ViewportRequest | null): void {
    const {
      state: S,
      geometry,
      motion,
      virtualScroll,
      tiles,
      appearance,
      colName,
      editGrid,
      rowHeadWidth,
      headerHeight,
      rowAtOffset,
      colAtOffset,
      sourceRowTop,
      colWidth,
      colLeft,
      rowHeight,
      rowTop,
      nextVisibleRow,
      rowVisible,
      activeMerge,
      scheduleStylePaint,
    } = this.d;
    const host = requireEl('viewportFallback');
    if (!req) {
      cancelAnimationFrame(S.fallbackFrame);
      S.fallbackFrame = 0;
      this.releaseTiles(host);
      this.lastStyles = null;
      S.viewportActivity?.end();
      S.viewportActivity = null;
      host.hidden = true;
      return;
    }
    if (viewportCoversVisible(S.window, req)) {
      S.viewportActivity?.end();
      S.viewportActivity = null;
      if (this.d.domReady() && S.renderedRows.size) {
        host.hidden = true;
        if (this.tiles.size && !this.idleRelease) {
          this.idleRelease = window.setTimeout(() => this.releaseTiles(host), 250);
        }
        return;
      }
    } else {
      S.viewportActivity ??= beginActivity(localize('ui.viewportPipeline.readingVisibleAreas'), {
        slot: 'viewportActivitySlot',
      });
    }
    clearTimeout(this.idleRelease);
    this.idleRelease = 0;
    const pos = req.position;
    const vw = pos?.w ?? 0;
    const vh = pos?.h ?? 0;
    if (!pos || !vw || !vh) return;
    const { x, y, pw, ph } = pos;
    const physical = pos.physical ?? requireEl('grid').scrollTop;
    const pinned = pos.pinned ?? { rows: 0, cols: 0 };
    const theme = this.canvasTheme();
    const hh = headerHeight();
    const rhWidth = rowHeadWidth();
    const cap = 4 * 1024 * 1024;
    const ratio = Math.min(2, window.devicePixelRatio || 1, Math.sqrt((cap * 0.48) / (vw * vh)));
    const pixelW = Math.max(1, Math.ceil((vw * ratio) / 3));
    const pixelH = Math.max(1, Math.ceil((vh * ratio) / 3));
    const tw = pixelW / ratio;
    const th = pixelH / ratio;
    const slots = Math.max(1, Math.min(48, Math.floor(cap / (pixelW * pixelH))));
    if (this.lastStyles !== S.styles) {
      if (this.lastStyles !== null) this.stylesVersion++;
      this.lastStyles = S.styles;
    }
    const identity = [
      req.context,
      req.filterId,
      req.viewId,
      req.excludeThroughRow,
      S.zoom,
      geometry.version,
      S.showStyles,
      this.stylesVersion,
      S.sourceGridLines,
      S.textHeaderRevision,
      theme.key,
      rhWidth,
      pw,
      ph,
      ratio,
      pixelW,
      pixelH,
    ].join('|');
    if (this.identity !== identity) {
      this.releaseTiles(host);
      this.identity = identity;
    }
    const lead = motion.predict(vw, vh, performance.now());
    const firstX = Math.floor(x / tw);
    const firstY = Math.floor(y / th);
    const endX = Math.floor((x + vw - 0.01) / tw);
    const endY = Math.floor((y + vh - 0.01) / th);
    const fromX = Math.max(0, Math.floor((x - Math.min(vw * 1.5, lead.x[0])) / tw));
    const toX = Math.floor((x + vw + Math.min(vw * 1.5, lead.x[1])) / tw);
    const fromY = Math.max(0, Math.floor((y - Math.min(vh * 2, lead.y[0])) / th));
    const toY = Math.floor((y + vh + Math.min(vh * 2, lead.y[1])) / th);
    const desired: {
      readonly tx: number;
      readonly ty: number;
      readonly key: string;
      readonly visible: boolean;
      readonly d: number;
    }[] = [];
    for (let ty = fromY; ty <= toY; ty++) {
      for (let tx = fromX; tx <= toX; tx++) {
        const dx = Math.max(firstX - tx, 0, tx - endX);
        const dy = Math.max(firstY - ty, 0, ty - endY);
        const behindX = motion.vx > 0 ? tx < firstX : motion.vx < 0 && tx > endX;
        const behindY = motion.vy > 0 ? ty < firstY : motion.vy < 0 && ty > endY;
        desired.push({
          tx,
          ty,
          key: `${tx},${ty}`,
          visible: !dx && !dy,
          d: dx * dx + dy * dy + (behindX ? dx : 0) + (behindY ? dy : 0),
        });
      }
    }
    desired.sort((a, b) => a.d - b.d);
    desired.length = Math.min(slots, desired.length);
    const wanted = new Set(desired.map((t) => t.key));
    const spares: HTMLCanvasElement[] = [];
    for (const [key, tile] of this.tiles) {
      if (!wanted.has(key)) {
        this.tiles.delete(key);
        tile.canvas.remove();
        spares.push(tile.canvas);
      } else if (virtualScroll.scale !== 1) {
        tile.canvas.style.top = `${virtualScroll.rowPosition(tile.y, physical)}px`;
      }
    }
    const started = performance.now();
    const lookup = tiles.reader(req);
    const offset = S.filtered ? ph : 0;
    const editor = editGrid();
    const styleFor = (
      record: { readonly cell: CellData | undefined; readonly row: RowData | undefined },
      c: number,
      r: number,
    ): VisualStyle => {
      const sheet = S.sheet ?? '';
      const data =
        editor?.active && record.row
          ? (editor.project(sheet, `${colName(c)}${record.row.number}`, record.cell) ?? undefined)
          : record.cell;
      if (!theme.dark && record.row && isTableHeader(S.autoFilter)) {
        if (record.row.number === S.autoFilter.row) return { background: theme.tableHead };
        if (record.row.number > S.autoFilter.row && (r - S.autoFilter.row) % 2 === 0) {
          return { background: theme.band };
        }
      }
      return appearance.visualForBorder(data, record.row);
    };
    let deferred = false;
    for (const { key, tx, ty, visible } of desired) {
      const old = this.tiles.get(key);
      if (old && !old.dirty) continue;
      if (!visible && performance.now() - started >= 6) {
        deferred = true;
        break;
      }
      const left = tx * tw;
      const top = ty * th;
      const canvas = old?.canvas ?? spares.pop() ?? document.createElement('canvas');
      if (canvas.width !== pixelW) canvas.width = pixelW;
      if (canvas.height !== pixelH) canvas.height = pixelH;
      const ctx = canvas.getContext('2d', { alpha: true });
      if (!ctx) continue;
      ctx.setTransform(ratio, 0, 0, ratio, 0, 0);
      ctx.clearRect(0, 0, tw, th);
      if (!old) {
        canvas.className = 'viewport-fallback';
        canvas.style.width = `${tw}px`;
        canvas.style.height = `${th}px`;
        canvas.style.left = `${left}px`;
        canvas.style.top = `${virtualScroll.rowPosition(top, physical)}px`;
      }
      const minVisual = rowAtOffset(Math.max(0, top - hh - offset));
      const maxVisual = Math.min(
        S.filtered ? S.filterTotal : S.maxRow,
        rowAtOffset(top + th - hh - offset),
      );
      const firstCol = Math.max(1, colAtOffset(Math.max(0, left - rhWidth)));
      const lastCol = Math.min(S.maxCol, colAtOffset(left + tw - rhWidth));
      const colsToPaint: number[] = [];
      for (
        let c = req.colOrder ? req.colOrder.next(firstCol) : firstCol;
        c && c <= lastCol;
        c = req.colOrder ? req.colOrder.next(c + 1) : c + 1
      ) {
        colsToPaint.push(c);
      }
      paintMissingCells({
        ctx,
        pinned,
        top: Math.max(0, hh + ph - top),
        left: Math.max(0, rhWidth + pw - left),
        minVisual,
        maxVisual,
        colsToPaint,
        scrollLeft: left,
        w: tw,
        h: th,
        hh,
        rowHead: rhWidth,
        state: S,
        scrollTop: top,
        sourceRowTop,
        colWidth,
        colLeft,
        rowHeight,
        rowTop,
        nextVisibleRow,
        rowVisible,
        lookup,
        mergeAt: activeMerge,
        theme,
        styleFor,
      });
      if (!old) host.append(canvas);
      this.tiles.set(key, {
        canvas,
        y: top,
        minVisual,
        maxVisual,
        firstCol,
        lastCol,
        dirty: false,
      });
    }
    for (const canvas of spares) canvas.width = 0;
    host.hidden = false;
    if (deferred) scheduleStylePaint();
  }
}
