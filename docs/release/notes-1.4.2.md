## Eridian 1.4.2

1.4.2 upgrades 1.4.1 (and 1.4.0 and 1.3.0) in place. Controllers and nodes
keep their data; the database needs no migration. Only the console, one
controller message and the guide changed: upgrading the controller is
enough, nodes can stay on their version.

Make a backup before you upgrade. To go back, restore the backup and
install the older package.

## DNS provider accounts moved to Accounts

- **Cloudflare, Route 53, Azure DNS, Google Cloud DNS and RFC 2136 accounts
  are now under Accounts › DNS providers.** Add, test and delete them there.
  They used to be at the bottom of Delivery › Domains, where they were hard
  to find. Existing providers and their stored credentials are unchanged.
- **Links lead there** from the DNS page (new "DNS providers" button),
  Delivery › Domains, zone DNS records, certificate validation, and the
  add-domain and move-domain forms.
- **Console search** finds the page by provider name ("cloudflare",
  "route 53") and by "api key" or "api token".
- **Load errors are shown.** When the providers cannot be loaded, the page
  says so and offers a retry; before, the add button was just missing.
- Seeing the page needs the `cluster.read` permission; adding, testing and
  deleting need `cluster.edit`, as before. The API and MCP tools are
  unchanged.

## What was and was not tested

- The new page was tested in a browser against a local controller with a
  simulated Cloudflare API: list, add with a new token, automatic test.
  It was not tested with a real Cloudflare account for this release; the
  code that talks to the providers did not change.
- Cloud providers: unchanged since 1.4.1. Hetzner Cloud is still tested
  against a simulated API only.

## Packages

- Linux amd64 / arm64: `.deb`, `.rpm` and `.tar.gz`.
- Windows x64: no 1.4.2 Windows download. The Windows download stays on
  1.2.1 until a newer MSI has been tested on a Windows device; 1.2.1 nodes
  work with a 1.4.2 controller but cannot be DNS nameservers.
- Every file has a `.sig` (eridian.package/v1) and a raw Ed25519
  `.ed25519.sig`.
