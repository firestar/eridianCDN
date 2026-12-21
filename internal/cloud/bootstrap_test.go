package cloud_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"errors"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
)

// bootstrap returns a complete first-boot credential (card PD2).
func bootstrap(t *testing.T) cloud.Bootstrap {
	t.Helper()
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	spub, _ := ssh.NewPublicKey(pub)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(7), Subject: pkix.Name{CommonName: "use-cloud-01"},
		NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return cloud.Bootstrap{NodeName: "use-cloud-01", Roles: []apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge},
		Sources: []string{"198.51.100.7/32", "2001:db8::7/128"}, SSHUser: cloud.BootstrapUser,
		SSHAuthorizedKey: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(spub))) + " eridian-bootstrap",
		WinRMUser:        cloud.BootstrapUser, WinRMPassword: "AbCdEfGhJkMnPqRsTuVwAa7.", WinRMCert: der, WinRMKey: key}
}

// forbidden are things no first-boot data may contain any more: the
// server must not download anything or call the controller.
var forbidden = []string{"erdn1.", "callback", "curl", "wget", "Invoke-WebRequest", "https://", "http://", "enroll --", "token"}

// linuxHost is a sandbox for the Linux first-boot script: PATH holds
// links to the basic tools plus stubs for the account tools, systemctl
// and ssh-keygen; the script's absolute paths point into a temp dir.
type linuxHost struct {
	t                             *testing.T
	dir, stubs, home, log, sshDir string
}

func newLinuxHost(t *testing.T) *linuxHost {
	if runtime.GOOS != "linux" {
		t.Skip("linux bootstrap script runs on linux")
	}
	h := &linuxHost{t: t, dir: t.TempDir()}
	h.stubs, h.home, h.log, h.sshDir = filepath.Join(h.dir, "path"), filepath.Join(h.dir, "home"), filepath.Join(h.dir, "calls.log"), filepath.Join(h.dir, "etc-ssh")
	for _, d := range []string{h.stubs, h.home, h.sshDir, filepath.Join(h.dir, "sudoers.d")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, tool := range []string{"sh", "cat", "rm", "chmod", "date", "ls", "sleep", "awk", "printf", "cut", "mkdir"} {
		p, err := exec.LookPath(tool)
		if err != nil {
			t.Skipf("%s not available", tool)
		}
		if err := os.Symlink(p, filepath.Join(h.stubs, tool)); err != nil {
			t.Fatal(err)
		}
	}
	h.stub("id", `exit 1`)
	h.stub("useradd", `echo "useradd $*" >>"$CALLS"`)
	h.stub("usermod", `echo "usermod $*" >>"$CALLS"`)
	h.stub("getent", `echo "eridian-bootstrap:x:1001:1001::$HOME_DIR:/bin/sh"`)
	h.stub("install", `echo "install $*" >>"$CALLS"; for a; do d=$a; done; mkdir -p "$d" 2>/dev/null || /bin/mkdir -p "$d"`)
	h.stub("chown", `echo "chown $*" >>"$CALLS"`)
	h.stub("systemctl", `echo "systemctl $*" >>"$CALLS"`)
	h.stub("ssh-keygen", `echo "256 SHA256:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA root@host (ED25519)"`)
	if err := os.WriteFile(filepath.Join(h.sshDir, "ssh_host_ed25519_key.pub"), []byte("ssh-ed25519 AAAA host\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return h
}

func (h *linuxHost) stub(name, body string) {
	if err := os.WriteFile(filepath.Join(h.stubs, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		h.t.Fatal(err)
	}
}

// run renders and runs the script; it returns the exit code.
func (h *linuxHost) run(b cloud.Bootstrap) int {
	h.t.Helper()
	script, err := cloud.LinuxUserData(b)
	if err != nil {
		h.t.Fatal(err)
	}
	script = strings.NewReplacer("/etc/sudoers.d/", filepath.Join(h.dir, "sudoers.d")+"/", "/etc/ssh/", h.sshDir+"/",
		"/dev/ttyS0", filepath.Join(h.dir, "console"), "/dev/ttyAMA0", filepath.Join(h.dir, "nope", "x"), "/dev/console", filepath.Join(h.dir, "nope", "y"),
		cloud.LinuxBootstrapLog, filepath.Join(h.dir, "bootstrap.log")).Replace(script)
	if err := os.WriteFile(filepath.Join(h.dir, "console"), nil, 0o644); err != nil {
		h.t.Fatal(err)
	}
	path := filepath.Join(h.dir, "user-data.sh")
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		h.t.Fatal(err)
	}
	cmd := exec.Command(filepath.Join(h.stubs, "sh"), path)
	cmd.Env = []string{"PATH=" + h.stubs, "CALLS=" + h.log, "HOME_DIR=" + h.home}
	err = cmd.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	} else if err != nil {
		h.t.Fatal(err)
	}
	return 0
}

func (h *linuxHost) read(rel string) string {
	b, _ := os.ReadFile(filepath.Join(h.dir, rel))
	return string(b)
}

// TestLinuxBootstrapOnlyLetsTheControllerIn (card PD2): the first-boot
// script creates the bootstrap user with the one-time key accepted only
// from the controller's egress addresses, gives it sudo, prints the SSH
// host key fingerprints between the markers on the serial console, and
// downloads nothing and contacts nothing.
func TestLinuxBootstrapOnlyLetsTheControllerIn(t *testing.T) {
	b := bootstrap(t)
	script, err := cloud.LinuxUserData(b)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range forbidden {
		if strings.Contains(script, f) {
			t.Errorf("linux first-boot script contains %q", f)
		}
	}
	h := newLinuxHost(t)
	if code := h.run(b); code != 0 {
		t.Fatalf("script exited %d; log:\n%s", code, h.read("bootstrap.log"))
	}
	keys := h.read("home/.ssh/authorized_keys")
	want := `from="198.51.100.7/32,2001:db8::7/128",no-agent-forwarding,no-port-forwarding,no-X11-forwarding ` + b.SSHAuthorizedKey
	if strings.TrimSpace(keys) != want {
		t.Fatalf("authorized_keys:\n%s\nwant\n%s", keys, want)
	}
	if s := h.read("sudoers.d/eridian-bootstrap"); strings.TrimSpace(s) != "eridian-bootstrap ALL=(root) NOPASSWD: ALL" {
		t.Fatalf("sudoers: %q", s)
	}
	console := h.read("console")
	if got := cloud.ParseHostKeys(console); len(got) != 1 || got[0] != "SHA256:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" {
		t.Fatalf("console host keys %v from %q", got, console)
	}
	calls := h.read("calls.log")
	if !strings.Contains(calls, "useradd -m -s /bin/sh eridian-bootstrap") || !strings.Contains(calls, "systemctl enable --now ssh") {
		t.Fatalf("calls:\n%s", calls)
	}
	if !strings.Contains(h.read("bootstrap.log"), "waiting for the controller to connect") {
		t.Fatalf("log: %s", h.read("bootstrap.log"))
	}
}

// TestWindowsBootstrapListenerAndCredential: the Windows script creates
// the local administrator with the password, imports the controller-made
// key and certificate (exact .NET RSAParameters lengths), opens WinRM
// HTTPS 5986 to the egress addresses only and downloads nothing.
func TestWindowsBootstrapListenerAndCredential(t *testing.T) {
	b := bootstrap(t)
	ud, err := cloud.WindowsUserData(b)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(ud, "<powershell>\n") || !strings.HasSuffix(ud, "</powershell>\n") {
		t.Fatalf("not wrapped for EC2Launch: %.60q", ud)
	}
	for _, f := range forbidden {
		if strings.Contains(ud, f) {
			t.Errorf("windows first-boot script contains %q", f)
		}
	}
	for _, want := range []string{"$user = 'eridian-bootstrap'", "$pass = '" + b.WinRMPassword + "'",
		"$sources = @('198.51.100.7/32', '2001:db8::7/128')", "-LocalPort 5986 -RemoteAddress $sources",
		"-Transport HTTPS", "Auth\\Basic -Value $true", "UseMachineKeyStore", "$cer = '" + base64.StdEncoding.EncodeToString(b.WinRMCert) + "'"} {
		if !strings.Contains(ud, want) {
			t.Errorf("windows script lacks %q", want)
		}
	}
	field := func(name string) []byte {
		m := regexp.MustCompile(name + ` = '([A-Za-z0-9+/=]+)'`).FindStringSubmatch(ud)
		if m == nil {
			t.Fatalf("no %s", name)
		}
		v, _ := base64.StdEncoding.DecodeString(m[1])
		return v
	}
	n := len(b.WinRMKey.N.Bytes())
	if mod := field("Modulus"); new(big.Int).SetBytes(mod).Cmp(b.WinRMKey.N) != 0 || len(field("D")) != n || len(field("P")) != n/2 ||
		len(field("InverseQ")) != n/2 || len(field("DQ")) != n/2 {
		t.Fatal("RSA parameters have the wrong values or lengths")
	}
	if len(ud) > 16<<10 {
		t.Fatalf("windows user data is %d bytes, above the 16 KiB AWS limit", len(ud))
	}
}

// TestBootstrapRefusesBadInput: nothing unknown or unquotable reaches a
// script, and no script is made without the egress addresses.
func TestBootstrapRefusesBadInput(t *testing.T) {
	cases := map[string]func(b *cloud.Bootstrap){
		"no egress":         func(b *cloud.Bootstrap) { b.Sources = nil },
		"bad egress":        func(b *cloud.Bootstrap) { b.Sources = []string{"0.0.0.0/0"} },
		"quote in name":     func(b *cloud.Bootstrap) { b.NodeName = "x'; rm -rf /" },
		"controller role":   func(b *cloud.Bootstrap) { b.Roles = []apiv1.Role{apiv1.RoleController} },
		"key with options":  func(b *cloud.Bootstrap) { b.SSHAuthorizedKey = `command="sh" ` + b.SSHAuthorizedKey },
		"key with newline":  func(b *cloud.Bootstrap) { b.SSHAuthorizedKey += "\nssh-ed25519 AAAA evil" },
		"password quote":    func(b *cloud.Bootstrap) { b.WinRMPassword = "abc'defghijklmnopq" },
		"no certificate":    func(b *cloud.Bootstrap) { b.WinRMCert = nil },
		"user with a space": func(b *cloud.Bootstrap) { b.SSHUser, b.WinRMUser = "bad user", "bad user" },
	}
	for name, mut := range cases {
		b := bootstrap(t)
		mut(&b)
		_, lerr := cloud.LinuxUserData(b)
		_, werr := cloud.WindowsUserData(b)
		if !cloud.IsPermanent(lerr) && !cloud.IsPermanent(werr) {
			t.Errorf("%s: accepted (linux %v, windows %v)", name, lerr, werr)
		}
	}
	b := bootstrap(t)
	b.Sources = nil
	if _, err := cloud.LinuxUserData(b); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("no egress: %v", err)
	}
}

// TestParseHostKeys reads the last complete marker block of console
// output and ignores junk inside it.
func TestParseHostKeys(t *testing.T) {
	k1, k2 := "SHA256:"+strings.Repeat("a", 43), "SHA256:"+strings.Repeat("B", 43)
	console := "boot\n" + cloud.HostKeysBegin + "\r\n" + k1 + "\r\nnot a key\n" + cloud.HostKeysEnd + "\nlater\n" +
		cloud.HostKeysBegin + "\n" + k2 + "\n" + k1 + "\n" + cloud.HostKeysEnd + "\n" + cloud.HostKeysBegin + "\n" + "SHA256:partial"
	if got := cloud.ParseHostKeys(console); len(got) != 2 || got[0] != k2 || got[1] != k1 {
		t.Fatalf("host keys %v", got)
	}
	if got := cloud.ParseHostKeys("no markers yet"); got != nil {
		t.Fatalf("host keys without markers %v", got)
	}
}
