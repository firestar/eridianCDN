package remote

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
)

// runHostFirewall runs the host firewall script with the real POSIX shell
// against stub ufw / firewall-cmd (active as given).
func runHostFirewall(t *testing.T, ufw, firewalld bool) (log, stdout string, code int) {
	t.Helper()
	sh, err := exec.LookPath("sh")
	if err != nil || runtime.GOOS == "windows" {
		t.Skip("needs a POSIX sh")
	}
	root := t.TempDir()
	stubs := filepath.Join(root, "bin")
	if err := os.MkdirAll(stubs, 0o700); err != nil {
		t.Fatal(err)
	}
	log = filepath.Join(root, "calls.log")
	stub := func(name, body string) {
		if err := os.WriteFile(filepath.Join(stubs, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	state := "Status: inactive"
	if ufw {
		state = "Status: active"
	}
	stub("ufw", `if [ "$1" = status ]; then echo "`+state+`"; exit 0; fi; echo "ufw $*" >>`+shQuote(log))
	fwState := "exit 252"
	if firewalld {
		fwState = "exit 0"
	}
	stub("firewall-cmd", `if [ "$1" = --state ]; then `+fwState+`; fi; echo "firewall-cmd $*" >>`+shQuote(log))
	cmd := exec.Command(sh, "-s")
	cmd.Env = []string{"PATH=" + stubs + ":/usr/bin:/bin"}
	cmd.Stdin = strings.NewReader(hostFirewallLinux([]int{7405, 7401, 7403}))
	out, err := cmd.CombinedOutput()
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(log)
	return string(b), string(out), code
}

// TestHostFirewallUFW (card B8, real Vultr Ubuntu 24.04): an active ufw
// gets the control and role ports; nothing else is touched.
func TestHostFirewallUFW(t *testing.T) {
	log, out, code := runHostFirewall(t, true, false)
	if code != 0 || !strings.Contains(out, "opened: ufw") {
		t.Fatalf("exit %d: %s", code, out)
	}
	for _, want := range []string{"ufw allow 7405/tcp comment eridian", "ufw allow 7401/tcp comment eridian", "ufw allow 7403/tcp comment eridian",
		// B8 follow-up: nameserver port 53, gated by the provider firewall.
		"ufw allow 53/udp comment eridian", "ufw allow 53/tcp comment eridian"} {
		if !strings.Contains(log, want) {
			t.Errorf("missing %q in:\n%s", want, log)
		}
	}
	if strings.Contains(log, "firewall-cmd") {
		t.Errorf("firewalld touched although inactive:\n%s", log)
	}
}

func TestHostFirewallFirewalld(t *testing.T) {
	log, out, code := runHostFirewall(t, false, true)
	if code != 0 || strings.TrimSpace(out) != "opened: firewalld" {
		t.Fatalf("exit %d: %s", code, out)
	}
	for _, want := range []string{"firewall-cmd -q --permanent --add-port=7405/tcp", "firewall-cmd -q --add-port=7401/tcp",
		"firewall-cmd -q --permanent --add-port=53/udp", "firewall-cmd -q --add-port=53/udp", "firewall-cmd -q --permanent --add-port=53/tcp", "firewall-cmd -q --add-port=53/tcp"} {
		if !strings.Contains(log, want) {
			t.Errorf("missing %q in:\n%s", want, log)
		}
		if strings.Contains(log, "ufw allow") {
			t.Errorf("ufw touched although inactive:\n%s", log)
		}
		// Each rule once (a leftover second firewalld block ran every TCP port twice).
		if n := strings.Count(log, "firewall-cmd -q --add-port=7405/tcp"); n != 1 {
			t.Errorf("7405/tcp added %d times:\n%s", n, log)
		}
	}
}

// TestHostFirewallNone: no active host firewall, nothing changes.
func TestHostFirewallNone(t *testing.T) {
	log, out, code := runHostFirewall(t, false, false)
	if code != 0 || !strings.Contains(out, "opened: none") || log != "" {
		t.Fatalf("exit %d: %s / %s", code, out, log)
	}
}

func TestHostFirewallPorts(t *testing.T) {
	for _, c := range []struct {
		listen string
		roles  []apiv1.Role
		want   []int
	}{
		{":7405", []apiv1.Role{apiv1.RoleAgent}, []int{7405, 7401}},
		{":7405", nil, []int{7405, 7401}},
		{"0.0.0.0:7405", []apiv1.Role{apiv1.RoleLookup}, []int{7405, 7401, 7402}},
		{":7405", []apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge}, []int{7405, 7401, 7403}},
		{"bad", []apiv1.Role{apiv1.RoleEdge}, []int{7403}},
	} {
		if got := hostFirewallPorts(c.listen, c.roles); !slices.Equal(got, c.want) {
			t.Errorf("%s %v: %v, want %v", c.listen, c.roles, got, c.want)
		}
	}
	if s := hostFirewallStep([]int{7405, 7401}, "ufw"); s != "opened TCP 7405, 7401 and UDP/TCP 53 (nameserver; the provider firewall opens it only while the switch is on) in the host firewall (ufw)" {
		t.Errorf("step %q", s)
	}
}
