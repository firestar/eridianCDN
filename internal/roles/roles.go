// Package roles turns a validated configuration into the lifecycle services
// for each enabled role, in canonical start order (controller, agent, lookup,
// edge). Shutdown runs in reverse, so edges drain before the agent and the
// controller stops last.
package roles

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"

	apiv1 "meridian/api/v1"
	"meridian/internal/config"
	"meridian/internal/control"
	"meridian/internal/enroll"
	"meridian/internal/inventory"
	"meridian/internal/lifecycle"
	"meridian/internal/publish"
	"meridian/internal/roles/agent"
	"meridian/internal/roles/controller"
	"meridian/internal/roles/edge"
	"meridian/internal/roles/lookup"
	"meridian/internal/routing"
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

// Build returns the services for every enabled role. Node processes (agent,
// lookup, edge) also get one "node.enroll" service that keeps the node
// identity current and one "node.control" service holding the control
// stream; both start before the node roles and stop after them.
func Build(cfg *config.Config, log *slog.Logger) ([]lifecycle.Service, error) {
	var (
		out []lifecycle.Service
		ctl *control.Agent
		ec  *enroll.Client
		// local is the agent's share folders; the edge serves from them.
		local publish.LocalShares
		// lookups answers zone lookups on the agent peer listener about
		// this node's edge (card 13).
		lookups *routing.EdgeServer
	)
	nlog := log.With("role", "node")
	if cfg.Has(apiv1.RoleAgent) || cfg.Has(apiv1.RoleLookup) || cfg.Has(apiv1.RoleEdge) {
		ec = agent.Enrollment(cfg, nlog)
	}
	for _, r := range apiv1.AllRoles {
		if !cfg.Has(r) {
			continue
		}
		rlog := log.With("role", string(r))
		if r != apiv1.RoleController && ctl == nil {
			ctl = agent.Control(cfg, ec, nlog)
			out = append(out, lifecycle.Func{N: "node.enroll", F: ec.Run}, ctl)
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
					svcs = agent.Transfer(cfg, ec, ctl, inv, sn, svcs, rlog, lookups.Routes)
					break
				}
			}
		case apiv1.RoleLookup:
			svcs = lookup.Services(cfg, ctl, ec, rlog)
		case apiv1.RoleEdge:
			svcs = edge.Services(cfg, ctl, local, lookups, rlog)
		}
		out = append(out, svcs...)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no services for roles %v", cfg.Roles)
	}
	return out, nil
}
