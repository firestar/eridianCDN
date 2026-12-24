package cloud

import (
	"context"
	"time"

	apiv1 "eridian/api/v1"
)

// FirewallRequest describes the servers of a request for planning their
// inbound firewall (card CS7, contract v34).
type FirewallRequest struct {
	Region  string
	Network string       // catalog network ID (AWS subnet, Azure subnet, GCP subnetwork)
	Roles   []apiv1.Role // with the default applied (never empty)
	// OS is the image's (linux, windows; "" = linux): it decides the
	// controller's admin port. Control is the controller's access (card
	// PD2): SSH or WinRM and the node control listener from its egress
	// addresses only. Web opens TCP 80/443 to everyone on edge servers.
	OS      string
	Control ControlAccess
	Web     bool
	// Nameserver (v48) adds UDP 53 and TCP 53 from anywhere: the servers'
	// nameserver switch (node setting nameserver.enabled) is on through
	// the placement's groups or the cluster default. The rules are only
	// opened once a server's switch is on and closed when it is turned off
	// (NameserverFirewall); the plan lists them so operators see them.
	Nameserver bool
}

// FirewallPlanner is optionally implemented by adapters that open inbound
// ports when they create servers. FirewallPlan returns the rules Create
// will create or reuse for req, without changing anything: the same names,
// ports and sources Create sends. A lookup the credentials cannot do is
// not an error: the affected entries carry action unknown and the plan a
// note. Errors are for requests the adapter cannot plan at all.
type FirewallPlanner interface {
	FirewallPlan(ctx context.Context, cred Credential, req FirewallRequest) (apiv1.CloudFirewallPlan, error)
}

// firewallTimeout bounds planning so a slow provider does not hold the
// estimate; the plan is then reported as unknown.
const firewallTimeout = 15 * time.Second

// planFirewall asks p for the request's firewall plan. It returns nil when
// p has no planner; failures become a plan with a note and no entries so
// the estimate still answers.
func planFirewall(ctx context.Context, p Provider, cred Credential, req apiv1.CloudProvisionRequest, os string, control ControlAccess, nameserver bool) *apiv1.CloudFirewallPlan {
	fp, ok := p.(FirewallPlanner)
	if !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, firewallTimeout)
	defer cancel()
	plan, err := fp.FirewallPlan(ctx, cred, FirewallRequest{Region: req.Region, Network: req.Network, Roles: req.ServerRoles(),
		OS: os, Control: control, Web: req.OpenWeb, Nameserver: nameserver})
	if err != nil {
		return &apiv1.CloudFirewallPlan{Entries: []apiv1.CloudFirewallEntry{},
			Note: "could not plan the inbound firewall: " + errorMessage(err)}
	}
	if plan.Entries == nil {
		plan.Entries = []apiv1.CloudFirewallEntry{}
	}
	if _, managed := p.(NameserverFirewall); nameserver && !managed {
		plan.Note = joinNote(plan.Note, "the servers' nameserver switch is on: open UDP and TCP 53 to them by hand (this provider does not manage it)")
	}
	if len(control.Sources) == 0 {
		plan.Note = joinNote(plan.Note, "the controller's egress address is unknown: SSH/WinRM and the control listener open to nobody until it is detected or set")
	}
	plan.MarkPublic()
	return &plan
}

func joinNote(a, b string) string {
	if a == "" {
		return b
	}
	return a + "; " + b
}

// ErrorMessage returns err's message without its code (API errors) for
// notes shown to operators; it must not be given errors carrying secrets.
func ErrorMessage(err error) string { return errorMessage(err) }
