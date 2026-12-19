package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	apiv1 "meridian/api/v1"
	"meridian/internal/config"
	"meridian/internal/roles"
)

func TestIdentityIsStableAndAcceptorIsWired(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Example([]apiv1.Role{apiv1.RoleAgent})
	cfg.DataDir = filepath.Join(dir, "data")
	cfg.ControllerURL = "https://ctl.example.internal:7404"
	cfg.AcceptEnrollment = &config.AcceptEnrollment{Listen: "127.0.0.1:0", ControllerCA: "sha256:" + strings.Repeat("ab", 32)}
	b, _ := json.Marshal(cfg)
	path := filepath.Join(dir, "meridian.json")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	code, out1, errOut := run(t, "identity", "--config", path)
	if code != ExitOK || !regexp.MustCompile(`^sha256:[0-9a-f]{64}\n$`).MatchString(out1) {
		t.Fatalf("identity: %d %q %s", code, out1, errOut)
	}
	if _, out2, _ := run(t, "identity", "--config", path); out2 != out1 {
		t.Fatalf("fingerprint changed: %s vs %s", out1, out2)
	}
	loaded, err := config.Load(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	svcs, err := roles.Build(loaded, newLogger(os.Stderr, loaded.Log))
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, s := range svcs {
		found = found || s.Name() == "node.accept_enroll"
	}
	if !found {
		t.Fatal("accept_enrollment did not add node.accept_enroll")
	}
	ctl := config.Example([]apiv1.Role{apiv1.RoleController})
	ctl.DataDir = filepath.Join(dir, "ctl")
	b, _ = json.Marshal(ctl)
	_ = os.WriteFile(path, b, 0o600)
	if code, _, _ := run(t, "identity", "--config", path); code != ExitConfig {
		t.Fatalf("controller-only identity: %d", code)
	}
}
