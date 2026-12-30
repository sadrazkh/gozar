// Charts, drawn as SVG at the size of their container. Time always runs left
// to right, in both languages: that is how Persian readers read a time axis
// too. Rankings and meters do follow the reading direction.
import { h, s, uid, clamp } from './dom.js';
import { t, plain, num, compact, BYTE_UNITS, byteSize } from './i18n.js';
import { iconBtn } from './ui.js';

/** Round ticks from 0 to at least max. */
function ticks(max, count = 4) {
  if (max <= 0) return [0, 1];
  const raw = max / count;
  const mag = 10 ** Math.floor(Math.log10(raw));
  const step = [1, 2, 2.5, 5, 10].find((m) => m * mag >= raw * .999) * mag;
  return Array.from({ length: Math.ceil(max / step - 1e-9) + 1 }, (_, i) => i * step);
}

/** Axis for a kind of value: tick positions, their text and the unit over them. */
function axis(kind, max) {
  if (kind === 'count') {
    const v = ticks(Math.max(max, 4));
    return { values: v, text: compact, unit: '' };
  }
  const unit = BYTE_UNITS.findLast((u) => max >= byteSize(u)) ?? 'b';
  const size = byteSize(unit);
  return { values: ticks(max / size).map((v) => v * size), text: (v) => plain(v / size), unit: t('unit.' + unit) };
}

/** Calls draw(width) now and whenever the width changes. */
function responsive(el, draw, signal) {
  let width = 0;
  const ro = new ResizeObserver(([e]) => {
    const w = Math.round(e.contentRect.width);
    if (w && w !== width) { width = w; draw(w); }
  });
  ro.observe(el);
  signal?.addEventListener('abort', () => ro.disconnect());
}

/**
 * Columns over time. points: [{at, value, rows: [[label, text]]}], kind: bytes |
 * count, label(at) for the axis, title(at) for the tooltip.
 */
export function columns({ points, kind, label, title, summary, color = 'edge', height = 236, signal }) {
  const plot = h('div.plot', { style: { height: `${height}px` } });
  const tip = h('div.tip', { hidden: true, role: 'status' });
  const el = h('div.columns', { tabindex: 0, role: 'group', 'aria-label': summary, class: color }, plot, tip);
  const max = Math.max(0, ...points.map((p) => p.value));
  const ax = axis(kind, max);
  const top = ax.values.at(-1);
  const M = { t: 28, r: 2, b: 24, l: 40 };
  let bars = [], at = -1, geo;

  function draw(w) {
    const iw = w - M.l - M.r, ih = height - M.t - M.b;
    const slot = iw / points.length;
    const bw = Math.max(1, Math.min(24, slot - (slot > 6 ? 2 : 1)));
    const x = (i) => M.l + slot * i + slot / 2;
    const y = (v) => M.t + ih - v / top * ih;
    const every = Math.ceil(points.length / clamp(Math.floor(iw / 68), 2, 10));
    geo = { slot, x, w };
    bars = points.map((p, i) => {
      const bh = p.value ? Math.max(1.5, M.t + ih - y(p.value)) : 0;
      const r = Math.min(4, bw / 2, bh);
      const l = x(i) - bw / 2, b = M.t + ih;
      return s('path.col', { d: bh ? `M${l} ${b}v${-(bh - r)}q0 ${-r} ${r} ${-r}h${bw - 2 * r}q${r} 0 ${r} ${r}v${bh - r}z` : '' });
    });
    plot.replaceChildren(s('svg', { width: w, height, 'aria-hidden': 'true' },
      ax.values.map((v) => [
        s('line.grid', { x1: M.l, x2: w - M.r, y1: Math.round(y(v)) + .5, y2: Math.round(y(v)) + .5, class: v ? '' : 'base' }),
        s('text.tick.y', { x: M.l - 8, y: y(v) + 4, 'text-anchor': 'end' }, ax.text(v)),
      ]),
      ax.unit && s('text.tick.unit', { x: 0, y: 11 }, ax.unit),
      // The last label counts from the end, so "today" is always named.
      points.map((p, i) => (points.length - 1 - i) % every === 0 && s('text.tick', { x: clamp(x(i), M.l + 14, w - 18), y: height - 6, 'text-anchor': 'middle' }, label(p.at))),
      bars));
    at = -1;
  }

  function show(i) {
    if (i === at || !geo) return;
    bars[at]?.classList.remove('on');
    at = i;
    el.classList.toggle('hovering', i >= 0);
    tip.hidden = i < 0;
    if (i < 0) return;
    bars[i].classList.add('on');
    tip.replaceChildren(h('b', title(points[i].at)), h('dl', points[i].rows.map(([k, v]) => h('div', h('dt', k), h('dd.num', v)))));
    const half = tip.offsetWidth / 2;
    tip.style.left = `${clamp(geo.x(i), half, geo.w - half)}px`;
  }
  const index = (e) => {
    const x = e.clientX - plot.getBoundingClientRect().left - M.l;
    return clamp(Math.floor(x / geo.slot), 0, points.length - 1);
  };
  plot.addEventListener('pointermove', (e) => show(index(e)));
  plot.addEventListener('pointerdown', (e) => show(index(e)));
  plot.addEventListener('pointerleave', () => show(-1));
  el.addEventListener('blur', () => show(-1));
  el.addEventListener('keydown', (e) => {
    const by = { ArrowLeft: -1, ArrowRight: 1 }[e.key];
    if (!by) return;
    e.preventDefault();
    show(at < 0 ? points.length - 1 : clamp(at + by, 0, points.length - 1));
  });
  responsive(plot, draw, signal);
  return el;
}

/** The same numbers as a table. rows: [[cell, ...]] */
export const table = (head, rows, caption) => h('div.table-scroll', { tabindex: 0, role: 'region', 'aria-label': caption },
  h('table.table.compact', h('caption.sr-only', caption), h('thead', h('tr', head.map((x) => h('th', { scope: 'col' }, x)))),
    h('tbody', rows.map((r) => h('tr', r.map((c, i) => i ? h('td.num', c) : h('th', { scope: 'row' }, c)))))));

/** A button that swaps a chart for its table and back. */
export function tableToggle(chart, makeTable) {
  const holder = h('div', chart);
  let tab = false;
  const id = uid('tab');
  const button = iconBtn('table', t('chart.as_table'), {
    id, size: 16, onclick: () => {
      tab = !tab;
      holder.replaceChildren(tab ? makeTable() : chart);
      button.setAttribute('aria-pressed', String(tab));
    },
  });
  button.setAttribute('aria-pressed', 'false');
  return { holder, button };
}

const path = (pts) => pts.map(([x, y], i) => `${i ? 'L' : 'M'}${x.toFixed(1)} ${y.toFixed(1)}`).join('');
const calm = matchMedia('(prefers-reduced-motion: reduce)');

/** Two minutes of live throughput. update(samples) slides it along. */
export function liveChart({ height = 84, signal, bare } = {}) {
  const id = uid('clip');
  const plot = h('div.plot', { style: { height: `${height}px` }, role: 'img', 'aria-label': t('live.chart') });
  let width = 0, samples = [], top = 0;

  function draw(slide) {
    if (!width || samples.length < 2) return;
    const peak = Math.max(1, ...samples.map((p) => Math.max(p.out_bps, p.in_bps)));
    // Grow at once, shrink only when there is a lot of room, so the line does not breathe.
    if (peak > top || peak < top * .5) top = peak * 1.15;
    const now = samples.at(-1).at, step = width / 118;
    const x = (p) => width - (now - p.at) * step + 2 * step;
    const y = (v) => height - 1 - v / top * (height - 6);
    const out = samples.map((p) => [x(p), y(p.out_bps)]);
    const g = s('g', s('path.area', { d: `${path(out)}L${out.at(-1)[0]} ${height}L${out[0][0]} ${height}z` }), s('path.line.out', { d: path(out) }),
      !bare && s('path.line.in', { d: path(samples.map((p) => [x(p), y(p.in_bps)])) }));
    plot.replaceChildren(s('svg', { width, height, 'aria-hidden': 'true' },
      s('defs', s('clipPath', { id }, s('rect', { width, height }))),
      !bare && s('line.grid.base', { x1: 0, x2: width, y1: height - .5, y2: height - .5 }),
      s('g', { 'clip-path': `url(#${id})` }, g)));
    if (slide && !calm.matches) g.animate([{ transform: 'none' }, { transform: `translateX(${-2 * step}px)` }], { duration: 2000, fill: 'forwards' });
    else g.setAttribute('transform', `translate(${-2 * step})`);
    return top;
  }
  responsive(plot, (w) => { width = w; draw(false); }, signal);
  return { el: plot, update(next) { samples = next; draw(true); } };
}

/**
 * A ranking. rows: [{label, value, text, href, title}]; bars start where
 * reading starts.
 */
export function ranking(rows, { label }) {
  const max = Math.max(1, ...rows.map((r) => r.value));
  return h('ol.ranking', { 'aria-label': label }, rows.map((r) => {
    const inner = [h('span.rank-label', r.label), h('span.rank-value.num', r.text), h('span.rank-bar', h('i', { style: { 'inline-size': `${r.value / max * 100}%` } }))];
    return h('li', { title: r.title }, r.href ? h('a', { href: r.href }, inner) : inner);
  }));
}

/** "+12%" against the previous period. good: which direction is good, if any. */
export function delta(now, before, { good = 0 } = {}) {
  if (!before) return h('span.delta', t('delta.none'));
  const change = (now - before) / before * 100;
  const dir = Math.abs(change) < .5 ? 0 : Math.sign(change);
  const cls = !dir || !good ? '' : dir === good ? 'good' : 'bad';
  const size = Math.abs(change) >= 1000 ? t('delta.times', { n: num(now / before) }) : plainPercent(Math.abs(change));
  return h('span.delta', { class: cls, title: t('delta.title') },
    dir !== 0 && s('svg', { width: 8, height: 8, viewBox: '0 0 8 8', 'aria-hidden': 'true' }, s('path', { d: dir > 0 ? 'M4 1l3.5 6h-7z' : 'M4 7L.5 1h7z', fill: 'currentColor' })),
    h('span.sr-only', t(dir > 0 ? 'delta.up' : dir < 0 ? 'delta.down' : 'delta.same')), dir ? size : t('delta.same'));
}
const plainPercent = (v) => t('delta.percent', { v: num(v) }, { raw: true });
