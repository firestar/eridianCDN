# B10: Eridian 1.4.0 release, publish and controller upgrade (2026-12-26)

Approved by the user for this card only: merge r17-cloud, push, sign with the
release key, publish eridian.cloud, upgrade the meridian-01 controller. Not
done (not approved): edge replacement or upgrade, new cloud servers, DNS
changes, deleting releases or branches, force push.

## Commits (feature/mcp, pushed 1edfe99..bddfd49)

| Commit | What |
| --- | --- |
| f510cee | Merge r17-cloud (3d3fc14, B0-B9 budget cloud providers) |
| a56c8bd93b2a | Release notes: Eridian 1.4.0 (release commit, SOURCE_DATE_EPOCH 1798310386) |
| bddfd49 | Website: Eridian 1.4.0 downloads |

Pre-checks: feature/mcp and origin were still at 1edfe99 (nothing moved);
r17-cloud and the main worktree were clean; B9 done and reviewed (3d3fc14).
Secret scan of 1edfe99..r17-cloud (AWS/DigitalOcean token shapes, 36/64-char
keys, private keys, mail addresses, account numbers, IPv4 in evidence and
notes): only documented fixture tokens in the mocks and 127.0.0.1.

Notes fixes in the release commit: a bullet that had lost its first line
(release feed rpm name / loopback URL rule) restored; a plain summary of what
was tested with real servers; Windows line says the download stays 1.2.1.

## Tests on the release commit (`dist/scratch/release-1.4.0.sh`)

- govulncheck `./cmd/eridian`: no vulnerabilities; `npm audit --omit=dev`: 0.
- `go test ./... -count=1`: 76 packages ok, 0 FAIL (go1.26.12).
- `TestUpgradeFrom130` on the real 1.3.0 fixture `wt/up130/.fixture/up130`:
  PASS (5 accounts, 3 provisions / 4 servers, 2 nodes kept).
- vitest: 53 files, 563 tests passed.
- `scripts/release-candidate.sh` (release key): reproducible, signatures,
  package-static x4, smoke amd64/arm64, lifecycle + upgrade-rollback
  1.3.0 -> 1.4.0 for amd64 deb and rpm: pass. Skipped as in 1.3.0: arm64
  lifecycle/upgrade (no arm64 host), Windows exe/MSI (no Windows device).
- `go test ./site/...` after the site bump: ok.

## Build and signatures

`NO_WINDOWS=1 dist/scratch/assemble-download-v.sh 1.4.0 1798310386 a56c8bd93b2a`:
33 files in `dist/download/1.4.0` (deb/rpm amd64+arm64, linux tar.gz x2,
sbom, manifest, notes, files.json, SHA256SUMS, `.sig` and `.ed25519.sig` for
each). `release verify -published`: 9 files, SHA256SUMS signature and
manifest (published, release key); all `.sig` verify; openssl verified 11 raw
Ed25519 signatures; tar.gz binaries byte-identical to the tested candidate.

- `eridian_1.4.0_amd64.deb` sha256 `3d1bb62b60228c7031d10be5538b5d75870d048226a14b8da129815eaff12165`
- `SHA256SUMS` sha256 `f34ebd217b6e7d3231f156060362909fd01ad0cd0c0dff57d7a486e19437cb44`
- No Windows 1.4.0 file: no tested 1.4.0 MSI exists; the site keeps the
  1.2.1 Windows zip.

## Published site (Infra session, publish-www.sh)

`dist/scratch/verify-live-1.4.0.sh` against https://eridian.cloud/download/:

- page title `Download Eridian 1.4.0`; upgrade note and Windows note as in
  `docs/release/site-1.4.0.md`;
- all 33 files answer 200 and are byte-identical to `dist/download/1.4.0`;
  `eridian-release.pub` / `.pem` identical;
- `sha256sum -c SHA256SUMS`: all OK; openssl verifies SHA256SUMS and the
  amd64 deb raw signatures; `release verify -published` on the downloaded
  set: ok;
- older downloads still 200: 1.3.0 (SHA256SUMS unchanged, deb), 1.2.1
  (SHA256SUMS, Windows zip), 1.1.14, 1.1.0. (1.0.1 and 1.0.2 were not on
  the site before this publish either; unchanged.)
- Browser: desktop 1280 and mobile 375 show 1.4.0, the new upgrade note and
  "The Windows download is version 1.2.1 ... works with a 1.4.0 control
  plane".

## meridian-01 controller upgrade 1.3.0 -> 1.4.0

Before:

- state dump `/root/state-before-1.4.0.raw.jsonl` (version, nodes, cloud
  accounts, providers, alerts, provisions);
- encrypted backup `/var/backups/eridian-1.3.0-before-1.4.0.mbak` (passphrase
  file `/root/eridian-backup-pass-1.4.0`, root 0600; the passphrase is not
  recorded anywhere else); `eridian backup verify`: schema 15, CA key
  decrypts, master key and 2 stored credentials decrypt, "valid and
  restorable";
- data copy `/var/backups/eridian-pre-1.4.0-202612261940.tgz`
  (controller data + /etc/eridian, 43 entries);
- rollback steps `/root/rollback-1.4.0.txt`: stop; `eridian backup restore
  --in <mbak> --passphrase-file <file> --force` (or untar the copy); `dpkg -i
  /tmp/eridian-1.3.0-build/eridian_1.3.0_amd64.deb` (its sha256 455dd8d1...
  equals the signed 1.3.0 deb); start; check version and /healthz.
- Checked before installing: 1.4.0's start-up reconcile would only cancel
  17 provisions left `awaiting_approval` whose only server was already
  deleted (B9 settleStuck, record change only); no provision had a failed
  job, so nothing would be deleted at the provider.

Rebuild on the host (public repo, commit a56c8bd93b2a, epoch 1798310386,
`scripts/package-linux.sh`): `eridian_1.4.0_amd64.deb` sha256 equal to the
signed release (`sha256sum -c` OK); both binaries equal the candidate's.
`eridian upgrade check` with the new binary: schema 15 supported, integrity
ok, Compatible. Installed with `dpkg -i`; log `/root/deploy-1.4.0.log`.

After (state `/root/state-after-1.4.0.raw.jsonl`):

- `eridian 1.4.0 (commit a56c8bd93b2a ...) go1.26.12`, service active,
  /healthz 200, schema still 15 (no migration);
- console: sign-in page renders (browser), served bundle
  `index-C-MlSYOF.js` / `index-CwetWStp.css` = the release's embedded dist;
- three edges (eu-v6-01, us-east-v6-01, us-west-v6-01, still 1.2.1):
  connectivity online, status ok, in sync, controller dialing them;
- HTTPS: the global and regional CDN names and each edge's own name answer
  over HTTPS with a valid certificate (lookup 307 to the nearest edge, final
  200);
- alerts: 19, all resolved, none new; journal: no warnings since start;
- cloud accounts: the one AWS account connected, unchanged;
- providers offered: aws, azure, digitalocean, gcp, hetzner, linode, ovh,
  vultr (all 8 available);
- provisions: 3 completed (the live edges), 1 failed, 20 canceled (the 17
  stuck ones settled at start, as expected);
- readiness after the site went live: ready, egress ok, firewall ok, the four
  1.4.0 Linux packages from the signed feed `reachable` with the signed
  digests; packages warning only for the missing Windows MSI.

## Still open

- Edges stay on 1.2.1 (replacing them was not approved).
- OVHcloud and Hetzner Cloud were never tested with a real server; the port
  53 host firewall fix was not re-tested on a real Vultr server.
- No 1.4.0 Windows installer or zip; the Windows download stays 1.2.1.
- arm64 package lifecycle/upgrade tests skipped (no arm64 host), as in 1.3.0.
- GitHub reported 5 Dependabot alerts on the repository's default branch at
  push time; govulncheck and npm audit on the release tree found none.
