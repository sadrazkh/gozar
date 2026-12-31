// The public usage page (/s/{token}): what a customer may know about their own domain.
import { h, swap, poll } from './dom.js';
import { icon, logo } from './icons.js';
import { api } from './api.js';
import { t, brand, getLang, setLang, onLang, offerLang, bytes, bytesParts, percent, date, day, relative, duration } from './i18n.js';
import { toggleTheme } from './theme.js';
import { columns, table, tableToggle } from './charts.js';
import { iconBtn, card, meter, rows, stateTag, failed, bone } from './ui.js';

const app = document.getElementById('app');
const token = location.pathname.replace(/^\/s\//, '').replace(/\/$/, '');
let data = null;
let content = new AbortController();

function tools() {
  const other = getLang() === 'fa' ? 'en' : 'fa';
  const themeBtn = iconBtn('moon', t('app.theme'), { onclick: () => toggleTheme() });
  themeBtn.classList.add('theme');
  themeBtn.append(icon('sun'));
  return h('div', h('button.btn.ghost.lang', { type: 'button', lang: other, title: t('app.lang'), onclick: () => setLang(other) }, other === 'fa' ? 'فارسی' : 'English'), themeBtn);
}

function frame(...body) {
  content.abort();
  content = new AbortController();
  swap(app, h('div.share', h('header.share-top', h('span.brand', logo(28), h('span', data ? brand(data.brand_name) : '')), tools()), h('main', body),
    data && h('footer.foot', h('span', t('share_page.foot', { name: brand(data.brand_name) })))));
}

function draw() {
  const { usage, quota, state, expires_at: expires } = data;
  document.title = `${data.domain} · ${brand(data.brand_name)}`;
  const used = bytesParts(usage.used), now = Date.now() / 1000;
  const total = data.series.reduce((a, p) => a + p.bytes_in + p.bytes_out, 0);
  // The middle of the day names the same day whatever the reader's time zone is.
  const mid = (at) => at + 43200;
  const caption = t('share_page.chart');
  // The frame is rebuilt first so the chart gets the signal of the new content.
  frame();
  const chart = columns({
    points: data.series.map((p) => ({ at: p.at, value: p.bytes_in + p.bytes_out, rows: [[t('stat.out'), bytes(p.bytes_out)], [t('stat.in'), bytes(p.bytes_in)]] })),
    kind: 'bytes', signal: content.signal, label: (at) => day(mid(at)), title: (at) => date(mid(at)), summary: `${caption}: ${bytes(total)}. ${t('chart.keys')}`,
  });
  const tab = tableToggle(chart, () => table([t('stat.day'), t('stat.out'), t('stat.in')], data.series.toReversed().map((p) => [date(mid(p.at)), bytes(p.bytes_out), bytes(p.bytes_in)]), caption));
  swap(app.querySelector('main'),
    h('div.share-head', h('p.dim', t('share_page.for')), h('h1', h('span.ltr.sans.break', data.domain)), h('div.head-facts', stateTag(state), h('span.dim', t('share_page.state_' + state)))),
    card({ cls: 'share-usage' },
      h('div.usage-top', h('p.big', h('b', used.value), h('span', used.unit), quota.bytes > 0 && h('span.dim', t('usage.of', { total: bytes(quota.bytes) }, { raw: true }))), quota.bytes > 0 && h('span.usage-percent', percent(usage.percent))),
      quota.bytes > 0 ? meter(usage.percent, { label: t('usage.title'), big: true }) : h('p.hint', t('share_page.unlimited')),
      rows(
        quota.bytes > 0 && [t('usage.left'), usage.used >= quota.bytes ? t('usage.nothing_left') : bytes(quota.bytes - usage.used)],
        [t('usage.resets'), usage.period_end ? t('usage.resets_value', { date: date(usage.period_end), when: relative(usage.period_end) }, { raw: true }) : t('usage.never')],
        [t('usage.expires'), !expires ? t('usage.no_expiry') : expires < now ? t('usage.expired', { date: date(expires) }, { raw: true }) : t('usage.expires_value', { date: date(expires), left: duration(expires - now) }, { raw: true })])),
    card({ title: caption, hint: t('share_page.chart_hint', { total: bytes(total), average: bytes(total / Math.max(1, data.series.length)) }, { raw: true }), actions: tab.button }, tab.holder),
    data.support_text && card({ title: t('share_page.support') }, h('p.support', { dir: 'auto' }, isolated(data.support_text))));
}

/** Addresses, @names and phone numbers inside Persian text keep their own direction. */
const isolated = (text) => text.split(/((?:https?:\/\/|[@+])?[A-Za-z0-9](?:[\w.@:/+-]| (?=\d))*)/).map((part, i) => i % 2 ? h('span', { dir: 'ltr' }, part) : part);

async function load() {
  try {
    data = await api.publicShare(token);
    offerLang(data.default_lang);
    draw();
  } catch (err) {
    if (data) return; // keep showing the last numbers
    if (err.code === 'not_found') {
      document.title = t('share_page.gone');
      frame(h('div.empty', icon('share', { size: 30 }), h('h1', t('share_page.gone')), h('p', t('share_page.gone_text'))));
    } else frame(failed(err, load));
  }
}

onLang(() => { if (data) draw(); else load(); });
frame(h('div.stack', { 'aria-hidden': 'true' }, bone('60%', '40px'), bone('100%', '220px'), bone('100%', '260px')));
load();
poll(load, 60000, new AbortController().signal);
