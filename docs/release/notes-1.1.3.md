## Eridian 1.1.3

1.1.3 upgrades 1.1.2 in place. Controllers and nodes keep their data.
It fixes cloud provisioning on AWS, found by provisioning real servers.

## Cloud provisioning

- AWS: the controller now reads each new server's latest console output
  (`GetConsoleOutput` with `Latest=true`). The default buffered output stays
  empty for many minutes after launch, so 1.1.2 waited the full
  `cloud.reach_timeout` and then trusted the first SSH host key it saw.
  Servers are now pinned from the keys they print on the console, within
  seconds of booting. Instance types without the latest output fall back to
  the buffered one.
- A server that never finished booting now says so. If the controller
  cannot reach it and its console (AWS, GCP) shows no host keys, the reason
  is "did not finish booting" with a hint to pick a size with more memory,
  instead of a firewall message. AlmaLinux 8, for example, does not boot in
  the 0.5 GiB of a t3a.nano.
- The Provisioning page preselects the cheapest size with at least 1 GiB
  of memory (any size when none has that much). You can still pick a
  smaller one.
- After a request is queued, the form keeps the disk size along with the
  region, image, size and network.

## Packages

- Linux amd64 / arm64: `.deb`, `.rpm` and `.tar.gz`.
- Windows x64: a `.zip` with `eridian.exe`.
- Every file has a `.sig` (eridian.package/v1) and a raw Ed25519
  `.ed25519.sig`. You can check the raw signature with
  `openssl pkeyutl -verify -pubin -inkey eridian-release.pem -rawin -in FILE -sigfile FILE.ed25519.sig`.
- The Windows MSI node installer is not part of 1.1.3. It will follow once it
  has been tested on a Windows device.
