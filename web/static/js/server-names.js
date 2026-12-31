// The names this server needs for itself, the panel's and the edge zone, and
// what public DNS says about them.
import { h, swap, poll } from './dom.js';
import { api } from './api.js';
import { t, tn } from './i18n.js';
import { btn, certTag, code, codeText, tag } from './ui.js';
import { nameServers } from './domains.js';

const addresses = (name, s) => [['A', name, s.edge_ipv4], ...(s.edge_ipv6 ? [['AAAA', name, s.edge_ipv6]] : [])];

export const panelRecords = (s) => s.panel_host.includes('.') ? addresses(s.panel_host, s) : [];

/** Two NS, and glue where the names of the servers lie inside the zone. */
export function zoneRecords(s) {
  if (!s.edge_zone.includes('.')) return [];
  const names = nameServers(s);
  return [
    ...names.map((n) => ['NS', s.edge_zone, n]),
    ...names.filter((n) => n.endsWith('.' + s.edge_zone)).flatMap((n) => addresses(n, s)),
  ];
}

export const recordTable = (records) => h('div.table-scroll', h('table.table.records',
  h('thead', h('tr', ['type', 'name', 'value'].map((k) => h('th', { scope: 'col' }, t('rec.' + k))))),
  h('tbody', records.map(([type, name, value]) => h('tr', h('td', h('span.ltr.strong', type)), h('td', code(name, t('rec.name'))),
    h('td', value ? code(value, t('rec.value')) : h('span.dimmer', t('server.need_ip'))))))));

/** Looks the names of the saved settings up, again and again until they are right. */
export function nameStatus(settings, { signal }) {
  const el = h('div.stack-s');
  let last = null;
  let settled = false;
  const check = async () => {
    last = await api.checkServer();
    settled = last.dns.state === 'ok' && (!last.panel_cert || last.panel_cert.state === 'valid');
    if (!signal.aborted) draw();
  };
  const verdict = (x) => {
    if (x.ok) return tag('ok', t('dns.host_ok'));
    if (x.found.length && x.host === settings.panel_host) return tag('info', t('dns.host_wrong'));
    return tag(x.error === 'nxdomain' || x.error === 'no_answer' ? 'wait' : 'bad', x.error ? codeText('dns.err.', x.error) : x.found.length ? t('dns.host_wrong') : t('dns.host_none'));
  };
  function draw() {
    const cert = last?.panel_cert;
    swap(el,
      h('div.names-head', h('b', t('names.title')), btn(t('dns.check'), { icon: 'refresh', id: 'names-check', small: true, onclick: check })),
      last && h('ul.hosts', last.dns.hosts.map((x) => h('li', h('span.ltr.break', x.host), verdict(x),
        x.found.length > 0 && !x.ok && h('span.found', h('span.dimmer', t('dns.found')), ' ', x.found.map((v) => h('span.ltr.break', v)),
          x.host === settings.panel_host && h('span', t('names.proxied'))))),
      cert && h('li', h('span', t('names.cert')), certTag(cert.state),
        cert.last_error && cert.state === 'failed' && h('span.found.ltr.break', cert.last_error))),
      cert?.state === 'valid'
        ? h('p', tn('names.ready', { link: h('a.ltr', { href: `https://${cert.host}/` }, cert.host) }))
        : !settled && h('p.hint', t('names.patience')));
  }
  draw();
  check().catch(() => {});
  poll(async () => { if (!settled) await check(); }, 15000, signal);
  return el;
}
