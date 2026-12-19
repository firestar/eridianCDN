package cli

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/config"
	"meridian/internal/control"
	"meridian/internal/enroll"
	"meridian/internal/roles"
	"meridian/internal/roles/agent"
)

// NodeStatus is `meridian node status --json`: the node's local view of
// its enrollment, read from <data_dir>/node without contacting anyone.
type NodeStatus struct {
	Ready         bool                  `json:"ready"` // approved with a valid certificate
	Enrolled      bool                  `json:"enrolled"`
	NodeID        string                `json:"node_id,omitempty"`
	Membership    apiv1.MembershipState `json:"membership,omitempty"`
	Delivery      apiv1.DeliveryState   `json:"delivery,omitempty"`
	Fingerprint   string                `json:"fingerprint,omitempty"`
	ControllerURL string                `json:"controller_url,omitempty"`
	CAPin         string                `json:"ca_pin,omitempty"`
	CertNotAfter  *time.Time            `json:"certificate_not_after,omitempty"`
	Snapshot      uint64                `json:"snapshot_revision,omitempty"` // last applied cluster state
	Next          string                `json:"next,omitempty"`              // what to do next, when not ready
}

func nodeStatus(cfg *config.Config, c *enroll.Client) (NodeStatus, error) {
	var out NodeStatus
	if err := c.Load(); err != nil {
		return out, err
	}
	out.ControllerURL = agent.ControllerURL(cfg)
	st, ok := c.State()
	if !ok {
		out.Next = "not enrolled: run `meridian enroll --token <invitation token>` with an invitation from the console"
		return out, nil
	}
	out.Enrolled, out.NodeID, out.Membership, out.Delivery = true, st.NodeID, st.Membership, st.Delivery
	out.Fingerprint, out.CAPin = st.Fingerprint, st.CAPin
	if st.ControllerURL != "" {
		out.ControllerURL = st.ControllerURL
	}
	cert := c.Certificate()
	if cert != nil {
		t := cert.NotAfter.UTC()
		out.CertNotAfter = &t
	}
	ag := control.NewAgent(c, filepath.Join(cfg.DataDir, roles.NodeDir, control.Dir), "", nil, nil)
	if snap, ok := ag.Snapshot(); ok {
		out.Snapshot = snap.Revision
	}
	switch {
	case st.Membership == apiv1.MembershipPending:
		out.Next = "awaiting approval: confirm fingerprint " + st.Fingerprint + " in the console; the running service collects its certificate within 15s"
	case st.Membership == apiv1.MembershipRevoked || st.Membership == apiv1.MembershipDecommissioned:
		out.Next = "identity " + string(st.Membership) + ": enroll again with `meridian enroll --force --token <new invitation>`"
	case cert == nil:
		out.Next = "approved, no certificate yet: start (or restart) the meridian service; it fetches one from the controller"
	case !time.Now().Before(cert.NotAfter):
		out.Next = "certificate expired: start the meridian service; it renews by proving its key to the controller"
	default:
		out.Ready = true
		if out.Snapshot == 0 {
			out.Next = "no cluster state received yet: check that the service runs and reaches " + out.ControllerURL
		}
	}
	return out, nil
}

// cmdNode implements `meridian node status`. Exit 0 when the node is
// approved with a valid certificate, 1 otherwise.
func (a *App) cmdNode(args []string) int {
	if len(args) == 0 || args[0] != "status" {
		fmt.Fprintln(a.Stderr, "meridian node: want status")
		return ExitUsage
	}
	fs := a.newFlags("node status")
	path := fs.String("config", DefaultConfigPath(), "configuration file")
	asJSON := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args[1:]); err != nil || fs.NArg() > 0 {
		return ExitUsage
	}
	cfg, err := config.Load(*path, nil)
	if err != nil {
		fmt.Fprintln(a.Stderr, err)
		return ExitConfig
	}
	if !(cfg.Has(apiv1.RoleAgent) || cfg.Has(apiv1.RoleLookup) || cfg.Has(apiv1.RoleEdge)) {
		fmt.Fprintln(a.Stderr, "meridian node status: configuration has no node role (agent, lookup or edge)")
		return ExitConfig
	}
	ns, err := nodeStatus(cfg, agent.Enrollment(cfg, newLogger(a.Stderr, cfg.Log)))
	if err != nil {
		fmt.Fprintf(a.Stderr, "meridian node status: %v\n", err)
		return ExitError
	}
	if *asJSON {
		enc := json.NewEncoder(a.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(ns)
	} else {
		w := a.Stdout
		if !ns.Enrolled {
			fmt.Fprintln(w, "Enrolled:     no")
		} else {
			fmt.Fprintf(w, "Node:         %s (membership %s, delivery %s)\n", ns.NodeID, ns.Membership, ns.Delivery)
			fmt.Fprintf(w, "Fingerprint:  %s\n", ns.Fingerprint)
		}
		if ns.ControllerURL != "" {
			fmt.Fprintf(w, "Controller:   %s\n", ns.ControllerURL)
		}
		if ns.CertNotAfter != nil {
			fmt.Fprintf(w, "Certificate:  valid until %s\n", ns.CertNotAfter.Format(time.RFC3339))
		}
		if ns.Snapshot > 0 {
			fmt.Fprintf(w, "Cluster:      state revision %d applied\n", ns.Snapshot)
		}
		ready := "no"
		if ns.Ready {
			ready = "yes"
		}
		fmt.Fprintf(w, "Ready:        %s\n", ready)
		if ns.Next != "" {
			fmt.Fprintf(w, "Next:         %s\n", ns.Next)
		}
	}
	if !ns.Ready {
		return ExitError
	}
	return ExitOK
}
