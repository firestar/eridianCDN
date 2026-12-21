## Eridian 1.1.4

1.1.4 upgrades 1.1.3 in place. Controllers and nodes keep their data.
Only the controller has to be upgraded for the new features; nodes keep
working on 1.1.3 (the edge fixes below apply to nodes running 1.1.4).

## Managed zone DNS records

- A zone can now keep its own DNS records correct through a DNS provider
  (the same Cloudflare, Route 53, Azure DNS, Google Cloud DNS and
  RFC 2136 providers used for certificates). The zone hostname points at
  the zone's lookup servers, and each edge name `<server>.<edge domain>`
  at its server, for the zone's site and its fallback site.
- Records follow the fleet: servers that are added, replaced, change
  address or are removed update DNS on the next pass (on every change,
  and at least every 5 minutes). IPv6 addresses get AAAA records unless
  the zone asks for IPv4 only. Servers marked internal are never
  published.
- Eridian only changes records it created. An existing record with other
  values is reported as a conflict and left alone, until you take it over
  for that record or for the whole zone.
- Console: a DNS column and a DNS records view in Zones (status per
  record, Sync now, Take over), a DNS records section in the zone editor
  with a preview of what will be written, and conflict and error alerts in
  the inbox.
- MCP: `eridian_zone_dns`, `eridian_zone_dns_change`, and `dns` on
  `eridian_zone_save`.

## MCP: every API route covered

- 111 tools (86 in 1.1.3). New: sites and groups (create, edit, delete),
  share create, delete, assignments and restore/resolve actions,
  enrollment invitations, server rename, notifications and test email,
  automation rules, dry runs and approvals, fleet health, server action
  history, configuration retry, the audit log, zone files, drift
  reconcile, purge history, live service and share rates, latency events
  and site-to-site links.
- Service drafts over MCP can now create and edit proxy services:
  origin endpoints, health check, cache policy and TLS.
- The parity test now checks every controller route: each one has a tool
  or is listed as console-only or public, with a reason.

## Servers

- Servers can be renamed (server page, API `PUT /api/v1/nodes/{id}/name`,
  MCP `eridian_node_rename`). A name that clashes with another server's
  name or edge name is refused; renaming an edge changes its edge host
  name.

## Fixes

- A server running both the edge and lookup roles now answers its zone
  hostnames on the edge listeners too, so zone URLs work on ports 80 and
  443 of cloud servers.
- Cloud servers created with "Open HTTP 80 and HTTPS 443" now turn on
  their HTTPS listener (port 443 forwarded to 7443) by themselves.
- Automation approvals are refused when the rule's parameters changed
  after the approval was requested.

## Packages

- Linux amd64 / arm64: `.deb`, `.rpm` and `.tar.gz`.
- Windows x64: a `.zip` with `eridian.exe`.
- Every file has a `.sig` (eridian.package/v1) and a raw Ed25519
  `.ed25519.sig`. You can check the raw signature with
  `openssl pkeyutl -verify -pubin -inkey eridian-release.pem -rawin -in FILE -sigfile FILE.ed25519.sig`.
- The Windows MSI node installer is not part of 1.1.4. It will follow once it
  has been tested on a Windows device.
