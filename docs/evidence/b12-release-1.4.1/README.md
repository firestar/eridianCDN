# B12: Eridian 1.4.1 release (OVHcloud fix), publish and controller upgrade (2026-12-27)

Approved by the user for this card only: merge r17-ovhlive, push, sign with
the release key, publish eridian.cloud, upgrade the meridian-01 controller.
Not done (not approved): edges, new cloud servers, DNS changes, force push,
deleting anything (old releases, branches, backups, the B11 console and its
stored login).

Gate: B11's real OVHcloud run 2 passed (create, host firewall loaded,
enroll, nameserver on/off, reboot with no unfiltered window, removal,
inventory equal before/after); see `docs/evidence/b11-ovh-live/README.md`.

## Commits (feature/mcp, pushed 6ca78d1..165f26a)

| Commit | What |
| --- | --- |
| merge of r17-ovhlive (9534cf8) | Merge OVHcloud host firewall fallback (B11) for Eridian 1.4.1 |
| 6c9f6b60043f | Release notes: Eridian 1.4.1 (release commit, SOURCE_DATE_EPOCH 1798354283) |
| 165f26a | Website: Eridian 1.4.1 downloads |

Pre-checks: feature/mcp and origin/feature/mcp both at 6ca78d1 before the
merge and again before the push; main worktree and wt/r17-ovhlive clean.
Secret scan of 6ca78d1...r17-ovhlive (private keys, AWS/DigitalOcean token
shapes, 32-hex and 12-digit numbers, mail addresses, public-looking IPv4):
only owner@example.com, documentation ranges (192.0.2/198.51.100/203.0.113,
2001:db8::) and long test names. One OVH-range example address
(51.68.10.20) in `web/src/dns/portAdvice.test.ts` was replaced by
198.51.100.20 in the release commit (not known to be real; replaced to be
safe).

Release commit content: final `docs/release/notes-1.4.1.md` (OVHcloud
projects that cannot create security groups now work with the firewall on
the server itself, why that is weaker; OVHcloud tested with one real server
and what was not covered; Hetzner Cloud still simulated only; Windows stays
1.2.1), `docs/release/site-1.4.1.md`, guide line in
`site/guide/reference.html`.

## Tests on the release commit (`dist/scratch/release-1.4.1.sh`)

- govulncheck `./cmd/eridian`: no vulnerabilities; `npm audit --omit=dev`: 0.
- `go test ./... -count=1`: 76 packages ok, 0 FAIL (go1.26.12).
- `TestUpgradeFrom130` on the real 1.3.0 fixture `wt/up130/.fixture/up130`:
  PASS (5 accounts, 3 provisions / 4 servers, 2 nodes kept).
- vitest: 54 files, 569 tests passed.
- `scripts/release-candidate.sh` (release key, PREV_VERSION 1.4.0):
  reproducible, signatures, package-static x4, smoke amd64/arm64, lifecycle
  + upgrade-rollback amd64 deb and rpm: pass. Skipped as in 1.4.0: arm64
  lifecycle/upgrade (no arm64 host), Windows exe/MSI (no Windows device).
  Note: this drill's "previous" package is this tree stamped 1.4.0.
- Extra upgrade-rollback drills from the real signed packages
  (`scripts/test-packages.sh` with SKIP_LIFECYCLE=1, postgres:18 image,
  offline): signed `eridian_1.4.0_amd64.deb` -> 1.4.1: ALL PASSED; signed
  `eridian_1.3.0_amd64.deb` -> 1.4.1: ALL PASSED (both debs checked against
  their SHA256SUMS first). Logs in `dist/rc/1.4.1/evidence/`.
- `go test ./site/...` after the site bump: ok.

## Build and signatures

`NO_WINDOWS=1 dist/scratch/assemble-download-v.sh 1.4.1 1798354283 6c9f6b60043f`:
33 files in `dist/download/1.4.1`. `release verify -published`: 9 files,
SHA256SUMS signature and manifest (published, release key
`ed25519:NSY6DVgr4pmOiekSYL4vdv8l403CR7nqDoIuQk/fy1A=`, same as before); all
`.sig` verify; openssl verified 11 raw Ed25519 signatures.

- `eridian_1.4.1_amd64.deb` sha256 `3599e97e68bef55c77619d0e4c5b90579844b077ef7baaab8eed051b9957019e`
- `SHA256SUMS` sha256 `0e500a9df5950cefe8e9c58a353582c06a43921cd4ed0c89187ad696a9bf6a65`
- No Windows 1.4.1 file; the site keeps the 1.2.1 Windows zip.

## Published site (Infra session, publish-www.sh, via the chat session)

`dist/scratch/verify-live-1.4.1.sh` against https://eridian.cloud/download/:

- page title `Download Eridian 1.4.1`; live index.html byte-identical to
  `site/download/index.html` at 165f26a;
- all 33 files answer 200 and are byte-identical to `dist/download/1.4.1`;
  `eridian-release.pub` / `.pem` identical;
- `sha256sum -c SHA256SUMS`: all OK; SHA256SUMS and deb digests as above;
  openssl verifies SHA256SUMS and amd64 deb raw signatures;
  `release verify -published` on the downloaded set: ok;
- older downloads still 200: 1.4.0 (SHA256SUMS unchanged, deb), 1.3.0
  (SHA256SUMS unchanged, deb), 1.2.1 (SHA256SUMS, Windows zip), 1.1.14,
  1.1.0.
- Browser: desktop 1280 and mobile 375 show 1.4.1 and the new upgrade note
  (host firewall, why weaker, OVHcloud real server, Hetzner simulated);
  Windows tab: "The Windows download is version 1.2.1. It works with a
  1.4.1 control plane ...".

## meridian-01 controller upgrade 1.4.0 -> 1.4.1

Before:

- state dump `/root/state-before-1.4.1.raw.jsonl` (version, nodes, cloud
  accounts, providers, alerts, provisions);
- encrypted backup `/var/backups/eridian-1.4.0-before-1.4.1.mbak`
  (passphrase file `/root/eridian-backup-pass-1.4.1`, root 0600; not
  recorded anywhere else); `eridian backup verify`: schema 15, CA key
  decrypts, master key and 2 stored credentials decrypt, "valid and
  restorable";
- data copy `/var/backups/eridian-pre-1.4.1-202612270652.tgz` (controller
  data + /etc/eridian, 43 entries);
- rollback steps `/root/rollback-1.4.1.txt`: stop; `eridian backup restore
  --in <mbak> --passphrase-file <file> --force` (or untar the copy);
  `dpkg -i /tmp/eridian-1.4.0-build/eridian_1.4.0_amd64.deb` (sha256
  3d1bb62b... equals the signed 1.4.0 deb, re-checked); start; check version
  and /healthz.

Rebuild on the host (public repo, commit 6c9f6b60043f, epoch 1798354283,
`scripts/package-linux.sh`, `/tmp/build-1.4.1.sh`, log
`/root/build-1.4.1.log`): `eridian_1.4.1_amd64.deb` sha256 equal to the
signed release (`sha256sum -c` OK); amd64 binary sha256 `defcafdf...57a8`
equal to the candidate's. `eridian upgrade check` with the new binary:
schema 15 supported, integrity ok, Compatible. Installed with `dpkg -i`
only after the digest check; log `/root/deploy-1.4.1.log`.

After (state `/root/state-after-1.4.1.raw.jsonl`):

- `eridian 1.4.1 (commit 6c9f6b60043f ...) go1.26.12`, service active,
  /healthz 200, schema still 15 (15 migrations; no migration);
- served console bundle `index-B9obeVR-.js` / `index-Cb24VBgl.css` = the
  release's embedded dist;
- three edges (eu-v6-01, us-east-v6-01, us-west-v6-01, still 1.2.1):
  connectivity online, status ok, checks inventory/shares/transfer ok,
  delivery active;
- HTTPS: cdn.mcbans.com and the eu / us-east / us-west regional names answer
  over HTTPS with a valid certificate (307 to the nearest edge's own name,
  final 200);
- alerts: 19, all resolved, none new; journal: no warnings since start;
- nodes, cloud accounts (one AWS account, connected), providers (all 8
  available) and provisions (3 completed, 1 failed, 20 canceled): identical
  to before;
- readiness: ready, egress ok, firewall ok. Release feed: right after the
  install it still had the 404 from before the site went live (it retries a
  failed fetch after ttl/10 = 6 min); at 07:15 UTC "4 packages of version
  1.4.1 are offered from the signed release feed", all four Linux packages
  `reachable`, digests equal to the signed SHA256SUMS; packages warning only
  for the missing Windows MSI.

## Still open

- Edges stay on 1.2.1 (replacing them was not approved).
- Hetzner Cloud never tested with a real server; OVHcloud only one server
  (GRA11, agent role, project without room for security groups); IPv6 and
  non-egress sources not probed.
- No 1.4.1 Windows installer or zip; the Windows download stays 1.2.1.
- arm64 package lifecycle/upgrade tests skipped (no arm64 host).
- GitHub reported 5 Dependabot alerts (2 critical, 3 moderate) on the
  repository's default branch at push time; govulncheck and npm audit on the
  release tree found none.
