// Building blocks shared by every page.
import { h, swap, uid } from './dom.js';
import { icon } from './icons.js';
import { t, has, percent } from './i18n.js';
import { ApiError } from './api.js';

// ---- buttons

/** kind: primary | plain | ghost | danger. With href it is a link. */
export function btn(label, { kind = 'plain', icon: ic, flip, href, onclick, type = 'button', id, small, full, disabled, title } = {}) {
  const inner = [ic && icon(ic, { size: 16, flip }), h('span', label)];
  const cls = `btn ${kind}${small ? ' small-btn' : ''}${full ? ' full' : ''}`;
  if (href) return h('a', { class: cls, href, id, title }, inner);
  const el = h('button', { class: cls, type, id, disabled, title }, inner);
  if (onclick) el.addEventListener('click', () => busy(el, onclick));
  return el;
}

export function iconBtn(ic, label, { onclick, href, flip, id, kind = 'ghost', pressed, disabled, size = 18 } = {}) {
  const attrs = { class: `btn icon-btn ${kind}`, 'aria-label': label, title: label, id };
  if (href) return h('a', { ...attrs, href }, icon(ic, { size, flip }));
  const el = h('button', { ...attrs, type: 'button', disabled, 'aria-pressed': pressed == null ? null : String(pressed) }, icon(ic, { size, flip }));
  if (onclick) el.addEventListener('click', () => busy(el, onclick));
  return el;
}

/** Runs fn and shows the button as working until its promise settles. */
export async function busy(el, fn) {
  if (el.getAttribute('aria-busy') === 'true') return;
  const p = fn();
  if (!(p instanceof Promise)) return;
  const slow = setTimeout(() => el.classList.add('is-busy'), 120);
  el.setAttribute('aria-busy', 'true');
  try { await p; } catch (err) { report(err); } finally {
    clearTimeout(slow);
    el.classList.remove('is-busy');
    el.removeAttribute('aria-busy');
  }
}

// ---- errors

/** The message for a rejected field: the most specific translation there is. */
export function reasonText(field, reason) {
  return [`bad.${field}.${reason}`, `bad.${reason}`].filter(has).map((k) => t(k))[0] ?? t('bad.invalid');
}

/** The translation of a code the server uses, or the code itself when this version does not know it. */
export const codeText = (prefix, code) => has(prefix + code) ? t(prefix + code) : code;

export function errorText(err) {
  if (!(err instanceof ApiError)) return t('err.internal');
  if (err.code === 'validation') return reasonText(err.field, err.reason);
  return has('err.' + err.code) ? t('err.' + err.code) : t('err.internal');
}

/** Last resort for errors no field can show. Expired sessions show the login page instead. */
export function report(err) {
  if (err?.name === 'AbortError' || err?.code === 'unauthorized') return;
  if (!(err instanceof ApiError)) console.error(err);
  toast(errorText(err), { kind: 'bad' });
}

// ---- toasts

export function toast(text, { kind = 'ok', action } = {}) {
  const box = document.getElementById('toasts');
  const close = () => { el.classList.add('leaving'); setTimeout(() => el.remove(), 160); };
  const el = h('div.toast', { class: kind }, icon(kind, { size: 18 }), h('p', text),
    action && h('button.link', { type: 'button', onclick: () => { close(); action.run(); } }, action.label),
    iconBtn('close', t('common.close'), { onclick: close, size: 14 }));
  box.append(el);
  while (box.children.length > 3) box.firstChild.remove();
  let timer = setTimeout(close, kind === 'bad' ? 9000 : 5000);
  el.addEventListener('pointerenter', () => clearTimeout(timer));
  el.addEventListener('pointerleave', () => { timer = setTimeout(close, 2500); });
}

// ---- dialogs. The native element traps focus, closes on Esc and gives focus back.

/** body(close) returns the content. Resolves with what close was called with. */
export function dialog({ title, body, wide, cls = '' }) {
  return new Promise((resolve) => {
    const id = uid('dlg');
    let result;
    const close = (v) => { result = v; el.close(); };
    const el = h('dialog.dialog', { class: `${wide ? 'wide' : ''} ${cls}`, 'aria-labelledby': id },
      h('div.dialog-head', h('h2', { id }, title), iconBtn('close', t('common.close'), { onclick: () => close() })),
      body(close));
    el.addEventListener('close', () => { el.remove(); resolve(result); });
    // Only a press that starts on the backdrop closes: dragging a selection out of a field must not.
    el.addEventListener('pointerdown', (e) => { if (e.target === el) close(); });
    document.body.append(el);
    el.showModal();
  });
}

/** Asks before something that cannot be undone. typed: text to type first. */
export function confirm({ title, text, action, kind = 'danger', typed, run }) {
  return dialog({
    title,
    body: (close) => {
      const go = h('button.btn', { class: kind === 'danger' ? 'danger solid' : 'primary', type: 'submit', disabled: !!typed }, h('span', action));
      const fail = h('p.field-error', { role: 'alert' });
      const input = typed && h('input.input.ltr', {
        type: 'text', autocomplete: 'off', spellcheck: 'false', autocapitalize: 'off', 'aria-label': t('confirm.type_label'),
        oninput: (e) => { go.disabled = e.target.value.trim().toLowerCase() !== typed; },
      });
      const submit = async () => {
        fail.textContent = '';
        try { if (run) await run(); close(true); } catch (err) {
          if (err.code === 'unauthorized') close(false);
          else fail.textContent = errorText(err);
        }
      };
      return h('form.dialog-body', { method: 'dialog', onsubmit: (e) => { e.preventDefault(); busy(go, submit); } },
        [].concat(text).map((x) => typeof x === 'string' ? h('p', x) : x),
        typed && h('label.typed', h('span', t('confirm.type'), ' ', h('b.ltr', typed)), input),
        fail,
        h('div.dialog-foot', h('button.btn.plain', { type: 'button', autofocus: !typed, onclick: () => close(false) }, t('common.cancel')), go));
    },
  });
}

// ---- sections with their own address

/** After another section was opened: its tab in view, and its start when the page was scrolled down. */
export function showSection(nav) {
  nav.querySelector('[aria-current]')?.scrollIntoView({ block: 'nearest', inline: 'center' });
  const start = nav.parentElement.getBoundingClientRect().top + scrollY - 24;
  if (scrollY > start) scrollTo(0, start);
}

// ---- copying

/** Hands the browser a file to save. */
export function saveFile(name, blob) {
  const url = URL.createObjectURL(blob);
  h('a', { href: url, download: name }).click();
  setTimeout(() => URL.revokeObjectURL(url), 60000);
}

export async function copyText(text) {
  try {
    await navigator.clipboard.writeText(text);
  } catch {
    // Panels reached over plain http have no clipboard API.
    const area = h('textarea', { style: { position: 'fixed', opacity: 0 }, 'aria-hidden': 'true' });
    area.value = text;
    (document.querySelector('dialog[open]') ?? document.body).append(area);
    area.select();
    const ok = document.execCommand('copy');
    area.remove();
    if (!ok) { toast(t('copy.failed'), { kind: 'bad' }); return false; }
  }
  return true;
}

/** An icon-only copy button that confirms in place. */
export function copyBtn(value, what) {
  const el = iconBtn('copy', t('copy.what', { what }), { size: 16 });
  el.classList.add('copy');
  el.addEventListener('click', async () => {
    if (!await copyText(value)) return;
    el.replaceChildren(icon('check', { size: 16 }));
    el.classList.add('done');
    announce(t('copy.done'));
    setTimeout(() => { el.replaceChildren(icon('copy', { size: 16 })); el.classList.remove('done'); }, 1600);
  });
  return el;
}

/** A technical value with its copy button. */
export const code = (value, what = value) => h('span.code', h('span.ltr.break', value), copyBtn(value, what));

/** Tells screen readers something without moving focus. */
export function announce(text) {
  const el = document.getElementById('announcer');
  el.textContent = '';
  requestAnimationFrame(() => { el.textContent = text; });
}

// ---- states: always a shape and a word, never colour alone

const STATE_ICON = {
  active: 'ok', disabled: 'off', over_quota: 'bad', expired: 'bad', throttled: 'warn',
};
const DNS_ICON = { ok: 'ok', partial: 'warn', wrong: 'bad', error: 'bad', unknown: 'wait' };
const CERT_ICON = { valid: 'ok', custom: 'ok', issuing: 'wait', waiting_dns: 'wait', failed: 'bad', off: 'off', none: 'off' };

export const tag = (ic, text, title) => h('span.tag', { class: ic, title }, icon(ic, { size: 16 }), h('span', text));
export const stateTag = (state) => tag(STATE_ICON[state] ?? 'info', t('state.' + state));
export const dnsTag = (state) => tag(DNS_ICON[state] ?? 'wait', t('dns.state.' + state));
export const certTag = (state) => tag(CERT_ICON[state] ?? 'off', t('cert.state.' + state));

/** The worst certificate state among a domain's hosts. */
export function certSummary(certs) {
  const order = ['failed', 'waiting_dns', 'issuing', 'none', 'valid', 'custom', 'off'];
  return order.find((x) => certs.some((c) => c.state === x)) ?? 'none';
}

/** Fill level against a limit. warn: percent at which it starts to matter. */
export function meter(value, { label, warn = 80, big } = {}) {
  const level = value >= 100 ? 'over' : value >= warn ? 'near' : 'fine';
  return h('div.meter', {
    class: `${level}${big ? ' big' : ''}`, role: 'meter', 'aria-label': label, 'aria-valuemin': 0, 'aria-valuemax': 100,
    'aria-valuenow': Math.min(100, Math.round(value)), 'aria-valuetext': percent(value),
  }, h('i', { style: { 'inline-size': `${Math.min(100, value)}%` } }));
}

// ---- choosing

/** A row of exclusive options. options: [{value, label}] */
export function seg({ label, options, value, onchange, id = uid('seg'), small }) {
  return h('div.seg', { role: 'radiogroup', 'aria-label': label, class: small ? 'small-seg' : '' }, options.map((o) => h('label',
    h('input', { type: 'radio', name: id, id: `${id}-${o.value}`, value: o.value, checked: o.value === value, disabled: o.disabled, onchange: () => onchange(o.value) }),
    h('span', o.label))));
}

/** Exclusive options that need a sentence each. */
export function choices({ label, options, value, onchange, id = uid('choice'), cols }) {
  return h('div.choices', { role: 'radiogroup', 'aria-label': label, class: cols ? 'cols' : '' }, options.map((o) => {
    const hint = `${id}-${o.value}-hint`;
    return h('label.choice', { class: o.disabled ? 'is-disabled' : '' },
      h('input', {
        type: 'radio', name: id, id: `${id}-${o.value}`, value: o.value, checked: o.value === value, disabled: o.disabled,
        'aria-describedby': hint, onchange: () => onchange(o.value),
      }),
      h('span.choice-main', h('span.choice-title', o.title, o.badge && h('span.pick', o.badge)), h('span.choice-text', { id: hint }, o.text), o.extra));
  }));
}

export function toggle({ label, checked, onchange, id = uid('sw'), hint, disabled, hideLabel }) {
  const input = h('input', { type: 'checkbox', role: 'switch', id, checked, disabled, 'aria-label': hideLabel ? label : null, 'aria-describedby': hint ? `${id}-hint` : null });
  if (onchange) input.addEventListener('change', async () => { try { await onchange(input.checked, input); } catch (err) { report(err); } });
  return h('label.switch', { class: hideLabel ? 'bare' : '' }, input, h('i'),
    !hideLabel && h('span', h('span.switch-label', label), hint && h('span.hint', { id: `${id}-hint` }, hint)));
}

export function select({ id = uid('sel'), label, options, value, onchange, cls = '' }) {
  return h('span.select', { class: cls }, h('select', { id, 'aria-label': label, value, onchange: (e) => onchange(e.target.value) },
    options.map((o) => h('option', { value: o.value }, o.label))), icon('down', { size: 14 }));
}

// ---- layout pieces

export function card({ title, hint, actions, cls = '', id, level = 2 } = {}, ...body) {
  const head = (title || actions) && h('div.card-head',
    h('div', title && h('h' + level, title), hint && h('p.hint', hint)), actions && h('div.card-actions', actions));
  return h('section.card', { class: cls, id }, head, body);
}

export const note = (kind, ...body) => h('div.note', { class: kind }, icon(kind === 'plain' ? 'info' : kind), h('div', body));

export const rows = (...items) => h('dl.rows', items.filter(Boolean).map(([k, ...v]) => h('div', h('dt', k), h('dd', v))));

export function empty({ icon: ic, title, text, action }) {
  return h('div.empty', icon(ic, { size: 28 }), h('h3', title), text && h('p', text), action);
}

export function failed(err, retry) {
  const offline = err?.code === 'offline';
  return h('div.empty', { role: 'alert' }, icon(offline ? 'warn' : 'bad', { size: 28 }),
    h('h3', offline ? t('err.offline_title') : t('err.load_title')), h('p', errorText(err)),
    btn(t('common.retry'), { icon: 'refresh', onclick: retry }));
}

export const bone = (width = '100%', height = '14px') => h('span.bone', { style: { 'inline-size': width, 'block-size': height } });
export const skeleton = (lines = 4) => h('div.skeleton', { 'aria-hidden': 'true' },
  Array.from({ length: lines }, (_, i) => bone(`${[92, 74, 84, 58, 68][i % 5]}%`)));

/**
 * A region that loads itself: skeleton, then content, or an error with a
 * retry. Reloading keeps the old content, dimmed. render(data, signal) gets a
 * signal that aborts when its content is replaced. Returns the element and
 * load().
 */
export function region(fetcher, render, { signal, bones = () => skeleton(), cls = '' } = {}) {
  const el = h('div.region', { class: cls });
  let shown = false;
  let turn = 0;
  let content = new AbortController();
  signal?.addEventListener('abort', () => content.abort());
  const load = async () => {
    const mine = ++turn;
    if (shown) el.classList.add('is-stale');
    else { el.replaceChildren(bones()); el.setAttribute('aria-busy', 'true'); }
    try {
      const data = await fetcher(signal);
      if (mine !== turn || signal?.aborted) return;
      content.abort();
      content = new AbortController();
      swap(el, render(data, content.signal));
      shown = true;
    } catch (err) {
      if (err.name === 'AbortError' || mine !== turn) return;
      if (err.code === 'unauthorized') return;
      if (shown) report(err);
      else el.replaceChildren(failed(err, load));
    } finally {
      if (mine === turn) { el.classList.remove('is-stale'); el.removeAttribute('aria-busy'); }
    }
  };
  return { el, load };
}

