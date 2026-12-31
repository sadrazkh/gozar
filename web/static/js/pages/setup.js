// The first run. The installer prints a link with a code; here the server gets
// its admin, its address and, if there is one, its domain.
import { h, swap } from '../dom.js';
import { icon } from '../icons.js';
import { api } from '../api.js';
import { t, tn, getLang } from '../i18n.js';
import { Form, fields } from '../form.js';
import { btn, busy, code as codeLine, errorText, iconBtn, note } from '../ui.js';
import { cleanHost, looksLikeHost } from '../domains.js';
import { replace } from '../router.js';
import { nameStatus, panelRecords, recordTable, zoneRecords } from '../server-names.js';
import { loginFrame } from './login.js';

const COMMAND = 'sudo gozar setup';

let run = null; // survives a language switch; from: the code in the address
let shown = null; // ends with the screen

/** onDone: logged in. onTaken: somebody else has finished the setup. */
export function setupPage(root, ctx) {
  shown?.abort();
  shown = new AbortController();
  if (!run || (!run.saved && ctx.code !== run.from)) run = { code: ctx.code, from: ctx.code };
  if (run.saved) return records(root, ctx);
  if (run.ips) return account(root, ctx);
  askCode(root, ctx);
  if (run.code && !run.error) check(root, ctx);
}

async function check(root, ctx) {
  const mine = run;
  try {
    mine.ips = (await api.checkSetupCode(mine.code)).detected_ips;
    if (run === mine && mine.from !== mine.code) { // pasted: a reload shall find it again
      replace('/setup/' + mine.code);
      ctx = { ...ctx, code: mine.code };
      mine.from = mine.code;
    }
  } catch (err) {
    if (err.code === 'setup_done') { run = null; return ctx.onTaken(); }
    mine.error = err;
  }
  if (run === mine) setupPage(root, ctx);
}

const problem = (err) => err.code === 'too_many_attempts' ? t('login.locked', { n: err.retryAfter || 60 }) : errorText(err);
const alertBox = (text) => h('p.form-alert', { role: 'alert' }, icon('bad'), h('span', text));

function askCode(root, ctx) {
  const waiting = run.code && !run.error;
  const input = h('input.input.ltr', { id: 'setup-code', type: 'text', dir: 'ltr', autocomplete: 'off', autocapitalize: 'off', spellcheck: 'false', placeholder: 'https://…/#/setup/…' });
  const go = h('button.btn.primary.full', { type: 'submit' }, h('span', t('first.code_submit')));
  loginFrame(root, ctx, waiting
    ? h('p.dim', { role: 'status' }, t('first.checking'))
    : h('form', { novalidate: true, onsubmit: (e) => {
      e.preventDefault();
      const code = input.value.trim().split('/').pop();
      if (!code) { input.focus(); return; }
      run = { code, from: ctx.code };
      busy(go, () => check(root, ctx));
    } },
    h('h1', t('first.code_heading')), h('p.dim', t('first.code_text')),
    run.error && alertBox(problem(run.error)),
    h('div.field', h('p.label', t('first.code_command')), codeLine(COMMAND, t('first.code_command'))),
    h('div.field', h('label.label', { for: 'setup-code' }, t('first.code_label')), input),
    go));
}

const isV4 = (v) => /^\d+\.\d+\.\d+\.\d+$/.test(v);
const isPrivate = (v) => /^(0|10|127|192\.168|169\.254|172\.(1[6-9]|2\d|3[01])|100\.(6[4-9]|[7-9]\d|1[01]\d|12[0-7]))\./.test(v);

/** The address the browser reached is better than any the server can see of itself. */
function knownIPs() {
  const here = location.hostname;
  return [...new Set([...(isV4(here) && !isPrivate(here) ? [here] : []), ...run.ips.filter(isV4)])];
}

function account(root, ctx) {
  const ips = knownIPs();
  const form = run.form ??= new Form({ username: 'admin', password: '', edge_ipv4: ips[0] ?? '', domain: '', panel_host: '', edge_zone: '' });
  const f = fields(form);

  const pass = h('input.input.ltr.sans', { id: 'f-password', type: 'password', autocomplete: 'new-password', dir: 'ltr', 'aria-describedby': 'f-password-hint f-password-error', oninput: () => form.set('password', pass.value) });
  pass.value = form.draft.password;
  const eye = iconBtn('eye', t('login.show'), { pressed: false, onclick: () => {
    const show = pass.type === 'password';
    pass.type = show ? 'text' : 'password';
    eye.setAttribute('aria-pressed', String(show));
  } });

  const names = h('div');
  const drawNames = () => {
    if (run.custom) {
      swap(names, h('div.pair',
        f.text('panel_host', { label: t('first.panel_name'), tech: true, placeholder: 'panel.example.com' }),
        f.text('edge_zone', { label: t('first.zone_name'), tech: true, placeholder: 'cdn.example.com' })));
      return;
    }
    const domain = cleanHost(form.draft.domain).replace(/^www\./, '');
    const known = looksLikeHost(domain);
    form.draft.panel_host = known ? 'panel.' + domain : '';
    form.draft.edge_zone = known ? 'cdn.' + domain : '';
    swap(names, known && h('div.derived',
      h('p', tn('first.panel_will', { name: h('b.ltr.break', form.draft.panel_host) })),
      h('p', tn('first.zone_will', { name: h('b.ltr.break', form.draft.edge_zone) })),
      btn(t('first.names_change'), { small: true, onclick: () => { run.custom = true; drawNames(); document.getElementById('f-panel_host').focus(); } })));
  };
  drawNames();

  const alert = h('div');
  const go = h('button.btn.primary.full', { type: 'submit' }, h('span', t('first.submit')));
  const refuse = (errors) => {
    form.errors = errors;
    form.paint(true);
  };

  async function submit() {
    alert.replaceChildren();
    const v = form.draft;
    const wrong = {};
    if (!v.username.trim()) wrong.username = 'required';
    if ([...v.password].length < 10) wrong.password = 'too_short';
    if (!v.edge_ipv4.trim()) wrong.edge_ipv4 = 'required';
    if (v.domain.trim() && !run.custom && !v.panel_host) wrong.domain = 'invalid_host';
    if (Object.keys(wrong).length) return refuse(wrong);
    const { domain, ...rest } = v;
    try {
      await api.setUp({ ...rest, code: run.code, default_lang: getLang() });
      const saved = await api.settings();
      if (!saved.panel_host && !saved.edge_zone) return finish(ctx);
      run = { saved };
      setupPage(root, ctx);
      scrollTo(0, 0);
    } catch (err) {
      if (err.code === 'validation') {
        if (['panel_host', 'edge_zone'].includes(err.field) && !run.custom) { run.custom = true; drawNames(); }
        return refuse({ [err.field]: err.reason });
      }
      if (err.code === 'setup_done') { run = null; return ctx.onTaken(); }
      if (err.code === 'bad_setup_code') { run = { code: run.code, from: run.from, error: err }; return setupPage(root, ctx); }
      alert.replaceChildren(alertBox(problem(err)));
    }
  }

  loginFrame(root, ctx, h('form.first', { novalidate: true, onsubmit: (e) => { e.preventDefault(); busy(go, submit); } },
    h('h1', t('first.heading')), h('p.dim', t('first.sub')),
    f.text('username', { label: t('login.username'), autocomplete: 'username', maxlength: 64 }),
    f.field('password', { label: t('login.password'), hint: t('first.password_hint') }, h('div.with-eye', pass, eye)),
    f.text('edge_ipv4', { label: t('first.ip'), hint: t('first.ip_hint'), tech: true, placeholder: '198.51.100.1' }),
    ips.length > 1 && h('div.presets', h('span', t('server.detected')), ips.map((ip) => h('button.preset', { type: 'button', onclick: () => {
      form.set('edge_ipv4', ip);
      document.getElementById('f-edge_ipv4').value = ip;
    } }, h('span.ltr', ip)))),
    f.text('domain', { label: t('first.domain'), hint: t('first.domain_hint'), tech: true, placeholder: 'example.com', onedit: () => { if (!run.custom) drawNames(); } }),
    names, alert, go));
  if (!form.draft.password) pass.focus();
}

function records(root, ctx) {
  const s = run.saved;
  loginFrame(root, { ...ctx, wide: true }, h('div.first-records',
    h('h1', t('first.records_heading')), h('p.dim', t('first.records_text')),
    recordTable([...panelRecords(s), ...zoneRecords(s)]),
    note('info', h('p', t('first.records_proxy')), h('p', t('server.zone_note'))),
    nameStatus(s, { signal: shown.signal }),
    btn(t('first.open'), { kind: 'primary', full: true, onclick: () => finish(ctx) }),
    h('p.hint', t('first.later'))));
}

function finish(ctx) {
  shown.abort();
  run = null;
  return ctx.onDone();
}
