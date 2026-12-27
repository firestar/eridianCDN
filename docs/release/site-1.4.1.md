# eridian.cloud text for 1.4.1

Applied to `site/download/index.html` in the "Website: Eridian 1.4.1
downloads" commit, after the 1.4.1 release build existed (sizes and SHA-256
from `dist/download/1.4.1/files.json`); publishing approved by the user
(card B12, 2026-12-27).

- Title / h1 / meta: `1.4.0` → `1.4.1`.
- Upgrade note (`#upgrade`):

  > **1.4.1 upgrades 1.4.0 and 1.3.0 in place.** Install the new package
  > over the old one; controllers and nodes keep their data and no
  > migration runs. New: OVHcloud projects that cannot create security
  > groups now work, with the firewall on the server itself (nftables).
  > That is weaker than a provider firewall: the provider filters nothing,
  > root on the server can turn it off, and there is a short moment at
  > first boot before it loads. OVHcloud was tested with one real server;
  > Hetzner Cloud still against a simulated API only.

- Windows note: the Windows download stays 1.2.1 (works with a 1.4.1
  control plane; no nameserver on Windows yet; no tested newer MSI).
- Files list, checksums and commands: replace every `1.4.0` with `1.4.1`
  from the generated `files.json`.

Guide page updated in the release commit: `site/guide/reference.html`
(cloud servers line: OVHcloud tested with a real server since 1.4.1, the
host firewall and why it is weaker; Hetzner Cloud simulated only).
