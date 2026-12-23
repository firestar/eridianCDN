---
id: edge-content
title: "Change answers at the edge: compression, headers, CORS, path rules"
category: feature
summary: Compress answers, set security and custom headers, allow scripts of other sites, keep not-found answers for a short time, and redirect or cache by path.
keywords: compression, gzip, brotli, headers, security headers, csp, hsts, cors, access-control-allow-origin, preflight, negative cache, 404 cache, path rules, redirect, rewrite, bypass cache, ttl, cache-control
related: publishing, proxy-origins, edge-access, troubleshoot-delivery, global-zones, edge.cache_max_bytes
sources: docs/edge-features-contract.md, api/v1/edge_features.go, internal/publish/compress.go, internal/publish/variants.go, internal/publish/headers.go, internal/publish/cors.go, internal/publish/negcache.go, internal/publish/rules.go, internal/mcpdelivery/edge_features.go
---
All settings are optional fields of `eridian_delivery_draft_save`. Only the fields
you give change; `clear` removes a setting. Servers that are not upgraded serve the
service without the setting, and the draft preview names them.

`eridian_delivery_edge_check` shows status, matched rule, cache decision and headers
for a URL, also for a draft (`draft_id`). `eridian_zone_test` makes a real request.

## Compression

`compression.mode`: `gzip_br`, `gzip` or `off`. Edges compress text-like files (HTML,
CSS, JavaScript, JSON, SVG; 1 KiB to 8 MiB) from a share or the cache.

- The first request of an object gets it plain; the edge compresses it in the
  background for later requests. To test, ask twice, a few seconds apart.
- Range requests always get the plain file.
- Archives and compressed files (`.gz`, `.tgz`, `application/gzip` and similar) are
  never changed.
- A body that the origin already compressed is decoded only for clients whose
  `Accept-Encoding` names other codings. With compression on, also for clients that
  name none, such as curl. Everyone else gets it as the origin sent it.
- The compressed copies need disk space on top of the cache limit: at most 10% of
  `edge.cache_max_bytes`, but 64 MiB per edge if that is more.
- **Do not compress at the origin** pages that mix secrets with text from the
  request (such as a search term). An attacker could guess the secret from the size
  of the answers.

## Headers

- `headers.set` and `headers.remove`: your own response headers. Each replaces its
  whole list.
- `headers.origin_security: "pass"` relays the origin's security headers (CSP,
  `X-Frame-Options`, `Referrer-Policy` and similar). The default drops them.
  **Upgrade the edges, then purge, before you rely on them:** objects cached earlier
  do not have these headers.
- `headers.hsts`: browsers keep it after a rollback. Start with one day (86400). To
  undo it, publish `max_age_seconds: 0`; removing the setting does not undo it.

## CORS

`cors.origins` lists sites whose scripts may read the answers, or `["*"]`.

- CORS is not access control. It tells browsers what scripts may read; anyone can
  still fetch the content. To protect content, see `edge-access`.
- **Behind a zone only `*` works.** The lookup's redirect makes browsers send
  `Origin: null`, which matches no list. The exception is a page on the zone's own
  host. For a list of sites, point the domain at the edges instead.

## Keep "not found" for a short time

`cache.negative`: `not_found_ttl_seconds` for 404 and 410, `redirect_ttl_seconds` for
301 and 308. Proxy services only, in memory. It does not stop junk paths: each new
path still reaches the origin once. A purge clears these entries, too.

## Path rules

`rules` is an ordered list; the first match wins and no other rule runs. Send the
complete list, because it replaces the old one. `match.kind` is `prefix`, `suffix`
or `exact`, compared with the whole path and with letter case. A rule has either
`redirect`, or `cache` and `headers`.

- **Path rules are not protection.** Use `edge-access` to protect a folder.
- `cache.mode: "bypass"` never caches. `cache.mode: "ttl"` sets how long objects stay
  fresh. **It needs a purge for objects that are already cached**
  (`eridian_delivery_purge`); they keep their old time otherwise. The origin's
  `no-store` and `private` always win.
- Browsers can remember a 301 or 308 for some time after you remove the rule.
