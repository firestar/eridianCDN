package remote

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// runWebRedirect runs the open_web redirect script with the real POSIX
// shell against stub firewall tools; with nft false only iptables stubs
// exist.
func runWebRedirect(t *testing.T, nft bool) (root, log, stdout string, code int) {
	t.Helper()
	sh, err := exec.LookPath("sh")
	if err != nil || runtime.GOOS == "windows" {
		t.Skip("needs a POSIX sh")
	}
	root = t.TempDir()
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
	if nft {
		stub("nft", `if [ "$1" = "-f" ]; then echo "nft -f:" >>`+shQuote(log)+`; cat >>`+shQuote(log)+`; else echo "nft $*" >>`+shQuote(log)+`; fi`)
	} else {
		// No rule yet: -D fails, so the delete loop ends at once.
		for _, n := range []string{"iptables", "ip6tables"} {
			stub(n, `echo "`+n+` $*" >>`+shQuote(log)+`; case "$*" in *" -D "*) exit 1;; esac; exit 0`)
		}
	}
	stub("systemctl", `echo "systemctl $*" >>`+shQuote(log))
	stub("firewall-cmd", `echo "firewall-cmd $*" >>`+shQuote(log)+`; exit 0`)
	stub("install", `exec /usr/bin/install "$@"`)
	// Hide host tools so only the stubs answer.
	path := stubs + ":/usr/bin:/bin"
	if !nft {
		path = stubs + ":" + hideDir(t, root, "nft")
	}
	cmd := exec.Command(sh, "-s", "--", filepath.Join(root, "etc"), filepath.Join(root, "units"))
	cmd.Env = []string{"PATH=" + path}
	cmd.Stdin = strings.NewReader(webRedirectLinux(7403, 7443))
	out, err := cmd.CombinedOutput()
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(log)
	return root, string(b), string(out), code
}

// hideDir returns a directory of symlinks to the basic tools the script
// needs, without name (so `command -v name` fails).
func hideDir(t *testing.T, root, name string) string {
	t.Helper()
	d := filepath.Join(root, "sys")
	_ = os.MkdirAll(d, 0o700)
	for _, tool := range []string{"cat", "chmod", "mv", "printf"} {
		if p, err := exec.LookPath(tool); err == nil && tool != name {
			_ = os.Symlink(p, filepath.Join(d, tool))
		}
	}
	return d
}

// TestWebRedirectScriptNftables (card PD5): open_web edges get public TCP
// 80 -> 7403 and 443 -> 7443 as an nftables table, applied now and at
// boot by eridian-web-redirect.service; firewalld is opened.
func TestWebRedirectScriptNftables(t *testing.T) {
	root, log, out, code := runWebRedirect(t, true)
	if code != 0 || !strings.Contains(out, "redirected") {
		t.Fatalf("exit %d: %s", code, out)
	}
	for _, want := range []string{"nft delete table inet eridian_web", "table inet eridian_web {", "type nat hook prerouting priority dstnat",
		"tcp dport 80 redirect to :7403", "tcp dport 443 redirect to :7443", "firewall-cmd -q --permanent --add-port=80/tcp",
		"firewall-cmd -q --add-port=7443/tcp"} {
		if !strings.Contains(log, want) {
			t.Errorf("missing %q in:\n%s", want, log)
		}
	}
	apply, err := os.ReadFile(filepath.Join(root, "etc", "web-redirect.sh"))
	if err != nil || !strings.HasPrefix(string(apply), "#!/bin/sh") || !strings.Contains(string(apply), `from=${pair%%:*}`) {
		t.Fatalf("apply script: %v\n%s", err, apply)
	}
	if _, err := os.Stat("/run/systemd/system"); err == nil {
		unit, err := os.ReadFile(filepath.Join(root, "units", "eridian-web-redirect.service"))
		if err != nil || !strings.Contains(string(unit), "ExecStart="+filepath.Join(root, "etc")+"/web-redirect.sh start") ||
			!strings.Contains(log, "systemctl enable eridian-web-redirect.service") {
			t.Fatalf("unit: %v\n%s\n%s", err, unit, log)
		}
	}
}

// TestWebRedirectScriptIptables: without nft, iptables and ip6tables get
// REDIRECT rules (old ones removed first, so reruns do not duplicate).
func TestWebRedirectScriptIptables(t *testing.T) {
	_, log, out, code := runWebRedirect(t, false)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	for _, want := range []string{
		"iptables -t nat -D PREROUTING -p tcp --dport 80 -j REDIRECT --to-ports 7403",
		"iptables -t nat -A PREROUTING -p tcp --dport 80 -j REDIRECT --to-ports 7403",
		"ip6tables -t nat -A PREROUTING -p tcp --dport 443 -j REDIRECT --to-ports 7443",
	} {
		if !strings.Contains(log, want) {
			t.Errorf("missing %q in:\n%s", want, log)
		}
	}
	if strings.Contains(log, "nft") {
		t.Fatalf("nft used although missing:\n%s", log)
	}
}

func TestWebRedirectWindowsScript(t *testing.T) {
	s := strings.NewReplacer("{0}", "7403", "{1}", "7443").Replace(winWebRedirect)
	for _, want := range []string{"@(80, 7403)", "@(443, 7443)", "portproxy add v4tov4", "New-NetFirewallRule -Name 'eridian-web'", "redirected"} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q", want)
		}
	}
}
