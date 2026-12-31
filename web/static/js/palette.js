// The command palette: Ctrl/⌘ K, then a few letters of a domain, page or section.
import { h, clamp } from './dom.js';
import { icon } from './icons.js';
import { api } from './api.js';
import { t, latin, getLang } from './i18n.js';
import { dialog } from './ui.js';
import { go, route } from './router.js';
import { DOMAIN_SECTIONS } from './pages/domain.js';
import { SETTINGS_SECTIONS } from './pages/settings.js';

const fold = (v) => latin(v).toLowerCase().replace(/ي/g, 'ی').replace(/ك/g, 'ک');

export function openPalette() {
  if (document.querySelector('dialog.palette')) return;
  const here = route();
  let items = [
    ...(here.name === 'domain' ? DOMAIN_SECTIONS.filter((x) => x.id !== 'records').map((x) => ({ icon: x.icon, text: t('sec.' + x.id), group: t('palette.this_domain'), to: `/domains/${here.params.id}/${x.id}`, words: [x.id] })) : []),
    { icon: 'overview', text: t('nav.overview'), group: t('palette.pages'), to: '/', words: ['overview home'] },
    { icon: 'domains', text: t('nav.domains'), group: t('palette.pages'), to: '/domains', words: ['domains'] },
    { icon: 'plus', text: t('domains.add'), group: t('palette.pages'), to: '/domains/new', words: ['add new'] },
    { icon: 'report', text: t('nav.report'), group: t('palette.pages'), to: '/report', words: ['report csv pdf'] },
    { icon: 'system', text: t('nav.system'), group: t('palette.pages'), to: '/system', words: ['system'] },
    { icon: 'activity', text: t('nav.activity'), group: t('palette.pages'), to: '/activity', words: ['activity audit'] },
    ...SETTINGS_SECTIONS.map((x) => ({ icon: x.icon, text: t('set.' + x.id), group: t('nav.settings'), to: `/settings/${x.id}`, words: [x.id, 'settings'] })),
  ];
  let shown = [], active = 0;
  const list = h('ul.palette-list', { id: 'palette-list', role: 'listbox', 'aria-label': t('palette.open') });
  const input = h('input', {
    type: 'text', role: 'combobox', 'aria-expanded': 'true', 'aria-controls': 'palette-list', 'aria-label': t('palette.open'),
    placeholder: t('palette.hint'), autocomplete: 'off', spellcheck: 'false', autofocus: true,
  });

  const choose = (item, close) => { if (item) { close(); go(item.to); } };
  function draw(close) {
    const q = fold(input.value).trim();
    shown = items.filter((x) => !q || fold([x.text, x.group, ...x.words].join(' ')).includes(q)).slice(0, 40);
    active = clamp(active, 0, Math.max(0, shown.length - 1));
    let group = '';
    list.replaceChildren(...shown.flatMap((x, i) => {
      const row = h('li', {
        role: 'option', id: `palette-${i}`, 'aria-selected': String(i === active), onclick: () => choose(x, close),
        onpointermove: () => { if (active !== i) { active = i; mark(); } },
      }, icon(x.icon), h('span', { class: x.ltr ? 'ltr sans' : '' }, x.text));
      const head = x.group !== group && h('li.palette-group', { role: 'presentation' }, group = x.group);
      return head ? [head, row] : [row];
    }));
    if (!shown.length) list.append(h('li.none', t('palette.none')));
    mark();
  }
  function mark() {
    shown.forEach((_, i) => document.getElementById(`palette-${i}`)?.setAttribute('aria-selected', String(i === active)));
    const row = document.getElementById(`palette-${active}`);
    if (row) { input.setAttribute('aria-activedescendant', row.id); row.scrollIntoView({ block: 'nearest' }); }
  }

  dialog({
    title: t('palette.open'), cls: 'palette',
    body: (close) => {
      input.addEventListener('input', () => { active = 0; draw(close); });
      input.addEventListener('keydown', (e) => {
        if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
          e.preventDefault();
          active = (active + (e.key === 'ArrowDown' ? 1 : -1) + shown.length) % (shown.length || 1);
          mark();
        } else if (e.key === 'Enter') { e.preventDefault(); choose(shown[active], close); }
      });
      draw(close);
      api.domains().then((views) => {
        items = [...items, ...views.map((v) => ({ icon: 'domains', text: v.domain.name, ltr: true, group: t('nav.domains'), to: `/domains/${v.domain.id}`, words: [...v.domain.aliases, v.domain.note] }))];
        draw(close);
      }).catch(() => {});
      return h('div.palette-body', { lang: getLang() }, h('label.palette-field', icon('search'), input), list);
    },
  });
}
