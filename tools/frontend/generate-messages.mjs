import { existsSync, readFileSync, readdirSync, writeFileSync } from 'node:fs';

const catalogsDir = new URL('../../internal/i18n/catalogs/', import.meta.url);
const generated = new URL('../../internal/ui/src/core/messages.generated.ts', import.meta.url);
const defaultLocale = 'zh-Hans';
const locales = readdirSync(catalogsDir)
  .filter((name) => name.endsWith('.json'))
  .map((name) => name.slice(0, -5));
const categories = new Map(locales.map((locale) =>
  [locale, new Intl.PluralRules(locale).resolvedOptions().pluralCategories.sort().join(',')]));

const readCatalog = (locale) =>
  JSON.parse(readFileSync(new URL(locale + '.json', catalogsDir), 'utf8'));

function templates(locale, key, entry) {
  if (typeof entry === 'string' && entry.trim()) return { plural: undefined, texts: [entry] };
  const location = locale + ': ' + key;
  if (!entry || typeof entry !== 'object' || Object.keys(entry).sort().join(',') !== 'forms,plural' ||
      typeof entry.plural !== 'string' || !/^[a-zA-Z][a-zA-Z0-9]*$/.test(entry.plural) ||
      !entry.forms || typeof entry.forms !== 'object' || Array.isArray(entry.forms)) {
    throw new Error(location + ': invalid message');
  }
  if (Object.keys(entry.forms).sort().join(',') !== categories.get(locale)) {
    throw new Error(location + ': expected plural forms ' + categories.get(locale));
  }
  const texts = Object.values(entry.forms);
  if (texts.some((text) => typeof text !== 'string' || !text.trim())) {
    throw new Error(location + ': empty plural form');
  }
  return { plural: entry.plural, texts };
}

function names(message) {
  return [...new Set(Array.from(message.matchAll(/\{([a-zA-Z][a-zA-Z0-9]*)\}/g), (part) => part[1]))].sort();
}

function spreadsheetErrors(message) {
  return [...new Set(message.match(/#(?:DIV\/0!|REF!|VALUE!|NUM!|NAME\?|N\/A|NULL!|CALC!|SPILL!)/g) ?? [])].sort();
}

const electoral = {
  'zh-Hans': /选举|选民/,
  'zh-Hant': /選舉|選民/,
  en: /voting district|polling district|election district|electoral|constituenc/i,
  ja: /選挙|有権者/,
  ko: /선거구|유권자/,
  ru: /избирательн|электоральн/i,
};
const selectionSource = /选区|选定区域|选择范围/;
const electoralKey = /votingDistrict|electoral|electionDistrict|constituenc/i;
const cellCountUnits = {
  'zh-Hant': /\{[a-zA-Z0-9]+\}\s*[行列欄]/,
  en: /\b(?:rows?|columns?)\b/i,
  ja: /\{[a-zA-Z0-9]+\}\s*[行列]/,
  ko: /\{[a-zA-Z0-9]+\}\s*(?:행|열)(?![가-힣])/,
  ru: /строк|столбц/i,
};
const tagDirectories = {
  'zh-Hans': /标签(?:目录|文件夹)/,
  'zh-Hant': /標籤(?:目錄|資料夾)/,
  en: /\btag (?:directory|folder)\b|\b(?:directory|folder) (?:for|of) tags?\b/i,
  ja: /タグ(?:用の)?(?:フォルダ|ディレクトリ)/,
  ko: /태그\s*(?:폴더|디렉터리)/,
  ru: /(?:каталог|папк)[а-яё]*\s+т[еэ]г/i,
};
const applyActionSource = /应用(?:筛选|排序|分组|修改|变更|规则|视图|布局|此批|日期|标签|设置|格式|条件)/;
const applicationNoun = {
  en: /\bapplications?\b/i,
  ja: /アプリケーション/,
  ko: /애플리케이션|응용\s*프로그램/,
  ru: /приложени[яейю]/i,
};

function checkTerminology(locale, key, original, text) {
  const location = locale + ': ' + key;
  if (selectionSource.test(original) && electoral[locale]?.test(text)) {
    throw new Error(location + ': cell selection uses electoral terminology');
  }
  if (/\{[a-zA-Z0-9]+\}\s*(?:个)?(?:单元格|格(?!式))/.test(original) &&
      !/[行列]/.test(original) && cellCountUnits[locale]?.test(text)) {
    throw new Error(location + ': cell count uses row or column terminology');
  }
  if (/暂存目录|暂存文件夹/.test(original) && tagDirectories[locale]?.test(text)) {
    throw new Error(location + ': staging directory uses tag terminology');
  }
  if (original.includes('毫秒') && !original.includes('微秒') && /微秒|マイクロ秒|마이크로초|микросекунд|microseconds?/i.test(text)) {
    throw new Error(location + ': milliseconds translated as microseconds');
  }
  if (applyActionSource.test(original) && applicationNoun[locale]?.test(text)) {
    throw new Error(location + ': Apply action translated as Application noun');
  }
  if (/\b(?:KiB|MiB|GiB|TiB)\b/.test(text)) {
    throw new Error(location + ': binary size unit (KiB/MiB/GiB/TiB) should use KB/MB/GB/TB');
  }
  if (locale === 'ja' && /富文本/.test(text)) {
    throw new Error(location + ': untranslated Chinese term in Japanese');
  }
  if ((locale === 'en' || locale === 'ko' || locale === 'ru') &&
      /[，。；：（）、「」『』【】]/.test(text) && !key.startsWith('html.searchExample.')) {
    throw new Error(location + ': fullwidth CJK punctuation found in ' + locale);
  }
  if ((locale === 'en' || locale === 'ru') && /[\u4e00-\u9fff]/.test(text) &&
      !key.startsWith('html.font.') && !key.startsWith('html.searchExample.')) {
    throw new Error(location + ': stray Hanzi found in ' + locale);
  }
}

const source = readCatalog(defaultLocale);
const keys = Object.keys(source).sort();
const definitions = new Map();
for (const key of keys) {
  if (!/^[a-z][a-zA-Z0-9]*(?:\.[a-z][a-zA-Z0-9]*)+$/.test(key)) {
    throw new Error('Invalid message ID: ' + key);
  }
  const { plural, texts } = templates(defaultLocale, key, source[key]);
  const reference = texts[0];
  if (selectionSource.test(reference) && electoralKey.test(key)) {
    throw new Error(defaultLocale + ': ' + key + ': cell selection uses electoral terminology in its ID');
  }
  const parameters = names(reference);
  if (plural && !parameters.includes(plural)) {
    throw new Error(defaultLocale + ': missing plural argument in ' + key);
  }
  definitions.set(key, { plural, reference, parameters, errorTokens: spreadsheetErrors(reference) });
}
for (const locale of locales) {
  const catalog = readCatalog(locale);
  for (const key of new Set([...keys, ...Object.keys(catalog)])) {
    const definition = definitions.get(key);
    if (!definition || !Object.hasOwn(catalog, key)) {
      throw new Error(locale + ': missing or unknown message ' + key);
    }
    const { plural, texts } = templates(locale, key, catalog[key]);
    if (plural !== definition.plural) {
      throw new Error(locale + ': plural argument mismatch for ' + key);
    }
    for (const text of texts) {
      if (names(text).join(',') !== definition.parameters.join(',')) {
        throw new Error(locale + ': parameter mismatch for ' + key);
      }
      if (spreadsheetErrors(text).join(',') !== definition.errorTokens.join(',')) {
        throw new Error(locale + ': spreadsheet error token mismatch for ' + key);
      }
      checkTerminology(locale, key, definition.reference, text);
    }
  }
}

for (const page of ['index.html', 'storage-recovery.html']) {
  const html = readFileSync(new URL('../../internal/ui/web/' + page, import.meta.url), 'utf8');
  for (const match of html.matchAll(/\{\{\.T (?:\x60([^\x60]+)\x60|"([^"]+)")\}\}/g)) {
    const key = match[1] ?? match[2];
    const args = definitions.get(key)?.parameters;
    if (!args || args.length) throw new Error(page + ': invalid static message ' + key);
  }
}

const entries = keys.filter((key) => key.startsWith('ui.')).map((key) => {
  const { plural, parameters } = definitions.get(key);
  const args = parameters.map((name) => name + ': ' + (name === plural ? 'number' : 'unknown'));
  return "  '" + key + "': " + (args.length ? '[values: { ' + args.join('; ') + ' }]' : '[]') + ';';
});
const expected = [
  '// Generated by tools/frontend/generate-messages.mjs. DO NOT EDIT.',
  'export interface MessageArguments {',
  ...entries,
  '}',
  '',
  'export type MessageKey = keyof MessageArguments;',
  '',
].join('\n');
if (process.argv.includes('--check')) {
  if (!existsSync(generated)) {
    throw new Error('Generated message types file is missing. Run npm run generate:messages.');
  }
  if (readFileSync(generated, 'utf8').replace(/\r\n/g, '\n') !== expected) {
    throw new Error('Message types are stale. Run npm run generate:messages.');
  }
  const pluralCount = [...definitions.values()].filter((definition) => definition.plural).length;
  console.log('PASS: ' + locales.length + ' catalogs, ' + keys.length + ' messages, ' +
    pluralCount + ' plural messages and spreadsheet terminology checks');
} else {
  writeFileSync(generated, expected);
}
