## Eridian 1.1.6

1.1.6 upgrades 1.1.5 in place. Controllers and nodes keep their data.
Cache sync needs the controller and the edges of the service on 1.1.6.

## Cache sync across zones

- Proxy services can sync cached objects to their other edges: when an
  edge fills an object from the origin, the service's other edges (other
  zones first) pull it from that edge over the peer link, check its
  SHA-256 and keep the same expiry. Their first visitor gets a hit,
  served with `X-Cache: HIT` and `X-Cache-Fill: peer`.
- Turn it on per service in the cache settings ("Sync cached objects to
  other zones": push on fill), with a size limit (default 64 MiB) and a
  minimum remaining freshness (default 60 s). MCP: `cache.sync` on
  `eridian_delivery_draft_save`.
- Never synced: responses that set cookies, are private or no-store, were
  requested with Authorization, vary beyond the cache key, are larger than
  the limit, or were themselves received by sync. Purges clear synced
  copies like any other.
- Edges need the agent role (its peer listener) to take part; the draft
  preview warns about edges without it. Edges behind NAT use the existing
  reversed peer links.
- Telemetry and the service page show objects synced out and in, dropped
  announcements and peer hits.

## Fixes

- Drafts of a proxy service that has a zone route could not be previewed
  or published from the console ("routes only share replicas"). Only a
  switch from share to proxy on a routed service is refused now.

## Packages

- Linux amd64 / arm64: `.deb`, `.rpm` and `.tar.gz`.
- Windows x64: a `.zip` with `eridian.exe`.
- Every file has a `.sig` (eridian.package/v1) and a raw Ed25519
  `.ed25519.sig`. You can check the raw signature with
  `openssl pkeyutl -verify -pubin -inkey eridian-release.pem -rawin -in FILE -sigfile FILE.ed25519.sig`.
- The Windows MSI node installer is not part of 1.1.6. It will follow once it
  has been tested on a Windows device.
