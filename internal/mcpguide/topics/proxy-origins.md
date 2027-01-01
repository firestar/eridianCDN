---
id: proxy-origins
title: Proxy and object-storage origins
category: feature
summary: Services that proxy upstream HTTP or S3-compatible object storage through edges with a disk cache, origin network restrictions and credential references.
keywords: proxy, origin, upstream, object storage, s3, bucket, sigv4, credential_ref, cache, purge, private network, cidr
related: cache-sync-and-share, edge-content, edge-access, site-mode, edge.allow_origin_networks, settings.origins.allow_networks, settings.origins.credentials, edge.origin_credentials, edge.cache_max_bytes, publishing
sources: docs/architecture.md, internal/config/config.go, internal/publish/originnet.go, internal/publish/proxy.go, internal/mcpdelivery/proxy_draft.go, internal/mcpfleet/credentials.go
---
A proxy service fetches files from an origin and caches them on the edges. Any
selected edge can serve it, also one without the agent role.

## Set one up over MCP

1. **Private bucket:** `eridian_origin_credentials` lists stored keys (names and
   use, never the keys). To add one: `eridian_credential_change` with
   `action: "create"`, `kind: "origin.s3"`, a `name` and `secret_data`. It needs
   the permission `credentials.secret_write`.
2. **Private network:** allow it in both places, or the origin is refused:
   `origins.allow_networks` in the `cluster` settings document, and
   `edge.allow_origin_networks` in `node_defaults`, `group` or `server`
   (`eridian_settings_set`).
3. `eridian_delivery_draft_save` with `origin_kind: "proxy"` and `endpoints`
   (up to 8, in order of preference):
   - `kind: "upstream"`: `url` of an http or https server, optional
     `host_header`.
   - `kind: "object"`: S3-compatible storage; `url`, `bucket`, `region`,
     optional `key_prefix`, and `auth_ref` (name or ID of the stored key; empty
     for a public bucket).
   - `host_from_client: true` (upstream, site mode only, not with
     `host_header`): the origin gets the visitor's host name.

   Optional: `health_check` and `cache`.
4. `eridian_delivery_publish`.

A whole web application (logins, forms, an API on the same host) needs
`delivery.mode: "site"` on top; see `site-mode`.

## Clear the cache

`eridian_delivery_purge` with `paths`, `prefixes` or `all: true`: preview, ask
the user, confirm. Every edge drops the entries and fetches them again, so a
large purge loads the origin. `eridian_delivery_service` with `purges: true`
shows earlier purges.

A directory (`/docs/`) and its index document (`/docs/index.html`) are one
entry; purging either clears it. Paths may be given decoded or as in a URL
(`/a b.txt` or `/a%20b.txt`). Requests made after the purge arrived never get
a download that began before it.

The cache is in `<data_dir>/edge/cache`, bounded by `edge.cache_max_bytes`
(default 10 GiB). To let edges reuse each other's fetches, see
`cache-sync-and-share`.

## Failing origins and large files

- An endpoint fails on a connection error, a timeout, a 5xx answer or a body it
  breaks off. `health_check.unhealthy_threshold` failures in a row (default 3)
  take it out of use while others work. Only a whole body clears broken ones; an
  endpoint that answers checks but keeps breaking off bodies comes back more
  slowly each time.
- While an edge downloads an object for the cache, it asks the next endpoint
  when one breaks off or sends nothing for `timeout_seconds` (at least 10 s).
- An object that is not cached is streamed. If the origin breaks off then, the
  client's download fails too; it never looks complete. The same happens after
  10 minutes without data from the origin.
- When the origin starts to answer `no-store` or `private` for a cached object,
  the edge drops its copy; `stale_if_error_seconds` does not serve it.
- Objects over `cache.max_object_bytes` are streamed, not cached. Ranges and
  resumed downloads of them need an origin that supports range requests.
- An encoded slash (`%2F`) in a path reaches an upstream origin unchanged and is
  a different object than `/`. In object storage both are the same key.

## Answers of the origin

- **Security headers** (CSP, `X-Frame-Options` and similar) are dropped unless
  `headers.origin_security` is `pass`. Upgrade the edges, then purge, before you rely
  on them.
- **404, 410, 301 and 308** can be kept for a short time with `cache.negative`. Junk
  paths still reach the origin once each.
- **Per path:** a rule can bypass the cache or set the time (`ttl`). Objects already
  cached need a purge.
- Access rules and signed links protect the edges only. Visitors who know the
  origin's address can still ask it directly, so protect the origin, too.

See `edge-content` and `edge-access`.

## Rules

- **Networks.** Edges connect only to public addresses. Loopback, private,
  link-local (including 169.254.169.254), CGNAT and reserved ranges are refused
  unless allowed as above. Redirects from the origin are passed to the client,
  never followed.
- **Keys.** The controller sends a key only to edges that serve a service using
  it. Edges keep it in memory.
- **Customers.** `origins.credentials` binds a key name to customers. A
  customer's service may use only names bound to that customer; other services
  only names bound to nobody.
- An unknown key name answers `502`.
- Old key files on edges (`edge.origin_credentials`) still work. Move them to
  the controller with `eridian_credential_change` `action: "import_origin"`.
