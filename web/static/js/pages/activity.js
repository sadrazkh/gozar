import { h, swap } from '../dom.js';
import { icon } from '../icons.js';
import { api } from '../api.js';
import { t, tn, has, date, clock, listJoin } from '../i18n.js';
import { btn, card, region, empty, bone } from '../ui.js';
import { sectionOf } from '../domains.js';
import { dayOf } from '../dates.js';
import { ownerOf } from './settings.js';

const PAGE = 50;
const ICONS = { domain: 'domains', record: 'dns', settings: 'settings', session: 'user', password: 'key', geo: 'globe', backup: 'download' };
const SPECIAL = { 'domain.delete': 'trash', 'domain.enable': 'power', 'domain.disable': 'power', 'domain.purge': 'cache', 'domain.reset_usage': 'refresh', 'domain.cert_upload': 'lock', 'domain.cert_delete': 'lock', 'domain.share': 'share', 'domain.unshare': 'share', 'record.delete': 'trash' };

/** "routing and quota" instead of "geo.mode,quota.bytes". */
function parts(detail, owner, prefix) {
  return listJoin([...new Set(detail.split(',').filter(Boolean).map((f) => t(prefix + owner(f))))]);
}

/** One entry as a sentence; codes this version does not know are shown as they are. */
function sentence(e) {
  const key = 'act.' + e.action;
  if (!has(key)) return [h('span.ltr', e.action), ' ', h('b.ltr.sans.break', e.target), ' ', e.detail && h('span.ltr.dim.break', e.detail)];
  const target = h('b.ltr.sans.break', e.target);
  let detail = h('span.ltr.break', e.detail);
  if (e.action === 'domain.create') detail = has('mode.' + e.detail) ? t('mode.' + e.detail) : '';
  if (e.action === 'domain.update') detail = h('b', parts(e.detail, sectionOf, 'sec.') || t('act.something'));
  if (e.action === 'settings.update') detail = h('b', parts(e.detail, ownerOf, 'set.') || t('act.something'));
  if (e.action === 'domain.purge' && !e.detail) return tn('act.domain.purge_all', { target });
  return tn(key, { target, detail });
}

export function activityPage(ctx) {
  ctx.title(t('nav.activity'));
  let entries = [];
  let more = false;
  const list = h('div.stack');

  function draw() {
    const days = Map.groupBy ? Map.groupBy(entries, (e) => dayOf(e.at)) : entries.reduce((m, e) => m.set(dayOf(e.at), [...(m.get(dayOf(e.at)) ?? []), e]), new Map());
    swap(list, [...days.values()].map((group) => h('section', h('h2.day-head', date(group[0].at)), card({ cls: 'flush' }, h('ul.log-list', group.map((e) => h('li',
      h('span.log-icon', icon(SPECIAL[e.action] ?? ICONS[e.action.split('.')[0]] ?? 'info')),
      h('p', sentence(e)),
      h('span.small.dimmer.log-who', h('span', e.actor), ' · ', h('span.ltr', e.ip)),
      h('time.num.dim', { datetime: new Date(e.at * 1000).toISOString() }, clock(e.at)))))))),
    more && h('div', btn(t('activity.more'), { id: 'activity-more', onclick: async () => {
      const next = await api.audit(entries.at(-1).id, PAGE, ctx.signal);
      more = next.length === PAGE;
      entries = [...entries, ...next];
      draw();
    } })));
  }

  const body = region((sig) => api.audit(0, PAGE, sig), (first) => {
    entries = first;
    more = first.length === PAGE;
    if (!entries.length) return card({}, empty({ icon: 'activity', title: t('activity.empty') }));
    draw();
    return list;
  }, { signal: ctx.signal, bones: () => h('div', { 'aria-hidden': 'true' }, bone('100%', '320px')) });
  body.load();
  return h('div.page', h('header.page-head', h('div', h('h1', t('nav.activity')), h('p.dim', t('activity.sub')))), body.el);
}
