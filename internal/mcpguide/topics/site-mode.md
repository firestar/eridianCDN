---
id: site-mode
title: Site mode (a whole website behind Eridian)
category: feature
summary: Delivery mode site fronts a web application (pages, a same-origin /api, POST logins, session cookies) on its own domains; what it changes, what the edges cache, the steps to switch a site over, and its limits.
keywords: site mode, delivery mode, web application, spa, api, login, cookie, set-cookie, post, session, host_from_client, max_body_bytes, site dns, apex, spf, x-forwarded-for, websocket, cors
related: proxy-origins, publishing, certificates, edge-content, edge-access, global-zones, troubleshoot-delivery, dns-hosting
sources: docs/site-mode-contract.md, api/v1/site_delivery.go, internal/mcpdelivery/site.go
---
A service normally delivers files: edges answer GET and HEAD, never pass
cookies or logins, and cache what the origin sends. **Site mode**
(`delivery.mode: "site"`) puts a whole web application behind the edges
instead: pages, scripts, a same-origin `/api`, POST forms and logins with
session cookies.

## When to use it

- Use it when visitors sign in, send forms or call an API on the same host
  as the pages, and the site's own domain (for example `example.com`) should
  point at the edges.
- Stay with files mode for downloads, media and static assets. A site can
  keep its assets on another files service (for example `/static/` or a
  cookie-free domain), which caches far better.

## What it changes

- **Methods**: GET, HEAD, POST, PUT, PATCH, DELETE and OPTIONS reach the
  origin with the request body (streamed, at most `delivery.max_body_bytes`,
  default 32 MiB; larger: 413). Others: 405.
- **Headers**: `Cookie`, `Authorization`, `Origin` and the other request
  headers pass; `Set-Cookie` and the origin's own security headers reach
  the visitor. The edge always overwrites `X-Forwarded-For` (the
  visitor's address), `X-Forwarded-Host` and `X-Forwarded-Proto`, whatever
  the visitor sent.
- **Host**: the origin gets the endpoint's `host_header` or URL host as
  before, or, with `host_from_client: true` on the endpoint, the domain the
  visitor asked for. TLS to the origin still checks the URL's host.
- **Served directly**: every edge that has the service answers its domains.
  No zone route, no lookup, no redirect to an edge host name: those would
  break cookies. Zone routes for a site service are refused.
- **Retries**: a GET without body can go to the next endpoint on failure; a
  POST or any request with a body is never sent twice.

## What the edges cache, in plain words

The cache only ever holds what is the same for everybody.

- A request **with a cookie or a login** (any `Cookie` or `Authorization`
  header), or any method other than GET and HEAD, always goes to the origin.
  It never reads or fills the cache.
- An answer is kept only when it is a 200 without `Set-Cookie`, without
  `private`, `no-store` or `no-cache`, without `Vary: Cookie` or `Vary: *`,
  **and** the origin gave it a freshness time (`max-age`, `s-maxage` or
  `Expires`), or a path rule says `cache: {mode: ttl}`.
- Pages without cache headers are not kept. `cache.default_ttl_seconds` must
  be 0 in site mode, and `cache.share` is refused.
- An analytics cookie on every request makes every request pass to the
  origin. Serve assets from a cookie-free path or domain.
- An origin that changes an answer by a header must say so in `Vary`, or one
  visitor's answer can reach others.

## Put a site behind Eridian

1. **Certificate**: the edges need one for every domain
   (`eridian_certificate_change`, see `certificates`). HTTP-01 works once
   DNS points at the edges and port 80 reaches every edge; before that use
   DNS-01 or an imported certificate.
2. **Draft** with `eridian_delivery_draft_save`: `origin_kind: "proxy"`,
   upstream `endpoints` (add `host_from_client: true` when the application
   checks the Host), `cache: {default_ttl_seconds: 0}`, `tls`, and
   `delivery: {mode: "site"}`. Preview it and fix every error. Publish
   (`eridian_delivery_publish`, in one stage).
3. **Test each edge with a fixed address before switching DNS**, for
   example `curl --resolve example.com:443:<edge address> https://example.com/`
   against every edge: a page, a login, a logged-in page and a POST.
   `eridian_delivery_edge_check` explains what an edge makes of a
   request.
4. **Switch DNS**: by hand (an A/AAAA set per domain with the edges'
   addresses), or let Eridian keep it: `delivery.dns` with a DNS provider
   (`provider_id`, TTL default 60). `eridian_delivery_site_dns` shows the
   records; a record that already has other values is a conflict until
   `eridian_delivery_site_dns_change` `action: "adopt"` takes it over (it
   needs the user's confirmation; a hosted domain of kind eridian also
   needs `dns.edit`). Edges that go offline, are held, drain or go into
   maintenance leave the set; when none is left the last values stay
   (state `kept`).
5. **Mail (SPF)**: when the apex A record (`example.com`) moves to the
   edges, an SPF record with `a` or `ip4` entries that allowed the old
   address stops matching. Add the mail server's address to SPF before the
   switch.
6. **Origin**: it must trust `X-Forwarded-For` only from the edges'
   addresses (and take the client address from it only then), and refuse
   direct visits from elsewhere. Otherwise anyone can claim any address.

A removed edge can still get visitors for the TTL plus resolver caching:
drain it for longer than that before stopping it.

## Limits

- **No WebSocket** or other protocol upgrades: answered 501
  `upgrade_unsupported`. Server-Sent Events and long polling work.
- **CORS with credentials is not supported**: with `cors` set the edge
  never sends `Access-Control-Allow-Credentials`. A same-origin site needs
  no CORS; without `cors` the origin's own `Access-Control-*` headers pass.
- `Location` and cookie `Domain` are not rewritten.
- Edges that lack site delivery (older versions) answer the site 503 and
  never serve it as files: upgrade Eridian everywhere first (edges after
  the central server), then switch services to site mode. A release whose
  edges cannot serve sites yet refuses site mode with `feature_not_built`.
- To leave site mode: `clear: ["delivery"]` (Eridian then removes the
  records it kept for the site).
