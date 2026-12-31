// Hash routing. A guard can hold the user back while there are unsaved changes.

const ROUTES = [
  ['overview', /^\/?$/],
  ['domains', /^\/domains$/],
  ['add', /^\/domains\/new(?:\/(?<created>\d+))?$/],
  ['domain', /^\/domains\/(?<id>\d+)(?:\/(?<section>[a-z-]+))?$/],
  ['settings', /^\/settings(?:\/(?<section>[a-z-]+))?$/],
  ['report', /^\/report$/],
  ['system', /^\/system$/],
  ['activity', /^\/activity$/],
  ['setup', /^\/setup(?:\/(?<code>[\w-]+))?$/],
];

export function parse(hash = location.hash) {
  const [path, query = ''] = hash.replace(/^#/, '').split('?');
  for (const [name, re] of ROUTES) {
    const m = re.exec(path);
    if (m) return { name, path: path || '/', params: { ...m.groups }, query: new URLSearchParams(query) };
  }
  return { name: 'missing', path, params: {}, query: new URLSearchParams() };
}

let current = parse();
let guard = null;
let passing = false;

/** guard(next) resolves to true when leaving for next is fine. Cleared on every page change. */
export function setGuard(fn) { guard = fn; }

export function startRouter(onRoute) {
  addEventListener('hashchange', async () => {
    const next = parse();
    if (guard && !passing) {
      const target = location.hash;
      const verdict = guard(next);
      if (verdict !== true) {
        history.replaceState(null, '', '#' + currentHash);
        if (!await verdict) return;
        passing = true;
        location.hash = target;
        return;
      }
    }
    passing = false;
    current = next;
    currentHash = location.hash.replace(/^#/, '');
    onRoute(current);
  });
}
let currentHash = location.hash.replace(/^#/, '');

export const route = () => current;
export const go = (path) => { location.hash = '#' + path; };
/** Changes the address without a new history entry. */
export function replace(path) {
  history.replaceState(null, '', '#' + path);
  current = parse();
  currentHash = path;
}
