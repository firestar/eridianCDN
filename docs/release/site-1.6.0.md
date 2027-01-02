# eridian.cloud text for 1.6.0

Applied to `site/download/index.html` in the "Website: Eridian 1.6.0
downloads" commit, after the 1.6.0 release build existed (sizes and SHA-256
from `dist/download/1.6.0`); release ordered by the user (2027-01-02).

- Title / h1 / meta, files list, checksums and commands: `1.5.0` → `1.6.0`.
- Upgrade note (`#upgrade`): 1.6.0 upgrades 1.5.0, 1.4.3, 1.4.0 and 1.3.0 in
  place; the controller's database is migrated, so make a backup first; a
  service can deliver a whole website (logins pass through, a visitor's own
  pages are never stored, served on the site's domain); every server that
  serves such a site needs this version; the mode has not been tested with a
  real website yet.
- Windows note: the Windows download stays 1.2.1.
- Open: the homepage use "Whole site" in the section "What people put behind
  it" is still switched off (`data-site-mode="off"`); no screenshot of the
  Delivery mode control yet.
