import { h, poll } from '../dom.js';
import { api } from '../api.js';
import { t, num, percent, bytes, date, dateTime, relative, duration } from '../i18n.js';
import { btn, card, region, meter, note, rows, tag, bone } from '../ui.js';

export function systemPage(ctx) {
  ctx.title(t('nav.system'));
  const body = region((sig) => api.system(sig), (s) => {
    const broken = s.listeners.filter((l) => !l.ok);
    return [
      broken.length > 0 && note('bad', h('p.strong', t('system.broken', { n: broken.length })), h('p', t('system.broken_text'))),
      card({ title: t('system.listeners'), hint: t('system.listeners_hint') }, h('ul.listeners', s.listeners.map((l) => h('li',
        h('b', t('listener.' + l.name)), h('span.ltr', l.addr), tag(l.ok ? 'ok' : 'bad', t(l.ok ? 'system.listening' : 'system.failed')), l.error && h('p.ltr.cert-error.break', l.error))))),
      h('div.halves',
        card({ title: t('system.program') }, rows(
          [t('system.version'), h('span.ltr', s.version)], [t('system.uptime'), h('span', { title: dateTime(s.started_at) }, duration(Date.now() / 1000 - s.started_at))],
          [t('system.platform'), h('span.ltr', `${s.os} · ${s.go}`)], [t('system.memory'), bytes(s.mem_bytes)], [t('system.goroutines'), num(s.goroutines)], [t('system.db'), bytes(s.db_bytes)],
          [t('system.ips'), s.detected_ips.length ? h('span.stack-xs', s.detected_ips.map((ip) => h('span.ltr.break', ip))) : t('system.no_ips')])),
        h('div.stack',
          card({ title: t('cache_set.title'), actions: btn(t('common.settings'), { small: true, href: '#/settings/cache' }) },
            meter(s.cache.max_bytes ? s.cache.bytes / s.cache.max_bytes * 100 : 0, { label: t('cache_set.title'), warn: 101, big: true }),
            rows([t('system.cache_used'), s.cache.max_bytes ? t('quota.of', { used: bytes(s.cache.bytes), total: bytes(s.cache.max_bytes) }, { raw: true }) + ` (${percent(s.cache.bytes / s.cache.max_bytes * 100)})` : t('system.cache_off')], [t('system.cache_entries'), num(s.cache.entries)])),
          card({ title: t('geodb.title'), actions: btn(t('common.settings'), { small: true, href: '#/settings/geo' }) },
            rows([t('system.geo_state'), tag(s.geo.loaded ? 'ok' : 'bad', t(s.geo.loaded ? 'geodb.loaded' : 'geodb.missing'))],
              s.geo.loaded && [t('system.geo_type'), h('span.ltr', s.geo.type)], s.geo.loaded && [t('system.geo_built'), date(s.geo.built_at)],
              s.geo.checked_at > 0 && [t('system.geo_checked'), relative(s.geo.checked_at)]),
            h('p.credit', h('a', { href: 'https://db-ip.com', target: '_blank', rel: 'noopener' }, 'IP Geolocation by DB-IP'))))),
    ];
  }, { signal: ctx.signal, cls: 'stack', bones: () => h('div.stack', { 'aria-hidden': 'true' }, bone('100%', '180px'), bone('100%', '300px')) });
  body.load();
  poll(body.load, 15000, ctx.signal);
  return h('div.page', h('header.page-head', h('h1', t('nav.system')), h('div.page-actions', btn(t('system.refresh'), { icon: 'refresh', onclick: body.load }))), body.el);
}
