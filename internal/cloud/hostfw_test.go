package cloud

import (
	"bufio"
	"io"
	"mime"
	"mime/multipart"
	"net/mail"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
)

var testHostPlan = HostFirewall{ControlPorts: []int{22, 7405}, ControlSources: []string{"203.0.113.7/32", "2001:db8::7/128"}, PublicTCP: []int{7401, 7403, 80, 443}}

func hostBootstrap(t *testing.T) Bootstrap {
	t.Helper()
	h := testHostPlan
	return Bootstrap{NodeName: "gra-1", Roles: []apiv1.Role{apiv1.RoleAgent}, Sources: []string{"203.0.113.7/32", "2001:db8::7/128"},
		SSHUser: BootstrapUser, SSHAuthorizedKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl", HostFirewall: &h}
}

func TestHostFirewallRules(t *testing.T) {
	r, err := HostFirewallRules(testHostPlan)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"add table inet eridian\ndelete table inet eridian\ntable inet eridian {",
		"policy drop;",
		`iif "lo" accept`,
		"ct state established,related accept",
		"set ctl4 { type ipv4_addr; flags interval; elements = { 203.0.113.7/32 } }",
		"set ctl6 { type ipv6_addr; flags interval; elements = { 2001:db8::7/128 } }",
		"ip saddr @ctl4 tcp dport { 22, 7405 } accept",
		"ip6 saddr @ctl6 tcp dport { 22, 7405 } accept",
		"tcp dport { 7401, 7403, 80, 443 } accept",
		"nd-neighbor-solicit", "nd-router-advert", "packet-too-big",
		"udp sport 67 udp dport 68 accept", "udp sport 547 udp dport 546 accept",
		"udp dport @dns_ports accept", "tcp dport @dns_ports accept",
	} {
		if !strings.Contains(r, want) {
			t.Errorf("rules lack %q:\n%s", want, r)
		}
	}
	if strings.Contains(r, "dport 53") || strings.Contains(r, "dport { 53") {
		t.Errorf("port 53 must only come through dns_ports:\n%s", r)
	}
	for _, bad := range []HostFirewall{{ControlPorts: []int{22}}, {ControlPorts: []int{22}, ControlSources: []string{"x"}},
		{ControlPorts: []int{22}, ControlSources: []string{"203.0.113.7/32"}, PublicTCP: []int{53}}} {
		if _, err := HostFirewallRules(bad); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}

// userDataParts splits the multipart first-boot data.
func userDataParts(t *testing.T, ud string) map[string]string {
	t.Helper()
	msg, err := mail.ReadMessage(strings.NewReader(ud))
	if err != nil {
		t.Fatal(err)
	}
	mt, params, err := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	if err != nil || mt != "multipart/mixed" {
		t.Fatalf("content type %q %v", mt, err)
	}
	out := map[string]string{}
	mr := multipart.NewReader(msg.Body, params["boundary"])
	for {
		p, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(p)
		ct, _, _ := mime.ParseMediaType(p.Header.Get("Content-Type"))
		out[ct] = string(b)
	}
	return out
}

// bootcmdScript returns the bootcmd literal block (YAML "- |", indented
// four spaces; no tabs anywhere, YAML forbids them as indentation).
func bootcmdScript(t *testing.T, cc string) string {
	t.Helper()
	if !strings.HasPrefix(cc, "#cloud-config\n") || strings.Contains(cc, "\t") {
		t.Fatalf("cloud-config header or tabs:\n%s", cc)
	}
	_, rest, ok := strings.Cut(cc, "bootcmd:\n  - |\n")
	if !ok {
		t.Fatalf("no bootcmd block:\n%s", cc)
	}
	var sb strings.Builder
	sc := bufio.NewScanner(strings.NewReader(rest))
	for sc.Scan() {
		l := sc.Text()
		switch {
		case l == "":
			sb.WriteString("\n")
		case strings.HasPrefix(l, "    "):
			sb.WriteString(l[4:] + "\n")
		default:
			t.Fatalf("line outside the block: %q", l)
		}
	}
	return sb.String()
}

func TestHostFirewallUserData(t *testing.T) {
	ud, err := LinuxUserData(hostBootstrap(t))
	if err != nil {
		t.Fatal(err)
	}
	if p := os.Getenv("ERIDIAN_DUMP_USERDATA"); p != "" { // manual checks (YAML parser, nft -c)
		os.WriteFile(p, []byte(ud), 0o600)
	}
	parts := userDataParts(t, ud)
	if len(parts) != 2 || !strings.HasPrefix(parts["text/x-shellscript"], "#!/bin/sh\n# eridian:cloud-bootstrap") {
		t.Fatalf("parts: %q", parts)
	}
	boot := bootcmdScript(t, parts["text/cloud-config"])
	for _, want := range []string{"cat >/etc/eridian-hostfw/rules.nft", "eridian-hostfw.service", "eridian-hostfw-dns.path", "FailureAction=poweroff",
		"PathChanged=" + HostFirewallDNSFlag, "systemctl enable eridian-hostfw.service eridian-hostfw-dns.path", "ip6 saddr @ctl6"} {
		if !strings.Contains(boot, want) {
			t.Errorf("bootcmd lacks %q", want)
		}
	}
	// Without a host firewall the first-boot data stays the plain script.
	b := hostBootstrap(t)
	b.HostFirewall = nil
	plain, _ := LinuxUserData(b)
	if !strings.HasPrefix(plain, "#!/bin/sh\n") || strings.Contains(plain, "eridian-hostfw") {
		t.Fatalf("plain user data changed: %.200s", plain)
	}
}

// hostVM runs the bootcmd script under a real POSIX shell with the
// server's paths moved into a temporary root and stub nft, systemctl and
// poweroff that record what happens (the kernel's ruleset is a file).
type hostVM struct {
	root, bin, script string
	env               []string
}

func newHostVM(t *testing.T) *hostVM {
	t.Helper()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	_ = sh
	ud, err := LinuxUserData(hostBootstrap(t))
	if err != nil {
		t.Fatal(err)
	}
	boot := bootcmdScript(t, userDataParts(t, ud)["text/cloud-config"])
	vm := &hostVM{root: t.TempDir()}
	vm.bin = filepath.Join(vm.root, "bin")
	for _, d := range []string{"bin", "etc/systemd/system", "var/lib/eridian/node", "var/log", "state"} {
		if err := os.MkdirAll(filepath.Join(vm.root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	re := strings.NewReplacer(HostFirewallDir, vm.root+HostFirewallDir, "/etc/systemd/system", vm.root+"/etc/systemd/system",
		HostFirewallDNSFlag, vm.root+HostFirewallDNSFlag, LinuxBootstrapLog, vm.root+LinuxBootstrapLog,
		"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "PATH="+vm.bin+":/usr/bin:/bin", "/dev/ttyS0 /dev/ttyAMA0 /dev/console", vm.root+"/state/console")
	vm.script = re.Replace(boot)
	st := filepath.Join(vm.root, "state")
	stub := func(name, body string) {
		if err := os.WriteFile(filepath.Join(vm.bin, name), []byte("#!/bin/sh\nst="+st+"\necho \""+name+" $*\" >>$st/calls\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	stub("nft", `[ -f $st/nft-missing ] && exit 127
case "$1" in
-f) [ -f $st/nft-fail ] && { echo "Error: syntax" >&2; exit 1; }; cp "$2" $st/ruleset; rm -f $st/dns ;;
list) [ -f $st/ruleset ] || exit 1 ;;
add) echo on >$st/dns ;;
flush) rm -f $st/dns ;;
esac
exit 0
`)
	stub("systemctl", "exit 0\n")
	stub("poweroff", "exit 0\n")
	vm.env = append(os.Environ(), "PATH="+vm.bin+":/usr/bin:/bin")
	os.WriteFile(filepath.Join(st, "console"), nil, 0o644)
	return vm
}

func (vm *hostVM) run(t *testing.T, script string, args ...string) (string, int) {
	t.Helper()
	cmd := exec.Command("sh", append([]string{"-c", script, "sh"}, args...)...)
	cmd.Env = vm.env
	out, err := cmd.CombinedOutput()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return string(out), code
}

// apply runs /etc/eridian-hostfw/apply as the units do (its paths were
// moved into the root with the bootcmd script).
func (vm *hostVM) apply(t *testing.T, args ...string) (string, int) {
	t.Helper()
	cmd := exec.Command("sh", append([]string{filepath.Join(vm.root, HostFirewallDir, "apply")}, args...)...)
	cmd.Env = vm.env
	out, err := cmd.CombinedOutput()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return string(out), code
}

func (vm *hostVM) state(name string) bool {
	_, err := os.Stat(filepath.Join(vm.root, "state", name))
	return err == nil
}

func (vm *hostVM) calls() string {
	b, _ := os.ReadFile(filepath.Join(vm.root, "state", "calls"))
	return string(b)
}

// TestHostFirewallBoot: first boot loads the rules (port 53 closed),
// writes and enables the units; a reboot loads them again and keeps the
// nameserver switch; the switch opens and closes port 53.
func TestHostFirewallBoot(t *testing.T) {
	vm := newHostVM(t)
	out, code := vm.run(t, vm.script)
	if code != 0 || !vm.state("ruleset") || vm.state("dns") {
		t.Fatalf("first boot: exit %d dns=%v %s\n%s", code, vm.state("dns"), out, vm.calls())
	}
	calls := vm.calls()
	if !strings.Contains(calls, "systemctl enable eridian-hostfw.service eridian-hostfw-dns.path") || strings.Contains(calls, "poweroff") ||
		strings.Contains(calls, "systemctl stop ssh") {
		t.Fatalf("calls: %s", calls)
	}
	// Card B11, real OVHcloud: a blocking systemctl start/restart inside
	// bootcmd (before sysinit.target) deadlocks the boot; every start from
	// first boot must be --no-block.
	for _, l := range strings.Split(calls, "\n") {
		if strings.HasPrefix(l, "systemctl ") && (strings.Contains(l, " start ") || strings.Contains(l, " restart ")) && !strings.Contains(l, "--no-block") {
			t.Fatalf("blocking systemctl call in bootcmd: %q", l)
		}
	}
	for _, u := range []string{"eridian-hostfw.service", "eridian-hostfw-dns.path", "eridian-hostfw-dns.service"} {
		if _, err := os.Stat(filepath.Join(vm.root, "etc/systemd/system", u)); err != nil {
			t.Fatalf("unit %s: %v", u, err)
		}
	}
	rules, _ := os.ReadFile(filepath.Join(vm.root, "state", "ruleset"))
	if !strings.Contains(string(rules), "ip6 saddr @ctl6 tcp dport { 22, 7405 } accept") || !strings.Contains(string(rules), "2001:db8::7/128") {
		t.Fatalf("ruleset: %s", rules)
	}
	// The switch turns on: the node service writes the flag, the path
	// unit runs "apply dns".
	flag := filepath.Join(vm.root, HostFirewallDNSFlag)
	os.WriteFile(flag, []byte("on\n"), 0o644)
	if out, code := vm.apply(t, "dns"); code != 0 || !vm.state("dns") || !strings.Contains(out, "port 53 on") {
		t.Fatalf("switch on: %d %s", code, out)
	}
	// Reboot with the switch on: the unit reloads the rules and port 53.
	os.Remove(filepath.Join(vm.root, "state", "ruleset"))
	os.Remove(filepath.Join(vm.root, "state", "dns"))
	if out, code := vm.apply(t); code != 0 || !vm.state("ruleset") || !vm.state("dns") {
		t.Fatalf("reboot: %d %s", code, out)
	}
	// bootcmd runs again at every boot too.
	if out, code := vm.run(t, vm.script); code != 0 || !vm.state("dns") {
		t.Fatalf("bootcmd at reboot: %d %s", code, out)
	}
	// Off closes it; anything but "on" (or a symlink) reads as off.
	os.WriteFile(flag, []byte("off\n"), 0o644)
	if out, code := vm.apply(t, "dns"); code != 0 || vm.state("dns") {
		t.Fatalf("switch off: %d %s", code, out)
	}
	os.Remove(flag)
	target := filepath.Join(vm.root, "on-file")
	os.WriteFile(target, []byte("on\n"), 0o644)
	os.Symlink(target, flag)
	if _, code := vm.apply(t, "dns"); code != 0 || vm.state("dns") {
		t.Fatal("a symlinked flag must not open port 53")
	}
}

// TestHostFirewallBootFails: rules that do not load (or no nft) stop
// sshd and power the server off; it is never used.
func TestHostFirewallBootFails(t *testing.T) {
	for _, mode := range []string{"nft-fail", "nft-missing"} {
		vm := newHostVM(t)
		os.WriteFile(filepath.Join(vm.root, "state", mode), nil, 0o644)
		out, code := vm.run(t, vm.script)
		calls := vm.calls()
		if code == 0 || !strings.Contains(calls, "systemctl stop ssh.socket") || !strings.Contains(calls, "systemctl mask ssh.service") ||
			!strings.Contains(calls, "systemctl poweroff --no-block") || strings.Contains(calls, "systemctl enable") {
			t.Fatalf("%s: exit %d %s\n%s", mode, code, out, calls)
		}
		con, _ := os.ReadFile(filepath.Join(vm.root, "state", "console"))
		if !strings.Contains(string(con), "eridian host firewall FAILED") {
			t.Fatalf("%s: console %q", mode, con)
		}
	}
}
