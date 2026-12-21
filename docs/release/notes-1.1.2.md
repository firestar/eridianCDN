## Eridian 1.1.2

1.1.2 upgrades 1.1.1 in place. Controllers and nodes keep their data.

## Settings, one page per section

- Settings is no longer one long page. Each section has its own page at
  `/settings/<section>`, listed under Settings in the left menu in five
  groups: Controller, Delivery, Servers, Provisioning and Audit.
- The menu shows each section's state at a glance: unsaved changes, features
  that are off (email, managed certificates, remote MCP) and servers that
  have not applied the current revision yet.
- Long sections are split into smaller cards, for example Email (SMTP) into
  Server, Sender and login, and Advanced.
- Each page saves only its own settings. The save bar stays in view while
  you have unsaved changes, and leaving a page with unsaved changes asks
  whether to stay, discard them or review and save.
- Edge, Logging and shutdown, and Listeners each edit their own cluster and
  group defaults.
- Old links such as `/settings#smtp` still work and open the new page.

## Packages

- Linux amd64 / arm64: `.deb`, `.rpm` and `.tar.gz`.
- Windows x64: a `.zip` with `eridian.exe`.
- Every file has a `.sig` (eridian.package/v1) and a raw Ed25519
  `.ed25519.sig`. You can check the raw signature with
  `openssl pkeyutl -verify -pubin -inkey eridian-release.pem -rawin -in FILE -sigfile FILE.ed25519.sig`.
- The Windows MSI node installer is not part of 1.1.2. It will follow once it
  has been tested on a Windows device.
