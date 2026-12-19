# Release candidates: build, sign, verify

Everything here runs locally. Nothing is uploaded, tagged, published or
deployed by any script. A candidate is **withheld** until the release owner
approves it out of band; `release-manifest.json` says so and
`tools/release verify` refuses a manifest that claims otherwise.

## One command

```
VERSION=1.0.0-rc.1 PREV_VERSION=0.9.0 COMMIT=<sha> SOURCE_DATE_EPOCH=<commit time> \
  scripts/release-candidate.sh            # -> dist/rc/1.0.0-rc.1/
```

Steps (exit 1 if any check fails; manifest and notes are still written):

1. Builds `tools/release` and `tools/signpkg`.
2. Snapshots the source tree (excluding `dist/`, `web/node_modules/`) into a
   temp dir and records its SHA-256, so concurrent edits cannot leak in. Builds
   everything **twice** from it, the second time with an empty `GOCACHE`
   (binaries for linux/amd64, linux/arm64, windows/amd64 via `scripts/build.sh`;
   `.deb` and `.rpm` via `scripts/package-linux.sh`; SPDX SBOM) and requires
   byte-identical SHA-256 digests (`reproducible`).
3. Signs every artifact (`<file>.sig`, see Signing) and verifies each.
4. Static package checks (`dpkg-deb`; `rpm` on the host, else the real rpm
   of the local Fedora test image), binary smoke (`meridian version` natively,
   linux/arm64 through `qemu-aarch64-static` in the local `meridian-pkg-qemu`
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
     clean reinstall). amd64 rpm in the privileged `meridian-systemd-rpm-amd64`
     container; arm64 rpm and deb in full `qemu-system-aarch64` guests
     (Fedora 41 / Debian 13 cloud images in `MERIDIAN_ARM64_IMAGES`, default
     `dist/pkgtest/arm64-images`; fetch once with
     `scripts/test-packages/systemd/fetch-arm64-images.sh`), both guests in
     parallel, ~10-20 min. → `lifecycle|upgrade-rollback:linux-<amd64|arm64>-rpm`,
     `lifecycle|upgrade-rollback:linux-arm64-deb`.
   Build the images once with `scripts/test-packages/systemd/run.sh <v1> <v2>
   all amd64`, `... all arm64` and `... rpm arm64-user`.
6. Writes `release-manifest.json` (`meridian.release_manifest/v1`) and
   `RELEASE-NOTES.md` (hand-written `docs/release/notes-<version>.md` + generated
   artifact table, platform matrix, checks and the explicit list of
   **unsigned, untested and withheld** items), signs both, writes and signs
   `SHA256SUMS`.
7. `tools/release verify`: SHA256SUMS signature, every digest and `.sig`, no
   unlisted files, manifest digests agree, publication still withheld.

Logs of the drills: `<outdir>/evidence/`.

## Windows (native, Peckboard device `windows`)

Windows checks run only on the Peckboard device `windows` (Windows 11 Home
10.0.26300 x64), never on a hosted runner. From the candidate's exact
`meridian-<v>-windows-amd64.exe` (reproducible, so a `scripts/build.sh` build
with the same `VERSION`/`COMMIT`/`SOURCE_DATE_EPOCH` is byte-identical) and a
`PREV_VERSION` exe, on the device:

1. `installer\windows\build-msi.ps1` for both (WiX 5.0.2).
2. `meridian.exe version` + `config example/validate` → `smoke:windows-amd64-exe`.
3. `installer\windows\test-msi.ps1` → `lifecycle:windows-amd64-msi`.
4. `installer\windows\test-msi-upgrade.ps1` → `upgrade-rollback:windows-amd64-msi`.

The results go to `docs/evidence/windows-msi/checks.tsv` (plus the drill logs)
with `inputs.sha256` (digests of both exes and MSIs); the tested MSI goes to
`dist/windows-msi/` (`WINDOWS_MSI`). `release-candidate.sh` folds them in
automatically only when `inputs.sha256` names this candidate's exe digest and
the MSI digest matches (`provenance:windows-amd64-msi`); then the MSI is
signed and listed like every other artifact. Otherwise the Windows checks are
`skip` with the reason, and the MSI target is `not_built`.

Other checks run elsewhere fold in with `EXTRA_CHECKS=<tsv>`.
Format: one `<id>\t<pass|fail|skip>\t<detail incl. actual OS>` per line;
later lines override earlier ones. Ids: `smoke:windows-amd64-exe`,
`lifecycle:windows-amd64-msi`, `upgrade-rollback:windows-amd64-msi`,
`package-static|lifecycle|upgrade-rollback:linux-<amd64|arm64>-<deb|rpm>`,
`smoke:linux-<amd64|arm64>-bin`.

## Output

| File | Content |
| --- | --- |
| `meridian-<v>-<os>-<arch>[.exe]` | static binaries, `-trimpath`, `-buildid=`, stamped version/commit/date |
| `meridian_<v>_<arch>.deb`, `meridian-<v>-<rel>.<arch>.rpm` | Linux packages (`tools/mkpkg`, timestamps from `SOURCE_DATE_EPOCH`) |
| `Meridian-Node-<v>-x64.msi` | Windows node installer built on the Windows device (WiX 5.0.2), included only with matching native evidence; not covered by the reproducibility check or the SBOM |
| `sbom.spdx.json` | SPDX 2.3: each artifact (SHA-256), Go modules and stdlib read from the binaries' build info, npm runtime packages of the embedded console (dev tooling excluded), package → binary relationships |
| `release-manifest.json` | artifacts, signing key, per-target status (`verified`, `partially_verified`, `untested`, `failed`, `not_built`), checks, gaps |
| `RELEASE-NOTES.md` | human notes + generated sections |
| `SHA256SUMS` | digests of everything above |
| `*.sig` | detached signatures |

## Signing

Scheme: Ed25519 over `meridian.package/v1\n<file name>\nsha256:<hex>\n`
(`internal/enroll/remote/pkgsig.go`). It is the same format the controller
checks for Meridian-initiated installs (`controller.remote_enroll.trusted_keys`),
so a release key fingerprint can be pinned there directly.

- **Test key (default):** `scripts/release-candidate.sh` generates a fresh key
  in a temp directory and deletes it on exit. The manifest records
  `key_kind: "test"` and the notes say TEST KEY. Use this for every drill.
- **Release key:** generated once on an offline machine
  (`go run ./tools/signpkg genkey -out release.key`), kept offline, never in
  the repository, CI variables or this environment. The release owner runs
  `SIGNING_KEY=/media/offline/release.key KEY_KIND=release scripts/release-candidate.sh`
  on that machine (or signs the produced files with `tools/signpkg sign` and
  re-runs `tools/release manifest` + `verify`). Not done for any candidate so far.
- Print a key's trusted_keys entry: `go run ./tools/signpkg pub -key <file>`.

Verify a downloaded candidate:

```
go run ./tools/release verify -dir dist/rc/<v> -pub ed25519:<key>
go run ./tools/signpkg verify -pub ed25519:<key> dist/rc/<v>/meridian_<v>_amd64.deb
```

Not produced (listed as gaps in every manifest): format-native signatures —
Debian `debsig`/`dpkg-sig`, RPM GPG header signatures, Windows Authenticode for
`.exe`/`.msi`. Those need the respective release keys and tooling (`rpmsign`,
`signtool`) on the release host.

## Versions

Semver. Debian packages map a pre-release to `~` (`1.0.0-rc.1` → `1.0.0~rc.1`)
so dpkg orders rc before final; RPM uses `Version 1.0.0, Release rc.1`, which
rpm also orders before the final `Release 1`. The binary always prints the
semver form.
semver form. The MSI ProductVersion must be numeric, so `build-msi.ps1` drops
the pre-release (`1.0.0-rc.2` → `1.0.0`): an rc MSI and the final MSI of the
same `a.b.c` share a ProductVersion, and Windows Installer does not treat
rc → final as a major upgrade. Uninstall the rc MSI (data is kept) before
installing the final; the manifest lists this as a gap for pre-release
candidates.
## Publication and rollout

Withheld. There is no publish step in the tooling. Production rollout of a
candidate requires: a release-key signature, every target `verified` or its
gap explicitly accepted by the release owner, then a staged rollout through
the console's service rollout flow (held nodes, canary, then waves).
