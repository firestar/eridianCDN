package azure

import (
	"context"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
)

func nsgRules(t *testing.T, m *mockAzure, name string) []string {
	t.Helper()
	var out []string
	m.set(func(m *mockAzure) {
		res := m.Resources[m.ResPath("microsoft.network/networksecuritygroups", name+"-nsg")]
		if res == nil {
			t.Fatalf("nsg %s-nsg missing", name)
		}
		for _, r := range res["properties"].(map[string]any)["securityRules"].([]any) {
			rm := r.(map[string]any)
			proto, _ := rm["properties"].(map[string]any)["protocol"].(string)
			out = append(out, rm["name"].(string)+"/"+proto)
		}
	})
	return out
}

// TestNameserverFirewall (card D5): the server's own NSG gains the UDP
// and TCP 53 rules when its nameserver is turned on and loses them when
// turned off; the other rules stay, the call is idempotent and the
// static public IP is reported as lost only on replacement.
func TestNameserverFirewall(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	req := createReq(token1)
	inst, err := p.Create(ctx, testCred(""), req)
	if err != nil {
		t.Fatal(err)
	}
	for range 5 {
		if got, err := p.Get(ctx, testCred(""), req.Region, inst.ID); err == nil && got != nil && got.State == cloud.InstanceRunning {
			break
		}
	}
	before := nsgRules(t, m, inst.ID)
	srv := cloud.NameserverServer{Region: req.Region, InstanceID: inst.ID}
	acc, err := p.NameserverFirewall(ctx, testCred(""), srv, true)
	if err != nil {
		t.Fatal(err)
	}
	after := nsgRules(t, m, inst.ID)
	if len(after) != len(before)+2 || after[len(after)-2] != DNSRuleUDP+"/Udp" || after[len(after)-1] != DNSRuleTCP+"/Tcp" {
		t.Fatalf("rules %v (before %v)", after, before)
	}
	for i, r := range before {
		if after[i] != r {
			t.Fatalf("existing rule %d changed: %v", i, after)
		}
	}
	if len(acc.Entries) != 2 || acc.Entries[0].Protocol != apiv1.FirewallUDP || acc.Entries[0].Rule != "eridian-dns-udp" ||
		acc.Address == "" || acc.AddressFixed || acc.AddressLost != "replaced" {
		t.Fatalf("access %+v", acc)
	}
	puts := m.count("PUT networksecuritygroups")
	if _, err := p.NameserverFirewall(ctx, testCred(""), srv, true); err != nil || m.count("PUT networksecuritygroups") != puts {
		t.Fatalf("second open wrote again: %v", err)
	}
	if _, err := p.NameserverFirewall(ctx, testCred(""), srv, false); err != nil {
		t.Fatal(err)
	}
	if got := nsgRules(t, m, inst.ID); len(got) != len(before) {
		t.Fatalf("after close %v", got)
	}
	if _, err := p.NameserverFirewall(ctx, testCred(""), srv, false); err != nil || m.count("PUT networksecuritygroups") != puts+1 {
		t.Fatalf("second close wrote again: %v", err)
	}
	if _, err := p.NameserverFirewall(ctx, testCred(""), cloud.NameserverServer{Region: req.Region, InstanceID: "mrd-cprv-0000000000000000000000000z-9"}, true); apiv1.CodeOf(err) != apiv1.CodeNotFound {
		t.Fatalf("missing server: %v", err)
	}
}

// TestFirewallPlanNameserver: the plan appends the two NSG rules.
func TestFirewallPlanNameserver(t *testing.T) {
	m := newMock(t)
	p := m.provider()
	req := createReq(token1)
	fr := cloud.FirewallRequest{Region: req.Region, Network: req.Network, Roles: req.Bootstrap.Roles, OS: "linux", Control: req.Control}
	base, _ := p.FirewallPlan(context.Background(), testCred(""), fr)
	fr.Nameserver = true
	plan, err := p.FirewallPlan(context.Background(), testCred(""), fr)
	if err != nil || len(plan.Entries) != len(base.Entries)+2 || plan.Validate() != nil {
		t.Fatalf("%+v %v", plan, err)
	}
	ns := plan.Entries[len(base.Entries):]
	if ns[0].Rule != DNSRuleUDP || ns[1].Rule != DNSRuleTCP || !ns[0].Public || ns[0].Ports[0] != 53 || ns[0].Kind != apiv1.CloudFirewallNSG {
		t.Fatalf("ns entries %+v", ns)
	}
}
