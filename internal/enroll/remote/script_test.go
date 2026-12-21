package remote

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
)

const testPin = "sha256:cdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcd"

// runInstallScript executes linuxInstallScript with the real POSIX shell
// against stub dpkg/rpm/systemctl/eridian binaries in a temp directory.
// identityErr is what the stub `eridian identity` prints on stderr
// (`Enrolled as ...` for an enrolled host).
func runInstallScript(t *testing.T, pkg, dpkgExit, identityExit, identityErr string) (dir, log string, code int, stdout, stderr string) {
	t.Helper()
	sh, err := exec.LookPath("sh")
	if err != nil || runtime.GOOS == "windows" {
		t.Skip("needs a POSIX sh")
	}
	root := t.TempDir()
	dir = filepath.Join(root, "work")
	stubs := filepath.Join(root, "bin")
	systemd := filepath.Join(root, "systemd")
	for _, d := range []string{dir, stubs, systemd} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	log = filepath.Join(root, "calls.log")
	stub := func(name, body string) {
		if err := os.WriteFile(filepath.Join(stubs, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	stub("dpkg", `echo "dpkg $* roles=$ERIDIAN_ROLES url=${ERIDIAN_CONTROLLER_URL:-none} control=$ERIDIAN_CONTROL_LISTEN ca=$ERIDIAN_CONTROLLER_CA nostart=$ERIDIAN_NO_START" >>`+shQuote(log)+`; exit `+dpkgExit)
	stub("rpm", `echo "rpm $*" >>`+shQuote(log)+`; exit 0`)
	stub("systemctl", `echo "systemctl $*" >>`+shQuote(log))
	stub("eridian", `echo "eridian $*" >>`+shQuote(log)+`
echo `+shQuote(identityErr)+` >&2
echo "sha256:`+strings.Repeat("ab", 32)+`"
exit `+identityExit)
	if err := os.WriteFile(filepath.Join(dir, pkg), []byte("pkg"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(sh, "-s", "--", dir, pkg, ":7405", testPin, "agent,edge",
		filepath.Join(stubs, "eridian"), filepath.Join(root, "eridian.json"), systemd)
	cmd.Env = append(os.Environ(), "PATH="+stubs+":"+os.Getenv("PATH"))
	cmd.Stdin = strings.NewReader(linuxInstallScript)
	var se strings.Builder
	cmd.Stderr = &se
	out, err := cmd.Output()
	var ee *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &ee):
		code = ee.ExitCode()
	default:
		t.Fatal(err)
	}
	b, _ := os.ReadFile(log)
	return dir, string(b), code, string(out), se.String()
}

// TestLinuxInstallScriptConfiguresControlListener (card PD4): the package
// is installed with a control listener pinned to the cluster CA and no
// controller URL, the node key is printed and the service started.
// Nothing enrolls from the host and no token is involved.
func TestLinuxInstallScriptConfiguresControlListener(t *testing.T) {
	dir, log, code, out, stderr := runInstallScript(t, "eridian_1.0.0_amd64.deb", "0", "0", "")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	for _, want := range []string{
		"dpkg -i " + dir + "/eridian_1.0.0_amd64.deb roles=agent,edge url=none control=:7405 ca=" + testPin + " nostart=1",
		"eridian identity --config ",
		"systemctl restart eridian.service",
	} {
		if !strings.Contains(log, want) {
			t.Errorf("missing %q in calls:\n%s", want, log)
		}
	}
	if strings.Contains(log, "eridian enroll") {
		t.Fatalf("the host must not enroll by dialing the controller:\n%s", log)
	}
	if reportedFingerprint(out) != "sha256:"+strings.Repeat("ab", 32) {
		t.Fatalf("no fingerprint in output %q", out)
	}
}

func TestLinuxInstallScriptFailures(t *testing.T) {
	if _, _, code, _, _ := runInstallScript(t, "eridian_1.0.0_amd64.deb", "1", "0", ""); code != exitInstallFailed {
		t.Fatalf("dpkg failure: exit %d", code)
	}
	_, log, code, _, _ := runInstallScript(t, "eridian_1.0.0_amd64.deb", "0", "1", "no key")
	if code != exitEnrollFailed || strings.Contains(log, "systemctl restart") {
		t.Fatalf("identity failure: exit %d\n%s", code, log)
	}
	// An enrolled host is refused (permanent), a revoked one may enroll again.
	_, log, code, _, stderr := runInstallScript(t, "eridian_1.0.0_amd64.deb", "0", "0", "Enrolled as node_x (membership approved).")
	if code != exitEnrollFailed || strings.Contains(log, "systemctl restart") || !isPermanent(installError(code, stderr)) {
		t.Fatalf("enrolled host: exit %d %q\n%s", code, stderr, log)
	}
	if _, _, code, _, _ := runInstallScript(t, "eridian_1.0.0_amd64.deb", "0", "0", "Enrolled as node_x (membership revoked)."); code != 0 {
		t.Fatalf("revoked host must reinstall: exit %d", code)
	}
	if _, log, code, _, _ := runInstallScript(t, "eridian.rpm", "0", "0", ""); code != 0 || !strings.Contains(log, "rpm -U --replacepkgs") {
		t.Fatalf("rpm: exit %d\n%s", code, log)
	}
	if _, _, code, _, _ := runInstallScript(t, "eridian.tar", "0", "0", ""); code != exitUnsupported {
		t.Fatalf("unsupported: exit %d", code)
	}
}

func TestShellQuotingRoundTrips(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil || runtime.GOOS == "windows" {
		t.Skip("needs a POSIX sh")
	}
	for _, s := range []string{"", "plain", "it's", `a"b`, "$(rm -rf /)", "`x`", "a b\\c"} {
		out, err := exec.Command(sh, "-c", "printf %s "+shQuote(s)).Output()
		if err != nil || string(out) != s {
			t.Errorf("%q -> %q (%v)", s, out, err)
		}
	}
	cmd := sshInstall("sudo", "/tmp/eridian-enroll.abcdefgh", "p.deb", ":7405", "x'; reboot; '", []apiv1.Role{apiv1.RoleAgent})
	if !strings.HasPrefix(cmd, "sudo -n sh -s -- ") || strings.Count(cmd, "reboot") != 1 || !strings.Contains(cmd, `'x'\''; reboot; '\'''`) {
		t.Fatalf("install command: %s", cmd)
	}
	if psQuote("it's") != "'it''s'" {
		t.Fatal("psQuote")
	}
	ps := winInstall(`C:\t\eridian-enroll-x`, "E.msi", ":7405", testPin, []apiv1.Role{apiv1.RoleAgent})
	if strings.Contains(ps, "CONTROLLER_URL") || strings.Contains(ps, "token") || !strings.Contains(ps, "'CONTROL_LISTEN=:7405'") || !strings.Contains(ps, "'CONTROLLER_CA="+testPin+"'") {
		t.Fatalf("windows install: %s", ps)
	}
}
