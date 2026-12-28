# eridian.cloud text for 1.5.0

Applied to `site/download/index.html` in the "Website: Eridian 1.5.0
downloads" commit, after the 1.5.0 release build existed (sizes and SHA-256
from `dist/download/1.5.0`); release approved by the user (2026-12-28,
"Release 1.5.0 and roll out").

- Title / h1 / meta, files list, checksums and commands: `1.4.3` → `1.5.0`.
- Upgrade note (`#upgrade`): 1.5.0 upgrades 1.4.3, 1.4.2, 1.4.1, 1.4.0 and
  1.3.0 in place; the controller's database is migrated, so make a backup
  first; Nameserver domain (automatic nameserver names and records); port 53
  beside systemd-resolved needs the package on the nameserver servers too.
- Windows note: the Windows download stays 1.2.1 (works with a 1.5.0 control
  plane).
- Open: the Delivery › Domains screenshot on `/screens/` was taken before
  1.4.2 and still shows the DNS providers panel there; no screenshot of the
  Nameserver domain control yet.
