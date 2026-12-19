## Highlights

First release candidate of Eridian: self-hosted file replication and CDN
management in one Go executable (roles `controller`, `agent`, `lookup`,
`edge`) with the embedded Graphite console. No Docker, Node runtime, external
database or broker is needed at runtime.

- Controller: local SQLite store, owner bootstrap, team access with scopes and
  MFA, audit, backup / verify / restore and `upgrade check`.
- Nodes: enrollment with mTLS; enrolled nodes start **held** until an
  operator approves them. Control stream, telemetry, diagnostics.
- Replication (shares, transfer, placement, conflicts, retention, restore) is
  separate from publication (zones, routing/lookup, proxy origins, cache and
  purge, certificates, service rollout). Content traffic stays off the
  controller.
- Fleet tooling for 500+ nodes (see docs/fleet-scale.md); cloud provisioning
  adapters run against fixtures only.
- MCP server (local stdio and remote OAuth) with `eridian_*` tools
  (docs/mcp.md).

## Packages

- Linux amd64 / arm64: `.deb`, `.rpm` and plain binaries (systemd unit
  `eridian.service`, `eridian` service user, state kept on remove and purge).
- Windows x64: node binary. The MSI (`installer/windows/`) is built by
  `build-msi.ps1` on a Windows/WiX host and is **not part of this candidate**.

## Upgrade notes

- Run `eridian upgrade check` with the new binary before switching.
- The controller writes a keyless pre-upgrade backup before any migration.
- Roll back = stop, `eridian backup restore --force`, install the older
  package (docs/backup-upgrade-recovery.md).
- Debian package versions use `~` for pre-releases (`1.0.0~rc.1`), so the
  final `1.0.0` upgrades over this candidate.

## Known limitations

See "Unsigned, untested and withheld" below. Everything listed there must be
closed or explicitly accepted by the release owner before publication.
