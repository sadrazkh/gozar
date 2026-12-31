// Starts the panel: session, shell, routing and the banners around the pages.
import { h, swap } from './dom.js';
import { icon, logo } from './icons.js';
import { api, bus, isReachable } from './api.js';
import { t, brand, getLang, setLang, onLang, speed } from './i18n.js';
import { toggleTheme } from './theme.js';
import { state, loadSession } from './state.js';
import { startRouter, route, replace, setGuard } from './router.js';
import { onLive, forgetLive, latest } from './live.js';
import { liveChart } from './charts.js';
import { iconBtn, btn, failed, announce } from './ui.js';
import { openPalette } from './palette.js';
import { loginPage } from './pages/login.js';
import { setupPage } from './pages/setup.js';
import { overviewPage } from './pages/overview.js';
import { domainsPage } from './pages/domains.js';
import { addPage } from './pages/add.js';
import { domainPage } from './pages/domain.js';
import { reportPage } from './pages/report.js';
import { settingsPage } from './pages/settings.js';
import { systemPage } from './pages/system.js';
import { activityPage } from './pages/activity.js';

const PAGES = {
  overview: overviewPage, domains: domainsPage, add: addPage, domain: domainPage,
  report: reportPage, settings: settingsPage, system: systemPage, activity: activityPage, missing: missingPage,
};
const NAV = [['overview', '#/'], ['domains', '#/domains'], ['report', '#/report'], ['settings', '#/settings'], ['system', '#/system'], ['activity', '#/activity']];

const app = document.getElementById('app');
let shell = null; // null while nobody is logged in
let notice = ''; // key of what the login page has to explain
let outside = showLogin; // the screen for those who are not logged in
let page = null; // {abort, scope, keep}
const kept = new Map(); // what a page wants back after a language switch or a new login

// ---- controls every screen has

export function langButton() {
  const other = getLang() === 'fa' ? 'en' : 'fa';
  return h('button.btn.ghost.lang', { type: 'button', lang: other, title: t('app.lang'), onclick: () => setLang(other) }, other === 'fa' ? 'فارسی' : 'English');
}
export function themeButton() {
  const el = iconBtn('moon', t('app.theme'), { onclick: () => toggleTheme() });
  el.classList.add('theme');
  el.append(icon('sun')); // the stylesheet shows the one that fits
  return el;
}

// ---- shell

function buildShell() {
  const abort = new AbortController();
  const links = (cls) => h('ul', { class: cls }, NAV.map(([name, href]) => h('li', h('a.nav-link', { href, data: { nav: name } }, icon(name, { size: 20, flip: name === 'overview' }), h('span', t('nav.' + name))))));
  const main = h('main.main', { id: 'main', tabindex: -1 });
  const chart = liveChart({ height: 36, bare: true, signal: abort.signal });
  const rate = h('b.num');
  onLive((live) => { chart.update(live.samples); rate.textContent = speed(latest(live).out_bps + latest(live).in_bps); }, abort.signal);

  const search = h('button.side-search', { type: 'button', onclick: openPalette }, icon('search', { size: 16 }), h('span', t('palette.open')), h('kbd.ltr', /Mac|iP/.test(navigator.platform) ? '⌘K' : 'Ctrl K'));
  const el = h('div.app',
    h('a.skip', { href: '#main', onclick: (e) => { e.preventDefault(); main.focus(); } }, t('app.skip')),
    h('header.topbar', h('a.brand', { href: '#/' }, logo(26), h('span', brand(state.me.brand_name))), h('div', iconBtn('search', t('palette.open'), { onclick: openPalette }), langButton(), themeButton())),
    h('aside.side',
      h('a.brand', { href: '#/' }, logo(30), h('span', brand(state.me.brand_name))),
      search,
      h('nav', { 'aria-label': t('nav.label') }, links('side-nav')),
      h('a.side-live', { href: '#/' }, h('span', t('live.now')), rate, chart.el),
      h('div.side-foot', langButton(), themeButton(), iconBtn('logout', t('app.logout'), { onclick: logout, flip: true }))),
    h('div.content', h('div', { id: 'banner' }), main,
      h('footer.foot', h('a', { href: 'https://db-ip.com', target: '_blank', rel: 'noopener' }, 'IP Geolocation by DB-IP'), h('span.ltr', `Gozar ${state.me.version}`))),
    h('nav.bottom', { 'aria-label': t('nav.label') }, links('bottom-nav')));
  app.replaceChildren(el);
  return { el, main, abort };
}

async function logout() {
  kept.clear();
  await api.logout().catch(() => {});
  signedOut(false);
}

function signedOut(byItself) {
  notice = byItself ? 'login.expired' : '';
  closePage();
  shell?.abort.abort();
  shell = null;
  state.me = null;
  forgetLive();
  for (const d of document.querySelectorAll('dialog[open]')) d.close();
  showLogin();
}

function showLogin() {
  outside = showLogin;
  document.title = t('login.title');
  loginPage(app, { tools: [langButton(), themeButton()], onDone: enter, notice: notice && t(notice) });
}

function showSetup() {
  outside = showSetup;
  document.title = t('first.title');
  setupPage(app, { tools: [langButton(), themeButton()], code: route().params.code, onDone: enter, onTaken: taken });
}

function taken() {
  replace('/');
  notice = 'login.taken';
  showLogin();
}

// ---- pages

/** Two addresses in the same scope share a page: a domain and its sections. */
const scopeOf = (r) => r.name === 'domain' ? `domain/${r.params.id}` : r.name;

function closePage() {
  setGuard(null);
  page?.abort.abort();
  page = null;
}

function showPage() {
  const r = route();
  const scope = scopeOf(r);
  if (page && page.scope === scope && page.onRoute) { page.onRoute(r); mark(r); return; }
  // Drafts survive a language switch and a new login, not a visit elsewhere.
  for (const k of kept.keys()) if (k !== scope) kept.delete(k);
  if (!kept.has(scope)) kept.set(scope, {});
  closePage();
  const abort = new AbortController();
  page = { abort, scope };
  const ctx = {
    route: r, signal: abort.signal, keep: kept.get(scope),
    title: (text) => { document.title = `${text} · ${brand(state.me?.brand_name)}`; },
    onRoute: (fn) => { page.onRoute = fn; },
    forget: () => kept.delete(scope),
  };
  const node = PAGES[r.name](ctx);
  shell.main.replaceChildren(node);
  mark(r);
}

function mark(r) {
  const name = { add: 'domains', domain: 'domains' }[r.name] ?? r.name;
  for (const a of shell.el.querySelectorAll('[data-nav]')) {
    if (a.dataset.nav === name) a.setAttribute('aria-current', 'page');
    else a.removeAttribute('aria-current');
  }
}

function missingPage(ctx) {
  ctx.title(t('missing.title'));
  return h('div.page', h('div.empty', icon('route', { size: 32, flip: true }), h('h1', t('missing.title')), h('p', t('missing.text')), btn(t('nav.overview'), { href: '#/' })));
}

// ---- connection to the server

let retry = 0;
function offline() {
  if (shell) {
    swap(document.getElementById('banner'), h('div.banner', { role: 'alert' }, icon('warn'), h('p', t('app.offline')), h('span.spin', icon('refresh', { size: 16 }))));
  }
  clearInterval(retry);
  retry = setInterval(() => api.me().catch(() => {}), 4000);
}
function online() {
  clearInterval(retry);
  if (!shell) return;
  document.getElementById('banner').replaceChildren();
  announce(t('app.back'));
}

// ---- start

async function enter() {
  try {
    await loadSession();
  } catch (err) {
    try {
      if (err.code !== 'unauthorized') throw err;
      if (await api.setupNeeded()) showSetup();
      else if (route().name === 'setup') taken();
      else showLogin();
    } catch (e) {
      app.replaceChildren(h('div.boot', failed(e, enter)));
    }
    return;
  }
  notice = '';
  if (route().name === 'setup') replace('/');
  shell = buildShell();
  showPage();
  if (!isReachable()) offline();
}

bus.addEventListener('unauthorized', () => { if (shell) signedOut(true); });
bus.addEventListener('offline', offline);
bus.addEventListener('online', online);

onLang(() => {
  if (!shell) { if (!state.me) outside(); return; }
  const y = scrollY;
  shell.abort.abort();
  setGuard(null);
  page?.abort.abort();
  page = null;
  shell = buildShell();
  showPage();
  scrollTo(0, y);
});

document.addEventListener('keydown', (e) => {
  if ((e.ctrlKey || e.metaKey) && e.code === 'KeyK' && shell && !document.querySelector('dialog[open]')) { e.preventDefault(); openPalette(); }
});

const placeOf = (r) => `${r.path.split('/').slice(0, 3).join('/')}?${r.query}`;
let lastPlace = placeOf(route());
startRouter((r) => {
  if (r.name === 'setup' && shell) { replace('/'); r = route(); } // set up long ago
  if (!shell) { if (r.name === 'setup') enter(); return; }
  showPage();
  if (placeOf(r) !== lastPlace) {
    scrollTo(0, 0);
    shell.main.focus({ preventScroll: true });
  }
  lastPlace = placeOf(r);
});

app.replaceChildren(h('div.boot', logo(44)));
enter();
