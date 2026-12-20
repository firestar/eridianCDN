package roles

import (
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/config"
	"eridian/internal/store"
)

func TestBuildOrderAndPrepare(t *testing.T) {
	cfg := config.Example(apiv1.AllRoles)
	cfg.DataDir = filepath.Join(t.TempDir(), "state")
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	svcs, err := Build(cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, s := range svcs {
		names = append(names, s.Name())
	}
	want := []string{"controller.store", "controller.auth", "controller.enroll", "controller.telemetry", "controller.link_policy", "controller.control", "controller.settings",
		"controller.listen", "controller.tenancy", "controller.remote_enroll", // card ST5: listen settings load before the listeners bind
		"controller.cloud", "controller.certificates", "controller.rollouts", "controller.ops", "controller.mcp", "controller.api", "controller.nodes",
		"node.enroll", "node.control", "agent.inventory", "agent.shares", "agent.transfer", "agent.actions", "agent.settings", "agent.peer", "lookup.routing", "lookup.http", "edge.origins", "edge.http",
		"node.settings"} // card ST3: the node settings applier starts last
	if len(names) != len(want) {
		t.Fatalf("services %v, want %v", names, want)
	}
	for i := range want {
		if names[i] != want[i] {
			t.Fatalf("services %v, want %v", names, want)
		}
	}

	if err := Prepare(cfg); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{ControllerDir, NodeDir} {
		fi, err := os.Stat(filepath.Join(cfg.DataDir, d))
		if err != nil || !fi.IsDir() {
			t.Fatalf("%s: %v", d, err)
		}
		if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o700 {
			t.Errorf("%s mode %v, want 0700", d, fi.Mode().Perm())
		}
	}
	if got, want := filepath.Dir(store.Path(cfg.DataDir)), filepath.Join(cfg.DataDir, ControllerDir); got != want {
		t.Errorf("store dir %s, want %s", got, want)
	}
}

func TestPrepareOnlyNeededDirs(t *testing.T) {
	cfg := config.Example([]apiv1.Role{apiv1.RoleEdge})
	cfg.DataDir = t.TempDir()
	if err := Prepare(cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(cfg.DataDir, ControllerDir)); !os.IsNotExist(err) {
		t.Error("edge-only node must not create controller state")
	}
}

func TestPrepareUnwritable(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("permission bits not enforced")
	}
	parent := t.TempDir()
	os.Chmod(parent, 0o500)
	defer os.Chmod(parent, 0o700)
	cfg := config.Example([]apiv1.Role{apiv1.RoleController})
	cfg.DataDir = filepath.Join(parent, "state")
	if err := Prepare(cfg); err == nil {
		t.Fatal("want error for unwritable data dir")
	}
}

// The edge serves from the agent's accepted share folders when both roles
// run in one process (card 11); an edge-only process has none.
func TestEdgeGetsAgentShares(t *testing.T) {
	for _, c := range []struct {
		roles []apiv1.Role
		warn  bool
	}{{[]apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge}, false}, {[]apiv1.Role{apiv1.RoleEdge}, true}} {
		cfg := config.Example(c.roles)
		cfg.DataDir = filepath.Join(t.TempDir(), "state")
		var buf strings.Builder
		if _, err := Build(cfg, slog.New(slog.NewTextHandler(&buf, nil))); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(buf.String(), "edge runs without the agent role"); got != c.warn {
			t.Errorf("roles %v: warning=%v, want %v", c.roles, got, c.warn)
		}
	}
}
