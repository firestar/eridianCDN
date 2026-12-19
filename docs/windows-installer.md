# Windows node installer (card 16)

x64 MSI for the node roles (agent, lookup, edge). Source: `installer/windows/`.
Controller is not packaged for Windows.

## Build
```
scripts/build.sh                                  # produces meridian-<ver>-windows-amd64.exe
installer\windows\build-msi.ps1 -Exe dist\meridian-<ver>-windows-amd64.exe -Version 1.2.3
```
Needs the WiX CLI, pinned to 5.0.2 (`dotnet tool install --global wix --version 5.0.2`,
`wix extension add -g WixToolset.UI.wixext/5.0.2`; WiX 6+ requires an OSMF EULA acceptance). Output
`Meridian-Node-<ver>-x64.msi` + `.sha256`. Nothing is published.

## Install
Interactive: wizard pages Welcome → Install folder → Node setup (roles, agent pre-checked; controller
`https://host:port`; optional invitation token) → Ready → install. No license page. Next on Node setup
rebuilds `ROLES` from the check boxes and refuses to continue without a role and controller address.

Unattended:
```
msiexec /i Meridian-Node-1.2.3-x64.msi /qn /l*v install.log ROLES=agent,edge ^
  CONTROLLER_URL=https://ctl.example.internal:7404 ENROLL_TOKEN_FILE=C:\temp\invite.txt
```
Properties (all Secure, so they reach the elevated install): `ROLES`, `CONTROLLER_URL`, `ENROLL_TOKEN_FILE` /
`ENROLL_TOKEN` (Hidden: shown as `**********` in `/l*v` logs, and the enroll action uses HideTarget; prefer the
file, since msiexec command lines are visible to admins), `AGENT_LISTEN`, `LOOKUP_LISTEN`, `EDGE_LISTEN`,
`SERVICE_ACCOUNT` (`NT AUTHORITY\NetworkService` or `NT AUTHORITY\LocalService`; default LocalSystem),
`START_SERVICE=0`, `REMOVE_DATA=1` (uninstall), `INSTALLFOLDER`, `DATADIR`.
Enrolled nodes stay delivery-held until an operator approves them.

## What it does
Install runs deferred, non-impersonated custom actions from the installed `meridian.exe` (command lines are
written straight into the action target; deferred EXE actions do not expand `[CustomActionData]`):
`meridian configure` (writes `%ProgramData%\Meridian\meridian.json`, kept if it exists),
`meridian service install` (ACL-protects config dir and data dir to SYSTEM + Administrators via `icacls`
SIDs, registers service `MeridianNode`: automatic delayed start, restart on failure 5s/30s/2m),
`meridian enroll` when a token is given (fresh installs only, so repair never re-enrolls), then starts the
service. A failed step (e.g. enrollment) fails the install; a rollback action removes the service and MSI
rolls back the files. `meridian.json` is removed on rollback only if this install created it (`configure`
writes `meridian.json.install-created`; rollback runs `configure --rollback-created`, commit runs
`configure --commit-created`), so a retry with a corrected `CONTROLLER_URL`/`ROLES` takes effect, while
configuration preserved from an earlier install (or a repair) is never removed.

- Logs: `%ProgramData%\Meridian\logs\meridian.log`, rotated at 10 MiB × 5.
- Repair (`msiexec /fvomus`): reinstalls files, re-registers service, keeps config and identity.
- Upgrade: MSI major upgrade; service is re-registered with the new binary path.
- Uninstall: stops/removes the service and program files; config, identity key, indexes and logs are kept
  unless `REMOVE_DATA=1`.

CLI (also usable without the MSI): `meridian configure`, `meridian service install|uninstall|start|stop|status|run`.

## Verification
`installer/windows/test-msi.ps1` (elevated; refuses to run if Meridian is already installed) and
`.github/workflows/windows-installer.yml` (windows-2022) run against a throwaway loopback controller started
from `dist\meridian.exe`: install with `ENROLL_TOKEN_FILE` (node pending + held), service automatic, ACLs,
service runs and logs, repair keeps edits and identity, uninstall keeps data, `ENROLL_TOKEN` install with the
token masked in `/l*v`, `REMOVE_DATA=1`, failed enrollment rolls back (incl. the created `meridian.json`),
bad `CONTROLLER_URL` → 1603 then retry with the right URL → 0 (node pending + held, config URL correct),
failed reinstall over preserved data keeps that config.

`installer/windows/test-msi-upgrade.ps1 -PrevMsi <old> -Msi <new> -PrevVersion <v> -Version <v> -FixtureExe <new exe>`
(elevated, same refusal rule): install the previous MSI (enrolled, held, running) → `upgrade check` with the new
binary → major upgrade (one product, config edit and node identity kept, no re-enrollment, service on the new
binary) → a direct downgrade is refused (1603, newer-version message) and leaves the new version running →
rollback = uninstall the new MSI (data kept) and install the previous one over the preserved data (same identity,
no re-enrollment) → roll forward → `REMOVE_DATA=1` → clean install gets a new identity. Release candidates fold
both drills in through `docs/evidence/windows-msi` (see `docs/release.md`).

Recorded on a real PC (Windows 11 Home 10.0.26300, x64, WiX 5.0.2, .NET SDK 8.0.428), 2026-12-19:
- Original `meridian.wxs` did not compile: WIX0005 `SecureCustomProperties` under `Package`, WIX0005
  `Property` under `StandardDirectory`, WIX1006 ×6 ignored properties. Fixed; builds clean, MSI 7.4 MB.
- `go build ./...`, `go vet`, `go test ./internal/winsvc ./internal/config ./internal/inventory ./internal/cli`
  pass on windows/amd64 (cli after fixing a `/healthz`-vs-store-open race in `TestSingleHostSetupThroughRun`).
- Interactive wizard walked (unelevated, cancelled before install): page order, error dialog, Back paths;
  verbose UI log shows `ROLES` = `agent,edge,` from the check boxes.
- Fixture controller + MSI-style `configure`/`config validate`/`enroll --token-file` on Windows: node pending,
  delivery held.
- Elevated `test-msi.ps1`: ALL CHECKS PASSED (39 checks: install + `ENROLL_TOKEN_FILE` enroll, service
  automatic/running/stopped, ACL SYSTEM + Administrators only with inheritance removed, service log, repair keeps
  edits and identity, uninstall keeps data, `ENROLL_TOKEN` masked as `**********` in `/l*v`, `REMOVE_DATA=1`,
  bad token → 1603 with service/files rolled back). First run found repair failing (Error 1722:
  `service install` → "update service: The parameter is incorrect"; `UpdateConfig` got a zero ServiceType);
  fixed in `internal/winsvc` by updating from the current service config. Host left with no Meridian
  service, files, data, uninstall entry or event source afterwards.
- 2026-12-19, rollback of created config: elevated `test-msi.ps1` ALL CHECKS PASSED (52 checks) incl. bad
  token → 1603 with `meridian.json` + marker removed, bad `CONTROLLER_URL` → 1603 and no stale config, retry
  → 0 with `controller_url`/roles from the retry and node pending 2 → 3 + held, commit removed marker,
  failed reinstall over preserved data (1603) kept `meridian.json` unchanged. Host left clean.
- 2026-12-19, release candidate 1.0.0-rc.2 (exe sha256 aa7ab943…, MSI f7bcc574…, WiX 5.0.2): `test-msi.ps1` ALL
  CHECKS PASSED (53 checks); `test-msi-upgrade.ps1` 0.9.0 → 1.0.0-rc.2 ALL CHECKS PASSED (43 checks). Run twice (the
  first exe went stale when the source changed); both runs passed. Host left with no Meridian service, files, data
  or uninstall entry. Evidence: `docs/evidence/windows-msi/`.