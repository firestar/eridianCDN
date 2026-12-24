package gcp

import (
	"context"
	"slices"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
)

func tagsOf(m *mockGCP, zone, name string) []string {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	inst := m.Insts[zone+"/"+name]
	if inst == nil || inst.Body.Tags == nil {
		return nil
	}
	return slices.Clone(inst.Body.Tags.Items)
}

// TestNameserverFirewall (card D5): turning the nameserver on creates the
// network's eridian-dns rule (udp:53 and tcp:53 from anywhere) once and
// tags the instance; turning it off removes only the tag. Other tags and
// rules stay as they are; repeated calls change nothing.
func TestNameserverFirewall(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	req := linuxRequest(testToken)
	inst, err := p.Create(ctx, testCred(nil), req)
	if err != nil {
		t.Fatal(err)
	}
	before := tagsOf(m, req.Region, inst.ID)
	rules := m.count("firewalls.insert")
	srv := cloud.NameserverServer{Region: req.Region, InstanceID: inst.ID, Network: req.Network}
	acc, err := p.NameserverFirewall(ctx, testCred(nil), srv, true)
	if err != nil {
		t.Fatal(err)
	}
	if got := tagsOf(m, req.Region, inst.ID); !slices.Equal(got, append(slices.Clone(before), DNSTag)) {
		t.Fatalf("tags %v (before %v)", got, before)
	}
	m.Mu.Lock()
	fw, ok := m.Firewalls["eridian-dns-default"]
	m.Mu.Unlock()
	if !ok || len(fw.Allowed) != 2 || fw.Allowed[0].IPProtocol != "udp" || fw.Allowed[1].IPProtocol != "tcp" ||
		!slices.Equal(fw.Allowed[0].Ports, []string{"53"}) || !slices.Equal(fw.TargetTags, []string{DNSTag}) ||
		!slices.Equal(fw.SourceRanges, []string{"0.0.0.0/0"}) || m.count("firewalls.insert") != rules+1 {
		t.Fatalf("rule %+v", fw)
	}
	if len(acc.Entries) != 2 || acc.Entries[0].Protocol != apiv1.FirewallUDP || acc.Address == "" || acc.AddressFixed {
		t.Fatalf("access %+v", acc)
	}
	tagsCalls := m.count("instances.setTags")
	if _, err := p.NameserverFirewall(ctx, testCred(nil), srv, true); err != nil || m.count("instances.setTags") != tagsCalls || m.count("firewalls.insert") != rules+1 {
		t.Fatalf("second open changed something: %v", err)
	}
	if _, err := p.NameserverFirewall(ctx, testCred(nil), srv, false); err != nil {
		t.Fatal(err)
	}
	if got := tagsOf(m, req.Region, inst.ID); !slices.Equal(got, before) {
		t.Fatalf("after close %v", got)
	}
	m.Mu.Lock()
	_, kept := m.Firewalls["eridian-dns-default"]
	m.Mu.Unlock()
	if !kept {
		t.Fatal("rule deleted")
	}
	// A reserved static address is fixed.
	m.set(func(m *mockGCP) { m.Reserved = []string{acc.Address} })
	if acc, err := p.NameserverFirewall(ctx, testCred(nil), srv, true); err != nil || !acc.AddressFixed {
		t.Fatalf("reserved: %+v %v", acc, err)
	}
}

// TestFirewallPlanNameserver: the plan appends the eridian-dns rule's UDP
// and TCP entries (create, then reuse).
func TestFirewallPlanNameserver(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	req := firewallReq(linuxRequest(testToken))
	base, err := p.FirewallPlan(ctx, testCred(nil), req)
	if err != nil {
		t.Fatal(err)
	}
	req.Nameserver = true
	plan, err := p.FirewallPlan(ctx, testCred(nil), req)
	if err != nil || len(plan.Entries) != len(base.Entries)+2 || plan.Validate() != nil {
		t.Fatalf("%+v %v", plan, err)
	}
	ns := plan.Entries[len(base.Entries):]
	if ns[0].Name != "eridian-dns-default" || ns[0].Protocol != "udp" || ns[1].Protocol != "tcp" || ns[0].Action != apiv1.CloudFirewallCreate ||
		!slices.Equal(ns[0].Targets, []string{DNSTag}) {
		t.Fatalf("ns %+v", ns)
	}
	m.set(func(m *mockGCP) {
		m.Firewalls["eridian-dns-default"] = mockFirewall{Name: "eridian-dns-default", SourceRanges: []string{"0.0.0.0/0"}, TargetTags: []string{DNSTag}}
	})
	plan, _ = p.FirewallPlan(ctx, testCred(nil), req)
	if ns := plan.Entries[len(base.Entries):]; ns[0].Action != apiv1.CloudFirewallReuse {
		t.Fatalf("reuse %+v", ns)
	}
}
