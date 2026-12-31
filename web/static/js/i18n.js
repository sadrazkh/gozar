// Languages, and every format that depends on them.
import fa from './i18n/fa.js';
import en from './i18n/en.js';

const dicts = { fa, en };
const LOCALE = { fa: 'fa-IR', en: 'en-US' };
const FSI = '\u2068', PDI = '\u2069';

let lang = document.documentElement.lang === 'en' ? 'en' : 'fa';
let zone; // the server's time zone; undefined = the browser's
const listeners = new Set();

export const getLang = () => lang;
export const isRTL = () => lang === 'fa';
export const onLang = (fn) => { listeners.add(fn); return () => listeners.delete(fn); };

export function setLang(next, { remember = true } = {}) {
  if (!dicts[next]) return;
  if (remember) {
    try { localStorage.setItem('gozar.lang', next); } catch { /* private mode */ }
    delete document.documentElement.dataset.langOpen;
  }
  if (next === lang) return;
  lang = next;
  document.documentElement.lang = lang;
  document.documentElement.dir = lang === 'fa' ? 'rtl' : 'ltr';
  for (const fn of listeners) fn(lang);
}

/** Applies the server's default to visitors whose browser asked for neither language. */
export function offerLang(def) {
  if (document.documentElement.dataset.langOpen) setLang(def, { remember: false });
}

export function setZone(tz) {
  try { new Intl.DateTimeFormat('en', { timeZone: tz }); zone = tz; } catch { zone = undefined; }
}
export const getZone = () => zone || Intl.DateTimeFormat().resolvedOptions().timeZone;

// ---- messages

const PARAM = /\{(\w+)(?:\|([^|}]*)\|([^}]*))?\}/g;

/**
 * Translates key. {name} is replaced by a parameter, {n|domain|domains} by a
 * word chosen by number. Numbers are localized; strings are isolated so a
 * hostname cannot reorder a Persian sentence.
 */
export function t(key, params, { raw = false, as = lang } = {}) {
  const msg = dicts[as][key];
  if (msg === undefined) { console.error('missing translation', key); return key; }
  if (!params) return msg;
  return msg.replace(PARAM, (_, name, one, other) => {
    const v = params[name];
    if (one !== undefined) return v === 1 ? one : other;
    if (typeof v === 'number') return num(v);
    return raw ? String(v) : FSI + v + PDI;
  });
}

/** The product's own name is written in the reader's script, an owner's choice never changes. */
export const brand = (name) => !name || name === 'Gozar' ? t('app.name') : name;
export const has = (key) => dicts[lang][key] !== undefined;

/** Like t, but parameters are nodes and the result is an array for h(). */
export function tn(key, nodes) {
  return dicts[lang][key].split(/(\{\w+\})/).map((part) => {
    const m = /^\{(\w+)\}$/.exec(part);
    return m ? nodes[m[1]] : part;
  });
}

// ---- numbers

const cache = new Map();
function memo(kind, Ctor, opts, locale = LOCALE[lang]) {
  const key = kind + locale + JSON.stringify(opts);
  if (!cache.has(key)) cache.set(key, new Ctor(locale, opts));
  return cache.get(key);
}
const nf = (opts) => memo('n', Intl.NumberFormat, opts);

export const num = (n, digits = 0) => nf({ maximumFractionDigits: digits }).format(n);
export const compact = (n) => n < 10000 ? num(n) : nf({ notation: 'compact', maximumFractionDigits: 1 }).format(n);
/** v is 0..100. */
export const percent = (v, digits = 0) => nf({ style: 'percent', maximumFractionDigits: digits }).format(v / 100);
export const plain = (n, digits = 2) => nf({ useGrouping: false, maximumFractionDigits: digits }).format(n);

/** A share that never rounds something to nothing or almost all to all. */
export function share(part, whole) {
  if (!whole || !part) return percent(0);
  const p = part / whole * 100;
  if (p < 1) return '<' + percent(1);
  if (p > 99 && part < whole) return percent(99);
  return percent(p);
}

export const BYTE_UNITS = ['b', 'kb', 'mb', 'gb', 'tb', 'pb'];
export const byteSize = (unit) => 1024 ** BYTE_UNITS.indexOf(unit);

function scale(n, units, base) {
  let i = 0;
  while (Math.abs(n) >= base * .9995 && i < units.length - 1) { n /= base; i++; }
  return { n, unit: units[i] };
}
const digitsFor = (n) => Math.abs(n) >= 100 || Number.isInteger(n) ? 0 : Math.abs(n) >= 10 ? 1 : 2;

/** {value, unit}, for setting the unit smaller than the number. */
export function bytesParts(b) {
  const v = scale(b, BYTE_UNITS, 1024);
  return { value: num(v.n, digitsFor(v.n)), unit: t('unit.' + v.unit), n: v.n, code: v.unit };
}
export const bytes = (b) => { const p = bytesParts(b); return `${p.value}\u00a0${p.unit}`; };

const BIT_UNITS = ['bps', 'kbps', 'mbps', 'gbps'];
export function speedParts(bps) {
  const v = scale(bps, BIT_UNITS, 1000);
  return { value: num(v.n, v.unit === 'bps' ? 0 : digitsFor(v.n)), unit: t('unit.' + v.unit), code: v.unit };
}
export const speed = (bps) => { const p = speedParts(bps); return `${p.value}\u00a0${p.unit}`; };

const FA_DIGITS = /[۰-۹٠-٩]/g;
/** Persian and Arabic digits to Latin, for anything typed by a person. */
export const latin = (v) => String(v)
  .replace(FA_DIGITS, (c) => c.charCodeAt(0) & 15)
  .replace(/٫/g, '.').replace(/[٬\u200c\u200f\u200e\u2066-\u2069]/g, '');

/** Parses a typed number; NaN when it is none. */
export function parseNum(v) {
  const x = latin(v).replace(/[,\s]/g, '');
  return /^-?\d*\.?\d+$|^-?\d+\.$/.test(x) ? Number(x) : NaN;
}

// ---- dates (unix seconds)

function df(opts) {
  const locale = lang === 'fa' ? 'fa-IR-u-ca-persian' : 'en-US';
  return memo('d', Intl.DateTimeFormat, { ...opts, timeZone: zone }, locale);
}
const at = (ts) => new Date(ts * 1000);

export const date = (ts) => df({ year: 'numeric', month: 'long', day: 'numeric' }).format(at(ts));
/** "1405/10/10": in the reader's calendar, but in digits a spreadsheet knows. */
export const latinDate = (ts) => latin(df({ year: 'numeric', month: '2-digit', day: '2-digit' }).formatToParts(at(ts))
  .filter((p) => p.type !== 'literal').sort((a, b) => ORDER.indexOf(a.type) - ORDER.indexOf(b.type)).map((p) => p.value).join('/'));
const ORDER = ['year', 'month', 'day'];
export const day = (ts) => df({ month: 'short', day: 'numeric' }).format(at(ts));
export const weekday = (ts) => df({ weekday: 'long' }).format(at(ts));
export const clock = (ts) => df({ hour: '2-digit', minute: '2-digit', hourCycle: 'h23' }).format(at(ts));
export const clockSec = (ts) => df({ hour: '2-digit', minute: '2-digit', second: '2-digit', hourCycle: 'h23' }).format(at(ts));
export const dateTime = (ts) => t('date.at', { date: date(ts), time: clock(ts) }, { raw: true });
/** "January 2027", «دی ۱۴۰۵»: in Persian the browser puts the year first. */
export function monthName(d) {
  const parts = memo('d', Intl.DateTimeFormat, { year: 'numeric', month: 'long', timeZone: 'UTC' }, lang === 'fa' ? 'fa-IR-u-ca-persian' : 'en-US').formatToParts(d);
  return ['month', 'year'].map((k) => parts.find((p) => p.type === k).value).join(' ');
}

const STEPS = [['second', 60], ['minute', 60], ['hour', 24], ['day', 30], ['month', 12], ['year', Infinity]];
/** "3 minutes ago", "in 5 days". */
export function relative(ts, now = Date.now() / 1000) {
  let v = ts - now;
  if (Math.abs(v) < 45) return t('date.now');
  for (const [unit, size] of STEPS) {
    if (Math.abs(v) < size * .95) return memo('r', Intl.RelativeTimeFormat, { numeric: 'auto' }).format(Math.round(v), unit);
    v /= size;
  }
}

/** "12 days", "3 hours": the largest unit of a duration in seconds. */
export function duration(sec) {
  const units = [['day', 86400], ['hour', 3600], ['minute', 60], ['second', 1]];
  const [unit, size] = units.find(([, s]) => sec >= s) ?? units[3];
  const n = Math.max(0, Math.floor(sec / size));
  return t('dur.' + unit, { n });
}

// ---- countries

export function countryIn(l, code) {
  try { return memo('c', Intl.DisplayNames, { type: 'region', fallback: 'code' }, LOCALE[l]).of(code); } catch { return code; }
}
export const country = (code) => code ? countryIn(lang, code) : t('country.unknown');
export const listJoin = (items) => memo('l', Intl.ListFormat, { type: 'conjunction' }).format(items);
export const compare = (a, b) => memo('s', Intl.Collator, {}).compare(a, b);
