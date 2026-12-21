## Eridian 1.1.5

1.1.5 upgrades 1.1.4 in place. Controllers and nodes keep their data.
Two fixes found while putting a three-region HTTPS cache in production.

## Fixes

- DNS providers: Cloudflare account-owned API tokens (`cfat_…`) are
  accepted. Cloudflare's user-token check refuses them although they work
  on zones; the credential check now proves them by listing zones.
- Servers: a listener that had no address before (for example the edge
  HTTPS listener turned on from the console on a cloud server) keeps its
  first address as soon as it is bound. Before, it ran the same trial as a
  moved listener and switched itself off again when no client arrived in
  the trial time, which is normal before DNS and a certificate point at
  it. Moving an existing listener still uses the trial and falls back to
  the old address.

## Packages

- Linux amd64 / arm64: `.deb`, `.rpm` and `.tar.gz`.
- Windows x64: a `.zip` with `eridian.exe`.
- Every file has a `.sig` (eridian.package/v1) and a raw Ed25519
  `.ed25519.sig`. You can check the raw signature with
  `openssl pkeyutl -verify -pubin -inkey eridian-release.pem -rawin -in FILE -sigfile FILE.ed25519.sig`.
- The Windows MSI node installer is not part of 1.1.5. It will follow once it
  has been tested on a Windows device.
