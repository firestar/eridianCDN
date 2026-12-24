<#
  Windows verification of the MSI against an isolated fixture: a throwaway local controller on 127.0.0.1,
  no real controller, network or secrets. Must run elevated (msiexec per-machine, SCM, ACLs).
  Usage: test-msi.ps1 -Msi dist\Eridian-Node-1.2.3-x64.msi [-FixtureExe dist\eridian.exe]
  Refuses to run when Eridian Node is already installed or C:\ProgramData\Eridian exists, so an
  existing install is never touched. Exit 1 on the first failure.
  Checks: unattended install with ENROLL_TOKEN_FILE enrolls (node pending + held), service registered
  automatic, config + data ACL protected, service runs and writes its log, repair keeps config edits and
  identity, uninstall removes service and program files and keeps data, ENROLL_TOKEN install enrolls with
  the token masked in the msiexec /l*v log, REMOVE_DATA=1 purges data, failed enrollment rolls back
  (including the eridian.json it created), retry after a bad CONTROLLER_URL writes the corrected URL and
  enrolls, failed reinstall over preserved data keeps that data.
#>
param([Parameter(Mandatory)][string]$Msi, [string]$FixtureExe)
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
$msi = (Resolve-Path $Msi).Path
if (-not $FixtureExe) { $FixtureExe = Join-Path (Split-Path -Parent $msi) 'eridian.exe' }
$fixtureExe = (Resolve-Path $FixtureExe).Path
$tmpRoot = if ($env:RUNNER_TEMP) { $env:RUNNER_TEMP } else { $env:TEMP }
$work = Join-Path $tmpRoot ("erd-" + [guid]::NewGuid())
New-Item -ItemType Directory $work | Out-Null
$data = Join-Path $env:ProgramData 'Eridian'
$cfg = Join-Path $data 'eridian.json'
$exe = Join-Path $env:ProgramFiles 'Eridian\eridian.exe'
$ctl = $null
function Check($ok, $msg) {
  if (-not $ok) { Write-Host "FAIL: $msg"; Cleanup; exit 1 } else { Write-Host "ok: $msg" }
}
function Msi([string]$a) { (Start-Process msiexec.exe -ArgumentList $a -Wait -PassThru).ExitCode }
function Installed {
  $null -ne (Get-ItemProperty 'HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall\*' -ErrorAction SilentlyContinue |
    Where-Object { $_.DisplayName -in @('Eridian Node') })
}
function Cleanup {
  if ($script:ctl -and -not $script:ctl.HasExited) { Stop-Process -Id $script:ctl.Id -Force -ErrorAction SilentlyContinue }
  # The preflight refused to start on a machine with Eridian present, so anything left is ours.
  if ($script:started) {
    if (Installed) { Start-Process msiexec.exe -ArgumentList "/x `"$msi`" /qn REMOVE_DATA=1" -Wait | Out-Null }
    if (Test-Path $data) { Remove-Item -Recurse -Force $data -ErrorAction SilentlyContinue }
  }
}
# Any terminating error (not just a failed Check) still cleans up what this run installed.
trap { Write-Host "FAIL: $_"; Cleanup; exit 1 }
$script:started = $false

# Never touch an existing install.
$principal = [Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()
if (-not $principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) { Write-Host 'FAIL: run elevated'; exit 1 }
if ((Get-Service EridianNode -ErrorAction SilentlyContinue) -or (Test-Path $data) -or (Test-Path $exe) -or (Installed)) {
  Write-Host "FAIL: Eridian is already installed here (service, $data or $exe); refusing to touch it"; exit 1
}
$script:started = $true
$os = Get-CimInstance Win32_OperatingSystem
Write-Host "os: $($os.Caption) $($os.Version) $($os.OSArchitecture)"

# Fixture controller on loopback.
function FreePort { $l = [Net.Sockets.TcpListener]::new([Net.IPAddress]::Loopback, 0); $l.Start(); $p = $l.LocalEndpoint.Port; $l.Stop(); $p }
$apiPort = FreePort; $nodePort = FreePort
$ctlData = Join-Path $work 'controller'
$ctlCfg = Join-Path $work 'ctl.json'
@{ schema = 'eridian.config/v1'; roles = @('controller'); data_dir = $ctlData; shutdown_timeout = '5s'
   controller = @{ listen = "127.0.0.1:$apiPort"; node_listen = "127.0.0.1:$nodePort" } } |
  ConvertTo-Json -Depth 5 | Set-Content $ctlCfg -Encoding ascii
$script:ctl = Start-Process $fixtureExe -ArgumentList "run --config `"$ctlCfg`"" -PassThru -WindowStyle Hidden `
  -RedirectStandardError (Join-Path $work 'ctl.err') -RedirectStandardOutput (Join-Path $work 'ctl.out')
$api = "http://127.0.0.1:$apiPort"
$up = $false
for ($i = 0; $i -lt 100 -and -not $up; $i++) {
  try { $up = (Invoke-WebRequest "$api/healthz" -UseBasicParsing -TimeoutSec 2).StatusCode -eq 200 } catch { Start-Sleep -Milliseconds 200 }
}
Check $up 'fixture controller healthy'
$bt = $null
for ($i = 0; $i -lt 50 -and -not $bt; $i++) { $bt = Get-Content (Join-Path $ctlData 'controller\bootstrap-token') -Raw -ErrorAction SilentlyContinue; if (-not $bt) { Start-Sleep -Milliseconds 200 } }
$sess = New-Object Microsoft.PowerShell.Commands.WebRequestSession
$owner = @{ schema = 'eridian.owner_setup/v1'; bootstrap_token = $bt.Trim(); email = 'owner@example.invalid'; display_name = 'Owner'; password = 'fixture horse battery staple' } | ConvertTo-Json
# /healthz answers before the controller store is open (503 "starting"): retry.
$s = $null
for ($i = 0; $i -lt 50 -and -not $s; $i++) {
  try { $s = Invoke-RestMethod "$api/api/v1/setup/owner" -Method Post -Body $owner -ContentType 'application/json' -WebSession $sess } catch { Start-Sleep -Milliseconds 200 }
}
Check ($null -ne $s) 'fixture owner session'
$hdr = @{ 'X-CSRF-Token' = $s.csrf_token }
function Invite($label) {
  (Invoke-RestMethod "$api/api/v1/invitations" -Method Post -ContentType 'application/json' -WebSession $sess -Headers $hdr `
    -Body (@{ schema = 'eridian.invitation_request/v1'; label = $label } | ConvertTo-Json)).token
}
$tok1 = Invite 'msi-file'; $tok2 = Invite 'msi-prop'; $tok3 = Invite 'msi-retry'
Check ($tok1 -and $tok2 -and $tok3) 'fixture invitations created'
function Nodes { (Invoke-RestMethod "$api/api/v1/nodes" -WebSession $sess) | ConvertTo-Json -Depth 8 -Compress }
$tokFile = Join-Path $work 'invite.txt'
Set-Content $tokFile $tok1 -Encoding ascii -NoNewline
$ctlUrl = "https://127.0.0.1:$nodePort"
$listen = "AGENT_LISTEN=127.0.0.1:$(FreePort) LOOKUP_LISTEN=127.0.0.1:$(FreePort) EDGE_LISTEN=127.0.0.1:$(FreePort)"

# 1. Unattended install, enrollment through ENROLL_TOKEN_FILE.
$log = "$work\install.log"
$rc = Msi "/i `"$msi`" /qn /l*v `"$log`" ROLES=agent,lookup,edge CONTROLLER_URL=$ctlUrl $listen ENROLL_TOKEN_FILE=`"$tokFile`" START_SERVICE=0"
Check ($rc -eq 0) "unattended install exit $rc"
Check (Test-Path $exe) 'eridian.exe installed'
Check (Test-Path (Join-Path (Split-Path -Parent $exe) 'THIRD-PARTY-NOTICES.txt')) 'licence notices installed'
Check ($null -ne (Get-Service EridianNode -ErrorAction SilentlyContinue)) 'service registered'
Check ((Get-CimInstance Win32_Service -Filter "Name='EridianNode'").StartMode -eq 'Auto') 'service start mode automatic'
Check (Test-Path $cfg) 'config written'
& $exe config validate --config $cfg | Out-Null; Check ($LASTEXITCODE -eq 0) 'config validates'
$roles = (Get-Content $cfg -Raw | ConvertFrom-Json).roles -join ','
Check ($roles -eq 'agent,lookup,edge') "config roles $roles"
$n = Nodes
Check ($n -match '"pending"' -and $n -match '"held"') 'ENROLL_TOKEN_FILE enrolled the node (pending, held)'
Check (-not (Select-String -Path $log -SimpleMatch $tok1 -Quiet)) 'token file contents not in install log'
# Nameserver (card D5): inbound UDP and TCP 53 allowed for eridian.exe only; a
# process of the service's kind can bind 53 (no extra rights on Windows).
foreach ($p in 'UDP', 'TCP') {
  $r = Get-NetFirewallRule -DisplayName "Eridian nameserver ($p 53)" -ErrorAction SilentlyContinue
  $ports = $r | Get-NetFirewallPortFilter
  $app = $r | Get-NetFirewallApplicationFilter
  Check ($r -and $r.Enabled -eq 'True' -and $r.Direction -eq 'Inbound' -and $r.Action -eq 'Allow' -and $ports.Protocol -eq $p -and
    $ports.LocalPort -eq '53' -and $app.Program -eq $exe) "firewall rule $p 53 for eridian.exe"
}
$bound = $true
try {
  $u = [Net.Sockets.UdpClient]::new([Net.IPEndPoint]::new([Net.IPAddress]::Loopback, 53)); $u.Close()
  $t = [Net.Sockets.TcpListener]::new([Net.IPAddress]::Loopback, 53); $t.Start(); $t.Stop()
} catch { $bound = $false; Write-Host "port 53: $($_.Exception.Message) (DNS Server role or Internet Connection Sharing on this machine?)" }
Check $bound 'port 53 binds over UDP and TCP'

# ACL: Users must have no access to config or data.
$acl = (Get-Acl $data).Access | ForEach-Object { $_.IdentityReference.Value }
Check (-not ($acl -match 'BUILTIN\\Users|Everyone|Authenticated Users')) "data dir ACL has no broad groups ($($acl -join ', '))"
Check ((Get-Acl $data).AreAccessRulesProtected) 'data dir ACL inheritance removed'

# 2. Service runs (controller reachable, node held) and logs to the rotating file.
Start-Service EridianNode
Start-Sleep 6
Check ((Get-Service EridianNode).Status -eq 'Running') 'service running'
$svcLog = Join-Path $data 'logs\eridian.log'
Check ((Test-Path $svcLog) -and (Get-Item $svcLog).Length -gt 0) 'service log file written'
Stop-Service EridianNode
Check ((Get-Service EridianNode).Status -eq 'Stopped') 'service stops cleanly'

# 3. Repair keeps operator edits and the node identity (no re-enrollment).
$j = Get-Content $cfg -Raw | ConvertFrom-Json
if (-not $j.log) { $j | Add-Member log ([pscustomobject]@{}) }
$j.log | Add-Member level 'debug' -Force
$j | ConvertTo-Json -Depth 10 | Set-Content $cfg -Encoding ascii
$before = Nodes
$rc = Msi "/fvomus `"$msi`" /qn /l*v `"$work\repair.log`" START_SERVICE=0"
Check ($rc -eq 0) "repair exit $rc"
Check ((Get-Content $cfg -Raw | ConvertFrom-Json).log.level -eq 'debug') 'repair kept config edits'
Check ($null -ne (Get-Service EridianNode -ErrorAction SilentlyContinue)) 'service present after repair'
Check ((Nodes) -eq $before) 'repair did not re-enroll'

# 4. Uninstall: service and program files gone, data kept.
$rc = Msi "/x `"$msi`" /qn /l*v `"$work\uninstall.log`""
Check ($rc -eq 0) "uninstall exit $rc"
Check ($null -eq (Get-Service EridianNode -ErrorAction SilentlyContinue)) 'service removed'
Check (-not (Test-Path $exe)) 'program files removed'
Check (Test-Path $cfg) 'configuration and data kept'
Check ($null -eq (Get-NetFirewallRule -DisplayName 'Eridian nameserver (UDP 53)' -ErrorAction SilentlyContinue)) 'nameserver firewall rules removed'
Remove-Item -Recurse -Force $data

# 5. ENROLL_TOKEN property: enrolls, and the token never appears in the verbose log.
$log2 = "$work\install-token.log"
$rc = Msi "/i `"$msi`" /qn /l*v `"$log2`" ROLES=agent CONTROLLER_URL=$ctlUrl $listen ENROLL_TOKEN=$tok2 START_SERVICE=0"
Check ($rc -eq 0) "install with ENROLL_TOKEN exit $rc"
Check (((Nodes) | Select-String -Pattern '"pending"' -AllMatches).Matches.Count -ge 2) 'ENROLL_TOKEN enrolled a second node'
Check (-not (Select-String -Path $log2 -SimpleMatch $tok2 -Quiet)) 'ENROLL_TOKEN masked in msiexec /l*v log'
Check (Select-String -Path $log2 -SimpleMatch 'ENROLL_TOKEN = **********' -Quiet) 'log shows ENROLL_TOKEN as asterisks'

# 6. Uninstall with REMOVE_DATA=1 purges configuration and data.
$rc = Msi "/x `"$msi`" /qn /l*v `"$work\uninstall-purge.log`" REMOVE_DATA=1"
Check ($rc -eq 0) "uninstall REMOVE_DATA=1 exit $rc"
Check (-not (Test-Path $data)) 'REMOVE_DATA=1 removed data'

# 7. Failed enrollment fails the install loudly and rolls back the service and files; token still masked.
$bad = 'erdinv-not-a-real-token-0123456789'
$log3 = "$work\install-bad.log"
$rc = Msi "/i `"$msi`" /qn /l*v `"$log3`" ROLES=agent CONTROLLER_URL=$ctlUrl ENROLL_TOKEN=$bad START_SERVICE=0"
Check ($rc -ne 0) "install with bad token fails (exit $rc)"
Check ($null -eq (Get-Service EridianNode -ErrorAction SilentlyContinue)) 'rollback removed service'
Check (-not (Test-Path $exe)) 'rollback removed program files'
Check (-not (Installed)) 'product not registered after rollback'
Check (-not (Select-String -Path $log3 -SimpleMatch $bad -Quiet)) 'bad token masked in log'
Check (-not (Test-Path $cfg)) 'rollback removed the eridian.json this install created'
Check (-not (Test-Path "$cfg.install-created")) 'rollback removed the created marker'

# 8. Bad CONTROLLER_URL (nothing listens there) fails with 1603; retry with the right URL enrolls.
$badUrl = "https://127.0.0.1:$(FreePort)"
$rc = Msi "/i `"$msi`" /qn /l*v `"$work\install-badurl.log`" ROLES=agent,edge CONTROLLER_URL=$badUrl $listen ENROLL_TOKEN=$tok3 START_SERVICE=0"
Check ($rc -eq 1603) "install with bad CONTROLLER_URL fails (exit $rc)"
Check (-not (Installed)) 'product not registered after bad URL'
Check (-not (Test-Path $cfg)) 'no stale eridian.json after bad URL rollback'
$pendingBefore = ((Nodes) | Select-String -Pattern '"pending"' -AllMatches).Matches.Count
$rc = Msi "/i `"$msi`" /qn /l*v `"$work\install-retry.log`" ROLES=agent,edge CONTROLLER_URL=$ctlUrl $listen ENROLL_TOKEN=$tok3 START_SERVICE=0"
Check ($rc -eq 0) "retry with corrected CONTROLLER_URL exit $rc"
$j = Get-Content $cfg -Raw | ConvertFrom-Json
Check ($j.controller_url -eq $ctlUrl) "retry config controller_url $($j.controller_url)"
Check (($j.roles -join ',') -eq 'agent,edge') "retry config roles $($j.roles -join ',')"
Check (-not (Test-Path "$cfg.install-created")) 'commit removed the created marker'
$n = Nodes
$pendingAfter = ($n | Select-String -Pattern '"pending"' -AllMatches).Matches.Count
Check ($pendingAfter -gt $pendingBefore -and $n -match '"held"') "retry enrolled the node (pending $pendingBefore -> $pendingAfter, held)"

# 9. Reinstall over preserved data that fails must keep that data (no marker: not created by it).
$rc = Msi "/x `"$msi`" /qn /l*v `"$work\uninstall-keep.log`""
Check ($rc -eq 0) "uninstall (keep data) exit $rc"
Check (Test-Path $cfg) 'data kept for reinstall'
$rc = Msi "/i `"$msi`" /qn /l*v `"$work\install-preserved.log`" ROLES=agent CONTROLLER_URL=$badUrl ENROLL_TOKEN=$bad START_SERVICE=0 /norestart"
Check ($rc -eq 1603) "reinstall over preserved data fails (exit $rc)"
Check (Test-Path $cfg) 'preserved eridian.json kept'
Check ((Get-Content $cfg -Raw | ConvertFrom-Json).controller_url -eq $ctlUrl) 'preserved controller_url unchanged'
if (Installed) {
  $rc = Msi "/x `"$msi`" /qn /l*v `"$work\uninstall-final.log`" REMOVE_DATA=1"
  Check ($rc -eq 0) "final uninstall exit $rc"
}
Check (-not (Installed)) 'product not registered at end'
Check ($null -eq (Get-Service EridianNode -ErrorAction SilentlyContinue)) 'no service at end'
if (Test-Path $data) { Remove-Item -Recurse -Force $data }

Cleanup
Write-Host "logs: $work"
Write-Host 'ALL CHECKS PASSED'
