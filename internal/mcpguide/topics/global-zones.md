---
id: global-zones
title: "Global zones: one hostname, nearest site"
category: feature
summary: A zone with scope global sends each client to the nearest site that can serve the file, using an IP geolocation database the controller downloads.
keywords: global zone, geoip, geolocation, nearest site, distance, latitude, longitude, db-ip, geo routing, anycast alternative, x-eridian-site, multi-region
related: zones-routing, troubleshoot-routing, edge-access, edge-content, settings.geoip.enabled, settings.geoip.url_template, settings.geoip.refresh_interval, workflow-mcp-publish
sources: api/v1/geo.go, internal/routing/geo.go, internal/geoip/controller.go, internal/mcpdelivery/zones.go, internal/mcpdelivery/geoip.go, docs/operator-guide.md
---
Use a global zone when one hostname must serve clients everywhere. Use a site
zone (`zones-routing`) when one hostname belongs to one site.

## Set one up over MCP

1. `eridian_sites`: every site needs a latitude and longitude. Set missing ones
   with `eridian_site_change` (`action: update`, `fields: {latitude, longitude}`).
   A site without a location ranks after every located site.
2. `eridian_zone_save` with `scope: "global"`, `service_id`, `hostname`,
   `edge_domain` and `lookup_node_ids` (lookups of any site, best one or more
   per region). Give no `site_id` and no fallback site. `site_ids` limits the
   zone to some sites; `clear_site_ids` removes the limit. Lookups need Eridian
   1.1.11 or later.
3. `eridian_geoip`: wait for state `ok`. The controller downloads the database
   only while a global zone exists, or a service or draft with country rules.
   `eridian_geoip_refresh` downloads it now.
4. `eridian_zone_test` with `client_ip`, or `client_latitude` and
   `client_longitude`, to test as a client in another place. `trace.geo` lists
   the sites by distance and says which was chosen and why.

## How a lookup chooses

1. It locates the client's address in the database.
2. It ranks all sites of the zone by distance from the client.
3. It takes the first site with an edge that can serve the file, and applies the
   zone's strategy inside that site. The usual edge rules apply
   (`zones-routing`).
4. It answers `307` with the header `X-Eridian-Site`.

A client that cannot be located (private address, not in the database, no
database yet) is routed from the lookup's own site: that site first, then the
sites nearest to it. `trace.geo.detail` says why.

## Services with edge settings behind a zone

This applies to site zones, too.

- The edge decides about access rules and signed links, never the lookup. A signed
  link may use the zone's host name; the redirect keeps the signature.
- Upgrade lookups before edges, and both before you turn protection on. An older
  lookup reveals whether a protected file exists.
- `cors.origins` works only as `*`, except for pages on the zone's own host: after
  the redirect browsers send `Origin: null`.
- The rate limit counts on each edge separately.
- A zone sends clients to the nearest site; it does not block countries. For that
  use `access` (`edge-access`).
- A service in site mode (`site-mode`) cannot have zone routes: the redirect
  to an edge host name would break its cookies. Its edges answer its domains
  directly; `delivery.dns` keeps their addresses in DNS.

## Settings

`geoip.enabled`, `geoip.url_template` and `geoip.refresh_interval` in the
cluster settings (`eridian_settings_get`, `eridian_settings_set`). The inbox
raises an alert when the database is missing or older than 60 days.
IP geolocation by DB-IP (https://db-ip.com), CC BY 4.0.
