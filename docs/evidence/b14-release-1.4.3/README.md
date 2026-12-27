# B14: Eridian 1.4.3 release (DNS provider accounts can be edited), 2026-12-27

Approved by the user ("add edit to the accounts", then "deploy it"): website
downloads and the meridian-01 controller. Not done (not approved): edges, DNS
changes, deleting anything other than the oldest site copy (keep-3 rule).

## Commits (feature/mcp, pushed 7fda924..f6b6b03)

| Commit | What |
| --- | --- |
| e9728a2db261 | DNS provider accounts can be edited; notes (release commit, SOURCE_DATE_EPOCH 1798393504) |
| f6b6b03 | Website: Eridian 1.4.3 downloads |

## Tests on the release commit (`dist/scratch/release-1.4.3.sh`)

- govulncheck and `npm audit --omit=dev`: none known.
- Go tests (76 packages), `TestUpgradeFrom130`, vitest (54 files, 569 tests):
  pass.
- Release candidate, second run: reproducible, signatures, package-static x4,
  smoke amd64/arm64, lifecycle and upgrade-rollback amd64 deb and rpm: pass.
  Skipped: arm64 lifecycle/upgrade, Windows exe/MSI.
- **First run failed one check**: `lifecycle:linux-amd64-deb`, "no bootstrap
  token". `scripts/test-packages/container-test.sh` looks for the token file
  the moment `/healthz` answers 200, without waiting. Nothing changed between
  the runs and the second passed, so this is treated as a race in the test.
  The test was not fixed in this release.
- Upgrade-rollback from the real signed 1.4.2, 1.4.1, 1.4.0 and 1.3.0 debs:
  all passed.
- Browser (acmefixture, simulated Cloudflare API): Edit opens the form in
  place with the kind locked; a rename with the credential kept, and
  replacing the token (rotates the stored credential), both saved and the
  test passed. Not tried in the browser: another stored credential, a
  provider of kind eridian. No real Cloudflare token was used.

## Build

33 files in `dist/download/1.4.3`, release key unchanged.

- `eridian_1.4.3_amd64.deb` sha256 `ca7c3a56cc0690a05dc3263dcd6a14ffa94e6a05700a8064fd1012648bd2dfcb`
- `SHA256SUMS` sha256 `7fb6269c1c37226d31658b9a6b3a0a4762a096323411a18aa506817ade6b4335`

## Published site (Infra session)

`dist/scratch/verify-live-1.4.3.sh`: LIVE_OK. Page title 1.4.3 and
index.html identical to f6b6b03; 33/33 files byte-identical; digests,
signatures and manifest verify; 1.4.2, 1.4.1, 1.4.0, 1.3.0, 1.2.1 (Windows
zip), 1.1.14 and 1.1.0 still answer 200.

## meridian-01 controller 1.4.2 -> 1.4.3

- Backup `/var/backups/eridian-1.4.2-before-1.4.3.mbak` (verified: valid and
  restorable; passphrase file `/root/eridian-backup-pass-1.4.3`), data copy
  `/var/backups/eridian-pre-1.4.3-202612271813.tgz`, rollback steps
  `/root/rollback-1.4.3.txt`.
- Rebuilt on the host from the public repository (`/root/build-1.4.3.sh`):
  deb digest equal to the signed release; `upgrade check`: compatible,
  schema 15, no migration.
- After: version 1.4.3 (e9728a2db261), active since 18:14:18 UTC, /healthz
  200, console bundle `index-ByxncdWR.js` (contains the edit form); record
  counts identical before and after (`/root/state-{before,after}-1.4.3.txt`);
  no journal warnings; the three edges (1.2.1) sent heartbeats after the
  restart, status ok, revisions applied; 19 alerts, all resolved.
- HTTPS: cdn.mcbans.com redirects to an edge, which answers 200.
- Not done: signing in to the live console to click Edit (state was read
  from the database read-only, no API session).

## Still open

- The deb lifecycle drill's token race (above).
- Cloud accounts have no Edit: the controller has no update route for them.
- `/screens/`: the Delivery › Domains screenshot predates 1.4.2.
- Edges stay on 1.2.1; Windows download stays 1.2.1.
- GitHub reports 5 Dependabot alerts (2 critical, 3 moderate) on the default
  branch.
