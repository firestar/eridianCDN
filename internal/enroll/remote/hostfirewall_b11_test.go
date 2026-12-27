package remote

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
)

// runEridianHostFirewall runs the install-time host firewall script on a
// server carrying Eridian's own rules (card B11), with the rules
// directory moved into a temporary root and a stub nft; loaded says
// whether the table is in place.
func runEridianHostFirewall(t *testing.T, loaded bool) (stdout string, code int) {
	t.Helper()
	sh, err := exec.LookPath("sh")
	if err != nil || runtime.GOOS == "windows" {
		t.Skip("needs a POSIX sh")
	}
	root := t.TempDir()
	stubs := filepath.Join(root, "bin")
	dir := filepath.Join(root, "hostfw")
	for _, d := range []string{stubs, dir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(filepath.Join(dir, "rules.nft"), []byte("table inet eridian {}\n"), 0o644)
	applyExit := "0"
	if !loaded {
		applyExit = "3"
	}
	os.WriteFile(filepath.Join(dir, "apply"), []byte("exit "+applyExit+"\n"), 0o755)
	nft := "exit 0"
	if !loaded {
		nft = "exit 1"
	}
	os.WriteFile(filepath.Join(stubs, "nft"), []byte("#!/bin/sh\n"+nft+"\n"), 0o755)
	os.WriteFile(filepath.Join(stubs, "ufw"), []byte("#!/bin/sh\necho 'Status: inactive'\n"), 0o755)
	script := strings.ReplaceAll(hostFirewallLinux([]int{7405, 7401}), cloud.HostFirewallDir, dir)
	cmd := exec.Command(sh, "-s")
	cmd.Env = []string{"PATH=" + stubs + ":/usr/bin:/bin"}
	cmd.Stdin = strings.NewReader(script)
	out, err := cmd.CombinedOutput()
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return string(out), code
}

func TestHostFirewallEridianLoaded(t *testing.T) {
	out, code := runEridianHostFirewall(t, true)
	if code != 0 || !strings.Contains(out, "opened: "+apiv1.HostFirewallEridian) {
		t.Fatalf("exit %d: %s", code, out)
	}
	if s := hostFirewallStep([]int{7405, 7401}, apiv1.HostFirewallEridian); !strings.Contains(s, "only inbound filter") {
		t.Fatalf("step: %s", s)
	}
}

// A server whose own firewall is not loaded is refused (it is its only
// filter).
func TestHostFirewallEridianNotLoaded(t *testing.T) {
	out, code := runEridianHostFirewall(t, false)
	if code != 3 || !strings.Contains(out, "hostfw:failed") || strings.Contains(out, "opened:") {
		t.Fatalf("exit %d: %s", code, out)
	}
}
