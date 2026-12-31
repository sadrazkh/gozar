// The panel API (docs/API.md).

export class ApiError extends Error {
  constructor(status, body, retryAfter) {
    const e = body?.error ?? {};
    super(e.code || `http_${status}`);
    this.status = status;
    this.code = e.code || (status === 0 ? 'offline' : 'internal');
    this.field = e.field || '';
    this.reason = e.reason || '';
    this.retryAfter = retryAfter || 0;
  }
}

/** Events: 'unauthorized', 'offline', 'online'. */
export const bus = new EventTarget();
let reachable = true;

function reach(ok) {
  if (ok === reachable) return;
  reachable = ok;
  bus.dispatchEvent(new Event(ok ? 'online' : 'offline'));
}
export const isReachable = () => reachable;

async function request(method, path, { body, signal, raw } = {}) {
  const init = { method, signal, credentials: 'same-origin', headers: { Accept: 'application/json' } };
  if (method !== 'GET') init.headers['X-Gozar'] = '1';
  if (body !== undefined) {
    init.headers['Content-Type'] = 'application/json';
    init.body = JSON.stringify(body);
  }
  let res;
  try {
    res = await fetch('/api' + path, init);
  } catch (err) {
    if (err.name === 'AbortError') throw err;
    reach(false);
    throw new ApiError(0);
  }
  // A proxy in front of a stopped server answers for it.
  if ([502, 503, 504].includes(res.status)) {
    reach(false);
    throw new ApiError(0);
  }
  reach(true);
  if (res.status === 204) return null;
  if (raw && res.ok) return res;
  const data = await res.json().catch(() => null);
  if (res.ok) return data;
  const err = new ApiError(res.status, data, Number(res.headers.get('Retry-After')));
  if (err.code === 'unauthorized') bus.dispatchEvent(new Event('unauthorized'));
  throw err;
}

const GET = (p, signal) => request('GET', p, { signal });
const POST = (p, body) => request('POST', p, { body });
const PUT = (p, body) => request('PUT', p, { body });
const DELETE = (p) => request('DELETE', p);

export const api = {
  setupNeeded: () => GET('/setup').then((r) => r.needed),
  checkSetupCode: (code) => POST('/setup/code', { code }),
  setUp: (v) => POST('/setup', v),

  login: (username, password) => POST('/login', { username, password }),
  logout: () => POST('/logout'),
  me: (signal) => GET('/me', signal),
  password: (current, next) => POST('/password', { current, new: next }),
  sessions: (signal) => GET('/sessions', signal).then((r) => r.sessions),
  endSession: (id) => DELETE(`/sessions/${id}`),

  domains: (signal) => GET('/domains', signal).then((r) => r.domains),
  domain: (id, signal) => GET(`/domains/${id}`, signal),
  createDomain: (d) => POST('/domains', d),
  updateDomain: (id, d) => PUT(`/domains/${id}`, d),
  deleteDomain: (id) => DELETE(`/domains/${id}`),
  setEnabled: (id, enabled) => POST(`/domains/${id}/enabled`, { enabled }),
  resetUsage: (id) => POST(`/domains/${id}/reset-usage`),
  check: (id) => POST(`/domains/${id}/check`),
  purge: (id, path) => POST(`/domains/${id}/purge`, { path }),
  share: (id, enabled) => POST(`/domains/${id}/share`, { enabled }),
  putCert: (id, cert_pem, key_pem) => PUT(`/domains/${id}/cert`, { cert_pem, key_pem }),
  deleteCert: (id) => DELETE(`/domains/${id}/cert`),
  stats: (id, range, signal) => GET(`/domains/${id}/stats?range=${range}`, signal),
  requests: (id, signal) => GET(`/domains/${id}/requests`, signal).then((r) => r.requests),
  simulate: (id, ip) => GET(`/domains/${id}/simulate?ip=${encodeURIComponent(ip)}`),
  records: (id, signal) => GET(`/domains/${id}/records`, signal),
  createRecord: (id, r) => POST(`/domains/${id}/records`, r),
  updateRecord: (id, r) => PUT(`/domains/${id}/records/${r.id}`, r),
  deleteRecord: (id, rid) => DELETE(`/domains/${id}/records/${rid}`),

  overview: (range, signal) => GET(`/overview?range=${range}`, signal),
  report: (from, to, domain, signal) => GET(`/report?from=${from}&to=${to}&domain=${domain}`, signal),
  live: (signal) => GET('/live', signal),
  settings: (signal) => GET('/settings', signal),
  updateSettings: (v) => PUT('/settings', v),
  checkServer: () => POST('/settings/check'),
  testNotify: () => POST('/settings/test-notify'),
  system: (signal) => GET('/system', signal),
  updateGeo: () => POST('/geo/update'),
  /** Fetched, not opened as a link, so that a refusal is a message and not a page of JSON. */
  async backup() {
    const res = await request('GET', '/backup', { raw: true });
    const name = /filename="?([^";]+)/.exec(res.headers.get('Content-Disposition') ?? '')?.[1] ?? 'gozar-backup.db';
    return { name, blob: await res.blob() };
  },
  audit: (before, limit, signal) => GET(`/audit?before=${before}&limit=${limit}`, signal).then((r) => r.entries),
  publicShare: (token, signal) => GET(`/public/share/${encodeURIComponent(token)}`, signal),
};
