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

// firewallStyle is the firewall object of the provider the fake stands in
// for (registry capability, v49; security groups when unknown).
func firewallStyle(name apiv1.CloudProvider) (apiv1.CloudFirewallKind, string) {
	if s, ok := apiv1.CloudProviderSpecOf(name); ok && s.Caps.FirewallKind != "" {
		return s.Caps.FirewallKind, s.Caps.FirewallLifetime
	}
	return apiv1.CloudFirewallSecurityGroup, apiv1.FirewallKept
}

// SampleFirewall is the fake's plan for a provider name.
func SampleFirewall(name apiv1.CloudProvider, req cloud.FirewallRequest, existing map[string][]string) apiv1.CloudFirewallPlan {
	roles := cloud.PortRoles(req.Roles)
	plan := apiv1.CloudFirewallPlan{Entries: []apiv1.CloudFirewallEntry{}}
	any4 := []string{apiv1.AnyIPv4, apiv1.AnyIPv6}
	style, lifetime := firewallStyle(name)
	plan.Lifetime = lifetime
	if style == apiv1.CloudFirewallRule && strings.Contains(req.Network, "shared") {
		plan.Note = "Shared VPC network " + req.Network + ": Eridian creates no firewall rules there; ask the host project's administrators to open the role ports"
		return plan
	}
	for _, rp := range fakeRolePorts {
		if !contains(roles, rp.role) {
			continue
		}
		e := apiv1.CloudFirewallEntry{Action: apiv1.CloudFirewallCreate, Protocol: "tcp", Ports: []int{rp.port}, Roles: cloud.EntryRoles(req.Roles, rp.role)}
		switch style {
		case apiv1.CloudFirewallNSG:
			e.Name, e.Kind, e.Rule, e.Sources, e.Scope = "mrd-<token>-nsg", apiv1.CloudFirewallNSG, rp.az, []string{"*"}, "per server"
		case apiv1.CloudFirewallRule:
			e.Name, e.Kind, e.Sources = "eridian-"+rp.gcp+"-"+req.Network, apiv1.CloudFirewallRule, []string{apiv1.AnyIPv4}
			e.Scope, e.Targets = "network "+req.Network, []string{"eridian-" + string(rp.role)}
		default:
			e.Name, e.Kind, e.Sources = "eridian-nodes-"+string(rp.role), style, any4
			e.Scope = "vpc of " + req.Network
		}
		if src, ok := existing[e.Name]; ok && style != apiv1.CloudFirewallNSG {
			e.Action, e.Sources = apiv1.CloudFirewallReuse, src
			e.Note = "existing rule is used as it is"
		}
		plan.Entries = append(plan.Entries, e)
	}
	// Card PD2: the controller's access (admin port and control listener
	// from its egress addresses only) and, when asked, 80/443 on edges.
	if len(req.Control.Sources) > 0 {
		e := apiv1.CloudFirewallEntry{Action: apiv1.CloudFirewallCreate, Protocol: "tcp", Ports: req.Control.Ports(req.OS),
			Sources: append([]string(nil), req.Control.Sources...), Purpose: apiv1.FirewallPurposeController}
		switch style {
		case apiv1.CloudFirewallNSG:
			e.Name, e.Kind, e.Rule, e.Scope = "mrd-<token>-nsg", apiv1.CloudFirewallNSG, "eridian-controller", "per server"
		case apiv1.CloudFirewallRule:
			e.Name, e.Kind, e.Scope, e.Targets = "eridian-control-"+req.Network, apiv1.CloudFirewallRule, "network "+req.Network, []string{"eridian-control"}
		default:
			e.Name, e.Kind, e.Scope = "eridian-nodes-control", style, "vpc of "+req.Network
		}
		plan.Entries = append(plan.Entries, e)
	} else {
		plan.Note = "the controller's egress address is unknown: its access opens once it is"
	}
	if req.Web && contains(roles, apiv1.RoleEdge) {
		e := apiv1.CloudFirewallEntry{Action: apiv1.CloudFirewallCreate, Protocol: "tcp", Ports: []int{80, 443}, Sources: any4,
			Roles: []apiv1.Role{apiv1.RoleEdge}, Purpose: apiv1.FirewallPurposeWeb}
		switch style {
		case apiv1.CloudFirewallNSG:
			e.Name, e.Kind, e.Rule, e.Sources, e.Scope = "mrd-<token>-nsg", apiv1.CloudFirewallNSG, "eridian-web", []string{"*"}, "per server"
		case apiv1.CloudFirewallRule:
			e.Name, e.Kind, e.Scope, e.Targets = "eridian-web-"+req.Network, apiv1.CloudFirewallRule, "network "+req.Network, []string{"eridian-web"}
		default:
			e.Name, e.Kind, e.Scope = "eridian-nodes-web", style, "vpc of "+req.Network
		}
		plan.Entries = append(plan.Entries, e)
	}
	// Card D5: UDP and TCP 53 for servers whose nameserver switch is on.
	if req.Nameserver {
		name, kind := nameserverRule(name, req.Network)
		src := any4
		if name == "mrd-<token>-nsg" {
			src = []string{"*"}
		}
		entries := cloud.NameserverEntries(name, kind, apiv1.CloudFirewallCreate, src)
		for i := range entries {
			switch kind {
			case apiv1.CloudFirewallNSG:
				entries[i].Rule, entries[i].Scope = "eridian-dns-"+entries[i].Protocol, "per server"
			case apiv1.CloudFirewallRule:
				entries[i].Scope, entries[i].Targets = "network "+req.Network, []string{"eridian-dns"}
			default:
				entries[i].Scope = "vpc of " + req.Network
			}
		}
		plan.Entries = append(plan.Entries, entries...)
	}
	plan.MarkPublic()
	return plan
}

// nameserverRule is the fake's port 53 rule name in the shape of name.
func nameserverRule(name apiv1.CloudProvider, network string) (string, apiv1.CloudFirewallKind) {
	switch style, _ := firewallStyle(name); style {
	case apiv1.CloudFirewallNSG:
		return "mrd-<token>-nsg", apiv1.CloudFirewallNSG
	case apiv1.CloudFirewallRule:
		return "eridian-dns-" + network, apiv1.CloudFirewallRule
	default:
		return "eridian-nodes-dns", style
	}
}

var _ cloud.NameserverFirewall = (*Provider)(nil)

// NameserverFirewall implements cloud.NameserverFirewall: it records
// whether UDP/TCP 53 is open per instance. Addresses are fixed only for
// instance IDs in FixedAddresses.
func (p *Provider) NameserverFirewall(ctx context.Context, cred cloud.Credential, srv cloud.NameserverServer, open bool) (cloud.NameserverAccess, error) {
	if _, err := p.auth(cred); err != nil {
		return cloud.NameserverAccess{}, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.NameserverErr != nil {
		return cloud.NameserverAccess{}, p.NameserverErr
	}
	inst, ok := p.instances[srv.InstanceID]
	if !ok || inst.Deleted {
		return cloud.NameserverAccess{}, apiv1.Errorf(apiv1.CodeNotFound, "fake: instance %s does not exist", srv.InstanceID)
	}
	if p.nameserverOpen == nil {
		p.nameserverOpen = map[string]bool{}
	}
	if p.nameserverOpen[srv.InstanceID] != open {
		verb := "close "
		if open {
			verb = "open "
		}
		p.nameserverLog = append(p.nameserverLog, verb+srv.InstanceID)
	}
	p.nameserverOpen[srv.InstanceID] = open
	acc := cloud.NameserverAccess{AddressFixed: p.FixedAddresses[srv.InstanceID], AddressLost: "stopped or replaced"}
	if inst.Public {
		acc.Address = inst.Address
	}
	if open {
		name, kind := nameserverRule(p.Name(), srv.Network)
		acc.Entries = cloud.NameserverEntries(name, kind, apiv1.CloudFirewallReuse, []string{apiv1.AnyIPv4, apiv1.AnyIPv6})
	}
	return acc, nil
}

// NameserverOpen reports whether UDP/TCP 53 is open on instance id.
func (p *Provider) NameserverOpen(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.nameserverOpen[id]
}

// NameserverLog lists the open/close changes in order.
func (p *Provider) NameserverLog() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.nameserverLog...)
}

func contains(roles []apiv1.Role, r apiv1.Role) bool {
	for _, x := range roles {
		if x == r {
			return true
		}
	}
	return false
}
