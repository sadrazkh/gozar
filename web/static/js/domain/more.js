// The short sections: cache, protection, share and the danger zone.
import { h, clone } from '../dom.js';
import { api, ApiError } from '../api.js';
import { t, num, bytes } from '../i18n.js';
import { go } from '../router.js';
import { btn, card, code, confirm, note, toast, toggle, rows } from '../ui.js';
import { speedUnits, plainForm } from '../form.js';
import { countryPicker } from '../countries.js';
import { switchDomain } from '../pages/domains.js';

const HOUR = 3600;
const TTLS = [0, 10 * 60, HOUR, 4 * HOUR, 12 * HOUR, 24 * HOUR, 7 * 24 * HOUR, 30 * 24 * HOUR];
const ttlText = (s) => !s ? t('cache.ttl_default') : s % 86400 === 0 ? t('dur.day', { n: s / 86400 }) : s % HOUR === 0 ? t('dur.hour', { n: s / HOUR }) : s % 60 === 0 ? t('dur.minute', { n: s / 60 }) : t('dur.second', { n: s });

export function cacheSection(d) {
  const { form, f } = d;
  const { ttl } = form.draft.cache;
  const ttls = TTLS.includes(ttl) ? TTLS : [...TTLS, ttl].sort((a, b) => a - b);
  const purged = (r) => toast(t('cache.purged', { n: r.purged }));
  const purgeAll = () => confirm({
    title: t('cache.purge_title', { name: d.view.domain.name }), text: t('cache.purge_text'), action: t('cache.purge_all'), kind: 'primary',
    run: async () => purged(await api.purge(d.id, '')),
  });
  return [
    card({ title: t('cache.title'), hint: t('cache.hint') },
      f.toggle('cache.enabled', { label: t('cache.enabled'), hint: t('cache.enabled_hint'), onedit: d.redraw }),
      note('info', h('p', t('cache.private')), h('p', code('Cache-Control: private', t('cache.header'))), h('p.hint', t('cache.cookies'))),
      form.draft.cache.enabled && f.select('cache.ttl', { label: t('cache.ttl'), hint: t('cache.ttl_hint'), cls: 'narrow', options: ttls.map((v) => ({ value: v, label: ttlText(v) })) })),
    card({ title: t('cache.purge'), hint: t('cache.purge_hint'), actions: btn(t('cache.purge_all'), { small: true, icon: 'trash', onclick: purgeAll }) },
      plainForm({
        cls: 'inline', kind: 'plain', action: t('cache.purge_path'),
        inputs: [{ name: 'path', label: t('cache.path'), tech: true, placeholder: '/images/' }],
        submit: async ({ path }) => {
          if (!path.startsWith('/')) throw new ApiError(422, { error: { code: 'validation', field: 'path', reason: 'invalid' } });
          purged(await api.purge(d.id, path));
        },
      })),
  ];
}

export function protectionSection(d) {
  const { form, f } = d;
  return [
    card({ title: t('limit.title'), hint: t('limit.hint') },
      f.amount('limits.bandwidth_kbps', { label: t('limit.bandwidth'), hint: t('limit.bandwidth_hint'), units: speedUnits(), start: 'mbps', placeholder: t('limit.none') }),
      h('div.pair',
        f.number('limits.rps_per_ip', { label: t('limit.rps'), hint: t('limit.rps_hint'), placeholder: t('limit.none'), suffix: t('limit.per_second') }),
        f.number('limits.max_conns', { label: t('limit.conns'), hint: t('limit.conns_hint'), placeholder: t('limit.none') }))),
    card({ title: t('block.title'), hint: t('block.hint') },
      f.field('limits.blocked_countries', { label: t('block.countries') }, countryPicker({
        id: 'f-limits-blocked_countries', label: t('block.countries'), value: form.draft.limits.blocked_countries, describedby: 'f-limits-blocked_countries-error', onchange: (v) => form.set('limits.blocked_countries', v),
      })),
      f.list('limits.blocked_cidrs', { label: t('block.cidrs'), hint: t('block.cidrs_hint'), lines: 4, placeholder: '203.0.113.7\n198.51.100.0/24' })),
  ];
}

export function shareSection(d) {
  const { domain } = d.view;
  const link = domain.share_token && `${location.origin}/s/${domain.share_token}`;
  const turn = async (on, done) => { d.onview(await api.share(d.id, on)); toast(t(done)); };
  return card({ title: t('share.title'), hint: t('share.hint') },
    toggle({
      id: 'share-on', label: t('share.on'), hint: t('share.on_hint'), checked: !!link,
      onchange: async (on, input) => {
        input.disabled = true;
        try {
          if (on) await turn(true, 'share.enabled');
          else if (!await confirm({ title: t('share.off_title'), text: t('share.off_text'), action: t('share.off_go'), run: () => turn(false, 'share.disabled') })) d.redraw();
        } catch (err) { d.redraw(); throw err; }
      },
    }),
    link && [h('div.share-link', code(link, t('share.link'))),
      h('div.btn-row', btn(t('share.open'), { icon: 'external', href: link }), btn(t('share.renew'), { icon: 'refresh', kind: 'ghost', onclick: () => confirm({
        title: t('share.renew_title'), text: t('share.renew_text'), action: t('share.renew'), run: () => turn(true, 'share.renewed'),
      }) }))]);
}

export function dangerSection(d) {
  const { domain, usage } = d.view;
  const flip = async () => { const v = await switchDomain(d.view, !domain.enabled); if (v) d.onview(v); };
  const remove = async () => {
    const ok = await confirm({
      title: t('delete.title', { name: domain.name }), action: t('delete.go'), typed: domain.name,
      text: [t('delete.text_' + domain.mode), t('delete.text')],
      run: () => api.deleteDomain(d.id),
    });
    if (!ok) return;
    d.form.reset(clone(d.form.base));
    toast(t('delete.done', { name: domain.name }));
    go('/domains');
  };
  return [
    card({ title: t(domain.enabled ? 'danger.off' : 'danger.on'), hint: t(domain.enabled ? 'danger.off_text' : 'danger.on_text'), actions: btn(t(domain.enabled ? 'danger.off' : 'danger.on'), { icon: 'power', onclick: flip }) }),
    card({ title: t('danger.delete'), cls: 'danger-card', hint: t('danger.delete_text'), actions: btn(t('danger.delete'), { kind: 'danger', icon: 'trash', onclick: remove }) },
      rows([t('danger.used'), bytes(usage.used)], [t('danger.hosts'), num(d.view.hosts.length)])),
  ];
}
