import { h, s } from '../dom.js';
import { icon, logo } from '../icons.js';
import { api } from '../api.js';
import { t, tn, brand, clockSec } from '../i18n.js';
import { busy, errorText, iconBtn, note } from '../ui.js';

/** A quiet still of the product: two roads, one through the gate. */
function picture() {
  const road = (cls, d) => s('path', { class: cls, d });
  return s('svg.login-art', { viewBox: '0 0 520 640', preserveAspectRatio: 'xMidYMid slice', 'aria-hidden': 'true' },
    road('band edge', 'M0 120C150 120 150 262 290 262H520V330H290C150 330 150 196 0 196z'),
    road('band edge', 'M0 210C150 210 160 334 290 334H520V358H290C160 358 150 244 0 244z'),
    road('band direct', 'M0 300C160 300 170 486 330 486H520V530H330C160 530 150 352 0 352z'),
    road('band direct', 'M0 380C160 380 170 532 330 532H520V566H330C160 566 150 418 0 418z'),
    road('gate-floor', 'M236 398V244C236 200 272 190 300 140C328 190 364 200 364 244V398z'),
    s('rect.gate-lane', { x: 236, y: 262, width: 128, height: 96 }),
    road('gate', 'M236 398V244C236 200 272 190 300 140C328 190 364 200 364 244V398'),
    road('gate', 'M214 398H386'),
    road('drift edge', 'M0 158C150 158 150 296 290 296H520'),
    road('drift direct', 'M0 326C160 326 170 508 330 508H520'));
}

/** What everybody sees who is not logged in. */
export function loginFrame(root, { tools, foot, wide }, ...main) {
  root.replaceChildren(h('div.login', { class: wide ? 'wide' : '' },
    h('div.login-side',
      h('header', h('span.brand', logo(32), h('span', brand())), h('div', tools)),
      h('main', main),
      foot && h('footer.dimmer.small', foot)),
    h('div.login-pic', picture(), h('ul.login-key',
      h('li.edge', h('b', t('login.edge')), h('span', t('login.edge_text'))),
      h('li.direct', h('b', t('login.direct')), h('span', t('login.direct_text')))))));
}

let lockedUntil = 0; // survives a language switch

export function loginPage(root, { tools, onDone, notice }) {
  const alert = h('p.form-alert', { role: 'alert', hidden: true });
  const user = h('input.input.ltr.sans', { id: 'login-user', name: 'username', type: 'text', autocomplete: 'username', autocapitalize: 'off', spellcheck: 'false', required: true, dir: 'ltr' });
  const pass = h('input.input.ltr.sans', { id: 'login-pass', name: 'password', type: 'password', autocomplete: 'current-password', required: true, dir: 'ltr' });
  const eye = iconBtn('eye', t('login.show'), { pressed: false, onclick: () => {
    const show = pass.type === 'password';
    pass.type = show ? 'text' : 'password';
    eye.setAttribute('aria-pressed', String(show));
  } });
  const go = h('button.btn.primary.full', { type: 'submit' }, h('span', t('login.submit')));
  const say = (text) => { alert.hidden = !text; alert.replaceChildren(...(text ? [icon('bad'), h('span', text)] : [])); };

  let timer = 0;
  function countdown() {
    clearTimeout(timer);
    if (!root.contains(go)) return;
    const left = Math.ceil(lockedUntil - Date.now() / 1000);
    go.disabled = left > 0;
    if (left <= 0) { if (lockedUntil) { lockedUntil = 0; say(''); } return; }
    say(left > 90 ? t('login.locked_until', { time: clockSec(lockedUntil) }) : t('login.locked', { n: left }));
    timer = setTimeout(countdown, 1000);
  }

  async function submit() {
    say('');
    if (!user.value.trim() || !pass.value) {
      say(t('login.empty'));
      (user.value.trim() ? pass : user).focus();
      return;
    }
    try {
      await api.login(user.value.trim(), pass.value);
      await onDone();
    } catch (err) {
      if (err.code === 'too_many_attempts') { lockedUntil = Date.now() / 1000 + (err.retryAfter || 60); countdown(); return; }
      say(errorText(err));
      if (err.code === 'bad_credentials') { pass.value = ''; pass.focus(); }
    }
  }

  loginFrame(root, { tools, foot: tn('login.foot', { cmd: h('code.ltr', 'sudo gozar admin') }) }, h('form', { novalidate: true, onsubmit: (e) => { e.preventDefault(); if (!go.disabled) busy(go, submit); } },
    h('h1', t('login.heading')), h('p.dim', t('login.sub')),
    notice && note('info', h('p', notice)),
    alert,
    h('div.field', h('label.label', { for: 'login-user' }, t('login.username')), user),
    h('div.field', h('label.label', { for: 'login-pass' }, t('login.password')), h('div.with-eye', pass, eye)),
    go));
  if (lockedUntil) countdown();
  else user.focus();
}
