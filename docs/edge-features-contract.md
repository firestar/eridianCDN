# Edge features contract (v47)

Shared design for seven edge features, so several people can build them in
parallel: compression, response headers and CORS, negative caching, signed
URLs, access rules and rate limits, path rules, access logs.

Status: approved and built on release 1.1.14 (P0 and packages A to I); flow
tests and docs are package J. Section 2 describes 1.1.14. Code is named by
function, not by line. Where the code differs from the first draft, this text
was corrected; section 20 lists the changes.

Contents: 1 decisions, 2 today, 3 pipeline, 4 protection and mixed versions,
5 API, 6 to 12 features, 13 unknown fields and lost protection, 14 defaults
and migration, 15 permissions, audit, MCP, console, docs, 16 tests, 17 build
plan, 18 left out, 19 risks.

## 1. Decisions in short

1. All settings are optional objects on the service. Absent = today's
   behaviour. One contract bump: v46 to **v47**.
2. One request pipeline, one file per feature. P0 builds the skeleton with
   no-op steps; every later package fills in its own file.
3. **A protected service never travels in a field an old edge reads.** It is
   sent as `guarded_services`, not `services`. An old edge does not know the
   field, so it does not serve the service. This holds also when the
   controller does not know the edge's version, and after an edge downgrade.
4. **A protected path cannot leak through a shorter prefix.** Another service
   on the same domain with prefix `/` would otherwise answer `/private/`.
   Such parents get `guarded_prefixes` and refuse those paths.
5. Compression uses stored variants made in the background by one worker,
   never per request. gzip and brotli; no zstd.
6. The negative cache is in memory only, so junk 404 paths cannot fill disks.
7. Signed URLs: HMAC-SHA256 over service ID, expiry, scope, path, IP and
   query. Two active keys. Keys are held in edge memory only.
8. Rate limits are per edge and per address, and are described that way.
9. Unknown request fields are reported in every write answer; well-known
   wrong names such as `deny_ips` are refused.
10. Removing a protection needs an explicit flag, so an old script that
    writes the service back cannot remove it by accident.

## 2. What the code does today

| Fact | Where |
|---|---|
| Order: snapshot, SNI check (421), ACME, route, method (405), suspended (403), gate (503), counters, HTTPS redirect, prefix redirect, content | `publish.Edge.serve` |
| Longest prefix wins among services **bound to this listener and delivered to this edge**; otherwise the next shorter one answers | `Edge.serve`, `Edge.tableFor` |
| A share with invalid exclusions is not served (fail closed) | `Edge.tableFor` |
| For 10 s after a drain or maintenance arrives new requests are still served; hold, approval, policy lifetime and protection never wait | `Edge.gate`, `control/drain.go` |
| Usage counts only requests that passed the gates | `Edge.serve`, `Edge.Usage` |
| Share files: `http.ServeContent`, ETag = size and mtime; no Cache-Control | `Edge.serveFile`, `Edge.writeEntity` |
| Cache key: service ID, origin digest, path, query, key headers | `cacheKey` |
| An encoded slash in a path of an upstream origin stays one: `a%2Fb` and `a/b` are two objects with two entries; everything else is handled decoded | `proxy_path.go` |
| Purge matches the stored request path and purge mark, in decoded and encoded form, and a folder with its index document | `purged`, `purgeForms` |
| Only 200 is stored; other statuses are relayed every time | `Proxy.download` |
| Objects found too large or not cacheable are remembered for 10 minutes; their requests skip the fill | `proxy_large.go` |
| An endpoint is healthy once a body arrived in full, not at its headers; a fill whose body breaks off goes on with the next endpoint | `Proxy.fetch`, `originBody` |
| A client that closed its sending side still gets its answer: origin requests use `originContext(r)`, never `r.Context()` | `originContext` |
| When an origin breaks off while an answer is relayed, the handler panics with `http.ErrAbortHandler`; deferred functions still run | `Proxy.relay` |
| Response headers are an allow-list without CSP, HSTS, X-Frame-Options, Referrer-Policy | `storedHeaders`, `relayedHeaders` |
| `Vary: Origin` makes an answer uncacheable; `Vary: Accept-Encoding` is ignored | `freshness`, `fillShareable` |
| `Content-Encoding` is stored and sent to every client, whatever it accepts | `storedHeaders`, `Proxy.serveCached` |
| The edge never asks an origin for compression | `originnet.go` |
| Origins get the client IP in X-Forwarded-For; an incoming one is never read | `outHeaders` |
| Lookups redirect with path and raw query unchanged | `routing.Lookup.answer` |
| Lookups answer 404 when no edge's index lists the file, 405 for OPTIONS | `Lookup.answer`, `Lookup.chooseFor` |
| Snapshots are written to disk on the node and reused after a restart | `control.Agent.initLocked`, `Agent.apply` |
| Origin keys are never in snapshots; edges fetch them, memory only | `api/v1/origin_credentials.go`, `internal/nodesettings` |
| The geolocation file goes only to lookups with a global zone | `control.needsGeoIP` (P0 adds edges with country rules) |
| Heartbeats carry at most 16 capabilities, kept in controller memory only | `api/v1/peerset.go` |
| Unknown JSON fields are ignored | `apiv1.Decode` |
| A database from a newer build is refused | `store.migrate` |

**Are geolocation databases on edges today?** No. Only lookups run
`geoip.Node` (`internal/roles/lookup/lookup.go:39`).

## 3. Request pipeline

Steps run in this order. A step answers and stops, or passes on.

| # | Step | Answer when it stops | File (owner) |
|---|---|---|---|
| 1 | snapshot, SNI = Host | 404, 421 | `edge.go` (exists) |
| 2 | ACME HTTP-01 on the HTTP listener | 200 | `edge.go` (exists) |
| 3 | route: longest prefix | 404 | `edge.go` (exists) |
| 4 | guarded prefix of another service | 403 `path_protected` | `pipeline.go` (P0) |
| 5 | start the access-log record | | `accesslog.go` (G) |
| 6 | method: GET, HEAD, or a CORS preflight | 405 | `pipeline.go` (P0) |
| 7 | suspended | 403 | `edge.go` (exists) |
| 8 | gate, plus: unknown `requires`, keys or country database missing | 503 | `gate()` (P0) |
| 9 | IP and country rules | 403 | `access.go` (E) |
| 10 | rate limit | 429 | `ratelimit.go` (E) |
| 11 | in-flight counter; usage is counted by the step that answers, or after step 15 | | `edge.go` (exists) |
| 12 | HTTP to HTTPS redirect | 308 | `edge.go` (exists) |
| 13 | CORS preflight | 204 | `cors.go` (B) |
| 14 | service prefix redirect `/p` to `/p/` | 308 | `edge.go` (exists) |
| 15a | signed service: path with an encoded slash or a dot segment in any spelling (9.2) | 403 `encoded_slash`, `dot_segment` | `pipeline.go` (P0) |
| 15 | signature check; signature parameters removed | 403 | `signedurl.go` (D) |
| 16 | path rule match; redirect rule | 30x | `rules.go` (F) |
| 17 | content: share file, or proxy with negative cache | | `edge.go`, `proxy.go`, `negcache.go` (C) |
| 18 | variant or decoded body | 503 (6.4) | `compress.go` (A) |
| 19 | response headers, when the status is written | | `headers.go` (B) |
| 20 | finish the access-log record | | `accesslog.go` (G) |

Why this order:

- ACME is before every rule, so certificates renew behind any deny list.
- Refused requests (403 and 405 of steps 4 to 9 and 15, 429, and 503 without
  keys) count neither as customer usage nor in the edge's request telemetry,
  as with gates today. An attack must not use up a customer's quota. What is
  answered before the signature check (steps 12 to 14) does count.
- The signature is checked before path rules, so a redirect rule reveals
  nothing. Steps 12 to 14 reveal only configuration.
- Headers come last so that CORS, HSTS and custom headers are also on
  errors. Without CORS headers a browser script cannot read a 403. For that
  `wrapHeaders` wraps the writer right after step 5 and acts when the status
  is written. Only the refusals of steps 1 to 4 are outside it.

### Function boundary (written by P0)

```go
// internal/publish/pipeline.go
type reqState struct {
    edge    *Edge
    kind    apiv1.ListenerKind
    host    string
    rt      *route          // rt.svc, rt.rules (compiled settings), rt.needs
    query   string          // raw query without eri_ parameters
    rawQuery string         // as received; only for same-service redirects
    expires time.Time       // zero: request is not signed
    rule    *compiledRule   // nil: none matched
    reason  string          // refusal reason, for the log
    rec     *logRecord      // nil: logging off
}
func (st *reqState) clientAddr(r *http.Request) netip.Addr // RemoteAddr only, unmapped

// Each step reports true when it answered the request.
func (e *Edge) checkAccess(w http.ResponseWriter, r *http.Request, st *reqState) bool
func (e *Edge) checkRate(w http.ResponseWriter, r *http.Request, st *reqState) bool
func (e *Edge) preflight(w http.ResponseWriter, r *http.Request, st *reqState) bool
func (e *Edge) checkSignature(w http.ResponseWriter, r *http.Request, st *reqState) bool
func (e *Edge) applyRule(w http.ResponseWriter, r *http.Request, st *reqState) bool

// Wrappers and content.
func (e *Edge) startLog(w http.ResponseWriter, r *http.Request, st *reqState) (http.ResponseWriter, func())
func (e *Edge) wrapHeaders(w http.ResponseWriter, r *http.Request, st *reqState) http.ResponseWriter
func (e *Edge) writeEntity(w http.ResponseWriter, r *http.Request, st *reqState, ent *entity)

// Part of the gate (503): why the service cannot be protected now.
func (e *Edge) signingReady(rt *route) string
func (e *Edge) accessReady(rt *route) string

// Hooks inside the content steps.
func (e *Edge) writeVariant(w http.ResponseWriter, r *http.Request, st *reqState, ent *entity) bool         // A, in writeEntity
func (e *Edge) relayDecoded(w http.ResponseWriter, r *http.Request, st *reqState, resp *http.Response) bool // A, in relay
func passthroughEncoding(r *http.Request, svc *apiv1.NodeService) string                                  // A, in outHeaders
func (p *Proxy) sweepVariants(svcs map[string]*apiv1.NodeService)                                          // A, in tick
func (e *Edge) originHeaders(st *reqState, h http.Header, names []string) http.Header                      // B, cached and relayed
func varyIgnored(name string) bool                                                                         // B, freshness and fillShareable
func (p *Proxy) serveNegative(w http.ResponseWriter, r *http.Request, st *reqState, key negKey) bool        // C, in Proxy.serve
func (p *Proxy) negativeGet(key negKey, svc *apiv1.NodeService) (negEntry, bool)
func (p *Proxy) negativePut(key negKey, svc *apiv1.NodeService, reqPath string, ep apiv1.OriginEndpoint, resp *http.Response) bool // C, in download
func (p *Proxy) negativeDrop(cacheKey string)                                                              // C, in download
func (st *reqState) bypassCache() bool                                                                     // F, in Proxy.serve
func ruleFreshness(rule *compiledRule, pol *apiv1.CachePolicy, h http.Header, now time.Time) (time.Duration, bool) // F, in download

// Compiled once per snapshot in tableFor; each feature has its compileX.
func compileEdge(sv *apiv1.NodeService, warn func(error)) (*edgeRules, error)
```

An error in a protecting setting keeps the service in the table and answers
503. Dropping it, as invalid exclusions do, would leave its paths to a shorter
prefix. An error in another setting switches that feature off and is logged.

`negativePut` runs before the requests that wait for the same fetch go on, so
they find the entry. It gets the endpoint, because a 403 and a 404 of object
storage are relayed differently.

On the controller each feature has `previewX(in *previewInput)` for its own
preview warnings, and `saveChecks` (`features.go`) for checks on every write:
`checkURLKeys` (D) and `checkRuleLoops` (F).

`entity` holds the open file, name, modification time, size and a **body
identity** (`entity.identity`) that changes with every new body. Its headers
(ETag, content type, encoding) are already in the response. `serveFile` and
`serveCached` both end in `writeEntity`.

Writers from the inside out: the connection, log, headers, `countingWriter`.
A wrapper must implement `Unwrap` and keep `ReadFrom`, or sendfile is lost;
`hookWriter` does both and runs a function right before the header is written.
`TestPipelineKeepsSendfile` checks it. A step for a service without the
feature must not allocate (`BenchmarkEdge`).

The decision functions behind steps 4, 9, 15 and 16 are pure (settings and
request facts in, decision out). The controller's check endpoint (section 11)
runs the same code.

## 4. Protection and mixed versions

### 4.1 Which features protect

| Protecting (an edge without it must not serve) | Not protecting (an old edge serves without it) |
|---|---|
| `signed_urls`, `access_rules`, `country_rules`, `guarded_prefixes` | `compression`, `headers`, `cors`, `negative_cache`, `path_rules`, `rate_limit`, `access_log` |

Rate limits are in the second group on purpose. They limit load; they do not
hide content. Removing servers from delivery because they cannot limit load
would raise the load on the rest. The preview warns instead.

`NodeService.requires` lists the protecting features the service needs. A v47
or later edge that finds a name it does not know refuses that service (503,
"this edge does not support <name>"). Future protecting features need no new
mechanism. The edge also derives the list from the settings it knows, so a
controller that forgot `requires` leaks nothing. An edge does not reject a
snapshot because of edge settings it cannot read; that would stop updates of
every other service. It refuses the one service: decoding adds
`unreadable_settings` to its `requires`. It also refuses a service that
requires a protection whose settings are missing.

### 4.2 On the wire

`ClusterSnapshot` gets `guarded_services`, the same type as `services`. In
memory, `Services` stays the complete list, so its many readers do not change.
Only the JSON form splits it:

- `MarshalJSON` writes services with a non-empty `requires`, or with a
  protecting setting, to `guarded_services`, the rest to `services`.
- `UnmarshalJSON` joins them, sorted by service ID.
- `Validate` runs on the joined list.

The persisted `snapshot.json` uses the same methods (`Agent.apply`), so:

- An old edge that is sent a v47 snapshot ignores the unknown field. The
  service is not delivered there and is not served.
- A v47 edge downgraded to an older build reads its stored snapshot and does
  not serve the protected services either, even while the controller is away.

Checking the version on the controller alone is not enough: it cannot cover
the downgrade, and capabilities are lost on a controller restart.

### 4.3 What the controller also does

Safety does not depend on this part. It keeps placement, routing and status
correct.

- Heartbeat gets `edge` {`features`, `geoip_sha256`, `log_dropped`}. It is a
  new object, not more `capabilities`, because older controllers refuse a
  heartbeat with more than 16 of those.
- Table `control_node_edge` keeps the last report. A node never heard from is
  treated as supporting everything; the wire split keeps that safe.
- For a node known not to support a needed feature, `NodeServicesWith`,
  `routing.Build` and `CacheSyncCandidates` leave the service out. All three
  use one function, `publish.EdgePolicy.Supports(sv, node)`; so do placement,
  previews and rollouts. The policy holds the guarded prefixes and the
  reports, because `requires` depends on other services.
- A heartbeat of an edge without the `edge` object means "none of the
  features", not "unknown".
- A change of reported features marks snapshots dirty when some service needs
  the feature. Otherwise the first heartbeats after a controller upgrade
  would rebuild every snapshot many times. Counters such as `log_dropped`
  and another version of a loaded database do not count. A rebuild that fails,
  also while it is stored, is repeated.
- New target state `unsupported`: "this server runs a version without signed
  URLs; upgrade it".

### 4.4 Preview, publish and rollout

| Situation | Result |
|---|---|
| No edge would serve the protected service | preview **error**, field of the feature; publish refused |
| Some edges lack support | preview **warning** with their names; publish allowed; they stop serving when their stage is released |
| A zone would lose every edge of its site | the existing `checkRoutes` rule applies |
| A setting this build has no step for | **error**, also on a direct write |
| An edge lacks a non-protecting feature | warning |
| Country rules, and an edge has not loaded the database | error until it has (section 10.3) |

**Only problems that the change adds are errors.** What the stored version has
already (no edge supports the feature, a server still loads the database) is
a warning, so that another setting, such as one more `deny_ips` entry or the
description, can still change; the edges refuse what they cannot protect in
any case. A new protection, or a server added while it loads the database, is
a new problem. **A rollback is never refused** for `unsupported` or
`country_database_loading`: it may restore protection.

A change is refused when it gives an edge more than 2000 different signing
keys (`too_many_signing_keys`), because the edge would reject the whole
snapshot. Both versions of a service in a staged rollout count.

In a staged rollout, edges not yet released keep the previous spec
(`Rollouts.Effective`). **A new protection is complete only when the rollout
is complete.** The console and the MCP publish preview must say so:
`ServicePreview.protection` {added, removed} names the settings, and
`RolloutPlan.warnings` has the sentence for a plan with more than one stage. A
rollout that adds protection preselects "all at once".

A node that receives nothing counts as applied. Rollout status shows
`unsupported` for nodes that lack the feature (`progress.unsupported`). They
do not hold the rollout.

### 4.5 Guarded prefixes

Services A (`/`, public) and B (`/private/`, signed) share a domain. Today A
answers `/private/x` in three cases: the edge does not hold B; B is only on
HTTPS and the request is HTTP; B is not a target there (`Edge.serve`).

Rule: for each service, the controller lists the prefixes of protected
services that share a domain and have a longer prefix below its own, in
`NodeService.guarded_prefixes`. The edge answers 403 when the chosen service
has a guarded prefix that covers the path.

- Match without regard to letter case, because Windows edges find files that
  way. Unicode letters count too (`foldPath`).
- Match the **decoded** path, and the folder without its slash (`/private`).
  `/%70rivate/x`, `/private%2Fx` and `/PRIVATE/x` are all refused, although an
  upstream origin sees `%2F` as another object: refusing too much is safe
  here. `//private/x`, `/a/../private/x`, `\` and control characters are
  refused by the path check before content is looked at.
- Some origin servers read `/private;x/`, `/private./`, `/private::$DATA/` or
  `/x/..;/private/` as `/private/`. A service with guarded prefixes refuses
  these, too, and dot segments in every spelling of 9.2. A name that is only
  encoded twice (`/%2570rivate/`) is another name. Services without guarded
  prefixes are not affected. Path rules match the path as text: they protect
  nothing, and a rule never overrides an origin's `no-store` or `private`.
- On Windows a file also opens by its short name (`PRIVAT~1`). The edge serves
  a file only under its own name, in any letter case, and checks share
  exclusions with the names on disk. This costs one lookup per path segment,
  not a directory listing.
- Computed from **all** stored services: before `HoldRefusedCredentials`, so a
  held service still guards its path, and also from records that are not
  valid. During a rollout the old and the new spec count together.
- A non-empty list adds `guarded_prefixes` to `requires`. So **old edges lose
  the parent service too.** The preview names the service and the servers.
  Advice: upgrade edges first.
- Unpublishing B exposes the path through A again; see section 13.3.

The same share published by another service on another domain is not covered.
The preview warns when an unprotected service serves the same share folder or
a folder above or below it, or when `cache.share` writes protected content
into a share that a service publishes.

### 4.6 Lookups

Lookups do not check signatures, addresses or limits. The edge decides, always.

- Keys go only to edges that serve the service, so a lookup cannot verify.
- Client and lookup may talk over IPv4 while client and edge use IPv6. Two
  decision points would sometimes disagree.

A lookup must not reveal which files exist, though, or block a redirect rule
for a path without a file. `NodeRoute.edge_decides` is set when the service
has signed URLs, access rules or a redirect rule. Where the lookup would
answer 404 for a missing, hidden or excluded file, it then picks among all
serving edges, as it does for proxy routes. One difference stays: 503 when
only unavailable edges hold a file.

An older lookup ignores the field: protected content stays safe, but the
lookup reveals whether a file exists (307 or 404), and redirect rules for
missing files do not work through zones. Lookups report `edge_decides` in
`heartbeat.lookup`, and the preview warns about those that do not
(`lookup_unsupported`).

Lookups add CORS headers (section 7.3). They are not rate limited.

## 5. API

All fields below are on `ServiceRequest`, `Service` and `NodeService`, with
`omitempty`: the three embed one struct, `EdgeFeatures`. Error fields use the
JSON path, for example `access.deny_ips[2]`. An empty object is stored as
absent, unless it has a required field: `"signed_urls": {}` is an error, not
an unprotected service. The copies in `ServiceRequest.Service`,
`ToNodeService` and both `specOf` functions (publish, mcpdelivery) carry all
of them; reflection tests check that.

### 5.1 Service fields

```jsonc
{
  "compression": { "mode": "gzip_br" },            // off | gzip | gzip_br
  "headers": {
    "origin_security": "pass",                     // drop | pass (proxy only)
    "hsts": { "max_age_seconds": 86400, "include_subdomains": false },
    "set": [ { "name": "Cache-Control", "value": "public, max-age=300" } ],
    "remove": [ "X-Robots-Tag" ]
  },
  "cors": {
    "origins": [ "https://app.example.com" ],      // or [ "*" ]
    "allow_headers": [ "Range" ],
    "expose_headers": [ "Content-Range" ],
    "max_age_seconds": 600
  },
  "signed_urls": { "key_ids": [ "scred_..." ], "max_lifetime_seconds": 604800 },
  "access": {
    "deny_ips": [ "203.0.113.0/24" ], "allow_ips": [],
    "allow_countries": [ "DE", "AT" ], "deny_countries": [],
    "unknown_country": "deny"                      // deny | allow
  },
  "rate_limit": { "requests": 600, "window_seconds": 60 },
  "rules": [ {
    "name": "old-docs",
    "match": { "kind": "prefix", "path": "/docs/v1/" },
    "redirect": { "to": "/docs/v2/", "status": 308, "keep_rest": true, "keep_query": true }
  }, {
    "name": "assets",
    "match": { "kind": "suffix", "path": ".js" },
    "cache": { "mode": "ttl", "ttl_seconds": 86400 },
    "headers": { "set": [], "remove": [] }
  } ],
  "access_log": {
    "enabled": true, "client_ip": "truncated",     // full | truncated | none
    "retention_days": 7, "max_total_bytes": 268435456
  },
  "cache": { "negative": { "not_found_ttl_seconds": 30, "redirect_ttl_seconds": 300 } }
}
```

### 5.2 Limits, defaults and errors

| Field | Default when the object is given | Limits |
|---|---|---|
| `compression.mode` | `off` | known set |
| `headers.origin_security` | `drop` | known set; `pass` needs a proxy origin |
| `headers.hsts.max_age_seconds` | required | 0 to 63072000; needs the https listener |
| `headers.set`, `headers.remove` | empty | 32 each; name is an HTTP token of at most 64 bytes; value 1 to 2048 printable ASCII bytes; no duplicates; not forbidden (7.1) |
| `cors.origins` | required | 1 to 32; `*` alone, or `scheme://host[:port]` in lowercase without path; `null` refused |
| `cors.allow_headers`, `expose_headers` | empty | 32 each; HTTP tokens; no `*` |
| `cors.max_age_seconds` | 600 | 0 to 86400 |
| `signed_urls.key_ids` | required | 1 to 2; stored credentials of kind `edge.url_signing`; at most 2000 different keys on one edge (`too_many_signing_keys`) |
| `signed_urls.max_lifetime_seconds` | 604800 | 60 to 31536000 |
| `access.*_ips` | empty | 256 each; address or CIDR, stored masked; `/0` and duplicates refused; an allow list that is given but empty is refused, here and for countries |
| `access.*_countries` | empty | ISO 3166-1 alpha-2 from a built-in list, plus XK (Kosovo in geolocation data); only one of allow and deny |
| `access.unknown_country` | `deny` with an allow list, `allow` with a deny list | known set; needs a country list |
| `rate_limit.requests` | required | 1 to 1000000 |
| `rate_limit.window_seconds` | required | 1, 10 or 60 |
| `rules` | empty | 50; unique names of 1 to 64 characters; each has `redirect`, `cache` or `headers` |
| `rules[].match.path` | required | up to 1024 bytes; prefix and exact start with the service prefix |
| `rules[].cache.ttl_seconds` | required for `ttl` | 1 to the policy's `max_ttl_seconds`; needs `cache` |
| `access_log.client_ip` | `truncated` | known set |
| `access_log.retention_days` | 7 | 1 to 90 |
| `access_log.max_total_bytes` | 268435456 | 16 MiB to 4 GiB, per service and edge |
| `cache.negative.not_found_ttl_seconds` | 0 (off) | 0 to 3600 |
| `cache.negative.redirect_ttl_seconds` | 0 (off) | 0 to 86400 |

A service whose v47 fields exceed 64 KiB as JSON is refused. Snapshots are
read with an 8 MiB limit (`Agent.Exchange`).

### 5.3 Delivery fields

| Type | New field | Meaning |
|---|---|---|
| `NodeService` | `requires` | protecting features needed (4.1) |
| `NodeService` | `guarded_prefixes` | paths it must refuse (4.5) |
| `ClusterSnapshot` | `guarded_services` | wire form only (4.2) |
| `ClusterSnapshot` | `url_keys` [{`id`, `revision`}] | references, never keys |
| `ClusterSnapshot` | `geoip` (exists) | now also on edges with country rules |
| `NodeRoute` | `edge_decides`, `cors` | 4.6, 7.3 |
| `Heartbeat` | `edge` | 4.3 |
| `ControlResponse` | `edge_log_ops` | log reads (12.4); only to edges reporting `access_log` |
| `TargetState` | `unsupported` | 4.3 |

`url_keys` is part of the snapshot hash (`buildMode`). `edge_log_ops` has its
wake condition in `Service.Exchange`, next to `share_file_ops`.

### 5.4 New endpoints

| Route | Permission | Purpose |
|---|---|---|
| `POST /api/v1/services/{id}/signed-links` | `service.edit` | create a link (9.5) |
| `POST /api/v1/services/{id}/edge-check` | `service.read` | explain what an edge would do (11.4) |
| `GET /api/v1/services/{id}/access-log` | `service_log.read` | files per edge |
| `GET /api/v1/services/{id}/access-log/content?node_id=&file=` or `&tail=N` | `service_log.read` | download, or the last N lines (1 to 1000) |
| `POST /node/v1/url-keys` | node mTLS | keys for `url_keys` |
| `PUT /node/v1/edge-log-ops/{id}/content`, `POST .../result` | node mTLS | answers to log reads |

All `/api` routes use `CheckCustomer` like the purge API.

## 6. Compression (package A)

### 6.1 Approach

The first request gets the uncompressed body at once and queues a job. One
background worker writes a compressed **variant** to disk. Later requests get
the variant from disk with a known length. Cost per object is paid once, and
no request waits for compression.

- Store: a second `diskCache` in `<data_dir>/edge/variants`, at most 10% of the
  edge cache size, at least 64 MiB, least recently used first.
- Key: SHA-256 of service ID, **body identity**, encoding and encoder version.
  For a proxy entry the identity is the body file name, which is new for every
  stored body (`cache.go:246`); for a share file it is path, size and mtime.
- Purge needs no change. A variant is only looked up after its base entry was
  found valid. A purged or refreshed base has another identity, so the old
  variant is never served again. The purge sweep also drops variants by path
  and mark, so purged content leaves the disk.
- Cache sync and cache to share keep carrying the original body only.

### 6.2 What is compressed

- Types, fixed list: `text/*`, `application/javascript`, `json`,
  `manifest+json`, `xml`, `wasm`, any `+json` or `+xml`, `image/svg+xml`,
  `font/ttf`, `font/otf`.
- Size 1 KiB to 8 MiB. Status 200. No `Content-Encoding` yet. Not
  `Cache-Control: no-transform`. A variant that saves less than 5% is
  remembered as "not useful" and not stored.
- gzip level 6 (standard library), brotli quality 5 with a small window.
- **Proxy answers that are not cached are not compressed by the edge.** With
  compression on, the edge instead forwards a normalized `Accept-Encoding`
  (`br, gzip` as accepted) on uncached passthrough and relays what the origin
  chose. Fills into the cache still ask for the plain body. In a service with a
  cache policy every request for an object that may not be stored (`no-store`) is
  such a fill, so these answers stay uncompressed; a `bypass` rule or a service
  without a cache policy avoids that.

### 6.3 Negotiation and HTTP rules

- Parse `Accept-Encoding` with q-values, `*` and `identity`. `q=0` excludes.
  Highest q wins; on a tie `br`, then `gzip`. No header: plain body.
- `Vary: Accept-Encoding` on every answer of a compressible type, compressed
  or not.
- ETag of a variant: the base tag with `-gzip` or `-br` before the closing
  quote; a weak tag stays weak. A base without ETag gets one from its body
  identity. So a 304 always refers to the bytes the client has.
- **Range requests always get the plain body**, and variants say
  `Accept-Ranges: none`. An `If-Range` with a variant's tag does not match, so
  the client gets a full answer and never a mix of two encodings.
- HEAD gives the same headers as GET, including the variant's length.
- `If-None-Match` works on the variant's own tag. Revalidation with the origin
  uses the base tag, which is what is stored.

### 6.4 Origins that always compress (always on)

An origin may send `Content-Encoding: br` whatever the client accepts, and the
edge stores it. The edge decodes such a body when it can and must. **An
upgrade must never make a file fail that loads today**, so in every other case
the body goes out unchanged, with the label the origin gave it. The edge never
answers 406.

It decodes when all of this holds, for every proxy service:

- the encoding is `gzip` (`x-gzip`) or `br`, alone;
- the answer is a complete 200;
- the file is not itself an archive or a compressed file: the path does not end
  in `.gz`, `.tgz`, `.br` or `.zst` (`.svgz` is an image that browsers need
  decoded), and the type is not `application/gzip`, `x-gzip`, `x-tar`,
  `x-gtar` or `x-brotli`;
- the client's `Accept-Encoding` excludes the encoding but not the plain body,
  and, with compression off, names another coding, such as `gzip, deflate`
  for a `br` body.

| Case | Answer |
|---|---|
| Client accepts the encoding | unchanged |
| Archive or compressed file | unchanged for every client, compression on or off: decoding would change the file and its checksum |
| No coding named (no or empty `Accept-Encoding`, `identity` as wget sends it, `identity;q=1, *;q=0`), compression off | unchanged: these clients load the stored bytes today |
| The same, compression on | counts as "plain only": decoded |
| `zstd`, `deflate`, `aws-chunked`, `utf-8`, unknown or combined encodings | unchanged |
| 206 of an encoded body, 404 and other statuses | unchanged. Chrome asks for media with `identity;q=1, *;q=0` and `Range`; a refusal would break mislabelled videos |
| `Range` with an `If-Range` that does not match | a complete 200, so decoded |
| The first block cannot be decoded (wrong label, broken) | unchanged; at most 1 MiB is kept until then |
| No memory for the decoder within 2 s (6.5) | compression off: unchanged; on: 503 |
| The encoded body is larger than the limit below | unchanged |

- A decoded answer has no `Content-Length`, `Accept-Ranges: none`, and the
  ETag with `-identity`.
- When a later block is broken, the connection is broken off, so the body
  never looks complete.
- Decoding streams with fixed memory and stops at 1 GiB, or at
  `max_object_bytes` if that is larger.
- `Vary: Accept-Encoding` is on every 200 and 206 with a `gzip` or `br` body
  that some clients get decoded, also with compression off, and on the 304s
  the edge makes for them. Other caches would store the wrong form otherwise.
- HEAD gives the same headers as GET. One exception: for an uncached answer
  HEAD has no body, so it cannot see that a label is wrong.

### 6.5 CPU, memory and safety

- One worker. After each job it sleeps three times as long as the job took, so
  it uses at most a quarter of one CPU. Queue of 64; when full, the request is
  just served uncompressed.
- Edges run on servers with 0.5 GiB of memory (t3a.nano). A benchmark in package A must show peak
  extra memory below 32 MiB; reduce the brotli window if not.
- Decoders share 64 MiB, of which one service may use at most 44, so there is
  always room for the largest decoder of another one. Each is charged the most
  it can hold before it is made (`decode_memory.go`): brotli its window, which
  the stream names (1 KiB to 16 MiB), plus 3 MiB for tables that a stream of
  1.3 KB can fill; gzip 192 KiB. That is, for one service and for the edge:
  14 and 21 brotli decoders with the smallest window, 6 and 9 with 4 MiB, 2
  and 3 with 16 MiB, or 234 and 341 for gzip. What is kept of a body until it
  is known to decode counts too.
- A client that takes no block (32 KiB) for 2 minutes, or in all more than 10
  minutes plus a second per 4 KiB, loses its decoder: the connection is broken
  off. Time spent waiting for the origin does not count.
- Double compression cannot happen: encoded bodies are never queued.
- BREACH needs a secret and attacker input in one compressed answer. The edge
  only compresses cached bodies, which are the same for everyone, and never
  forwards cookies or authorization to the origin (`proxy.go:284-286`). For
  passthrough the origin decides. The docs say: do not enable compression at
  an origin for pages that mix secrets with request input.

### 6.6 Dependency

`github.com/andybalholm/brotli` (pure Go), for encoding and decoding. zstd
would need a second module (the standard library has none), so it is not cheap
to add. It stays out; a new `mode` value can add it later.

## 7. Response headers and CORS (package B)

### 7.1 Custom headers

Order at write time: stored or file headers, `origin_security`, service
`remove`, service `set`, rule `remove`, rule `set`, CORS, HSTS, signed-URL
Cache-Control. `set` replaces. They apply to content and redirects, not to
error bodies the edge writes itself; CORS and HSTS apply to all answers.

Forbidden in `set` and `remove`: hop-by-hop headers, `Content-Length`,
`Content-Type`, `Content-Encoding`, `Content-Range`, `Accept-Ranges`, `ETag`,
`Last-Modified`, `Vary`, `Date`, `Age`, `Location`, `Set-Cookie`, `Alt-Svc`,
`WWW-Authenticate`, `Retry-After`, `Strict-Transport-Security` (use `hsts`),
`Access-Control-*` (use `cors`), `X-Cache*`, `X-Eridian-*`, and `remove` of
`X-Content-Type-Options`. `Cache-Control` is allowed: share services send none
today, and it affects browsers only, not the edge cache.

### 7.2 Security headers from the origin

`pass` relays `Content-Security-Policy` and its report-only form,
`X-Frame-Options`, `Referrer-Policy`, `Permissions-Policy` and the three
`Cross-Origin-*-Policy` headers.

- They are always **stored** with new entries and sent only with `pass`.
  Entries cached before the upgrade lack them until they are fetched again.
  The preview says: purge to apply this to cached pages now.
- If they are larger than 8 KiB together they are not stored, because cache
  sync refuses headers above 16 KiB (`api/v1/cachesync.go:44`).
- Default is `drop`. Passing them on upgrade could break a site, for example
  with a CSP written for another host name. New services in the console
  preselect `pass`.

**HSTS.** With `pass` and no `hsts` setting, an origin's HSTS is reduced to its
`max-age`: `includeSubDomains` and `preload` could lock hosts the origin does
not own. HSTS is sent only on HTTPS answers. The preview warns when max-age is
over one day for the first time, when `include_subdomains` is on, and when
HTTP does not redirect. To undo it, publish `max_age_seconds: 0`. There is no
`preload` field.

### 7.3 CORS

With `cors` set, the edge owns all `Access-Control-*` headers and drops the
origin's. Without it nothing changes (the origin's allow-origin passes).

- `*`: answer `*`. List: echo the exact origin when it is listed, and send
  `Vary: Origin` on every answer. Origins not listed get the content without
  CORS headers. No credentials support, since the edge strips cookies.
- Internal cache is not split: headers are added when sending. `Vary: Origin`
  from the origin server no longer blocks storing, because the edge never
  forwards `Origin`. Change `freshness` and `fillShareable` together
  (`proxy.go:220`, `cachesync.go:206`).
- Preflight = OPTIONS with `Origin` and `Access-Control-Request-Method`.
  Answered at the edge with 204 and `GET, HEAD`; requested headers are allowed
  only when all are listed. Never sent to the origin. Other OPTIONS: 405.

**Zones and origin lists do not work together.** A lookup answers with a
redirect to another host. After such a cross-origin redirect browsers send
`Origin: null`, which no list can match (checked with Chrome 151, for the
preflight, too). Only a page on the zone's own host keeps its origin. So:

- `NodeRoute.cors` makes the lookup answer preflights and add CORS headers to
  its redirects; without that the browser stops at the redirect.
- With `*`, zones work. With a list, the preview warns: "browsers reaching
  this service through zone X send Origin: null; use *, or point the domain
  at the edges".
- The edge never treats `null` as listed. Any page can produce it.

Docs must say that CORS tells browsers what scripts may read. It is not
access control.

## 8. Negative caching (package C)

- 404 and 410 for `not_found_ttl_seconds`; 301 and 308 for
  `redirect_ttl_seconds`. Not 302, 307 or 403. A 403 from object storage is
  shown as 404 (`proxy.go:579`) but may be a credential fault, so it is not
  kept.
- The origin's `no-store`, `private` or `Set-Cookie` prevents it. A shorter
  origin max-age wins; a longer one does not extend the setting.
- **Memory only:** at most 1024 entries per service, 8192 per edge and 16 MiB
  of bodies; bodies over 64 KiB are not kept. Junk paths push out other
  negative entries of the same service and touch neither the disk nor good
  entries. A restart empties it.
- Junk paths still reach the origin once each. Only a rate limit helps there.
- Key: cache key plus request host and scheme. The origin sees both
  (`proxy.go:306-311`) and may build `Location` from them. A shared entry
  could send HTTPS clients to HTTP, or one domain's clients to another.
- `Location` is passed unchanged, only from upstream endpoints, as today.
- Lookup order: normal entry first, then negative entry. A stored 200 removes
  the negative entry of its key, and a stored negative answer the expired 200,
  redirects included. Requests waiting on the same fetch use its result.
- Purge: entries keep path and purge mark and use `purged()`.
- Cache sync and cache to share ignore them. Share metadata allows only status
  200 (`cacheshare.go:174`), and older members would refuse others.
- Answers say `X-Cache: HIT` and `Age`, and count as hits.

## 9. Signed URLs (package D)

### 9.1 Scope

Signing covers a whole service. To protect one folder, publish it as its own
service with a longer prefix; 4.5 closes the gap that would leave. A list of
protected paths inside one service would be a second way to do the same.

### 9.2 Format

Parameters: `eri_exp` (Unix seconds), `eri_prefix` (optional), `eri_ip`
(optional), `eri_sig`. The names are reserved when `signed_urls` is set.

Signature = base64url without padding of HMAC-SHA256(key, message). Message =
these seven values joined with one line feed (0x0A), no trailing one:

```
eridian-url-v1
<service ID>
<eri_exp>
path | prefix
<path> or <prefix>
<ip, or empty>
<query, or empty for prefix>
```

- **Path** is the percent-decoded UTF-8 request path including the service
  prefix. A **prefix** starts with the service prefix and ends with `/`.
- **No encoded slash.** Since 1.1.14 `/a%2Fb` and `/a/b` are two objects of an
  upstream origin, but both decode to the path that is signed, so one
  signature would open both. A service with `signed_urls` refuses every
  request path with `%2F` (403, reason `encoded_slash`), before it looks at
  the signature. Objects with a slash in a name cannot be served signed.
  Creating a link (9.5) refuses such paths, too. A `%252F` is an ordinary
  name with a percent sign and is signed as decoded once.
- **No dot segments, in no spelling.** `/media/show/..;/other` starts with the
  signed folder `/media/show/`, but Java servers, Windows servers and proxies
  that decode once more read it as `/media/other`. A signed service refuses
  (403, reason `dot_segment`) every path with a segment that is `.`, `..` or
  only dots once a `;parameter`, `:stream`, `?`, `#`, spaces or control
  characters are cut off, also when it is encoded again (up to three times), in
  overlong UTF-8, `%u002e`, full-width characters or with `\` as the slash
  (`urlsign.HasDotSegment`). Such links cannot be made either. A name such as
  `a..b`, `..a` or `v1..` is ordinary.
- **Query** (path links) is the raw query split at `&`, without pieces whose
  name starts with `eri_`, in the given order, joined with `&`. No decoding or
  sorting. Changing or adding a parameter breaks a path link. For prefix links
  the query is not signed.
- **IP**: an IPv4 address, or for IPv6 the /64 as `2001:db8:1:2::/64`.
- The host is not signed, because a lookup sends the client to another host.
  The service ID takes its place, so a link never works on another service.
- Paths with bytes below 0x20 or 0x7F are refused, so values cannot shift
  between lines.

Test vectors. Key bytes 00 to 1f (base64url
`AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8`), service
`svc_00000000000000000000000000`, expiry 1800000000:

| Link | `eri_sig` |
|---|---|
| path `/media/file one.mp4`, query `v=2` | `YCWemj_Mp4am64D6YT8IQIQDVMQGmu_hRZY11DI4PXU` |
| prefix `/media/show/`, IP `2001:db8:1:2::/64` | `RXdseLNXmd0h6Guei6kzUQicALOwbweW9PAf8quPtto` |

### 9.3 Check on the edge

1. Each `eri_` parameter at most once; no unknown `eri_` name.
2. Compute the signature with **every** key and compare with `hmac.Equal`,
   without stopping at the first match.
3. Only with a valid signature look at the rest: expiry, lifetime, prefix, IP.
4. Refuse with 403 `permission_denied`, `Cache-Control: no-store`, and
   `details.reason`: `signature_missing`, `signature_invalid`, `link_expired`,
   `link_too_long`, `link_wrong_address`.

Clock: a link works until `eri_exp` plus 60 seconds. There is no start time,
so a client or edge clock that is behind never blocks a fresh link.
`link_too_long` means expiry minus now is over `max_lifetime_seconds` (plus
60). This limits the damage of a signing application with a bug.

After the check the parameters are removed for cache key, origin request,
cache sync, cache to share and purge. All valid links share one cache entry.
`checkSignature` does this by setting `st.query`; `r.URL` is not changed.
Same-service redirects (steps 12 and 14, and folder redirects in `serveFile`)
use the query as received, so the signature is kept.

Answers get `Cache-Control: private, max-age=N`, where N is the smallest of
the existing max-age (300 without one) and the time left. `no-store` and
`no-cache` stay. `Age` is dropped. Otherwise a shared proxy could keep serving
after expiry.

### 9.4 Keys

- Stored credential kind `edge.url_signing` in `internal/secrets`, data
  `{"key": "<base64url, 32 to 64 bytes>"}`. Creating one needs a fresh
  password and MFA, as for the other kinds. The console generates the key in
  the browser and shows it once, because the customer's application needs it.
- Delivery copies the origin-credential path (`control/node_settings.go`,
  `FetchOriginCredentials`); references come from `control/urlkeys.go`:
  the snapshot has references only; the edge fetches with mTLS; the controller
  answers only IDs in that node's current snapshot. Held edges get none.
  Memory only, never on disk.
- Without its keys an edge refuses the service with 503, and lookups choose
  another edge. **An edge that restarts while the controller is unreachable
  cannot serve signed services until it is back.** Origin keys behave the same
  way.
- When signing is first turned on, an edge answers 503 for the moment between
  the snapshot and the key fetch. That is better than serving unsigned.
- Rotation: add key 2 and publish; switch the application; wait for old links
  to expire; remove key 1 and publish. Replacing the material of a key in use
  is refused, since it would break every link at once.
- A customer-scoped user may change other settings and reorder or remove key
  IDs, but adding a key ID needs infrastructure scope.

### 9.5 Creating links

- API: `eridian.signed_link_request/v1` {`path`, `query`, `scope`
  path or prefix, `expires_in_seconds`, `client_ip`, `host`} returns {`url`,
  `expires_at`}. The first key in `key_ids` signs. The host must be a domain
  or zone host of the service.
- Audit `service.link_created` with path, scope, expiry and actor. Never the
  URL or signature. The answer is `no-store`.
- Console: "Create link" on the service page. MCP:
  `eridian_delivery_signed_link`; its text says the URL gives access to anyone
  who has it.
- CLI: `eridian sign-url --service ID --key-file FILE --path /x --expires-in 1h`.
  Works offline. The key is read from a file or standard input, never from an
  argument, which other users could see in the process list.

```python
import base64, hashlib, hmac, time
from urllib.parse import quote

def signed_url(base, service, key_b64, path, ttl, query=""):
    key = base64.urlsafe_b64decode(key_b64 + "=" * (-len(key_b64) % 4))
    exp = str(int(time.time()) + ttl)
    msg = "\n".join(["eridian-url-v1", service, exp, "path", path, "", query])
    sig = base64.urlsafe_b64encode(hmac.new(key, msg.encode(), hashlib.sha256).digest())
    q = (query + "&" if query else "") + f"eri_exp={exp}&eri_sig={sig.rstrip(b'=').decode()}"
    return f"{base}{quote(path)}?{q}"
```

The docs carry the same in JavaScript and Go, each run in a test against the
vectors.

### 9.6 Limits to state in the docs

- Video players do not copy a prefix signature to segment requests by
  themselves; the page must add it. Signed cookies would solve this and are
  left out.
- An IP-bound link fails when the client's address changes, or when it reaches
  lookup and edge over different IP versions. Off by default.
- Links travel in history and `Referer`. Suggested header for signed HTML:
  `Referrer-Policy: same-origin`.
- The preview warns when a signed service listens on HTTP without a redirect.
- The origin itself is not protected by this.
- Logs: signatures never appear (section 12.2). Route tests take a signed path
  and must not keep `eri_sig` in events.

## 10. Access rules and rate limits (package E)

### 10.1 Order of the rules

1. In `deny_ips`: refuse (`address_denied`).
2. In `allow_ips`: allow, and skip the country rules.
3. `allow_ips` is set and there is no country list: refuse.
4. Country lists; an address without a country follows `unknown_country`
   (`country_denied`).

So `allow_ips` alone is an allow list; with countries it is a list of
exceptions. Answer: 403, `no-store`.

### 10.2 Client address

Only `RemoteAddr`, unmapped from IPv4-in-IPv6. `X-Forwarded-For` is never read
and there is no setting for it. **If a load balancer or proxy stands in front
of an edge, all clients share its address**; then these rules and limits must
not be used. The preview shows this as a note whenever they are set. HTTP/3
uses the address of the QUIC connection.

### 10.3 Country data on edges

- Edges with country rules get the same database as lookups, through the
  existing `geoip` reference and node download. The controller's "needed" test
  and refusal text change from "a global zone exists" to "or a service or
  draft has country rules" (`internal/geoip/controller.go:232-267`, `:654`).
- One `geoip.Node` per process, created in `roles.go` and shared by lookup and
  edge. New method `Country(addr)`: `Locate` fails for addresses without
  coordinates (`node.go:266-268`) and cannot be used.
- Cost per edge: about 130 MB of disk and one download of that size per
  monthly database, sent by the controller. It is memory-mapped, so it is not
  heap. 100 edges mean about 13 GB per month from the controller; the preview
  shows number of edges times size. Attribution (CC BY 4.0) must be shown
  next to the setting.
- **Loading before use:** snapshots carry the reference already when a *draft*
  with country rules selects the edge. The preview is an error ("3 servers are
  still loading the country database") until heartbeats report it. A direct
  `PUT` that adds country rules, or a server that is still loading, is
  refused with the same reason. The error says to save the change as a draft,
  since a refused write never starts the loading. Other changes of the service
  are not refused (4.4).
- **Without a database: fail closed.** The edge answers 503, not 403, and
  reports "not serving", so lookups choose another edge. An old database stays
  in use when a new one cannot be fetched. An address that is not in the
  database is a different case and follows `unknown_country`.
- IP-to-country data has errors, and VPNs avoid it. The docs must not call it
  a legal or licensing guarantee.

### 10.4 Rate limit

- Token bucket per service and client: IPv4 address or IPv6 /64. Capacity
  `requests`, refilled evenly over `window_seconds`. Each request costs one,
  including HEAD, ranges and 304.
- When the limit changes, the share a client has used of the old one counts as
  used of the new one: 10 of 60 become 17 of 100. Nobody waits because of the
  other window, and a change gives no second burst.
- 429 with `Retry-After` in whole seconds until one token is free, at least 1,
  and `no-store`; code `resource_exhausted` (`api/v1/errors.go:24`).
- Memory: 64 shards, at most 65536 buckets per edge, about 10 MB. When a shard
  is full, full (idle) buckets are dropped first, then the least recently
  used. Many attacking addresses can therefore reset someone's bucket, but
  cannot use up memory. Nothing survives a restart.
- Required wording in console, MCP and docs: "Counted on each server
  separately. A client that reaches three servers can make three times as many
  requests. This limits load; it is not DDoS protection."

## 11. Path rules (package F)

### 11.1 Matching

- Rules are tried in order; **the first match wins** and no other rule runs.
- `match.path` is compared with the decoded full request path, with letter
  case. `prefix`, `suffix` and `exact`; no patterns. An encoded slash counts
  as a slash here, so `/docs%2Fv1/x` does not avoid a rule for `/docs/v1/`. A
  redirect with `keep_rest` escapes the decoded rest again and therefore
  turns `%2F` into `/`. Path rules are not a protection.
- Matching uses the path before the index document is added.

### 11.2 Actions

- `cache.mode: bypass`: proxy only; neither read nor store; `X-Cache: BYPASS`.
- `cache.mode: ttl`: like `override_origin` with this TTL. `no-store` and
  `private` still win. It is applied when an entry is stored, so existing
  entries keep their old time; the preview suggests a purge.
- `headers`: as in 7.1, after the service's.
- `redirect`: 301, 302, 307 or 308, default 308. Cannot be combined with the
  other two. Sent with `Cache-Control: max-age=300`, or `no-store` on a signed
  service, so that a wrong permanent redirect can be corrected.

### 11.3 Redirect safety

- `to` is an absolute path, or an `https://` or `http://` URL without user
  name. Host and scheme come only from this setting, never from the request.
- `keep_rest` (prefix only) appends the path after the matched prefix, with
  leading slashes removed and escaped again. A result starting with `//` or
  `/\` is refused, so `/old//evil.example` cannot become another host.
- `keep_query` appends the query without `eri_` parameters.
- Loops: on save, each redirect whose target is a path or one of the service's
  domains is followed through the rules, up to 5 hops. Returning to a rule
  already used is an error on `rules[i].redirect.to`. A `keep_rest` target
  below its own match prefix is always an error. Loops through other sites
  cannot be found this way.

### 11.4 Test

`edge-check` takes {`draft_id` optional, `url`, `method`, `client_ip`,
`origin`, `accept_encoding`} and returns the expected status, the steps with
pass, stop or not used and a reason, the matched rule, cache decision and
headers. It runs the pure functions of section 3 on the controller, contacts
no edge and writes nothing. It covers rules, access, signature and CORS. It
does not cover rate limits, or whether the file exists, and says so.

Rules are not protecting. The preview warns when edges without `path_rules`
are targets, because clients then see different answers per edge.

## 12. Access logs (package G)

### 12.1 Writing

- Off by default. One JSON object per line in
  `<data_dir>/edge/logs/<service ID>/`. `current.jsonl` rotates at 16 MiB or at
  midnight UTC into `<start time>.jsonl.gz`.
- Requests go through a queue of 4096 to one writer. **Logging never delays or
  fails a request.** A full queue, a write error or a full disk drops lines and
  counts them (`log_dropped` in the heartbeat, and an alert).
- The oldest files go when the service exceeds `max_total_bytes` or
  `retention_days`. All logs of an edge stop at 2 GiB together. Writing pauses
  while less than 5% or 512 MiB of the disk is free, whichever is smaller.
- Logs of a service that is no longer delivered are deleted after its
  retention time; when logging is turned off, likewise.

### 12.2 Fields

`time`, `service_id`, `host`, `method`, `path` (decoded, at most 1024 bytes),
`status`, `bytes`, `duration_ms`, `cache`, `encoding`, `protocol`, `tls`,
`client_ip`, `country` (only when the edge has the database), `range`,
`referer_host`, `user_agent` (at most 256 bytes), `rule`, `refused` (reason).
Control characters from 0x7F on and invisible ones, such as those that turn the
text direction, are written as `\u202e`.

Never written: any query string, signatures, the full `Referer` (it may hold a
signed URL), cookies, authorization, other request headers. `truncated`
addresses are cut to IPv4 /24 and IPv6 /48. Requests for unknown hosts are not
logged, because they belong to no service.

### 12.3 Size

A line is about 350 bytes, so 100 requests per second write about 3 GB a day
before compression. The 256 MiB default holds hours, not days, on a busy
service. The console shows the oldest line it has. Logs stay on the edge;
network cost arises only when someone reads them.

### 12.4 Reading

- The controller sends `edge_log_ops` (list, read, tail) in the control
  response. The edge answers over its own connection, so this works in both
  reach modes. Copy the share file operation flow
  (`control/sharefiles.go:163-210`); bytes are streamed and never stored on
  the controller. Send these only to edges that report `access_log`.
- File names are checked against the edge's own listing, never used as a path.
- New permission `service_log.read`, because logs hold personal data:
  - owners and operators hold it, viewers do not;
  - it is customer-scopable, so a customer's operator reads only their own;
  - never a default grant of an API credential.
- Audit `service.access_log_read` with service, server and file.
- Offline edges are listed as such; their logs cannot be read.
- No search, statistics, central storage or shipping to other systems.

## 13. Unknown fields and lost protection

### 13.1 Unknown fields

Today a request with `deny_ips` at the wrong place answers 201 and protects
nothing. (Until 1.1.14; check G.3 of flowtestnet proved it.) Refusing all
unknown fields would break newer clients on older controllers and the rule of
the wire contracts in `docs/architecture.md`. Instead, for services and drafts:

1. **Report.** Write answers carry `unknown_fields` (JSON paths) next to the
   document and the header `Eridian-Unknown-Fields`. Neither is stored in the
   service. A draft stores them, and its preview shows a warning for each. At
   most 50 paths of 256 bytes; `...` stands for more. Repeated objects are
   read copy by copy, as the JSON decoder merges them. Names are compared
   without letter case, as the JSON decoder does.
2. **Refuse known mistakes.** A short list of wrong top-level names is an
   error with the right name: `deny_ips`, `allow_ips`, `deny_countries`,
   `allow_countries`, `ip_rules`, `signed_url`, `rate_limits`, `redirects`,
   `access_logs`. Such requests never worked, so nothing that worked breaks.
3. **Strict mode.** `?strict=1` refuses any unknown field. Console, MCP and
   CLI always send it.

An older controller has none of this. Clients that depend on a protection must
check that the answer contains the field; the docs say so.

### 13.2 Old edges

Covered by section 4.

### 13.3 Old clients and lost protection

`PUT` replaces the whole service. An older script that reads, edits and writes
a service would drop `access` without knowing it. So these need
`?allow_unprotect=1`, else `failed_precondition` with the field name:

- a `PUT` that removes `signed_urls` or `access`, or empties one of the lists
  inside `access`, or makes `allow_ips` cover all addresses, or adds country
  rules to an allow list that stood alone (it then only lists exceptions);
- deleting a protected service while another service covers its path (4.5), or
  moving it to another prefix or domain so that the other service answers the
  old path;
- a rollback to a revision without the protection.

An allow list that covers every public IPv4 or every public IPv6 address
(`0.0.0.0/1` and `128.0.0.0/1`) protects nothing, so changing to one needs the
flag like emptying the list. Address lists are compared as sets of addresses,
not as text (`api/v1/access_compare.go`).

A change that keeps the settings but lets more in needs no flag. The preview
warns (reason `protection_weakened`) and names what is opened: addresses added
to `allow_ips` or taken off `deny_ips`, countries and `unknown_country`. The MCP confirmation
repeats these warnings, also for a rollback.

Drafts show it as a warning, since a person reviews them. The rollout start
takes the same flag. Audit events name the protection removed.

### 13.4 Controller downgrade

An older controller would drop the new fields and deliver the services without
protection. Migration 14 prevents this: older builds refuse the newer database
(`store.migrate`). The migration must therefore ship in the same release as
the first protecting feature.

## 14. Defaults, migration, version

- Contract **v47**. All changes are additive within `v1`.
- Migration **14** `control_node_edge` (`node_id` primary key, `features` JSON,
  `geoip_sha256`, `log_dropped`, `reported_at`). Services need no migration.
- Upgrades change no output, with two exceptions. `Vary: Origin` no longer keeps
  an answer out of the cache (7.3). And decoding (6.4): a client that names
  other codings but not `gzip` or `br` gets such a body decoded, and answers with such a body have
  `Vary: Accept-Encoding`. No file that loads today stops loading.
- Snapshot hashes of services without new fields must not change (`omitempty`;
  P0 has a golden test), or every edge would reload at upgrade.
- New services in the console preselect `compression: gzip_br` and
  `origin_security: pass`. The API and MCP do not add defaults.
- Upgrade order: controller, lookups, edges; then turn on protection.

## 15. Permissions, audit, MCP, console, docs

**Permissions.** Editing settings: `service.edit`. Creating keys: the stored
credential rules. Reading logs: `service_log.read` (new).

**Audit.** `service.updated` gains `changed_fields` and `protection` {added,
removed}. New: `service.link_created`, `service.access_log_read`,
`service.protection_removed`. No keys, signatures or URLs.

**MCP** (`internal/mcpdelivery/edge_features.go`):

| Tool | Change |
|---|---|
| `eridian_delivery_draft_save` | new partial fields `compression`, `headers`, `cors`, `signed_urls`, `access`, `rate_limit`, `rules`, `access_log`, `cache.negative`; `clear` accepts each |
| `eridian_delivery_signed_link` | new; `service.edit` |
| `eridian_delivery_edge_check` | new; `service.read` |
| `eridian_delivery_access_log` | new; `service_log.read`; list and tail, at most 200 lines, marked as untrusted data |

Known sets are schema enums. MCP never accepts or returns key material, and
key IDs are named so that the secret filter does not hide them
(`internal/mcpfleet/module.go:206`). The tool count in
`internal/mcpremote/parity_test.go:138` goes from 119 to 122.

Guide topics: new `edge-access.md` (signed URLs, access rules, limits),
`edge-content.md` (compression, headers, CORS, negative cache, path rules),
`access-logs.md`. Update `publishing.md`, `proxy-origins.md`,
`troubleshoot-delivery.md`, `global-zones.md`.

**Console.** Sections of the service editor (`ServiceForm.tsx:265-285`):

| Section | Fields | Controls |
|---|---|---|
| Origin, Edge cache (exists) | keep "not found" and redirects | number of seconds |
| Delivery (new) | compression, origin security headers | selects |
| | HSTS | checkbox, select (off, 1 day, 30 days, 1 year), checkbox |
| | custom headers | rows: name as combobox of common names plus own, value as text |
| | CORS | select (off, any site, listed sites), then origin rows |
| Access (new) | signed URLs | checkbox, key pickers (stored credentials), select for longest life |
| | IP rules | text rows with server-side checks |
| | countries | select (off, only these, all except), searchable multi-select, select for unknown |
| | rate limit | number, select (1 s, 10 s, 1 min), fixed note from 10.4 |
| Path rules (new) | ordered rows with Up and Down | selects for match, action and status |
| Logs (new) | on or off, address form, retention, size | checkbox and selects |

Service page: "Create link", "Check a request" (edge-check), "Access log".
Targets show `unsupported` with a link to the server. Protected services get a
badge in the list.

**Docs.** `architecture.md` (one section, wire table, v47), `operator-guide.md`,
`console-data-contract.md`, `console-parity.md`, `mcp-delivery.md`, and a page
on signing with code samples.

## 16. Tests

Every package has unit tests with `-race`. In addition:

| Area | Must be shown |
|---|---|
| P0 | the **v46 decoder** (types copied into testdata) reads a v47 snapshot and sees no protected service and no parent of one; a stored v47 snapshot read by it, too; unchanged hash without new fields; field-copy test by reflection; unknown-field paths; guarded prefix on HTTP when the child is only on HTTPS, with other letter case, and for a held child |
| A | q-value table; variant ETag, 304, HEAD, If-Range; range after a variant; purge between base and variant; origin `br` and `gzip` for clients that exclude them; every "unchanged" case of 6.4 byte for byte, a `.tar.gz` without `Accept-Encoding` and with wget's, and a Chrome media request included; HEAD like GET; worker share of CPU; memory benchmark |
| B | forbidden names; header order; HSTS never on HTTP; preflight never reaches the origin; `Vary: Origin` stored once and right for two origins |
| C | purge, host and scheme in the key, junk flood keeps disk and good entries unchanged, `no-store` |
| D | both vectors; each reason; two keys and rotation; the lookup redirect keeps the signature; signature absent from origin request, cache key, share metadata, logs and events; fuzz test of the parser |
| E | rule order; IPv4 in IPv6; /64; forged X-Forwarded-For has no effect; ACME under a full deny list; no database = 503; bucket limit under many addresses |
| F | first match; loop cases; `//` and `/\`; no-store wins over ttl |
| G | rotation, size limit, full disk (small tmpfs), queue overflow, customer scope, file name tricks, no query in any line |

**tools/flowtest** gets flows `13` compression, `14` headers and CORS, `15`
negative cache, `16` path rules and `17` logs. The matching INFO lines in
`flowGaps` (`flows_cache.go:453-523`) move there as real checks.

**tools/flowtestnet** gets flow `18` protection: signed links through lookup and
edge, key rotation, IP and country rules with the test database, rate limit on
one and two edges, protection during a staged rollout, customer scope for logs,
and **one edge running the previous release binary** (`-old-edge PATH`) that
must refuse protected services and guarded paths. Gap checks G.1, G.2 and G.4
pass today *because* the features are missing, and will fail; package J
replaces them. G.3 now checks that wrong names and settings that are not built
are refused with a reason; each package takes its setting off that list.

Console: Playwright for every new section, plus the existing `console.py`.

## 17. Build plan

Start after the three bug-fix branches are merged.

| Package | Content | Owned files | Needs |
|---|---|---|---|
| **P0** Foundation | all API types and validation, goldens, wire split, `requires`, guarded prefixes, `Supports`, heartbeat, migration 14, unknown fields, `allow_unprotect`, preview problems, pipeline skeleton with no-op steps, `writeEntity`, empty console sections | `api/v1/edge_*.go`, `service.go`, `control.go`, `routing.go`; `publish/pipeline.go`, `edge.go`, `proxy.go`, `resolve.go`, `draft.go`, `rollout.go`, `service.go`, `http.go`; `control/*`; `routing/build.go`; `store/migrate.go`; `auth/authorize.go` | merges |
| **A** Compression | section 6 | `publish/compress.go`, `variants.go`, `go.mod` | P0 |
| **B** Headers, CORS | section 7 | `publish/headers.go`, `cors.go`; `routing/cors.go` | P0 |
| **C** Negative cache | section 8 | `publish/negcache.go` | P0 |
| **D** Signed URLs | section 9 | `publish/signedurl.go`, `signedlink_http.go`; `internal/urlsign/`; `control/urlkeys.go`; `nodesettings/urlkeys.go`; `cli/signurl.go` | P0 |
| **E** Access, limits | section 10 | `publish/access.go`, `ratelimit.go`; `internal/geoip/*`; `roles/roles.go`, `roles/lookup` | P0 |
| **F** Path rules | section 11 with edge-check | `publish/rules.go`, `edgecheck.go` | P0; edge-check ends after B, D, E |
| **G** Logs | section 12 | `publish/accesslog.go`, `accesslog_http.go`; `control/edgelogs.go`; `roles/edge` | P0 |
| **H** Console | section 15 | `web/src/delivery/edge/*`, `serviceModel.ts`, `Services.tsx`, `api.ts` | P0; screens for D, F, G need their endpoints |
| **I** MCP, guide | section 15 | `internal/mcpdelivery/edge_features.go`, `mcpguide/topics/*`, parity test | P0; tools for D, F, G need their endpoints |
| **J** Flow tests, docs | section 16, `docs/*` | `tools/flowtest*`, `docs/*` | starts with P0, ends last |

Rules that avoid conflicts:

- P0 is one person, reviewed carefully, and merged before anything else.
- After P0, `edge.go`, `proxy.go`, `pipeline.go` and the API types are closed.
  A package that needs a change there sends a small separate commit to the P0
  owner. The hooks for A in `relay`, C in `Proxy.serve` and F at the call to
  `freshness` exist (section 3).
- A package that is done sets its constant (`compressionBuilt`, ...) to true in
  its own file. That one line makes edges report the feature and the
  controller accept the setting. For tests of an unfinished step, set
  `Edge.Features` and `publish.Options.BuiltFeatures`.
- A to G run in parallel. H and I start right after P0, since the types are
  fixed.
- Merge order when several are ready: D, E, B, F, A, C, G. Protection first,
  because it carries the most risk and needs the longest testing.
- **Release rule:** an edge reports a feature only when its step is built.
  P0 reports only `guarded_prefixes`. The controller refuses a protecting
  setting until the build contains it, so a half-finished build cannot appear
  to protect anything.

## 18. Left out, and why

| Left out | Why |
|---|---|
| zstd | needs a second dependency; brotli and gzip reach the same clients |
| Compressing uncached answers at the edge | CPU per request on small servers, and BREACH |
| User-defined compression types and sizes | the fixed list fits; one setting less to get wrong |
| Signed cookies | second scheme; needs cookie rules and more care |
| Protected paths inside a service | a second service does it |
| Start time in links | brings clock problems, little use |
| Trusted proxy setting for X-Forwarded-For | easy to set wrong, then every rule can be avoided |
| Limits shared between edges | needs constant traffic between edges |
| Limits per path, key or country | can come later as a rule action |
| Regular expressions and rewrites in rules | hard to review; cost per request |
| CORS with credentials, wildcard subdomains | cookies are stripped; wildcards are often too wide |
| HSTS `preload` | nearly impossible to undo |
| Negative cache on disk, in sync or in shares | junk could fill disks and replicate |
| Log search, statistics, shipping | asked to stay modest |

## 19. Risks

1. **Wire split.** Every reader of a snapshot must use the joined list. Any
   code that parses `snapshot.json` by hand would miss protected services. P0
   searches for this and tests the old decoder.
2. **Parents leave old edges.** One signed subfolder removes the parent service
   from edges not yet upgraded. Correct, but surprising; the preview must be
   very clear.
3. **P0 is large and blocks everyone.** Keep feature logic out of it.
4. **Brotli memory** on 0.5 GiB servers. Benchmark before release; gzip only
   is the fallback.
5. **Country database traffic** from a controller behind a slow line. Shown
   before publishing.
6. **HSTS and permanent redirects** stay in browsers after a rollback. Short
   defaults and warnings.
7. **Signed services depend on the controller after an edge restart.** The
   alternative is keys on edge disks, which today's rule for origin keys
   excludes.
8. **Unicode forms.** Guards ignore letter case but not composed and
   decomposed forms of a letter. A file system that treats them as equal
   (macOS) could serve a guarded folder with a non-ASCII name under the other
   form. Use ASCII names for protected prefixes.

## 20. Changes made by P0

| Section | First draft | Now |
|---|---|---|
| 3 | compile error drops the service | 503 for a protecting setting; otherwise the feature is off |
| 3 | `wrapHeaders` outside `countingWriter` | inside it, from step 5 on, so refusals have the headers |
| 3 | `entity` holds header, ETag, type, encoding | they are in the response already |
| 3, 9.2 | | signed services refuse `%2F` and segments that servers may read as `.` or `..` (step 15a) |
| 4.2 | split by `requires` | by `requires` or a protecting setting |
| 4.3 | `publish.Supports(sv, node)` | `EdgePolicy.Supports`; dirty only when a service needs the feature |
| 4.4 | | settings without a built step are errors; `protection` and `warnings` fields |
| 5 | an empty object is absent | an error when it lacks a required field |
| 5.3 | `ControlResponse.edge_log_ops` | left to package G |
| 13.3 | deletion only | also moving a protected service away from its path |
| 16 | J replaces G.3 | P0 did, since the gap is closed |
| 4.1 | | an unreadable setting marks its service `unreadable_settings`; only that service is refused |
| 4.4 | every problem of the new spec is an error | only problems the change adds; rollbacks are not refused for the state of the edges |
| 4.5 | prefixes match the decoded path | also spellings that origin servers read as the folder, and Windows short names |
| 5.2 | | at most 2000 signing keys per edge; empty allow lists refused |
| 6.2, 14 | | `no-store` answers of cached services stay plain; `Vary: Origin` answers are cached after the upgrade (found by the flow tests) |
| 16 | | flow 18 also runs the upgrade of a whole 1.1.14 cluster (18u) |
