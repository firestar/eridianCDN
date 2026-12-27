## Eridian 1.4.3

1.4.3 upgrades 1.4.2 (and 1.4.1, 1.4.0 and 1.3.0) in place. Controllers and
nodes keep their data; the database needs no migration. Only the console
changed: upgrading the controller is enough, nodes can stay on their
version.

Make a backup before you upgrade. To go back, restore the backup and
install the older package.

## DNS provider accounts can be edited

- **Accounts › DNS providers has an Edit button** next to Test and Delete.
  It opens the provider's form in place with its name, zones, settings,
  nameservers and wait time filled in. Before, a provider could only be
  deleted and added again.
- **The provider kind cannot change.** The form shows it but locks it; add
  a new DNS provider for another kind.
- **The credential has three choices:** keep the current one (the default,
  nothing to enter), replace the secret, or use another stored credential.
  Replacing the secret puts the new API token into the same stored
  credential, so everything else that uses that credential follows. It asks
  for your password, as storing a secret always does.
- **Saving runs the test** and the row shows the result.
- Editing needs the `cluster.edit` permission. The API and MCP tools are
  unchanged: they could already update a provider.

## What was and was not tested

- Edit was tested in a browser against a local controller with a simulated
  Cloudflare API: renaming with the credential kept, and replacing the
  token; both saved and the test passed. Switching to another stored
  credential and editing a provider of kind Eridian nameservers were not
  tried in the browser.
- It was not tested with a real Cloudflare account for this release; the
  code that talks to the providers did not change.
- Cloud providers: unchanged since 1.4.1. Hetzner Cloud is still tested
  against a simulated API only.

## Packages

- Linux amd64 / arm64: `.deb`, `.rpm` and `.tar.gz`.
- Windows x64: no 1.4.3 Windows download. The Windows download stays on
  1.2.1 until a newer MSI has been tested on a Windows device; 1.2.1 nodes
  work with a 1.4.3 controller but cannot be DNS nameservers.
- Every file has a `.sig` (eridian.package/v1) and a raw Ed25519
  `.ed25519.sig`.
