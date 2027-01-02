# Site delivery mode contract (v51)

Shared design for fronting a whole website with Eridian: a single-page app
with a same-origin `/api`, a POST login and session cookies, served by the
edges on the site's own domains. This contract lets packages S1 to S5 run in
parallel.

Status: written with package S0 on branch `r19-site` (base `feature/mcp`,
release 1.5.0). S0 added the types, validation, the gating that keeps every
existing build from serving a site as files, and migration 19; nothing else
behaves differently. Sections 2 and 15 say what S0 found and changed. Code is
named by function, not by line.

Contents: 1 decisions, 2 today, 3 requests, 4 cache, 5 direct serving, DNS and
certificates, 6 mixed versions, 7 existing features, 8 API, 9 defaults,
migration, version, 10 permissions, audit, console, MCP, docs, 11 tests,
12 build plan, 13 left out, 14 risks, 15 changes made by S0.

## 1. Decisions in short

1. One new optional service object, `delivery`. Absent, `{}` and
   `{"mode": "files"}` are today's behaviour and are **stored as absent**, so
   such a service stays byte for byte a v50 service (hash, golden files,
   snapshots). One contract bump: v50 to **v51**.
2. `delivery.mode: "site"` needs a proxy origin with upstream endpoints only.
   The edge passes GET, HEAD, POST, PUT, PATCH, DELETE and OPTIONS to the
   origin with the body (streamed, limit `max_body_bytes`), `Cookie` and
   `Authorization`, and relays `Set-Cookie`.
3. **The cache only ever holds what is the same for everybody.** A request
   may use the cache only if it is GET or HEAD without `Cookie` and without
   `Authorization`; an answer is stored only without `Set-Cookie`, `private`,
   `no-store`, `Vary: Cookie` or `Vary: *`, and only with its own freshness
   (`max-age`, `s-maxage`, `Expires`) or a path rule with `cache.mode: ttl`.
   `cache.default_ttl_seconds` must be 0 in site mode.
4. **Sites are served directly**: every edge that has the service answers its
   domains; no lookup, no redirect to `<edge>.<edge_domain>` (cookies and
   same-origin requests would break). Zone routes for a site service are
   refused.
5. Optional managed DNS per service, `delivery.dns` (same type as zone DNS):
   one A/AAAA set per domain with the edges that serve the site now; an edge
   that is offline, held, draining, in maintenance or unsupported leaves the
   set and comes back when it is serving again. An empty set is never
   written.
6. **No build that lacks site delivery serves a site, and none serves it as
   files.** The site travels in `guarded_services` with `requires:
   ["site_delivery"]`; builds before v47 ignore it, builds v47 to v50 refuse
   it (503), v51 builds before S1 refuse it too. The controller refuses
   `mode: site` until the edge step is built (`siteBuilt`).
7. The upstream Host is the endpoint's `host_header` (or URL host) as today,
   or the client's Host with the new endpoint flag `host_from_client: true`.
   A flag, not a value of `host_header`: builds before v51 check `host_header`
   as a host name and would reject the whole snapshot.
8. WebSocket and any other `Upgrade`: 501, reason `upgrade_unsupported`.
9. Migration 19 ships with the first site feature, so a controller before
   v51 cannot open the database and deliver a site as files.

## 2. What the code does today (1.5.0)

| Fact | Where |
|---|---|
| Only GET and HEAD, and a CORS preflight when `cors` is set; others 405 `Allow: GET, HEAD` | `checkMethod` (`publish/pipeline.go`) |
| Origin requests get an allow-list of headers: cache key headers, and for uncached requests `Range`, `If-Range`, `If-None-Match`, `If-Modified-Since`; never `Cookie`, `Authorization`, `Origin` | `outHeaders` (`publish/proxy.go`) |
| `X-Forwarded-For` is set to the client address, `X-Forwarded-Host` to the client's host, `X-Forwarded-Proto` to the listener; incoming ones are never read | `outHeaders` |
| Upstream Host: `host_header`, else the URL host | `Proxy` request building (`proxy.go`) |
| Answers: allow-list of headers, no `Set-Cookie`; origin security headers only with `headers.origin_security: pass` | `storedHeaders`, `relayedHeaders` |
| Only 200 to GET is stored; `no-store`, `private`, `Set-Cookie`, `Vary` outside `key_headers` are not stored; `default_ttl_seconds` applies to answers without freshness | `freshness`, `Proxy.download` |
| `Vary: Origin` does not block storing, because `Origin` is never forwarded (v47 7.3) | `freshness`, `fillShareable` |
| A zone host name is answered by lookups with 307 to `<edge label>.<edge_domain>`; edges accept these names through `NodeService.edge_hosts` | `routing.Lookup.answer`, `routing.Build` |
| An edge also answers a service's own `domains`, whether or not DNS points there | `Edge.serve`, `Edge.tableFor` |
| ACME HTTP-01 is answered on the HTTP listener before routing, for domains of services delivered to the edge (`ClusterSnapshot.challenges`) | `Edge.serve` |
| Zone DNS keeps A/AAAA of lookups and edge hosts; held or draining edges keep their record | `internal/dnsrecords`, table `dns_managed_records` |
| A service the edge cannot serve safely is answered 503 and keeps its paths: `NodeService.Needs` against the edge's built features | `Edge.protectable` |
| Services whose `Needs` is not empty travel as `guarded_services` | `ClusterSnapshot.MarshalJSON` |

## 3. Requests in site mode

Steps 1 to 20 of the edge features contract (section 3) keep their order.
Site mode changes step 6 (methods), adds 6a (upgrade) and 16a (body), and
changes what step 17 sends and relays. ACME (step 2) stays before everything,
so an application's own `/.well-known/acme-challenge/` is never reached.

| # | Step | Site mode |
|---|---|---|
| 6 | method | `GET HEAD POST PUT PATCH DELETE OPTIONS` pass; others 405 with `Allow: GET, HEAD, POST, PUT, PATCH, DELETE, OPTIONS`, reason `method`. With `cors` set, a preflight is still answered by the edge (step 13); every other OPTIONS goes to the origin. |
| 6a | upgrade | a request with an `Upgrade` header (WebSocket, `h2c`, anything) answers **501** `not_implemented`, details `reason: upgrade_unsupported`, message "this edge does not pass WebSocket or other protocol upgrades". Not counted as usage. |
| 16a | body | `Content-Length` above `max_body_bytes`: **413** before the origin is asked, reason `body_too_large`. A chunked body is counted while it streams; at the limit the origin request is aborted and the client gets 413 unless the origin already answered. No byte arrives for `SiteBodyIdleTimeout` (60 s): 408, reason `body_timeout`. Bodies are never buffered whole, never decompressed, never logged. |
| 17 | content | section 3.1 to 3.4, then section 4 |

### 3.1 Request headers to the origin

Every end-to-end request header is forwarded, in both cacheable and
pass-through requests, **except**:

- hop-by-hop: `Connection` and the names it lists, `Keep-Alive`,
  `Proxy-Connection`, `Proxy-Authenticate`, `Proxy-Authorization`, `TE`,
  `Trailer`, `Transfer-Encoding`, `Upgrade` (already refused);
- headers that claim a client or a host: `Forwarded`, every `X-Forwarded-*`,
  `X-Real-IP`, `X-Client-IP`, `True-Client-IP`, `X-Host`, `X-Original-URL`,
  `X-Rewrite-URL`;
- Eridian's own: `Eridian-*`, `X-Eridian-*`;
- the signature parameters of signed links, from the query (as today).

Then the edge sets, **always overwriting** what the client sent:
`X-Forwarded-For` = the client address (never appended), `X-Forwarded-Host` =
the client's host without port, `X-Forwarded-Proto` = `http` or `https` of
the listener. `Cookie`, `Authorization`, `Origin`, `Referer`, `Accept*`,
`Content-Type`, `If-*`, `Range` and custom headers pass. `Accept-Encoding`
of a cacheable request follows edge features 6.4 (the edge asks the origin
the way it does today); of a pass-through request it is the client's.
Request trailers are dropped. The query is forwarded as received, except
that a cacheable request follows `cache.query` as today.

### 3.2 Host sent upstream

| Endpoint | Host |
|---|---|
| default | URL host (as today) |
| `host_header: "app.internal"` | that value (as today) |
| `host_from_client: true` | the client's `Host`, as the edge accepted it (one of the service's domains, lower case, without port) |

`host_from_client` is allowed only in site mode, only on upstream endpoints,
and not together with `host_header` (`invalid_argument`, field
`origin.endpoints[i].host_from_client`). TLS to the upstream keeps verifying
the URL host (SNI = URL host), not the client's host.

### 3.3 Answer headers to the client

Every end-to-end header of the origin is relayed, **except** hop-by-hop
headers (and names in the origin's `Connection`), and headers the edge owns:
`X-Cache*`, `X-Eridian-*`, `Eridian-*`, and `Age` on answers from the cache.
`Set-Cookie` is relayed, each one as sent. `Location` and cookie attributes
(`Domain`, `Path`) are not rewritten; an origin that names its internal host
there needs `host_from_client` or its own configuration.

Origin security headers (`Content-Security-Policy`, `X-Frame-Options`, ...)
are relayed in site mode whatever `headers.origin_security` says: an
application needs its own policy. Use `headers.remove` to drop one. The
preview notes it (`site_origin_security`) when `origin_security` is `drop`.
Then `headers` (set, remove, HSTS), rules and CORS apply on top, in the order
of edge features 7.1. `headers.set` still cannot name `Set-Cookie`.

Streamed answers (Server-Sent Events, long polling, chunked downloads) are
relayed as they arrive, without buffering.

### 3.4 Endpoints, fail-over, health

- A GET, HEAD or OPTIONS without body fails over to the next endpoint as
  today (connection error, timeout, 5xx).
- Any other request (a body, or POST, PUT, PATCH, DELETE) goes to the next
  endpoint only when its connection failed before a byte of the request was
  written. After that the origin's answer, a 5xx too, is relayed; a timeout
  is 504. A request is never sent twice.
- `timeout_seconds` counts from the last body byte to the answer headers.
- Passive health in site mode counts connection errors, timeouts, 502, 503
  and 504; other 5xx are the application's answers.

## 4. Cache rules in site mode

The service needs `cache` for any caching, as today. Without `cache` every
request passes through.

### 4.1 May a request use the cache?

Only if **all** hold: method GET or HEAD; no `Cookie` header (any value, also
empty); no `Authorization` header; no path rule with `cache.mode: bypass`
matches. Otherwise it is a **pass-through request**: it neither reads an
entry nor makes one, never joins the fill of another request, is never
announced to cache sync and never written to a share. `X-Cache: BYPASS`.

### 4.2 May an answer be stored?

Only if the request could use the cache (4.1) **and** the answer:

- is 200 (or a negative-cache status, 4.4);
- has no `Set-Cookie`;
- has no `Cache-Control` `private`, `no-store` or `no-cache`;
- has no `Vary` naming `Cookie`, `Authorization` or `*`, and no other `Vary`
  name outside `cache.key_headers` (`Accept-Encoding` as today). The v47
  exception for `Vary: Origin` does not hold in site mode, because `Origin` is
  forwarded;
- has freshness: `s-maxage`, `max-age` or `Expires` from the origin, **or**
  the first matching path rule has `cache: {mode: ttl}`. An answer without a
  cache header is **not** stored in site mode. `default_ttl_seconds` must be
  0 (`invalid_argument`, field `cache.default_ttl_seconds`), so
  `override_origin` cannot be set either (it needs a default TTL).

A rule with `mode: ttl` overrides the origin's `max-age` as in files mode
(edge features 11.2), but never `Set-Cookie`, `private`, `no-store`,
`no-cache` or the `Vary` rules above. Stale-while-revalidate and
stale-if-error apply to stored entries as today.

### 4.3 Cache key

The files-mode key (service ID, origin digest, path, query, key headers)
plus, in site mode, the **scheme**, and the **host** when any endpoint has
`host_from_client`. Purge matches by path across hosts and schemes.
`cache.key_headers` still refuses `Cookie` and `Authorization`.

### 4.4 Negative cache, purge, sync, share

- `cache.negative` (404 and redirects) follows 4.1 and 4.2 except the
  freshness rule: its own TTLs apply, but an answer with `Set-Cookie`,
  `private`, `no-store` or `Vary: Cookie` is not kept, and a cookie request
  neither reads nor writes it. A 302 to a login page for a cookie-free
  request can be kept for `redirect_ttl_seconds`; leave it 0 unless that is
  wanted.
- Purge: unchanged, by path.
- `cache.sync` (v42): only stored entries are announced. The announcement
  carries `scheme` and, with `host_from_client`, `host`, so the receiver
  computes the same key (new optional fields of the peer announce, S1).
- `cache.share` (v43) is refused in site mode (`invalid_argument`, field
  `cache.share`): a share holds one file per path.

## 5. Direct serving, DNS and certificates

### 5.1 Direct serving and zones

An edge that has a site service answers its `domains` itself, as it does for
every service today. Site services get no zone route, no edge host names and
no lookup. Rules on the controller (package S3):

| Write | Answer |
|---|---|
| Zone route for a site service (create or update) | 422 `failed_precondition`, field `service_id`, reason `site_mode` |
| Service to site mode while zone routes name it | 422 `failed_precondition`, field `delivery.mode`, reason `site_has_zones`, details `zone_ids` (comma-separated) |
| Site service with a domain that is a zone's `hostname` | 409 `conflict`, field `domains[i]`, reason `zone_hostname`, details `zone_id` |
| Zone route whose `hostname` is a domain of a site service | 409 `conflict`, field `hostname`, reason `site_domain`, details `service_id` |
| Site domain one label below a zone's `edge_domain` (it could be an edge host name) | 409 `conflict`, field `domains[i]`, reason `edge_domain`, details `zone_id` |
| Zone route whose `edge_domain` has a site domain one label below it | 409 `conflict`, field `edge_domain`, reason `site_domain`, details `service_id` |
| Two services with `delivery.dns` share a domain | 409 `conflict`, field `domains[i]`, reason `domain_dns_owner`, details `service_id` |

Other services may share a site's domain on a longer prefix (for example a
share service on `/static/`), as today. The preview warns
(`site_domain_shared`) when such a service is not delivered to every edge the
site's DNS lists, because there the site would answer those paths.

### 5.2 Managed DNS of site domains

`delivery.dns` has the type of zone DNS (`ZoneDNS`: `provider_id`, `ttl`,
`adopt`, `families`), the same DNS providers (`dns_provider`, kind `eridian`
included) and the same ownership and conflict rules as zone DNS
(`docs/dns-contract.md`, operator guide section 5). Differences:

- **Names**: every domain of the service. **Values**: the public addresses
  (A; AAAA with `families: dual`, the default) of the **eligible edges**:
  target state `serving` for the service (approved, delivery active, not in
  maintenance, member, supports site delivery), online by the controller's
  offline rule, with a known public address of the family. The service's
  `targets` (sites, groups, nodes) decide which edges can be eligible.
- An edge that goes offline, is held, drains, enters maintenance, is
  excluded or becomes unsupported leaves the set in the next pass; it comes
  back when it is serving again. A pass runs on every such change and at
  least every `ZoneDNSInterval` (5 min). Zone DNS keeps held edges; site DNS
  does not, because here DNS is the only routing.
- **Never an empty set**: when no edge is eligible, the records keep their
  last values, state `kept`, alert `service_dns_no_edge`.
- TTL default **60** (`DefaultSiteDNSTTL`), `MinDNSTTL` to `MaxDNSTTL`.
  Clients may use a removed address for up to the TTL plus resolver caching;
  drain an edge for longer than that before stopping it.
- The provider's zones must cover every domain (`invalid_argument`, field
  `delivery.dns.provider_id`, as `checkDNS` does for zones). Adopting with a
  provider of kind `eridian` needs `dns.edit` (dns contract 21 revision 3).
- Storage: `dns_managed_records` rows with `owner_kind = 'service'`,
  `zone_id` = the service ID, `role = 'site'` (migration 19). Record lists
  show the sets with owner `service`, `owner_ref` the service ID, read-only.
- Status `GET /api/v1/services/{id}/dns` (`eridian.service_dns_status/v1`,
  like the zone status), adopt `POST /api/v1/services/{id}/dns/adopt` with
  `eridian.zone_dns_adopt/v1`. Records are removed when the service is
  deleted, leaves site mode or drops `delivery.dns`; a domain removed from
  the service loses its records.
- Alerts (source `service_dns`, subject the service, key
  `<kind>:<service ID>`): `service_dns_conflict`, `service_dns_error`,
  `service_dns_no_edge`.

### 5.3 Certificates

Managed HTTP-01 keeps working for a site domain: the CA fetches
`http://<domain>/.well-known/acme-challenge/<token>` from an address in the
site's DNS; those edges are serving, so the service is delivered to them and
the challenge is in their snapshot (`challenges` go to every edge the service
is delivered to, a superset of the DNS set). The edge answers it on its HTTP
listener before routing, also for a site that listens on `https` only, and
also with `tls.redirect_http`. Port 80 must reach `edge.listen` on every edge
in the DNS set. DNS-01 is unchanged. S3 tests both with the site DNS.

## 6. Mixed versions

| Reader | What it does with a site service |
|---|---|
| edge before v47 | does not read `guarded_services`: not served |
| edge v47 to v50 | reads it, finds `site_delivery` in `requires`, which it does not have: 503 "this edge does not support site_delivery"; its paths are not left to a shorter prefix |
| edge v51 before S1 (`siteBuilt` false) | derives `site_delivery` from `delivery` (`NodeService.Needs`): 503 as above |
| edge v51 with S1 | serves it |
| any v51 reader, unknown `delivery.mode` or `delivery` of another type | `unreadable_settings`: that service 503, the snapshot is kept |

- The controller puts `site_delivery` in `requires` (`EdgePolicy.Requires`),
  and `ClusterSnapshot.MarshalJSON` adds it to the wire form of any site
  service that lacks it, so even a caller that forgot cannot make an older
  edge serve the site as files.
- `site_delivery` is not a protection: no `allow_unprotect`, no guarded
  prefixes, no `edge_decides`. But `EdgePolicy.Supports` leaves the site out
  of snapshots, cache sync candidates and DNS for edges known to lack it, and
  they show target state `unsupported`, `missing: ["site_delivery"]`.
- Preview: no edge would serve the site = error, reason `unsupported`, field
  `delivery.mode`; some edges lack it = warning naming them (the existing
  `supportProblems`, because the feature is in `requires`).
- Until S1 sets `siteBuilt`, every write of `mode: site` (create, update,
  draft preview, rollout) is refused: 422 `failed_precondition`, field
  `delivery.mode`, reason `feature_not_built`, details `feature:
  site_delivery`.
- Controller downgrade: migration 19 (section 9).
- Upgrade order: controller, then edges; then switch services to site mode.

## 7. Existing features in site mode

| Feature | Site mode |
|---|---|
| Access rules (IP, country) | apply to every method, before the origin is asked |
| Rate limit | applies; every request counts, POST included |
| Signed links | apply to every request, POST included, and the signature parameters are removed before the origin; allowed, but the preview warns (`site_signed`): the pages' own requests for scripts and API calls need signatures too |
| CORS | as today when `cors` is set: the edge answers preflights and owns `Access-Control-*`; never `Access-Control-Allow-Credentials`, so **CORS with credentials stays unsupported**. Without `cors`, the origin's `Access-Control-*` headers pass unchanged (the origin decides). A same-origin app needs no CORS |
| Headers | apply to every answer (3.3); `origin_security` has no effect |
| Compression | only stored entries get variants, as today; pass-through answers are relayed as the origin encoded them, with the decoding rule of edge features 6.4; the edge never compresses a pass-through answer |
| Path rules | redirect, headers, `cache: bypass` and `cache: ttl` apply (4.2) |
| Negative cache | 4.4 |
| Access log | applies; `method` shows POST and the others; new field `request_bytes`; still never a query string, cookie, `Authorization`, `Set-Cookie`, request or answer body, or any other header |
| Guarded prefixes | unchanged |
| Cache sync | 4.4; cache share refused |

## 8. API

### 8.1 Fields

```jsonc
{
  "origin": { "kind": "proxy", "endpoints": [
    { "name": "app", "kind": "upstream", "url": "https://app.internal:8443",
      "host_from_client": true }                       // new, site only
  ] },
  "cache": { "default_ttl_seconds": 0, "max_ttl_seconds": 86400 },
  "delivery": {                                        // new
    "mode": "site",                                    // files | site
    "max_body_bytes": 33554432,
    "dns": { "provider_id": "dnsp_...", "ttl": 60, "adopt": false, "families": "dual" }
  }
}
```

`delivery` is on `ServiceRequest`, `Service` and `NodeService`
(`Delivery *ServiceDelivery`, outside `EdgeFeatures`); the copies in
`ServiceRequest.Service`, `ToNodeService` and both `specOf` carry it
(`ServiceDelivery.Clone`). `host_from_client` is on `OriginEndpoint`.

### 8.2 Limits, defaults and errors

| Field | Default | Rule (`invalid_argument` with this field unless said) |
|---|---|---|
| `delivery` | absent = files | `{}` and `{mode: files}` are stored as absent |
| `delivery.mode` | `files` | `files` or `site` |
| `delivery.max_body_bytes` | 33554432 (32 MiB) in site mode | 1024 to 1073741824; only in site mode |
| `delivery.dns` | absent | only in site mode; `provider_id` a `dnsp_` ID, `ttl` 0 (= 60) or 30 to 86400, `families` `dual` or `ipv4` (fields `delivery.dns.*`) |
| site needs `origin.kind: proxy` | | field `origin.kind` |
| site needs upstream endpoints | | field `origin.endpoints[i].kind` |
| `cache.default_ttl_seconds` | | must be 0 in site mode |
| `cache.share` | | refused in site mode |
| `origin.endpoints[i].host_from_client` | false | site only; upstream only; not with `host_header` |

Writes beyond validation: 409 and 422 of section 5.1; 422
`feature_not_built` and `unsupported` of section 6. Edge answers: 405
`method`, 408 `body_timeout`, 413 `body_too_large`, 501 `upgrade_unsupported`,
503 "this edge does not support site_delivery"; origin failures 502 and 504
as today.

### 8.3 Delivery and heartbeat

| Type | Field | Meaning |
|---|---|---|
| `NodeService` | `delivery` | the setting; edges never reject a snapshot for it (`validateEdgeDelivery` does not check it) |
| `NodeService` | `requires` | gains `site_delivery` |
| `EdgeReport.features` | | gains `site_delivery` when S1 is built |
| peer cache announce | `scheme`, `host` | 4.4 (S1) |

### 8.4 New endpoints

| Route | Permission | Purpose |
|---|---|---|
| `GET /api/v1/services/{id}/dns` | `service.read` | `eridian.service_dns_status/v1` |
| `POST /api/v1/services/{id}/dns/adopt` | `service.edit` (+ `dns.edit` for kind `eridian`) | take over one conflicting record (`eridian.zone_dns_adopt/v1`) |

Both use `CheckCustomer` like the other service routes.

## 9. Defaults, migration, version

- Contract **v51**; additive within `v1`. `api/v1/testdata/v50` is the
  decoder of release 1.5.0 (commit f5a8ebd, `tools/apicopy`), used to prove
  section 6.
- Migration **19** `site_delivery`: `dns_managed_records.owner_kind TEXT NOT
  NULL DEFAULT 'zone'` (`zone` or `service`). It also blocks a controller
  downgrade (`store.migrate` refuses a newer schema): a v50 controller
  would read a site service, drop `delivery` and deliver it as files. The
  migration is in S0 so that it ships with the first release that can store
  `mode: site`.
- Services need no migration (JSON resources).
- Snapshot hashes of services without `delivery` do not change (`omitempty`;
  the existing golden and wire tests pass unchanged).
- Console: a new service defaults to files mode. API and MCP add no
  defaults.

## 10. Permissions, audit, console, MCP, docs

**Permissions.** `service.edit` for `delivery`; `dns.edit` additionally as in
8.4. **Audit.** `service.updated` `changed_fields` names `delivery`; new
`service.dns_adopted`. Never cookies, bodies or header values.

**Console (S2).** Service editor:

| Field | Control |
|---|---|
| Delivery mode | select: Files (download CDN), Site (web application) |
| Largest request body | select: 1, 8, 32 (default), 128, 512 MiB, 1 GiB |
| Endpoint "send the visitor's host name" | checkbox per upstream endpoint, disabled with a host header |
| Managed DNS | checkbox; DNS provider as a searchable combobox of `GET /api/v1/dns-providers`; TTL select 60, 300, 3600; families select; adopt checkbox |
| Cache | in site mode hide default TTL and "override origin", and explain 4.2 in one sentence |

Service page: DNS status table (name, type, wanted, found, state) with Adopt
on conflicts; target state `unsupported` with the server link; zone editor
leaves site services out of its service picker and shows 409 reasons by
field. Playwright on desktop and mobile widths for every new control.

**MCP (S4).** `eridian_delivery_draft_save`: partial field `delivery`
(`mode` enum, `max_body_bytes`, `dns`), endpoint `host_from_client`; `clear`
accepts `delivery`. New tool `eridian_delivery_site_dns` (`service.read`;
action `adopt` with confirmation, `service.edit`). Parity tool count +1.
Guide: new topic `site-mode.md`; update `publishing.md`, `proxy-origins.md`,
`certificates.md`, `global-zones.md`, `troubleshoot-delivery.md`.

**Docs (S5).** `architecture.md` section and wire rows, `operator-guide.md`
(site mode section beside zone DNS), `console-data-contract.md`,
`console-parity.md`, `mcp-delivery.md`.

## 11. Tests

| Package | Must be shown |
|---|---|
| S0 | absent, `{}` and `{mode: files}` give the v50 JSON; validation table; `Needs`; wire split; the **v46 and v50 decoders** (1.1.14, 1.5.0) do not serve a site, also when `requires` was forgotten; unreadable `delivery` refuses one service; copies (reflection tests); an edge without site delivery answers 503; `feature_not_built` on create, update, preview, rollout |
| S1 | every method; 405 TRACE; 501 Upgrade; 413 by length and chunked; 408; `Cookie`/`Authorization` forwarded; `Set-Cookie` relayed and never stored; forged `X-Forwarded-*` overwritten; every 4.1/4.2 case (cookie request with a cached entry present gets the origin's answer; anonymous answer without cache headers not stored; `Vary: Cookie`; `private`; rule ttl); key with host and scheme; POST never retried after a byte was written; SSE relayed unbuffered; access log has no cookie or query; files services unchanged (`BenchmarkEdge`, existing tests) |
| S2 | Playwright desktop and mobile: mode select, body select, provider combobox, DNS status, adopt, 409 messages |
| S3 | 5.1 table; DNS: add, remove on offline/held/drain/maintenance, back, never empty (`kept`), conflict, adopt, kind `eridian`; HTTP-01 on an https-only site |
| S4 | schema enums, parity count, guide topics |
| S5 | **tools/flowtest 20** (site): SPA + `/api` fixture origin with POST login and session cookie, logged-in GET, anonymous asset cached, cookie request not cached, 413, 405, 501, host from client. **tools/flowtestnet 20a**: site DNS through the mock provider with an edge stopped, held and back; `-old-edge PATH` (1.5.0) refuses the site with 503 |

## 12. Build plan and file ownership

S0 is merged first. After S0, the API types and the files S0 changed are
closed; a package that needs a change there sends a small commit to the S0
owner.

| Package | Content | Owns | Needs |
|---|---|---|---|
| **S0** Contract | this document, types, validation, gating, migration 19, v50 decoder | `api/v1/site_delivery.go`, the `delivery`/`host_from_client` parts of `api/v1/service.go`, `origin.go`, `edge_delivery.go`, `edge_features.go`, `dns.go`; `publish/site.go` (constant only), `features.go`, `edgepolicy.go`, `edgeproblems.go` (`unbuiltProblems`), `resolve.go`, `draft.go`; `mcpdelivery/services.go` (`specOf`); `store/migrate.go` (19); `api/v1/testdata/v50` | — |
| **S1** Edge | sections 3, 4, 7 on the edge; preview notes `site_signed`, `site_origin_security`; flips `siteBuilt`; adds `FeatureSite` to `EdgeFeatureList` and fixes the tests that count it (`TestBuiltFeatures`, `TestUnbuiltSettingsRefused`, `TestEdgeFeatureGolden`) | `publish/site.go` and new `publish/site_*.go`; hooks in `pipeline.go` (`checkMethod`), `proxy.go` (`outHeaders`, relay, `freshness`, key), `cachesync.go` (announce), `accesslog.go` (`request_bytes`) | S0 |
| **S2** Console | section 10 console | `web/src/delivery/site/*`, the delivery parts of `serviceModel.ts`, `Services.tsx`, `api.ts`; zone editor picker | S0; DNS panel needs S3 routes |
| **S3** Direct serving, DNS, certificates | sections 5.1 to 5.3 | `internal/dnsrecords/site*.go`, `rows.go` (`owner_kind`); `routing/service.go` (zone conflicts); new `publish/sitedomains.go` (service-side conflicts, `site_domain_shared`); `acmedns/records.go` (owner `service`); routes in `roles/controller` | S0 |
| **S4** MCP, guide | section 10 MCP | `internal/mcpdelivery/site.go`, `edge_features.go` draft fields, `mcpguide/topics/*`, parity test | S0; tool needs S3 routes |
| **S5** Flow tests, docs | sections 10 docs, 11 flows | `tools/flowtest*`, `docs/*` except this file | S1, S3; ends last |

Merge order when several are ready: S1, S3, S2, S4, S5. Release rule: an edge
reports `site_delivery` only when S1 is built; the controller refuses `mode:
site` until then.

## 13. Left out, and why

| Left out | Why |
|---|---|
| WebSocket and other upgrades | needs a second relay path and connection accounting; 501 is explicit |
| Caching requests that carry cookies (ignore-list of cookie names) | one wrong name leaks a session to everybody |
| Rewriting `Location`, `Set-Cookie` `Domain`, or bodies | hides origin mistakes; `host_from_client` covers the usual case |
| Retrying or buffering bodies for fail-over | a POST could run twice |
| CORS with credentials | same-origin apps do not need it; wrong settings expose sessions |
| Site mode through zones and lookups | cross-host redirects break cookies and same-origin requests |
| Object storage origins and cache share in site mode | one file per path cannot hold answers that depend on host and scheme |
| `default_ttl_seconds` in site mode | pages without cache headers are often personal |
| Per-path body limits, gRPC, request trailers | not asked for; can come later |

## 14. Risks

1. **Analytics cookies** on every request make every request pass-through, so
   the cache does nothing. Documented; serve static assets from a cookie-less
   path or domain.
2. **Unkeyed headers.** An origin that varies on a header without `Vary`
   poisons the cache for everyone. The strip list of 3.1 covers the known
   host and path override headers; the docs say to send `Vary`.
3. **DNS failover is not instant**: up to the TTL plus resolver caching.
4. **Load**: POST floods reach the origin; use rate limits and access rules.
5. **Old edges** of a mixed fleet do not serve the site at all; preview and
   target state say so. Upgrade edges first.
6. **One Host for TLS and HTTP**: with `host_from_client` the origin sees the
   client's host but the edge verifies the URL host's certificate; an origin
   behind a name-based proxy must accept that.

## 15. Changes made by S0

| Where | Change |
|---|---|
| `api/v1/site_delivery.go` (new) | `DeliveryMode`, `ServiceDelivery` (`Site`, `Clone`, `need`), `normalizeDelivery`, `Service.validateDelivery`, `FeatureSite = "site_delivery"`, limits, `SiteMethods`, `ServiceDNSStatus`, `ZoneDNSRoleSite`, `ZoneDNSKept`, alert constants |
| `api/v1/service.go` | `Delivery` on `Service`, `ServiceRequest`, `NodeService`; normalized in `ServiceRequest.Service`; checked in `Service.Validate` |
| `api/v1/origin.go` | `OriginEndpoint.HostFromClient` and its endpoint checks |
| `api/v1/edge_delivery.go` | `Needs` adds `site_delivery` (or `unreadable_settings`); `MarshalJSON` puts it in the wire `requires`; an unreadable `delivery` is dropped like the v47 settings |
| `api/v1/edge_features.go` | `Text` and `EdgeFeatureField` know `site_delivery` (not in `EdgeFeatureList` yet, S1) |
| `api/v1/dns.go` | record owner `service` |
| `publish` | `siteBuilt = false` (`site.go`) in the registry; `EdgePolicy.Requires` adds `site_delivery`; `unbuiltProblems` refuses `mode: site`; `ToNodeService` and `specOf` copy `delivery` |
| `mcpdelivery/services.go` | `specOf` copies `delivery` |
| `store/migrate.go` | migration 19 |
| `api/v1/testdata/v50` | decoder of release 1.5.0 |
| `publish/edgepolicy_test.go` | `TestEveryFieldIsCopied` sets `delivery` (files; it checks every request field is set) |
| `mcpmodules/parity_fields_test.go` | `omitted` entries `delivery.*` and `origin.endpoints[].host_from_client` for the service and draft routes (`siteUntilS4`); S4 adds the inputs and removes them (the test then reports them stale) |

## 16. Changes after the pre-release review (1.6.0)

- 3.1: also dropped from client requests: any header that is `X-Forwarded-*`
  after `_` is read as `-`, and `X-Real-IP`, `True-Client-IP`,
  `CF-Connecting-IP`, `X-Cluster-Client-IP`, `Forwarded`, `X-Original-Host`,
  `X-Original-URL`, `X-Rewrite-URL`, `X-HTTP-Method-Override`.
- 4.1: a request whose `Connection` header lists one of the service's
  `key_headers` is pass-through (the origin would not get the header the key
  was built from).
- 3: an HTTP/3 GET or HEAD without `Content-Length` counts as having no body.
- 5.2: rows of a service that exists but cannot be decoded or validated are
  left alone. An edge without a public address of a family does not count for
  that family; the last set is kept only when the domain would otherwise have
  no records in any family.
- Open, not fixed in 1.6.0: origin write stall has no timeout; cache key has
  no host without `host_from_client`; only `Cookie` and `Authorization` make a
  request pass-through; any 5xx on a fill counts against the endpoint; a
  hand-made record equal to the wanted set becomes managed; `/healthz` is the
  edge's.
