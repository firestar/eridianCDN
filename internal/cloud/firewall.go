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
func planFirewall(ctx context.Context, p Provider, cred Credential, req apiv1.CloudProvisionRequest) *apiv1.CloudFirewallPlan {
	fp, ok := p.(FirewallPlanner)
	if !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, firewallTimeout)
	defer cancel()
	plan, err := fp.FirewallPlan(ctx, cred, FirewallRequest{Region: req.Region, Network: req.Network, Roles: req.ServerRoles()})
	if err != nil {
		return &apiv1.CloudFirewallPlan{Entries: []apiv1.CloudFirewallEntry{},
			Note: "could not plan the inbound firewall: " + errorMessage(err)}
	}
	if plan.Entries == nil {
		plan.Entries = []apiv1.CloudFirewallEntry{}
	}
	plan.MarkPublic()
	return &plan
}

// ErrorMessage returns err's message without its code (API errors) for
// notes shown to operators; it must not be given errors carrying secrets.
func ErrorMessage(err error) string { return errorMessage(err) }
