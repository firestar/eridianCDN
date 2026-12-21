## Eridian 1.1.7

1.1.7 upgrades 1.1.6 in place. Controllers and nodes keep their data.
Upgrade the controller; nodes are not affected.

## Fix

- After a controller restart, edges could lose their managed or imported
  certificates and refuse every HTTPS connection until the next unrelated
  change. The first configuration was built before the cluster CA had
  loaded, so certificate keys could not be decrypted and were left out.
  The controller now waits for the CA (up to 30 s) before decrypting
  keys, and if a key still cannot be opened for that reason it builds the
  configuration again a few seconds later.

## Packages

- Linux amd64 / arm64: `.deb`, `.rpm` and `.tar.gz`.
- Windows x64: a `.zip` with `eridian.exe`.
- Every file has a `.sig` (eridian.package/v1) and a raw Ed25519
  `.ed25519.sig`. You can check the raw signature with
  `openssl pkeyutl -verify -pubin -inkey eridian-release.pem -rawin -in FILE -sigfile FILE.ed25519.sig`.
- The Windows MSI node installer is not part of 1.1.7. It will follow once it
  has been tested on a Windows device.
