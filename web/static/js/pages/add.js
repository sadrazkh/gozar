// Adding a domain: four short steps, then the exact DNS instructions.
import { h, swap, poll } from '../dom.js';
import { icon } from '../icons.js';
import { api } from '../api.js';
import { t, num, bytes, latin } from '../i18n.js';
import { refreshMe } from '../state.js';
import { go, setGuard } from '../router.js';
import { Form, fields } from '../form.js';
import { btn, busy, card, region, report, toast, rows } from '../ui.js';
import { blankDomain, cleanHost, looksLikeHost, isApex, sectionOf } from '../domains.js';
import { instructions, dnsStatus, modeOptions, recommend } from '../domain/connection.js';
import { geoFields, geoSummary } from '../domain/routing.js';
import { quotaFields, afterFields } from '../domain/quota.js';
import { splitAddr } from '../domain/origins.js';
import { leaveGuard } from './domain.js';

const STEPS = ['domain', 'connect', 'geo', 'quota'];
const STEP_OF = { connection: 1, routing: 2, quota: 3 };

export function addPage(ctx) {
  return ctx.route.params.created ? createdPage(ctx, Number(ctx.route.params.created)) : wizard(ctx);
}

function wizard(ctx) {
  ctx.title(t('add.title'));
  const { keep, signal } = ctx;
  const form = keep.form ??= new Form(blankDomain());
  const ui = keep.ui ??= { step: 0, www: true, touched: false, origin: '' };
  const f = fields(form);
  const pane = h('div.pane.stack');
  const track = h('ol.steps');
  const side = h('aside.add-side', { 'aria-label': t('add.summary') });
  const d = { form, f, bare: true, redraw: () => draw(), onrule: () => drawSide() };
  let leaving = false;
  setGuard(leaveGuard(form, () => leaving, ctx.forget));

  const steps = [stepDomain, stepConnect, stepGeo, () => [card({ title: t('add.quota'), hint: t('add.quota_hint') }, quotaFields(d)), form.draft.quota.bytes !== 0 && card({ title: t('after.title'), hint: t('after.hint') }, afterFields(d))]];

  function stepDomain() {
    const www = h('div', wwwOption());
    return [card({ title: t('add.domain'), hint: t('add.domain_hint') },
      f.text('name', { label: t('f.name'), tech: true, placeholder: 'example.com', onedit: () => { form.draft.name = cleanHost(form.draft.name); swap(www, wwwOption()); drawSide(); } }),
      www,
      f.field('origins', { label: t('add.origin'), hint: t('add.origin_hint') }, h('input.input.ltr', {
        id: 'f-origins', type: 'text', dir: 'ltr', autocomplete: 'off', spellcheck: 'false', autocapitalize: 'off', placeholder: '203.0.113.10', value: ui.origin, 'aria-describedby': 'f-origins-hint f-origins-error',
        oninput: (e) => {
          ui.origin = latin(e.target.value);
          form.set('origins', [{ ...splitAddr(ui.origin), backup: false }]);
          drawSide();
        },
      })),
      f.seg('origin_scheme', { label: t('f.origin_scheme'), hint: t('f.origin_scheme_hint'), options: ['http', 'https'].map((k) => ({ value: k, label: k.toUpperCase() })) }))];
  }
  const wwwOption = () => looksLikeHost(form.draft.name) && isApex(form.draft.name) && h('label.check', h('input', { type: 'checkbox', id: 'add-www', checked: ui.www, onchange: (e) => { ui.www = e.target.checked; drawSide(); } }), h('span', t('add.www'), ' ', h('span.ltr', 'www.' + form.draft.name)));

  function stepConnect() {
    return [card({ title: t('add.connect'), hint: t('add.connect_hint') },
      f.choices('mode', { label: t('add.connect'), bare: true, options: modeOptions(form.draft.name, { recommended: recommend(form.draft.name) }), onedit: () => { ui.touched = true; followMode(); draw(); } }))];
  }

  /** Geo rules default to what saves money where they work, and to nothing where they cannot. */
  function followMode() {
    if (ui.geoTouched) return;
    form.set('geo.mode', form.draft.mode === 'proxy' ? 'off' : 'only');
    form.set('geo.countries', form.draft.mode === 'proxy' ? [] : ['IR']);
  }

  function stepGeo() {
    ui.geoTouched = true;
    return [card({ title: t('add.geo'), hint: t(form.draft.mode === 'proxy' ? 'geo.hint_proxy' : 'geo.hint') }, geoFields(d), h('div.rule-slot', geoSummary(form.draft)))];
  }

  function drawSide() {
    const { draft } = form;
    const slot = pane.querySelector('.rule-slot');
    if (slot) swap(slot, geoSummary(draft));
    const seen = (i, v) => ui.step >= i ? v : h('span.dimmer', '…');
    swap(side, h('h2', t('add.summary')), rows(
      [t('f.name'), draft.name ? h('span.ltr.break', draft.name) : h('span.dimmer', '…')],
      [t('add.origin'), draft.origins[0].addr ? h('span.ltr.break', `${draft.origin_scheme}://${draft.origins[0].addr}${draft.origins[0].port ? ':' + draft.origins[0].port : ''}`) : h('span.dimmer', '…')],
      [t('con.mode'), seen(1, t('mode.' + draft.mode))],
      [t('sec.quota'), seen(3, draft.quota.bytes > 0 ? bytes(draft.quota.bytes) + t('common.comma') + t('period.' + draft.quota.period) : t('quota.unlimited'))],
    ), ui.step >= 2 && geoSummary(draft));
  }

  function draw() {
    swap(track, STEPS.map((k, i) => h('li', { class: i < ui.step ? 'done' : '', 'aria-current': i === ui.step ? 'step' : null },
      h('button', { type: 'button', id: 'step-' + k, disabled: i > ui.step, onclick: () => { ui.step = i; draw(); } }, h('i', i < ui.step ? icon('check', { size: 14 }) : num(i + 1)), h('span', t('add.step_' + k))))));
    const last = ui.step === STEPS.length - 1;
    const next = h('button.btn.primary', { type: 'submit', id: 'add-next' }, h('span', t(last ? 'add.create' : 'add.next')), !last && icon('arrow', { size: 16, flip: true }));
    swap(pane, h('form.stack', { novalidate: true, onsubmit: (e) => { e.preventDefault(); if (last) busy(next, create); else forward(); } },
      steps[ui.step](), h('div.btn-row.spread', ui.step > 0 ? btn(t('add.back'), { kind: 'ghost', icon: 'arrow', id: 'add-back', onclick: () => { ui.step--; draw(); } }) : btn(t('common.cancel'), { kind: 'ghost', href: '#/domains' }), next)));
    pane.querySelector('#add-back .icon')?.classList.add('back');
    drawSide();
  }

  function forward() {
    if (ui.step === 0) {
      const { name, origins: [origin] } = form.draft;
      if (!looksLikeHost(name)) { form.fail('name', name ? 'invalid_host' : 'required'); form.paint(true); return; }
      if (!origin.addr) { form.fail('origins', 'required'); form.paint(true); return; }
      if (!ui.touched) { form.set('mode', recommend(name)); followMode(); } else if (form.draft.mode === 'cname' && isApex(name)) { form.set('mode', recommend(name)); followMode(); }
    }
    if (ui.step === 2 && form.draft.geo.mode !== 'off' && !form.draft.geo.countries.length) { form.fail('geo.countries', 'required'); form.paint(true); return; }
    ui.step++;
    draw();
    (pane.querySelector('input:checked') ?? pane.querySelector('input, button'))?.focus({ preventScroll: true });
    scrollTo({ top: 0, behavior: 'smooth' });
  }

  async function create() {
    const body = structuredClone(form.draft);
    if (ui.www && isApex(body.name)) body.aliases = ['www.' + body.name];
    try {
      const view = await api.createDomain(body);
      refreshMe().catch(() => {});
      leaving = true;
      ctx.forget();
      toast(t('add.created', { name: view.domain.name }));
      go(`/domains/new/${view.domain.id}`);
    } catch (err) {
      const [field, reason] = err.code === 'conflict' ? ['name', 'conflict'] : [err.field, err.reason];
      if (!['conflict', 'validation'].includes(err.code)) throw err;
      form.fail(field, reason);
      ui.step = STEP_OF[sectionOf(field)] ?? 0;
      if (['name', 'aliases', 'note'].includes(field)) ui.step = 0;
      draw();
      if (!form.paint(true)) report(err);
    }
  }

  draw();
  if (!keep.focused) requestAnimationFrame(() => document.getElementById('f-name')?.focus());
  keep.focused = true;
  signal.addEventListener('abort', () => { keep.focused = false; });
  return h('div.page', h('header.page-head', h('div', h('a.crumb', { href: '#/domains' }, icon('chevron', { size: 14, flip: true }), t('nav.domains')), h('h1', t('add.title')))),
    track, h('div.with-side', pane, side));
}

/** The last step: what to enter where, and whether it has arrived yet. */
function createdPage(ctx, id) {
  ctx.title(t('add.done_title'));
  const status = h('div');
  let view;
  const show = (v) => { view = v; swap(status, dnsStatus(v, { onview: show })); };
  const body = region((sig) => api.domain(id, sig), (v) => {
    show(v);
    return [
      h('header.page-head', h('div', h('h1.done-head', icon('ok', { size: 28 }), h('span', t('add.done', { name: v.domain.name }))), h('p.dim', t('add.done_text')))),
      h('div.stack', card({ title: t('add.dns_title') }, instructions(v)),
        card({ title: t('con.status') }, status),
        h('div.btn-row', btn(t('add.open'), { kind: 'primary', href: `#/domains/${id}` }), btn(t('add.another'), { icon: 'plus', href: '#/domains/new' }))),
    ];
  }, { signal: ctx.signal });
  body.load();
  poll(async () => { if (view && view.dns.state !== 'ok') show(await api.domain(id, ctx.signal)); }, 5000, ctx.signal);
  return h('div.page.narrow-page', body.el);
}
