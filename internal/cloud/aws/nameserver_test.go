package aws

import (
	"context"
	"errors"
	"slices"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
)

// TestNameserverFirewall (card D5): an existing instance gets the managed
// DNS group (UDP and TCP 53 from anywhere) when its nameserver is turned
// on and loses it when turned off; its other groups stay, nothing is
// recreated, and the call is idempotent. The role groups stay TCP only.
func TestNameserverFirewall(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	inst, err := p.Create(ctx, testCred(""), linuxRequest("cprv_ns-1"))
	if err != nil {
		t.Fatal(err)
	}
	before := slices.Clone(m.instances()[0].Groups)
	srv := cloud.NameserverServer{Region: "us-east-1", InstanceID: inst.ID, Name: "ns-1"}
	acc, err := p.NameserverFirewall(ctx, testCred(""), srv, true)
	if err != nil {
		t.Fatal(err)
	}
	g := m.group(vpcUSE, DNSGroup)
	if g == nil || !slices.Equal(g.Ports, []int{53}) || !slices.Equal(g.UDPPorts, []int{53}) {
		t.Fatalf("dns group %+v", g)
	}
	groups := m.instances()[0].Groups
	if !slices.Equal(groups, append(slices.Clone(before), g.ID)) {
		t.Fatalf("groups %v, before %v", groups, before)
	}
	if len(acc.Entries) != 2 || acc.Entries[0].Protocol != apiv1.FirewallUDP || acc.Entries[1].Protocol != apiv1.FirewallTCP ||
		acc.Entries[0].Ports[0] != 53 || acc.Entries[0].Scope != "vpc "+vpcUSE {
		t.Fatalf("entries %+v", acc.Entries)
	}
	if acc.Address == "" || acc.AddressFixed || acc.AddressLost == "" {
		t.Fatalf("auto-assigned address must not be fixed: %+v", acc)
	}
	for _, name := range []string{SecurityGroupPrefix + "agent", SecurityGroupPrefix + "edge"} {
		if x := m.group(vpcUSE, name); x != nil && len(x.UDPPorts) != 0 {
			t.Fatalf("%s got UDP", name)
		}
	}
	// Idempotent: a second open changes nothing.
	mods := m.count("ModifyNetworkInterfaceAttribute")
	if _, err := p.NameserverFirewall(ctx, testCred(""), srv, true); err != nil || m.count("ModifyNetworkInterfaceAttribute") != mods {
		t.Fatalf("second open: %v, %d modifications", err, m.count("ModifyNetworkInterfaceAttribute")-mods)
	}
	// Closing removes only the DNS group; the group itself is kept.
	acc, err = p.NameserverFirewall(ctx, testCred(""), srv, false)
	if err != nil || len(acc.Entries) != 0 {
		t.Fatalf("close: %+v %v", acc, err)
	}
	if got := m.instances()[0].Groups; !slices.Equal(got, before) || m.group(vpcUSE, DNSGroup) == nil {
		t.Fatalf("after close %v (before %v)", got, before)
	}
	if _, err := p.NameserverFirewall(ctx, testCred(""), srv, false); err != nil || m.count("ModifyNetworkInterfaceAttribute") != mods+1 {
		t.Fatalf("second close: %v", err)
	}
	// An Elastic IP is fixed.
	m.set(func(m *mockAWS) { m.Insts[inst.ID].ElasticIP = true })
	if acc, err := p.NameserverFirewall(ctx, testCred(""), srv, true); err != nil || !acc.AddressFixed {
		t.Fatalf("elastic ip: %+v %v", acc, err)
	}
	if m.count("RunInstances") != 1 || m.count("TerminateInstances") != 0 {
		t.Fatal("the instance was recreated")
	}
}

// TestNameserverFirewallDenied: without ec2:ModifyNetworkInterfaceAttribute
// the call fails with permission_denied naming the action.
func TestNameserverFirewallDenied(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	inst, err := p.Create(ctx, testCred(""), linuxRequest("cprv_ns-2"))
	if err != nil {
		t.Fatal(err)
	}
	m.set(func(m *mockAWS) { m.Denied["ModifyNetworkInterfaceAttribute"] = true })
	_, err = p.NameserverFirewall(ctx, testCred(""), cloud.NameserverServer{Region: "us-east-1", InstanceID: inst.ID}, true)
	var e *apiv1.Error
	if apiv1.CodeOf(err) != apiv1.CodePermissionDenied || !errors.As(err, &e) || e.Details["action"] != NameserverPermissions()[0] {
		t.Fatalf("err %v", err)
	}
	if _, err := p.NameserverFirewall(ctx, testCred(""), cloud.NameserverServer{Region: "us-east-1", InstanceID: "i-0ffffffffffffffff"}, true); apiv1.CodeOf(err) != apiv1.CodeNotFound {
		t.Fatalf("missing instance: %v", err)
	}
}

// TestFirewallPlanNameserver: the estimate lists the DNS group's UDP and
// TCP 53 entries, after the existing TCP entries, created when missing and
// reused once present.
func TestFirewallPlanNameserver(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	req := firewallReq(linuxRequest("cprv_ns-3"))
	base, err := p.FirewallPlan(ctx, testCred(""), req)
	if err != nil {
		t.Fatal(err)
	}
	req.Nameserver = true
	plan, err := p.FirewallPlan(ctx, testCred(""), req)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Entries) != len(base.Entries)+2 || plan.Validate() != nil {
		t.Fatalf("plan %+v", plan)
	}
	for i, e := range base.Entries {
		if plan.Entries[i].Name != e.Name || plan.Entries[i].Protocol != "tcp" {
			t.Fatalf("existing entry %d changed: %+v", i, plan.Entries[i])
		}
	}
	ns := plan.Entries[len(base.Entries):]
	if ns[0].Protocol != "udp" || ns[1].Protocol != "tcp" || ns[0].Name != DNSGroup || ns[0].Action != apiv1.CloudFirewallCreate ||
		ns[0].Ports[0] != 53 || ns[0].Purpose != apiv1.FirewallPurposeRole {
		t.Fatalf("ns entries %+v", ns)
	}
	g := m.addGroup("us-east-1", vpcUSE, DNSGroup, []int{53})
	g.UDPPorts = []int{53}
	plan, err = p.FirewallPlan(ctx, testCred(""), req)
	if err != nil {
		t.Fatal(err)
	}
	if ns := plan.Entries[len(base.Entries):]; ns[0].Action != apiv1.CloudFirewallReuse || ns[1].Action != apiv1.CloudFirewallReuse {
		t.Fatalf("reuse %+v", ns)
	}
}
