package remote

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	apiv1 "meridian/api/v1"
)

// runInstallScript executes linuxInstallScript with the real POSIX shell
// against stub dpkg/rpm/systemctl/meridian binaries in a temp directory.
func runInstallScript(t *testing.T, pkg, name string, dpkgExit, enrollExit string) (dir, log string, code int, stderr string) {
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
	stub("dpkg", `echo "dpkg $* roles=$MERIDIAN_ROLES url=$MERIDIAN_CONTROLLER_URL nostart=$MERIDIAN_NO_START" >>`+shQuote(log)+`; exit `+dpkgExit)
	stub("rpm", `echo "rpm $*" >>`+shQuote(log)+`; exit 0`)
	stub("systemctl", `echo "systemctl $*" >>`+shQuote(log))
	stub("meridian", `echo "meridian $*" >>`+shQuote(log)+`
for a in "$@"; do last=$a; done
tok=""; prev=""
for a in "$@"; do [ "$prev" = "--token-file" ] && tok=$a; prev=$a; done
[ -f "$tok" ] && echo "token-readable" >>`+shQuote(log)+`
echo "Node key fingerprint: sha256:`+strings.Repeat("ab", 32)+`"
exit `+enrollExit)
	if err := os.WriteFile(filepath.Join(dir, pkg), []byte("pkg"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, tokenFile), []byte("mrdn1.secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(sh, "-s", "--", dir, pkg, "https://ctl.example:7404", "agent,edge", name,
		filepath.Join(stubs, "meridian"), filepath.Join(root, "meridian.json"), systemd)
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
	if code == 0 && reportedFingerprint(string(out)) == "" {
		t.Fatalf("no fingerprint in output %q", out)
	}
	b, _ := os.ReadFile(log)
	return dir, string(b), code, se.String()
}

func TestLinuxInstallScriptInstallsEnrollsAndRemovesToken(t *testing.T) {
	dir, log, code, stderr := runInstallScript(t, "meridian_1.0.0_amd64.deb", "SFO 07 'east'", "0", "0")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	for _, want := range []string{
		"dpkg -i " + dir + "/meridian_1.0.0_amd64.deb roles=agent,edge url=https://ctl.example:7404 nostart=1",
		"meridian enroll --config ",
		"--token-file " + dir + "/token --name SFO 07 'east'",
		"token-readable",
		"systemctl restart meridian.service",
	} {
		if !strings.Contains(log, want) {
			t.Errorf("missing %q in calls:\n%s", want, log)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, tokenFile)); !os.IsNotExist(err) {
		t.Fatal("token file left behind")
	}
}

func TestLinuxInstallScriptFailures(t *testing.T) {
	dir, _, code, _ := runInstallScript(t, "meridian_1.0.0_amd64.deb", "", "1", "0")
	if code != exitInstallFailed {
		t.Fatalf("dpkg failure: exit %d", code)
	}
	if _, err := os.Stat(filepath.Join(dir, tokenFile)); !os.IsNotExist(err) {
		t.Fatal("token kept after failed install")
	}
	dir, log, code, _ := runInstallScript(t, "meridian_1.0.0_amd64.deb", "", "0", "1")
	if code != exitEnrollFailed || strings.Contains(log, "systemctl restart") {
		t.Fatalf("enroll failure: exit %d\n%s", code, log)
	}
	if _, err := os.Stat(filepath.Join(dir, tokenFile)); !os.IsNotExist(err) {
		t.Fatal("token kept after failed enroll")
	}
	if _, log, code, _ := runInstallScript(t, "meridian.rpm", "", "0", "0"); code != 0 || !strings.Contains(log, "rpm -U --replacepkgs") {
		t.Fatalf("rpm: exit %d\n%s", code, log)
	}
	if _, _, code, _ := runInstallScript(t, "meridian.tar", "", "0", "0"); code != exitUnsupported {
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
	cmd := sshInstall("sudo", "/tmp/meridian-enroll.abcdefgh", "p.deb", "https://c:1", []apiv1.Role{apiv1.RoleAgent}, "x'; reboot; '")
	if !strings.HasPrefix(cmd, "sudo -n sh -s -- ") || strings.Count(cmd, "reboot") != 1 || !strings.Contains(cmd, `'x'\''; reboot; '\'''`) {
		t.Fatalf("install command: %s", cmd)
	}
	if psQuote("it's") != "'it''s'" {
		t.Fatal("psQuote")
	}
}
