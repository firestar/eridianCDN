---
id: troubleshoot-delivery
title: "Troubleshooting: an edge does not serve a file"
category: troubleshooting
summary: What 403, 404, 405, 421, 429, 502 and 503 from an edge mean and how to fix each.
keywords: 403, 404, 405, 421, 429, 503, 502, retry-after, not serving, edge error, held, draining, maintenance, unsupported, policy_ttl_seconds, stale, sni mismatch, index document, path_protected, address_denied, link_expired
related: publishing, proxy-origins, edge-access, edge-content, access-logs, certificates, site-mode, edge.listen, edge.tls_listen
sources: docs/architecture.md, docs/operator-guide.md, docs/edge-features-contract.md, internal/publish/edge.go, internal/publish/pipeline.go, internal/mcpdelivery/services.go
---
Start with `eridian_delivery_service`: it lists every target server with its state
(serving, excluded, not_edge, not_approved, no_member, held, draining,
maintenance, folder_unavailable, unsupported). With `drift: true` it also lists servers that
did not take the latest configuration; `eridian_delivery_drift_reconcile` sends it
again. `eridian_zone_test` shows the edge's real answer.

An edge checks in this order:

| Status | Cause | Fix |
| --- | --- | --- |
| `405` | method other than GET/HEAD (OPTIONS only as a CORS preflight); in site mode a method other than GET, HEAD, POST, PUT, PATCH, DELETE, OPTIONS | use GET or HEAD, or site mode (`site-mode`) for an application |
| `503` | server not approved, held, or in maintenance or draining for more than 10 s (with Retry-After) | `eridian_fleet_action`: approve, `maintenance_off` or release |
| `503` | no controller contact within the service's `policy_ttl_seconds` (default 3600 s) | restore the control connection: `eridian_reach` shows who dials whom and the last error |
| `503` | local share folder not accepted (missing, unavailable, rejected) | fix the folder on this server; `eridian_share_get` shows the reason |
| `421` | HTTPS request whose Host differs from the TLS SNI name | request the name used for the TLS connection |
| `404` | no service binds this host and path prefix on this listener | check domains, path prefix and listeners (http or https) |
| `404` | file missing, a directory without the index document, a symlink, a hidden `.eridian*` name or excluded by the share | `eridian_share_files` with the `path`; upload it or change the exclusions |
| `403` | the customer or service is suspended | `eridian_customer`; lift it with `eridian_customer_suspension` |
| `403` or `429` with another reason | access rules, signed links or a rate limit | see "Services with edge settings" below |
| `502` | proxy origin failed, or its key name is unknown | check the endpoints and `eridian_origin_credentials` (`proxy-origins`) |

A share service is delivered only by approved edges that are members of its
share. An edge without the agent role serves only proxy services.

## Services with edge settings

The reason is in `details.reason` of the answer. `eridian_delivery_edge_check` with
the URL and the visitor's `client_ip` shows which step refuses, without asking a
server. Details: `edge-access`, `edge-content`.

| Status, reason | Cause | Fix |
| --- | --- | --- |
| `403` `path_protected` | a protected service with a longer path prefix owns this path, but does not answer here (another listener, or not on this server) | use the protected service's URL and listener |
| `403` `address_denied`, `country_denied` | the access rules refuse this address or country | change `access`; behind a load balancer every visitor has its address, so do not use the rules there |
| `403` `signature_missing`, `signature_invalid`, `link_expired`, `link_too_long`, `link_wrong_address` | signed service: no link, a changed link, too old, valid for longer than allowed, or used from another address | create a new link with `eridian_delivery_signed_link` |
| `403` `encoded_slash`, `dot_segment` | a signed service refuses `%2F` in a path, and segments that some servers read as `.` or `..` (such as `..;`) | rename the file |
| `429` | rate limit of this server reached | wait for `Retry-After`, or raise `rate_limit` |
| `503` on one service only | the edge has no signing keys (restarted while the controller was down, or over 2000 different keys on this edge), is still loading the country database, or is too old for the protection | restore the control connection, share keys between services, wait, or upgrade the server |

- **A server has the state `unsupported`:** it runs a version without a protection
  that the service needs. It serves neither that service nor the parent service on
  the same domain. Upgrade it.
- **Origin security headers or a new `ttl` rule have no effect:** the object was
  cached before. Purge it.
- **Scripts of another site cannot read answers through a zone:** use `*` in
  `cors.origins`; a list works only without a zone.
- What visitors really got: `eridian_delivery_access_log` (`access-logs`), if logging
  is on. `path_protected` refusals are not in it.

## Site services

`delivery.mode: "site"` (`site-mode`):

| Status, reason | Cause | Fix |
| --- | --- | --- |
| `413` `body_too_large` | request body above `delivery.max_body_bytes` | raise it (at most 1 GiB) |
| `408` `body_timeout` | the body sent nothing for 60 s | a client or network problem |
| `501` `upgrade_unsupported` | WebSocket or another `Upgrade` | not supported; use Server-Sent Events or long polling |
| `503` "does not support site_delivery" | the edge is too old for site mode (state `unsupported`) | upgrade it |

- **Logged-in pages are never cached**, and neither are pages without cache
  headers; a cookie on every request (analytics) makes nothing cacheable.
- **Some visitors reach a removed edge**: DNS answers live for the TTL plus
  resolver caching. `eridian_delivery_site_dns` shows the records; `conflict`
  needs `eridian_delivery_site_dns_change` `action: "adopt"`, `kept` means no
  edge may serve the site.