# Releases: build, sign, verify, publish

A release has two parts:

1. **Candidate.** `scripts/release-candidate.sh` builds, tests and signs
   everything locally. It never uploads, tags or deploys. Its manifest says
   publication is `withheld`, and `tools/release verify` refuses a candidate that
   says otherwise.
2. **Publication.** The release owner approves the candidate. The manifest is
   written again as `published`, the files go to eridian.cloud, and the download
   page is updated. See [Publication](#publication).

Releases since 1.0.1 were made this way, signed with the release key. What each
one contains is in `docs/release/notes-<version>.md`. 1.0.0 was withdrawn.

## One command

```
VERSION=1.0.0-rc.1 PREV_VERSION=0.9.0 COMMIT=<sha> SOURCE_DATE_EPOCH=<commit time> \
  scripts/release-candidate.sh            # -> dist/rc/1.0.0-rc.1/
```

Steps (exit 1 if any check fails; manifest and notes are still written):

1. Builds `tools/release`, `tools/signpkg` and, for linux/amd64 and
   linux/arm64, `tools/nsdrill`.
2. Snapshots the source tree (excluding `dist/`, `web/node_modules/`) into a
   temp dir and records its SHA-256, so concurrent edits cannot leak in. Builds
   everything **twice** from it, the second time with an empty `GOCACHE`
   (binaries for linux/amd64, linux/arm64, windows/amd64 via `scripts/build.sh`;
   `.deb` and `.rpm` via `scripts/package-linux.sh`; SPDX SBOM) and requires
   byte-identical SHA-256 digests (`reproducible`).
3. Signs every artifact (`<file>.sig`, see Signing) and verifies each.
4. Static package checks (`dpkg-deb`; `rpm` on the host, else the real rpm
   of the local Fedora test image), binary smoke (`eridian version` natively,
   linux/arm64 through `qemu-aarch64-static` in the local qemu helper
   image).
5. Drills, offline (`--network none`), each only when its docker images are
   already local (nothing is pulled; a missing image is a recorded `skip`):
   - `scripts/test-packages/container-test.sh` (Debian `TEST_IMAGE`): clean
     install, service user, restart, remove, reinstall, backup/restore, purge,
     node-role install → `lifecycle:linux-amd64-deb`.
   - `scripts/test-packages/upgrade-test.sh` (same image): install
     `PREV_VERSION` → upgrade check with the new binary → upgrade → rollback
     (restore + downgrade) → roll forward → remove / purge / full wipe → clean
     reinstall → `upgrade-rollback:linux-amd64-deb`.
   - `scripts/test-packages/systemd/run.sh` with `SUITES="lifecycle upgrade"`:
     real dnf/apt under real systemd PID 1, `PREV_VERSION` → candidate.
     `host-test.sh` (lifecycle: sandbox applied, restart, crash restart,
     upgrade, remove, reinstall, all roles under the sandbox, root enroll
     ownership) and `host-upgrade.sh` (upgrade/rollback: backup, upgrade check,
     upgrade, stop + restore + package downgrade, roll forward, remove/wipe,
     clean reinstall). amd64 rpm in the privileged systemd rpm test
     container; arm64 rpm and deb in full `qemu-system-aarch64` guests
     (Fedora 41 / Debian 13 cloud images in `ERIDIAN_ARM64_IMAGES`, default
     `dist/pkgtest/arm64-images`; fetch once with
     `scripts/test-packages/systemd/fetch-arm64-images.sh`), both guests in
     parallel, ~10-20 min. → `lifecycle|upgrade-rollback:linux-<amd64|arm64>-rpm`,
     `lifecycle|upgrade-rollback:linux-arm64-deb`.
   Build the images once with `scripts/test-packages/systemd/run.sh <v1> <v2>
   all amd64`, `... all arm64` and `... rpm arm64-user`.
   Both systemd suites also check the nameserver on its default `:53` beside
   the real systemd-resolved, with `tools/nsdrill` passed as
   `ERIDIAN_NS_DRILL` → `port53:linux-amd64-rpm`, `port53:linux-arm64-rpm`,
   `port53:linux-arm64-deb`. These are mandatory: they are `fail`, not `skip`,
   when the checks were skipped or the images are missing, so a run with
   `CONTAINER_TESTS=no` exits 1. In a manual `run.sh` without
   `ERIDIAN_NS_DRILL` the suites pass and their logs say
   `port 53 checks SKIPPED: ERIDIAN_NS_DRILL not set`.
   The upgrade suite expects the previous version to be silent on `:53` only
   if it is older than 1.5.0 and its unit lacks the fix (`AF_NETLINK`). The
   script builds `PREV_VERSION` from the current tree, so there the previous
   version answers too; to see the old defect and its repair, run `run.sh` by
   hand with the released 1.4.3 packages as v1.
6. Writes `release-manifest.json` (`eridian.release_manifest/v1`) and
   `RELEASE-NOTES.md` (hand-written `docs/release/notes-<version>.md` + generated
   artifact table, platform matrix, checks and the explicit list of
   **unsigned, untested and withheld** items), signs both, writes and signs
   `SHA256SUMS`.
7. `tools/release verify`: SHA256SUMS signature, every digest and `.sig`, no
   unlisted files, manifest digests agree, publication still withheld.

Logs of the drills: `<outdir>/evidence/`.

## Third-party licence notices

`internal/licenses/THIRD-PARTY-NOTICES.txt` holds the licence texts of the Go
modules, the Go standard library and the npm packages in a release. It is in the
`.deb` and `.rpm` (`/usr/share/doc/eridian/`), the `.tar.gz`, the `.zip` and the
MSI, and `eridian licenses` prints it. A test fails when it is out of date.

After changing a dependency or the Go version, with `npm ci` done in `web/`:

```
go run ./tools/notices
```

It fails on a missing or unknown licence, and on a copyleft licence without an
entry in `reviewed` (`tools/notices/collect.go`). Read the licence before adding one.

Pack the plain downloads with `scripts/package-archives.sh BINDIR OUTDIR`, so that
the `.tar.gz` and `.zip` include the notices.

## Windows (native)

Windows checks run only on a native Windows 11 x64 machine, never on a hosted runner. From the candidate's exact
`eridian-<v>-windows-amd64.exe` (reproducible, so a `scripts/build.sh` build
with the same `VERSION`/`COMMIT`/`SOURCE_DATE_EPOCH` is byte-identical) and a
`PREV_VERSION` exe, on that machine:

1. `installer\windows\build-msi.ps1` for both (WiX 5.0.2).
2. `eridian.exe version` + `config example/validate` → `smoke:windows-amd64-exe`.
3. `installer\windows\test-msi.ps1` → `lifecycle:windows-amd64-msi`.
4. `installer\windows\test-msi-upgrade.ps1` → `upgrade-rollback:windows-amd64-msi`.

Stage `checks.tsv`, the drill logs and `inputs.sha256` (digests of both executables and MSIs)
in the directory specified by `WINDOWS_EVIDENCE` (default `docs/evidence/windows-msi/`).
Set `WINDOWS_MSI` to the tested MSI path or place it in `dist/windows-msi/` under its default name.
`release-candidate.sh` checks the candidate executable and MSI against the recorded digests
(`provenance:windows-amd64-msi`) before signing and listing the MSI.
Without matching evidence, the Windows checks report `skip` with a reason and the MSI target reports `not_built`.

Other checks run elsewhere fold in with `EXTRA_CHECKS=<tsv>`.
Format: one `<id>\t<pass|fail|skip>\t<detail incl. actual OS>` per line;
later lines override earlier ones. Ids: `smoke:windows-amd64-exe`,
`lifecycle:windows-amd64-msi`, `upgrade-rollback:windows-amd64-msi`,
`package-static|lifecycle|upgrade-rollback:linux-<amd64|arm64>-<deb|rpm>`,
`smoke:linux-<amd64|arm64>-bin`.

## Output

| File | Content |
| --- | --- |
| `eridian-<v>-<os>-<arch>[.exe]` | static binaries, `-trimpath`, `-buildid=`, stamped version/commit/date |
| `eridian_<v>_<arch>.deb`, `eridian-<v>-<rel>.<arch>.rpm` | Linux packages (`tools/mkpkg`, timestamps from `SOURCE_DATE_EPOCH`) |
| `Eridian-Node-<v>-x64.msi` | Windows node installer built on the Windows machine (WiX 5.0.2), included only with matching native evidence; not covered by the reproducibility check or the SBOM |
| `sbom.spdx.json` | SPDX 2.3: each artifact (SHA-256), Go modules and stdlib read from the binaries' build info, npm runtime packages of the embedded console (dev tooling excluded), package → binary relationships |
| `release-manifest.json` | artifacts, signing key, per-target status (`verified`, `partially_verified`, `untested`, `failed`, `not_built`), checks, gaps |
| `RELEASE-NOTES.md` | human notes + generated sections |
| `SHA256SUMS` | digests of everything above |
| `*.sig` | detached signatures |

## Signing

Scheme: Ed25519 over `eridian.package/v1\n<file name>\nsha256:<hex>\n`
(`internal/enroll/remote/pkgsig.go`). It is the same format the controller
checks for Eridian-initiated installs (`controller.remote_enroll.trusted_keys`),
so a release key fingerprint can be pinned there directly.

- **Test key (default):** `scripts/release-candidate.sh` generates a fresh key
  in a temp directory and deletes it on exit. The manifest records
  `key_kind: "test"` and the notes say TEST KEY. Use this for every drill.
- **Release key:** generated once on an offline machine
  (`go run ./tools/signpkg genkey -out release.key`), kept offline, never in
  the repository, CI variables or this environment. The release owner runs
  `SIGNING_KEY=/media/offline/release.key KEY_KIND=release scripts/release-candidate.sh`
  on that machine (or signs the produced files with `tools/signpkg sign` and
  re-runs `tools/release manifest` + `verify`). `SIGNING_KEY` must be an absolute
  path: the script works in a temporary copy of the source. The public half is
  `eridian-release.pub` (`trusted_keys` format) and `eridian-release.pem`
  (OpenSSL), both on the download page. Controllers trust this key out of the box
  when they fetch packages for new cloud servers.
- Print a key's trusted_keys entry: `go run ./tools/signpkg pub -key <file>`.

Verify a downloaded candidate:

```
go run ./tools/release verify -dir dist/rc/<v> -pub ed25519:<key>
go run ./tools/signpkg verify -pub ed25519:<key> dist/rc/<v>/eridian_<v>_amd64.deb
```

Not produced (listed as gaps in every manifest): format-native signatures —
Debian `debsig`/`dpkg-sig`, RPM GPG header signatures, Windows Authenticode for
`.exe`/`.msi`. Those need the respective release keys and tooling (`rpmsign`,
`signtool`) on the release host.

## Versions

Semver. Debian packages map a pre-release to `~` (`1.0.0-rc.1` → `1.0.0~rc.1`)
so dpkg orders rc before final; RPM uses `Version 1.0.0, Release rc.1`, which
rpm also orders before the final `Release 1`. The binary always prints the
semver form. The MSI ProductVersion must be numeric, so `build-msi.ps1` drops
the pre-release (`1.0.0-rc.2` → `1.0.0`): an rc MSI and the final MSI of the
same `a.b.c` share a ProductVersion, and Windows Installer does not treat
rc → final as a major upgrade. Uninstall the rc MSI (data is kept) before
installing the final; the manifest lists this as a gap for pre-release
candidates.

## Publication

Only the release owner approves a release, after the candidate has a release-key
signature and every target is `verified` or its gap is accepted. Then:

1. **Notes.** `docs/release/notes-<version>.md` lists the changes, the packages
   and what is not included (for example the Windows MSI while it is untested).
2. **Manifest.** Write it again as published, sign it again and check:

   ```
   go run ./tools/release manifest ... -key-kind release -approve-publication
   go run ./tools/release verify -dir <dir> -pub ed25519:<key> -published
   ```

   `-approve-publication` needs `-key-kind release`. Production rollout stays
   `not_approved` in the manifest: that is a separate decision (below).
3. **OpenSSL signatures.** `.sig` files use Eridian's own format. Also make a
   plain Ed25519 signature `FILE.ed25519.sig` for each file with
   `go run ./tools/signpkg sign-raw`. Anyone can check it:

   ```
   openssl pkeyutl -verify -pubin -inkey eridian-release.pem -rawin -in FILE -sigfile FILE.ed25519.sig
   ```

4. **Files.** Upload every file of the release to
   `https://eridian.cloud/download/<version>/`: packages, archives, `.sig`,
   `.ed25519.sig`, `SHA256SUMS`, `release-manifest.json`, the SBOM,
   `RELEASE-NOTES.md` and `files.json`. Controllers read `SHA256SUMS` and
   `SHA256SUMS.ed25519.sig` there to fetch packages for new servers, so a release
   without this step breaks cloud provisioning for that version.
5. **Download page.** Update `site/download/index.html` (version, names, sizes,
   SHA-256), `site/download/download_test.go` and the version in
   `site/guide/index.html`, run `go test ./site/...`, and publish the site.
6. **Check the live site.** The download page shows the new version, and a package
   and `SHA256SUMS` download with matching digests.

A pushed commit or tag is not a release. The release is done when step 6 passes.

## Rollout

Upgrade the controller first, then servers in stages: a few held or low-traffic
servers, then the rest. See
[backup, upgrade and recovery](backup-upgrade-recovery.md).
