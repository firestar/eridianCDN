package gcp

import (
	"fmt"
	"strings"

	apiv1 "meridian/api/v1"
	"meridian/internal/cloud"
)

// Compute Engine runs the startup-script / windows-startup-script-ps1
// metadata value at every boot. The wrappers run the shared first-boot
// script (cloud.LinuxUserData / cloud.WindowsScript) until it succeeds
// once, then leave a marker so later boots do nothing.
const (
	LinuxStartupMarker   = "/var/lib/meridian-bootstrap.done"
	WindowsStartupMarker = `C:\ProgramData\Meridian-bootstrap.done`
	linuxFirstbootEOF    = "MERIDIAN_GCE_FIRSTBOOT_EOF"
)

func linuxStartup(b cloud.Bootstrap) (string, error) {
	inner, err := cloud.LinuxUserData(b)
	if err != nil {
		return "", err
	}
	for _, l := range strings.Split(inner, "\n") {
		if l == linuxFirstbootEOF {
			return "", cloud.Permanent(apiv1.NewError(apiv1.CodeInternal, "gcp: first-boot script contains the wrapper delimiter"))
		}
	}
	var sb strings.Builder
	sb.WriteString("#!/bin/sh\n# meridian:gce-startup (Compute Engine runs this at every boot; the first-boot script runs until it succeeds once)\n")
	fmt.Fprintf(&sb, "marker=%s\n", LinuxStartupMarker)
	sb.WriteString(`[ -e "$marker" ] && exit 0
umask 077
f=$(mktemp /tmp/meridian-firstboot.XXXXXXXX)
trap 'rm -f "$f"' EXIT
cat >"$f" <<'` + linuxFirstbootEOF + `'
`)
	sb.WriteString(inner)
	if !strings.HasSuffix(inner, "\n") {
		sb.WriteString("\n")
	}
	sb.WriteString(linuxFirstbootEOF + "\n")
	sb.WriteString(`status=0
sh "$f" || status=$?
rm -f "$f"
if [ "$status" -eq 0 ]; then : >"$marker"; fi
exit "$status"
`)
	return sb.String(), nil
}

func windowsStartup(b cloud.Bootstrap) (string, error) {
	inner, err := cloud.WindowsScript(b)
	if err != nil {
		return "", err
	}
	if strings.HasPrefix(inner, "'@") || strings.Contains(inner, "\n'@") {
		return "", cloud.Permanent(apiv1.NewError(apiv1.CodeInternal, "gcp: first-boot script contains the here-string terminator"))
	}
	if !strings.HasSuffix(inner, "\n") {
		inner += "\n"
	}
	var sb strings.Builder
	sb.WriteString("# meridian:gce-startup (Compute Engine runs this at every boot; the first-boot script runs until it succeeds once)\n")
	fmt.Fprintf(&sb, "$marker = '%s'\n", WindowsStartupMarker)
	sb.WriteString(`if (Test-Path -LiteralPath $marker) { exit 0 }
$d = Join-Path $env:ProgramData ('meridian-firstboot-' + [guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Path $d | Out-Null
& icacls.exe $d /inheritance:r /grant:r '*S-1-5-18:(OI)(CI)F' '*S-1-5-32-544:(OI)(CI)F' | Out-Null
$f = Join-Path $d 'firstboot.ps1'
$s = @'
`)
	sb.WriteString(inner)
	sb.WriteString(`'@
[IO.File]::WriteAllText($f, $s)
$code = 1
try {
	& powershell.exe -NoProfile -NonInteractive -ExecutionPolicy Bypass -File $f
	$code = $LASTEXITCODE
} finally {
	Remove-Item -Recurse -Force -LiteralPath $d -ErrorAction SilentlyContinue
}
if ($code -eq 0) { New-Item -ItemType File -Force -Path $marker | Out-Null }
exit $code
`)
	return sb.String(), nil
}
