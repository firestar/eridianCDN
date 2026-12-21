package remote

import (
	"encoding/base64"
	"regexp"
	"strings"
	"unicode/utf16"

	apiv1 "eridian/api/v1"
)

// Commands run on targets. Card PD4: no secret travels to the host. The
// install configures the node's control listener (pinned to the cluster
// CA) instead of a controller URL, prints the node key and starts the
// service; the controller then dials the listener and the node enrolls
// over that connection, so it never dials the controller.

// shQuote quotes s for a POSIX shell.
func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// psQuote quotes s as a PowerShell single-quoted string.
func psQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

func rolesArg(roles []apiv1.Role) string {
	parts := make([]string, len(roles))
	for i, r := range roles {
		parts[i] = string(r)
	}
	return strings.Join(parts, ",")
}

var fingerprintLineRe = regexp.MustCompile(`Node key fingerprint: (sha256:[0-9a-f]{64})`)

// reportedFingerprint extracts the node key fingerprint `eridian enroll`
// prints.
func reportedFingerprint(out string) string {
	if m := fingerprintLineRe.FindStringSubmatch(out); m != nil {
		return m[1]
	}
	return ""
}

// lastLine returns the last non-empty line of s, bounded, for error
// messages (installer output never contains the token).
func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	l := strings.TrimSpace(lines[len(lines)-1])
	if len(l) > 300 {
		l = l[:300]
	}
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, l)
}

// ---- Linux (ssh) ----

const (
	sshUname   = "uname -sm"
	sshMktemp  = "umask 077 && mktemp -d /tmp/eridian-enroll.XXXXXXXX"
	installLog = "install.log"
)

var tmpDirRe = regexp.MustCompile(`^/tmp/eridian-enroll\.[A-Za-z0-9]{8,}$`)

func sshWrite(path string) string  { return "umask 077 && cat > " + shQuote(path) }
func sshSHA256(path string) string { return "sha256sum " + shQuote(path) }
func sshCleanup(dir string) string { return "rm -rf -- " + shQuote(dir) }

// Exit codes of linuxInstallScript.
const (
	exitUnsupported   = 64
	exitInstallFailed = 65
	exitEnrollFailed  = 66 // node key unavailable, or the host is already enrolled
	exitServiceFailed = 67
)

// linuxInstallScript runs as root (directly or via sudo -n) with
// arguments: dir package control_listen controller_ca roles [bin conf
// systemd_dir]. It installs the package without starting the service
// (postinst reads ERIDIAN_*: a control listener, no controller URL),
// prints the node key fingerprint (`eridian identity`, which leaves the
// key owned by the service user) and starts the service. Existing
// configuration is kept by the package scripts; a host that is already
// enrolled is refused.
const linuxInstallScript = `# eridian:install-linux
set -eu
dir=$1 pkg=$2 control=$3 ca=$4 roles=$5
bin=${6:-/usr/bin/eridian}
conf=${7:-/etc/eridian/eridian.json}
systemd=${8:-/run/systemd/system}
export ERIDIAN_ROLES="$roles" ERIDIAN_CONTROL_LISTEN="$control" ERIDIAN_CONTROLLER_CA="$ca" ERIDIAN_NO_START=1
case "$pkg" in
*.deb) dpkg -i "$dir/$pkg" >"$dir/install.log" 2>&1 || { tail -n 20 "$dir/install.log" >&2; exit 65; } ;;
*.rpm) rpm -U --replacepkgs "$dir/$pkg" >"$dir/install.log" 2>&1 || { tail -n 20 "$dir/install.log" >&2; exit 65; } ;;
*) echo "unsupported package type: $pkg" >&2; exit 64 ;;
esac
fp=$("$bin" identity --config "$conf" 2>"$dir/identity.err") || { cat "$dir/identity.err" >&2; exit 66; }
case "$(cat "$dir/identity.err")" in
*"membership revoked"*|*"membership decommissioned"*) ;;
*"Enrolled as "*) echo "already enrolled: $(cat "$dir/identity.err")" >&2; exit 66 ;;
esac
echo "Node key fingerprint: $fp"
if [ -d "$systemd" ] && command -v systemctl >/dev/null 2>&1; then
	systemctl enable eridian.service >/dev/null 2>&1 || true
	systemctl restart eridian.service || { echo "eridian service failed to start" >&2; exit 67; }
fi
`

// sshInstall is the command that runs linuxInstallScript (on stdin).
func sshInstall(become, dir, pkg, control, ca string, roles []apiv1.Role) string {
	cmd := "sh -s -- " + strings.Join([]string{shQuote(dir), shQuote(pkg), shQuote(control), shQuote(ca), shQuote(rolesArg(roles))}, " ")
	if become == "sudo" {
		cmd = "sudo -n " + cmd
	}
	return cmd
}
func platformFromUname(out string) (apiv1.Platform, bool) {
	f := strings.Fields(out)
	if len(f) != 2 || f[0] != "Linux" {
		return apiv1.Platform{}, false
	}
	switch f[1] {
	case "x86_64", "amd64":
		return apiv1.Platform{OS: "linux", Arch: "amd64"}, true
	case "aarch64", "arm64":
		return apiv1.Platform{OS: "linux", Arch: "arm64"}, true
	}
	return apiv1.Platform{}, false
}

// ---- Windows (winrm) ----

// Windows install locations (installer/windows/eridian.wxs).
const (
	winBin  = `C:\Program Files\Eridian\eridian.exe`
	winConf = `C:\ProgramData\Eridian\eridian.json`
)

// psEncoded returns a powershell.exe command line running script.
func psEncoded(script string) string {
	u := utf16.Encode([]rune(script))
	b := make([]byte, 2*len(u))
	for i, c := range u {
		b[2*i], b[2*i+1] = byte(c), byte(c>>8)
	}
	return "powershell.exe -NoProfile -NonInteractive -ExecutionPolicy Bypass -EncodedCommand " + base64.StdEncoding.EncodeToString(b)
}

const psPrelude = "$ErrorActionPreference = 'Stop'; $ProgressPreference = 'SilentlyContinue'\n"

func winArch() string {
	return psPrelude + "# eridian:arch\n[Console]::Out.Write($env:PROCESSOR_ARCHITECTURE)\n"
}

func winMktemp() string {
	return psPrelude + "# eridian:mktemp\n" +
		"$d = Join-Path ([IO.Path]::GetTempPath()) ('eridian-enroll-' + [guid]::NewGuid().ToString('N'))\n" +
		"New-Item -ItemType Directory -Path $d | Out-Null\n[Console]::Out.Write($d)\n"
}

// winWrite reads base64 lines from stdin and writes the bytes to path.
func winWrite(path string) string {
	return psPrelude + "# eridian:write\n" +
		"$f = [IO.File]::Open(" + psQuote(path) + ", 'Create', 'Write', 'None')\n" +
		"try { $in = [Console]::In; while ($null -ne ($l = $in.ReadLine())) { if ($l.Length -gt 0) { $b = [Convert]::FromBase64String($l); $f.Write($b, 0, $b.Length) } } } finally { $f.Close() }\n"
}

func winSHA256(path string) string {
	return psPrelude + "# eridian:sha256\n[Console]::Out.Write((Get-FileHash -Algorithm SHA256 -LiteralPath " + psQuote(path) + ").Hash.ToLower())\n"
}

func winCleanup(dir string) string {
	return psPrelude + "# eridian:cleanup\nRemove-Item -Recurse -Force -LiteralPath " + psQuote(dir) + "\n"
}

var winTmpRe = regexp.MustCompile(`^[A-Za-z]:\\[^"'\r\n]*\\eridian-enroll-[0-9a-f]{32}$`)

// winInstall installs the MSI unattended with a control listener (no
// controller URL, no token), prints the node key fingerprint and starts
// the service.
func winInstall(dir, pkg, control, ca string, roles []apiv1.Role) string {
	msi := dir + `\` + pkg
	log := dir + `\` + installLog
	return psPrelude + "# eridian:install-windows\n" +
		"$p = Start-Process -FilePath msiexec.exe -Wait -PassThru -ArgumentList @('/i', '\"" + strings.ReplaceAll(msi, "'", "''") + "\"', '/qn', '/norestart', '/l*v', '\"" + strings.ReplaceAll(log, "'", "''") + "\"', " +
		psQuote("ROLES="+rolesArg(roles)) + ", " + psQuote("CONTROL_LISTEN="+control) + ", " + psQuote("CONTROLLER_CA="+ca) + ", 'START_SERVICE=0')\n" +
		"if ($p.ExitCode -ne 0 -and $p.ExitCode -ne 3010) { [Console]::Error.Write('msiexec failed with ' + $p.ExitCode); exit 65 }\n" +
		"$fp = & " + psQuote(winBin) + " @('identity', '--config', " + psQuote(winConf) + ") 2>&1 | Out-String\n" +
		"if ($LASTEXITCODE -ne 0) { [Console]::Error.Write($fp); exit 66 }\n" +
		"if ($fp -match 'Enrolled as ' -and $fp -notmatch 'membership (revoked|decommissioned)') { [Console]::Error.Write('already enrolled: ' + $fp.Trim()); exit 66 }\n" +
		"$m = [regex]::Match($fp, 'sha256:[0-9a-f]{64}')\n" +
		"[Console]::Out.Write('Node key fingerprint: ' + $m.Value + \"`n\")\n" +
		"& " + psQuote(winBin) + " @('service', 'start', '--config', " + psQuote(winConf) + ") | Out-Null\n" +
		"if ($LASTEXITCODE -ne 0) { [Console]::Error.Write('eridian service failed to start'); exit 67 }\n"
}
