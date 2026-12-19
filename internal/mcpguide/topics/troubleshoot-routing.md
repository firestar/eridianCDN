---
id: troubleshoot-routing
title: "Troubleshooting: zone lookups return 404 or 503"
category: troubleshooting
summary: Why a lookup answers 404, 503, 403 or 405 instead of a 307 redirect, and what to check.
keywords: lookup 404, lookup 503, no candidate, no healthy edge, route test, redirect missing, 307, fallback, stale index, zone not found, suspended
related: zones-routing, lookup.listen, agent.listen, edge.capacity_bytes_per_second, troubleshoot-delivery
sources: docs/architecture.md, docs/operator-guide.md
---
A lookup answers `307` to an edge only when a candidate edge is serving,
reports fresh status and has a fresh index listing the path.

- `404` — no route for this Host and path prefix, an invalid or hidden path,
  or no edge index lists the file (and every live edge's index is fresh).
- `503` — the file is known but no candidate is healthy, indexes are not
  fresh yet (after a restart or new route), a live edge's index is unknown,
  or the lookup has had no controller contact for the service's
  `policy_ttl_seconds`.
- `403` — the service is suspended.
- `405` — only GET and HEAD are routed.

Checks:

1. **Route test** in Delivery for the exact URL.
2. Edges must be approved, serving the service, have a DNS-label name so
   their host `<label>.<edge_domain>` can be built, and not use a zone
   hostname as their host.
3. Lookups probe edges over the edge's peer listener (`agent.listen`):
   open it from the lookup.
4. The fallback site is used only when no local edge qualifies; there is
   never a third site.
5. Run two lookups per site; the zone hostname's DNS should list both.
