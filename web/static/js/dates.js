// Calendar arithmetic and the date picker: Jalali in Persian, Gregorian in English.
import { h, swap, uid, clamp } from './dom.js';
import { t, isRTL, num, date, monthName, getZone } from './i18n.js';
import { iconBtn, btn } from './ui.js';
import { icon } from './icons.js';

// ---- Jalali <-> Gregorian through day numbers (1970-01-01 = 0).
// Leap years follow the 33-year cycle, which agrees with the official calendar
// for 1206 to 1498 (1827 to 2119).

const div = (a, b) => Math.floor(a / b);
const LEAPS = [1, 5, 9, 13, 17, 22, 26, 30]; // positions in the cycle
export const jalaliLeap = (y) => LEAPS.includes(((y % 33) + 33) % 33);

const FIRST = 1206, FIRST_DAY = -52150; // 1 Farvardin 1206 = 22 March 1827

function nowruz(y) {
  let d = FIRST_DAY + (y - FIRST) * 365;
  const cycles = div(y - FIRST, 33);
  d += cycles * 8;
  for (let i = FIRST + cycles * 33; i < y; i++) if (jalaliLeap(i)) d++;
  return d;
}

const jalali = {
  toDay: (y, m, d) => nowruz(y) + (m < 7 ? (m - 1) * 31 : 186 + (m - 7) * 30) + d - 1,
  fromDay(n) {
    let y = FIRST + div(n - FIRST_DAY, 365.2422);
    if (nowruz(y) > n) y--;
    else if (nowruz(y + 1) <= n) y++;
    const k = n - nowruz(y);
    return k < 186 ? { y, m: div(k, 31) + 1, d: k % 31 + 1 } : { y, m: div(k - 186, 30) + 7, d: (k - 186) % 30 + 1 };
  },
  length: (y, m) => m < 7 ? 31 : m < 12 || jalaliLeap(y) ? 30 : 29,
};

const gregorian = {
  toDay: (y, m, d) => Date.UTC(y, m - 1, d) / 864e5,
  fromDay(n) { const x = new Date(n * 864e5); return { y: x.getUTCFullYear(), m: x.getUTCMonth() + 1, d: x.getUTCDate() }; },
  length: (y, m) => new Date(Date.UTC(y, m, 0)).getUTCDate(),
};

export const calendar = () => isRTL() ? jalali : gregorian;

/** The day number of a moment in the server's time zone. */
export function dayOf(ts) {
  const p = Object.fromEntries(new Intl.DateTimeFormat('en-US-u-ca-gregory', { timeZone: getZone(), year: 'numeric', month: 'numeric', day: 'numeric' })
    .formatToParts(new Date(ts * 1000)).map((x) => [x.type, Number(x.value)]));
  return Date.UTC(p.year, p.month - 1, p.day) / 864e5;
}

/** Unix seconds of the last second of a day in the server's time zone. */
export function endOfDay(day) {
  const want = (day + 1) * 86400 - 1; // the wall clock to reach, written as if it were UTC
  let ts = want;
  for (let i = 0; i < 2; i++) ts += want - wall(ts); // twice, in case the offset changes in between
  return ts;
}
function wall(ts) {
  const p = Object.fromEntries(new Intl.DateTimeFormat('en-US-u-ca-gregory', {
    timeZone: getZone(), hourCycle: 'h23', year: 'numeric', month: 'numeric', day: 'numeric', hour: 'numeric', minute: 'numeric', second: 'numeric',
  }).formatToParts(new Date(ts * 1000)).map((x) => [x.type, Number(x.value)]));
  return Date.UTC(p.year, p.month - 1, p.day, p.hour, p.minute, p.second) / 1000;
}

export const today = () => dayOf(Date.now() / 1000);

/** A button that opens a calendar. value, min and max are day numbers, extra goes next to the button. */
export function dayField({ id, value = null, none, min = -Infinity, max = Infinity, onpick, describedby, extra }) {
  let open = false;
  let focus; // day number that has the keyboard
  const root = h('div.date');

  function grid() {
    const cal = calendar();
    const { y, m } = cal.fromDay(focus);
    const first = cal.toDay(y, m, 1);
    const length = cal.length(y, m);
    const start = isRTL() ? 6 : 1; // Saturday, Monday
    const lead = ((first + 4 - start) % 7 + 7) % 7; // day 0 was a Thursday
    const names = Array.from({ length: 7 }, (_, i) => new Date((start + 3 + i) * 864e5)); // day 3 was a Sunday
    const short = new Intl.DateTimeFormat(isRTL() ? 'fa-IR' : 'en-US', { weekday: isRTL() ? 'narrow' : 'short', timeZone: 'UTC' });
    const long = new Intl.DateTimeFormat(isRTL() ? 'fa-IR' : 'en-US', { weekday: 'long', timeZone: 'UTC' });
    const now = today();
    const go = (n) => { focus = n; draw(); root.querySelector('[tabindex="0"]')?.focus(); };
    const month = (by) => {
      let mm = m + by, yy = y;
      if (mm < 1) { mm = 12; yy--; } else if (mm > 12) { mm = 1; yy++; }
      focus = cal.toDay(yy, mm, 1);
      draw();
    };
    const step = isRTL() ? -1 : 1;
    const keys = { ArrowLeft: -step, ArrowRight: step, ArrowUp: -7, ArrowDown: 7 };

    const days = Array.from({ length }, (_, i) => {
      const n = first + i;
      return h('button.day', {
        type: 'button', disabled: n < min || n > max, tabindex: n === focus ? 0 : -1, 'aria-label': date(endOfDay(n)),
        'aria-pressed': String(n === value), 'aria-current': n === now ? 'date' : null,
        onclick: () => { value = n; open = false; draw(); document.getElementById(id)?.focus(); onpick(n); },
      }, num(i + 1));
    });
    days[0].style.gridColumnStart = lead + 1;
    return h('div.calendar', {
      onkeydown: (e) => {
        if (e.key === 'Escape') { e.preventDefault(); e.stopPropagation(); open = false; draw(); document.getElementById(id).focus(); } else if (keys[e.key] && e.target.classList.contains('day')) { e.preventDefault(); go(clamp(focus + keys[e.key], min, max)); }
      },
    },
    h('div.calendar-head',
      iconBtn('chevron', t('date.prev'), { id: id + '-prev', onclick: () => month(-1), flip: true, disabled: first <= min }),
      h('b', { 'aria-live': 'polite' }, monthName(new Date(first * 864e5))),
      iconBtn('chevron', t('date.next'), { id: id + '-next', onclick: () => month(1), flip: true, disabled: first + length > max })),
    h('div.weekdays', { 'aria-hidden': 'true' }, names.map((d) => h('span', { title: long.format(d) }, short.format(d)))),
    h('div.days', days));
  }

  function draw() {
    if (open) focus = clamp(focus ?? value ?? today(), min, max);
    swap(root,
      h('div.date-row',
        h('button.input.date-button', {
          id, type: 'button', 'aria-expanded': String(open), 'aria-describedby': describedby,
          onclick: () => { open = !open; focus = undefined; draw(); if (open) root.querySelector('[tabindex="0"]')?.focus(); },
        }, icon('calendar', { size: 16 }), h('span', { class: value === null ? 'dimmer' : '' }, value === null ? none : date(endOfDay(value)))),
        extra),
      open && grid());
  }
  draw();
  return root;
}

/** Picks a day from today on; the value is the end of that day, 0 = none. */
export function datePicker({ id = uid('date'), value, onchange, none, describedby }) {
  let picked = value;
  const root = h('div');
  const pick = (v) => { picked = v; draw(); onchange(v); };
  const add = (days) => pick(endOfDay(Math.max(today(), picked ? dayOf(picked) : 0) + days));
  function draw() {
    swap(root, dayField({
      id, value: picked ? dayOf(picked) : null, none, min: today(), describedby, onpick: (n) => pick(endOfDay(n)),
      extra: [
        btn(t('date.plus30'), { small: true, onclick: () => add(30) }),
        btn(t('date.plus365'), { small: true, onclick: () => add(365) }),
        picked > 0 && btn(t('date.clear'), { small: true, kind: 'ghost', onclick: () => pick(0) }),
      ],
    }));
  }
  draw();
  return root;
}
