// Tiny DOM builder. Strings always become text nodes, so data from the server
// (a request path is attacker-controlled) can never become markup.

const SVG = 'http://www.w3.org/2000/svg';

function append(el, kids) {
  for (const k of kids) {
    if (k == null || k === false || k === true) continue;
    if (Array.isArray(k)) append(el, k);
    else el.append(k instanceof Node ? k : String(k));
  }
}

function setAttrs(el, attrs) {
  for (const [k, v] of Object.entries(attrs)) {
    if (v == null || v === false) continue;
    if (k.startsWith('on')) el.addEventListener(k.slice(2), v);
    else if (k === 'class') el.classList.add(...String(v).split(/\s+/).filter(Boolean));
    else if (k === 'style') for (const [p, x] of Object.entries(v)) el.style.setProperty(p, x);
    else if (k === 'data') Object.assign(el.dataset, v);
    else if (k === 'value' || k === 'checked' || k === 'selected' || k === 'indeterminate') el[k] = v;
    else el.setAttribute(k, v === true ? '' : v);
  }
}

function build(el, spec, rest) {
  const classes = spec.split('.');
  if (classes.length > 1) el.setAttribute('class', classes.slice(1).join(' '));
  let kids = rest;
  const first = rest[0];
  if (first && typeof first === 'object' && !(first instanceof Node) && !Array.isArray(first)) {
    kids = rest.slice(1);
    append(el, kids);
    setAttrs(el, first); // after the children: a <select> needs its options before its value
    return el;
  }
  append(el, kids);
  return el;
}

/** h('div.card', {onclick}, 'text', node, [more]) */
export const h = (spec, ...rest) => build(document.createElement(spec.split('.')[0]), spec, rest);

/** The same for SVG elements. */
export const s = (spec, ...rest) => build(document.createElementNS(SVG, spec.split('.')[0]), spec, rest);

/** Replaces the children of el, keeping focus and caret on the control with the same id. */
export function swap(el, ...kids) {
  const active = document.activeElement;
  const id = active && el.contains(active) ? active.id : '';
  const caret = id && 'selectionStart' in active ? [active.selectionStart, active.selectionEnd] : null;
  el.replaceChildren();
  append(el, kids);
  if (!id) return;
  const again = document.getElementById(id);
  if (!again || !el.contains(again)) return;
  again.focus({ preventScroll: true });
  if (caret && caret[0] != null) {
    try { again.setSelectionRange(...caret); } catch { /* not a text control */ }
  }
}

/** Runs fn every ms while the tab is visible and signal is not aborted. */
export function poll(fn, ms, signal) {
  let timer = 0;
  const stop = () => { clearTimeout(timer); timer = 0; };
  const next = () => { stop(); if (!signal.aborted && !document.hidden) timer = setTimeout(run, ms); };
  const run = async () => { try { await fn(); } catch { /* the banner reports lost connections */ } next(); };
  const seen = () => { if (document.hidden) stop(); else if (!timer) run(); };
  document.addEventListener('visibilitychange', seen, { signal });
  signal.addEventListener('abort', stop);
  next();
}

let seq = 0;
export const uid = (prefix = 'x') => `${prefix}-${++seq}`;

export const get = (obj, path) => path.split('.').reduce((o, k) => o?.[k], obj);
export function set(obj, path, value) {
  const keys = path.split('.');
  const last = keys.pop();
  keys.reduce((o, k) => o[k], obj)[last] = value;
}
export const clone = (v) => structuredClone(v);
export const same = (a, b) => JSON.stringify(a) === JSON.stringify(b);
export const clamp = (v, lo, hi) => Math.min(hi, Math.max(lo, v));
