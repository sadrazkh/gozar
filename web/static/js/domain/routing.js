import { h, swap } from '../dom.js';
import { icon } from '../icons.js';
import { api } from '../api.js';
import { t, latin, country, listJoin } from '../i18n.js';
import { card, note, btn, reasonText, errorText, codeText } from '../ui.js';
import { countryPicker, presets, countryTag } from '../countries.js';

export const geoOptions = () => ['off', 'only', 'except'].map((k) => ({ value: k, title: t('geo.' + k), text: t(`geo.${k}_text`) }));

/** The rule in one sentence each way, in the two colours of the product. */
export function geoSummary(d) {
  const { geo, mode } = d;
  if (geo.mode === 'off' || !geo.countries.length) return h('div.rule', h('p.edge', icon('route', { flip: true }), h('span', t('geo.sum_all'))));
  const names = geo.countries.slice(0, 4).map(country);
  if (geo.countries.length > 4) names.push(t('geo.more', { n: geo.countries.length - 4 }));
  const list = listJoin(names);
  const others = mode === 'proxy' ? t('geo.sum_arrive_' + geo.edge_action) : t('geo.sum_direct');
  const [inside, outside] = geo.mode === 'only' ? [list, t('geo.rest')] : [t('geo.rest'), list];
  return h('div.rule', h('p.edge', h('b', inside), icon('arrow', { size: 16, flip: true }), h('span', t('geo.sum_edge'))),
    h('p', { class: mode === 'proxy' && geo.edge_action === 'proxy' ? 'edge' : 'direct' }, h('b', outside), icon('arrow', { size: 16, flip: true }), h('span', others)));
}

/** Country rules: also a step when adding a domain. */
export function geoFields(d) {
  const { form, f } = d;
  const { geo } = form.draft;
  return [
    f.choices('geo.mode', { label: t('geo.mode'), bare: d.bare, options: geoOptions(), cols: true, onedit: d.redraw }),
    geo.mode !== 'off' && f.field('geo.countries', { label: t(geo.mode === 'only' ? 'geo.which_only' : 'geo.which_except') }, countryPicker({
      id: 'f-geo-countries', label: t('geo.countries'), value: geo.countries, presets: presets(), describedby: 'f-geo-countries-error',
      onchange: (v) => { form.set('geo.countries', v); d.onrule?.(); },
    })),
  ];
}

function simulator(d) {
  const out = h('div.sim-out', { 'aria-live': 'polite' });
  const err = h('p.field-error', { role: 'alert' });
  const input = h('input.input.ltr', { id: 'sim-ip', type: 'text', dir: 'ltr', placeholder: '5.160.0.1', autocomplete: 'off', spellcheck: 'false', inputmode: 'text', 'aria-describedby': 'sim-hint' });
  const run = async () => {
    err.textContent = '';
    const ip = latin(input.value).trim();
    if (!ip) { err.textContent = reasonText('ip', 'invalid_address'); input.focus(); return; }
    let r;
    try { r = await api.simulate(d.id, ip); } catch (e) {
      if (!['validation', 'bad_json'].includes(e.code)) throw e;
      err.textContent = e.code === 'validation' ? errorText(e) : reasonText('ip', 'invalid_address');
      return;
    }
    const why = (reason) => codeText('why.', reason);
    const kind = { proxy: 'edge', redirect: 'direct', block: 'blocked' }[r.http.action];
    swap(out,
      h('p.sim-who', h('span.ltr.strong', r.ip), countryTag(r.country)),
      h('ol.sim-steps',
        h('li', { class: r.dns ? (r.dns.edge ? 'edge' : 'direct') : 'none' }, h('b', t('sim.dns')),
          r.dns ? h('p', t(r.dns.edge ? 'sim.dns_edge' : 'sim.dns_direct'), ' ', h('span.dim', why(r.dns.reason))) : h('p', t('sim.dns_none')),
          r.dns?.answers.length > 0 && h('p.found', r.dns.answers.map((a) => h('span.ltr', a)))),
        h('li', { class: kind }, h('b', t(r.dns && !r.dns.edge ? 'sim.http_anyway' : 'sim.http')),
          h('p', t('sim.http_' + r.http.action, { status: r.http.status }), ' ', h('span.dim', why(r.http.reason))))));
  };
  const go = btn(t('sim.go'), { onclick: run, id: 'sim-go' });
  return card({ title: t('sim.title'), hint: t('sim.hint') },
    d.form.dirty && note('plain', t('sim.saved_only')),
    h('form.sim-form', { onsubmit: (e) => { e.preventDefault(); go.click(); } }, h('div.field', h('label.label', { for: 'sim-ip' }, t('sim.ip')), input, err), go), out);
}

export function routingSection(d) {
  const { form, f } = d;
  const { geo, mode } = form.draft;
  const proxy = mode === 'proxy';
  const summary = h('div');
  d.onrule = () => swap(summary, geoSummary(form.draft));
  d.onrule();
  return [
    proxy && note('info', h('p.strong', t('geo.proxy_title')), h('p', t('geo.proxy_text')), btn(t('geo.proxy_go'), { small: true, href: `#/domains/${d.id}/connection` })),
    card({ title: t('geo.title'), hint: t(proxy ? 'geo.hint_proxy' : 'geo.hint') }, geoFields(d), summary),
    geo.mode !== 'off' && card({ title: t('geo.unknown_title'), hint: t('geo.unknown_hint') },
      f.seg('geo.unknown', { options: ['edge', 'direct'].map((k) => ({ value: k, label: t('geo.unknown_' + k) })) })),
    geo.mode !== 'off' && card({ title: t(proxy ? 'geo.arrive_title_proxy' : 'geo.arrive_title'), hint: t(proxy ? 'geo.arrive_hint_proxy' : 'geo.arrive_hint') },
      f.choices('geo.edge_action', { label: t('geo.arrive_title'), bare: true, onedit: d.redraw, options: ['proxy', 'redirect', 'block'].map((k) => ({ value: k, title: t('geo.arrive_' + k), text: t(`geo.arrive_${k}_text`) })) }),
      geo.edge_action === 'redirect' && f.text('direct_host', { label: t('f.direct_host'), hint: t('f.direct_host_hint'), tech: true, placeholder: `direct.${form.draft.name}` })),
    simulator(d),
  ];
}
