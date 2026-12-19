package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The Linux package postinst relies on `config example --role/--listen/
// --controller-url` writing a valid config and `setup-url` reading it back.
func TestPackageConfigAndSetupURL(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, args ...string) string {
		code, out, errOut := run(t, append([]string{"config", "example"}, args...)...)
		if code != ExitOK {
			t.Fatalf("example %v: %d %s", args, code, errOut)
		}
		p := filepath.Join(dir, name)
		cfg := strings.ReplaceAll(out, `"/var/lib/meridian"`, `"`+filepath.ToSlash(filepath.Join(dir, "data"))+`"`)
		if err := os.WriteFile(p, []byte(cfg), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	p := write("ctl.json", "--role", "controller", "--listen", "127.0.0.1:7500")
	if code, out, _ := run(t, "setup-url", "--config", p); code != ExitOK || out != "http://127.0.0.1:7500/\n" {
		t.Fatalf("setup-url: %d %q", code, out)
	}

	p = write("any.json", "--role", "controller", "--listen", "0.0.0.0:7501")
	host, _ := os.Hostname()
	if code, out, _ := run(t, "setup-url", "--config", p); code != ExitOK || out != "http://"+host+":7501/\n" {
		t.Fatalf("wildcard setup-url: %d %q", code, out)
	}

	p = write("node.json", "--role", "agent,edge", "--controller-url", "https://ctl.example.invalid:7404")
	if code, out, _ := run(t, "config", "validate", "--config", p); code != ExitOK || !strings.Contains(out, "agent,edge") {
		t.Fatalf("node validate: %d %q", code, out)
	}
	if b, _ := os.ReadFile(p); !strings.Contains(string(b), "ctl.example.invalid:7404") {
		t.Fatalf("controller_url missing: %s", b)
	}
	if code, _, errOut := run(t, "setup-url", "--config", p); code != ExitConfig || !strings.Contains(errOut, "no controller role") {
		t.Fatalf("node setup-url: %d %q", code, errOut)
	}
}
