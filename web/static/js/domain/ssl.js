import { h } from '../dom.js';
import { icon } from '../icons.js';
import { api } from '../api.js';
import { t, date, relative } from '../i18n.js';
import { btn, card, certTag, confirm, note, toast } from '../ui.js';
import { plainForm } from '../form.js';

function hostList(view) {
  return h('ul.hosts', view.certs.map((c) => h('li',
    h('span.ltr.break', c.host), certTag(c.state),
    h('span.found', c.state === 'valid' || c.state === 'custom' ? t('cert.until', { date: date(c.not_after), issuer: c.issuer }, { raw: true }) : h('span.dimmer', t('cert.help_' + c.state)),
      c.last_error && h('span.cert-error', h('span.dimmer', t('cert.said')), ' ', h('span.ltr.break', c.last_error))))));
}

/** Reads a chosen file into a textarea; the file never leaves the browser on its own. */
function fileInto(id) {
  const input = h('input.sr-only', { type: 'file', accept: '.pem,.crt,.cer,.key,.txt', tabindex: -1, 'aria-hidden': 'true', onchange: async () => {
    const [file] = input.files;
    if (!file) return;
    const area = document.getElementById(id);
    area.value = await file.text();
    area.dispatchEvent(new Event('input'));
  } });
  return h('span', input, btn(t('cert.file'), { small: true, icon: 'upload', onclick: () => input.click() }));
}

export function sslSection(d) {
  const { form, f, view } = d;
  const custom = view.domain.tls_mode === 'custom';
  const off = form.draft.tls_mode === 'off';
  const failing = view.certs.some((c) => c.state === 'failed');
  const upload = plainForm({
    action: t(custom ? 'cert.replace' : 'cert.upload'), kind: 'plain',
    inputs: [
      { name: 'cert_pem', label: t('cert.pem'), hint: t('cert.pem_hint'), tech: true, lines: 4, placeholder: '-----BEGIN CERTIFICATE-----' },
      { name: 'key_pem', label: t('cert.key'), hint: t('cert.key_hint'), tech: true, lines: 4, placeholder: '-----BEGIN PRIVATE KEY-----' },
    ],
    submit: async (v) => { d.onview(await api.putCert(d.id, v.cert_pem + '\n', v.key_pem + '\n')); toast(t('cert.uploaded')); },
  });
  const [certField, keyField] = upload.querySelectorAll('.field');
  certField.querySelector('.label').after(fileInto('f-cert_pem'));
  keyField.querySelector('.label').after(fileInto('f-key_pem'));
  const remove = () => confirm({
    title: t('cert.remove_title'), text: t('cert.remove_text'), action: t('cert.remove'),
    run: async () => { d.onview(await api.deleteCert(d.id)); toast(t('cert.removed')); },
  });
  return [
    card({ title: t('cert.title'), hint: { auto: t('cert.hint'), custom: t('cert.custom_text') }[view.domain.tls_mode], actions: !off && !custom && btn(t('cert.retry'), { small: true, icon: 'refresh', onclick: async () => d.onview(await api.check(d.id)) }) },
      failing && note('bad', h('p', t('cert.failing'))),
      hostList(view)),
    card({ title: t('cert.mode') },
      f.choices('tls_mode', {
        label: t('cert.mode'), bare: true, onedit: d.redraw,
        options: [{ value: 'auto', title: t('cert.auto'), text: t('cert.auto_text') },
          { value: 'custom', title: t('cert.custom'), text: t(custom ? 'cert.custom_text' : 'cert.custom_need'), disabled: !custom },
          { value: 'off', title: t('cert.off'), text: t('cert.off_text') }],
      }),
      !off && f.toggle('force_https', { label: t('f.force_https'), hint: t('f.force_https_hint') })),
    card({ title: t('cert.own'), hint: t('cert.own_hint') },
      custom && h('div.own-cert', icon('key'), h('p', t('cert.own_until', { date: date(view.cert_not_after), when: relative(view.cert_not_after) }, { raw: true })), btn(t('cert.remove'), { kind: 'danger', small: true, onclick: remove })),
      upload),
  ];
}
