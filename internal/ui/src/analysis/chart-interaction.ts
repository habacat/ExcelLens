import { labelPair, t as localize, withParen } from '../core/i18n.ts';
import { comparisonTitle } from './comparisons.ts';
import { formatAnalysisNumber } from './numbers.ts';
import type { ChartHitBox, ChartPaintResult, ChartPickHandler, ChartRenderSnapshot } from './chart-types.ts';

// Later shapes are painted over earlier ones and receive the pointer first.
export function chartHitAt(hit: readonly ChartHitBox[], x: number, y: number): ChartHitBox | null {
  for (let i = hit.length - 1; i >= 0; i--) {
    const box = hit[i];
    if (!box) continue;
    if (box.pie) {
      const dx = x - box.cx;
      const dy = y - box.cy;
      const rad = Math.hypot(dx, dy);
      const angle = Math.atan2(dy, dx);
      const aa = angle < box.from ? angle + Math.PI * 2 : angle;
      if (rad >= box.inner && rad <= box.r && aa >= box.from && aa <= box.to) return box;
    } else if (x >= box.x && x <= box.x + box.w && y >= box.y && y <= box.y + box.h) {
      return box;
    }
  }
  return null;
}

export function bindChartInteraction(
  canvas: HTMLCanvasElement,
  w: number,
  h: number,
  drawing: Extract<ChartPaintResult, { status: 'ok' }>,
  tip: HTMLElement | null,
  entry: ChartRenderSnapshot,
  onPick: ChartPickHandler | undefined,
  toggleSeries: (index: number) => void,
): (e: MouseEvent) => ChartHitBox | null {
  const { hit, points, series, label, seriesLabel } = drawing;
  const pick = (e: MouseEvent): ChartHitBox | null => {
    const rect = canvas.getBoundingClientRect();
    if (rect.width <= 0 || rect.height <= 0) return null;
    return chartHitAt(hit, (e.clientX - rect.left) * w / rect.width, (e.clientY - rect.top) * h / rect.height);
  };

  let lastKey = '';
  let lastEvent: MouseEvent | null = null;
  let tipWidth = 0;
  let pending = false;

  const applyHover = (e: MouseEvent): void => {
    const p = pick(e);
    const cursor = p ? 'pointer' : 'crosshair';
    if (canvas.style.cursor !== cursor) canvas.style.cursor = cursor;
    if (!tip) return;
    if (!p || p.legend) {
      if (!tip.hidden) tip.hidden = true;
      lastKey = '';
      return;
    }
    const key = `${p.row}:${p.col}:${p.tipText ?? ''}`;
    const point = points[p.row];
    const seriesName = series[p.col];
    if (!point || (seriesName === undefined && !p.tipText)) return;
    if (key !== lastKey || tip.hidden) {
      lastKey = key;
      if (p.tipText) {
        tip.textContent = p.tipText;
      } else if (seriesName !== undefined) {
        const cell = point.values[p.col];
        const display = formatAnalysisNumber(cell);
        const valueText = cell?.comparison
          ? withParen(display, comparisonTitle(cell))
          : cell?.exact && cell.exact !== display
            ? `${display}${localize('ui.charts.exactValue', { exact: cell.exact })}`
            : display;
        tip.textContent = `${label(point)} · ${labelPair(seriesLabel(seriesName), valueText)}`;
      }
      tip.hidden = false;
      tipWidth = tip.offsetWidth || tip.getBoundingClientRect().width || 0;
    }
    const rect = canvas.parentElement?.getBoundingClientRect();
    if (!rect) return;
    tip.style.left = `${Math.max(6, Math.min(rect.width - tipWidth - 6, e.clientX - rect.left + 12))}px`;
    tip.style.top = `${Math.max(6, e.clientY - rect.top - 28)}px`;
  };

  canvas.onclick = (e: MouseEvent): void => {
    const p = pick(e);
    if (!p) return;
    if (p.legend) {
      toggleSeries(p.seriesIndex);
      return;
    }
    const point = points[p.row];
    const seriesName = series[p.col] ?? '';
    if (point && !point.isOther && onPick) {
      onPick(point.keys, seriesName);
    }
  };
  canvas.onmousemove = (e: MouseEvent): void => {
    lastEvent = e;
    if (!entry.hoverFrame) {
      applyHover(e);
      pending = false;
      entry.hoverFrame = requestAnimationFrame(() => {
        entry.hoverFrame = 0;
        if (pending && lastEvent) {
          pending = false;
          applyHover(lastEvent);
        }
      });
    } else {
      pending = true;
    }
  };
  canvas.onmouseleave = (): void => {
    if (entry.hoverFrame && typeof cancelAnimationFrame === 'function') {
      cancelAnimationFrame(entry.hoverFrame);
    }
    entry.hoverFrame = 0;
    pending = false;
    lastEvent = null;
    lastKey = '';
    if (tip) tip.hidden = true;
  };
  return pick;
}
