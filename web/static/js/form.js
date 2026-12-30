// Editing a copy of a server object: draft, unsaved-changes state, and errors
// shown next to the field the server named.
import { h, clone, same, get, set, uid } from './dom.js';
import { t, latin, parseNum, plain, byteSize } from './i18n.js';
import { reasonText, seg, choices, toggle, select, btn, busy } from './ui.js';

export class Form extends EventTarget {
  constructor(value) {
    super();
    this.reset(value);
  }
  /** Starts over from value, or from what was last saved. */
  reset(value = this.base) {
    this.base = clone(value);
    this.draft = clone(value);
    this.errors = {};
    this.dispatchEvent(new Event('change'));
  }
  get dirty() { return !same(this.base, this.draft); }
  get(path) { return get(this.draft, path); }
  set(path, value) {
    set(this.draft, path, value);
    if (this.errors[path]) { delete this.errors[path]; this.paint(); }
    this.dispatchEvent(new Event('change'));
  }
  /** Takes over a newer server version, keeping whatever was edited here. */
  merge(value) {
    for (const k of Object.keys(value)) {
      if (same(this.base[k], this.draft[k])) this.draft[k] = clone(value[k]);
      this.base[k] = clone(value[k]);
    }
    this.dispatchEvent(new Event('change'));
  }
  /** Top-level keys that differ from what is saved. */
  edited() { return Object.keys(this.draft).filter((k) => !same(this.base[k], this.draft[k])); }
  fail(field, reason) {
    this.errors = { [field]: reason };
    this.paint();
  }
  /** Shows the errors on whatever fields are on the page and focuses the first. */
  paint(focus = false) {
    let first;
    for (const el of document.querySelectorAll('[data-field]')) {
      const reason = this.errors[el.dataset.field];
      const slot = el.querySelector(':scope > .field-error');
      slot.textContent = reason ? reasonText(el.dataset.field, reason) : '';
      el.classList.toggle('has-error', !!reason);
      const control = el.querySelector('input, select, textarea, button');
      if (!control) continue;
      if (reason) { control.setAttribute('aria-invalid', 'true'); first ??= control; } else control.removeAttribute('aria-invalid');
    }
    if (focus && first) { first.scrollIntoView({ block: 'center' }); first.focus({ preventScroll: true }); }
    return !!first;
  }
}

/** Inputs bound to a Form. */
export function fields(form) {
  const idOf = (path) => 'f-' + path.replace(/\W/g, '-');

  /** Label, control, hint and error of one field. bare: the card's title already says the label. */
  function field(path, { label, hint, group, bare, cls = '' }, control) {
    const id = idOf(path);
    const reason = form.errors[path];
    return h(group ? 'fieldset.field' : 'div.field', { 'data-field': path, class: `${cls}${reason ? ' has-error' : ''}` },
      label && (group ? h('legend', { class: bare ? 'sr-only' : 'label' }, label) : h('label.label', { for: id }, label)),
      control,
      hint && h('p.hint', { id: id + '-hint' }, hint),
      h('p.field-error', { id: id + '-error', role: 'alert' }, reason ? reasonText(path, reason) : ''));
  }

  const describe = (path) => `${idOf(path)}-hint ${idOf(path)}-error`;

  /** tech: a hostname, address or key: left to right, digits made Latin. */
  function text(path, { tech, placeholder, type = 'text', lines, autocomplete = 'off', maxlength, onedit, ...rest }) {
    const attrs = {
      id: idOf(path), class: `input${tech ? ' ltr' : ''}`, placeholder, autocomplete, maxlength,
      spellcheck: tech ? 'false' : null, autocapitalize: tech ? 'off' : null, dir: tech ? 'ltr' : 'auto', 'aria-describedby': describe(path),
      oninput: (e) => { form.set(path, tech ? latin(e.target.value).trim() : e.target.value); onedit?.(); },
    };
    const el = lines ? h('textarea', { ...attrs, rows: lines }) : h('input', { ...attrs, type });
    el.value = form.get(path) ?? '';
    if (tech && !lines) el.addEventListener('blur', () => { el.value = form.get(path); });
    return field(path, rest, el);
  }

  /** One entry per line. */
  function list(path, { placeholder, lines = 3, onedit, ...rest }) {
    const el = h('textarea.input.ltr', {
      id: idOf(path), rows: lines, placeholder, dir: 'ltr', spellcheck: 'false', autocapitalize: 'off', 'aria-describedby': describe(path),
      oninput: () => { form.set(path, latin(el.value).split(/[\s,،؛;]+/).filter(Boolean)); onedit?.(); },
    });
    el.value = form.get(path).join('\n');
    return field(path, rest, el);
  }

  /** A typed number stays invalid text until it parses, and is never silently dropped. */
  function numberInput({ id, value, onvalue, zero = '', blank = 0, path, placeholder }) {
    const show = (v) => v > 0 ? plain(v) : zero;
    const el = h('input.input.num', {
      id, type: 'text', inputmode: 'decimal', autocomplete: 'off', placeholder, 'aria-describedby': path && describe(path),
      oninput: () => {
        const v = el.value.trim() === '' ? blank : parseNum(el.value);
        el.toggleAttribute('aria-invalid', Number.isNaN(v));
        onvalue(Number.isNaN(v) ? -1 : v); // the server refuses negatives with the right message
      },
      onblur: () => { const v = parseNum(el.value); if (!Number.isNaN(v)) el.value = show(v); },
    });
    el.value = show(value);
    return el;
  }

  function number(path, { suffix, placeholder, onedit, zero, blank, ...rest }) {
    const el = numberInput({ id: idOf(path), value: form.get(path), path, placeholder, zero, blank, onvalue: (v) => { form.set(path, Math.round(v)); onedit?.(); } });
    return field(path, rest, suffix ? h('div.with-unit', el, h('span.unit', suffix)) : el);
  }

  /** A number whose unit can be chosen; units: [{value, label, size}], small to large. blank: the value of an empty field. */
  function amount(path, { units, placeholder, onedit, start, blank, ...rest }) {
    const current = form.get(path);
    // The largest unit that shows the saved value with at most two decimals.
    const neat = (v) => v >= 1 && Math.abs(v * 100 - Math.round(v * 100)) < 1e-6;
    let unit = units.findLast((u) => neat(current / u.size)) ?? units[0];
    if (current <= 0 && start) unit = units.find((u) => u.value === start);
    const input = numberInput({
      id: idOf(path), value: current / unit.size, path, placeholder, blank,
      onvalue: (v) => { form.set(path, v < 0 ? -1 : Math.round(v * unit.size)); onedit?.(); },
    });
    const pick = select({
      id: idOf(path) + '-unit', label: t('form.unit'), options: units, value: unit.value,
      onchange: (v) => { unit = units.find((u) => u.value === v); input.dispatchEvent(new Event('input')); },
    });
    return field(path, rest, h('div.with-unit', input, pick));
  }

  return {
    field, text, list, number, amount,
    toggle: (path, { onedit, ...rest }) => field(path, {}, toggle({ ...rest, id: idOf(path), checked: form.get(path), onchange: (v) => { form.set(path, v); onedit?.(); } })),
    choices: (path, { label, options, onedit, cols, hint, bare }) => field(path, { label, hint, bare, group: true }, choices({ label, options, cols, id: idOf(path), value: form.get(path), onchange: (v) => { form.set(path, v); onedit?.(); } })),
    seg: (path, { label, options, onedit, hint }) => field(path, { label, hint, group: true }, seg({ label, options, id: idOf(path), value: form.get(path), onchange: (v) => { form.set(path, v); onedit?.(); } })),
    select: (path, { label, options, onedit, hint, cls }) => field(path, { label, hint, cls }, select({ options, id: idOf(path), value: form.get(path), onchange: (v) => { form.set(path, typeof form.get(path) === 'number' ? Number(v) : v); onedit?.(); } })),
  };
}

export const byteUnits = (...codes) => codes.map((c) => ({ value: c, label: t('unit.' + c), size: byteSize(c) }));
export const speedUnits = () => [{ value: 'kbps', label: t('unit.kbps'), size: 1 }, { value: 'mbps', label: t('unit.mbps'), size: 1000 }];

/** The bar that appears while a form has unsaved changes. */
export function saveBar(form, save, { signal, onDiscard }) {
  const go = btn(t('save.save'), { kind: 'primary', onclick: save, id: 'save-changes' });
  const el = h('div.save-bar', { role: 'region', 'aria-label': t('save.unsaved'), hidden: !form.dirty },
    h('p', h('i.dot'), t('save.unsaved')),
    h('div', btn(t('save.discard'), { kind: 'ghost', onclick: () => { form.reset(); onDiscard(); } }), go));
  form.addEventListener('change', () => { el.hidden = !form.dirty; }, { signal });
  document.addEventListener('keydown', (e) => {
    if ((e.ctrlKey || e.metaKey) && e.code === 'KeyS' && form.dirty) { e.preventDefault(); busy(go, save); }
  }, { signal });
  addEventListener('beforeunload', (e) => { if (form.dirty) e.preventDefault(); }, { signal });
  return el;
}

/** A form outside the draft system, e.g. the password. Collects values by name. */
export function plainForm({ inputs, submit, action, kind = 'primary', cls = '' }) {
  const form = new Form(Object.fromEntries(inputs.map((i) => [i.name, i.value ?? ''])));
  const f = fields(form);
  const go = h('button.btn', { class: kind, type: 'submit', id: uid('go') }, h('span', action));
  return h('form.plain-form', {
    class: cls, novalidate: true,
    onsubmit: (e) => {
      e.preventDefault();
      busy(go, async () => {
        try { await submit(form.draft); form.reset(); e.target.reset(); } catch (err) {
          if (err.code !== 'validation') throw err;
          form.fail(err.field, err.reason);
          form.paint(true);
        }
      });
    },
  }, inputs.map(({ name, ...i }) => f.text(name, i)), h('div', go));
}
