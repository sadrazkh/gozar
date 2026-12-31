// One icon set: 20 px grid, 1.5 px strokes, round ends. The markup below is
// constant; nothing from the server ever gets here.
import { s } from './dom.js';

const P = {
  // navigation
  overview: '<path d="M2.5 5.5h4c4 0 4 9 8 9h3M2.5 5.5h15M15 3l2.5 2.5L15 8M15 12l2.5 2.5L15 17"/>',
  domains: '<circle cx="10" cy="10" r="7.5"/><path d="M2.5 10h15M10 2.5c5 4.6 5 10.4 0 15M10 2.5c-5 4.6-5 10.4 0 15"/>',
  report: '<path d="M12 2.5H5.5a1 1 0 0 0-1 1v13a1 1 0 0 0 1 1h9a1 1 0 0 0 1-1V6zM12 2.5V6h3.5M7.5 14.25v-2.5M10 14.25v-5M12.5 14.25v-3.5"/>',
  settings: '<path d="M3 6h7M14.5 6H17M3 14h2.5M10 14h7"/><circle cx="12.25" cy="6" r="2.25"/><circle cx="7.75" cy="14" r="2.25"/>',
  system: '<rect x="3" y="3.5" width="14" height="5.5" rx="1.5"/><rect x="3" y="11" width="14" height="5.5" rx="1.5"/><path d="M6 6.25h.01M6 13.75h.01M9 6.25h5M9 13.75h5"/>',
  activity: '<path d="M3.5 6.5A7.5 7.5 0 1 1 2.5 10M3 2.75V6.5h3.75M10 6v4.25l3 1.75"/>',
  // domain sections
  connection: '<path d="M8.5 11.5 15 5M11.25 4.5H15.5V8.75M9 5H5.5A1.5 1.5 0 0 0 4 6.5v8A1.5 1.5 0 0 0 5.5 16h8a1.5 1.5 0 0 0 1.5-1.5V11"/>',
  dns: '<path d="M10 2.5V17.5M4 4.5h9.5L16 6.5 13.5 8.5H4zM16 10.5H7L4.5 12.25 7 14H16z"/>',
  route: '<circle cx="4.5" cy="10" r="2"/><circle cx="15.5" cy="4.75" r="2"/><circle cx="15.5" cy="15.25" r="2"/><path d="M6.5 10c4 0 3-5.25 7-5.25M6.5 10c4 0 3 5.25 7 5.25"/>',
  quota: '<path d="M4.2 15A7.5 7.5 0 1 1 15.8 15M10 11.5l3-4"/><circle cx="10" cy="11.75" r="1.25"/>',
  origins: '<path d="M3 6.25C3 4.45 6.13 3 10 3s7 1.45 7 3.25-3.13 3.25-7 3.25-7-1.45-7-3.25zM3 6.25v7.5C3 15.55 6.13 17 10 17s7-1.45 7-3.25v-7.5M3 10c0 1.8 3.13 3.25 7 3.25S17 11.8 17 10"/>',
  lock: '<rect x="4" y="9" width="12" height="8" rx="1.5"/><path d="M6.75 9V6.25a3.25 3.25 0 0 1 6.5 0V9M10 12.25v1.5"/>',
  cache: '<path d="M11 2.5 4.5 11.5H9.5L9 17.5 15.5 8.5H10.5z"/>',
  shield: '<path d="M10 2.5 16.5 5v4.5c0 4-2.7 6.7-6.5 8-3.8-1.3-6.5-4-6.5-8V5z"/>',
  requests: '<path d="M3 5h2M8 5h9M3 10h2M8 10h9M3 15h2M8 15h6"/>',
  share: '<path d="M8.25 11.75 11.75 8.25M9 5.75l1.4-1.4a3.7 3.7 0 0 1 5.25 5.25L14.25 11M11 14.25l-1.4 1.4a3.7 3.7 0 0 1-5.25-5.25L5.75 9"/>',
  power: '<path d="M10 2.75v6.5M6 5.25a6.5 6.5 0 1 0 8 0"/>',
  // settings sections
  tag: '<path d="M3 3.5V10l7.25 7.25 7-7L10 3.5z"/><path d="M6.75 7.25h.01"/>',
  globe: '<circle cx="10" cy="10" r="7.5"/><path d="M3.5 6.5l4 1.5.5 3 2.5 1.5-.5 4.75M17.25 8.5l-4-.25L11 6l1.5-3"/>',
  clock: '<circle cx="10" cy="10" r="7.5"/><path d="M10 5.75V10l3 2"/>',
  bell: '<path d="M4 14.25h12l-1.5-2.5V8.5a4.5 4.5 0 0 0-9 0v3.25zM8.25 16.75h3.5"/>',
  user: '<circle cx="10" cy="6.75" r="3.25"/><path d="M3.75 17c.8-3.1 3.2-4.5 6.25-4.5s5.45 1.4 6.25 4.5"/>',
  download: '<path d="M10 3v9.5M6.25 9 10 12.75 13.75 9M3.5 16.5h13"/>',
  print: '<path d="M6 7V3h8v4M6 14H4.5A1.5 1.5 0 0 1 3 12.5v-4A1.5 1.5 0 0 1 4.5 7h11A1.5 1.5 0 0 1 17 8.5v4a1.5 1.5 0 0 1-1.5 1.5H14M6 11.5h8V17H6z"/>',
  upload: '<path d="M10 13V3.5M6.25 7 10 3.25 13.75 7M3.5 16.5h13"/>',
  // actions
  plus: '<path d="M10 4v12M4 10h12"/>',
  search: '<circle cx="9" cy="9" r="5.5"/><path d="M13.25 13.25 17 17"/>',
  check: '<path d="M4 10.5 8 14.5 16 6"/>',
  close: '<path d="M5 5l10 10M15 5 5 15"/>',
  copy: '<rect x="7" y="7" width="10" height="10" rx="1.5"/><path d="M13 4.5A1.5 1.5 0 0 0 11.5 3h-7A1.5 1.5 0 0 0 3 4.5v7A1.5 1.5 0 0 0 4.5 13"/>',
  chevron: '<path d="M8 5l5 5-5 5"/>',
  down: '<path d="M5 8l5 5 5-5"/>',
  arrow: '<path d="M3.5 10h13M11.5 5l5 5-5 5"/>',
  external: '<path d="M11.5 3.5h5v5M16.5 3.5 9 11M14.5 11.5v4a1 1 0 0 1-1 1h-9a1 1 0 0 1-1-1v-9a1 1 0 0 1 1-1h4"/>',
  trash: '<path d="M3.5 5.5h13M8 5.5V3.25h4V5.5M5 5.5l.75 11.25h8.5L15 5.5M8.5 9v4.5M11.5 9v4.5"/>',
  edit: '<path d="M12.75 4.25l3 3L7 16l-3.75.75L4 13zM11 6l3 3"/>',
  refresh: '<path d="M16.5 8A7 7 0 0 0 4 6.25L3 7.5M3 3.75V7.5h3.75M3.5 12A7 7 0 0 0 16 13.75l1-1.25M17 16.25V12.5h-3.75"/>',
  pause: '<path d="M7 4.5v11M13 4.5v11"/>',
  play: '<path d="M6.5 4v12l9.5-6z"/>',
  sun: '<circle cx="10" cy="10" r="3.25"/><path d="M10 2.25v1.5M10 16.25v1.5M2.25 10h1.5M16.25 10h1.5M4.5 4.5l1.1 1.1M14.4 14.4l1.1 1.1M15.5 4.5l-1.1 1.1M5.6 14.4l-1.1 1.1"/>',
  moon: '<path d="M16.5 11.75A7 7 0 0 1 8.25 3.5a7 7 0 1 0 8.25 8.25z"/>',
  logout: '<path d="M8 3.5H4.5a1 1 0 0 0-1 1v11a1 1 0 0 0 1 1H8M8.5 10H17M13.5 6.5 17 10l-3.5 3.5"/>',
  key: '<circle cx="6.5" cy="13.5" r="3.5"/><path d="M9 11l7.5-7.5M13.5 6.5 16 9"/>',
  eye: '<path d="M2 10c1.8-3.5 4.7-5.25 8-5.25S16.2 6.5 18 10c-1.8 3.5-4.7 5.25-8 5.25S3.8 13.5 2 10z"/><circle cx="10" cy="10" r="2.25"/>',
  calendar: '<rect x="3" y="4.5" width="14" height="12.5" rx="1.5"/><path d="M3 8.5h14M7 2.75v3M13 2.75v3"/>',
  table: '<rect x="3" y="4" width="14" height="12" rx="1.5"/><path d="M3 8h14M3 12h14M8 8v8"/>',
  chart: '<path d="M4 16.5v-6M8 16.5v-10M12 16.5v-7.5M16 16.5v-12"/>',
  message: '<path d="M3 4.5h14v9.5H9l-3.5 3v-3H3zM6.5 8h7M6.5 10.75h4.5"/>',
  // states: filled so they read at 16 px
  ok: '<path class="solid" fill-rule="evenodd" d="M10 2a8 8 0 1 0 0 16 8 8 0 0 0 0-16zm3.9 5.9a.85.85 0 0 0-1.2-1.2L8.9 10.5 7.3 8.9a.85.85 0 0 0-1.2 1.2l2.2 2.2c.33.33.87.33 1.2 0z"/>',
  warn: '<path class="solid" fill-rule="evenodd" d="M8.7 2.9a1.5 1.5 0 0 1 2.6 0l6.5 11.35A1.5 1.5 0 0 1 16.5 16.5h-13a1.5 1.5 0 0 1-1.3-2.25zM10 6.5a.85.85 0 0 0-.85.85v3.3a.85.85 0 0 0 1.7 0v-3.3A.85.85 0 0 0 10 6.5zm0 6a1 1 0 1 0 0 2 1 1 0 0 0 0-2z"/>',
  bad: '<path class="solid" fill-rule="evenodd" d="M10 2a8 8 0 1 0 0 16 8 8 0 0 0 0-16zM7.9 6.7a.85.85 0 0 0-1.2 1.2L8.8 10l-2.1 2.1a.85.85 0 0 0 1.2 1.2L10 11.2l2.1 2.1a.85.85 0 0 0 1.2-1.2L11.2 10l2.1-2.1a.85.85 0 0 0-1.2-1.2L10 8.8z"/>',
  off: '<circle cx="10" cy="10" r="7"/><path d="M6.5 10h7"/>',
  wait: '<path stroke-dasharray="2.6 3.2" d="M10 3a7 7 0 1 1 0 14 7 7 0 0 1 0-14z"/><path d="M10 6.5V10l2 1.5"/>',
  info: '<circle cx="10" cy="10" r="7.5"/><path d="M10 9.25v4.25M10 6.5h.01"/>',
};

/** Icons that point along the reading direction get flip: true. */
export function icon(name, { size = 18, flip = false, label } = {}) {
  const el = s(`svg.icon${flip ? '.flip' : ''}`, {
    viewBox: '0 0 20 20', width: size, height: size, fill: 'none', stroke: 'currentColor',
    'stroke-width': 1.5, 'stroke-linecap': 'round', 'stroke-linejoin': 'round',
    'aria-hidden': label ? null : 'true', role: label ? 'img' : null, 'aria-label': label,
  });
  el.innerHTML = P[name];
  return el;
}

/** The mark: a gate, and the road that runs past it. The same shape as favicon.svg. */
export function logo(size = 28) {
  const el = s('svg.logo', { viewBox: '0 0 32 32', width: size, height: size, 'aria-hidden': 'true' });
  el.innerHTML = '<path class="arch" d="M4.5 25V15.5C4.5 9.5 12 9 16 1.5 20 9 27.5 9.5 27.5 15.5V25H21V17c0-3.5-3.2-4-5-7.5-1.8 3.5-5 4-5 7.5v8z"/><path class="road" d="M2 27.5h28V31H2z"/>';
  return el;
}
