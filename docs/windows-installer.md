# Windows node installer

x64 MSI for the node roles (agent, lookup, edge). Source: `installer/windows/`.
The controller is not packaged for Windows.

## Build

```
scripts/build.sh                                  # produces eridian-<ver>-windows-amd64.exe
installer\windows\build-msi.ps1 -Exe dist\eridian-<ver>-windows-amd64.exe -Version 1.2.3
```

Needs the WiX CLI, pinned to 5.0.2 (`dotnet tool install --global wix --version 5.0.2`,
`wix extension add -g WixToolset.UI.wixext/5.0.2`; WiX 6+ requires an OSMF EULA acceptance). Output:
`Eridian-Node-<ver>-x64.msi` + `.sha256`. Nothing is published.

## Install

Interactive: wizard pages Welcome → Install folder → Node setup (roles, agent pre-checked; controller
`https://host:port`; optional invitation token) → Ready → install. There is no license page. Next on Node
setup builds `ROLES` from the check boxes and refuses to continue without a role and controller address.

Unattended:

```
msiexec /i Eridian-Node-1.2.3-x64.msi /qn /l*v install.log ROLES=agent,edge ^
  CONTROLLER_URL=https://ctl.example.internal:7404 ENROLL_TOKEN_FILE=C:\temp\invite.txt
```

| Property | Meaning |
| --- | --- |
| `ROLES` | comma list of `agent`, `lookup`, `edge` |
| `CONTROLLER_URL` | controller node listener, `https://host:7404` |
| `ENROLL_TOKEN_FILE` / `ENROLL_TOKEN` | invitation token. `ENROLL_TOKEN` is hidden (`**********` in `/l*v` logs); prefer the file, since msiexec command lines are visible to administrators |
| `AGENT_LISTEN`, `LOOKUP_LISTEN`, `EDGE_LISTEN` | listener addresses |
| `SERVICE_ACCOUNT` | `NT AUTHORITY\NetworkService` or `NT AUTHORITY\LocalService`; default LocalSystem |
| `START_SERVICE=0` | install without starting |
| `REMOVE_DATA=1` | uninstall only: also delete config, identity, indexes and logs |
| `INSTALLFOLDER`, `DATADIR` | program and data locations |

All properties are Secure, so they reach the elevated install. Enrolled nodes stay delivery-held until an
operator approves them.

## What it does

Install runs deferred, non-impersonated custom actions from the installed `eridian.exe`:

1. `eridian configure` writes `%ProgramData%\Eridian\eridian.json` (kept if it exists).
2. `eridian service install` restricts the config and data directories to SYSTEM and Administrators
   (`icacls`) and registers the Windows service `EridianNode`: automatic delayed start, restart on failure
   after 5 s / 30 s / 2 min.
3. `eridian enroll` runs when a token is given (fresh installs only, so repair never re-enrolls).
4. The service starts.

A failed step (for example enrollment) fails the install; the service is removed and the MSI rolls back
the files. `eridian.json` is removed on rollback only if this install created it, so a retry with a
corrected `CONTROLLER_URL` or `ROLES` takes effect, while configuration from an earlier install or a repair
is never removed.

- Logs: `%ProgramData%\Eridian\logs\eridian.log`, rotated at 10 MiB × 5.
- Repair (`msiexec /fvomus`): reinstalls files, re-registers the service, keeps config and identity.
- Upgrade: MSI major upgrade; the service is re-registered with the new binary path. Downgrade is refused.
- Uninstall: stops and removes the service and program files. Config, identity key, indexes and logs are
  kept unless `REMOVE_DATA=1`.

CLI (also usable without the MSI): `eridian configure`, `eridian service install|uninstall|start|stop|status|run`.

## Verification

`installer/windows/test-msi.ps1` (elevated; refuses to run if Eridian is already installed) and
`.github/workflows/windows-installer.yml` (windows-2022) run the install, repair, uninstall, token
masking, `REMOVE_DATA=1`, failed-enrollment rollback and bad-`CONTROLLER_URL` retry cases against a
throwaway loopback controller started from `dist\eridian.exe`.

`installer/windows/test-msi-upgrade.ps1 -PrevMsi <old> -Msi <new> -PrevVersion <v> -Version <v> -FixtureExe <new exe>`
(elevated, same refusal rule) covers `eridian upgrade check`, the major upgrade (config and node identity
kept, no re-enrollment), the refused downgrade, rollback to the previous MSI over preserved data, and a
clean install after `REMOVE_DATA=1` getting a new identity.

For a release candidate, stage the results of both drills as described in [Windows release checks](release.md).
