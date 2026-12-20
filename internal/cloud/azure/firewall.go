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
// inbound Allow rule per role port from any source ("*"); everything else
// inbound from the internet stays denied by Azure's default rules.

var _ cloud.FirewallPlanner = (*Provider)(nil)

// NSGNamePattern is how the plan names the per-server security group:
// the real name carries the provision ID and server index.
const NSGNamePattern = "mrd-<token>-nsg"

// FirewallPlan returns the rules of the per-server NSG Create deploys for
// req's roles: exactly securityRules(roles), so it needs no provider call.
func (p *Provider) FirewallPlan(ctx context.Context, cred cloud.Credential, req cloud.FirewallRequest) (apiv1.CloudFirewallPlan, error) {
	return firewallPlan(req.Roles), nil
}

func firewallPlan(roles []apiv1.Role) apiv1.CloudFirewallPlan {
	plan := apiv1.CloudFirewallPlan{Lifetime: apiv1.FirewallDeletedWithServer, Entries: []apiv1.CloudFirewallEntry{}}
	for _, r := range securityRules(roles) {
		rule := r.(map[string]any)
		props := rule["properties"].(map[string]any)
		port, _ := strconv.Atoi(props["destinationPortRange"].(string))
		var role []apiv1.Role
		for _, rp := range rolePorts {
			if rp.port == port {
				role = []apiv1.Role{rp.role}
			}
		}
		plan.Entries = append(plan.Entries, apiv1.CloudFirewallEntry{Name: NSGNamePattern, Kind: apiv1.CloudFirewallNSG,
			Rule: rule["name"].(string), Action: apiv1.CloudFirewallCreate, Protocol: "tcp", Ports: []int{port},
			Sources: []string{props["sourceAddressPrefix"].(string)}, Roles: role, Scope: "per server"})
	}
	plan.MarkPublic()
	return plan
}
