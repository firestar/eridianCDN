# B13: Eridian 1.4.2 release (DNS providers under Accounts), 2026-12-27

Approved by the user ("release it"): website downloads and the meridian-01
controller. Not done (not approved): edges, DNS changes, deleting anything
other than the oldest site copy (the user's keep-3 rule).

## Commits (feature/mcp, pushed 83d59f0..b081853)

| Commit | What |
| --- | --- |
| 78bdf81843f1 | DNS provider accounts move to Accounts › DNS providers; notes (release commit, SOURCE_DATE_EPOCH 1798361346) |
| b081853 | Website: Eridian 1.4.2 downloads |

## Tests on the release commit (`dist/scratch/release-1.4.2.sh`)

- govulncheck and `npm audit --omit=dev`: none known.
- Go tests, `TestUpgradeFrom130`, vitest (54 files, 569 tests): pass.
- Release candidate: reproducible, signatures, package-static x4, smoke
  amd64/arm64, lifecycle and upgrade-rollback amd64 deb and rpm: pass.
  Skipped: arm64 lifecycle/upgrade, Windows exe/MSI.
- Upgrade-rollback from the real signed 1.4.1, 1.4.0 and 1.3.0 debs: all
  passed.
- Browser (acmefixture, simulated Cloudflare API): the new tab lists
  providers; adding one with a new token stored it and its test passed;
  search "cloudflare" lists the tab; Delivery › Domains and the DNS page
  link to it; 375 px width checked. No real Cloudflare token was used.

## Build

33 files in `dist/download/1.4.2`, release key unchanged.

- `eridian_1.4.2_amd64.deb` sha256 `36e1a651fe574df1d9e6b4f5b412c6561437ba8929d2651a4d9bf1bb6d6814ab`
- `SHA256SUMS` sha256 `5611027e0262de722e8fa423f63ec846fd8300c6873111a42c9c0e45ac7a01d8`

## Published site (Infra session)

`dist/scratch/verify-live-1.4.2.sh`: LIVE_OK. Page title 1.4.2 and
index.html identical to b081853; 33/33 files byte-identical; digests,
signatures and manifest verify; 1.4.1, 1.4.0, 1.3.0, 1.2.1 (Windows zip),
1.1.14 and 1.1.0 still answer 200.

## meridian-01 controller 1.4.1 -> 1.4.2

- Backup `/var/backups/eridian-1.4.1-before-1.4.2.mbak` (verified: valid and
  restorable; passphrase file `/root/eridian-backup-pass-1.4.2`), data copy
  `/var/backups/eridian-pre-1.4.2-202612270904.tgz`, rollback steps
  `/root/rollback-1.4.2.txt`.
- Rebuilt on the host from the public repository
  (`/root/build-1.4.2.sh`): deb digest equal to the signed release; `upgrade
  check`: compatible, schema 15, no migration.
- After: version 1.4.2 (78bdf81843f1), active, /healthz ok, console bundle
  `index-CEigxoG0.js`; record counts identical before and after
  (`/root/state-{before,after}-1.4.2.txt`), including the existing
  Cloudflare provider (last test ok, from before the upgrade); no journal
  warnings; three edges (1.2.1) online, status ok, revisions applied; 19
  alerts, all resolved.
- HTTPS: cdn.mcbans.com and the eu / us-east / us-west names answer 200 with
  a valid certificate.
- State was read from the database read-only (no API session), so cloud
  readiness and the release feed were not checked this time.

## Still open

- `/screens/`: the Delivery › Domains screenshot predates 1.4.2.
- Edges stay on 1.2.1; Windows download stays 1.2.1.
- GitHub reports 5 Dependabot alerts (2 critical, 3 moderate) on the default
  branch.
