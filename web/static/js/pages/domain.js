// One domain: its header, the section menu, and the draft all sections edit.
import { h, swap, poll } from '../dom.js';
import { icon } from '../icons.js';
import { api } from '../api.js';
import { t } from '../i18n.js';
import { go, setGuard } from '../router.js';
import { Form, fields, saveBar } from '../form.js';
import { region, stateTag, toggle, confirm, report, toast, bone, showSection } from '../ui.js';
import { sectionOf, attention } from '../domains.js';
import { switchDomain } from './domains.js';
import { overviewSection } from '../domain/overview.js';
import { connectionSection } from '../domain/connection.js';
import { routingSection } from '../domain/routing.js';
import { quotaSection } from '../domain/quota.js';
import { originsSection } from '../domain/origins.js';
import { recordsSection } from '../domain/records.js';
import { sslSection } from '../domain/ssl.js';
import { cacheSection, protectionSection, shareSection, dangerSection } from '../domain/more.js';
import { requestsSection } from '../domain/requests.js';

export const DOMAIN_SECTIONS = [
  { id: 'overview', icon: 'chart', render: overviewSection },
  { id: 'connection', icon: 'connection', render: connectionSection },
  { id: 'routing', icon: 'route', flip: true, render: routingSection },
  { id: 'quota', icon: 'quota', render: quotaSection },
  { id: 'origins', icon: 'origins', render: originsSection },
  { id: 'records', icon: 'dns', render: recordsSection, only: 'ns' },
  { id: 'ssl', icon: 'lock', render: sslSection },
  { id: 'cache', icon: 'cache', render: cacheSection },
  { id: 'protection', icon: 'shield', render: protectionSection },
  { id: 'requests', icon: 'requests', render: requestsSection },
  { id: 'share', icon: 'share', render: shareSection },
  { id: 'danger', icon: 'power', render: dangerSection },
];

/** Asks before unsaved edits are thrown away; true when there are none. */
export function leaveGuard(form, stays, forget) {
  return (next) => {
    if (!form.dirty || stays(next)) return true;
    return confirm({ title: t('leave.title'), text: t('leave.text'), action: t('leave.go') }).then((ok) => { if (ok) { form.reset(); forget(); } return ok; });
  };
}

export function domainPage(ctx) {
  const id = Number(ctx.route.params.id);
  const { signal, keep } = ctx;
  let section = ctx.route.params.section ?? 'overview';
  let inner = null; // aborts whatever the shown section started

  const root = h('div.page');
  const body = region((sig) => api.domain(id, sig), start, { signal, bones: () => h('div.stack', { 'aria-hidden': 'true' }, bone('260px', '36px'), bone('100%', '420px')) });
  root.append(body.el);
  body.load().then(() => {
    // An unknown id is a wrong address, not something to retry.
    if (!d.view && !signal.aborted) ctx.title(t('nav.domains'));
  });

  const d = {
    id, signal, view: null, form: null, f: null,
    /** Sections that refresh themselves replace this instead of being redrawn. */
    refresh: null,
    get sectionSignal() { return inner.signal; },
    redraw: () => drawSection(),
    /** A newer DomainView arrived. */
    onview(view, { quiet } = {}) {
      d.view = view;
      d.form.merge(view.domain);
      drawHead();
      drawNav();
      if (d.refresh) d.refresh();
      else if (!quiet || (!inUse() && shown(view) !== drawn)) drawSection();
    },
    reload: async () => d.onview(await api.domain(id)),
  };
  const head = h('header.page-head.domain-head');
  const nav = h('nav.subnav', { 'aria-label': t('sec.label') });
  const pane = h('div.pane.stack');
  // The regular refresh leaves the section alone while it is in use, and when nothing it shows has changed.
  const inUse = () => !!document.querySelector('dialog[open]') || pane.contains(document.activeElement);
  const shown = ({ usage, live, ...rest }) => JSON.stringify([rest, ['quota', 'danger'].includes(section) && usage]);
  let drawn = '';

  function start(view) {
    d.view = view;
    d.form = keep.form ??= new Form(view.domain);
    d.form.merge(view.domain);
    d.f = fields(d.form);
    ctx.title(view.domain.name);
    setGuard(leaveGuard(d.form, (next) => next.name === 'domain' && Number(next.params.id) === id, ctx.forget));
    d.form.addEventListener('change', drawNav, { signal });
    drawHead();
    drawNav();
    drawSection();
    poll(async () => d.onview(await api.domain(id, signal), { quiet: true }), 10000, signal);
    ctx.onRoute((r) => {
      const next = r.params.section ?? 'overview';
      if (next === section) return;
      section = next;
      drawNav();
      drawSection();
      showSection(nav);
    });
    requestAnimationFrame(() => showSection(nav));
    return [head, h('div.with-subnav', nav, pane), saveBar(d.form, save, { signal, onDiscard: () => drawSection() })];
  }

  function drawHead() {
    const { domain } = d.view;
    swap(head,
      h('div', h('a.crumb', { href: '#/domains' }, icon('chevron', { size: 14, flip: true }), t('nav.domains')),
        h('h1', h('span.ltr.sans.break', domain.name)),
        h('div.head-facts', stateTag(d.view.state), h('span.dim', t('mode.' + domain.mode)),
          h('a.dim', { href: `https://${domain.name}`, target: '_blank', rel: 'noopener noreferrer' }, t('domain.open'), icon('external', { size: 14, flip: true })))),
      h('div.page-actions', toggle({
        id: 'domain-on', label: t(domain.enabled ? 'domain.on' : 'domain.off'), checked: domain.enabled,
        onchange: async (on, input) => {
          input.disabled = true;
          try { const next = await switchDomain(d.view, on); if (next) return d.onview(next); } catch (err) { report(err); }
          drawHead();
        },
      })));
  }

  function sections() { return DOMAIN_SECTIONS.filter((x) => !x.only || x.only === d.view.domain.mode); }

  function drawNav() {
    if (!d.view) return;
    const edited = new Set(d.form.edited().map(sectionOf));
    const alerts = new Map(attention([d.view]).reverse().map((a) => [a.section, a]));
    swap(nav, h('ul', sections().map((x) => h('li', h('a', {
      id: 'sec-' + x.id, href: `#/domains/${id}${x.id === 'overview' ? '' : '/' + x.id}`, 'aria-current': x.id === section ? 'page' : null,
    }, icon(x.icon, { flip: x.flip }), h('span', t('sec.' + x.id)),
    edited.has(x.id) ? h('i.dot', { title: t('save.unsaved') }) : alerts.has(x.id) && h('span.nav-alert', { class: alerts.get(x.id).icon }, icon(alerts.get(x.id).icon, { size: 14, label: alerts.get(x.id).text })))))));
  }

  function drawSection() {
    const def = sections().find((x) => x.id === section) ?? DOMAIN_SECTIONS[0];
    inner?.abort();
    inner = new AbortController();
    signal.addEventListener('abort', () => inner.abort(), { once: true });
    d.refresh = null;
    drawn = shown(d.view);
    swap(pane, h('h2.sr-only', t('sec.' + def.id)), def.render(d));
  }

  async function save() {
    try {
      const view = await api.updateDomain(id, d.form.draft);
      d.form.reset(view.domain);
      d.onview(view);
      ctx.title(view.domain.name);
      toast(t('save.done'));
    } catch (err) {
      const [field, reason] = err.code === 'conflict' ? ['name', 'conflict'] : [err.field, err.reason];
      if (err.code !== 'validation' && err.code !== 'conflict') throw err;
      d.form.fail(field, reason);
      const where = sectionOf(field);
      if (where !== section) { go(`/domains/${id}/${where}`); section = where; drawNav(); drawSection(); }
      if (!d.form.paint(true)) report(err);
    }
  }

  return root;
}
