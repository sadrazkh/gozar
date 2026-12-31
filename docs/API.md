# Panel API

JSON over HTTPS, under `/api`. The panel in `web/static` is its only official client, but nothing stops you from scripting against it.

## Conventions

- Timestamps are unix **seconds** (request-log `at` is milliseconds), sizes are **bytes**, speeds in configuration are **kilobits per second**.
- Object shapes named `Domain`, `Record`, `Settings`, ... are the structs in [`internal/model/model.go`](../internal/model/model.go), with their JSON tags.
- Lists are never `null`.
- Authentication is a session cookie, `gozar_session` (HttpOnly, Secure when served over TLS, SameSite=Strict, 7 days).
- Every request other than `GET` must carry the header `X-Gozar: 1`, otherwise it is refused with 403 `csrf`. Browsers cannot send it cross-site without permission, which the server never grants.
- Request bodies are limited to 1 MiB. Unknown JSON fields are refused with 400 `bad_json`.

Errors have a stable `code` that the panel translates; the server never sends prose meant for people:

```json
{ "error": { "code": "validation", "field": "quota.bytes", "reason": "invalid" } }
```

| Status | `code` | Meaning |
|---|---|---|
| 400 | `bad_json` | Body or query is malformed |
| 401 | `unauthorized` | No valid session |
| 401 | `bad_credentials` | Wrong username or password |
| 403 | `csrf` | `X-Gozar` header missing |
| 403 | `bad_setup_code` | The code for the first run is wrong or was replaced by a newer one |
| 404 | `not_found` | |
| 409 | `conflict` | Hostname or record already exists |
| 409 | `setup_done` | There is an admin already |
| 422 | `validation` | `field` is the JSON path, `reason` is one of the codes in `internal/model/validate.go` |
| 429 | `too_many_attempts` | Login locked; `Retry-After` header in seconds |
| 500 | `internal` | Details are in the server log only |

## First run

A fresh server has no admin. `gozar setup` prints a link with a code; the panel sends it along with what was filled in. The code works until there is an admin, and wrong ones are throttled like wrong passwords.

| Method and path | Body | Response |
|---|---|---|
| `GET /api/setup` | – | `{needed: bool}`. No session needed, like for the next two |
| `POST /api/setup/code` | `{code}` | `{detected_ips: [string]}`. Only checks the code |
| `POST /api/setup` | `{code, username, password, default_lang, edge_ipv4, panel_host, edge_zone}` | `Me` + cookie. `panel_host` and `edge_zone` may be empty, the password has at least 10 characters |

## Session

| Method and path | Body | Response |
|---|---|---|
| `POST /api/login` | `{username, password}` | `Me` + cookie |
| `POST /api/logout` | – | 204 |
| `GET /api/me` | – | `Me` |
| `POST /api/password` | `{current, new}` | 204. `new` has at least 10 characters (`validation`, field `new`, reason `too_short`); wrong `current` is 422 field `current` reason `wrong`. Every other session is logged out |
| `GET /api/sessions` | – | `{sessions: [Session]}` |
| `DELETE /api/sessions/{id}` | – | 204 |

`Me` = `{username, version, brand_name, default_lang, setup: {edge_ipv4: bool, edge_zone: bool, geo: bool, domains: bool}}`. `setup` drives the first-run checklist: `true` means that step is done.

## Domains

| Method and path | Body | Response |
|---|---|---|
| `GET /api/domains` | – | `{domains: [DomainView]}` sorted by name |
| `POST /api/domains` | `Domain` | 201 `DomainView` |
| `GET /api/domains/{id}` | – | `DomainView` |
| `PUT /api/domains/{id}` | `Domain`, complete | `DomainView` |
| `DELETE /api/domains/{id}` | – | 204 |
| `POST /api/domains/{id}/enabled` | `{enabled: bool}` | `DomainView` |
| `POST /api/domains/{id}/reset-usage` | – | `DomainView`. Starts a new quota period now |
| `POST /api/domains/{id}/check` | – | `DomainView`. Checks DNS and origins now, then retries certificates; takes up to 15 s |
| `POST /api/domains/{id}/purge` | `{path: ""}` | `{purged: n}`. Empty path = everything |
| `POST /api/domains/{id}/share` | `{enabled: bool}` | `DomainView`. Enabling always makes a new `share_token` |
| `PUT /api/domains/{id}/cert` | `{cert_pem, key_pem}` | `DomainView`; also sets `tls_mode` to `custom`. 422 with field `cert_pem`, reason `invalid`, `key_mismatch`, `expired` or `wrong_host` |
| `DELETE /api/domains/{id}/cert` | – | `DomainView`; `tls_mode` goes back to `auto` |
| `GET /api/domains/{id}/stats?range=24h\|7d\|30d\|90d` | – | `Stats` |
| `GET /api/domains/{id}/requests` | – | `{requests: [RequestLog]}` newest first, at most 200 |
| `GET /api/domains/{id}/simulate?ip=1.2.3.4` | – | `{ip, country, dns: {edge, reason, answers: [string]}, http: {action, status, reason}}`. In `proxy` mode `dns` is `null`: we do not answer for that domain |

`id`, `slug`, `share_token`, `created_at` and `updated_at` in a request body are ignored. `enabled` is honoured on create and update.

```jsonc
// DomainView
{
  "domain": { /* Domain */ },
  "state": "active",              // active | disabled | over_quota | expired | throttled
  "usage": { "period_start": 0, "period_end": 0, "bytes_in": 0, "bytes_out": 0,
             "used": 0,           // counted against the quota
             "percent": 0 },      // of the quota, may exceed 100; 0 when unlimited
  "live": { "in_bps": 0, "out_bps": 0, "rps": 0, "conns": 0 },
  "hosts": ["example.com", "www.example.com"],   // everything served, incl. proxied records
  "dns": { /* DNSStatus */ },
  "certs": [ /* CertStatus */ ],
  "origins": [ /* OriginHealth, same order as domain.origins; checked_at 0 = not checked yet */ ],
  "instructions": {               // what the customer must enter in their DNS
    "kind": "a",                  // a | cname | ns
    "records": [ { "type": "A", "name": "example.com", "value": "198.51.100.1" } ],
    "missing": ""                 // edge_ipv4 | edge_zone when the server is not set up for this mode
  },
  "cert_not_after": 0             // uploaded certificate only
}
```

For `ns` the instruction records have type `NS`, name = the domain, one per name server. For `cname` there is one record per hostname, all with the same value. For `a` there is an `A` record per hostname, plus `AAAA` when the server has an IPv6 address.

### DNS records (`ns` mode)

| Method and path | Body | Response |
|---|---|---|
| `GET /api/domains/{id}/records` | – | `{records: [Record], managed: [Record]}`. `managed` are the read-only A/AAAA records synthesised from the origins |
| `POST /api/domains/{id}/records` | `Record` | 201 `Record` |
| `PUT /api/domains/{id}/records/{rid}` | `Record` | `Record` |
| `DELETE /api/domains/{id}/records/{rid}` | – | 204 |

## Statistics

```jsonc
// Stats: also returned by GET /api/overview?range=..., for all domains together
{
  "range": "24h", "from": 0, "to": 0, "step": 3600,
  "series": [ /* HourPoint; no gaps: missing buckets are zero */ ],
  "totals": { /* HourPoint, at = 0 */ },
  "previous": { /* HourPoint: totals of the period before, for comparison */ },
  "countries": [ /* CountryPoint, largest first */ ],
  "dns": [ /* DNSPoint, largest first */ ]
}
```

`24h` uses hourly buckets, longer ranges one bucket per local day (`Settings.timezone`).

| Method and path | Response |
|---|---|
| `GET /api/overview?range=` | `Stats` plus `top: [DomainTotal]` (10) and `counts: {domains, active, over_quota, expired, disabled, dns_wrong, certs_failed, origins_down}` |
| `GET /api/report?from=2026-12-01&to=2026-12-31&domain=` | `Stats` with `range: "custom"` and daily buckets, plus `domains: [ReportRow]`, largest first. Both days are included, in local time, at most 366. `domain` is an ID and optional. Statistics are kept for 400 days; `previous` is zero when part of that period is already gone. 400 `bad_json` for dates that make no sense |
| `GET /api/live` | `{samples: [{at, in_bps, out_bps, rps, conns}], domains: {"<id>": {in_bps, out_bps, rps, conns}}}`. Samples cover up to 120 s, oldest first. Poll every 2 s |

`ReportRow` = `{domain_id, name, totals, edge, direct}`. `totals` is an `HourPoint`; `edge` and `direct` count DNS answers. Statistics of a deleted domain are deleted with it.

## Server

| Method and path | Body | Response |
|---|---|---|
| `GET /api/settings` | – | `Settings`. `notify.telegram_token` is always `""`; `telegram_token_set` tells whether there is one |
| `PUT /api/settings` | `Settings`, complete | `Settings`. An empty `telegram_token` keeps the stored one, `"-"` deletes it |
| `POST /api/settings/check` | – | `{dns, panel_cert}`: looks up the panel's name and the edge zone in public DNS now. `dns` is a `DNSStatus`; `panel_cert` is like `cert.hosts[]` of a `DomainView`, or `null` without a name for the panel |
| `POST /api/settings/test-notify` | – | 204, or 422 field `notify` reason `delivery_failed` / `not_configured` |
| `GET /api/system` | – | `System` |
| `POST /api/geo/update` | – | `GeoInfo`, or 422 field `geo_url` reason `download_failed`. Up to 60 s |
| `GET /api/audit?before=0&limit=50` | – | `{entries: [AuditEntry]}` newest first; `before` = an entry ID. `limit` at most 200 |
| `GET /api/backup` | – | The database as a file download. It contains private keys and the password hash |

```jsonc
// System
{
  "version": "1.0.0", "go": "go1.27", "os": "linux/amd64", "started_at": 0,
  "listeners": [ { "name": "https", "addr": ":443", "ok": true, "error": "" } ],  // http https dns panel
  "geo": { /* GeoInfo */ }, "cache": { /* CacheStats */ },
  "db_bytes": 0, "goroutines": 0, "mem_bytes": 0,
  "detected_ips": ["198.51.100.1"]    // public addresses on this machine's interfaces
}
```

## Public

| Method and path | Response |
|---|---|
| `GET /api/public/share/{token}` | `{brand_name, support_text, default_lang, domain, state, usage, quota: {bytes, period}, expires_at, series}`: the last 30 daily buckets. No origin address is ever included. 404 `not_found` for an unknown token |

`GET /s/{token}` serves the page that shows it. `GET /healthz` answers `ok` without authentication.
