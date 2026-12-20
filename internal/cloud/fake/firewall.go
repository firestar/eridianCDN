package fake

import (
	"context"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
)

// Firewall plans (card CS7). The fake plans the inbound firewall in the
// shape of the provider it is registered as (ProviderName): AWS managed
// security groups eridian-nodes-<role> per VPC, an Azure network security
// group per server, GCP rules eridian-<peer|lookup|edge>-<network>. A rule
// named in FirewallExisting is reused with those sources; a GCP network
// whose name contains "shared" is a Shared VPC (no rules, a note).

var _ cloud.FirewallPlanner = (*Provider)(nil)

var fakeRolePorts = []struct {
	role apiv1.Role
	port int
	gcp  string // GCP rule name part
	az   string // Azure security rule name
}{
	{apiv1.RoleAgent, 7401, "peer", "eridian-peer"},
	{apiv1.RoleLookup, 7402, "lookup", "eridian-lookup"},
	{apiv1.RoleEdge, 7403, "edge", "eridian-edge"},
}

// FirewallPlan implements cloud.FirewallPlanner.
func (p *Provider) FirewallPlan(ctx context.Context, cred cloud.Credential, req cloud.FirewallRequest) (apiv1.CloudFirewallPlan, error) {
	if _, err := p.auth(cred); err != nil {
		return apiv1.CloudFirewallPlan{}, err
	}
	p.mu.Lock()
	ferr, existing := p.FirewallErr, map[string][]string{}
	for k, v := range p.FirewallExisting {
		existing[k] = append([]string(nil), v...)
	}
	p.firewallCalls++
	p.mu.Unlock()
	if ferr != nil {
		return apiv1.CloudFirewallPlan{}, ferr
	}
	return SampleFirewall(p.Name(), req, existing), nil
}

// FirewallCalls counts FirewallPlan calls.
func (p *Provider) FirewallCalls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.firewallCalls
}

// SampleFirewall is the fake's plan for a provider name.
func SampleFirewall(name apiv1.CloudProvider, req cloud.FirewallRequest, existing map[string][]string) apiv1.CloudFirewallPlan {
	roles := req.Roles
	if len(roles) == 0 {
		roles = []apiv1.Role{apiv1.RoleAgent}
	}
	plan := apiv1.CloudFirewallPlan{Entries: []apiv1.CloudFirewallEntry{}}
	any4 := []string{apiv1.AnyIPv4, apiv1.AnyIPv6}
	switch name {
	case apiv1.CloudAzure:
		plan.Lifetime = apiv1.FirewallDeletedWithServer
	case apiv1.CloudGCP:
		plan.Lifetime = apiv1.FirewallKept
		if strings.Contains(req.Network, "shared") {
			plan.Note = "Shared VPC network " + req.Network + ": Eridian creates no firewall rules there; ask the host project's administrators to open the role ports"
			return plan
		}
	default:
		plan.Lifetime = apiv1.FirewallKept
	}
	for _, rp := range fakeRolePorts {
		if !contains(roles, rp.role) {
			continue
		}
		e := apiv1.CloudFirewallEntry{Action: apiv1.CloudFirewallCreate, Protocol: "tcp", Ports: []int{rp.port}, Roles: []apiv1.Role{rp.role}}
		switch name {
		case apiv1.CloudAzure:
			e.Name, e.Kind, e.Rule, e.Sources, e.Scope = "mrd-<token>-nsg", apiv1.CloudFirewallNSG, rp.az, []string{"*"}, "per server"
		case apiv1.CloudGCP:
			e.Name, e.Kind, e.Sources = "eridian-"+rp.gcp+"-"+req.Network, apiv1.CloudFirewallRule, []string{apiv1.AnyIPv4}
			e.Scope, e.Targets = "network "+req.Network, []string{"eridian-" + string(rp.role)}
		default:
			e.Name, e.Kind, e.Sources = "eridian-nodes-"+string(rp.role), apiv1.CloudFirewallSecurityGroup, any4
			e.Scope = "vpc of " + req.Network
		}
		if src, ok := existing[e.Name]; ok && name != apiv1.CloudAzure {
			e.Action, e.Sources = apiv1.CloudFirewallReuse, src
			e.Note = "existing rule is used as it is"
		}
		plan.Entries = append(plan.Entries, e)
	}
	plan.MarkPublic()
	return plan
}

func contains(roles []apiv1.Role, r apiv1.Role) bool {
	for _, x := range roles {
		if x == r {
			return true
		}
	}
	return false
}
