## Eridian 1.0.1 replaces the withdrawn 1.0.0

1.0.0 has been withdrawn. 1.0.1 replaces it. Do not install 1.0.0.

1.0.1 finishes the rename from Meridian to Eridian. The executable, packages,
service, user, paths, schemas, headers, cookies, certificate names, cloud tags
and signing format all use the Eridian name. Nothing reads or adopts the old
Meridian names any more.

## Not compatible with 1.0.0 or earlier: reinstall required

1.0.1 cannot upgrade or adopt 1.0.0 or earlier installs (Meridian or Eridian
1.0.0), and nodes from those versions cannot talk to a 1.0.1 controller.
Reinstall every controller and node:

1. Uninstall the old package (`apt remove --purge eridian` / `meridian`,
   `dnf remove eridian` / `meridian`, or uninstall "Eridian Node" /
   "Meridian Node" in Windows Settings).
2. Remove its data directories: `/etc/eridian`, `/var/lib/eridian`,
   `/etc/meridian`, `/var/lib/meridian` on Linux;
   `C:\ProgramData\Eridian` and `C:\ProgramData\Meridian` on Windows.
3. Install 1.0.1, run owner setup again and enroll the nodes again.

The upgrade/rollback drills in this release check upgrades between builds of
the 1.0.1 source only. They do not cover upgrades from the published 1.0.0
packages.

## Highlights

- Redesigned console: new shell, navigation and design system across fleet,
  shares, delivery, zones, cloud and ops screens.
- Cloud accounts in the console: add AWS, Azure and GCP accounts from the
  console. Their credentials are stored encrypted (AES-256-GCM) on the
  controller. Creating or rotating a credential asks for your password and
  MFA code again.
- MCP: local stdio and remote (OAuth) MCP server with `eridian_*` fleet,
  delivery and guide tools, and API credentials for bearer access
  (docs/mcp.md).
- New telemetry: nodes report traffic, cache, replication and disk counters;
  the controller keeps 24 hours of per-node and per-link history for the
  console.

## Packages

- Linux amd64 / arm64: `.deb`, `.rpm` and `.tar.gz` (systemd unit
  `eridian.service`, `eridian` service user, config `/etc/eridian`, state
  `/var/lib/eridian`, kept on remove).
- Windows x64: `Eridian-Node-1.0.1-x64.msi` (node installer) and a `.zip` with
  `eridian.exe`.
- Every file has a `.sig` (eridian.package/v1) and a raw Ed25519
  `.ed25519.sig`. You can check the raw signature with
  `openssl pkeyutl -verify -pubin -inkey eridian-release.pem -rawin -in FILE -sigfile FILE.ed25519.sig`.
