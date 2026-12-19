package remote

import (
	"encoding/base64"
	"regexp"
	"strings"
	"unicode/utf16"

	apiv1 "meridian/api/v1"
)

// Commands run on targets. Secrets (the invitation token) only ever travel
// on stdin into a 0600 file inside a private temporary directory, never on
// a command line where other local users could read them.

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

// reportedFingerprint extracts the node key fingerprint `meridian enroll`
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
	sshMktemp  = "umask 077 && mktemp -d /tmp/meridian-enroll.XXXXXXXX"
	tokenFile  = "token"
	installLog = "install.log"
)

var tmpDirRe = regexp.MustCompile(`^/tmp/meridian-enroll\.[A-Za-z0-9]{8,}$`)

func sshWrite(path string) string  { return "umask 077 && cat > " + shQuote(path) }
func sshSHA256(path string) string { return "sha256sum " + shQuote(path) }
func sshCleanup(dir string) string { return "rm -rf -- " + shQuote(dir) }

// Exit codes of linuxInstallScript.
const (
	exitUnsupported   = 64
	exitInstallFailed = 65
	exitEnrollFailed  = 66
	exitServiceFailed = 67
)

// linuxInstallScript runs as root (directly or via sudo -n) with
// arguments: dir package controller_url roles name [bin conf systemd_dir].
// It installs the package without starting the service (postinst reads
// MERIDIAN_*), enrolls with the token file, deletes the token and starts
// the service. Existing configuration is kept by the package scripts.
// Enrolling as root is safe: `meridian enroll` chowns <data_dir>/node to the
// data directory owner (the meridian service user).
const linuxInstallScript = `# meridian:install-linux
set -eu
dir=$1 pkg=$2 url=$3 roles=$4 name=$5
bin=${6:-/usr/bin/meridian}
conf=${7:-/etc/meridian/meridian.json}
systemd=${8:-/run/systemd/system}
export MERIDIAN_ROLES="$roles" MERIDIAN_CONTROLLER_URL="$url" MERIDIAN_NO_START=1
case "$pkg" in
*.deb) dpkg -i "$dir/$pkg" >"$dir/install.log" 2>&1 || { tail -n 20 "$dir/install.log" >&2; rm -f "$dir/token"; exit 65; } ;;
*.rpm) rpm -U --replacepkgs "$dir/$pkg" >"$dir/install.log" 2>&1 || { tail -n 20 "$dir/install.log" >&2; rm -f "$dir/token"; exit 65; } ;;
*) echo "unsupported package type: $pkg" >&2; rm -f "$dir/token"; exit 64 ;;
esac
set -- enroll --config "$conf" --token-file "$dir/token"
if [ -n "$name" ]; then set -- "$@" --name "$name"; fi
status=0
"$bin" "$@" || status=$?
rm -f "$dir/token"
[ "$status" -eq 0 ] || exit 66
if [ -d "$systemd" ] && command -v systemctl >/dev/null 2>&1; then
	systemctl enable meridian.service >/dev/null 2>&1 || true
	systemctl restart meridian.service || { echo "meridian service failed to start" >&2; exit 67; }
fi
`

// sshInstall is the command that runs linuxInstallScript (on stdin).
func sshInstall(become, dir, pkg, url string, roles []apiv1.Role, name string) string {
	cmd := "sh -s -- " + strings.Join([]string{shQuote(dir), shQuote(pkg), shQuote(url), shQuote(rolesArg(roles)), shQuote(name)}, " ")
	if become == "sudo" {
		cmd = "sudo -n " + cmd
	}
	return cmd
}

// platformFromUname maps `uname -sm` output.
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

// Windows install locations (installer/windows/meridian.wxs).
const (
	winBin  = `C:\Program Files\Meridian\meridian.exe`
	winConf = `C:\ProgramData\Meridian\meridian.json`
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
	return psPrelude + "# meridian:arch\n[Console]::Out.Write($env:PROCESSOR_ARCHITECTURE)\n"
}

func winMktemp() string {
	return psPrelude + "# meridian:mktemp\n" +
		"$d = Join-Path ([IO.Path]::GetTempPath()) ('meridian-enroll-' + [guid]::NewGuid().ToString('N'))\n" +
		"New-Item -ItemType Directory -Path $d | Out-Null\n[Console]::Out.Write($d)\n"
}

// winWrite reads base64 lines from stdin and writes the bytes to path.
func winWrite(path string) string {
	return psPrelude + "# meridian:write\n" +
		"$f = [IO.File]::Open(" + psQuote(path) + ", 'Create', 'Write', 'None')\n" +
		"try { $in = [Console]::In; while ($null -ne ($l = $in.ReadLine())) { if ($l.Length -gt 0) { $b = [Convert]::FromBase64String($l); $f.Write($b, 0, $b.Length) } } } finally { $f.Close() }\n"
}

func winSHA256(path string) string {
	return psPrelude + "# meridian:sha256\n[Console]::Out.Write((Get-FileHash -Algorithm SHA256 -LiteralPath " + psQuote(path) + ").Hash.ToLower())\n"
}

func winCleanup(dir string) string {
	return psPrelude + "# meridian:cleanup\nRemove-Item -Recurse -Force -LiteralPath " + psQuote(dir) + "\n"
}

var winTmpRe = regexp.MustCompile(`^[A-Za-z]:\\[^"'\r\n]*\\meridian-enroll-[0-9a-f]{32}$`)

// winInstall installs the MSI unattended without a token, enrolls with the
// token file, deletes it and starts the service.
func winInstall(dir, pkg, url string, roles []apiv1.Role, name string) string {
	msi := dir + `\` + pkg
	tok := dir + `\` + tokenFile
	log := dir + `\` + installLog
	nameArg := ""
	if name != "" {
		nameArg = ", '--name', " + psQuote(name)
	}
	return psPrelude + "# meridian:install-windows\n" +
		"$p = Start-Process -FilePath msiexec.exe -Wait -PassThru -ArgumentList @('/i', '\"" + strings.ReplaceAll(msi, "'", "''") + "\"', '/qn', '/norestart', '/l*v', '\"" + strings.ReplaceAll(log, "'", "''") + "\"', " +
		psQuote("ROLES="+rolesArg(roles)) + ", " + psQuote("CONTROLLER_URL="+url) + ", 'START_SERVICE=0')\n" +
		"if ($p.ExitCode -ne 0 -and $p.ExitCode -ne 3010) { Remove-Item -Force -LiteralPath " + psQuote(tok) + " -ErrorAction SilentlyContinue; [Console]::Error.Write('msiexec failed with ' + $p.ExitCode); exit 65 }\n" +
		"$out = & " + psQuote(winBin) + " @('enroll', '--config', " + psQuote(winConf) + ", '--token-file', " + psQuote(tok) + nameArg + ") 2>&1 | Out-String\n" +
		"$code = $LASTEXITCODE\n" +
		"Remove-Item -Force -LiteralPath " + psQuote(tok) + " -ErrorAction SilentlyContinue\n" +
		"[Console]::Out.Write($out)\n" +
		"if ($code -ne 0) { exit 66 }\n" +
		"& " + psQuote(winBin) + " @('service', 'start', '--config', " + psQuote(winConf) + ") | Out-Null\n" +
		"if ($LASTEXITCODE -ne 0) { [Console]::Error.Write('meridian service failed to start'); exit 67 }\n"
}
