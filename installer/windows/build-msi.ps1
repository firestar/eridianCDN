<#
  Builds the Meridian Node MSI from a built meridian.exe. Local only; publishes nothing.
  Requires the WiX CLI, verified with 5.0.2 (WiX 6+ needs an OSMF EULA acceptance):
    dotnet tool install --global wix --version 5.0.2 ; wix extension add -g WixToolset.UI.wixext/5.0.2
  Usage: build-msi.ps1 -Exe dist\meridian-1.2.3-windows-amd64.exe -Version 1.2.3 [-Out dist]
  Version must be numeric a.b.c[.d] for MSI (a pre-release suffix is stripped).
#>
param(
  [Parameter(Mandatory)][string]$Exe,
  [Parameter(Mandatory)][string]$Version,
  [string]$Out = 'dist'
)
$ErrorActionPreference = 'Stop'
$msiVersion = ($Version -replace '[-+].*$', '')
if ($msiVersion -notmatch '^\d+\.\d+\.\d+(\.\d+)?$') { throw "Version '$Version' is not numeric a.b.c" }
$here = Split-Path -Parent $MyInvocation.MyCommand.Path
$exePath = (Resolve-Path $Exe).Path
New-Item -ItemType Directory -Force $Out | Out-Null
$msi = Join-Path $Out "Meridian-Node-$Version-x64.msi"
wix build -arch x64 -ext WixToolset.UI.wixext -d Version=$msiVersion -d "Exe=$exePath" -o $msi (Join-Path $here 'meridian.wxs')
if ($LASTEXITCODE -ne 0) { throw 'wix build failed' }
$hash = (Get-FileHash $msi -Algorithm SHA256).Hash.ToLower()
"$hash  $(Split-Path -Leaf $msi)" | Out-File -Encoding ascii "$msi.sha256"
Write-Host "built $msi ($hash)"
