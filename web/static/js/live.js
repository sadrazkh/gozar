// One poll of /api/live shared by everything that shows live figures.
import { api } from './api.js';

const EVERY = 2000;
const subs = new Set();
let last = null;
let timer = 0;

async function tick() {
  timer = 0;
  try {
    last = await api.live();
    for (const fn of subs) fn(last);
  } catch { /* the offline banner reports it */ }
  plan();
}
function plan() {
  if (!timer && subs.size && !document.hidden) timer = setTimeout(tick, EVERY);
}
document.addEventListener('visibilitychange', () => {
  clearTimeout(timer);
  timer = 0;
  if (!document.hidden && subs.size) tick();
});

/** Calls fn with each /api/live answer until signal aborts; at once if there is one. */
export function onLive(fn, signal) {
  subs.add(fn);
  signal.addEventListener('abort', () => subs.delete(fn));
  if (last) fn(last);
  if (subs.size === 1) { clearTimeout(timer); tick(); }
}

/** After a logout nothing of the old session may show. */
export function forgetLive() { last = null; }

export const latest = (live) => live.samples.at(-1) ?? { in_bps: 0, out_bps: 0, rps: 0, conns: 0 };
