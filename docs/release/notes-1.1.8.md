## Eridian 1.1.8

1.1.8 upgrades 1.1.7 in place. Controllers and nodes keep their data.
Upgrade the controller; nodes are not affected.

## Fixes

- URL tests and route previews on cloud servers created with "Open HTTP 80
  and HTTPS 443" reported "edge failed" for every HTTPS URL. The server's
  HTTPS address was recorded with its internal port (7443), which the
  cloud firewall never opens, so the controller's test request timed out.
  New servers now record public port 443. For servers created before
  1.1.8, add an `edge_https` address on port 443 to the server's reach
  settings.
- The overview counted decommissioned and revoked servers as "not
  reporting" ("5 of 8 servers not reporting" after replacing servers).
  Fleet counts now include only approved and pending servers; retired
  servers' past traffic stays in the history.
- A service targeted at sites counted decommissioned servers in those
  sites as edges that were not serving ("3/7 ready", "Partly serving").
  The service view and draft previews now leave decommissioned servers
  out. A retired server's own page still shows why it serves nothing.

## Packages

- Linux amd64 / arm64: `.deb`, `.rpm` and `.tar.gz`.
- Windows x64: a `.zip` with `eridian.exe`.
- Every file has a `.sig` (eridian.package/v1) and a raw Ed25519
  `.ed25519.sig`. You can check the raw signature with
  `openssl pkeyutl -verify -pubin -inkey eridian-release.pem -rawin -in FILE -sigfile FILE.ed25519.sig`.
- The Windows MSI node installer is not part of 1.1.8. It will follow once it
  has been tested on a Windows device.
