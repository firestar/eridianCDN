// Package agent wires the agent role: share indexing and replication on a
// node. The optional listener carries peer transfers (mutual TLS) and
// health.
//
// Inventory (05), enrollment (07), the control stream client (08), share
// memberships (09) and replication (10) are wired below.
package agent

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/buildinfo"
	"eridian/internal/config"
	"eridian/internal/control"
	"eridian/internal/enroll"
	"eridian/internal/hoststat"
	"eridian/internal/httpapi"
	"eridian/internal/inventory"
	"eridian/internal/lifecycle"
	"eridian/internal/listenslot"
	"eridian/internal/nodeactions"
	"eridian/internal/shares"
	"eridian/internal/transfer"
)

// nodeDir mirrors roles.NodeDir (importing roles here would be a cycle).
const nodeDir = "node"

// Services returns the agent's lifecycle services. The node enrollment
// client is shared by every node role; roles.Build adds it once.
func Services(cfg *config.Config, log *slog.Logger) []lifecycle.Service {
	svcs := []lifecycle.Service{Inventory(cfg, log)}
	if cfg.Agent.Listen != "" {
		health := httpapi.NewHealth(apiv1.RoleAgent)
		mux := http.NewServeMux()
		mux.Handle("GET /healthz", health)
		// Card ST5: a slot, so the address can move as a trial.
		svcs = append(svcs, listenslot.NewHTTP(&httpapi.Server{Label: "agent.peer", Addr: cfg.Agent.Listen, Handler: mux, Health: health, Logger: log},
			apiv1.NodeKeyListenAgent))
	}
	return svcs
}

// LookupPeer is the peer listener of a lookup-only node (card PD3 gap:
// agent.listen without the agent role). It carries /healthz and the
// accepting endpoint of reversed links (apiv1.PeerReversePath), so a
// cloud lookup reads the status and index of LAN edges it cannot dial
// over the connections those edges open to it. The node holds no content:
// no share endpoints. Every lookup-only node gets the slot (card PD3 gap
// 2): without agent.listen it starts idle and binds once the console's
// "Peer listener" setting (listen.agent) gives it an address. Returns
// nil, nil for nodes with the agent role or without the lookup role.
func LookupPeer(cfg *config.Config, ec *enroll.Client, ctl *control.Agent, log *slog.Logger) (*transfer.Reverse, []lifecycle.Service) {
	if !LookupPeerSlot(cfg) {
		return nil, nil
	}
	var addr string
	if cfg.HasPeerListener() {
		addr = cfg.Agent.Listen
	}
	rev := &transfer.Reverse{Creds: ec, Snapshots: ctl, Log: log.With("component", "reverse")}
	health := httpapi.NewHealth(apiv1.RoleLookup)
	mux := rev.PeerMux(health)
	// Plain HTTP stays for /healthz; /peer/v1 refuses requests without TLS.
	slot := listenslot.NewHTTP(&httpapi.Server{Label: "agent.peer", Addr: addr, Handler: mux, Health: health, Logger: log,
		TLSConfig: transfer.ServerTLS(ec), AllowPlain: true}, apiv1.NodeKeyListenAgent)
	slot.Slot.Idle = true
	return rev, []lifecycle.Service{rev, slot}
}

// LookupPeerSlot reports whether the node runs the lookup peer listener
// slot (lookup role without the agent role), bound or idle.
func LookupPeerSlot(cfg *config.Config) bool {
	return cfg.Has(apiv1.RoleLookup) && !cfg.Has(apiv1.RoleAgent)
}

// Inventory returns the node-local inventory service for the configured
// share roots; its index lives at <data_dir>/node/inventory.db.
func Inventory(cfg *config.Config, log *slog.Logger) *inventory.Service {
	roots := make([]inventory.Root, 0, len(cfg.Agent.Roots))
	for _, r := range cfg.Agent.Roots {
		roots = append(roots, inventory.Root{ShareID: r.ShareID, Path: r.Path})
	}
	return &inventory.Service{
		IndexPath: filepath.Join(cfg.DataDir, nodeDir, inventory.IndexFile),
		Roots:     roots,
		Interval:  time.Duration(cfg.Agent.ScanInterval),
		Log:       log.With("component", "inventory"),
	}
}

// SharesStateFile records the folders a node accepted, inside
// <data_dir>/node.
const SharesStateFile = "shares.json"

// Shares returns the node's membership manager ("agent.shares"): it
// validates the folders of the memberships in ctl's snapshot, feeds the
// accepted ones (plus agent.roots) to inv and reports their states in
// ctl's heartbeats.
func Shares(cfg *config.Config, ctl *control.Agent, inv *inventory.Service, log *slog.Logger) *shares.Node {
	n := &shares.Node{DataDir: cfg.DataDir, Static: inv.Roots, Snapshots: ctl, Nudge: ctl.Nudge,
		StateFile: filepath.Join(cfg.DataDir, nodeDir, SharesStateFile), Log: log.With("component", "shares"),
		// Files written through the controller (contract v45) are
		// rescanned at once.
		Touched: inv.Touch,
		// Lists and downloads through the controller (contract v46) serve
		// what the index holds.
		Index: inv.Index}
	inv.Source = n
	ctl.ShareReports = n.Reports
	ctl.ShareFileOps, ctl.ShareFileRead = n.FileOp, n.ReadFile
	ctl.AddProbe(n.Probe)
	return n
}

// Enrollment returns the node's enrollment client; its identity lives in
// <data_dir>/node/identity.
func Enrollment(cfg *config.Config, log *slog.Logger) *enroll.Client {
	return enroll.NewClient(filepath.Join(cfg.DataDir, nodeDir, enroll.IdentityDir), ControllerURL(cfg), log.With("component", "enroll"))
}

// Control returns the node's control stream client ("node.control"),
// shared by every node role like the enrollment client it authenticates
// with; its state lives in <data_dir>/node/control.
func Control(cfg *config.Config, ec *enroll.Client, log *slog.Logger) *control.Agent {
	var roles []apiv1.Role
	for _, r := range cfg.Roles {
		if r != apiv1.RoleController {
			roles = append(roles, r)
		}
	}
	a := control.NewAgent(ec, filepath.Join(cfg.DataDir, nodeDir, control.Dir), buildinfo.Version(), roles, log.With("component", "control"))
	a.PeerAddress = PeerAddress(cfg)
	a.Listeners = Listeners(cfg)
	// Utilization gauge of the data directory's filesystem (card 35), and
	// host CPU and memory (v25 console; omitted where unmeasurable).
	dataDir := cfg.DataDir
	host := &hoststat.Sampler{}
	a.AddTelemetry(func(t *apiv1.TelemetryReport) {
		if free, total, err := transfer.DiskUsage(dataDir); err == nil && total > 0 {
			t.Disk = &apiv1.DiskGauge{FreeBytes: min(free, total), TotalBytes: total}
		}
		if cpu, mem := host.Sample(); cpu != nil || mem != nil {
			t.Host = &apiv1.HostGauge{CPURatio: cpu, MemRatio: mem}
		}
	})
	return a
}

// PeerAddress is the peer listener address the node advertises:
// agent.advertise, else agent.listen when its host is specific, else
// ":port" (the controller substitutes the address the node connects from).
// Empty without a peer listener (agent nodes, and lookup-only nodes with
// agent.listen, card PD3 gap).
func PeerAddress(cfg *config.Config) string {
	if !cfg.HasPeerListener() {
		return ""
	}
	if cfg.Agent.Advertise != "" {
		return cfg.Agent.Advertise
	}
	return advertised(cfg.Agent.Listen)
}

// Advertised is the heartbeat form of a listen address: listen when its
// host is specific, else ":port" (card ST5: listeners that moved).
func Advertised(listen string) string { return advertised(listen) }

// advertised is listen when its host is specific, else ":port".
func advertised(listen string) string {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return ""
	}
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		return ":" + port
	}
	return net.JoinHostPort(host, port)
}

// Listeners are the client-facing listeners the node reports in
// heartbeats (card 17): lookup.listen, edge.listen and edge.tls_listen,
// like PeerAddress with ":port" for unspecified hosts.
func Listeners(cfg *config.Config) []apiv1.NodeListener {
	var out []apiv1.NodeListener
	add := func(kind apiv1.NodeListenerKind, listen string) {
		if a := advertised(listen); listen != "" && a != "" {
			out = append(out, apiv1.NodeListener{Kind: kind, Address: a})
		}
	}
	if cfg.Has(apiv1.RoleLookup) && cfg.Lookup != nil {
		add(apiv1.NodeListenerLookupHTTP, cfg.Lookup.Listen)
	}
	if cfg.Has(apiv1.RoleEdge) && cfg.Edge != nil {
		add(apiv1.NodeListenerEdgeHTTP, cfg.Edge.Listen)
		add(apiv1.NodeListenerEdgeHTTPS, cfg.Edge.TLSListen)
	}
	return out
}

// Transfer adds replication (card 10) to the agent services svcs: the
// "agent.transfer" replicator right after the share manager sn (so it
// stops before shares and inventory) and the peer endpoints, over mutual
// TLS with the node certificate, on the "agent.peer" listener. extra
// registers further peer endpoints on that listener (card 13 lookups).
// rev (card PD3, optional) carries reversed peer links: its accepting
// endpoint joins the peer listener, it serves that listener's endpoints
// over the connections it opens, and the replicator pulls through it.
func Transfer(cfg *config.Config, ec *enroll.Client, ctl *control.Agent, inv *inventory.Service, sn *shares.Node, svcs []lifecycle.Service, rev *transfer.Reverse, log *slog.Logger, extra ...func(*http.ServeMux)) []lifecycle.Service {
	rep := &transfer.Replicator{Creds: ec, Snapshots: ctl, Shares: sn, Inventory: inv, Reverse: rev,
		StatePath: filepath.Join(cfg.DataDir, nodeDir, transfer.StateFile), Log: log.With("component", "transfer")}
	if t := cfg.Agent.Transfer; t != nil {
		rep.Concurrency, rep.MinFree = t.Concurrency, t.MinFreeBytes
	}
	ctl.AddProbe(rep.Probe)
	// Heartbeats carry the placement figures (card 12) and conflicts,
	// retained versions and action outcomes (card 24) with each report.
	ctl.ShareReports = rep.Reports(sn.Reports)
	// Only a caught-up member lists files for the whole share (v46).
	sn.Synced = rep.Synced
	rep.Nudge = ctl.Nudge
	// Replication counters and directional link observations (card 35).
	ctl.AddTelemetry(func(t *apiv1.TelemetryReport) {
		rc, links := rep.Telemetry()
		t.Replication, t.Links = &rc, links
	})
	acts := Actions(cfg, ctl, inv, rep, log)
	out := make([]lifecycle.Service, 0, len(svcs)+2)
	for _, s := range svcs {
		if ls, ok := s.(*listenslot.Service); ok && ls.Template != nil && ls.Template.Label == "agent.peer" {
			hs := ls.Template
			mux := http.NewServeMux()
			mux.Handle("GET /healthz", hs.Health)
			(&transfer.Server{Creds: ec, Shares: sn, Inventory: inv, Log: log.With("component", "transfer")}).Routes(mux)
			for _, f := range extra {
				f(mux)
			}
			if rev != nil {
				rev.Routes(mux)
				rev.Handler = mux
			}
			// Plain HTTP stays for /healthz (load balancers, before
			// enrollment); /peer/v1 refuses requests without TLS.
			hs.Handler, hs.TLSConfig, hs.AllowPlain = mux, transfer.ServerTLS(ec), true
		}
		out = append(out, s)
		if s == lifecycle.Service(sn) {
			// The action runner stops before the replicator it drives; the
			// settings applier (card 42b) before both.
			if rev != nil {
				out = append(out, rev) // stops after the replicator using it
			}
			out = append(out, rep, acts, Settings(ctl, inv, log))
		}
	}
	return out
}

// SnapshotSource is the applied cluster snapshot (control.Agent).
type SnapshotSource interface {
	Snapshot() (apiv1.ClusterSnapshot, bool)
	Changed() <-chan struct{}
}

// Settings returns "agent.settings" (card 42b): it applies the node's
// resolved agent settings that live outside the control stream and the
// replicator — the full inventory scan interval (0: agent.scan_interval).
// The replicator applies the transfer cap and the control stream the
// report interval themselves.
func Settings(ctl SnapshotSource, inv *inventory.Service, log *slog.Logger) lifecycle.Service {
	return lifecycle.Func{N: "agent.settings", F: func(ctx context.Context) error {
		last := time.Duration(-1)
		for {
			ch := ctl.Changed()
			var d time.Duration
			if snap, ok := ctl.Snapshot(); ok && snap.Node.Membership == apiv1.MembershipApproved && snap.Agent != nil && snap.Agent.Validate() == nil {
				d = time.Duration(snap.Agent.ScanIntervalMinutes) * time.Minute
			}
			if d != last {
				inv.SetInterval(d)
				if last >= 0 || d > 0 {
					log.Info("inventory scan interval set", "interval", inv.ScanInterval().String(), "from_controller", d > 0)
				}
				last = d
			}
			select {
			case <-ctx.Done():
				return nil
			case <-ch:
			}
		}
	}}
}

// ActionsStateFile holds node action outcomes, inside <data_dir>/node.
const ActionsStateFile = nodeactions.StateFile

// Actions returns the node's automation action runner ("agent.actions",
// card 37b): redial, alternate path and throttle act on rep's peer
// links, rescan on inv; outcomes ride ctl's heartbeats, which then
// advertise apiv1.CapabilityNodeActions.
func Actions(cfg *config.Config, ctl *control.Agent, inv *inventory.Service, rep *transfer.Replicator, log *slog.Logger) *nodeactions.Runner {
	r := &nodeactions.Runner{Snapshots: ctl, StatePath: filepath.Join(cfg.DataDir, nodeDir, ActionsStateFile),
		Ready: []<-chan struct{}{rep.Ready(), inv.Ready()}, Nudge: ctl.Nudge, Log: log.With("component", "actions"),
		Handlers: nodeactions.Handlers{Redial: rep.Redial, AlternatePath: rep.AvoidPeer, Throttle: rep.ThrottlePeer,
			Rescan: func() (string, error) {
				n, err := inv.Rescan("")
				if err != nil {
					return "", err
				}
				return fmt.Sprintf("full inventory rescan of %d share(s) started", n), nil
			}}}
	ctl.NodeActionResults = r.Results
	return r
}

// InventoryProbe reports the inventory as failing until its index is open.
func InventoryProbe(inv *inventory.Service) control.Probe {
	return func(context.Context) apiv1.HealthCheck {
		select {
		case <-inv.Ready():
			return apiv1.HealthCheck{Name: "inventory", Status: apiv1.StatusOK}
		default:
			return apiv1.HealthCheck{Name: "inventory", Status: apiv1.StatusFailing, Message: "inventory index is not open"}
		}
	}
}

// ControllerURL is controller_url, or for a controller in the same process
// its node listener on loopback.
func ControllerURL(cfg *config.Config) string {
	if cfg.ControllerURL != "" {
		return cfg.ControllerURL
	}
	if cfg.Controller == nil || cfg.Controller.NodeListen == "" {
		return ""
	}
	host, port, err := net.SplitHostPort(cfg.Controller.NodeListen)
	if err != nil {
		return ""
	}
	switch ip := net.ParseIP(host); {
	case host == "" || (ip != nil && ip.IsUnspecified() && ip.To4() != nil):
		host = "127.0.0.1"
	case ip != nil && ip.IsUnspecified():
		host = "::1"
	}
	return "https://" + net.JoinHostPort(host, port)
}
