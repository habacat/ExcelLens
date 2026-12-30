import type { ConditionalPresentation } from '../contracts/workbook.ts';

type Icon = NonNullable<ConditionalPresentation['icon']>;
type Bar = NonNullable<ConditionalPresentation['bar']>;

const green = '#56a484', yellow = '#f6bb3e', red = '#dc5838', gray = '#888888';
const iconCache = new Map<string, string>();

// Build-time HTML snapshots use the same geometry as the viewport.
export const iconFamilies = [
  '3Arrows', '3ArrowsGray', '3Flags', '3TrafficLights1', '3TrafficLights2', '3Signs',
  '3Symbols', '3Symbols2', '4Arrows', '4ArrowsGray', '4RedToBlack', '4Rating',
  '4TrafficLights', '5Arrows', '5ArrowsGray', '5Rating', '5Quarters', '3Stars',
  '3Triangles', '5Boxes',
];

// Only built-in shapes are emitted. No workbook string becomes SVG markup.
export function conditionalIconImage(icon: Icon): string {
  const { set, index: i } = icon;
  const size = Number(set[0]);
  if (!Number.isInteger(i) || ![3, 4, 5].includes(size) || i < 0 || i >= size) return '';
  const key = `${set}.${i}`;
  const cached = iconCache.get(key);
  if (cached) return cached;
  const level = i / (size - 1);
  const color = level === 0 ? red : level === 1 ? green : yellow;
  const circle = (fill: string) => `<circle cx="8" cy="8" r="6.6" fill="${fill}"/>`;
  const rect = (x: number, y: number, w: number, h: number, fill: string) =>
    `<rect x="${x}" y="${y}" width="${w}" height="${h}" rx=".55" fill="${fill}"/>`;
  let body = '';
  switch (set) {
    case '3Arrows': case '4Arrows': case '5Arrows':
    case '3ArrowsGray': case '4ArrowsGray': case '5ArrowsGray': {
      const angle = size === 4 ? [180, 135, 45, 0][i] : 180 * (1 - level);
      body = `<path fill="${set.endsWith('Gray') ? gray : color}" transform="rotate(${angle} 8 8)" d="M8 1 15 8H10V15H6V8H1Z"/>`;
      break;
    }
    case '3Flags':
      body = `<path stroke="#515151" stroke-width="1.5" d="M2.5 1v14"/><path fill="${color}" d="M3 2C7 0 9 5 14 2V10C9 13 7 8 3 10Z"/>`;
      break;
    case '3TrafficLights1': case '4TrafficLights': case '4RedToBlack': {
      const fill = set === '4RedToBlack' ? ['#222', '#707070', '#b05555', red][i]
        : set === '4TrafficLights' ? ['#505050', red, yellow, green][i] : color;
      body = circle(fill ?? color);
      break;
    }
    case '3TrafficLights2':
      body = rect(1.75, .5, 12.5, 15, '#333') + `<circle cx="8" cy="8" r="5" fill="${color}"/>`;
      break;
    case '3Signs':
      body = i === 0 ? `<path fill="${red}" d="M5 1H11L15 5V11L11 15H5L1 11V5Z"/>`
        : i === 1 ? `<path fill="${yellow}" d="M8 1 15 14H1Z"/>` : circle(green);
      break;
    case '3Symbols': case '3Symbols2': {
      const mark = ['M4 4 12 12M12 4 4 12', 'M8 3.7V8.7M8 12v.2', 'M3.5 8 7 11.5 12.5 4.5'][i];
      const round = set === '3Symbols';
      body = (round ? circle(color) : '') +
        `<path d="${mark}" fill="none" stroke="${round ? 'white' : color}" stroke-opacity="1" stroke-width="${round ? 2.2 : 3}" stroke-linecap="round" stroke-linejoin="round"/>`;
      break;
    }
    case '3Triangles':
      body = i === 1 ? rect(2, 6.5, 12, 3, yellow)
        : `<path fill="${color}" d="${i === 0 ? 'M1 4H15L8 12Z' : 'M1 12H15L8 4Z'}"/>`;
      break;
    case '4Rating': case '5Rating':
      for (let k = 0; k < 4; k++) {
        body += rect(1 + k * 3.7, 11 - k * 3, 2.7, 4 + k * 3, k < i + (size === 4 ? 1 : 0) ? '#424242' : '#ddd');
      }
      break;
    case '5Quarters':
      body = circle(i === 4 ? '#4d4d4d' : 'white');
      if (i > 0 && i < 4) {
        body += `<path fill="#4d4d4d" d="M8 8V1.4A6.6 6.6 0 ${i === 3 ? 1 : 0} 1 ${['', '14.6 8', '8 14.6', '1.4 8'][i]}Z"/>`;
      }
      break;
    case '5Boxes':
      for (let k = 0; k < 4; k++) {
        body += rect(k % 2 ? 8.4 : 1, k < 2 ? 8.4 : 1, 6.6, 6.6, k < i ? '#477fb6' : '#ccc');
      }
      break;
    case '3Stars':
      body = `<linearGradient id="s"><stop offset="${level}" stop-color="${yellow}"/><stop offset="${level}" stop-color="white"/></linearGradient>` +
        '<path fill="url(#s)" d="M8 .7 10.1 5.6 15.6 6 11.4 9.6 12.7 15 8 12.1 3.3 15 4.6 9.6 .4 6 5.9 5.6Z"/>';
      break;
    default: return '';
  }
  const svg = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 16 16" stroke="#222" stroke-opacity=".55" stroke-width=".65" stroke-linejoin="round">${body}</svg>`;
  const image = `url("data:image/svg+xml,${encodeURIComponent(svg)}")`;
  iconCache.set(key, image);
  return image;
}

function color(value: string | undefined): string {
  return value && /^#[0-9a-f]{6}$/i.test(value) ? value : '';
}

function fraction(x: number): number {
  return Number.isFinite(x) ? Math.min(1, Math.max(0, x)) : 0;
}

// Rich clipboard HTML may be pasted into a browser or a spreadsheet. Keep
// the original text node and use only safe, locally constructed backgrounds.
export function clipboardGraphics(p: ConditionalPresentation): string[] {
  const layers: string[] = [];
  const parts: string[] = [];
  const icon = p.icon && conditionalIconImage(p.icon);
  if (icon) {
    parts.push('padding-left:20px');
    layers.push(`${icon} left 2px center / 16px 16px no-repeat`);
  }
  if (p.bar && color(p.bar.color)) {
    const bar = p.bar;
    const a = fraction(bar.start), b = fraction(bar.end);
    const lo = Math.min(a, b) * 100, hi = Math.max(a, b) * 100;
    if (color(bar.axisColor)) {
      const pos = fraction(bar.axis ?? 0) * 100;
      layers.push(`linear-gradient(to right,transparent ${pos}%,${bar.axisColor} ${pos}% calc(${pos}% + 1px),transparent calc(${pos}% + 1px))`);
    }
    const left = bar.gradient && a > b ? `${bar.color}18` : bar.color;
    const right = bar.gradient && a < b ? `${bar.color}18` : bar.color;
    layers.push(`linear-gradient(to right,transparent ${lo}%,${left} ${lo}%,${right} ${hi}%,transparent ${hi}%)`);
  }
  if (layers.length) parts.push(`background:${layers.join(',')}`);
  return parts;
}

function paintBar(node: HTMLElement, bar: Bar): void {
  const start = fraction(bar.start), end = fraction(bar.end);
  const fill = color(bar.color);
  if (!fill) return;
  node.classList.add('cf-with-bar');
  if (end !== start) {
    const shape = document.createElement('span');
    shape.className = 'cf-bar';
    shape.style.left = `${Math.min(start, end) * 100}%`;
    shape.style.width = `${Math.abs(end - start) * 100}%`;
    shape.style.background = bar.gradient
      ? `linear-gradient(to ${end > start ? 'right' : 'left'}, ${fill}, ${fill}18)`
      : fill;
    if (color(bar.border)) shape.style.border = `1px solid ${bar.border}`;
    node.appendChild(shape);
  }
  if (color(bar.axisColor)) {
    const axis = document.createElement('span');
    axis.className = 'cf-axis';
    axis.style.left = `${fraction(bar.axis ?? 0) * 100}%`;
    axis.style.borderLeft = `1px dashed ${bar.axisColor}`;
    node.appendChild(axis);
  }
}

// Called after the presenter replaces the old contents. Decorations have no
// text nodes, so clipboard, selection and the formula bar retain the source.
export function paintConditionalGraphics(
  node: HTMLElement, presentation: ConditionalPresentation | undefined, scale: number,
): void {
  node.classList.remove('cf-with-icon', 'cf-with-bar');
  node.style.removeProperty('--cf-icon-size');
  if (presentation?.bar) paintBar(node, presentation.bar);
  if (!presentation?.icon) return;
  const image = conditionalIconImage(presentation.icon);
  if (!image) return;
  const shape = document.createElement('span');
  shape.className = 'cf-icon';
  shape.style.backgroundImage = image;
  shape.setAttribute('role', 'img');
  shape.setAttribute('aria-label', `${presentation.icon.index + 1} / ${presentation.icon.set[0]}`);
  node.classList.add('cf-with-icon');
  node.style.setProperty('--cf-icon-size', `${16 * scale}px`);
  node.appendChild(shape);
}
