## Eridian 1.6.0
1.6.0 upgrades 1.5.0 in place; the upgrade was also run from 1.4.3, 1.4.0
and 1.3.0. Controllers and nodes keep
their data; the controller's database gets migrations 19 and 20.

Make a backup before you upgrade. A 1.5.0 controller refuses the upgraded
database, so going back means restoring that backup and installing the older
package.

## A whole website behind your servers (new, opt-in)

Until now a service delivered files: GET and HEAD only, no cookies, and a
zone host name answered with a redirect to a server. A site with a login
could not sit behind it. A service can now be switched to **Whole site**
(`delivery.mode: "site"`). Services you do not switch behave as before.

- **Logins and forms pass through.** GET, HEAD, POST, PUT, PATCH, DELETE and
  OPTIONS go to your web server with the request body, `Cookie` and
  `Authorization`; `Set-Cookie` comes back to the visitor. The body limit is
  `delivery.max_body_bytes` (32 MiB unless you set it); a larger body gets
  413.
- **The cache only holds what is the same for everybody.** A request uses
  the cache only when it is GET or HEAD without `Cookie` and without
  `Authorization`. An answer is stored only without `Set-Cookie`, `private`,
  `no-store`, `Vary: Cookie` or `Vary: *`, and only when the origin gives it
  a lifetime or a path rule does. An answer without cache headers is not
  stored; `cache.default_ttl_seconds` must be 0 in this mode.
- **Served on your own domain, no redirect.** Every server that has the
  service answers its domains directly. A zone route for such a service is
  refused, and a name cannot be both a zone host name and a site domain.
- **DNS can follow the servers** (`delivery.dns`, optional): Eridian keeps
  the A and AAAA records of each domain on the servers that serve the site
  now. A server that is offline, held, draining or too old leaves the
  records and returns when it serves again. The last records are never
  removed, and records with other values are not overwritten until you adopt
  them. Status, sync and adopt: service page, `GET
  /api/v1/services/{id}/dns`, `POST .../dns/sync`, `POST .../dns/adopt`.
- **The name sent to your web server** is the endpoint's `host_header` as
  before, or the visitor's host name with `host_from_client: true`.
- **Every server that should serve the site needs 1.6.0.** An older server
  refuses the service with 503; it never serves it in the old way.
- Console: Delivery mode on the service editor. MCP: the `delivery` fields in
  `eridian_delivery_draft_save`, and `eridian_delivery_site_dns` and
  `eridian_delivery_site_dns_change`; guide topic `site-mode`.

Limits: no WebSocket or other `Upgrade` (501 `upgrade_unsupported`). Headers a
visitor could use to fake an address or a method are not passed on:
`X-Forwarded-*` in any spelling, `X-Real-IP`, `True-Client-IP`,
`CF-Connecting-IP`, `X-Cluster-Client-IP`, `Forwarded`, `X-Original-Host`,
`X-Original-URL`, `X-Rewrite-URL` and `X-HTTP-Method-Override`; a site whose
own clients send `X-HTTP-Method-Override` does not work in this mode. A
request whose `Connection` header names a cache key header is never cached.
Over HTTP/3, a GET or HEAD without `Content-Length` is sent on without a
body. CORS
with credentials is not supported. The MCP tool has no DNS sync action yet;
use the console or the API. Behind Eridian your web server sees the servers'
addresses; it must read the visitor's address from `X-Forwarded-For` and
trust that header only from your Eridian servers.

Known weaknesses of this first version, found by a code review before the
release and not fixed yet:

- An upload to a web server that accepts the connection and then stops
  reading is not timed out.
- With several domains on one site service, a cached answer is shared
  between the domains unless `host_from_client` is set. Use one service per
  domain if your web server answers differently per host name.
- Only `Cookie` and `Authorization` keep a request out of the cache. A
  request that carries its own credential header (an API key header, for
  example) can be answered from the cache when a path rule caches that path.
  Do not put a caching rule on paths that need such a header.
- On a cacheable path, any 5xx from your web server counts against that
  endpoint and the visitor gets the edge's 502 instead of your error page.
- A DNS record you made by hand that already has exactly the wanted
  addresses is treated as managed, and is deleted when you turn managed DNS
  off for the service.
- `/healthz` on a site domain is answered by the server, not by your site.

## What was and was not tested

- The edge, the DNS records, the API and the MCP tools were tested by the
  automated suite with real HTTP servers inside the tests: methods and
  bodies, the body limit, cookies and `Authorization` passed on, answers
  with `Set-Cookie` never stored, requests with cookies never answered from
  the cache, fail-over without sending a request twice, records added and
  removed as servers go offline and return, adopt and conflict.
- **Not tested: a real website behind real servers.** There is no
  end-to-end flow with a controller, packaged edges and a login yet, and the
  security review before the release was a code reading of about fifteen
  minutes, not a test: it found no way for one visitor to get another's
  answer, and the weaknesses listed above. Before you switch a domain, test the page, the login and a
  logged-in request through every server with a fixed address (`curl
  --resolve`), with two different accounts.
- Records at DNS providers were tested against simulated provider APIs only.
- The console screens were built and unit tested; their review was not
  finished.
- Files mode: the existing suite passes unchanged.
- Cloud providers and nameservers: unchanged since 1.5.0.

## Packages

- Linux amd64 / arm64: `.deb`, `.rpm` and `.tar.gz`.
- Windows x64: no 1.6.0 Windows download. The Windows download stays on
  1.2.1; 1.2.1 nodes work with a 1.6.0 controller but cannot serve a site in
  the new mode or be DNS nameservers.
- Every file has a `.sig` (eridian.package/v1) and a raw Ed25519
  `.ed25519.sig`.
