import { h, swap, poll } from '../dom.js';
import { icon } from '../icons.js';
import { api } from '../api.js';
import { t, bytes, clockSec, country, latin } from '../i18n.js';
import { btn, card, empty, failed, select, skeleton, codeText } from '../ui.js';

const FILTERS = {
  all: () => true,
  errors: (r) => r.status >= 400,
  hits: (r) => r.cache === 'HIT',
  stopped: (r) => r.action === 'block' || r.action === 'throttle',
  redirected: (r) => r.action === 'redirect',
};

/** Live requests. Paths, hosts and methods come from strangers: text only, always. */
export function requestsSection(d) {
  const view = d.logView ??= { query: '', filter: 'all' };
  let rows = null, paused = false, waiting = 0;
  const list = h('div');
  const status = h('p.small.dimmer', { role: 'status' });
  const key = (r) => `${r.at}${r.ip}${r.path}`;

  const load = async () => {
    const next = await api.requests(d.id, d.sectionSignal);
    if (paused && rows) {
      const known = new Set(rows.map(key));
      waiting = next.filter((r) => !known.has(key(r))).length;
      draw(false);
      return;
    }
    const fresh = rows ? new Set(rows.map(key)) : null;
    rows = next;
    waiting = 0;
    draw(true, fresh);
  };

  function draw(table = true, known = null) {
    status.textContent = paused ? t('log.paused', { n: waiting }) : t('log.live');
    if (!table || !rows) return;
    const q = latin(view.query).trim().toLowerCase();
    const shown = rows.filter((r) => FILTERS[view.filter](r) && (!q || [r.host, r.path, r.ip, r.method, String(r.status), r.country, country(r.country)].some((x) => x.toLowerCase().includes(q))));
    if (!shown.length) { swap(list, empty({ icon: 'requests', title: t(rows.length ? 'log.none' : 'log.empty'), text: rows.length ? null : t('log.empty_text') })); return; }
    swap(list, h('div.table-scroll.log', { tabindex: 0, role: 'region', 'aria-label': t('sec.requests') }, h('table.table.compact',
      h('thead', h('tr', ['time', 'status', 'request', 'visitor', 'size'].map((k) => h('th', { scope: 'col', class: k === 'size' ? 'end' : '' }, t('log.' + k))))),
      h('tbody', shown.map((r) => h('tr', { class: known && !known.has(key(r)) ? 'fresh' : '' },
        h('td.log-time.num.nowrap', clockSec(Math.floor(r.at / 1000))),
        h('td.log-status', h('span.http', { class: `s${Math.floor(r.status / 100)}` }, String(r.status))),
        h('td.log-request', h('span.ltr', { title: r.path }, h('b', r.method), ' ', r.host !== d.view.domain.name && h('span.dimmer', r.host), r.path), did(r)),
        h('td.log-visitor', h('span.ltr.break', r.ip), h('span.sub', country(r.country))),
        h('td.log-size.num.end.nowrap', bytes(r.bytes), h('span.sub', t('log.ms', { n: r.duration_ms })))))))));
  }
  function did(r) {
    if (r.action === 'proxy' && r.cache === 'HIT') return h('span.act', icon('cache', { size: 14 }), t('log.hit'));
    // 499: the visitor hung up first, which no action or reason says.
    const why = r.status === 499 ? t('log.left') : r.reason && r.reason !== 'default' && codeText('why_short.', r.reason);
    const kind = { redirect: r.reason === 'https' ? '' : 'direct', block: 'bad', throttle: 'warn' }[r.action] ?? '';
    return h('span.act', { class: kind }, codeText('log.act_', r.action), why && h('span.dimmer', ' · ', why));
  }

  const pause = btn(t('log.pause'), { small: true, icon: 'pause', onclick: () => {
    paused = !paused;
    swap(pause, icon(paused ? 'play' : 'pause', { size: 16, flip: paused }), h('span', t(paused ? 'log.resume' : 'log.pause')));
    if (!paused) return load();
    draw(false);
  } });
  const start = () => { swap(list, skeleton(8)); return load().catch((err) => { if (!rows && err.name !== 'AbortError') swap(list, failed(err, start)); }); };
  start();
  poll(load, 2000, d.sectionSignal);
  d.refresh = () => {};

  return card({ title: t('sec.requests'), hint: t('log.hint'), actions: pause },
    h('div.toolbar', h('div.search', icon('search', { size: 16 }), h('input.input', {
      id: 'log-search', type: 'search', placeholder: t('log.search'), 'aria-label': t('log.search'), value: view.query, oninput: (e) => { view.query = e.target.value; draw(); },
    })), select({ id: 'log-filter', label: t('log.filter'), value: view.filter, options: Object.keys(FILTERS).map((k) => ({ value: k, label: t('log.f_' + k) })), onchange: (v) => { view.filter = v; draw(); } }), status), list);
}
