package cloud_test

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	apiv1 "meridian/api/v1"
	"meridian/internal/cloud"
)

const bootToken = "mrdn1.c2VjcmV0LWludml0ZS10b2tlbg.0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func bootstrap(pkgs ...cloud.Package) cloud.Bootstrap {
	return cloud.Bootstrap{CallbackURL: "https://ctl.example.internal:7404", Token: bootToken, NodeName: "use-cloud-01",
		Roles: []apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge}, Packages: pkgs}
}

// linuxHost is a sandbox for the Linux first-boot script: PATH holds only
// links to the real basic tools plus stubs for curl, dpkg, systemctl and
// meridian, and the script's absolute paths point into a temp dir.
type linuxHost struct {
	t                    *testing.T
	dir, stubs, bin, log string
}

func newLinuxHost(t *testing.T) *linuxHost {
	if runtime.GOOS != "linux" {
		t.Skip("linux bootstrap script runs on linux")
	}
	h := &linuxHost{t: t, dir: t.TempDir()}
	h.stubs = filepath.Join(h.dir, "path")
	h.bin = filepath.Join(h.dir, "usr-bin-meridian")
	h.log = filepath.Join(h.dir, "calls.log")
	if err := os.MkdirAll(h.stubs, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"sh", "mktemp", "cat", "uname", "rm", "dirname", "install", "getent", "id", "chown", "chgrp", "date", "sha256sum", "cp"} {
		p, err := exec.LookPath(tool)
		if err != nil {
			t.Skipf("%s not available", tool)
		}
		if err := os.Symlink(p, filepath.Join(h.stubs, tool)); err != nil {
			t.Fatal(err)
		}
	}
	h.stub("systemctl", `echo "systemctl $*" >>"$CALLS"`)
	h.stub("curl", `out=; while [ $# -gt 0 ]; do case "$1" in -o) out=$2; shift 2 ;; *) url=$1; shift ;; esac; done
echo "curl $url" >>"$CALLS"; printf '%s' "$PKG_CONTENT" >"$out"`)
	h.stub("dpkg", `echo "dpkg $* roles=$MERIDIAN_ROLES url=$MERIDIAN_CONTROLLER_URL nostart=$MERIDIAN_NO_START" >>"$CALLS"; cp "$MERIDIAN_STUB" "$MERIDIAN_BIN"`)
	if err := os.WriteFile(filepath.Join(h.dir, "meridian-stub"), []byte(`#!/bin/sh
echo "meridian $*" >>"$CALLS"
if [ "$1" = config ]; then echo '{"roles":["agent"]}'; exit 0; fi
while [ $# -gt 0 ]; do
	if [ "$1" = --token-file ]; then cp "$2" "$TOKEN_SEEN"; fi
	shift
done
echo "Node key fingerprint: sha256:0000000000000000000000000000000000000000000000000000000000000000"
exit "${ENROLL_EXIT:-0}"
`), 0o755); err != nil {
		t.Fatal(err)
	}
	return h
}

func (h *linuxHost) stub(name, body string) {
	if err := os.WriteFile(filepath.Join(h.stubs, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		h.t.Fatal(err)
	}
}

func (h *linuxHost) preinstall() {
	b, _ := os.ReadFile(filepath.Join(h.dir, "meridian-stub"))
	if err := os.WriteFile(h.bin, b, 0o755); err != nil {
		h.t.Fatal(err)
	}
}

// run renders and runs the script; it returns the exit code and the calls
// the stubs recorded.
func (h *linuxHost) run(b cloud.Bootstrap, env ...string) (int, string) {
	h.t.Helper()
	script, err := cloud.LinuxUserData(b)
	if err != nil {
		h.t.Fatal(err)
	}
	conf := filepath.Join(h.dir, "etc", "meridian.json")
	script = strings.NewReplacer("'/usr/bin/meridian'", "'"+h.bin+"'", "'/etc/meridian/meridian.json'", "'"+conf+"'",
		"'"+cloud.LinuxBootstrapLog+"'", "'"+filepath.Join(h.dir, "bootstrap.log")+"'").Replace(script)
	path := filepath.Join(h.dir, "user-data.sh")
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		h.t.Fatal(err)
	}
	cmd := exec.Command(filepath.Join(h.stubs, "sh"), path)
	cmd.Env = append([]string{"PATH=" + h.stubs, "CALLS=" + h.log, "TOKEN_SEEN=" + filepath.Join(h.dir, "token-seen"),
		"MERIDIAN_STUB=" + filepath.Join(h.dir, "meridian-stub"), "MERIDIAN_BIN=" + h.bin}, env...)
	err = cmd.Run()
	code := 0
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code = ee.ExitCode()
	} else if err != nil {
		h.t.Fatal(err)
	}
	calls, _ := os.ReadFile(h.log)
	return code, string(calls)
}

func (h *linuxHost) bootLog() string {
	b, _ := os.ReadFile(filepath.Join(h.dir, "bootstrap.log"))
	return string(b)
}

func TestLinuxBootstrapPreinstalledImage(t *testing.T) {
	h := newLinuxHost(t)
	h.preinstall()
	code, calls := h.run(bootstrap())
	if code != 0 {
		t.Fatalf("exit %d\ncalls:\n%s\nlog:\n%s", code, calls, h.bootLog())
	}
	conf := filepath.Join(h.dir, "etc", "meridian.json")
	for _, want := range []string{
		"meridian config example --role agent,edge --controller-url https://ctl.example.internal:7404",
		"meridian enroll --config " + conf + " --token-file /tmp/meridian-bootstrap.",
		" --name use-cloud-01",
		"systemctl enable meridian.service", "systemctl restart meridian.service",
	} {
		if !strings.Contains(calls, want) {
			t.Fatalf("missing %q in calls:\n%s", want, calls)
		}
	}
	if strings.Contains(calls, "dpkg") || strings.Contains(calls, "curl") {
		t.Fatalf("preinstalled image downloaded a package:\n%s", calls)
	}
	if seen, _ := os.ReadFile(filepath.Join(h.dir, "token-seen")); strings.TrimSpace(string(seen)) != bootToken {
		t.Fatalf("token file held %q", seen)
	}
	if _, err := os.Stat(conf); err != nil {
		t.Fatalf("configuration not written: %v", err)
	}
	if strings.Contains(h.bootLog()+calls, bootToken) {
		t.Fatal("token appeared in the log or on a command line")
	}
	// The private token directory is gone.
	for _, line := range strings.Split(calls, "\n") {
		if i := strings.Index(line, "--token-file "); i >= 0 {
			tok := strings.Fields(line[i+len("--token-file "):])[0]
			if _, err := os.Stat(filepath.Dir(tok)); !os.IsNotExist(err) {
				t.Fatalf("token dir %s left behind", filepath.Dir(tok))
			}
		}
	}
}

func TestLinuxBootstrapInstallsVerifiedPackage(t *testing.T) {
	content := "meridian-package-bytes"
	sum := sha256.Sum256([]byte(content))
	pkg := cloud.Package{OS: "linux", Arch: goArch(t), Format: "deb", URL: "https://pkg.example.internal/meridian_1.0_" + goArch(t) + ".deb", SHA256: hex.EncodeToString(sum[:])}
	h := newLinuxHost(t)
	code, calls := h.run(bootstrap(pkg), "PKG_CONTENT="+content)
	if code != 0 || !strings.Contains(calls, "curl "+pkg.URL) || !strings.Contains(calls, "roles=agent,edge url=https://ctl.example.internal:7404 nostart=1") ||
		!strings.Contains(calls, "meridian enroll") {
		t.Fatalf("exit %d\ncalls:\n%s\nlog:\n%s", code, calls, h.bootLog())
	}

	// A tampered download is refused before installing or enrolling.
	h = newLinuxHost(t)
	code, calls = h.run(bootstrap(pkg), "PKG_CONTENT=tampered")
	if code != 65 || strings.Contains(calls, "dpkg") || strings.Contains(calls, "enroll") || !strings.Contains(h.bootLog(), "checksum mismatch") {
		t.Fatalf("tampered: exit %d\ncalls:\n%s\nlog:\n%s", code, calls, h.bootLog())
	}

	// No Meridian and no matching package: fail clearly.
	h = newLinuxHost(t)
	code, _ = h.run(bootstrap())
	if code != 65 || !strings.Contains(h.bootLog(), "controller.cloud.packages has no linux") {
		t.Fatalf("no package: exit %d\nlog:\n%s", code, h.bootLog())
	}

	// A failed enroll exits 66 and still removes the token.
	h = newLinuxHost(t)
	h.preinstall()
	code, calls = h.run(bootstrap(), "ENROLL_EXIT=1")
	if code != 66 || strings.Contains(calls, "systemctl restart") {
		t.Fatalf("enroll failure: exit %d\ncalls:\n%s", code, calls)
	}
}

func goArch(t *testing.T) string {
	switch runtime.GOARCH {
	case "amd64", "arm64":
		return runtime.GOARCH
	}
	t.Skipf("unsupported arch %s", runtime.GOARCH)
	return ""
}

func TestWindowsBootstrapScript(t *testing.T) {
	pkg := cloud.Package{OS: "windows", Arch: "amd64", Format: "msi", URL: "https://pkg.example.internal/meridian.msi", SHA256: strings.Repeat("ab", 32)}
	ud, err := cloud.WindowsUserData(bootstrap(pkg, cloud.Package{OS: "linux", Arch: "amd64", Format: "deb", URL: "https://pkg.example.internal/m.deb", SHA256: strings.Repeat("cd", 32)}))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"<powershell>\n", "</powershell>\n", "$url = 'https://ctl.example.internal:7404'", "$roles = 'agent,edge'",
		"$pkgs['amd64'] = @('https://pkg.example.internal/meridian.msi', '" + strings.Repeat("ab", 32) + "')",
		"[IO.File]::WriteAllText($tok, '" + bootToken + "')", "'START_SERVICE=0'", "'--token-file', $tok", "Remove-Item -Recurse -Force -LiteralPath $dir"} {
		if !strings.Contains(ud, want) {
			t.Fatalf("missing %q in:\n%s", want, ud)
		}
	}
	if strings.Count(ud, bootToken) != 1 || strings.Contains(ud, "m.deb") {
		t.Fatalf("windows script:\n%s", ud)
	}
}

func TestBootstrapRejectsUnsafeInput(t *testing.T) {
	cases := map[string]func(b *cloud.Bootstrap){
		"http callback":      func(b *cloud.Bootstrap) { b.CallbackURL = "http://ctl.example:7404" },
		"quote in callback":  func(b *cloud.Bootstrap) { b.CallbackURL = "https://ctl.example:7404/'$(id)'" },
		"token with newline": func(b *cloud.Bootstrap) { b.Token = bootToken + "\nMERIDIAN_TOKEN_EOF\nreboot" },
		"controller role":    func(b *cloud.Bootstrap) { b.Roles = []apiv1.Role{apiv1.RoleController} },
		"odd node name":      func(b *cloud.Bootstrap) { b.NodeName = "a'; reboot; '" },
		"bad package": func(b *cloud.Bootstrap) {
			b.Packages = []cloud.Package{{OS: "linux", Arch: "amd64", Format: "deb", URL: "https://x/'a.deb", SHA256: strings.Repeat("ab", 32)}}
		},
	}
	for name, mut := range cases {
		b := bootstrap()
		mut(&b)
		if _, err := cloud.LinuxUserData(b); !cloud.IsPermanent(err) {
			t.Fatalf("%s: linux accepted (%v)", name, err)
		}
		if _, err := cloud.WindowsUserData(b); !cloud.IsPermanent(err) {
			t.Fatalf("%s: windows accepted (%v)", name, err)
		}
	}
}
