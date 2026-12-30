import { h, swap } from '../dom.js';
import { api } from '../api.js';
import { t, num, bytes } from '../i18n.js';
import { state } from '../state.js';
import { btn, card, confirm, note, toast, toggle } from '../ui.js';
import { byteUnits, speedUnits } from '../form.js';
import { datePicker } from '../dates.js';
import { usageFigures } from './overview.js';

const GB = 1024 ** 3;

/** Amount, period and what happens after: also a step when adding a domain. */
export function quotaFields(d) {
  const { form, f } = d;
  const { quota } = form.draft;
  const limited = quota.bytes !== 0;
  return [
    toggle({
      id: 'quota-limited', label: t('quota.limited'), hint: t('quota.limited_hint'), checked: limited,
      onchange: (on) => { form.set('quota.bytes', on ? 100 * GB : 0); d.redraw(); },
    }),
    limited && h('div.pair',
      f.amount('quota.bytes', { label: t('quota.amount'), units: byteUnits('mb', 'gb', 'tb'), start: 'gb', blank: -1 }),
      f.select('quota.period', { label: t('quota.period'), onedit: d.redraw, options: ['monthly', '30d', 'daily', 'total'].map((k) => ({ value: k, label: t('period.' + k) })) })),
    limited && quota.period === 'monthly' && f.select('quota.reset_day', {
      label: t('quota.reset_day'), hint: t('quota.reset_day_hint'), cls: 'narrow',
      options: Array.from({ length: 28 }, (_, i) => ({ value: i + 1, label: num(i + 1) })),
    }),
  ];
}

export const afterOptions = () => ['direct', 'block', 'throttle'].map((k) => ({ value: k, title: t('after.' + k), text: t(`after.${k}_text`) }));

export function afterFields(d) {
  const { form, f } = d;
  return [
    f.choices('quota.action', { label: t('after.title'), bare: true, options: afterOptions(), onedit: () => { if (form.draft.quota.action === 'throttle' && !form.draft.quota.throttle_kbps) form.set('quota.throttle_kbps', 2000); d.redraw(); } }),
    form.draft.quota.action === 'throttle' && f.amount('quota.throttle_kbps', { label: t('after.speed'), hint: t('after.speed_hint'), units: speedUnits(), start: 'mbps' }),
    form.draft.mode === 'proxy' && form.draft.quota.action === 'direct' && !form.draft.direct_host && note('warn', h('p', t('after.proxy_direct')),
      d.id && btn(t('after.proxy_direct_go'), { small: true, href: `#/domains/${d.id}/origins` })),
  ];
}

export function quotaSection(d) {
  const { form, f } = d;
  const usage = h('div.stack-s');
  swap(usage, usageFigures(d.view));
  const reset = () => confirm({
    title: t('reset.title', { name: d.view.domain.name }), text: t('reset.text', { used: bytes(d.view.usage.used) }), action: t('reset.go'), kind: 'primary',
    run: async () => { d.onview(await api.resetUsage(d.id)); toast(t('reset.done')); },
  });
  return [
    card({ title: t('usage.title'), hint: t('quota.counts_' + state.settings.quota_counts), actions: btn(t('reset.go'), { small: true, icon: 'refresh', onclick: reset }) }, usage),
    card({ title: t('quota.title') }, quotaFields(d)),
    card({ title: t('quota.expiry'), hint: t('quota.expiry_hint') }, f.field('expires_at', { label: t('quota.expires_at') }, datePicker({
      id: 'f-expires_at', value: form.draft.expires_at, none: t('usage.no_expiry'), onchange: (v) => form.set('expires_at', v),
    }))),
    card({ title: t('after.title'), hint: t('after.hint') }, afterFields(d)),
  ];
}
