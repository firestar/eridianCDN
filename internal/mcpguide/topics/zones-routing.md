---
id: zones-routing
title: Zones, lookups and routing
category: feature
summary: Zone hostnames answered by lookup nodes that redirect clients to the best healthy edge, with strategies, fallback site, managed DNS and route tests.
keywords: zone, lookup, route, routing, redirect, 307, dns, cname, edge_domain, fallback, strategy, least_utilization, round robin, consistent hash, route test, managed dns, dns provider, a record, aaaa, adopt, conflict
related: global-zones, lookup.listen, lookup.tls_listen, edge.capacity_bytes_per_second, agent.listen, publishing, troubleshoot-routing, dns-editor
sources: docs/architecture.md, docs/operator-guide.md, internal/routing/edge.go, internal/routing/colocated.go, internal/routing/geo.go, internal/mcpdelivery/zones.go
---
A **zone route** binds one service to a zone hostname (for example
`sfo.cdn.example.net`) that lookup nodes answer. A **site zone** (the default)
belongs to one site. A **global zone** sends each client to the nearest site; see
`global-zones`.

Clients must use the zone hostname. Lookups match the request's Host against zone
hostnames only, never published domains, so a CNAME from a published domain
answers `404 no zone route for this host and path`. To serve under a public name,
make it the zone hostname. Each edge gets the host `<label>.<edge_domain>` (label
= node name when it is a DNS label).

## Tools, in the order you need them

1. `eridian_zones` and `eridian_zone`: existing routes.
2. `eridian_zone_save`: create or change one (`service_id`, `site_id`,
   `hostname`, `edge_domain`, `lookup_node_ids`, `strategy`, optional
   `fallback_site_id`). Creating applies at once; changing needs `confirm`.
3. `eridian_zone_dns`: the records Eridian manages (below).
4. `eridian_zone_files`: real paths the zone can serve.
5. `eridian_zone_test`: send one request and see which edge was chosen and why.
   `simulate` pretends that edges, sites or lookups failed.
6. `eridian_zone_route_preview`: replay a burst of requests, compare strategies
   or drain edges, without touching traffic.
7. `eridian_zone_delete`: lookups stop answering the hostname.

## How a lookup answers

GET and HEAD only. It finds the route by Host and longest path prefix, then
picks among edges that are serving, report fresh status (checked every 5 s,
expires after 15 s) and whose fresh index (synced every 10 s) lists the path. It
answers `307` to the edge URL with `Cache-Control: no-store`.

- **Site zone:** local edges first; the one fallback site only when no local
  edge qualifies; never a third site.
- **Global zone:** all its sites, nearest to the client first.

Strategies: `least_utilization` (bytes/s ÷ `edge.capacity_bytes_per_second`,
default 1 Gbit/s), least connections, smooth weighted round robin (weight =
capacity) and consistent hash.

No candidate: `503` when the file is known somewhere (or indexes are not fresh
yet), else `404`. Suspended services answer `403`. Through a controller outage
lookups keep routing for the service's `policy_ttl_seconds`, then answer `503`.
Run two lookups per site.

## Ports

- A server with the **lookup role only** answers on `lookup.listen` (7402) and,
  when set, `lookup.tls_listen`.
- A server with **both lookup and edge roles** also answers its zone hostnames on
  the edge listeners. So ports 80 and 443, forwarded to the edge, work for the
  zone hostname and the edge name.

For https, a certificate must cover the zone hostname. Lookups reach edges over
the edge's peer listener (`agent.listen`), so open it to the lookups.

## Managed DNS records

Set `dns` on a zone (`eridian_zone_save`, console **Zones**) with a DNS provider
(`dnsp_…`, from `eridian_dns_providers`) whose zones cover the hostname and edge
domain. The controller then keeps A records (and AAAA unless `families=ipv4`):
the zone hostname → the public addresses of its lookups, and
`<label>.<edge_domain>` → each approved edge that the zone can use.

It changes only records it created or adopted. A name that already holds other
values is a `conflict` (alert) until you set `adopt` on the zone or adopt that
record (`eridian_zone_dns_change action=adopt`). Records that are no longer
wanted are removed, as are all records of a zone that is deleted or whose `dns`
is cleared. It checks on every change and at least every 5 minutes;
`eridian_zone_dns_change action=sync` checks now.

Moving a zone to another DNS provider (for example from Cloudflare to a domain
hosted on Eridian nameservers, provider kind `eridian`) writes the new
provider's records first; the records at the previous provider stay, listed by
`eridian_zone_dns` with role `stale` and a reason naming the previous provider,
because resolvers ask it until the domain's delegation moves. Once it has,
`eridian_zone_dns_change action=remove_previous` deletes them (confirmation
required); the controller refuses (`failed_precondition`, details
`reason=not_in_sync` and `records`) while a replacement record is not
`in_sync`: sync or adopt it first.

The records also appear in the DNS editor (`eridian_dns_records`) as owner
`zone` with the zone's ID; they cannot be edited there, and the editor refuses
a user set at the same name and type. With a domain hosted on Eridian
nameservers (`dns-hosting`), use a DNS provider of kind `eridian` listing that
domain, when `eridian_dns_providers` offers that kind: the records are then
written into the hosted domain (history kind `zone`) and served by its
nameservers. Creating or changing a provider of kind `eridian` needs
permission `dns.edit` as well as `cluster.edit`. On such a provider, taking
over a user set also needs `dns.edit`: `eridian_zone_dns_change
action=adopt`, and a zone route with `dns.adopt` on (creating it, or changing
its `dns`, hostname, edge domain, scope or sites while adopt stays on) are
refused with `permission_denied` for a caller with `cluster.edit` only. Without
adopt, a `cluster.edit` caller may still point a zone at the provider: its
records go only to names without a user set (others are conflicts).
