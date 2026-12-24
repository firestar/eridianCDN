## Eridian 1.2.1

A security update. 1.2.1 upgrades 1.2.0 in place. Upgrade every controller,
lookup and edge, public edges first where you can. There are no new settings.

## Security

- Built with Go 1.26.12 instead of 1.26.5. This fixes 23 known vulnerabilities
  in Go's standard library that Eridian's code can reach. The most important
  ones let a remote client use up a server's memory or CPU, or crash it, through
  HTTP/2, HTTP headers and media types. All earlier versions of Eridian are
  affected.
- Every release is now checked for known vulnerabilities before it is built.

## Fixes

- Cache sync can no longer start a job while the server is stopping.

## Licence

- Eridian is now free software under the GNU Affero General Public License,
  version 3. The packages contain the licence text, and `eridian licenses`
  prints a summary with a link to the source code.

## Packages

- Linux amd64 / arm64: `.deb`, `.rpm` and `.tar.gz`.
- Windows x64: a `.zip` with `eridian.exe`.
- Every file has a `.sig` (eridian.package/v1) and a raw Ed25519
  `.ed25519.sig`. You can check the raw signature with
  `openssl pkeyutl -verify -pubin -inkey eridian-release.pem -rawin -in FILE -sigfile FILE.ed25519.sig`.
- The Windows MSI node installer is not part of 1.2.1. It will follow once it
  has been tested on a Windows device.
