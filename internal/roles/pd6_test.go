package roles

import (
	"log/slog"
	"path/filepath"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/config"
	"eridian/internal/listenslot"
)

// TestEdgeHTTPSSlotIdle (card PD6): an edge without edge.tls_listen (every
// server the controller installs, e.g. cloud edges) still gets the HTTPS
// listener slot, idle, so the console's per-server listen.edge_tls turns
// HTTPS on; with a file value it binds that address as before.
func TestEdgeHTTPSSlotIdle(t *testing.T) {
	for _, tlsListen := range []string{"", "127.0.0.1:0"} {
		cfg := config.Example([]apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge})
		cfg.DataDir = filepath.Join(t.TempDir(), "state")
		cfg.Edge.TLSListen = tlsListen
		if err := cfg.Validate(); err != nil {
			t.Fatal(err)
		}
		svcs, err := Build(cfg, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}
		var slot *listenslot.Service
		for _, s := range svcs {
			if ls, ok := s.(*listenslot.Service); ok && ls.Key == apiv1.NodeKeyListenEdgeTLS {
				slot = ls
			}
		}
		if slot == nil || !slot.Slot.Idle || slot.File != tlsListen {
			t.Fatalf("tls_listen %q: edge.https slot %+v", tlsListen, slot)
		}
	}
}
