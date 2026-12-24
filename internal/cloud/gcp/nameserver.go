package gcp

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
)

// Nameserver firewall (card D5). The network gets one more managed rule,
// eridian-dns-<network>: udp:53 and tcp:53 from 0.0.0.0/0 to instances
// with the network tag eridian-dns (created on first use, kept like the
// role rules, never changed once it exists). A server whose nameserver
// switch is on carries the tag; turning the switch off removes it
// (compute.instances.setTags, already in RequiredPermissions). Shared VPC
// networks get no rule: the tag is still set and the result says which
// rule the host project's administrators should add.
//
// IPv4 only, unlike AWS (0.0.0.0/0 and ::/0): a GCP firewall rule takes
// IPv4 or IPv6 source ranges but not both, and Create gives instances an
// IPv4 access config only (no ipv6AccessConfigs, stack type IPV4_ONLY),
// so a ::/0 twin rule would open nothing. When the adapter learns
// dual-stack instances it adds eridian-dns6-<network> with ::/0 (D5 gap
// 4, contract v48 section 12.1).
// DNSTag is the network tag the nameserver rule targets.
const DNSTag = "eridian-dns"

// dnsRuleBody is the managed nameserver rule of network.
func dnsRuleBody(project, network string) firewallBody {
	return firewallBody{Name: firewallName(network, "dns"), Network: "projects/" + project + "/global/networks/" + network,
		Description: firewallMarker + ": DNS (udp and tcp 53) to Eridian nameservers, tagged only while their nameserver is on",
		Direction:   "INGRESS", Priority: 1000, SourceRanges: []string{"0.0.0.0/0"}, TargetTags: []string{DNSTag},
		Allowed: []firewallAllowed{{IPProtocol: "udp", Ports: []string{"53"}}, {IPProtocol: "tcp", Ports: []string{"53"}}}}
}

var _ cloud.NameserverFirewall = (*Provider)(nil)

type gceTagged struct {
	Name string `json:"name"`
	Tags struct {
		Items       []string `json:"items"`
		Fingerprint string   `json:"fingerprint"`
	} `json:"tags"`
	NetworkInterfaces []struct {
		AccessConfigs []struct {
			NatIP string `json:"natIP"`
		} `json:"accessConfigs"`
	} `json:"networkInterfaces"`
}

// NameserverFirewall implements cloud.NameserverFirewall. srv.Region is
// the zone, srv.InstanceID the instance name, srv.Network the catalog
// subnetwork ID.
func (p *Provider) NameserverFirewall(ctx context.Context, cred cloud.Credential, srv cloud.NameserverServer, open bool) (cloud.NameserverAccess, error) {
	a, err := p.account(cred)
	if err != nil {
		return cloud.NameserverAccess{}, err
	}
	zone, name := srv.Region, srv.InstanceID
	if !zoneRe.MatchString(zone) || !nameRe.MatchString(name) {
		return cloud.NameserverAccess{}, invalid("instance_id", "gcp: %q in %q is not an instance", name, zone)
	}
	path := "projects/" + a.project + "/zones/" + zone + "/instances/" + name
	var inst gceTagged
	err = p.c.do(ctx, a, "compute", http.MethodGet, path, nil, nil, &inst)
	if statusOf(err) == 404 {
		return cloud.NameserverAccess{}, cloud.Permanent(apiv1.Errorf(apiv1.CodeNotFound, "gcp: instance %s no longer exists in %s", name, zone))
	}
	if err != nil {
		return cloud.NameserverAccess{}, classify(err)
	}
	acc := cloud.NameserverAccess{}
	if open {
		netRegion, subnet, ok := parseNetworkID(srv.Network)
		if !ok || netRegion != zoneRegion(zone) {
			return cloud.NameserverAccess{}, invalid("network", "gcp: %q is not a subnetwork in %s", srv.Network, zoneRegion(zone))
		}
		netURL, err := p.subnetNetwork(ctx, a, netRegion, subnet)
		if err != nil {
			return cloud.NameserverAccess{}, err
		}
		proj, network := networkProject(netURL)
		body := dnsRuleBody(a.project, network)
		if proj != "" && proj != a.project {
			acc.Note = "Shared VPC network " + network + " of project " + proj + ": ask the host project's administrators to allow udp:53 and tcp:53 from 0.0.0.0/0 to the network tag " + DNSTag
		} else if err := p.ensureRule(ctx, a, body); err != nil {
			return cloud.NameserverAccess{}, err
		}
		for _, proto := range []string{apiv1.FirewallUDP, apiv1.FirewallTCP} {
			e := cloud.NameserverEntries(body.Name, apiv1.CloudFirewallRule, apiv1.CloudFirewallReuse, body.SourceRanges)[0]
			e.Protocol, e.Scope, e.Targets = proto, "network "+network, []string{DNSTag}
			acc.Entries = append(acc.Entries, e)
		}
	}
	has := slices.Contains(inst.Tags.Items, DNSTag)
	if open != has {
		items := slices.DeleteFunc(slices.Clone(inst.Tags.Items), func(t string) bool { return t == DNSTag })
		if open {
			items = append(items, DNSTag)
		}
		if items == nil {
			items = []string{}
		}
		var op operation
		tags := map[string]any{"items": items, "fingerprint": inst.Tags.Fingerprint}
		if err := p.c.do(ctx, a, "compute", http.MethodPost, path+"/setTags", nil, tags, &op); err != nil {
			return cloud.NameserverAccess{}, classify(err)
		}
		if err := p.wait(ctx, a, zone, op); err != nil && err != errOpRunning {
			return cloud.NameserverAccess{}, classify(err)
		}
		p.log.Info("gcp: nameserver tag changed", "instance", name, "zone", zone, "open", open)
	}
	for _, n := range inst.NetworkInterfaces {
		for _, ac := range n.AccessConfigs {
			if acc.Address == "" && ac.NatIP != "" {
				acc.Address = ac.NatIP
			}
		}
	}
	// An ephemeral external address is released when the instance stops;
	// a reserved static address (compute.addresses.list, optional) is
	// kept. Without the permission the address counts as ephemeral.
	acc.AddressLost = "stopped or replaced"
	if acc.Address != "" && p.reserved(ctx, a, zoneRegion(zone), acc.Address) {
		acc.AddressFixed, acc.AddressLost = true, ""
	}
	return acc, nil
}

// ensureRule creates the rule when it does not exist; an existing rule
// with that name is used as it is.
func (p *Provider) ensureRule(ctx context.Context, a *account, body firewallBody) error {
	var cur firewallBody
	err := p.c.do(ctx, a, "compute", http.MethodGet, "projects/"+a.project+"/global/firewalls/"+body.Name, nil, nil, &cur)
	switch {
	case err == nil:
		if cur.Disabled || !strings.HasPrefix(cur.Description, firewallMarker) {
			p.log.Warn("gcp: firewall rule exists and is used as it is", "rule", body.Name, "disabled", cur.Disabled)
		}
		return nil
	case statusOf(err) != 404:
		return classify(err)
	}
	var op operation
	err = p.c.do(ctx, a, "compute", http.MethodPost, "projects/"+a.project+"/global/firewalls", nil, body, &op)
	if err != nil && reasonOf(err) != "alreadyExists" && reasonOf(err) != "RESOURCE_ALREADY_EXISTS" && statusOf(err) != 409 {
		return classify(err)
	}
	if err == nil {
		p.log.Info("gcp: created firewall rule", "rule", body.Name, "ports", "udp:53,tcp:53")
	}
	return nil
}

// reserved reports whether address is a reserved static address of the
// project in region.
func (p *Provider) reserved(ctx context.Context, a *account, region, address string) bool {
	var res struct {
		Items []struct {
			Address string `json:"address"`
		} `json:"items"`
	}
	q := url.Values{"filter": {`address="` + address + `"`}}
	if err := p.c.do(ctx, a, "compute", http.MethodGet, "projects/"+a.project+"/regions/"+region+"/addresses", q, nil, &res); err != nil {
		return false
	}
	for _, it := range res.Items {
		if it.Address == address {
			return true
		}
	}
	return false
}

// nameserverPlan is the plan entry pair for network (GET only).
func (p *Provider) nameserverPlan(ctx context.Context, a *account, network string) []apiv1.CloudFirewallEntry {
	body := dnsRuleBody(a.project, network)
	out := cloud.NameserverEntries(body.Name, apiv1.CloudFirewallRule, apiv1.CloudFirewallCreate, body.SourceRanges)
	var cur firewallBody
	err := p.c.do(ctx, a, "compute", http.MethodGet, "projects/"+a.project+"/global/firewalls/"+body.Name, nil, nil, &cur)
	for i := range out {
		e := &out[i]
		e.Scope, e.Targets = "network "+network, []string{DNSTag}
		switch {
		case err == nil:
			e.Action, e.Sources, e.Targets = apiv1.CloudFirewallReuse, cur.SourceRanges, cur.TargetTags
		case statusOf(err) != 404:
			e.Action = apiv1.CloudFirewallUnknown
		}
	}
	return out
}

// patternNameserver is the plan entry pair when the network is unknown.
func (p *Provider) patternNameserver() []apiv1.CloudFirewallEntry {
	out := cloud.NameserverEntries("eridian-dns-<network>", apiv1.CloudFirewallRule, apiv1.CloudFirewallUnknown, []string{"0.0.0.0/0"})
	for i := range out {
		out[i].Targets = []string{DNSTag}
	}
	return out
}
