// Package roles turns a validated configuration into the lifecycle services
// for each enabled role, in canonical start order (controller, agent, lookup,
// edge). Shutdown runs in reverse, so edges drain before the agent and the
// controller stops last.
package roles

import (
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/config"
	"eridian/internal/control"
	"eridian/internal/enroll"
	"eridian/internal/geoip"
	"eridian/internal/inventory"
	"eridian/internal/lifecycle"
	"eridian/internal/logx"
	"eridian/internal/nameserver"
	"eridian/internal/nodesettings"
	"eridian/internal/publish"
	"eridian/internal/reach"
	"eridian/internal/roles/agent"
	"eridian/internal/roles/controller"
	"eridian/internal/roles/edge"
	"eridian/internal/roles/lookup"
	"eridian/internal/routing"
	"eridian/internal/transfer"
)

// Data directory layout under config.DataDir. Owners: controller state
// (card 03 store), node identity and indexes (cards 05, 07).
const (
	ControllerDir = "controller"
	NodeDir       = "node"
)

// Prepare creates the data directories the enabled roles need with
// owner-only permissions and verifies they are writable.
func Prepare(cfg *config.Config) error {
	var dirs []string
	if cfg.Has(apiv1.RoleController) {
		dirs = append(dirs, filepath.Join(cfg.DataDir, ControllerDir))
	}
	if cfg.Has(apiv1.RoleAgent) || cfg.Has(apiv1.RoleLookup) || cfg.Has(apiv1.RoleEdge) {
		dirs = append(dirs, filepath.Join(cfg.DataDir, NodeDir))
	}
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return fmt.Errorf("data directory: %w", err)
		}
		f, err := os.CreateTemp(d, ".probe-*")
		if err != nil {
			return fmt.Errorf("data directory %s is not writable: %w", d, err)
		}
		name := f.Name()
		f.Close()
		os.Remove(name)
	}
	return nil
}

// Live are process-wide targets of delivered node settings (card ST3):
// the log switch (log.level/log.format) and the shutdown timeout in
// seconds (shutdown_timeout_seconds; 0: the file's). Both optional.
type Live struct {
	Logs     *logx.Switch
	Shutdown *atomic.Int64
}

// Build returns the services for every enabled role. Node processes (agent,
// lookup, edge) also get one "node.enroll" service that keeps the node
// identity current and one "node.control" service holding the control
// stream; both start before the node roles and stop after them, plus the
// "node.settings" applier (card ST3) last.
func Build(cfg *config.Config, log *slog.Logger, live ...Live) ([]lifecycle.Service, error) {
	var (
		out []lifecycle.Service
		ctl *control.Agent
		ec  *enroll.Client
		ap  *nodesettings.Applier
		// local is the agent's share folders; the edge serves from them.
		local publish.LocalShares
		// lookups answers zone lookups on the agent peer listener about
		// this node's edge (card 13).
		lookups *routing.EdgeServer
		// rev carries reversed peer links (card PD3) on a node with a peer
		// listener: replication and lookup reads use it.
		rev *transfer.Reverse
		// colo hands the lookup to the edge listeners on a node running
		// both roles, so zone hostnames work on the edge's 80/443.
		colo *routing.Colocated
		// geo is the node's IP geolocation database, one for lookup (global
		// zones) and edge (country rules).
		geo *geoip.Node
		// cacheSync pushes proxy fills between edges over the agent peer
		// listener (v42); nil without the agent and edge roles or listener.
		cacheSync *publish.CacheSync
	)
	if cfg.Has(apiv1.RoleLookup) && cfg.Has(apiv1.RoleEdge) {
		colo = &routing.Colocated{}
	}
	nlog := log.With("role", "node")
	// Card PD1: a node the controller dials holds its controller-opened
	// connections in pool.
	var pool *reach.Pool
	if cfg.Has(apiv1.RoleAgent) || cfg.Has(apiv1.RoleLookup) || cfg.Has(apiv1.RoleEdge) {
		ec = agent.Enrollment(cfg, nlog)
		if cfg.ControlListener != nil {
			pool = reach.NewPool()
			ec.Reverse = pool
		}
	}
	for _, r := range apiv1.AllRoles {
		if !cfg.Has(r) {
			continue
		}
		rlog := log.With("role", string(r))
		if r != apiv1.RoleController && ctl == nil {
			ctl = agent.Control(cfg, ec, nlog)
			if pool != nil {
				// Card PD1: the control listener and enrollment over the
				// controller's connection; the snapshot sets the mode.
				ctl.ControlListen = agent.Advertised(cfg.ControlListener.Listen)
				ctl.ReachMode = pool.SetMode
				ctl.LoadReachMode()
				out = append(out, &reach.Listener{Addr: cfg.ControlListener.Listen, ControllerCA: cfg.ControlListener.ControllerCA,
					Identity: ec, Pool: pool, Logger: nlog.With("component", "control_listener")},
					&reach.Enroller{Client: ec, Pool: pool, ControllerCA: cfg.ControlListener.ControllerCA,
						Info: func() (enroll.EnrollInfo, error) { return agent.NodeInfo(cfg, "") }, Logger: nlog.With("component", "reach_enroll")})
			}
			out = append(out, lifecycle.Func{N: "node.enroll", F: ec.Run}, ctl)
			if cfg.Has(apiv1.RoleLookup) || cfg.Has(apiv1.RoleEdge) {
				geo = &geoip.Node{Snapshots: ctl, Fetch: ctl.FetchGeoIP, Dir: filepath.Join(cfg.DataDir, NodeDir, "geoip"),
					Changed: ctl.Nudge, Log: nlog.With("component", "geoip")}
				out = append(out, geo)
			}
			// Contract v48 (card D1): every node process can be a
			// nameserver; the snapshot switches it on and moves it.
			ns := &nameserver.Node{Snapshots: ctl, Fetch: ctl.FetchDNSZone, Dir: filepath.Join(cfg.DataDir, NodeDir, "dns"),
				Contact: func() time.Time { return ctl.Status().LastContact }, Changed: ctl.Nudge, Log: nlog.With("component", "nameserver")}
			// Card B11: servers whose only filter is Eridian's own
			// firewall get the switch written for the root-only unit.
			ns.HostFirewall = hostFirewallFlag(filepath.Join(cfg.DataDir, NodeDir, "hostfw-dns"), nlog.With("component", "host_firewall"))
			ctl.NameserverReport = ns.Report
			out = append(out, ns)
			// Card ST3: the file's node settings are reported as seeds and
			// delivered values are applied live.
			report := nodesettings.Report(cfg, nil)
			ctl.Config = func() *apiv1.NodeConfigReport { return report }
			ap = &nodesettings.Applier{Snapshots: ctl, Log: nlog.With("component", "node_settings")}
			// Card ST5: listener addresses move as trials.
			ap.Listeners = nodesettings.NewListeners(filepath.Join(cfg.DataDir, NodeDir), nlog.With("component", "listeners"))
			ctl.ListenTrials = ap.Listeners.Reports
			for _, l := range live {
				ap.Logs, ap.Shutdown = l.Logs, l.Shutdown
			}
			if fp := agent.PeerAddress(cfg); fp != "" {
				ap.PeerAddress, ap.FilePeerAddress = ctl.SetPeerAddress, fp
			}
			if cfg.AcceptEnrollment != nil {
				// Preinstalled node waiting for a controller push (card 22).
				out = append(out, agent.Acceptor(cfg, ec, nlog))
			}
		}
		var svcs []lifecycle.Service
		switch r {
		case apiv1.RoleController:
			if cfg.Has(apiv1.RoleAgent) {
				// Single-host setup: the wizard enrolls this process's agent.
				svcs = controller.ServicesWith(cfg, rlog, ec)
			} else {
				svcs = controller.Services(cfg, rlog)
			}
		case apiv1.RoleAgent:
			svcs = agent.Services(cfg, rlog)
			for i, s := range svcs {
				if inv, ok := s.(*inventory.Service); ok {
					ctl.AddProbe(agent.InventoryProbe(inv))
					sn := agent.Shares(cfg, ctl, inv, rlog)
					local = sn // the edge serves from these folders (card 11)
					svcs = slices.Insert(svcs, i+1, lifecycle.Service(sn))
					// Replication between share peers (card 10) plus the
					// replica index and status lookups read (card 13).
					lookups = &routing.EdgeServer{Creds: ec, Snapshots: ctl, Inventory: inv,
						Log: rlog.With("component", "routing")}
					routes := []func(*http.ServeMux){lookups.Routes}
					if cfg.Agent.Listen != "" {
						rev = &transfer.Reverse{Creds: ec, Snapshots: ctl, Log: rlog.With("component", "reverse")}
						if cfg.Has(apiv1.RoleEdge) {
							// Cache sync (v42): edges with a peer listener push
							// proxy fills to the service's other edges.
							cacheSync = &publish.CacheSync{Creds: ec, Snapshots: ctl, Reverse: rev,
								Log: log.With("role", string(apiv1.RoleEdge), "component", "cache_sync")}
							routes = append(routes, cacheSync.Routes)
						}
					}
					svcs = agent.Transfer(cfg, ec, ctl, inv, sn, svcs, rev, rlog, routes...)
					break
				}
			}
		case apiv1.RoleLookup:
			// Card PD3 gap: a lookup-only node with agent.listen accepts
			// the reversed connections of edges it cannot dial.
			lrev, peer := agent.LookupPeer(cfg, ec, ctl, rlog)
			if lrev != nil {
				rev = lrev
			}
			svcs = append(peer, lookup.Services(cfg, ctl, ec, rev, colo, geo, rlog)...)
		case apiv1.RoleEdge:
			svcs = edge.Services(cfg, ctl, local, lookups, cacheSync, colo, geo, rlog, ap)
		}
		out = append(out, svcs...)
	}
	if ap != nil {
		// Card ST5: node listeners move as trials; register every slot.
		registerListeners(cfg, ctl, ap, out)
		// Node settings (card ST3) apply after every role is wired.
		out = append(out, ap)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no services for roles %v", cfg.Roles)
	}
	return out, nil
}
