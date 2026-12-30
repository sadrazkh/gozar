import { h } from '../dom.js';
import { icon } from '../icons.js';
import { api } from '../api.js';
import { t, num, duration } from '../i18n.js';
import { btn, iconBtn, card, region, empty, dialog, confirm, toast, busy, errorText } from '../ui.js';
import { Form, fields } from '../form.js';

const TYPES = ['A', 'AAAA', 'CNAME', 'MX', 'TXT', 'SRV', 'CAA', 'NS'];
const SAMPLE = {
  A: '203.0.113.10', AAAA: '2001:db8::10', CNAME: 'target.example.net', MX: 'mail.example.net', TXT: 'v=spf1 include:example.net ~all',
  SRV: '10 5060 sip.example.net', CAA: '0 issue "letsencrypt.org"', NS: 'ns1.example.net',
};
const TTLS = [60, 300, 3600, 14400, 86400];

function editor(d, record, reload) {
  const isNew = !record;
  const form = new Form(record ?? { id: 0, domain_id: d.id, name: '', type: 'A', content: '', ttl: 300, priority: 10, proxied: false });
  return dialog({
    title: t(isNew ? 'rec.add' : 'rec.edit'),
    body: (close) => {
      const f = fields(form);
      const box = h('form.dialog-body', { novalidate: true });
      const go = h('button.btn.primary', { type: 'submit' }, h('span', t(isNew ? 'rec.add_go' : 'save.save')));
      const fail = h('p.field-error', { role: 'alert' });
      const draw = () => {
        const r = form.draft;
        const web = r.type === 'A' || r.type === 'AAAA';
        const ttls = TTLS.includes(r.ttl) ? TTLS : [...TTLS, r.ttl].sort((a, b) => a - b);
        box.replaceChildren(
          h('div.pair.record-pair', f.select('type', { label: t('rec.type'), onedit: draw, options: TYPES.map((x) => ({ value: x, label: x })) }),
            f.text('name', { label: t('rec.name'), hint: t('rec.name_hint', { name: d.view.domain.name }), tech: true, placeholder: '@' })),
          f.text('content', { label: t('rec.content_' + r.type), hint: ['SRV', 'CAA', 'TXT'].includes(r.type) ? t('rec.hint_' + r.type) : null, tech: r.type !== 'TXT', placeholder: SAMPLE[r.type], lines: r.type === 'TXT' ? 3 : 0 }),
          h('div.pair', f.select('ttl', { label: t('rec.ttl'), options: ttls.map((x) => ({ value: x, label: duration(x) })) }),
            (r.type === 'MX' || r.type === 'SRV') && f.number('priority', { label: t('rec.priority'), hint: t('rec.priority_hint'), zero: num(0) })),
          web ? f.toggle('proxied', { label: t('rec.proxied'), hint: t(r.proxied ? 'rec.proxied_on' : 'rec.proxied_off'), onedit: draw }) : '',
          fail,
          h('div.dialog-foot', h('button.btn.plain', { type: 'button', onclick: () => close() }, t('common.cancel')), go));
      };
      draw();
      box.addEventListener('submit', (e) => {
        e.preventDefault();
        busy(go, async () => {
          fail.textContent = '';
          const r = { ...form.draft, name: form.draft.name || '@' };
          if (!['MX', 'SRV'].includes(r.type)) r.priority = 0;
          if (!['A', 'AAAA'].includes(r.type)) r.proxied = false;
          try {
            await (isNew ? api.createRecord(d.id, r) : api.updateRecord(d.id, r));
            close();
            toast(t(isNew ? 'rec.added' : 'save.done'));
            reload();
          } catch (err) {
            if (err.code === 'unauthorized') return;
            if (err.code === 'conflict') form.fail('name', 'record_conflict');
            else if (err.code === 'validation') form.fail(err.field, err.reason);
            if (!form.paint(true)) fail.textContent = errorText(err);
          }
        });
      });
      return box;
    },
  });
}

export function recordsSection(d) {
  const zone = d.view.domain.name;
  const row = (r, managed) => h('tr',
    h('td', h('span.ltr.strong', r.type)),
    h('td.rec-name', h('span.ltr.break', r.name === '@' ? zone : [r.name, h('span.dimmer', '.' + zone)])),
    h('td.rec-value', h('span.ltr.break', r.type === 'MX' || r.type === 'SRV' ? `${r.priority} ${r.content}` : r.content)),
    h('td', r.type === 'A' || r.type === 'AAAA' ? (managed || r.proxied ? h('span.via.edge', t('rec.via_rules')) : h('span.via', t('rec.via_dns'))) : h('span.via', t('rec.via_dns'))),
    h('td.num.nowrap', duration(r.ttl)),
    h('td.end', managed ? h('span.row-actions', { title: t('rec.managed_text') }, icon('lock', { size: 16, label: t('rec.managed_text') }))
      : h('span.row-actions', iconBtn('edit', t('rec.edit_one', { type: r.type, name: r.name }), { size: 16, onclick: () => { editor(d, r, list.load); } }),
        iconBtn('trash', t('rec.delete_one', { type: r.type, name: r.name }), { size: 16, onclick: () => { remove(r); } }))));

  const remove = async (r) => {
    const ok = await confirm({
      title: t('rec.delete_title', { type: r.type, name: r.name === '@' ? zone : `${r.name}.${zone}` }), text: t(['MX', 'NS'].includes(r.type) ? 'rec.delete_text_' + r.type : 'rec.delete_text', { ttl: duration(r.ttl) }, { raw: true }), action: t('rec.delete_go'),
      run: () => api.deleteRecord(d.id, r.id),
    });
    if (ok) { toast(t('rec.deleted')); list.load(); }
  };

  const list = region((sig) => api.records(d.id, sig), ({ records, managed }) => [
    h('div.table-scroll', h('table.table.records.zone', h('thead', h('tr', ['type', 'name', 'value', 'via', 'ttl'].map((k) => h('th', { scope: 'col' }, t('rec.' + k))), h('th', h('span.sr-only', t('common.actions'))))),
      h('tbody', managed.map((r) => row(r, true)), records.map((r) => row(r, false))))),
    !records.length && empty({ icon: 'dns', title: t('rec.empty'), text: t('rec.empty_text') }),
  ], { signal: d.sectionSignal });
  list.load();
  d.refresh = () => {};
  return card({
    title: t('sec.records'), hint: t('rec.hint'), actions: btn(t('rec.add'), { kind: 'primary', small: true, icon: 'plus', onclick: () => { editor(d, null, list.load); } }),
  }, list.el);
}
