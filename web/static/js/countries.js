// Countries: the ISO 3166-1 list, search in both languages, and the picker.
import { h, swap, uid } from './dom.js';
import { icon } from './icons.js';
import { t, country, countryIn, compare, latin } from './i18n.js';
import { iconBtn } from './ui.js';

const CODES = ('AD AE AF AG AI AL AM AO AQ AR AS AT AU AW AX AZ BA BB BD BE BF BG BH BI BJ BL BM BN BO BQ BR BS BT BV BW BY BZ '
  + 'CA CC CD CF CG CH CI CK CL CM CN CO CR CU CV CW CX CY CZ DE DJ DK DM DO DZ EC EE EG EH ER ES ET FI FJ FK FM FO FR GA GB GD GE GF GG GH GI GL GM GN GP GQ GR GS GT GU GW GY '
  + 'HK HM HN HR HT HU ID IE IL IM IN IO IQ IR IS IT JE JM JO JP KE KG KH KI KM KN KP KR KW KY KZ LA LB LC LI LK LR LS LT LU LV LY MA MC MD ME MF MG MH MK ML MM MN MO MP MQ MR MS MT MU MV MW MX MY MZ '
  + 'NA NC NE NF NG NI NL NO NP NR NU NZ OM PA PE PF PG PH PK PL PM PN PR PS PT PW PY QA RE RO RS RU RW SA SB SC SD SE SG SH SI SJ SK SL SM SN SO SR SS ST SV SX SY SZ TC TD TF TG TH TJ TK TL TM TN TO TR TT TV TW TZ '
  + 'UA UG UM US UY UZ VA VC VE VG VI VN VU WF WS XK YE YT ZA ZM ZW').split(' ');

/** Arabic letters typed on some keyboards, marks and case do not matter. */
const fold = (v) => latin(v).toLowerCase().replace(/ي/g, 'ی').replace(/ك/g, 'ک').replace(/[آأإ]/g, 'ا')
  .normalize('NFD').replace(/[\u0300-\u036f\u0653-\u0655]/g, '').trim();

let index;
function search(query) {
  index ??= CODES.map((c) => ({ code: c, words: fold(`${c} ${countryIn('fa', c)} ${countryIn('en', c)}`) }));
  const q = fold(query);
  return index.filter((x) => x.words.includes(q)).map((x) => x.code)
    .sort((a, b) => (b.toLowerCase() === q) - (a.toLowerCase() === q) || compare(country(a), country(b)));
}

/** "IR Iran": the code in place of a flag, which Windows cannot draw. */
export const countryTag = (code) => h('span.country', h('i.ltr', code || '??'), h('span', country(code)));

/**
 * Chips plus a search field with suggestions. Calls onchange with a new array.
 * presets: [{label, codes}]
 */
export function countryPicker({ id = uid('cc'), label, value, onchange, presets = [], describedby }) {
  let picked = [...value];
  let active = -1;
  let matches = [];
  const listId = id + '-list';
  const chips = h('ul.chips');
  const popup = h('ul.suggest', { id: listId, role: 'listbox', 'aria-label': label, hidden: true });
  const input = h('input', {
    id, type: 'text', autocomplete: 'off', spellcheck: 'false', role: 'combobox', 'aria-label': label, 'aria-expanded': 'false',
    'aria-controls': listId, 'aria-autocomplete': 'list', 'aria-describedby': describedby, placeholder: t('country.search'),
  });

  const change = (next) => { picked = next; drawChips(); onchange([...picked]); };
  const toggleCode = (c) => change(picked.includes(c) ? picked.filter((x) => x !== c) : [...picked, c]);

  function drawChips() {
    swap(chips, picked.map((c) => h('li.chip', countryTag(c), iconBtn('close', t('country.remove', { name: country(c) }), {
      size: 12, onclick: () => { change(picked.filter((x) => x !== c)); input.focus(); },
    }))));
    chips.hidden = !picked.length;
    box.classList.toggle('is-empty', !picked.length);
  }

  function open() {
    matches = search(input.value).slice(0, 60);
    active = input.value ? 0 : -1;
    popup.replaceChildren(...matches.map((c, i) => h('li', {
      id: `${listId}-${c}`, role: 'option', 'aria-selected': String(picked.includes(c)), class: i === active ? 'active' : '',
      onpointerdown: (e) => e.preventDefault(), // keep the focus in the field
      onclick: () => { toggleCode(c); input.value = ''; open(); },
    }, countryTag(c), picked.includes(c) && icon('check', { size: 16 }))));
    if (!matches.length) popup.append(h('li.none', t('country.none')));
    popup.hidden = false;
    input.setAttribute('aria-expanded', 'true');
    mark();
  }
  function shut() {
    popup.hidden = true;
    input.setAttribute('aria-expanded', 'false');
    input.removeAttribute('aria-activedescendant');
  }
  function mark() {
    [...popup.children].forEach((li, i) => li.classList.toggle('active', i === active));
    const li = popup.children[active];
    if (matches[active]) { input.setAttribute('aria-activedescendant', li.id); li.scrollIntoView({ block: 'nearest' }); }
  }

  input.addEventListener('focus', open);
  input.addEventListener('input', open);
  input.addEventListener('blur', () => { input.value = ''; shut(); });
  input.addEventListener('keydown', (e) => {
    if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
      e.preventDefault();
      if (popup.hidden) return open();
      const n = matches.length;
      if (n) active = (active + (e.key === 'ArrowDown' ? 1 : -1) + n) % n;
      mark();
    } else if (e.key === 'Enter' && matches[active]) {
      e.preventDefault();
      toggleCode(matches[active]);
      input.value = '';
      open();
    } else if (e.key === 'Escape' && !popup.hidden) { e.stopPropagation(); e.preventDefault(); shut(); } else if (e.key === 'Backspace' && !input.value && picked.length) change(picked.slice(0, -1));
  });

  const box = h('div.country-box', { onclick: (e) => { if (e.target === box) input.focus(); } }, chips, h('div.country-search', icon('search', { size: 16 }), input));
  drawChips();
  return h('div.country-picker', h('div.country-anchor', box, popup),
    presets.length > 0 && h('div.presets', h('span', t('country.presets')), presets.map((p) => h('button.preset', {
      type: 'button', onclick: () => change([...p.codes]),
    }, p.label))));
}

export const presets = () => [
  { label: t('country.p_iran'), codes: ['IR'] },
  { label: t('country.p_persian'), codes: ['IR', 'AF', 'TJ'] },
  { label: t('country.p_gulf'), codes: ['IR', 'IQ', 'KW', 'BH', 'QA', 'AE', 'OM', 'SA'] },
  { label: t('country.p_europe'), codes: ['DE', 'NL', 'FR', 'GB', 'FI', 'SE', 'PL', 'IT', 'ES', 'AT', 'BE', 'CH'] },
];
