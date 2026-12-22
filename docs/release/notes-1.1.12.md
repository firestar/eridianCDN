## Eridian 1.1.12

1.1.12 upgrades 1.1.11 in place. Controllers and nodes keep their data.
Upgrade the controller; nodes are not affected.

## Console: file uploads and global zones

- **Share files:** upload files on a share's Files tab with a button or by
  drag and drop, with progress and cancel. An existing file is replaced
  only after you confirm. Files can be deleted one by one; the deletion
  replicates to every member.
- **Global zones:** the zone editor has a Scope setting (one site, or
  global with nearest-site routing). The zones list, DNS view, Test URL,
  Redundancy and Resilience pages show global zones correctly. In 1.1.11
  use the API or MCP, not the console, to edit a global zone.
- **Test URL:** for a global zone, test as a client at an IP address or a
  location, and see the chosen site, the reason and the distances.
- **IP geolocation:** the zones page shows the database's state, version
  and age, with a refresh button. IP geolocation by DB-IP
  (https://db-ip.com), CC BY 4.0.
- **Settings:** the share upload and IP geolocation settings have their own
  sections.
- **Fix:** the Edit button of the zones list was cut off at 1440 px.

## Packages

- Linux amd64 / arm64: `.deb`, `.rpm` and `.tar.gz`.
- Windows x64: a `.zip` with `eridian.exe`.
- Every file has a `.sig` (eridian.package/v1) and a raw Ed25519
  `.ed25519.sig`. You can check the raw signature with
  `openssl pkeyutl -verify -pubin -inkey eridian-release.pem -rawin -in FILE -sigfile FILE.ed25519.sig`.
- The Windows MSI node installer is not part of 1.1.12. It will follow once it
  has been tested on a Windows device.
