import { h } from '../dom.js';
import { api } from '../api.js';
import { t, latin, num, relative } from '../i18n.js';
import { btn, iconBtn, card, select, tag, codeText } from '../ui.js';
import { cleanHost } from '../domains.js';

const MAX = 16;

/** Splits "1.2.3.4:8080" and "[2001:db8::1]:8080" as people paste them. */
export function splitAddr(v) {
  const s = latin(v).trim().replace(/^[a-z]+:\/\//i, '').replace(/\/.*$/, '');
  const m = /^\[([^\]]+)\](?::(\d+))?$/.exec(s) ?? /^([^:]+):(\d+)$/.exec(s);
  return m ? { addr: m[1], port: Number(m[2] || 0) } : { addr: s, port: 0 };
}

/** The last check of an origin as it was saved. Health comes in the saved order, with the port filled in. */
const checkOf = (view, origin) => view.origins[view.domain.origins.findIndex((o) => o.addr === origin.addr && o.port === origin.port)];

function healthOf(x) {
  if (!x?.checked_at) return tag('wait', t('health.unknown'));
  return x.up ? tag('ok', t('health.up', { ms: x.latency_ms }), t('health.checked', { when: relative(x.checked_at) }))
    : tag('bad', t('health.down'));
}

export function originsSection(d) {
  const { form, f, view } = d;
  const { origins, origin_scheme: scheme } = form.draft;
  const patch = (i, change, redraw) => {
    form.set('origins', form.draft.origins.map((o, j) => j === i ? { ...o, ...change } : o));
    if (redraw) d.redraw();
  };
  const row = (o, i) => {
    const port = h('input.input.num', {
      id: `origin-${i}-port`, type: 'text', inputmode: 'numeric', dir: 'ltr', 'aria-label': t('origin.port'), placeholder: scheme === 'https' ? '443' : '80', value: o.port ? String(o.port) : '',
      oninput: (e) => { const v = latin(e.target.value).trim(); patch(i, { port: v === '' ? 0 : /^\d+$/.test(v) ? Number(v) : -1 }); },
    });
    const addr = h('input.input.ltr', {
      id: `origin-${i}-addr`, type: 'text', dir: 'ltr', spellcheck: 'false', autocapitalize: 'off', autocomplete: 'off', 'aria-label': t('origin.addr'), placeholder: '203.0.113.10', value: o.addr,
      oninput: (e) => patch(i, { addr: latin(e.target.value).trim() }),
      onblur: () => { const s = splitAddr(addr.value); if (s.addr !== form.draft.origins[i]?.addr) patch(i, { addr: s.addr, port: s.port || form.draft.origins[i].port }, true); },
    });
    const health = checkOf(view, o);
    return h('li.origin', addr, port,
      select({ id: `origin-${i}-role`, label: t('origin.role'), value: o.backup ? 'backup' : 'main', options: [{ value: 'main', label: t('origin.main') }, { value: 'backup', label: t('origin.backup') }], onchange: (v) => patch(i, { backup: v === 'backup' }) }),
      h('div.origin-health', healthOf(health)),
      iconBtn('trash', t('origin.remove', { name: o.addr || num(i + 1) }), { onclick: () => { form.set('origins', form.draft.origins.filter((_, j) => j !== i)); d.redraw(); } }),
      // An origin can be up and still have something worth telling.
      health?.checked_at > 0 && health.error && h('p.origin-error', { class: health.up ? '' : 'bad' }, codeText('health.err.', health.error)));
  };
  return [
    card({ title: t('origin.title'), hint: t('origin.hint'), actions: btn(t('origin.check'), { small: true, icon: 'refresh', onclick: async () => d.onview(await api.check(d.id)) }) },
      f.field('origins', {}, h('ul.origins', origins.map(row))),
      origins.length < MAX && btn(t('origin.add'), { small: true, icon: 'plus', id: 'origin-add', onclick: () => {
        form.set('origins', [...form.draft.origins, { addr: '', port: 0, backup: form.draft.origins.length > 0 }]);
        d.redraw();
        document.getElementById(`origin-${form.draft.origins.length - 1}-addr`)?.focus();
      } })),
    card({ title: t('origin.how') },
      f.seg('origin_scheme', { label: t('f.origin_scheme'), hint: t('f.origin_scheme_hint'), onedit: d.redraw, options: ['http', 'https'].map((k) => ({ value: k, label: k.toUpperCase() })) }),
      scheme === 'https' && f.toggle('origin_tls_verify', { label: t('f.origin_tls_verify'), hint: t('f.origin_tls_verify_hint') }),
      f.text('origin_host', { label: t('f.origin_host'), hint: t('f.origin_host_hint'), tech: true, placeholder: form.draft.name })),
    card({ title: t('f.direct_host') },
      f.text('direct_host', { label: t('f.direct_host_label'), hint: t('f.direct_host_hint'), tech: true, placeholder: `direct.${cleanHost(form.draft.name)}` })),
  ];
}
