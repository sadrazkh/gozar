import { h, swap, poll } from '../dom.js';
import { icon } from '../icons.js';
import { api } from '../api.js';
import { t, percent, bytes, speed, latin } from '../i18n.js';
import { state } from '../state.js';
import { onLive } from '../live.js';
import { btn, card, region, empty, meter, select, stateTag, dnsTag, certTag, certSummary, toggle, confirm, report, toast, bone } from '../ui.js';

const STATES = ['active', 'throttled', 'over_quota', 'expired', 'disabled'];

const SORTS = {
  name: (a, b) => a.domain.name.localeCompare(b.domain.name),
  quota: (a, b) => b.usage.percent - a.usage.percent || b.usage.used - a.usage.used,
  used: (a, b) => b.usage.used - a.usage.used,
  speed: (a, b) => b.live.out_bps + b.live.in_bps - a.live.out_bps - a.live.in_bps,
  added: (a, b) => b.domain.created_at - a.domain.created_at,
};

/** Asks first: switching a domain off stops serving its visitors. */
export async function switchDomain(view, enabled) {
  const { domain } = view;
  if (!enabled) {
    const ok = await confirm({
      title: t('disable.title', { name: domain.name }), action: t('disable.go'),
      text: [t(domain.mode === 'proxy' ? (domain.direct_host ? 'disable.proxy_redirect' : 'disable.proxy') : 'disable.dns')],
    });
    if (!ok) return null;
  }
  const next = await api.setEnabled(domain.id, enabled);
  toast(t(enabled ? 'disable.on_done' : 'disable.off_done', { name: domain.name }));
  return next;
}

export function domainsPage(ctx) {
  ctx.title(t('nav.domains'));
  const { signal } = ctx;
  const view = ctx.keep.view ??= { query: '', state: 'all', sort: 'name' };
  let views = [];
  const cells = new Map(); // id -> live speed cell

  const search = h('input.input', {
    id: 'domain-search', type: 'search', placeholder: t('domains.search'), 'aria-label': t('domains.search'), value: view.query, spellcheck: 'false',
    oninput: (e) => { view.query = e.target.value; draw(); },
  });
  const states = h('span');
  const list = h('div');
  const count = h('p.small.dimmer', { role: 'status' });

  const body = region((sig) => api.domains(sig), (data) => {
    views = data;
    if (!views.length) return empty({ icon: 'domains', title: t('domains.empty'), text: t('domains.empty_text'), action: btn(t('domains.add'), { kind: 'primary', icon: 'plus', href: '#/domains/new' }) });
    draw();
    return [h('div.toolbar', h('div.search', icon('search', { size: 16 }), search), states,
      h('span.sort', select({ id: 'domain-sort', label: t('domains.sort'), value: view.sort, options: Object.keys(SORTS).map((k) => ({ value: k, label: t('domains.sort_' + k) })), onchange: (v) => { view.sort = v; draw(); } })), count), list];
  }, { signal, cls: 'domains-region', bones: () => h('div.stack', { 'aria-hidden': 'true' }, bone('100%', '40px'), Array.from({ length: 7 }, () => bone('100%', '52px'))) });

  function matches(v) {
    const q = latin(view.query).trim().toLowerCase();
    if (view.state !== 'all' && v.state !== view.state) return false;
    return !q || [v.domain.name, ...v.hosts, v.domain.note, ...v.domain.origins.map((o) => o.addr)].some((x) => x.toLowerCase().includes(q));
  }

  function draw() {
    const counts = Object.fromEntries(STATES.map((k) => [k, views.filter((v) => v.state === k).length]));
    swap(states, select({
      id: 'domain-state', label: t('domains.filter'), value: view.state, onchange: (v) => { view.state = v; draw(); },
      options: [{ value: 'all', label: t('domains.all', { n: views.length }) }, ...STATES.filter((k) => counts[k] || k === view.state).map((k) => ({ value: k, label: t('domains.of_state', { state: t('state.' + k), n: counts[k] }, { raw: true }) }))],
    }));
    const shown = views.filter(matches).sort(SORTS[view.sort]);
    count.textContent = shown.length === views.length ? '' : t('domains.shown', { n: shown.length, all: views.length });
    cells.clear();
    if (!shown.length) {
      swap(list, card({}, empty({ icon: 'search', title: t('domains.none'), action: btn(t('domains.clear'), { onclick: () => { Object.assign(view, { query: '', state: 'all' }); search.value = ''; draw(); } }) })));
      return;
    }
    const head = (key, label, cls = '') => h('th', { scope: 'col', class: cls, 'aria-sort': key && view.sort === key ? (key === 'name' ? 'ascending' : 'descending') : null },
      key ? h('button.th', { type: 'button', id: 'sort-' + key, onclick: () => { view.sort = key; const el = document.getElementById('domain-sort'); if (el) el.value = key; draw(); } }, label, view.sort === key && icon('down', { size: 12 })) : label);
    swap(list, h('div.card.flush', h('table.table.domains', { role: 'table' },
      h('thead', { role: 'rowgroup' }, h('tr', { role: 'row' }, head('name', t('domains.c_name')), head('', t('domains.c_state')), head('quota', t('domains.c_quota')), head('speed', t('domains.c_speed'), 'end'),
        head('', t('domains.c_dns')), head('', t('domains.c_ssl')), h('th', { scope: 'col' }, h('span.sr-only', t('domains.c_on'))))),
      h('tbody', { role: 'rowgroup' }, shown.map(row)))));
  }

  function row(v) {
    const { domain: d, usage } = v;
    const live = h('span.num', speed(v.live.out_bps + v.live.in_bps));
    cells.set(d.id, live);
    const cell = (cls, label, ...kids) => h('td', { role: 'cell', class: cls, 'data-label': label }, kids);
    return h('tr', { role: 'row', class: d.enabled ? '' : 'is-off' },
      cell('c-name', null, h('a.row-link', { id: `row-${d.id}`, href: `#/domains/${d.id}` }, h('span.ltr.sans.strong', d.name)),
        h('span.sub', h('span', h('bdi', t('mode.' + d.mode)), v.hosts.length > 1 && [t('common.comma'), h('bdi', t('domains.hosts', { n: v.hosts.length }))]), d.note && h('span.note-text', { dir: 'auto' }, d.note))),
      cell('c-state', null, stateTag(v.state)),
      cell('c-quota', t('domains.c_quota'), h('div.quota-cell', h('span.num', d.quota.bytes ? t('quota.of', { used: bytes(usage.used), total: bytes(d.quota.bytes) }, { raw: true }) : bytes(usage.used)),
        h('span.num.dimmer', d.quota.bytes ? percent(usage.percent) : t('quota.unlimited')),
        d.quota.bytes > 0 && meter(usage.percent, { label: t('domains.c_quota'), warn: state.settings.notify.warn_percent }))),
      cell('c-speed end', t('domains.c_speed'), live),
      cell('c-dns', t('domains.c_dns'), dnsTag(v.dns.state)),
      cell('c-ssl', t('domains.c_ssl'), certTag(certSummary(v.certs))),
      cell('c-on', null, toggle({
        id: `on-${d.id}`, hideLabel: true, label: t('domains.switch', { name: d.name }), checked: d.enabled,
        onchange: async (on, input) => {
          input.disabled = true;
          try {
            const next = await switchDomain(v, on);
            if (next) views = views.map((x) => x.domain.id === d.id ? next : x);
          } catch (err) { report(err); } finally { draw(); }
        },
      })));
  }

  onLive((live) => {
    for (const v of views) v.live = live.domains[v.domain.id] ?? v.live;
    for (const [id, el] of cells) { const x = live.domains[id]; if (x) el.textContent = speed(x.out_bps + x.in_bps); }
  }, signal);

  body.load();
  poll(async () => { if (!document.querySelector('dialog[open]')) await body.load(); }, 30000, signal);

  return h('div.page', h('header.page-head', h('div', h('h1', t('nav.domains')), h('p.dim', t('domains.sub'))),
    h('div.page-actions', btn(t('domains.add'), { kind: 'primary', icon: 'plus', href: '#/domains/new' }))), body.el);
}
