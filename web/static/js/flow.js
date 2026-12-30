// The signature picture: visitors by country, parted into those who pass
// through this server (the gate, turquoise) and those our DNS sent straight to
// the origin (saffron). Band widths are real counts; the drifting dots follow
// the live load. The whole picture mirrors in RTL: it is read, not measured.
import { h, s, swap, clamp } from './dom.js';
import { icon } from './icons.js';
import { t, isRTL, share, num, percent, country } from './i18n.js';

/** Picks the most telling counts a Stats object has. */
export function flowData(stats) {
  const dns = stats.dns.filter((d) => d.edge + d.direct > 0);
  if (dns.length) return { basis: 'dns', rows: dns.map((d) => ({ code: d.country, edge: d.edge, direct: d.direct })) };
  return { basis: 'requests', rows: stats.countries.filter((c) => c.requests > 0).map((c) => ({ code: c.country, edge: c.requests, direct: 0 })) };
}

export const flowTotals = (rows) => rows.reduce((a, r) => ({ edge: a.edge + r.edge, direct: a.direct + r.direct }), { edge: 0, direct: 0 });

function top(rows, n) {
  const sorted = [...rows].sort((a, b) => b.edge + b.direct - a.edge - a.direct);
  if (sorted.length <= n) return sorted;
  const rest = sorted.slice(n - 1);
  return [...sorted.slice(0, n - 1), { ...flowTotals(rest), code: '*', count: rest.length }];
}

const bez = (a, b, u) => { const v = 1 - u; return a * v * v * (v + 3 * u) + b * u * u * (u + 3 * v); };
const bezX = (a, b, u) => { const v = 1 - u, m = (a + b) / 2; return a * v * v * v + 3 * m * u * v * (v + u) + b * u * u * u; };
const calm = matchMedia('(prefers-reduced-motion: reduce)');

/**
 * data: {rows, basis, cached (0..1), origins: node}. Returns {el, live(sample)}.
 */
export function flow(data, { signal }) {
  const svg = s('svg.flow-bands', { 'aria-hidden': 'true' });
  const canvas = h('canvas.flow-dots', { 'aria-hidden': 'true' });
  const labels = h('div.flow-labels');
  const el = h('div.flow', { role: 'group', 'aria-label': t('flow.title') }, svg, canvas, labels);
  const edgeBox = h('div.flow-share.edge'), directBox = h('div.flow-share.direct');
  const total = flowTotals(data.rows);
  let geo, dots = [], now = { out_bps: 0, rps: 0 }, load = .4, peak = 1, picked = -1;

  function layout(W) {
    const narrow = W < 580;
    const rows = top(data.rows, narrow ? 5 : 7);
    const sum = total.edge + total.direct;
    const labelW = narrow ? 104 : 168, endW = narrow ? 58 : 148;
    const xs = labelW + 8, xe = W - endW, gw = narrow ? 42 : 58;
    const xg = xs + (xe - xs) * (narrow ? .55 : .5);
    const thick = narrow ? 104 : 136, slotMin = narrow ? 30 : 32, gap = 6;
    const k = thick / sum;
    const slots = rows.map((r) => Math.max(slotMin, (r.edge + r.direct) * k + gap));
    const left = slots.reduce((a, b) => a + b, 0);
    const T = narrow ? 92 : 100, mid = narrow ? 66 : 72, B = 62;
    const eT = Math.max(total.edge * k, 3), dT = Math.max(total.direct * k, 3);
    const H = Math.max(T + eT + mid + dT + B, left + 24);
    const shift = (H - (T + eT + mid + dT + B)) / 2;
    const edgeY = T + shift, directY = edgeY + eT + mid;

    let y = (H - left) / 2, e = edgeY, d = directY;
    const bands = rows.map((r, i) => {
      const th = (r.edge + r.direct) * k, y0 = y + (slots[i] - th) / 2;
      const b = { ...r, mid: y + slots[i] / 2, slot: slots[i], y0, th, e0: y0, e1: y0 + r.edge * k, d1: y0 + th, E0: e, E1: e + r.edge * k, D0: d, D1: d + r.direct * k };
      e = b.E1; d = b.D1; y += slots[i];
      return b;
    });
    const eOut = Math.max(2, eT * (1 - data.cached));
    const oy = (edgeY + directY + dT) / 2 - (eOut + dT + 3) / 2;
    geo = {
      W, H, narrow, rows, bands, xs, xg, xe, gw, x1: xg - gw / 2, x2: xg + gw / 2, edgeY, eT, directY, dT, eOut, oy,
      eMid: edgeY + eT / 2, labelW, endW, X: isRTL() ? (x) => W - x : (x) => x,
    };
    draw();
    place();
    seed();
    paint();
  }

  function ribbon(xa, a0, a1, xb, b0, b1) {
    const { X } = geo, m = (xa + xb) / 2, min = Math.max(0, 1 - (a1 - a0)) / 2;
    [a0, a1, b0, b1] = [a0 - min, a1 + min, b0 - min, b1 + min];
    return `M${X(xa)} ${a0}C${X(m)} ${a0} ${X(m)} ${b0} ${X(xb)} ${b0}L${X(xb)} ${b1}C${X(m)} ${b1} ${X(m)} ${a1} ${X(xa)} ${a1}z`;
  }

  function draw() {
    const g = geo, { X, gw, xg, x1, x2 } = g;
    svg.setAttribute('width', g.W);
    svg.setAttribute('height', g.H);
    el.style.height = `${g.H}px`;
    const foot = g.edgeY + g.eT + 18, spring = g.edgeY - 8, apex = spring - gw * .66;
    const c = (dx, y) => `${X(xg + dx)} ${y}`;
    const arch = `M${c(-gw / 2, foot)}L${c(-gw / 2, spring)}C${c(-gw / 2, spring - gw * .3)} ${c(-gw * .2, spring - gw * .4)} ${c(0, apex)}`
      + `C${c(gw * .2, spring - gw * .4)} ${c(gw / 2, spring - gw * .3)} ${c(gw / 2, spring)}L${c(gw / 2, foot)}`;
    const lane = (cls, d) => s('path', { class: cls, d });
    const eMid = g.edgeY + g.eT / 2;
    swap(svg,
      g.bands.map((b, i) => [
        b.edge > 0 && lane(`band edge b${i}`, ribbon(g.xs, b.e0, b.e1, x1, b.E0, b.E1)),
        b.direct > 0 && lane(`band direct b${i}`, ribbon(g.xs, b.e1, b.d1, xg, b.D0, b.D1)),
        s('rect.node', { x: Math.min(X(g.xs - 4), X(g.xs)), y: b.y0 - (b.th < 2 ? 1 : 0), width: 4, height: Math.max(2, b.th), rx: 1 }),
      ]),
      total.edge > 0 && lane('band edge out', ribbon(x2, eMid - g.eOut / 2, eMid + g.eOut / 2, g.xe, g.oy, g.oy + g.eOut)),
      total.direct > 0 ? lane('band direct out', ribbon(xg, g.directY, g.directY + g.dT, g.xe, g.oy + g.eOut + 3, g.oy + g.eOut + 3 + g.dT))
        : s('path.ghost', { d: `M${X(xg - gw)} ${g.directY}H${X(xg + gw)}` }),
      s('path.gate-floor', { d: arch + 'z' }),
      total.edge > 0 && s('rect.gate-lane', { x: Math.min(X(x1), X(x2)), y: g.edgeY, width: gw, height: g.eT }),
      s('path.gate', { d: arch }),
      s('path.gate', { d: `M${c(-gw / 2 - 7, foot)}H${X(xg + gw / 2 + 7)}` }),
      s('rect.node', { x: Math.min(X(g.xe), X(g.xe + 4)), y: g.oy, width: 4, height: g.eOut + (total.direct ? g.dT + 3 : 0), rx: 1 }));
  }

  const spot = (node, x, y, w, cls = '') => {
    const { X, W } = geo;
    node.style.top = `${y}px`;
    node.style.insetInlineStart = `${isRTL() ? W - X(x) : X(x)}px`;
    node.style.inlineSize = `${w}px`;
    if (cls) node.className = cls;
    return node;
  };

  function place() {
    const g = geo;
    const people = g.bands.map((b, i) => {
      const name = b.code === '*' ? t('flow.others', { n: b.count }) : country(b.code);
      const all = b.edge + b.direct;
      return spot(h('button.flow-row', {
        type: 'button', 'aria-label': t('flow.row', { name, share: share(all, total.edge + total.direct), edge: b.edge, direct: b.direct }),
        onpointerenter: () => pick(i), onpointerleave: () => pick(-1), onfocus: () => pick(i), onblur: () => pick(-1),
      }, h('span', name), h('b.num', share(all, total.edge + total.direct))), 0, b.mid, g.labelW);
    });
    // The captions may run past the end of the bands: nothing else is above or below there.
    const after = g.x2 + 14, room = g.W - after;
    if (g.narrow) {
      spot(edgeBox, 0, 4, g.W);
      spot(directBox, 0, g.H - 50, g.W);
    } else {
      spot(edgeBox, after, Math.max(2, g.edgeY - 82), room);
      spot(directBox, after - g.gw / 2, g.directY + g.dT + 8, room + g.gw / 2);
    }
    const end = spot(h('div.flow-end', icon('origins', { size: 18 }), h('b', t('flow.origins')), h('span', data.origins)), g.xe + 14, g.oy + (g.eOut + g.dT) / 2, g.endW - 14);
    swap(labels, people, edgeBox, directBox, end);
    say();
  }

  /** The two captions; while a country is picked they speak about it alone. */
  function say() {
    const b = geo.bands[picked];
    const part = b ?? total, all = part.edge + part.direct;
    const name = b && (b.code === '*' ? t('flow.others', { n: b.count }) : country(b.code));
    swap(edgeBox, h('strong', h('b', share(part.edge, all)), ' ', b ? t('flow.edge_of', { name }) : t('flow.edge')),
      h('span', b ? t(`flow.count_${data.basis}`, { n: b.edge }) : geo.narrow ? t('flow.live_short', { speed: now.speed ?? '…' }) : t('flow.live', { speed: now.speed ?? '…', rps: Math.round(now.rps) })),
      !b && !geo.narrow && data.cached >= .01 && h('span', t('flow.cached', { share: percent(data.cached * 100) })));
    swap(directBox, h('strong', h('b', share(part.direct, all)), ' ', b ? t('flow.direct_of', { name }) : t('flow.direct')),
      h('span', b ? t(`flow.count_${data.basis}`, { n: b.direct }) : t(total.direct ? 'flow.direct_note' : 'flow.direct_none')));
  }
  function pick(i) {
    picked = i;
    el.classList.toggle('picking', i >= 0);
    for (const p of svg.querySelectorAll('.band')) p.classList.toggle('on', p.classList.contains('b' + i));
    say();
  }

  // ---- drifting dots

  const css = getComputedStyle(document.documentElement);
  let ink = {};
  const paint = () => { ink = { edge: css.getPropertyValue('--edge'), direct: css.getPropertyValue('--direct'), gate: css.getPropertyValue('--surface') }; };
  const weighted = (kind) => {
    let r = Math.random() * total[kind];
    return geo.bands.find((b) => (r -= b[kind]) <= 0) ?? geo.bands[0];
  };
  const spawn = (kind, u = 0) => ({ kind, b: weighted(kind), lane: .15 + Math.random() * .7, u, cached: Math.random() < data.cached, pace: .8 + Math.random() * .4 });

  function seed() {
    const sum = total.edge + total.direct;
    const n = geo.narrow ? 34 : 64;
    dots = ['edge', 'direct'].flatMap((kind) => total[kind]
      ? Array.from({ length: Math.max(5, Math.round(n * total[kind] / sum)) }, () => spawn(kind, Math.random() * 3)) : []);
  }

  /** u runs 0..1 to the gate, 1..2 inside it, 2..3 on to the origin. */
  function where(p) {
    const g = geo, b = p.b, L = p.lane;
    const mix = (a, z) => a + (z - a) * L;
    if (p.kind === 'edge') {
      const inY = mix(b.E0, b.E1), rel = (inY - g.edgeY) / g.eT;
      if (p.u < 1) return [bezX(g.xs, g.x1, p.u), bez(mix(b.e0, b.e1), inY, p.u)];
      if (p.u < 2) return [g.x1 + (p.u - 1) * g.gw, inY];
      return [bezX(g.x2, g.xe, p.u - 2), bez(g.eMid + (rel - .5) * g.eOut, g.oy + rel * g.eOut, p.u - 2)];
    }
    const atY = mix(b.D0, b.D1), rel = (atY - g.directY) / g.dT, half = p.u / 1.5;
    if (half < 1) return [bezX(g.xs, g.xg, half), bez(mix(b.e1, b.d1), atY, half)];
    return [bezX(g.xg, g.xe, half - 1), bez(atY, g.oy + g.eOut + 3 + rel * g.dT, half - 1)];
  }

  let frame = 0, before = 0, onScreen = true;
  function step(time) {
    frame = 0;
    const dt = Math.min(.05, (time - before) / 1000);
    before = time;
    const c = canvas.getContext('2d'), ratio = devicePixelRatio || 1, { W, H, X } = geo;
    if (canvas.width !== Math.round(W * ratio) || canvas.height !== Math.round(H * ratio)) {
      canvas.width = Math.round(W * ratio);
      canvas.height = Math.round(H * ratio);
      canvas.style.width = `${W}px`;
      canvas.style.height = `${H}px`;
    }
    c.setTransform(ratio, 0, 0, ratio, 0, 0);
    c.clearRect(0, 0, W, H);
    dots.forEach((p, i) => {
      // We see the load of what passes here; of direct visitors only that they came.
      const inGate = p.kind === 'edge' && p.u >= 1 && p.u < 2;
      p.u += dt * p.pace * (p.kind === 'edge' ? .12 + .3 * load : .2) * (inGate ? 2.4 : 1);
      if (p.u >= 3 || (p.cached && p.u >= 2)) { dots[i] = spawn(p.kind); return; }
      const b = p.b;
      if (picked >= 0 && b !== geo.bands[picked]) return;
      const [x, y] = where(p);
      c.globalAlpha = clamp(Math.min(p.u, 3 - p.u) * 6, 0, .9);
      c.fillStyle = inGate ? ink.gate : ink[p.kind];
      c.beginPath();
      c.arc(X(x), y, geo.narrow ? 1.4 : 1.7, 0, 7);
      c.fill();
    });
    run();
  }
  function run() {
    if (!frame && onScreen && geo && !calm.matches && !signal.aborted) frame = requestAnimationFrame(step);
  }

  const ro = new ResizeObserver(([e]) => { const w = Math.round(e.contentRect.width); if (w && w !== geo?.W) { layout(w); run(); } });
  ro.observe(labels);
  const io = new IntersectionObserver(([e]) => { onScreen = e.isIntersecting; run(); });
  io.observe(el);
  const mo = new MutationObserver(paint);
  mo.observe(document.documentElement, { attributeFilter: ['data-theme'] });
  signal.addEventListener('abort', () => { ro.disconnect(); io.disconnect(); mo.disconnect(); cancelAnimationFrame(frame); });

  return {
    el,
    live(sample, speedText) {
      now = { ...sample, speed: speedText };
      peak = Math.max(peak * .98, sample.out_bps, 1);
      load += (sample.out_bps / peak - load) * .5;
      if (geo && picked < 0) say();
    },
  };
}

/** The numbers behind the picture. */
export const flowRows = (rows) => [...rows].sort((a, b) => b.edge + b.direct - a.edge - a.direct)
  .map((r) => [country(r.code), num(r.edge), num(r.direct), share(r.direct, r.edge + r.direct)]);
