## Eridian 1.0.2

1.0.2 upgrades 1.0.1 in place. Controllers and nodes keep their data, and
settings from `eridian.json` are imported automatically on first start.

## Upgrading from 1.0.1

- Install the 1.0.2 package over 1.0.1 (`apt install ./eridian_1.0.2_amd64.deb`,
  `dnf install ./eridian-1.0.2-1.x86_64.rpm`). The service restarts on its own.
- On first start the controller writes a pre-upgrade backup under
  `/var/lib/eridian/controller/backups/`, and each node saves a copy of its
  replication state (`transfer.db.pre-upgrade-v3`) before migrating it.
- To go back to 1.0.1: restore the controller backup and the node's
  `transfer.db.pre-upgrade-v3`, then install the 1.0.1 package. The 1.0.1 package
  on its own refuses the upgraded database.

## Settings move into the console and MCP

- Settings that used to be file-only are now managed from Settings in the
  console and from MCP: cloud defaults, the public callback URL and packages,
  ACME, email (SMTP), the MCP server, remote enroll, origin networks and origin
  credentials, edge capacity, cache size and ports, advertise addresses, free
  space limits and log level.
- Every settings document keeps a version history, is checked before saving,
  and can be rolled back. Server settings apply live without a restart.
- On upgrade, values from `eridian.json` become revision 1. After that the file
  only seeds defaults, and the console flags file values that a console change
  has overridden.
- Listen addresses can be changed from the console. The change is tested
  first and reverts on its own if nothing reconnects. The file override and
  `eridian settings reset` remain as a way back in.
- Secrets (SMTP password, SSH and WinRM keys, S3 origin keys) are kept as
  encrypted stored credentials. S3 origin keys are sent over mTLS only to the
  edges that serve that service.

## Cloud setup

- AWS, Azure and GCP guides list every permission in full and include
  copyable IAM policy, role and CLI blocks that match what Eridian calls.
- A readiness checklist covers the callback URL, packages and network before
  you create a server. A server that could not enroll is refused up front
  instead of billing until the enroll timeout.
- Eridian opens the inbound ports each server needs: a security group on AWS,
  a network security group on Azure and a firewall rule with tags on GCP.
- Full catalogs per region: every region, instance type or VM size and machine
  type, with prices, plus official images from all major distributions and
  Windows Server versions, your own images, and any image ID you type in.
  Expensive sizes need an extra confirmation.

## Console tools

- Route preview: compare routing strategies, replay a burst of requests and
  see the effect of draining an edge, using the real picker.
- Route tests can fail several sites or edges at once, and each zone has a
  resilience view.
- Route tests show cache HIT or MISS, and purges show what they would drop
  before you confirm.
- Rollouts show which edges land in each stage before you start.
- Shares show file versions per server, why a conflict resolved the way it
  did, a copies-per-site what-if, and per-server catch-up status.

## Packages

- Linux amd64 / arm64: `.deb`, `.rpm` and `.tar.gz`.
- Windows x64: a `.zip` with `eridian.exe`.
- Every file has a `.sig` (eridian.package/v1) and a raw Ed25519
  `.ed25519.sig`. You can check the raw signature with
  `openssl pkeyutl -verify -pubin -inkey eridian-release.pem -rawin -in FILE -sigfile FILE.ed25519.sig`.
- The Windows MSI node installer is not part of 1.0.2 yet. It will follow
  once it has been tested on a Windows device.
