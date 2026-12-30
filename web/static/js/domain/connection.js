import { h, swap } from '../dom.js';
import { icon } from '../icons.js';
import { api } from '../api.js';
import { t, tn, relative } from '../i18n.js';
import { state } from '../state.js';
import { btn, card, code, note, copyText, toast, tag, copyBtn, codeText } from '../ui.js';
import { customerMessage, isApex, modeReady } from '../domains.js';

/** What the customer has to enter, with a button for each value and one for the whole message. */
export function instructions(view) {
  const ins = view.instructions;
  if (ins.missing) {
    return note('warn', h('p.strong', t('missing_setup.' + ins.missing)), h('p', t('missing_setup.text')), btn(t('missing_setup.go'), { small: true, href: '#/settings/server' }));
  }
  return h('div.stack-s',
    h('p', t('ins.' + ins.kind)),
    h('div.table-scroll', h('table.table.records', h('thead', h('tr', h('th', { scope: 'col' }, t('rec.type')), h('th', { scope: 'col' }, t('rec.name')), h('th', { scope: 'col' }, t('rec.value')))),
      h('tbody', ins.records.map((r) => h('tr', h('td', h('span.ltr.strong', r.type)), h('td', code(r.name, t('rec.name'))), h('td', code(r.value, t('rec.value')))))))),
    ins.kind === 'cname' && h('p.hint', t('ins.cname_note')),
    ins.kind === 'ns' && h('p.hint', t('ins.ns_note')),
    h('div', btn(t('ins.copy_message'), { icon: 'message', onclick: async () => { if (await copyText(customerMessage(view))) toast(t('ins.copied')); } })));
}

/** What public DNS answers now, host by host. */
export function dnsStatus(view, { onview }) {
  const { dns } = view;
  const el = h('div.stack-s');
  const headline = { ok: 'ok', partial: 'warn', wrong: 'bad', error: 'bad', unknown: 'wait' }[dns.state];
  const check = btn(t('dns.check'), { icon: 'refresh', id: 'dns-check', onclick: async () => onview(await api.check(view.domain.id)) });
  swap(el,
    h('div.status-line', h('span.status-icon', { class: headline }, icon(headline, { size: 22 })),
      h('div', h('b', t('dns.head_' + dns.state)), h('p.hint', dns.checked_at ? t('dns.checked', { when: relative(dns.checked_at) }) : t('dns.not_checked'))), check),
    dns.hosts.length > 0 && h('ul.hosts', dns.hosts.map((x) => h('li',
      h('span.ltr.break', x.host),
      x.ok ? tag('ok', t('dns.host_ok')) : tag('bad', x.error ? codeText('dns.err.', x.error) : x.found.length ? t('dns.host_wrong') : t('dns.host_none')),
      x.found.length > 0 && h('span.found', h('span.dimmer', t('dns.found')), ' ', x.found.map((v) => h('span.ltr.break', v)))))),
    dns.state !== 'ok' && h('p.hint', t('dns.patience')));
  return el;
}

/** The three ways to connect, compared honestly. */
export function modeOptions(name, { recommended } = {}) {
  const apex = name && isApex(name);
  const need = (mode) => !modeReady(mode) && h('span.choice-need', icon('info', { size: 14 }),
    h('span', tn(mode === 'proxy' ? 'mode.need_ip' : 'mode.need_zone', { link: h('a', { href: '#/settings/server' }, t('mode.need_link')) })));
  const facts = (mode, lines) => h('ul.facts', lines.map(([ok, k]) => h('li', { class: ok ? 'yes' : 'no' }, icon(ok ? 'check' : 'close', { size: 14 }), h('span', t(`mode.${mode}_${k}`)))));
  return [
    { value: 'proxy', title: t('mode.proxy'), text: t('mode.proxy_text'), badge: recommended === 'proxy' && t('mode.recommended'), extra: [facts('proxy', [[true, 'simple'], [true, 'any'], [false, 'geo']]), need('proxy')] },
    { value: 'cname', title: t('mode.cname'), text: t('mode.cname_text'), badge: recommended === 'cname' && t('mode.recommended'), disabled: !!apex || !modeReady('cname'), extra: [facts('cname', [[true, 'geo'], [true, 'rest'], [false, 'apex']]), apex ? h('span.choice-need', icon('info', { size: 14 }), h('span', t('mode.cname_blocked'))) : need('cname')] },
    { value: 'ns', title: t('mode.ns'), text: t('mode.ns_text'), badge: recommended === 'ns' && t('mode.recommended'), disabled: !modeReady('ns'), extra: [facts('ns', [[true, 'geo'], [true, 'whole'], [false, 'records']]), need('ns')] },
  ];
}

/** The best way for what was typed, given what this server is set up for. */
export function recommend(name) {
  if (isApex(name)) return modeReady('ns') ? 'ns' : 'proxy';
  return modeReady('cname') ? 'cname' : 'proxy';
}

export function connectionSection(d) {
  const { view, form, f } = d;
  const aside = view.domain.mode !== form.draft.mode && note('info', t('ins.after_save'));
  return [
    card({ title: t('con.how'), hint: t('mode.' + view.domain.mode) }, aside || instructions(view)),
    card({ title: t('con.status') }, dnsStatus(view, d)),
    card({ title: t('con.names'), hint: t('con.names_hint') },
      f.text('name', { label: t('f.name'), tech: true, placeholder: 'example.com' }),
      f.list('aliases', { label: t('f.aliases'), hint: t('f.aliases_hint'), placeholder: 'www.example.com' }),
      f.text('note', { label: t('f.note'), hint: t('f.note_hint'), maxlength: 1000, lines: 2 })),
    card({ title: t('con.mode'), hint: t('con.mode_hint') },
      f.choices('mode', { label: t('con.mode'), bare: true, options: modeOptions(form.draft.name), onedit: d.redraw })),
    view.domain.slug && state.settings.edge_zone && view.domain.mode === 'cname' && h('p.hint', t('con.target'), ' ', h('span.ltr', `${view.domain.slug}.${state.settings.edge_zone}`), copyBtn(`${view.domain.slug}.${state.settings.edge_zone}`, t('con.target'))),
  ];
}
