---
id: zones-routing
title: Zones, lookups and routing
category: feature
summary: Zone hostnames answered by lookup nodes that redirect clients to the best healthy edge, with strategies, fallback site and route tests.
keywords: zone, lookup, route, routing, redirect, 307, dns, cname, edge_domain, fallback, strategy, least_utilization, round robin, consistent hash, route test, managed dns, dns provider, a record, aaaa, adopt, conflict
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

## Managed DNS records

Set `dns` on a zone (`eridian_zone_save`, console **Zones**) with a DNS
provider (`dnsp_…`, the ones DNS-01 uses) whose zones cover the hostname
and edge domain. The controller then keeps A (and AAAA unless
`families=ipv4`) records: the zone hostname → the public addresses of its
lookups, `<label>.<edge_domain>` → each approved edge of the site and the
fallback site (public host of the node's reach addresses). It changes only
records it created or adopted; a name that already holds other values is a
`conflict` (ops alert) until `adopt` is set on the zone or the record is
adopted (`eridian_zone_dns_change action=adopt`). Records no longer wanted,
all records of a zone whose `dns` is cleared or that is deleted, are
removed. Passes run on every change and at least every 5 minutes; provider
errors back off per record (`error` state, ops alert). `eridian_zone_dns`
shows each record's wanted and found values and state; `action=sync`
checks now.
