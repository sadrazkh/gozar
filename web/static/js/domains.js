// What several pages need to know about domains.
import { t, percent, date, relative } from './i18n.js';
import { state } from './state.js';

export const blankDomain = () => ({
  id: 0, name: '', aliases: [], mode: 'proxy', slug: '', enabled: true, note: '',
  origins: [{ addr: '', port: 0, backup: false }],
  origin_scheme: 'http', origin_host: '', origin_tls_verify: false, direct_host: '',
  tls_mode: 'auto', force_https: false,
  geo: { mode: 'off', countries: [], unknown: 'edge', edge_action: 'proxy' },
  quota: { bytes: 0, period: 'monthly', reset_day: 1, action: 'direct', throttle_kbps: 0 },
  expires_at: 0,
  limits: { bandwidth_kbps: 0, rps_per_ip: 0, max_conns: 0, blocked_cidrs: [], blocked_countries: [] },
  cache: { enabled: false, ttl: 0 },
  share_token: '', created_at: 0, updated_at: 0,
});

// Suffixes under which people register names; enough to tell a whole domain from a subdomain.
const SECOND = /^(co|ac|gov|org|net|sch|id|com|edu|gen|web|bel|info|biz|gob|nom|ne|or)$/;
/** Whether host is a registered name itself (example.com, example.co.ir) and not below one. */
export function isApex(host) {
  const l = host.split('.');
  return l.length === 2 || (l.length === 3 && SECOND.test(l[1]) && l[2].length === 2);
}

/** What a pasted address means: https://Example.com/path is example.com. */
export const cleanHost = (v) => v.trim().toLowerCase().replace(/^[a-z]+:\/\//, '').replace(/[/?#].*$/, '').replace(/:\d+$/, '').replace(/\.$/, '');
export const looksLikeHost = (v) => /^(?=.{4,253}$)([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+(?=.*[a-z])[a-z0-9-]{2,63}$/.test(v);

export const modeReady = (mode) => mode === 'proxy' ? !!state.settings.edge_ipv4
  : mode === 'cname' ? !!state.settings.edge_zone : !!(state.settings.edge_zone || state.settings.ns1);

export const nameServers = (s = state.settings) => [s.ns1 || (s.edge_zone && 'ns1.' + s.edge_zone), s.ns2 || (s.edge_zone && 'ns2.' + s.edge_zone)].filter(Boolean);

/** Which part of the domain page owns a field the server rejected. */
export function sectionOf(field) {
  const map = [
    [/^(name|aliases|mode|note)/, 'connection'], [/^geo/, 'routing'], [/^(quota|expires_at)/, 'quota'],
    [/^(origins|origin_|direct_host)/, 'origins'], [/^(tls_mode|force_https|cert_pem|key_pem)/, 'ssl'], [/^cache/, 'cache'], [/^limits/, 'protection'],
  ];
  return map.find(([re]) => re.test(field))?.[1] ?? 'overview';
}

/** What an admin should look at, worst first: [{view, rank, icon, text, section}]. */
export function attention(views) {
  const out = [];
  const now = Date.now() / 1000;
  const warn = state.settings.notify.warn_percent;
  for (const v of views) {
    const d = v.domain;
    const add = (rank, icon, text, section) => out.push({ view: v, rank, icon, text, section });
    if (!d.enabled) continue;
    if (v.state === 'expired') add(0, 'bad', t('attn.expired', { when: relative(d.expires_at) }), 'quota');
    else if (v.state === 'over_quota') add(1, 'bad', t('attn.over', { what: t('attn.over_' + d.quota.action) }, { raw: true }), 'quota');
    else if (v.state === 'throttled') add(2, 'warn', t('attn.throttled'), 'quota');
    else if (d.quota.bytes && v.usage.percent >= warn) add(6, 'warn', t('attn.near', { percent: percent(v.usage.percent) }), 'quota');
    if (d.expires_at > now && d.expires_at - now < 7 * 86400) add(5, 'warn', t('attn.expiring', { when: relative(d.expires_at), date: date(d.expires_at) }), 'quota');
    const down = v.origins.filter((o) => o.checked_at && !o.up).length;
    if (down) add(down === v.origins.length ? 1 : 4, down === v.origins.length ? 'bad' : 'warn', down === v.origins.length ? t('attn.origins_down') : t('attn.origin_down', { n: down }), 'origins');
    if (['wrong', 'error', 'partial'].includes(v.dns.state)) add(v.dns.state === 'partial' ? 4 : 3, v.dns.state === 'partial' ? 'warn' : 'bad', t('attn.dns_' + v.dns.state), 'connection');
    if (v.certs.some((c) => c.state === 'failed')) add(3, 'bad', t('attn.cert'), 'ssl');
    if (d.tls_mode === 'custom' && v.cert_not_after && v.cert_not_after - now < 14 * 86400) add(5, 'warn', t('attn.cert_expiring', { when: relative(v.cert_not_after) }), 'ssl');
  }
  return out.sort((a, b) => a.rank - b.rank || a.view.domain.name.localeCompare(b.view.domain.name));
}

/** The text an admin sends to the customer, without the isolation marks of on-screen text. */
export function customerMessage(view) {
  const { domain, instructions: ins } = view;
  const lines = ins.kind === 'ns' ? ins.records.map((r, i) => `NS${i + 1}: ${r.value}`)
    : ins.records.map((r) => `${r.type}  ${r.name}  ${r.value}`);
  return [
    t('msg.hello', { name: domain.name }, { raw: true }), t('msg.' + ins.kind), '', ...lines, '', t(ins.kind === 'ns' ? 'msg.after_ns' : 'msg.after'),
    ...(state.settings.support_text ? [state.settings.support_text] : []),
  ].join('\n');
}
