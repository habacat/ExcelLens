import { escapeHtml } from './html.ts';
import type { MessageArguments, MessageKey } from './messages.generated.ts';

interface PluralMessage {
  readonly plural: string;
  readonly forms: Readonly<Partial<Record<Intl.LDMLPluralRule, string>> & { other: string }>;
}

type Messages = Readonly<Record<string, string | PluralMessage>>;

interface Localization {
  readonly locale: string;
  readonly messages: Messages;
  readonly plurals: Intl.PluralRules;
  readonly numbers: Intl.NumberFormat;
  readonly fullwidthPunctuation: boolean;
}

const fallbackLocale = 'zh-Hans';
const PLACEHOLDER_RE = /\{([a-zA-Z][a-zA-Z0-9]*)\}/g;
let active: Localization | undefined;

function usesFullwidthPunctuation(locale: string): boolean {
  return locale === 'zh-Hans' || locale === 'zh-Hant' || locale === 'ja' || locale.startsWith('zh-') || locale.startsWith('ja-');
}

function isPluralMessage(value: unknown): value is PluralMessage {
  if (typeof value !== 'object' || value === null || Array.isArray(value)) return false;
  const { plural, forms } = value as Record<string, unknown>;
  if (typeof plural !== 'string' || !/^[a-zA-Z][a-zA-Z0-9]*$/.test(plural)) return false;
  if (typeof forms !== 'object' || forms === null || Array.isArray(forms)) return false;
  const variants = forms as Record<string, unknown>;
  return typeof variants.other === 'string' && Object.values(variants).every((form) => typeof form === 'string');
}

export function parseMessageCatalog(text: string): Messages {
  const input: unknown = JSON.parse(text);
  if (typeof input !== 'object' || input === null || Array.isArray(input)) {
    throw new Error('Invalid interface message catalog');
  }
  const catalog = input as Record<string, unknown>;
  for (const key of Object.keys(catalog)) {
    const entry = catalog[key];
    if (typeof entry !== 'string' && !isPluralMessage(entry)) throw new Error('Invalid interface message ' + key);
  }
  return catalog as Messages;
}

function readLocalization(): Localization {
  const locale = document.documentElement.lang || fallbackLocale;
  const element = document.getElementById('languageMessages');
  const source = element?.textContent;
  const messages = source ? parseMessageCatalog(source) : {};
  if (element) element.textContent = '';
  return createLocalization(locale, messages);
}

function createLocalization(locale: string, messages: Messages): Localization {
  let plurals: Intl.PluralRules;
  let numbers: Intl.NumberFormat;
  try {
    plurals = new Intl.PluralRules(locale);
    numbers = new Intl.NumberFormat(locale);
  } catch {
    plurals = new Intl.PluralRules(fallbackLocale);
    numbers = new Intl.NumberFormat(fallbackLocale);
  }
  return { locale, messages, plurals, numbers, fullwidthPunctuation: usesFullwidthPunctuation(locale) };
}

function localization(): Localization {
  return (active ??= readLocalization());
}

export function initializeLocalization(locale: string, messages: Messages): void {
  active = createLocalization(locale, messages);
}

export function interfaceLocale(): string {
  return localization().locale;
}

export const languageHeader = 'X-ExcelLens-Language';

export function joinClauses(parts: readonly (string | null | undefined | false)[]): string {
  const sep = localization().fullwidthPunctuation ? '；' : '; ';
  return parts.filter((part): part is string => Boolean(part)).join(sep);
}

export function joinList(items: readonly string[]): string {
  const sep = localization().fullwidthPunctuation ? '、' : ', ';
  return items.filter(Boolean).join(sep);
}

export function joinSentences(parts: readonly (string | null | undefined | false)[]): string {
  const items = parts.filter((part): part is string => Boolean(part));
  if (items.length <= 1) return items[0] ?? '';
  const fullwidth = localization().fullwidthPunctuation;
  let out = items[0] ?? '';
  for (let i = 1; i < items.length; i++) {
    const next = items[i] ?? '';
    if (fullwidth) {
      out += /[。！？]$/.test(out) ? next : `。${next}`;
    } else {
      out += /[.!?]$/.test(out) ? ` ${next}` : `. ${next}`;
    }
  }
  return out;
}

export function withParen(base: string, note: string): string {
  if (!note) return base;
  return localization().fullwidthPunctuation ? `${base}（${note}）` : `${base} (${note})`;
}

export function labelPair(label: string, value: string): string {
  return localization().fullwidthPunctuation ? `${label}：${value}` : `${label}: ${value}`;
}

export function joinColumns(parts: readonly (string | null | undefined | false)[]): string {
  const sep = localization().fullwidthPunctuation ? '　' : ' · ';
  return parts.filter((part): part is string => Boolean(part)).join(sep);
}

function translate(key: MessageKey, values?: Readonly<Record<string, unknown>>): string {
  const { messages, plurals, numbers } = localization();
  const entry = Object.hasOwn(messages, key) ? (messages[key] ?? key) : key;
  let message: string;
  let formattedCount: string | undefined;
  if (typeof entry === 'string') {
    message = entry;
  } else {
    const value = values && Object.hasOwn(values, entry.plural) ? values[entry.plural] : undefined;
    const count = typeof value === 'number' && Number.isSafeInteger(value) && value >= 0 ? value : undefined;
    message = (count === undefined ? undefined : entry.forms[plurals.select(count)]) ?? entry.forms.other;
    if (count !== undefined) formattedCount = numbers.format(count);
  }
  if (!values || !message.includes('{')) return message;
  return message.replace(PLACEHOLDER_RE, (token, name: string) => {
    if (typeof entry !== 'string' && name === entry.plural && formattedCount !== undefined) return formattedCount;
    return Object.hasOwn(values, name) ? String(values[name]) : token;
  });
}

export function t<const K extends MessageKey>(key: K, ...args: MessageArguments[K]): string {
  return translate(key, args[0]);
}

export function th<const K extends MessageKey>(key: K, ...args: MessageArguments[K]): string {
  return escapeHtml(translate(key, args[0]));
}
