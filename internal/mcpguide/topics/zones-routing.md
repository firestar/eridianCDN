---
id: zones-routing
title: Zones, lookups and routing
category: feature
summary: Zone hostnames answered by lookup nodes that redirect clients to the best healthy edge, with strategies, fallback site and route tests.
keywords: zone, lookup, route, routing, redirect, 307, dns, cname, edge_domain, fallback, strategy, least_utilization, round robin, consistent hash, route test
related: lookup.listen, lookup.tls_listen, edge.capacity_bytes_per_second, agent.listen, publishing, troubleshoot-routing
sources: docs/architecture.md, docs/operator-guide.md, internal/routing/edge.go
---
A **zone route** binds one service in one site to a zone hostname (for
example `sfo.cdn.example.net`) answered by that site's lookup nodes.
Clients use the zone hostname: lookups match Host against zone hostnames
only, never published domains, so a CNAME from a published domain answers
`404 no zone route for this host and path`. To serve under a public name,
make it the zone hostname. Each edge gets the host
`<label>.<edge_domain>` (label = node name when it is a DNS label).

## How a lookup answers

GET/HEAD only. It matches Host and longest path prefix to a route, then picks
among edges that are serving, report fresh status (probed every 5 s, expires
after 15 s) and whose fresh index (synced every 10 s) lists the path. Local
site edges first; the zone's one fallback site only when no local edge
qualifies; never a third site. Answer: `307` to the edge URL with
`Cache-Control: no-store`.

Strategies: `least_utilization` (bytes/s ÷ `edge.capacity_bytes_per_second`,
default 1 Gbit/s), least connections, smooth weighted round robin (weight =
capacity) and consistent hash.

No candidate: `503` when the file is known somewhere (or indexes are not
fresh yet), else `404`. Suspended services answer `403`. Through a
controller outage lookups keep routing for the service's
`policy_ttl_seconds`, then answer `503`. Run two lookups per site.

## Setup and checks

Console **Zones**: hostname, edge domain, site, lookup nodes, strategy,
optional fallback site. Lookups reach edges over the edge's peer listener
(`agent.listen`), so edges need the agent role listener open to lookups.
Console **Delivery → Route test** simulates and probes a request; expect a
`307` to `https://<edge host>/…`.
