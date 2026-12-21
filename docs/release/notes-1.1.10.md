## Eridian 1.1.10

1.1.10 upgrades 1.1.9 in place. Controllers and nodes keep their data.
Upgrade the controller; nodes are not affected.

## Fix

- Network > Links and the link counts kept listing the links of
  decommissioned or revoked servers. After replacing servers, the old
  links showed as failing (the new servers' last attempts to reach the
  retired ones) and idle. Link lists now leave out any link with a
  retired server at either end; past traffic stays in the history.

## Packages

- Linux amd64 / arm64: `.deb`, `.rpm` and `.tar.gz`.
- Windows x64: a `.zip` with `eridian.exe`.
- Every file has a `.sig` (eridian.package/v1) and a raw Ed25519
  `.ed25519.sig`. You can check the raw signature with
  `openssl pkeyutl -verify -pubin -inkey eridian-release.pem -rawin -in FILE -sigfile FILE.ed25519.sig`.
- The Windows MSI node installer is not part of 1.1.10. It will follow once it
  has been tested on a Windows device.
