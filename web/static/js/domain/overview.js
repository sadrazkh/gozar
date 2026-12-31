import { h, swap } from '../dom.js';
import { api } from '../api.js';
import { t, percent, bytes, bytesParts, date, relative, duration } from '../i18n.js';
import { state } from '../state.js';
import { btn, card, region, meter, rows, bone } from '../ui.js';
import { flowCard, trafficCard, countriesCard, rangePicker, savedRange } from '../pages/overview.js';

/** The meter with everything around it; also heads the quota section. */
export function usageFigures(view) {
  const { usage, domain: { quota, expires_at: expires } } = view;
  const used = bytesParts(usage.used);
  const left = Math.max(0, quota.bytes - usage.used);
  const now = Date.now() / 1000;
  return [
    h('div.usage-top', h('p.big', h('b', used.value), h('span', used.unit), quota.bytes > 0 && h('span.dim', t('usage.of', { total: bytes(quota.bytes) }, { raw: true }))),
      quota.bytes > 0 && h('span.usage-percent', percent(usage.percent))),
    quota.bytes > 0 ? meter(usage.percent, { label: t('sec.quota'), warn: state.settings.notify.warn_percent, big: true }) : h('p.hint', t('usage.unlimited')),
    rows(
      quota.bytes > 0 && [t('usage.left'), usage.used >= quota.bytes ? t('usage.nothing_left') : bytes(left)],
      [t('usage.split'), t('usage.split_value', { out: bytes(usage.bytes_out), in: bytes(usage.bytes_in) }, { raw: true })],
      [t('usage.resets'), usage.period_end ? t('usage.resets_value', { date: date(usage.period_end), when: relative(usage.period_end) }, { raw: true }) : t('usage.never')],
      [t('usage.expires'), !expires ? t('usage.no_expiry') : expires < now ? t('usage.expired', { date: date(expires) }, { raw: true }) : t('usage.expires_value', { date: date(expires), left: duration(expires - now) }, { raw: true })],
    ),
  ];
}

export function overviewSection(d) {
  let range = savedRange();
  const usage = h('div.stack-s');
  const drawUsage = () => swap(usage, usageFigures(d.view));
  d.refresh = drawUsage;
  drawUsage();
  const seen = d.trafficView ??= { metric: 'traffic', tab: false };
  const stats = region((sig) => api.stats(d.id, range, sig), (data, signal) => [
    flowCard(data, [d.view], signal, { domain: d.view.domain }),
    trafficCard(data, { signal, view: seen }),
    countriesCard(data),
  ], { signal: d.sectionSignal, cls: 'stack', bones: () => h('div.stack', { 'aria-hidden': 'true' }, bone('100%', '360px'), bone('100%', '320px')) });
  stats.load();
  return [
    card({ title: t('usage.title'), actions: btn(t('usage.edit'), { small: true, href: `#/domains/${d.id}/quota` }) }, usage),
    h('div.section-bar', h('h2', t('usage.stats')), h('div.page-actions', rangePicker(range, (r) => { range = r; stats.load(); }), btn(t('report.open'), { icon: 'report', href: `#/report?domain=${d.id}` }))),
    stats.el,
  ];
}
