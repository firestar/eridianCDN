## Eridian 1.1.1

1.1.1 upgrades 1.1.0 in place. Controllers and nodes keep their data.

## Cloud images work out of the box

- The official Eridian release key is now always trusted for the signed
  release feed. Stock images (Ubuntu, Debian, RHEL, Rocky, AlmaLinux, SUSE,
  Amazon Linux) on amd64 and arm64 get their `.deb` or `.rpm` package from the
  feed without any setup. Before, every stock image was marked unavailable
  until a release key was added by hand.
- The "Extra release signing keys" setting now only adds keys, for a key
  rotation or your own signed builds. Clear the release feed URL to stop using
  the feed.
- An image without a package now says which package is missing and points to
  Settings > Cloud provisioning, not to a configuration file.
- Windows images stay unavailable until the Windows MSI is published.

## Every region by default

- AWS, Azure and GCP accounts now see every region, location or zone the
  provider offers. AWS opt-in regions that are not enabled in your AWS account
  still show as unavailable.
- The add-account forms no longer ask for regions, locations or zones. A list
  saved inside an existing credential is ignored, so you never need to
  re-enter keys to change it.
- The only limit is the account's optional Allowed regions setting, which you
  can edit at any time without touching the keys.
- On upgrade, an Allowed regions list that an earlier version copied from the
  credential, and that nobody changed since, is cleared once (audited as
  `cloud_account.legacy_regions_released`). Lists you set yourself are kept.

## Packages

- Linux amd64 / arm64: `.deb`, `.rpm` and `.tar.gz`.
- Windows x64: a `.zip` with `eridian.exe`.
- Every file has a `.sig` (eridian.package/v1) and a raw Ed25519
  `.ed25519.sig`. You can check the raw signature with
  `openssl pkeyutl -verify -pubin -inkey eridian-release.pem -rawin -in FILE -sigfile FILE.ed25519.sig`.
- The Windows MSI node installer is not part of 1.1.1. It will follow once it
  has been tested on a Windows device.
