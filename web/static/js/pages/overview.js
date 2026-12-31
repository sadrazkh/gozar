import { h, swap, poll } from '../dom.js';
import { icon } from '../icons.js';
import { api } from '../api.js';
import { t, tn, brand, num, compact, percent, share, bytes, speed, speedParts, day, date, clock, dateTime } from '../i18n.js';
import { state, setupDone } from '../state.js';
import { onLive, latest } from '../live.js';
import { attention } from '../domains.js';
import { columns, table, tableToggle, liveChart, ranking, delta } from '../charts.js';
import { flow, flowData, flowRows, flowTotals } from '../flow.js';
import { btn, seg, card, region, empty, bone } from '../ui.js';
import { countryTag } from '../countries.js';

export const RANGES = ['24h', '7d', '30d', '90d'];
const RANGE_KEY = 'gozar.range';

export function savedRange() {
  try { const r = sessionStorage.getItem(RANGE_KEY); return RANGES.includes(r) ? r : '7d'; } catch { return '7d'; }
}
export function rangePicker(value, onchange) {
  return seg({
    id: 'range', label: t('range.label'), value, options: RANGES.map((r) => ({ value: r, label: t('range.' + r) })),
    onchange: (r) => { try { sessionStorage.setItem(RANGE_KEY, r); } catch { /* private mode */ } onchange(r); },
  });
}

export function overviewPage(ctx) {
  ctx.title(t('nav.overview'));
  let range = savedRange();
  const view = ctx.keep.traffic ??= { metric: 'traffic', tab: false };
  const { signal } = ctx;
  const setup = !setupDone() && checklist();

  const body = region(async (sig) => {
    const [stats, views] = await Promise.all([api.overview(range, sig), api.domains(sig)]);
    return { stats, views };
  }, ({ stats, views }, live) => {
    if (!views.length) return setup ? [] : [firstDomain()];
    const items = attention(views);
    const picture = flowCard(stats, views, live);
    return [
      h('div.over-top', { class: items.length ? '' : 'alone' }, picture, items.length > 0 && attentionCard(items)),
      trafficCard(stats, { signal: live, view }),
      h('div.halves', countriesCard(stats), topCard(stats)),
    ];
  }, { signal, bones: bones, cls: 'stack' });

  body.load();
  poll(body.load, 60000, signal);

  return h('div.page', h('header.page-head', h('div', h('h1', t('nav.overview')), h('p.dim', t('overview.sub', { name: brand(state.me.brand_name) }))),
    h('div.page-actions', rangePicker(range, (r) => { range = r; body.load(); }), btn(t('domains.add'), { kind: 'primary', icon: 'plus', href: '#/domains/new' }))),
  setup, body.el);
}

const bones = () => h('div.stack', { 'aria-hidden': 'true' }, bone('100%', '380px'), bone('100%', '340px'), h('div.halves', bone('100%', '260px'), bone('100%', '260px')));

const firstDomain = () => card({}, empty({
  icon: 'domains', title: t('domains.empty'), text: t('domains.empty_text'), action: btn(t('domains.add'), { kind: 'primary', icon: 'plus', href: '#/domains/new' }),
}));

// ---- first run

function checklist() {
  const { setup } = state.me;
  const steps = [['edge_ipv4', '#/settings/server'], ['edge_zone', '#/settings/server'], ['geo', '#/settings/geo'], ['domains', '#/domains/new']];
  const next = steps.find(([k]) => !setup[k])[0];
  const done = steps.filter(([k]) => setup[k]).length;
  return h('section.setup', { 'aria-labelledby': 'setup-title' },
    h('div.setup-head', h('h2', { id: 'setup-title' }, t('setup.title')), h('p.dim', t('setup.progress', { done, all: steps.length }))),
    h('ol', steps.map(([k, href], i) => h('li', { class: setup[k] ? 'done' : k === next ? 'next' : '' },
      h('span.setup-mark', setup[k] ? icon('check', { size: 16 }) : num(i + 1)),
      h('div', h('h3', t('setup.' + k)), h('p', t(`setup.${k}_text`)),
        setup[k] ? h('span.small.dimmer', t('setup.done')) : btn(t(`setup.${k}_go`), { kind: k === next ? 'primary' : 'plain', small: true, href }))))));
}

// ---- the flow

export function flowCard(stats, views, signal, { domain } = {}) {
  const data = flowData(stats);
  const sum = flowTotals(data.rows);
  const all = sum.edge + sum.direct;
  const online = liveStrip(signal, domain?.id);
  if (!all) {
    return card({ title: t('flow.title'), cls: 'flow-card' }, h('div.flow-none', icon('route', { size: 28, flip: true }), h('p', t('flow.empty'))), online.el);
  }
  const origins = views.flatMap((v) => v.origins);
  const down = origins.filter((o) => o.checked_at && !o.up).length;
  const picture = flow({
    ...data, cached: stats.totals.requests ? stats.totals.hits / stats.totals.requests : 0,
    origins: down ? t('flow.origins_down', { n: down }) : t('flow.origins_ok', { n: origins.length }),
  }, { signal });
  online.onSample((x) => picture.live(x, speed(x.out_bps + x.in_bps)));
  const tab = tableToggle(picture.el, () => table([t('stat.country'), t('flow.through'), t('flow.straight'), t('flow.straight_share')], flowRows(data.rows), t('flow.title')));
  // Savings are only claimed where our DNS really made the choice.
  // Without an answer of our DNS, nothing is known about those who went direct.
  const ours = (domain ? [domain] : views.map((v) => v.domain)).some((d) => d.mode !== 'proxy');
  const headline = data.basis === 'requests' ? t(ours ? 'flow.no_dns' : 'flow.all_edge')
    : sum.direct ? tn('flow.saving', { share: h('b.direct', share(sum.direct, all)) }) : t('flow.no_saving');
  return card({ title: headline, hint: t(data.basis === 'dns' ? 'flow.basis_dns' : ours ? 'flow.basis_no_dns' : 'flow.basis_requests', { n: all }), actions: tab.button, cls: 'flow-card' }, tab.holder, online.el);
}

/** Live numbers under the picture; id limits them to one domain. */
export function liveStrip(signal, id) {
  const chart = liveChart({ height: 56, signal });
  const cells = Object.fromEntries(['out', 'in', 'rps', 'conns'].map((k) => [k, h('dd.num')]));
  const fig = (el, bps) => { const p = speedParts(bps); swap(el, p.value, h('small', p.unit)); };
  let sink = null;
  const history = [];
  onLive((live) => {
    const x = id ? live.domains[id] ?? { in_bps: 0, out_bps: 0, rps: 0, conns: 0 } : latest(live);
    fig(cells.out, x.out_bps);
    fig(cells.in, x.in_bps);
    cells.rps.textContent = num(x.rps);
    cells.conns.textContent = num(x.conns);
    // The server keeps samples for the whole machine only; a domain's line starts when its page opens.
    if (id) { history.push({ ...x, at: live.samples.at(-1)?.at ?? 0 }); if (history.length > 60) history.shift(); }
    chart.update(id ? history : live.samples);
    sink?.(x);
  }, signal);
  return {
    el: h('div.live-strip', h('dl', [['out', 'live.out'], ['in', 'live.in'], ['rps', 'live.rps'], ['conns', 'live.conns']].map(([k, label]) => h('div', { class: k }, h('dt', t(label)), cells[k]))), chart.el),
    onSample: (fn) => { sink = fn; },
  };
}

// ---- traffic

const METRICS = {
  traffic: { kind: 'bytes', of: (p) => p.bytes_in + p.bytes_out, color: 'edge' },
  requests: { kind: 'count', of: (p) => p.requests, color: 'edge' },
  cached: { kind: 'count', of: (p) => p.hits, color: 'edge' },
  errors: { kind: 'count', of: (p) => p.err_5xx, color: 'bad', good: -1 },
};

/** Four figures that double as tabs for the chart under them. */
export function trafficCard(stats, { signal, view, actions }) {
  const title = t('traffic.title');
  const { totals, previous, step } = stats;
  const rate = (p) => p.requests ? p.hits / p.requests * 100 : 0;
  const figure = {
    traffic: bytes(METRICS.traffic.of(totals)), requests: compact(totals.requests), cached: percent(rate(totals)), errors: compact(totals.err_5xx),
  };
  const change = {
    traffic: delta(METRICS.traffic.of(totals), METRICS.traffic.of(previous)), requests: delta(totals.requests, previous.requests),
    cached: delta(rate(totals), rate(previous), { good: 1 }), errors: delta(totals.err_5xx, previous.err_5xx, { good: -1 }),
  };
  const hourly = step < 86400;
  // The middle of a day is the same day in any nearby time zone.
  const mid = (at) => hourly ? at : at + 43200;
  const rowsOf = (p) => [
    [t('stat.out'), bytes(p.bytes_out)], [t('stat.in'), bytes(p.bytes_in)], [t('stat.requests'), num(p.requests)],
    [t('stat.hits'), num(p.hits)], [t('stat.err5'), num(p.err_5xx)],
  ];
  const holder = h('div.chart-holder', { role: 'tabpanel' });

  function draw() {
    const m = METRICS[view.metric];
    for (const b of tabs) b.setAttribute('aria-selected', String(b.dataset.metric === view.metric));
    const caption = `${title} - ${t('metric.' + view.metric)}`;
    holder.replaceChildren(view.tab
      ? table([hourly ? t('stat.hour') : t('stat.day'), t('stat.out'), t('stat.in'), t('stat.requests'), t('stat.hits'), t('stat.err4'), t('stat.err5')],
        stats.series.toReversed().map((p) => [hourly ? dateTime(p.at) : date(mid(p.at)), bytes(p.bytes_out), bytes(p.bytes_in), num(p.requests), num(p.hits), num(p.err_4xx), num(p.err_5xx)]), caption)
      : columns({
        points: stats.series.map((p) => ({ at: p.at, value: m.of(p), rows: rowsOf(p) })), kind: m.kind, color: m.color, signal,
        label: (at) => hourly ? clock(at) : day(mid(at)), title: (at) => hourly ? dateTime(at) : date(mid(at)), summary: `${caption}: ${figure[view.metric]}. ${t('chart.keys')}`,
      }));
  }
  const tabs = Object.keys(METRICS).map((k) => h('button.metric', {
    type: 'button', role: 'tab', data: { metric: k }, onclick: () => { view.metric = k; draw(); },
  }, h('span.metric-name', t('metric.' + k)), h('b', figure[k]), change[k]));
  const toggle = btn(t('chart.table'), { kind: 'ghost', small: true, icon: 'table', onclick: () => { view.tab = !view.tab; toggle.setAttribute('aria-pressed', String(view.tab)); draw(); } });
  toggle.setAttribute('aria-pressed', String(view.tab));
  draw();
  return card({ title, hint: t('traffic.compare_' + stats.range, { n: stats.series.length }), actions: [actions, toggle], cls: 'traffic-card' }, h('div.metrics', { role: 'tablist', 'aria-label': title }, tabs), holder);
}

// ---- rankings

export function countriesCard(stats) {
  const sum = stats.countries.reduce((a, c) => a + c.bytes, 0);
  const rows = stats.countries.slice(0, 8).map((c) => ({
    label: countryTag(c.country), value: c.bytes, text: bytes(c.bytes), title: t('countries.row', { share: share(c.bytes, sum), requests: c.requests }),
  }));
  return card({ title: t('countries.title'), hint: t('countries.hint') },
    rows.length ? ranking(rows, { label: t('countries.title') }) : h('p.nothing', t('stat.nothing')),
    h('p.credit', h('a', { href: 'https://db-ip.com', target: '_blank', rel: 'noopener' }, 'IP Geolocation by DB-IP')));
}

function topCard(stats) {
  const rows = stats.top.map((d) => ({ label: h('span.ltr.sans', d.name), value: d.bytes, text: bytes(d.bytes), href: `#/domains/${d.domain_id}`, title: t('top.row', { requests: d.requests }) }));
  return card({ title: t('top.title'), hint: t('top.hint') }, rows.length ? ranking(rows, { label: t('top.title') }) : h('p.nothing', t('stat.nothing')));
}

// ---- needs attention

function attentionCard(items) {
  const LIMIT = 6;
  const list = h('ul.attn');
  const draw = (all) => swap(list, (all ? items : items.slice(0, LIMIT)).map((x) => h('li', h('a', { href: `#/domains/${x.view.domain.id}/${x.section}` },
    h('span.attn-icon', { class: x.icon }, icon(x.icon)), h('span', h('b.ltr.sans', x.view.domain.name), h('span.attn-text', x.text)), icon('chevron', { size: 16, flip: true })))),
  !all && items.length > LIMIT && h('li', h('button.link', { type: 'button', onclick: () => draw(true) }, t('attn.more', { n: items.length - LIMIT }))));
  draw(false);
  return card({ title: t('attn.title'), hint: t('attn.hint', { n: new Set(items.map((x) => x.view.domain.id)).size }), cls: 'attn-card' }, list);
}
