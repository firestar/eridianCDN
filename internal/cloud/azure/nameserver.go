package azure

import (
	"context"
	"net/http"
	"net/url"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
)

// Nameserver firewall (card D5). Every server has its own network
// security group <server>-nsg; while its nameserver switch is on, the
// group holds two more inbound Allow rules from any source,
// eridian-dns-udp (UDP 53) and eridian-dns-tcp (TCP 53), and turning the
// switch off removes them. The group is read and written back whole
// (networkSecurityGroups/read and /write, already in RequiredPermissions);
// other rules, including ones operators added, are kept as they are.

// Security rule names of the nameserver.
const (
	DNSRuleUDP = "eridian-dns-udp"
	DNSRuleTCP = "eridian-dns-tcp"
)

// dnsRules are the two rules, below the role rules' priorities.
func dnsRules() []map[string]any {
	rule := func(name, proto string, prio int) map[string]any {
		return map[string]any{"name": name, "properties": map[string]any{
			"description": "Eridian nameserver (" + strings.ToUpper(proto) + " 53), present only while the nameserver is on",
			"priority":    prio, "direction": "Inbound", "access": "Allow", "protocol": proto,
			"sourceAddressPrefix": "*", "sourcePortRange": "*", "destinationAddressPrefix": "*",
			"destinationPortRange": "53",
		}}
	}
	return []map[string]any{rule(DNSRuleUDP, "Udp", 1200), rule(DNSRuleTCP, "Tcp", 1210)}
}

var _ cloud.NameserverFirewall = (*Provider)(nil)

// NameserverFirewall implements cloud.NameserverFirewall.
func (p *Provider) NameserverFirewall(ctx context.Context, cred cloud.Credential, srv cloud.NameserverServer, open bool) (cloud.NameserverAccess, error) {
	s, err := p.session(ctx, cred)
	if err != nil {
		return cloud.NameserverAccess{}, err
	}
	name := srv.InstanceID
	if !instanceRe.MatchString(name) {
		return cloud.NameserverAccess{}, invalid("instance_id", "azure: %q is not an Eridian server", name)
	}
	path := s.rgPath() + nsgType + name + "-nsg"
	var nsg map[string]any
	_, err = s.do(ctx, http.MethodGet, path, url.Values{"api-version": {networkVersion}}, nil, &nsg)
	if statusOf(err) == http.StatusNotFound {
		return cloud.NameserverAccess{}, cloud.Permanent(apiv1.Errorf(apiv1.CodeNotFound, "azure: network security group %s-nsg of server %s does not exist", name, name))
	}
	if err != nil {
		return cloud.NameserverAccess{}, classify(err)
	}
	props, _ := nsg["properties"].(map[string]any)
	if props == nil {
		props = map[string]any{}
	}
	rules, _ := props["securityRules"].([]any)
	var keep []any
	have := map[string]bool{}
	for _, r := range rules {
		rm, _ := r.(map[string]any)
		n, _ := rm["name"].(string)
		if n == DNSRuleUDP || n == DNSRuleTCP {
			have[n] = true
			if !open {
				continue
			}
		}
		keep = append(keep, r)
	}
	changed := false
	if open {
		for _, r := range dnsRules() {
			if !have[r["name"].(string)] {
				keep = append(keep, r)
				changed = true
			}
		}
	} else {
		changed = have[DNSRuleUDP] || have[DNSRuleTCP]
	}
	if changed {
		if keep == nil {
			keep = []any{}
		}
		props["securityRules"] = keep
		// Read-only fields are not sent back.
		body := map[string]any{"location": nsg["location"], "properties": map[string]any{"securityRules": keep}}
		if tags, ok := nsg["tags"]; ok {
			body["tags"] = tags
		}
		r, err := s.do(ctx, http.MethodPut, path, url.Values{"api-version": {networkVersion}}, body, nil)
		if err != nil {
			return cloud.NameserverAccess{}, classify(err)
		}
		if err := s.wait(ctx, r); err != nil {
			return cloud.NameserverAccess{}, classify(err)
		}
		p.log.Info("azure: nameserver rules changed", "nsg", name+"-nsg", "open", open)
	}
	acc := cloud.NameserverAccess{}
	if open {
		for _, proto := range []string{apiv1.FirewallUDP, apiv1.FirewallTCP} {
			e := cloud.NameserverEntries(name+"-nsg", apiv1.CloudFirewallNSG, apiv1.CloudFirewallReuse, []string{"*"})[0]
			e.Protocol, e.Rule, e.Scope = proto, "eridian-dns-"+proto, "per server"
			acc.Entries = append(acc.Entries, e)
		}
	}
	// The server's public IP <server>-ip is static (kept when the VM is
	// stopped or deallocated) but deleted with the server.
	var ip struct {
		Properties struct {
			IPAddress  string `json:"ipAddress"`
			Allocation string `json:"publicIPAllocationMethod"`
		} `json:"properties"`
	}
	if _, err := s.do(ctx, http.MethodGet, s.rgPath()+pipType+name+"-ip", url.Values{"api-version": {networkVersion}}, nil, &ip); err == nil {
		acc.Address = ip.Properties.IPAddress
		acc.AddressLost = "replaced"
		if strings.EqualFold(ip.Properties.Allocation, "dynamic") {
			acc.AddressLost = "stopped or replaced"
		}
	}
	return acc, nil
}

// nameserverPlan is the plan entry pair of the per-server NSG.
func nameserverPlan() []apiv1.CloudFirewallEntry {
	out := cloud.NameserverEntries(NSGNamePattern, apiv1.CloudFirewallNSG, apiv1.CloudFirewallCreate, []string{"*"})
	for i := range out {
		out[i].Rule, out[i].Scope = "eridian-dns-"+out[i].Protocol, "per server"
	}
	return out
}
