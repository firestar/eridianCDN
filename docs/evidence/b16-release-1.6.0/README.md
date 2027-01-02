# Eridian 1.6.0 release evidence (2027-01-02)

Content: site delivery mode (contract v51, `docs/site-mode-contract.md`),
store migrations 19 and 20.

## How it was put together

- Packages S0 to S4 were built on branches `r19-site`, `r19-s1` to `r19-s4`.
  The planned package S5 (integration, end-to-end login flow, security
  review) did not run: the review sessions of S1 and S3 were lost when the
  build machine's disk ran full on 2027-01-01. The owner session merged the
  four branches itself on 2027-01-02.
- One merge conflict: `internal/mcpmodules/parity_test.go`. Result:
  `knownGaps` holds one entry, `POST /api/v1/services/{id}/dns/sync` (the MCP
  tool has no sync action).
- A code-reading review of about 15 minutes (no tests run) found no path that
  stores or serves an answer to a request with `Cookie` or `Authorization`,
  and 11 defects. Fixed before the release, each with unit tests: cache key
  poisoning through `Connection`, HTTP/3 GET seen as having a body, spoofable
  forwarding headers, records of an unreadable service removed, a domain left
  without records. Not fixed: see "Known weaknesses" in
  `docs/release/notes-1.6.0.md` and contract section 16.

## Build

- Release commit `7b8f5f52a6fe` (epoch 1798866480), site commit `7821f9d`.
- `dist/scratch/release-1.6.0.sh`, one run, exit 0, 35 minutes:
  - govulncheck and `npm audit --omit=dev`: no known vulnerabilities.
  - `go test -timeout 20m ./...`: 77 packages ok, 0 FAIL lines, no retry.
  - `TestUpgradeFrom130`: pass. Web tests: 55 files, 636 tests passed.
  - Release candidate checks: reproducible, signatures, package-static,
    smoke, lifecycle, upgrade-rollback and port53 on amd64 and arm64, deb and
    rpm: all pass. Windows: skipped (no 1.6.0 Windows download).
  - Upgrade and rollback from the signed 1.5.0, 1.4.3, 1.4.0 and 1.3.0 debs:
    all passed. 1.4.2 and 1.4.1 were not run this time.
- `eridian_1.6.0_amd64.deb` sha256
  `c54b9b7b61b74c53cfd5d76e1ad66dceeab7ad8c40f6ece77ca8184a5948c934`;
  `SHA256SUMS` sha256
  `5067279ed3b6f30481dc873eed6f812ba4073c0037ebeb09f162783b822c50d0`.

## Publish

- The usual publishing session was unusable, so the files were copied by
  hand: one tar (33 release files, 3 site pages) uploaded to a temporary
  token-protected receiver on `eridian-web-01` through one temporary firewall
  rule (port 8921 from the build machine only). Rule, receiver and temporary
  files were removed; checked afterwards (no listener, no rule).
- Every file was checked against the build's checksums on the web server
  before the switch. Site copy `releases/20270102T054413Z`.
- `dist/scratch/verify-live-1.6.0.sh`: `LIVE_OK` (title shows 1.6.0, 33/33
  files identical, both signatures verify, older downloads 200, older
  SHA256SUMS unchanged).

## Not proven

- No end-to-end run of site mode: no controller with packaged edges, no real
  login, no real DNS provider, no real browser against an edge.
- The console screens of site mode were not reviewed or walked in a browser
  by the owner session.
- How a 1.5.0 edge refuses a site service was not re-read in the review.

## Controller

- meridian-01 upgraded with `/root/deploy.sh` (rebuild from the pushed commit,
  checksum equal to the release deb, backup
  `/var/backups/eridian-pre-1.6.0-202701020544.tgz`): `eridian 1.6.0 (commit
  7b8f5f52a6fe)`, service active, no warnings in the journal in the first
  minutes.
- After the upgrade: the four region host names and the global host name of
  the live CDN returned 200 over HTTPS, the four nameservers answered, the
  nodes and services API returned 200. The four edge servers still run 1.4.3
  and cannot serve a site service until they are replaced.
