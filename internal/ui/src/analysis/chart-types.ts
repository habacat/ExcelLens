import type { AnalysisCell, AnalysisDisplayOptions, AnalysisResult, AnalysisResultRow } from '../contracts/analysis.ts';

export type ChartMode =
  | 'bar'
  | 'horizontal'
  | 'line'
  | 'area'
  | 'combo'
  | 'pareto'
  | 'stacked'
  | 'stacked100'
  | 'waterfall'
  | 'funnel'
  | 'treemap'
  | 'donut'
  | 'pie'
  | 'scatter'
  | 'xy_scatter'
  | 'radar'
  | 'heatmap';

export const CHART_MODES: readonly ChartMode[] = Object.freeze([
  'bar',
  'horizontal',
  'line',
  'area',
  'combo',
  'pareto',
  'stacked',
  'stacked100',
  'waterfall',
  'funnel',
  'treemap',
  'donut',
  'pie',
  'scatter',
  'xy_scatter',
  'radar',
  'heatmap',
]);

export function isChartMode(value: string): value is ChartMode {
  return (CHART_MODES as readonly string[]).includes(value);
}

export interface ChartTheme {
  readonly themed: boolean;
  readonly paper: string;
  readonly ink: string;
  readonly muted: string;
  readonly grid: string;
  readonly error: string;
}

export interface ChartReferenceLine {
  readonly mode: '' | 'mean' | 'median' | 'fixed';
  readonly value?: number | string;
  readonly label?: string;
}

export interface ChartRenderOptions {
  readonly showLabels?: boolean;
  readonly referenceLine?: ChartReferenceLine | null;
  readonly hiddenSeries?: ReadonlySet<number>;
  readonly highlightKey?: string;
  readonly onLegendToggle?: (seriesIndex: number) => void;
}

export interface ChartTextMetrics {
  readonly width: number;
}

export interface ChartDrawContext {
  fillStyle: string | CanvasGradient | CanvasPattern;
  strokeStyle: string | CanvasGradient | CanvasPattern;
  lineWidth: number;
  font: string;
  textAlign: CanvasTextAlign;
  beginPath(): void;
  moveTo(x: number, y: number): void;
  lineTo(x: number, y: number): void;
  closePath(): void;
  arc(
    x: number,
    y: number,
    radius: number,
    startAngle: number,
    endAngle: number,
    counterclockwise?: boolean,
  ): void;
  fill(): void;
  stroke(): void;
  fillRect(x: number, y: number, w: number, h: number): void;
  fillText(text: string, x: number, y: number, maxWidth?: number): void;
  measureText(text: string): ChartTextMetrics;
  save(): void;
  restore(): void;
  translate(x: number, y: number): void;
}

export interface ChartSecondarySeries {
  readonly label: string;
  readonly percent?: boolean;
  readonly cells: readonly (AnalysisCell | undefined)[];
}

export interface ChartXYPointCell {
  readonly x: AnalysisCell | undefined;
  readonly y: AnalysisCell | undefined;
  readonly size?: AnalysisCell | undefined;
}

export interface ChartXYPlot {
  readonly xLabel: string;
  readonly yLabel: string;
  readonly sizeLabel?: string;
  readonly points: readonly ChartXYPointCell[];
}

export interface ChartResultLike {
  readonly columnField?: string;
  readonly columnKeys: readonly string[];
  readonly rows: readonly Pick<AnalysisResultRow, 'keys' | 'values' | 'isOther' | 'otherCount'>[];
  readonly truncated?: boolean;
  readonly tree?: AnalysisResult['tree'];
  readonly secondary?: ChartSecondarySeries;
  readonly xy?: ChartXYPlot;
}

export interface ChartPieSliceDatum {
  readonly v: number;
  readonly i: number;
}

export interface ChartPlan {
  readonly allRows: readonly Pick<AnalysisResultRow, 'keys' | 'values' | 'isOther' | 'otherCount'>[];
  readonly allSeries: readonly string[];
  readonly points: readonly Pick<AnalysisResultRow, 'keys' | 'values' | 'isOther' | 'otherCount'>[];
  readonly series: readonly string[];
  readonly values: readonly (readonly (number | null)[])[];
  readonly percent: boolean;
  readonly compared: boolean;
  readonly positive: readonly ChartPieSliceDatum[];
  readonly pie: readonly ChartPieSliceDatum[];
  readonly mode: ChartMode;
  readonly positiveUnit?: number;
  readonly positiveTotalWeight?: number;
  readonly plottedPositiveWeight?: number;
}

export interface ChartDescription {
  readonly mode: ChartMode;
  readonly totalRows: number;
  readonly totalSeries: number;
  readonly consideredRows: number;
  readonly positiveRows?: number;
  readonly plottedPositiveShare?: number;
  readonly denominatorScope?: 'all_positive_in_result' | 'truncated_result_positive';
  readonly rowIndices: readonly number[];
  readonly seriesIndices: readonly number[];
  readonly drawableCells: number;
  readonly missingCells: number;
  readonly unrepresentable: boolean;
  readonly positiveOnly: boolean;
  readonly negativeExcluded: boolean;
  readonly resultTruncated: boolean;
  readonly firstTreeLevel: boolean;
  readonly percent: boolean;
}

export type ChartHitBox =
  | {
      readonly pie?: false;
      readonly legend?: false;
      readonly x: number;
      readonly y: number;
      readonly w: number;
      readonly h: number;
      readonly row: number;
      readonly col: number;
      readonly tipText?: string;
    }
  | {
      readonly pie: true;
      readonly legend?: false;
      readonly cx: number;
      readonly cy: number;
      readonly r: number;
      readonly inner: number;
      readonly from: number;
      readonly to: number;
      readonly row: number;
      readonly col: number;
      readonly tipText?: string;
    }
  | {
      readonly pie?: false;
      readonly legend: true;
      readonly x: number;
      readonly y: number;
      readonly w: number;
      readonly h: number;
      readonly seriesIndex: number;
    };

export type ChartPaintResult =
  | {
      readonly status: 'empty' | 'range';
      readonly hit: readonly ChartHitBox[];
      readonly points: readonly Pick<AnalysisResultRow, 'keys' | 'values' | 'isOther' | 'otherCount'>[];
      readonly series: readonly string[];
    }
  | {
      readonly status: 'ok';
      readonly hit: readonly ChartHitBox[];
      readonly points: readonly Pick<AnalysisResultRow, 'keys' | 'values' | 'isOther' | 'otherCount'>[];
      readonly series: readonly string[];
      readonly label: (row: Pick<AnalysisResultRow, 'keys' | 'isOther' | 'otherCount'>) => string;
      readonly seriesLabel: (key: string) => string;
      readonly plan: ChartPlan;
    };

export type ChartPickHandler = (keys: readonly string[], colKey: string) => void;

export interface ChartRenderSnapshot {
  readonly result: ChartResultLike | null;
  readonly mode: ChartMode;
  readonly onPick?: ChartPickHandler;
  readonly options?: ChartRenderOptions;
  readonly theme: ChartTheme;
  readonly numberSettings: AnalysisDisplayOptions;
  hoverFrame: number;
}
