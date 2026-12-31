import { h, swap } from '../dom.js';
import { icon } from '../icons.js';
import { api } from '../api.js';
import { t, tn, brand, num, date, dateTime, relative, latin } from '../i18n.js';
import { state, useSettings, refreshMe } from '../state.js';
import { go, setGuard } from '../router.js';
import { Form, fields, saveBar, plainForm } from '../form.js';
import { btn, iconBtn, card, code, confirm, note, region, report, tag, toast, bone, showSection } from '../ui.js';
import { countryPicker } from '../countries.js';
import { nameServers } from '../domains.js';
import { leaveGuard } from './domain.js';

export const SETTINGS_SECTIONS = [
  { id: 'identity', icon: 'tag', render: identity },
  { id: 'server', icon: 'dns', render: server },
  { id: 'panel', icon: 'lock', render: panel },
  { id: 'counting', icon: 'clock', render: counting },
  { id: 'geo', icon: 'globe', render: geo },
  { id: 'cache', icon: 'cache', render: cache },
  { id: 'notify', icon: 'bell', render: notify },
  { id: 'account', icon: 'user', render: account },
  { id: 'backup', icon: 'download', render: backup },
];

const OWNER = [[/^(brand_name|default_lang|support_text)/, 'identity'], [/^(edge_|ns\d|dns_ttl)/, 'server'], [/^(panel_host|acme_)/, 'panel'],
  [/^(timezone|quota_counts)/, 'counting'], [/^geo_/, 'geo'], [/^(cache_max_mb|allow_private_origins)/, 'cache'], [/^notify/, 'notify']];
export const ownerOf = (field) => OWNER.find(([re]) => re.test(field))?.[1] ?? 'identity';

export function settingsPage(ctx) {
  const { signal, keep } = ctx;
  let section = ctx.route.params.section ?? 'identity';
  let inner = null;
  const nav = h('nav.subnav', { 'aria-label': t('nav.settings') });
  const pane = h('div.pane.stack');
  const d = { form: null, f: null, system: null, redraw: () => draw(), get sectionSignal() { return inner.signal; } };

  const body = region(async (sig) => {
    const [settings, system] = await Promise.all([api.settings(sig), api.system(sig)]);
    return { settings, system };
  }, ({ settings, system }) => {
    useSettings(settings);
    d.system = system;
    d.form = keep.form ??= new Form(settings);
    d.form.merge(settings);
    d.f = fields(d.form);
    setGuard(leaveGuard(d.form, (next) => next.name === 'settings', ctx.forget));
    d.form.addEventListener('change', drawNav, { signal });
    ctx.onRoute((r) => {
      const next = r.params.section ?? 'identity';
      if (next === section) return;
      section = next;
      draw();
      showSection(nav);
    });
    draw();
    requestAnimationFrame(() => showSection(nav));
    return [h('div.with-subnav', nav, pane), saveBar(d.form, save, { signal, onDiscard: draw })];
  }, { signal, bones: () => bone('100%', '420px') });

  function drawNav() {
    const edited = new Set(d.form.edited().map(ownerOf));
    swap(nav, h('ul', SETTINGS_SECTIONS.map((x) => h('li', h('a', { id: 'set-' + x.id, href: `#/settings/${x.id}`, 'aria-current': x.id === section ? 'page' : null },
      icon(x.icon), h('span', t('set.' + x.id)), edited.has(x.id) && h('i.dot', { title: t('save.unsaved') }))))));
  }
  function draw() {
    const def = SETTINGS_SECTIONS.find((x) => x.id === section) ?? SETTINGS_SECTIONS[0];
    ctx.title(t('set.' + def.id));
    drawNav();
    inner?.abort();
    inner = new AbortController();
    swap(pane, h('h2.sr-only', t('set.' + def.id)), def.render(d));
  }
  signal.addEventListener('abort', () => inner?.abort());

  async function save() {
    try {
      const saved = await api.updateSettings(d.form.draft);
      useSettings(saved);
      state.me.brand_name = saved.brand_name;
      for (const el of document.querySelectorAll('.brand span')) el.textContent = brand(saved.brand_name);
      d.form.reset(saved);
      draw();
      toast(t('save.done'));
      refreshMe().catch(() => {});
    } catch (err) {
      if (err.code !== 'validation') throw err;
      d.form.fail(err.field, err.reason);
      const where = ownerOf(err.field);
      if (where !== section) { go(`/settings/${where}`); section = where; draw(); }
      if (!d.form.paint(true)) report(err);
    }
  }

  body.load();
  return h('div.page', h('header.page-head', h('h1', t('nav.settings'))), body.el);
}

// ---- sections

function identity({ f }) {
  return card({ title: t('set.identity'), hint: t('identity.hint') },
    f.text('brand_name', { label: t('f.brand_name'), hint: t('f.brand_name_hint'), maxlength: 100 }),
    f.seg('default_lang', { label: t('f.default_lang'), hint: t('f.default_lang_hint'), options: [{ value: 'fa', label: 'فارسی' }, { value: 'en', label: 'English' }] }),
    f.text('support_text', { label: t('f.support_text'), hint: t('f.support_text_hint'), lines: 3, maxlength: 1000, placeholder: t('f.support_text_sample') }));
}

function server(d) {
  const { form, f, system } = d;
  const zone = h('div');
  const drawZone = () => swap(zone, delegation(form.draft));
  drawZone();
  const isV6 = (ip) => ip.includes(':');
  const fill = (path, v6) => {
    const found = system.detected_ips.filter((ip) => isV6(ip) === v6 && ip !== form.draft[path]);
    return found.length > 0 && h('div.presets', h('span', t('server.detected')), found.map((ip) => h('button.preset', { type: 'button', onclick: () => { form.set(path, ip); d.redraw(); } }, h('span.ltr', ip))));
  };
  return [
    card({ title: t('server.address'), hint: t('server.address_hint') },
      f.text('edge_ipv4', { label: t('f.edge_ipv4'), tech: true, placeholder: '198.51.100.1', onedit: drawZone }), fill('edge_ipv4', false),
      f.text('edge_ipv6', { label: t('f.edge_ipv6'), hint: t('f.edge_ipv6_hint'), tech: true, placeholder: '2001:db8::1', onedit: drawZone }), fill('edge_ipv6', true)),
    card({ title: t('server.zone'), hint: t('server.zone_hint') },
      f.text('edge_zone', { label: t('f.edge_zone'), hint: t('f.edge_zone_hint'), tech: true, placeholder: 'cdn.example.com', onedit: drawZone }),
      zone),
    card({ title: t('server.names'), hint: t('server.names_hint') },
      h('div.pair', f.text('ns1', { label: t('f.ns1'), tech: true, placeholder: nameServers({ ...form.draft, ns1: '' })[0] ?? 'ns1.cdn.example.com', onedit: drawZone }),
        f.text('ns2', { label: t('f.ns2'), tech: true, placeholder: nameServers({ ...form.draft, ns2: '' })[1] ?? 'ns2.cdn.example.com', onedit: drawZone })),
      f.number('dns_ttl', { label: t('f.dns_ttl'), hint: t('f.dns_ttl_hint'), suffix: t('unit.seconds') })),
  ];
}

/** The records the owner creates at their own registrar: two NS, and glue where the names lie inside the zone. */
function delegation(s) {
  if (!s.edge_zone.includes('.')) return h('p.hint', t('server.zone_empty'));
  const parent = s.edge_zone.split('.').slice(1).join('.');
  const names = nameServers(s);
  const inside = names.filter((n) => n.endsWith('.' + s.edge_zone));
  const records = [
    ...names.map((n) => ['NS', s.edge_zone, n]),
    ...inside.map((n) => ['A', n, s.edge_ipv4]),
    ...(s.edge_ipv6 ? inside.map((n) => ['AAAA', n, s.edge_ipv6]) : []),
  ];
  return h('div.stack-s', h('p', tn('server.zone_do', { parent: h('b.ltr', parent) })),
    h('div.table-scroll', h('table.table.records', h('thead', h('tr', ['type', 'name', 'value'].map((k) => h('th', { scope: 'col' }, t('rec.' + k))))),
      h('tbody', records.map(([type, name, value]) => h('tr', h('td', h('span.ltr.strong', type)), h('td', code(name, t('rec.name'))),
        h('td', value ? code(value, t('rec.value')) : h('span.dimmer', t('server.need_ip')))))))),
    h('p.hint', t('server.zone_note')));
}

function panel({ f, form }) {
  return card({ title: t('set.panel'), hint: t('panel.hint') },
    f.text('panel_host', { label: t('f.panel_host'), hint: t('f.panel_host_hint'), tech: true, placeholder: 'panel.example.com' }),
    f.text('acme_email', { label: t('f.acme_email'), hint: t('f.acme_email_hint'), tech: true, type: 'email', placeholder: 'you@example.com' }),
    f.toggle('acme_staging', { label: t('f.acme_staging'), hint: t('f.acme_staging_hint') }),
    form.draft.acme_staging && note('warn', h('p', t('panel.staging_on'))));
}

function counting({ f, form }) {
  let zones = [];
  try { zones = Intl.supportedValuesOf('timeZone'); } catch { /* older browsers type it */ }
  const el = f.text('timezone', { label: t('f.timezone'), hint: t('f.timezone_hint'), tech: true, placeholder: 'Asia/Tehran' });
  el.querySelector('input').setAttribute('list', 'zones');
  return card({ title: t('set.counting') },
    f.choices('quota_counts', { label: t('f.quota_counts'), options: ['both', 'down'].map((k) => ({ value: k, title: t('counts.' + k), text: t(`counts.${k}_text`) })) }),
    el, h('datalist', { id: 'zones' }, [...new Set([form.draft.timezone, 'Asia/Tehran', 'UTC', ...zones])].map((z) => h('option', { value: z }))));
}

function geo(d) {
  const { form, f } = d;
  const { geo: info } = d.system;
  const update = async () => {
    try {
      d.system.geo = await api.updateGeo();
      refreshMe().catch(() => {});
      toast(t('geodb.updated'));
    } catch (err) {
      if (err.code !== 'validation') throw err;
      form.fail(err.field, err.reason);
      form.paint(true);
      return;
    }
    d.redraw();
  };
  const patch = (i, change) => form.set('geo_overrides', form.draft.geo_overrides.map((o, j) => j === i ? { ...o, ...change } : o));
  return [
    card({ title: t('geodb.title'), hint: t('geodb.hint'), actions: btn(t('geodb.update'), { icon: 'refresh', small: true, id: 'geo-update', onclick: update }) },
      h('div.status-line', h('span.status-icon', { class: info.loaded ? 'ok' : 'bad' }, icon(info.loaded ? 'ok' : 'bad', { size: 22 })),
        h('div', h('b', t(info.loaded ? 'geodb.loaded' : 'geodb.missing')), h('p.hint', info.loaded ? t('geodb.built', { date: date(info.built_at), when: relative(info.checked_at) }, { raw: true }) : t('geodb.missing_text')))),
      info.last_error && note('warn', h('p', t('geodb.last_error')), h('p.ltr.break', info.last_error)),
      f.toggle('geo_auto_update', { label: t('f.geo_auto_update'), hint: t('f.geo_auto_update_hint') }),
      f.text('geo_url', { label: t('f.geo_url'), hint: t('f.geo_url_hint'), tech: true }),
      h('p.credit', h('a', { href: 'https://db-ip.com', target: '_blank', rel: 'noopener' }, 'IP Geolocation by DB-IP'))),
    card({ title: t('overrides.title'), hint: t('overrides.hint') },
      f.field('geo_overrides', {}, h('ul.overrides', form.draft.geo_overrides.map((o, i) => h('li',
        h('input.input.ltr', { id: `ov-${i}`, type: 'text', dir: 'ltr', spellcheck: 'false', 'aria-label': t('overrides.net'), placeholder: '5.160.0.0/16', value: o.cidr, oninput: (e) => patch(i, { cidr: latin(e.target.value).trim() }) }),
        onePicker(`ov-${i}-c`, o.country, (c) => { patch(i, { country: c }); d.redraw(); }),
        iconBtn('trash', t('overrides.remove'), { onclick: () => { form.set('geo_overrides', form.draft.geo_overrides.filter((_, j) => j !== i)); d.redraw(); } }))))),
      btn(t('overrides.add'), { small: true, icon: 'plus', onclick: () => {
        form.set('geo_overrides', [...form.draft.geo_overrides, { cidr: '', country: '' }]);
        d.redraw();
        document.getElementById(`ov-${form.draft.geo_overrides.length - 1}`).focus();
      } })),
  ];
}
/** The country picker limited to one choice: the newest replaces the old. */
const onePicker = (id, value, onchange) => countryPicker({ id, label: t('overrides.country'), value: value ? [value] : [], onchange: (v) => onchange(v.at(-1) ?? '') });

function cache({ f, form, system }) {
  return [
    card({ title: t('cache_set.title'), hint: t('cache_set.hint') },
      f.number('cache_max_mb', { label: t('f.cache_max_mb'), hint: t('f.cache_max_mb_hint', { n: system.cache.entries }), suffix: t('unit.mb'), zero: num(0) })),
    card({ title: t('private.title') },
      f.toggle('allow_private_origins', { label: t('f.allow_private_origins'), hint: t('f.allow_private_origins_hint') }),
      form.draft.allow_private_origins && note('warn', h('p', t('private.warning')))),
  ];
}

function notify(d) {
  const { form, f } = d;
  const set = form.draft.notify.telegram_token_set;
  const test = async () => {
    try { await api.testNotify(); toast(t('notify.sent')); } catch (err) {
      if (err.code !== 'validation') throw err;
      report(err);
    }
  };
  return [
    card({ title: t('notify.title'), hint: t('notify.hint'), actions: btn(t('notify.test'), { small: true, icon: 'bell', onclick: test }) },
      form.dirty && note('plain', h('p', t('notify.save_first'))),
      f.number('notify.warn_percent', { label: t('f.warn_percent'), hint: t('f.warn_percent_hint'), suffix: t('unit.percent') })),
    card({ title: t('notify.telegram') },
      f.text('notify.telegram_token', { label: t('f.telegram_token'), hint: t(set ? 'f.telegram_token_set' : 'f.telegram_token_hint'), tech: true, placeholder: set ? '••••••••••••' : '123456:ABC-DEF…' }),
      set && form.draft.notify.telegram_token !== '-' && h('div', btn(t('notify.forget'), { small: true, kind: 'ghost', icon: 'trash', onclick: () => { form.set('notify.telegram_token', '-'); d.redraw(); } })),
      f.text('notify.telegram_chat_id', { label: t('f.telegram_chat_id'), hint: t('f.telegram_chat_id_hint'), tech: true, placeholder: '-1001234567890' })),
    card({ title: t('notify.webhook') },
      f.text('notify.webhook_url', { label: t('f.webhook_url'), hint: t('f.webhook_url_hint'), tech: true, type: 'url', placeholder: 'https://example.com/hook' })),
  ];
}

function account(d) {
  const list = region((sig) => api.sessions(sig), (sessions) => h('ul.sessions', sessions.map((x) => h('li',
    h('div', h('b', browserName(x.user_agent)), h('p.hint', h('span.ltr', x.ip), ' · ', t('sessions.since', { when: dateTime(x.created_at) }, { raw: true }))),
    x.current ? tag('ok', t('sessions.this')) : btn(t('sessions.end'), { small: true, onclick: async () => { await api.endSession(x.id); toast(t('sessions.ended')); list.load(); } })))), { signal: d.sectionSignal });
  list.load();
  return [
    card({ title: t('password.title'), hint: t('password.hint') }, plainForm({
      action: t('password.go'),
      inputs: [{ name: 'current', label: t('password.current'), type: 'password', autocomplete: 'current-password' }, { name: 'new', label: t('password.new'), hint: t('password.new_hint'), type: 'password', autocomplete: 'new-password' }],
      submit: async (v) => { await api.password(v.current, v.new); toast(t('password.done')); list.load(); },
    })),
    card({ title: t('sessions.title'), hint: t('sessions.hint') }, list.el),
  ];
}

/** "Chrome, Windows" is all anyone wants to know of a user agent. */
function browserName(ua) {
  const find = (list) => list.find(([re]) => re.test(ua))?.[1];
  const browser = find([[/Edg\//, 'Edge'], [/OPR\//, 'Opera'], [/Firefox\//, 'Firefox'], [/Chrome\//, 'Chrome'], [/Safari\//, 'Safari'], [/curl/, 'curl']]);
  const os = find([[/Android/, 'Android'], [/iPhone|iPad/, 'iOS'], [/Windows/, 'Windows'], [/Mac OS/, 'macOS'], [/Linux/, 'Linux']]);
  return [browser ?? t('sessions.unknown'), os].filter(Boolean).join(' · ');
}

function backup() {
  return card({ title: t('set.backup'), hint: t('backup.hint') }, note('warn', h('p', t('backup.warning'))),
    h('div', btn(t('backup.go'), { icon: 'download', onclick: () => confirm({
      title: t('backup.title'), text: t('backup.warning'), action: t('backup.go'), kind: 'primary',
      run: async () => {
        const { name, blob } = await api.backup();
        const url = URL.createObjectURL(blob);
        h('a', { href: url, download: name }).click();
        setTimeout(() => URL.revokeObjectURL(url), 60000);
      },
    }) })));
}
