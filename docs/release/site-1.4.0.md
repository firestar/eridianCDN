# eridian.cloud text for 1.4.0

Applied to `site/download/index.html` in the "Website: Eridian 1.4.0
downloads" commit, after the 1.4.0 release build existed (sizes and SHA-256
from `dist/download/1.4.0/files.json`); publishing approved by the user
(card B10, 2026-12-26).

- Title / h1 / meta: `1.3.0` → `1.4.0`.
- Upgrade note (`#upgrade`):

  > **1.4.0 upgrades 1.3.0 in place.** Install the new package over the old
  > one; controllers and nodes keep their data and no migration runs. New:
  > cloud servers at Hetzner Cloud, DigitalOcean, Vultr, Akamai Linode and
  > OVHcloud (Linux only). DigitalOcean, Akamai Linode and Vultr were
  > tested with a real server each; OVHcloud and Hetzner Cloud against
  > simulated APIs only (no real server). Start with one small server.

- Windows note: the Windows download stays 1.2.1 (works with a 1.4.0
  controller; no nameserver on Windows yet; no tested 1.4.0 MSI).
- Files list, checksums and commands: replace every `1.3.0` with `1.4.0`
  from the generated `files.json`.

Guide pages already updated in this branch: `site/guide/reference.html`
(cloud servers line lists the eight providers and says which of the five
new ones were tested with real servers).
