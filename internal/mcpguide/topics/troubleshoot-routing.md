---
id: troubleshoot-routing
title: "Troubleshooting: zone lookups return 404 or 503"
category: troubleshooting
summary: Why a lookup answers 404, 503, 403 or 405 instead of a 307 redirect, or picks an unexpected site, and what to check.
keywords: lookup 404, lookup 503, no candidate, no healthy edge, route test, redirect missing, 307, fallback, stale index, zone not found, suspended, wrong site, global zone
related: zones-routing, global-zones, lookup.listen, agent.listen, edge.capacity_bytes_per_second, troubleshoot-delivery
sources: docs/architecture.md, docs/operator-guide.md, internal/routing/lookup.go, internal/routing/geo.go
---
Start with `eridian_zone_test` for the failing `path`. Its trace lists every
candidate edge and why each was rejected. `eridian_zone_files` shows which paths
the lookup knows.

A lookup answers `307` to an edge only when the edge is serving, reports fresh
status and has a fresh index that lists the path.

- `404`: no zone for this host and path prefix, an invalid or hidden path, or no
  edge lists the file (and every live edge's index is fresh).
- `503`: the file is known but no edge that has it is healthy; or indexes are
  not fresh yet (after a restart or a new zone); or the lookup had no contact
  with the controller for the service's `policy_ttl_seconds`.
- `403`: the service is suspended (`eridian_customer`).
- `405`: only GET and HEAD are routed.

## Checks

1. Edges must be approved, released and serving the service
   (`eridian_delivery_service`). An edge's host is `<label>.<edge_domain>` and
   must not equal a zone hostname.
2. Lookups read edge status over the edge's peer listener (`agent.listen`,
   7401): open it to the lookup. Private edges: see `reachability`.
3. A file that only `internal` edges hold is `404` for public clients. Test with
   `client_network: "public"`.
4. DNS: `eridian_zone_dns` shows managed records and conflicts. The zone
   hostname should point to at least two lookups.

## Unexpected site

- **Site zone:** its own site first, then its one fallback site when no local
  edge can serve. It never uses a third site.
- **Global zone:** all its sites, nearest to the client first. Look at
  `trace.geo` in `eridian_zone_test`: a `reason` of `lookup_site` means the
  client could not be located, and `detail` says why. A site without a
  location ranks last (`eridian_sites`). Check the database with
  `eridian_geoip`. See `global-zones`.
