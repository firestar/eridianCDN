package roles

import (
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/config"
	"eridian/internal/roles/agent"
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
		"controller.listen", "controller.reach_dialer", "controller.reach", // card PD1: controller-dialed nodes
		"controller.tenancy", "controller.remote_enroll", // card ST5: listen settings load before the listeners bind
		"controller.cloud", "controller.certificates", "controller.rollouts", "controller.ops", "controller.zone_dns", "controller.geoip", "controller.dns", "controller.dnsports", "controller.mcp",
		"controller.api", "controller.nodes",
		"node.enroll", "node.control", "node.geoip",
		"node.nameserver", // contract v48 (card D1): every node process; idle until the snapshot switches it on
		"agent.inventory", "agent.shares", "agent.reverse", "agent.transfer", "agent.actions", "agent.settings", "agent.peer", "lookup.routing", "lookup.http", "edge.access_logs", "edge.origins",
		"edge.cache_sync", // v42: agent+edge with a peer listener
		"edge.http",
		"edge.https",    // card PD6: idle without edge.tls_listen until the console sets listen.edge_tls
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

// TestLookupOnlyPeerListener (card PD3 gap): a lookup-only node with
// agent.listen opens the peer listener with the reversed-link service and
// advertises its peer address; without agent.listen the slot is idle
// (card PD3 gap 2) and nothing is advertised.
func TestLookupOnlyPeerListener(t *testing.T) {
	cfg := config.Example([]apiv1.Role{apiv1.RoleLookup})
	cfg.DataDir = filepath.Join(t.TempDir(), "state")
	cfg.Agent = &config.Agent{Listen: "127.0.0.1:7401", Advertise: "lookup.example.net:7401"}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	names := func() []string {
		svcs, err := Build(cfg, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, s := range svcs {
			out = append(out, s.Name())
		}
		return out
	}
	got := names()
	for _, w := range []string{"agent.reverse", "agent.peer", "lookup.routing"} {
		if !slices.Contains(got, w) {
			t.Errorf("lookup-only services %v lack %s", got, w)
		}
	}
	if slices.Contains(got, "agent.transfer") || slices.Contains(got, "agent.inventory") {
		t.Errorf("lookup-only node runs agent content services: %v", got)
	}
	if a := agent.PeerAddress(cfg); a != "lookup.example.net:7401" {
		t.Errorf("peer address %q", a)
	}
	bad := *cfg
	bad.Agent = &config.Agent{Advertise: "lookup.example.net:7401"}
	if err := bad.Validate(); err == nil || !strings.Contains(err.Error(), "agent.advertise") {
		t.Errorf("advertise without listen: %v", err)
	}
	// Card PD3 gap 2: without agent.listen the slot still exists (idle,
	// enabled from the console) but nothing is advertised.
	cfg.Agent = nil
	if got := names(); !slices.Contains(got, "agent.peer") || !slices.Contains(got, "agent.reverse") {
		t.Errorf("lookup without agent.listen lacks the idle peer slot: %v", got)
	}
	if a := agent.PeerAddress(cfg); a != "" {
		t.Errorf("peer address without listener %q", a)
	}
	// Agent nodes keep their own listener; no lookup peer slot.
	both := config.Example([]apiv1.Role{apiv1.RoleAgent, apiv1.RoleLookup})
	if agent.LookupPeerSlot(both) {
		t.Error("agent+lookup node got the lookup peer slot")
	}
}
