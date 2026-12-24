package azure

import (
	"context"
	"strconv"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
)

// Firewall plan (card CS7). Every server gets its own network security
// group <server>-nsg (mrd-<token>-nsg) on its network interface, created
// by the server's deployment and deleted with the server. It holds one
// inbound Allow rule per role port from any source ("*"), the
// controller's access (SSH 22 or WinRM 5986 and the node control listener
// from its egress addresses only, card PD2) and, when asked, 80/443 on
// edges; everything else inbound from the internet stays denied by
// Azure's default rules.

var _ cloud.FirewallPlanner = (*Provider)(nil)

// NSGNamePattern is how the plan names the per-server security group:
// the real name carries the provision ID and server index.
const NSGNamePattern = "mrd-<token>-nsg"

// FirewallPlan returns the rules of the per-server NSG Create deploys for
// req: exactly securityRules, so it needs no provider call.
func (p *Provider) FirewallPlan(ctx context.Context, cred cloud.Credential, req cloud.FirewallRequest) (apiv1.CloudFirewallPlan, error) {
	plan := firewallPlan(req.Roles, req.OS, req.Control, req.Web)
	if req.Nameserver {
		// Card D5: added to the NSG once the server's nameserver is on.
		plan.Entries = append(plan.Entries, nameserverPlan()...)
		plan.MarkPublic()
	}
	return plan, nil
}

func firewallPlan(roles []apiv1.Role, os string, ctl cloud.ControlAccess, web bool) apiv1.CloudFirewallPlan {
	plan := apiv1.CloudFirewallPlan{Lifetime: apiv1.FirewallDeletedWithServer, Entries: []apiv1.CloudFirewallEntry{}}
	for _, r := range securityRules(roles, os, ctl, web) {
		rule := r.(map[string]any)
		props := rule["properties"].(map[string]any)
		e := apiv1.CloudFirewallEntry{Name: NSGNamePattern, Kind: apiv1.CloudFirewallNSG,
			Rule: rule["name"].(string), Action: apiv1.CloudFirewallCreate, Protocol: "tcp", Scope: "per server", Purpose: apiv1.FirewallPurposeRole}
		if s, ok := props["destinationPortRange"].(string); ok {
			port, _ := strconv.Atoi(s)
			e.Ports = []int{port}
			for _, rp := range rolePorts {
				if rp.port == port {
					e.Roles = cloud.EntryRoles(roles, rp.role)
				}
			}
		}
		if list, ok := props["destinationPortRanges"].([]string); ok {
			for _, s := range list {
				port, _ := strconv.Atoi(s)
				e.Ports = append(e.Ports, port)
			}
		}
		if s, ok := props["sourceAddressPrefix"].(string); ok {
			e.Sources = []string{s}
		}
		if list, ok := props["sourceAddressPrefixes"].([]string); ok {
			e.Sources = list
		}
		switch e.Rule {
		case ControlRule:
			e.Purpose = apiv1.FirewallPurposeController
		case WebRule:
			e.Purpose, e.Roles = apiv1.FirewallPurposeWeb, []apiv1.Role{apiv1.RoleEdge}
		}
		plan.Entries = append(plan.Entries, e)
	}
	if len(ctl.Sources) == 0 {
		plan.Note = "the controller's egress address is unknown: its access rule is added once it is"
	}
	plan.MarkPublic()
	return plan
}
