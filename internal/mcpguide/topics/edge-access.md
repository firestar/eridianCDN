---
id: edge-access
title: "Protect a service: signed links, IP and country rules, rate limits"
category: feature
summary: Serve a service only with signed links or to chosen addresses and countries, limit requests per client, and turn protection on or off without gaps.
keywords: signed url, signed link, access rules, allow list, deny list, ip rules, geo blocking, country, rate limit, 429, protection, private content, allow_unprotect, unprotect, key rotation, eri_sig, hotlink
related: publishing, edge-content, access-logs, troubleshoot-delivery, global-zones
sources: docs/edge-features-contract.md, api/v1/edge_features.go, api/v1/signed_urls.go, internal/publish/access.go, internal/publish/ratelimit.go, internal/publish/signedurl.go, internal/publish/signedlink_http.go, internal/publish/edgecheck.go, internal/control/urlkeys.go, internal/publish/edgeproblems.go, internal/mcpdelivery/edge_features.go
---
All settings are optional fields of `eridian_delivery_draft_save` and belong to a
whole service. To protect one folder, publish it as its own service with a longer
path prefix; the service above it then refuses those paths.

Test before and after publishing with `eridian_delivery_edge_check` (`url`,
`client_ip`, optional `draft_id`). It asks no server. It checks addresses, countries
and signatures, but not rate limits. `complete: false` means that a step has the
result `not_checked` and an edge may still refuse:

- `client_ip_missing`: give `client_ip`; needed for access rules and for links bound
  to an address.
- `signing_keys_missing`, `country_database_missing`: the controller cannot read the
  key or has not loaded the database yet.

## Before you turn protection on

Upgrade in this order: controller, lookups, edges. Then turn protection on. An edge
that is not upgraded stops serving the protected service, and also the parent
service on the same domain (the one with the shorter path prefix). The draft
preview names these servers.

Publish new protection in one stage. In a staged rollout, servers of later stages
serve without it until the rollout is complete.

## IP and country rules (`access`)

- `deny_ips` is checked first. `allow_ips` alone means "only these". Together with
  countries, `allow_ips` lists exceptions to the country rules: adding countries to a
  service that had only an allow list opens it and needs `allow_unprotect`.
- `allow_countries` or `deny_countries`, not both. `unknown_country` decides about
  addresses without a country.
- **Not behind a load balancer or proxy that hides client addresses.** Eridian sees
  only the address that connects to the edge and never reads `X-Forwarded-For`.
- **Country rules: save them as a draft first.** The draft makes the servers load
  the country database (about 130 MB each). Wait until
  `eridian_delivery_draft_preview` shows no loading error, then publish.
- Rolling back to a version with country rules can refuse visitors with `503` until
  the servers have loaded the database.
- Country data has errors and VPNs avoid it. It is not a legal guarantee.

Refused requests get `403` with the reason `address_denied` or `country_denied`.

## Rate limit (`rate_limit`)

`requests` per `window_seconds` (1, 10 or 60) for one IPv4 address or IPv6 /64.
Above it, clients get `429` with `Retry-After`. Counted on each server separately: a
client that reaches three servers can make three times as many requests. This
limits load; it is not DDoS protection. Do not use it behind a load balancer that
hides client addresses: all clients would share one limit.

## Signed links (`signed_urls`)

Every request needs a valid signature; without one the answer is `403`.

1. The user creates a stored credential of kind `edge.url_signing` in the console,
   which shows the key once. Keys never pass through MCP. `eridian_credentials`
   shows its ID.
2. `eridian_delivery_draft_save` with `signed_urls: {"key_ids": ["scred_..."]}`,
   then publish.
3. `eridian_delivery_signed_link` creates a link; an application with the key can
   sign its own. Check a link with `eridian_delivery_edge_check` and the complete
   URL as `url`.

- **Anyone who has a link has access** until it expires. A single link cannot be
  revoked. Give it only to the user and keep the lifetime short.
- Edges keep the keys only in memory. An edge that restarts while the controller is
  down answers `503` for signed services until the controller is back.
- One edge takes at most 2000 different keys. Services whose keys are over that limit
  answer `503` there. Use one key for several services, or fewer services per edge.
- Paths with an encoded slash (`%2F`) are refused (`encoded_slash`), and so are paths
  with a segment that some servers read as the folder above, such as `..;`
  (`dot_segment`).

**Change the key:** add the new key as the second of `key_ids` and publish; put the
new key first and publish, and switch the application to it; wait until the old
links have expired (`max_lifetime_seconds`); remove the old key and publish. A key in
use cannot be replaced in place, because that would break every link at once.

## Take protection away

Publishing, rolling back or unpublishing fails with `details.reason: unprotect` when
content would lose its protection, and says what becomes public. Tell the user
exactly that. Only if they agree, repeat the call with `allow_unprotect: true`; you
then get the usual preview and confirmation code. In a draft, `becomes_public` shows
the same before you publish.

An `allow_ips` that covers all addresses, such as `0.0.0.0/1` with `128.0.0.0/1`,
counts as protection taken away. A change that only lets more visitors in (more
addresses or countries, `unknown_country: allow`) needs no flag, but the preview and
the confirmation warn with `weakens the protection` and name what is opened: show
that to the user before you confirm.
