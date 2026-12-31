// What went through the server on any days still on record: all domains or one,
// on screen, on paper and as CSV.
import { h, swap } from '../dom.js';
import { api } from '../api.js';
import { t, num, bytes, share, percent, date, monthName, latinDate } from '../i18n.js';
import { calendar, dayField, dayOf, endOfDay, today } from '../dates.js';
import { replace } from '../router.js';
import { table } from '../charts.js';
import { flowData, flowRows, flowTotals } from '../flow.js';
import { btn, card, region, rows, empty, select, saveFile, bone } from '../ui.js';
import { trafficCard, countriesCard } from './overview.js';

const KEPT = 400; // days the server keeps statistics
const LONGEST = 366; // days in one report
const iso = (day) => new Date(day * 864e5).toISOString().slice(0, 10);
const sum = (p) => p.bytes_in + p.bytes_out;

/** The first and last day number of a period: m0 is this month, m1 the one before, d7 the last 7 days. */
function daysOf(view) {
  const now = today();
  const n = Number(view.period.slice(1));
  if (view.period === 'custom') return [view.from, view.to];
  if (view.period[0] === 'd') return [now - n + 1, now];
  const cal = calendar();
  let { y, m } = cal.fromDay(now);
  m -= n;
  if (m < 1) { m += 12; y--; }
  const first = cal.toDay(y, m, 1);
  return [first, Math.min(now, first + cal.length(y, m) - 1)];
}

export function reportPage(ctx) {
  ctx.title(t('nav.report'));
  const { signal } = ctx;
  const view = ctx.keep.view ??= { period: 'm0', from: 0, to: 0, metric: 'traffic', tab: false };
  let domain = ctx.route.query.get('domain') ?? '';
  let views = [];
  let paper = null; // what the theme was before printing

  const bar = h('div.toolbar.report-bar');
  const about = h('p.dim', { role: 'status' });

  const body = region(async (sig) => {
    views = await api.domains(sig);
    drawBar();
    const [from, to] = daysOf(view);
    return api.report(iso(from), iso(to), domain, sig);
  }, (data, live) => {
    const name = views.find((v) => String(v.domain.id) === domain)?.domain.name;
    const [from, to] = daysOf(view);
    const span = from === to ? date(endOfDay(from)) : t('report.span', { from: date(endOfDay(from)), to: date(endOfDay(to)) });
    swap(about, name ? h('b.ltr.sans', name) : t('report.all'), t('common.comma'), span);
    if (!data.totals.requests && !data.dns.length) return card({}, empty({ icon: 'report', title: t('report.empty'), text: t('report.empty_text') }));
    const file = (kind) => ['gozar', name, iso(from), iso(to), kind].filter(Boolean).join('_') + '.csv';
    const routes = flowData(data);
    return [
      summary(data, !name),
      trafficCard(data, { signal: live, view, actions: csvButton('days', () => saveCSV(file('days'), dayRows(data))) }),
      !name && domainsCard(data, csvButton('domains', () => saveCSV(file('domains'), domainRows(data)))),
      h('div.halves', countriesCard(data), routes.basis === 'dns' && card({ title: t('flow.title'), hint: t('report.routes_hint') },
        table([t('stat.country'), t('flow.through'), t('flow.straight'), t('flow.straight_share')], flowRows(routes.rows), t('flow.title')))),
    ];
  }, { signal, cls: 'stack', bones: () => h('div.stack', { 'aria-hidden': 'true' }, bone('100%', '190px'), bone('100%', '340px'), bone('100%', '240px')) });

  function drawBar() {
    const now = today();
    const months = Array.from({ length: 12 }, (_, i) => {
      const [first] = daysOf({ period: 'm' + i });
      const month = monthName(new Date(first * 864e5));
      return { value: 'm' + i, label: i ? month : t('report.so_far', { month }, { raw: true }) };
    });
    const field = (key, min, max) => h('span.report-day', h('span', t('report.' + key)), dayField({
      id: 'report-' + key, value: view[key], min, max, onpick: (n) => { view[key] = n; drawBar(); body.load(); },
    }));
    swap(bar,
      select({
        id: 'report-domain', label: t('report.domain'), value: domain, onchange: (id) => {
          domain = id;
          replace('/report' + (id ? `?domain=${id}` : ''));
          body.load();
        }, options: [{ value: '', label: t('report.all') }, ...views.map((v) => ({ value: String(v.domain.id), label: v.domain.name }))],
      }),
      select({
        id: 'report-period', label: t('report.period'), value: view.period, onchange: (period) => {
          if (period === 'custom') [view.from, view.to] = daysOf(view); // go on from what is shown
          view.period = period;
          drawBar();
          body.load();
        }, options: [...months, ...[7, 30, 90].map((n) => ({ value: 'd' + n, label: t('report.last', { n }) })), { value: 'custom', label: t('report.custom') }],
      }),
      view.period === 'custom' && [field('from', Math.max(now - KEPT, view.to - LONGEST + 1), view.to), field('to', view.from, Math.min(now, view.from + LONGEST - 1))]);
  }

  // Charts keep the width they were drawn at, so the page takes the shape of
  // the paper a moment before the browser looks at it.
  function onPaper(yes) {
    const root = document.documentElement;
    if (yes === (paper !== null)) return;
    if (yes) { paper = root.dataset.theme; root.dataset.theme = 'light'; } else { root.dataset.theme = paper; paper = null; }
    root.classList.toggle('on-paper', yes);
  }
  async function print() {
    onPaper(true);
    await new Promise((r) => { requestAnimationFrame(() => requestAnimationFrame(r)); setTimeout(r, 400); });
    window.print();
  }
  addEventListener('beforeprint', () => onPaper(true), { signal });
  addEventListener('afterprint', () => onPaper(false), { signal });
  signal.addEventListener('abort', () => onPaper(false));

  drawBar();
  body.load();
  return h('div.page.report', h('header.page-head', h('div', h('h1', t('nav.report')), about),
    h('div.page-actions', btn(t('report.print'), { icon: 'print', onclick: print }))), bar, body.el);
}

function summary(data, all) {
  const { totals, series } = data;
  const best = series.reduce((a, b) => sum(b) > sum(a) ? b : a);
  const routes = flowTotals(data.dns);
  const busy = data.domains.filter((d) => d.totals.requests > 0).length;
  return card({ title: t('report.summary') }, rows(
    [t('report.total'), h('b', bytes(sum(totals))), ` (${t('usage.split_value', { out: bytes(totals.bytes_out), in: bytes(totals.bytes_in) }, { raw: true })})`],
    [t('report.average'), bytes(sum(totals) / series.length)],
    sum(best) > 0 && [t('report.busiest'), t('report.busiest_value', { day: date(best.at + 43200), size: bytes(sum(best)) }, { raw: true })],
    all && [t('report.active'), t('report.active_value', { n: busy, all: data.domains.length })],
    data.dns.length > 0 && [t('report.direct'), t('report.direct_value', { share: share(routes.direct, routes.edge + routes.direct), n: routes.edge + routes.direct }, { raw: true })],
  ));
}

const hitRate = (p) => p.requests ? share(p.hits, p.requests) : percent(0);

function domainsCard(data, actions) {
  const all = sum(data.totals);
  const cells = (p) => [bytes(sum(p)), share(sum(p), all), bytes(p.bytes_out), bytes(p.bytes_in), num(p.requests), hitRate(p), num(p.err_5xx)];
  const direct = (x) => x.edge + x.direct ? share(x.direct, x.edge + x.direct) : t('report.none');
  return card({ title: t('nav.domains'), hint: t('report.domains_hint'), actions },
    table([t('report.domain'), t('metric.traffic'), t('report.share'), t('stat.out'), t('stat.in'), t('stat.requests'), t('stat.hits'), t('stat.err5'), t('report.direct_short')],
      [...data.domains.map((d) => [h('a.ltr.sans', { href: `#/report?domain=${d.domain_id}` }, d.name), ...cells(d.totals), direct(d)]),
        data.domains.length > 1 && [h('b', t('report.sum')), ...cells(data.totals), direct(flowTotals(data.domains))]].filter(Boolean), t('nav.domains')));
}

// ---- CSV: plain numbers in Latin digits, for a spreadsheet to work with

const csvButton = (kind, onclick) => btn('CSV', { small: true, kind: 'ghost', icon: 'download', title: t('report.csv_' + kind), onclick });

const FIELDS = ['bytes_out', 'bytes_in', 'total', 'gb', 'requests', 'hits', 'err_4xx', 'err_5xx'];
const fields = (p) => [p.bytes_out, p.bytes_in, sum(p), (sum(p) / 2 ** 30).toFixed(3), p.requests, p.hits, p.err_4xx, p.err_5xx];
const heads = () => FIELDS.map((k) => t('csv.' + k));

function dayRows(data) {
  return [[t('stat.day'), t('csv.gregorian'), ...heads()], ...data.series.map((p) => [latinDate(p.at + 43200), iso(dayOf(p.at + 43200)), ...fields(p)])];
}
const domainRows = (data) => [[t('report.domain'), ...heads(), t('csv.edge'), t('csv.direct')], ...data.domains.map((d) => [d.name, ...fields(d.totals), d.edge, d.direct])];

function saveCSV(name, lines) {
  const cell = (v) => /[",\r\n]/.test(v) ? `"${String(v).replaceAll('"', '""')}"` : v;
  // Excel takes a file for UTF-8 only if it starts with this mark.
  saveFile(name, new Blob(['\ufeff', lines.map((r) => r.map(cell).join(',') + '\r\n').join('')], { type: 'text/csv;charset=utf-8' }));
}
