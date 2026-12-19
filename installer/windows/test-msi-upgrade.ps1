<#
  Windows upgrade / rollback drill for the MSI, the counterpart of scripts/test-packages/upgrade-test.sh.
  Isolated fixture: a throwaway local controller on 127.0.0.1, no real controller, network or secrets.
  Must run elevated. Refuses to run when Eridian Node is already installed or
  C:\ProgramData\Eridian exists.
  Usage: test-msi-upgrade.ps1 -PrevMsi Eridian-Node-0.9.0-x64.msi -Msi Eridian-Node-1.0.0-rc.2-x64.msi `
           -PrevVersion 0.9.0 -Version 1.0.0-rc.2 -FixtureExe eridian-1.0.0-rc.2-windows-amd64.exe
  FixtureExe is the candidate's eridian.exe; it also runs the throwaway controller.
  Steps: install PREV unattended (enrolls, node pending + held, service running) -> `upgrade check` with the
  candidate binary -> major upgrade to the candidate (same node identity, config kept, no re-enrollment, service
  re-registered on the new binary and running) -> direct downgrade is refused by the MSI and leaves the candidate
  intact -> rollback (uninstall candidate keeping data, install PREV over the preserved data) -> roll forward ->
  uninstall REMOVE_DATA=1 -> clean install of the candidate gets a new identity -> host left clean.
  Exit 1 on the first failure.
#>
param(
  [Parameter(Mandatory)][string]$PrevMsi, [Parameter(Mandatory)][string]$Msi,
  [Parameter(Mandatory)][string]$PrevVersion, [Parameter(Mandatory)][string]$Version,
  [Parameter(Mandatory)][string]$FixtureExe
)
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
$prevMsi = (Resolve-Path $PrevMsi).Path
$msi = (Resolve-Path $Msi).Path
$fixtureExe = (Resolve-Path $FixtureExe).Path
$tmpRoot = if ($env:RUNNER_TEMP) { $env:RUNNER_TEMP } else { $env:TEMP }
$work = Join-Path $tmpRoot ("erdup-" + [guid]::NewGuid())
New-Item -ItemType Directory $work | Out-Null
# Names a product installs under (variables are case-insensitive: keep these distinct from $n, $s, $p, $l).
function Names($app, $bin, $product, $svc) {
  $d = Join-Path $env:ProgramData $app
  @{ data = $d; cfg = Join-Path $d "$bin.json"; exe = Join-Path $env:ProgramFiles "$app\$bin.exe"; bin = $bin
     product = $product; svc = $svc
     idKey = Join-Path $d 'node\identity\node.key'; idState = Join-Path $d 'node\identity\state.json' }
}
$NewNames = Names 'Eridian' 'eridian' 'Eridian Node' 'EridianNode'   # the candidate
$PrevNames = $NewNames
$Cur = $PrevNames # names of the product that is currently installed
$ctl = $null
function Check($ok, $msg) {
  if (-not $ok) { Write-Host "FAIL: $msg"; Cleanup; exit 1 } else { Write-Host "ok: $msg" }
}
function Msi([string]$a) { (Start-Process msiexec.exe -ArgumentList $a -Wait -PassThru).ExitCode }
function Product {
  Get-ItemProperty 'HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall\*' -ErrorAction SilentlyContinue |
    Where-Object { $_.DisplayName -in @($NewNames.product) }
}
function Installed { $null -ne (Product) }
function Cleanup {
  if ($script:ctl -and -not $script:ctl.HasExited) { Stop-Process -Id $script:ctl.Id -Force -ErrorAction SilentlyContinue }
  if ($script:started) {
    foreach ($m in @($msi, $prevMsi)) {
      if (Installed) { Start-Process msiexec.exe -ArgumentList "/x `"$m`" /qn REMOVE_DATA=1" -Wait | Out-Null }
    }
    if (Test-Path $NewNames.data) { Remove-Item -Recurse -Force $NewNames.data -ErrorAction SilentlyContinue }
  }
}
trap { Write-Host "FAIL: $_"; Cleanup; exit 1 }
$script:started = $false

$principal = [Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()
if (-not $principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) { Write-Host 'FAIL: run elevated'; exit 1 }
if ((Get-Service $NewNames.svc -ErrorAction SilentlyContinue) -or (Test-Path $NewNames.data) -or
    (Test-Path $NewNames.exe) -or (Installed)) {
  Write-Host "FAIL: Eridian is already installed here (service, $($NewNames.data), program files); refusing to touch it"; exit 1
}
$script:started = $true
$os = Get-CimInstance Win32_OperatingSystem
Write-Host "os: $($os.Caption) $($os.Version) $($os.OSArchitecture)"
Write-Host "prev: $(Split-Path -Leaf $prevMsi) sha256:$((Get-FileHash $prevMsi -Algorithm SHA256).Hash.ToLower())"
Write-Host "rc:   $(Split-Path -Leaf $msi) sha256:$((Get-FileHash $msi -Algorithm SHA256).Hash.ToLower())"

# Fixture controller on loopback (same as test-msi.ps1).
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
function NodeCount { ((Nodes) | Select-String -Pattern '"pending"' -AllMatches).Matches.Count } # enrolled, awaiting approval
function Nodes { (Invoke-RestMethod "$api/api/v1/nodes" -WebSession $sess) | ConvertTo-Json -Depth 8 -Compress }
$tok1 = Invite 'msi-upgrade'; $tok2 = Invite 'msi-upgrade-clean'
Check ($tok1 -and $tok2) 'fixture invitations created'
$tokFile = Join-Path $work 'invite.txt'
Set-Content $tokFile $tok1 -Encoding ascii -NoNewline
$ctlUrl = "https://127.0.0.1:$nodePort"
$listen = "AGENT_LISTEN=127.0.0.1:$(FreePort) LOOKUP_LISTEN=127.0.0.1:$(FreePort) EDGE_LISTEN=127.0.0.1:$(FreePort)"

function Ver { (& $Cur.exe version 2>&1 | Select-Object -First 1) -as [string] }
function SvcPath { (Get-CimInstance Win32_Service -Filter "Name='$($Cur.svc)'").PathName }
function WaitRunning {
  for ($i = 0; $i -lt 50; $i++) { $sv = Get-Service $Cur.svc -ErrorAction SilentlyContinue; if ($sv -and $sv.Status -eq 'Running') { return $true }; Start-Sleep -Milliseconds 300 }
  $false
}
function Identity { "$((Get-FileHash $Cur.idKey -Algorithm SHA256).Hash) $((Get-Content $Cur.idState -Raw | ConvertFrom-Json).node_id)" }
function ProductVersion { (Product).DisplayVersion }

# 1. Previous release, unattended, enrolls and starts.
$rc = Msi "/i `"$prevMsi`" /qn /l*v `"$work\prev.log`" ROLES=agent,lookup,edge CONTROLLER_URL=$ctlUrl $listen ENROLL_TOKEN_FILE=`"$tokFile`""
Check ($rc -eq 0) "install $PrevVersion exit $rc"
Check ((Ver) -like "$($Cur.bin) $PrevVersion *") "installed binary is $PrevVersion ($(Ver))"
Check (WaitRunning) 'service running after install'
$n = Nodes
Check ($n -match '"pending"' -and $n -match '"held"') 'node enrolled (pending, held)'
Check (Test-Path $Cur.idKey) 'node identity written'
$id0 = Identity
$nodes0 = NodeCount
$j = Get-Content $Cur.cfg -Raw | ConvertFrom-Json
if (-not $j.log) { $j | Add-Member log ([pscustomobject]@{}) }
$j.log | Add-Member level 'debug' -Force
Stop-Service $Cur.svc
$j | ConvertTo-Json -Depth 10 | Set-Content $Cur.cfg -Encoding ascii
$cfg0 = (Get-FileHash $Cur.cfg -Algorithm SHA256).Hash
Start-Service $Cur.svc
Check (WaitRunning) 'service running with operator config edit'
$pv0 = ProductVersion
Write-Host "info: product version $pv0, nodes $nodes0"

# 2. Upgrade check with the candidate binary before switching.
Stop-Service $Cur.svc
$chk = & $fixtureExe upgrade check --config $Cur.cfg 2>&1 | Out-String
Check ($LASTEXITCODE -eq 0 -and $chk -match 'Compatible') "candidate upgrade check: $((($chk -split "`n") | Select-String 'Compatible' | Select-Object -First 1) -as [string])"
Start-Service $Cur.svc

# 3. Major upgrade to the candidate.
$rc = Msi "/i `"$msi`" /qn /l*v `"$work\upgrade.log`""
Check ($rc -eq 0) "major upgrade to $Version exit $rc"
$Cur = $NewNames
Check ((Ver) -like "eridian $Version *") "upgraded binary is $Version ($(Ver))"
Check (@(Product).Count -eq 1) 'exactly one Eridian Node product registered after upgrade'
Check ((ProductVersion) -ne $pv0) "product version $pv0 -> $(ProductVersion)"
Check ((SvcPath) -like "*$($Cur.exe)*") "service registered on $(SvcPath)"
Check (WaitRunning) 'service running after upgrade'
Check ((Get-FileHash $Cur.cfg -Algorithm SHA256).Hash -eq $cfg0) 'upgrade kept config (incl. operator edit)'
Check ((Identity) -eq $id0) 'upgrade kept node identity'
Check ((NodeCount) -eq $nodes0) 'upgrade did not re-enroll'

# 4. Direct downgrade is refused by MajorUpgrade and leaves the candidate in place.
$rc = Msi "/i `"$prevMsi`" /qn /l*v `"$work\downgrade.log`""
Check ($rc -ne 0) "direct downgrade refused (exit $rc)"
Check (Select-String -Path "$work\downgrade.log" -SimpleMatch "A newer version of $($PrevNames.product) is already installed" -Quiet) 'downgrade log shows the newer-version message'
Check ((Ver) -like "eridian $Version *") 'candidate still installed after refused downgrade'
Check (WaitRunning) 'service still running after refused downgrade'

{
  # 5. Rollback: uninstall the candidate (data kept), install the previous release over the preserved data.
  $rc = Msi "/x `"$msi`" /qn /l*v `"$work\rollback-uninstall.log`""
  Check ($rc -eq 0) "rollback: uninstall $Version exit $rc"
  Check ((-not (Installed)) -and (Test-Path $Cur.cfg) -and (Test-Path $Cur.idKey)) 'rollback: product gone, config and identity kept'
  $rc = Msi "/i `"$prevMsi`" /qn /l*v `"$work\rollback-install.log`""
  Check ($rc -eq 0) "rollback: install $PrevVersion over preserved data exit $rc"
  Check ((Ver) -like "eridian $PrevVersion *") "rolled back binary is $PrevVersion ($(Ver))"
  Check (WaitRunning) 'service running after rollback'
  Check ((Get-FileHash $Cur.cfg -Algorithm SHA256).Hash -eq $cfg0) 'rollback kept config'
  Check ((Identity) -eq $id0) 'rollback kept node identity'
  Check ((NodeCount) -eq $nodes0) 'rollback did not re-enroll'

  # 6. Roll forward again.
  $rc = Msi "/i `"$msi`" /qn /l*v `"$work\forward.log`""
  Check ($rc -eq 0) "roll forward to $Version exit $rc"
  Check ((Ver) -like "eridian $Version *") 'roll forward binary'
  Check (WaitRunning) 'service running after roll forward'
  Check ((Identity) -eq $id0) 'roll forward kept node identity'
}

# 7. Uninstall with REMOVE_DATA=1 leaves nothing.
$rc = Msi "/x `"$msi`" /qn /l*v `"$work\uninstall.log`" REMOVE_DATA=1"
Check ($rc -eq 0) "uninstall REMOVE_DATA=1 exit $rc"
Check ((-not (Installed)) -and ($null -eq (Get-Service $NewNames.svc -ErrorAction SilentlyContinue)) -and -not (Test-Path $NewNames.exe) -and -not (Test-Path $NewNames.data)) 'uninstall: no product, service, program files or data'

# 8. Clean install of the candidate after the wipe gets a new identity.
Set-Content $tokFile $tok2 -Encoding ascii -NoNewline
$rc = Msi "/i `"$msi`" /qn /l*v `"$work\clean.log`" ROLES=agent CONTROLLER_URL=$ctlUrl $listen ENROLL_TOKEN_FILE=`"$tokFile`""
Check ($rc -eq 0) "clean install $Version exit $rc"
Check (WaitRunning) 'service running after clean install'
Check ((Identity) -ne $id0) 'clean install has a new node identity'
Check ((NodeCount) -eq ($nodes0 + 1)) 'clean install enrolled a new node'
$rc = Msi "/x `"$msi`" /qn /l*v `"$work\final.log`" REMOVE_DATA=1"
Check ($rc -eq 0) "final uninstall exit $rc"
Check ((-not (Installed)) -and -not (Test-Path $NewNames.data)) 'host left clean'

Cleanup
Write-Host "logs: $work"
Write-Host 'ALL CHECKS PASSED'
