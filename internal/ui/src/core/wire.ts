/**
 * Compact viewport wire protocol decoder (`compact=1` responses from `/api/sheet`
 * and `/api/preview`). Single-pass strict validator and monomorphic unpacker
 * that reconstructs fixed-shape `RowData` and `CellData` models.
 */
import { t as localize } from './i18n.ts';
import type {
  CellData,
  CellHyperlink,
  ConditionalPresentation,
  DifferentialBorderSide,
  DifferentialBorders,
  DifferentialNumberFormat,
  DifferentialStyle,
  RichFont,
  RichText,
  RichTextRun,
  RowData,
  VisualStyle,
} from '../contracts/workbook.ts';
import { columnName } from './cell-address.ts';

interface HyperlinkWireShape {
  readonly kind: string;
  readonly sheet?: string;
  readonly ref?: string;
  readonly url?: string;
  readonly tooltip?: string;
  readonly display?: string;
}

function isPlainRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

function isNum(value: unknown): value is number {
  return typeof value === 'number' && Number.isFinite(value);
}

function optStr(value: unknown): boolean {
  return value === undefined || typeof value === 'string';
}

function optNum(value: unknown): boolean {
  return value === undefined || (typeof value === 'number' && Number.isFinite(value));
}

function optBool(value: unknown): boolean {
  return value === undefined || typeof value === 'boolean';
}

function failWire(failurePath: string): never {
  throw new Error(
    localize('ui.jsonContract.dataReturnedLocalServiceIncorrect', { failurePath }),
  );
}

function isHyperlinkWire(value: unknown): value is HyperlinkWireShape {
  return (
    isPlainRecord(value) &&
    typeof value.kind === 'string' &&
    optStr(value.sheet) &&
    optStr(value.ref) &&
    optStr(value.url) &&
    optStr(value.tooltip) &&
    optStr(value.display)
  );
}

function isRichFontWire(value: unknown): value is RichFont {
  return (
    isPlainRecord(value) &&
    optStr(value.name) &&
    optNum(value.size) &&
    optStr(value.color) &&
    optBool(value.autoColor) &&
    optBool(value.bold) &&
    optBool(value.italic) &&
    optBool(value.strike) &&
    optStr(value.underline) &&
    optStr(value.vertical)
  );
}

function isRichTextRunWire(value: unknown): value is RichTextRun {
  return isPlainRecord(value) && isNum(value.end) && isRichFontWire(value.font);
}

function isRichTextWire(value: unknown): value is RichText {
  if (!isPlainRecord(value) || !optStr(value.notice)) return false;
  const runs = value.runs;
  if (runs === undefined) return true;
  if (!Array.isArray(runs)) return false;
  for (const run of runs) {
    if (!isRichTextRunWire(run)) return false;
  }
  return true;
}

function isVisualStyleWire(value: unknown): value is VisualStyle {
  return (
    isPlainRecord(value) &&
    optStr(value.shortDate) &&
    optNum(value.numFmtId) &&
    optStr(value.color) &&
    optStr(value.background) &&
    optStr(value.fontName) &&
    optNum(value.fontSize) &&
    optBool(value.bold) &&
    optBool(value.italic) &&
    optBool(value.underline) &&
    optStr(value.underlineStyle) &&
    optStr(value.fontVertical) &&
    optBool(value.strike) &&
    optStr(value.horizontal) &&
    optStr(value.vertical) &&
    optBool(value.wrap) &&
    optNum(value.rotation) &&
    optStr(value.borderTop) &&
    optStr(value.borderBottom) &&
    optStr(value.borderLeft) &&
    optStr(value.borderRight)
  );
}

function isDifferentialBorderSideWire(value: unknown): value is DifferentialBorderSide {
  return (
    isPlainRecord(value) &&
    optStr(value.style) &&
    optStr(value.color) &&
    optBool(value.autoColor)
  );
}

function isDifferentialBordersWire(value: unknown): value is DifferentialBorders {
  return (
    isPlainRecord(value) &&
    (value.top === undefined || isDifferentialBorderSideWire(value.top)) &&
    (value.bottom === undefined || isDifferentialBorderSideWire(value.bottom)) &&
    (value.left === undefined || isDifferentialBorderSideWire(value.left)) &&
    (value.right === undefined || isDifferentialBorderSideWire(value.right))
  );
}

function isDifferentialNumberFormatWire(value: unknown): value is DifferentialNumberFormat {
  return isPlainRecord(value) && isNum(value.id) && typeof value.code === 'string';
}

function isDifferentialStyleWire(value: unknown): value is DifferentialStyle {
  return (
    isPlainRecord(value) &&
    isRichFontWire(value.font) &&
    optStr(value.background) &&
    (value.border === undefined || isDifferentialBordersWire(value.border)) &&
    (value.numberFormat === undefined || isDifferentialNumberFormatWire(value.numberFormat)) &&
    optStr(value.horizontal) &&
    optStr(value.vertical) &&
    optBool(value.wrap) &&
    optNum(value.rotation) &&
    optStr(value.notice)
  );
}

function isConditionalPresentationWire(value: unknown): value is ConditionalPresentation {
  if (!isPlainRecord(value)) return false;
  if (!isDifferentialStyleWire(value.style)) return false;
  if (value.visual !== undefined && !isVisualStyleWire(value.visual)) return false;
  if (
    !optStr(value.display) ||
    !optStr(value.valueColor) ||
    !optNum(value.matched) ||
    !optStr(value.notice) ||
    !optBool(value.pending)
  ) {
    return false;
  }
  const priorities = value.priorities;
  if (priorities !== undefined) {
    if (!Array.isArray(priorities)) return false;
    for (const priority of priorities) {
      if (!isNum(priority)) return false;
    }
  }
  return true;
}

export function unpackWireRows(rows: unknown): RowData[] {
  if (!Array.isArray(rows)) {
    throw new Error(localize('ui.wire.worksheetResponseLacksRowList'));
  }
  const rowCount = rows.length;
  const out = new Array<RowData>(rowCount);
  for (let i = 0; i < rowCount; i++) {
    const rawRow: unknown = rows[i];
    if (!isPlainRecord(rawRow)) failWire('CompactRowWire');
    const rowNumber = rawRow.n;
    if (typeof rowNumber !== 'number' || !Number.isFinite(rowNumber)) {
      failWire('CompactRowWire.n');
    }
    const rawCells = rawRow.c;
    if (rawCells !== null && !Array.isArray(rawCells)) {
      failWire('CompactRowWire.c');
    }
    const rowStyle = rawRow.s;
    if (rowStyle !== undefined && (typeof rowStyle !== 'number' || !Number.isFinite(rowStyle))) {
      failWire('CompactRowWire.s');
    }
    const rowNotice = rawRow.p;
    if (rowNotice !== undefined && typeof rowNotice !== 'string') {
      failWire('CompactRowWire.p');
    }
    if (!Number.isSafeInteger(rowNumber) || rowNumber < 1 || !rawCells) {
      throw new Error(localize('ui.wire.worksheetRowCoordinatesOrCell'));
    }

    const suffix = String(rowNumber);
    const cellCount = rawCells.length;
    const cells = new Array<CellData>(cellCount);
    for (let j = 0; j < cellCount; j++) {
      const rawCell: unknown = rawCells[j];
      if (!isPlainRecord(rawCell)) failWire(`CompactRowWire.c[${j}]`);

      const col = rawCell.c;
      if (typeof col !== 'number' || !Number.isFinite(col)) {
        failWire(`CompactRowWire.c[${j}].c`);
      }
      const rawVal = rawCell.v;
      if (typeof rawVal !== 'string') {
        failWire(`CompactRowWire.c[${j}].v`);
      }

      const displayVal = rawCell.d;
      if (displayVal !== undefined && typeof displayVal !== 'string') {
        failWire(`CompactRowWire.c[${j}].d`);
      }
      const refVal = rawCell.r;
      if (refVal !== undefined && typeof refVal !== 'string') {
        failWire(`CompactRowWire.c[${j}].r`);
      }
      const typeVal = rawCell.t;
      if (typeVal !== undefined && typeof typeVal !== 'string') {
        failWire(`CompactRowWire.c[${j}].t`);
      }
      const styleVal = rawCell.s;
      if (styleVal !== undefined && (typeof styleVal !== 'number' || !Number.isFinite(styleVal))) {
        failWire(`CompactRowWire.c[${j}].s`);
      }
      const formulaVal = rawCell.f;
      if (formulaVal !== undefined && typeof formulaVal !== 'string') {
        failWire(`CompactRowWire.c[${j}].f`);
      }
      const flagsVal = rawCell.k;
      if (flagsVal !== undefined && (typeof flagsVal !== 'number' || !Number.isFinite(flagsVal))) {
        failWire(`CompactRowWire.c[${j}].k`);
      }
      const sourceTypeVal = rawCell.st;
      if (sourceTypeVal !== undefined && typeof sourceTypeVal !== 'string') {
        failWire(`CompactRowWire.c[${j}].st`);
      }
      const currencyVal = rawCell.cu;
      if (currencyVal !== undefined && typeof currencyVal !== 'string') {
        failWire(`CompactRowWire.c[${j}].cu`);
      }
      const valueColorVal = rawCell.o;
      if (valueColorVal !== undefined && typeof valueColorVal !== 'string') {
        failWire(`CompactRowWire.c[${j}].o`);
      }

      let hyperlink: CellHyperlink | undefined;
      const rawHyperlink = rawCell.h;
      if (rawHyperlink !== undefined) {
        if (!isHyperlinkWire(rawHyperlink)) failWire(`CompactRowWire.c[${j}].h`);
        const kind = rawHyperlink.kind;
        if (kind !== 'internal' && kind !== 'external') {
          throw new Error(localize('ui.wire.invalidWorksheetHyperlinkType'));
        }
        hyperlink = { ...rawHyperlink, kind };
      }

      let richText: RichText | undefined;
      const rawRichText = rawCell.x;
      if (rawRichText !== undefined) {
        if (!isRichTextWire(rawRichText)) failWire(`CompactRowWire.c[${j}].x`);
        richText = rawRichText;
      }

      let conditional: ConditionalPresentation | undefined;
      const rawConditional = rawCell.q;
      if (rawConditional !== undefined) {
        if (!isConditionalPresentationWire(rawConditional)) failWire(`CompactRowWire.c[${j}].q`);
        conditional = rawConditional;
      }

      if (!Number.isSafeInteger(col) || col < 1) {
        throw new Error(localize('ui.wire.worksheetColumnCoordinatesInvalid'));
      }
      const flags = flagsVal ?? 0;
      if (!Number.isInteger(flags) || flags < 0 || flags > 255) {
        throw new Error(localize('ui.wire.worksheetCellFlagInvalid'));
      }

      cells[j] = {
        col,
        ref: refVal || `${columnName(col)}${suffix}`,
        raw: rawVal,
        display: displayVal ?? rawVal,
        hasFormula: (flags & 1) !== 0,
        type: typeVal || undefined,
        style: styleVal || (flags & 8) !== 0 ? (styleVal ?? 0) : undefined,
        formula: formulaVal || undefined,
        cacheMissing: (flags & 2) !== 0 ? true : undefined,
        sharedFormula: (flags & 4) !== 0 ? true : undefined,
        sourceType: sourceTypeVal || undefined,
        currency: currencyVal || undefined,
        valueColor: valueColorVal || undefined,
        hyperlink,
        richText,
        conditional,
        presentationOnly: (flags & 16) !== 0 ? true : undefined,
      };
    }

    out[i] = {
      number: rowNumber,
      cells,
      style: rowStyle || undefined,
      presentationNotice: rowNotice || undefined,
    };
  }
  return out;
}
