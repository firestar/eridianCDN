## Eridian 1.1.11

1.1.11 upgrades 1.1.10 in place. Controllers and nodes keep their data.
Upgrade the controller first. Lookups must run 1.1.11 before they serve a
global zone, and members must run 1.1.11 to receive uploaded files.

## New: global zones with nearest-site routing

A zone can now be global (`scope: global`): one hostname for all sites.
Managed DNS points it at every lookup of the zone, and the lookup that
receives a request sends the client to the nearest site that has a
healthy edge for the service, by the client's IP location and the sites'
coordinates. If that site has no eligible edge, the next nearest is
used; clients without a known location go to the lookup's own site.
Responses carry `X-Eridian-Site`.

- IP geolocation by DB-IP (https://db-ip.com), CC BY 4.0. The controller
  downloads the free IP to City Lite database, refreshes it weekly and
  delivers it to lookups, which read it from disk (low memory).
- URL tests can name a client IP or location for global zones.
- Zone and route-test MCP tools accept the global fields.
- The console screens for global zones follow in a later release; use the
  API or MCP to create one.

## New: upload files to a share

`PUT /api/v1/shares/{id}/files/{path}` uploads a file to a share and
`DELETE` removes one. The controller streams the file to a member that
sends changes, over that member's control connection (both reach modes),
without buffering it; the member writes it atomically, checks the SHA-256
and rescans, so the share replicates it straight away.

- Limit: `shares.upload_max_bytes` (default 512 MiB, at most 4 GiB).
- `If-None-Match: *` refuses to overwrite.
- Audit events `share.file_uploaded` and `share.file_deleted`.
- MCP: `eridian_share_file_upload` (up to 8 MiB) and
  `eridian_share_file_delete`. 115 MCP tools in total.
- The console upload button follows in a later release.

## Packages

- Linux amd64 / arm64: `.deb`, `.rpm` and `.tar.gz`.
- Windows x64: a `.zip` with `eridian.exe`.
- Every file has a `.sig` (eridian.package/v1) and a raw Ed25519
  `.ed25519.sig`. You can check the raw signature with
  `openssl pkeyutl -verify -pubin -inkey eridian-release.pem -rawin -in FILE -sigfile FILE.ed25519.sig`.
- The Windows MSI node installer is not part of 1.1.11. It will follow once it
  has been tested on a Windows device.
