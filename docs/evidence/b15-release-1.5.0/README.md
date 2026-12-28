# Eridian 1.5.0 release (2026-12-28)

Release approved by the user ("Release 1.5.0 and roll out"; later "deploy
it"). Content: automatic nameserver names (Nameserver domain) and the port 53
bind fix. Feature evidence: `docs/evidence/r18-nsauto/`.

- Release commit `f06c7b357a04bf912496d9c03e43e059df0bf0a5`, epoch 1798435480.
- Site commit `44d340a` "Website: Eridian 1.5.0 downloads".
- `eridian_1.5.0_amd64.deb` sha256 `6bb16dc16b6e9ad12c5f3d6365f77f3d979fb56ae97e13fed9528d13048c0de2`
- `SHA256SUMS` sha256 `e7af0afa7ae2e930fdd9cc3a444297c88ebc8b1cce1cab5a8c7013089406a18b`

## Build (`dist/scratch/release-1.5.0.sh`)

Run 1 stopped at the release candidate: the arm64 systemd suites were skipped
because the arm64 guest images were looked for under `meridianCDN/dist/pkgtest`
while they are in the project folder's `dist/pkgtest/arm64-images`, and the
new rule fails a candidate whose port 53 checks did not run
(`port53:linux-arm64-rpm: fail port 53 checks did not run`). Everything else
in run 1 passed. Run 2 set `ERIDIAN_ARM64_IMAGES` and passed (exit 0, 33 min):

    no known vulnerabilities
    go tests ok: 77 packages ok, 0 FAIL lines            (run 1; run 2 the same script)
    --- PASS: TestUpgradeFrom130
    Test Files 54 passed (54) / Tests 584 passed (584)
    pass lifecycle / upgrade-rollback: linux-amd64-deb, linux-amd64-rpm, linux-arm64-rpm, linux-arm64-deb
    pass port53: linux-amd64-rpm, linux-arm64-rpm, linux-arm64-deb
    skip smoke:windows-amd64-exe, lifecycle/upgrade-rollback:windows-amd64-msi   (no 1.5.0 Windows build)
    upgrade-rollback from signed 1.4.3 / 1.4.2 / 1.4.1 / 1.4.0 / 1.3.0 deb: ALL PASSED
    verified 9 files, SHA256SUMS signature and manifest (published, release key)
    files 33
    BUILD_READY

Both runs built the same amd64 deb (same sha256): the build is reproducible.

Before the release, one full `go test ./...` on the merged branch had a single
failure, `TestPeerSetDeltas` (`internal/control`, "peer set revision 3 -> 5").
It was not reproduced (40 runs alone, 6 runs of the package with `-race`, 40
runs on 1.4.3) and did not occur in the release runs; the cause is not known.

## Site

Published by the Infra session (release directory `20261228T061555Z` on
eridian-web-01). `dist/scratch/verify-live-1.5.0.sh`:

    title: <title>Download Eridian 1.5.0 · Linux packages and Windows zip</title>
    index.html identical to site commit
    identical 33/33
    SHA256SUMS: all OK
    Signature Verified Successfully (SHA256SUMS, amd64 deb)
    old downloads 1.4.3 .. 1.1.0: 200, SHA256SUMS of 1.4.3 .. 1.3.0 unchanged
    LIVE_OK

## meridian-01

The controller was upgraded at the user's order while run 2 was still
building, from the run 1 package (amd64 fully tested and signed; same sha256
as the final package). `/root/deploy.sh 1.5.0 f06c7b35… 1798435480 6bb16dc1…`
(rebuild on the host, checksum compared, tar backup, install):

    eridian 1.5.0 (commit f06c7b357a04, built 2026-12-28T05:24:40Z)
    DEPLOY_DONE, service active, GET /api/v1/version 1.5.0
    eu / us-east / us-west / asia .cdn.mcbans.com 200, cdn.mcbans.com/files/hello.txt 200

Nameserver domain set to `synload.com` (cluster settings revision 2), no
confirmation needed because the typed names already were ns1 to ns4:

    asia-v7-01 ns1.synload.com #1 in_sync      -> 139.162.79.208
    eu-v7-01 ns2.synload.com #2 in_sync        -> 142.93.98.112
    us-east-v7-01 ns3.synload.com #3 in_sync   -> 162.216.16.20
    us-west-v7-01 ns4.synload.com #4 in_sync   -> 45.63.55.76

The four A records did not exist before and were created at Cloudflare by the
controller (answers read from `andy.ns.cloudflare.com`). This was the first
run of the feature against a real DNS provider.

## Not done

- The four cloud servers still run 1.4.3 (they cannot be upgraded in place).
  Their nameservers listen through the manual `nameserver.listen` set on
  2026-12-27; the bind fix reaches them when they are replaced.
- `synload.com` is still delegated to Cloudflare's nameservers; ns1 to ns4 are
  not its nameservers, and their addresses are not fixed (reserved) addresses.
- No Windows 1.5.0 build; the Windows download stays 1.2.1.
- Take-over and clash were not exercised against the real provider.
