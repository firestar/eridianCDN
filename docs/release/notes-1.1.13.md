## Eridian 1.1.13

1.1.13 upgrades 1.1.12 in place. Controllers and nodes keep their data.
Upgrade the controller first, then the nodes. Two changes need upgraded
nodes: listing and reading share files (the member servers), and HTTP-01
certificates for zone hostnames (servers with both the edge and lookup roles).

## AI assistants (MCP)

- 119 tools (115 in 1.1.12). New: connect a cloud account with a stored
  credential, see team members and pending invitations, list a share's files,
  and read one file (at most 1 MiB).
- Shares can be renamed. Lists of files, conflicts, versions and catch-up have
  pages, and files can be filtered by state.
- Share and service lists show live transfer rates. Telemetry has a 15-minute
  range and more figures.
- Certificate, DNS provider, link policy and remote enrollment changes list
  their fields, and a certificate can be updated in part. An imported private
  key is never shown back.
- Fixes: a zone's move to another site was refused or missing from the changes
  to confirm; `eridian_help` showed runtime settings as unset; the provisioning
  preview ignored automatic approval.
- The built-in guide is corrected and has new topics: global zones, cache sync
  and cache to share, share files, reachability, listen address recovery, and
  publishing a site from start to finish.

## Share files

- List all files of a share and download one through the API, also from
  servers the controller has to dial.
- Reading file contents needs the new permission `share_content.read`. Owners
  and operators have it. API credentials and MCP clients get it only when you
  grant it. Every download is in the audit log.

## Console

- The new permission can be granted for API credentials and MCP clients.
- When you approve an MCP client, the permissions to store secrets and to read
  share files start unticked, even if the client asks for them.
- Fixes: server counts on Overview now agree with the Servers page; the size of
  full replication no longer counts servers that are lost; row actions in the
  zones table stay visible with long names; smaller layout fixes on the
  settings, network, delivery and zones pages.

## Certificates

- Fix: HTTP-01 certificates could not be issued for a zone hostname answered by
  servers with both the edge and lookup roles.

## Website and documentation

- eridian.cloud has a new design and new console screenshots.
- The operator guide, MCP reference and usage reference are updated.

## Packages

- Linux amd64 / arm64: `.deb`, `.rpm` and `.tar.gz`.
- Windows x64: a `.zip` with `eridian.exe`.
- Every file has a `.sig` (eridian.package/v1) and a raw Ed25519
  `.ed25519.sig`. You can check the raw signature with
  `openssl pkeyutl -verify -pubin -inkey eridian-release.pem -rawin -in FILE -sigfile FILE.ed25519.sig`.
- The Windows MSI node installer is not part of 1.1.13. It will follow once it
  has been tested on a Windows device.
