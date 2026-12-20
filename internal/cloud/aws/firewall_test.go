package aws

import (
	"context"
	"slices"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
)

func firewallReq(r cloud.CreateRequest) cloud.FirewallRequest {
	return cloud.FirewallRequest{Region: r.Region, Network: r.Network, Roles: r.Bootstrap.Roles}
}

// TestFirewallPlanMatchesCreate (card CS7): the plan names the groups,
// ports and sources Create then creates and attaches, changes nothing
// itself, and reports the groups as reused afterwards.
func TestFirewallPlanMatchesCreate(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	req := linuxRequest("cprv_fw-1")
	plan, err := p.FirewallPlan(ctx, testCred(""), firewallReq(req))
	if err != nil {
		t.Fatal(err)
	}
	if m.count("CreateSecurityGroup") != 0 || m.count("AuthorizeSecurityGroupIngress") != 0 {
		t.Fatal("planning changed security groups")
	}
	if plan.Lifetime != apiv1.FirewallKept || plan.Note != "" || len(plan.Entries) != 2 || plan.Validate() != nil {
		t.Fatalf("plan: %+v", plan)
	}
	for _, e := range plan.Entries {
		if e.Kind != apiv1.CloudFirewallSecurityGroup || e.Action != apiv1.CloudFirewallCreate || e.Protocol != "tcp" ||
			!slices.Equal(e.Sources, []string{"0.0.0.0/0", "::/0"}) || !e.Public || e.Scope != "vpc "+vpcUSE {
			t.Fatalf("entry: %+v", e)
		}
	}
	if _, err := p.Create(ctx, testCred(""), req); err != nil {
		t.Fatal(err)
	}
	// Create made exactly the planned groups, with the planned ports (the
	// mock only records a port authorized from 0.0.0.0/0 and ::/0), and
	// attached them in plan order.
	var ids []string
	for _, e := range plan.Entries {
		g := m.group(vpcUSE, e.Name)
		if g == nil || !slices.Equal(g.Ports, e.Ports) || g.Tags["eridian-role"] != string(e.Roles[0]) {
			t.Fatalf("group %s after create: %+v", e.Name, g)
		}
		ids = append(ids, g.ID)
	}
	if got := groupIDs(m.instances()[0].Params); !slices.Equal(got, ids) || m.count("CreateSecurityGroup") != len(plan.Entries) {
		t.Fatalf("attached %v, planned %v", got, ids)
	}
	again, err := p.FirewallPlan(ctx, testCred(""), firewallReq(req))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range again.Entries {
		if e.Action != apiv1.CloudFirewallReuse || !slices.Equal(e.Sources, []string{"0.0.0.0/0", "::/0"}) || !e.Public {
			t.Fatalf("after create: %+v", e)
		}
	}

	// An operator narrowed the agent group; the edge group exists without
	// its port: reuse with the narrowed source, create the missing rule.
	m2 := newMock(t)
	m2.set(func(m *mockAWS) {
		m.addGroup("us-east-1", vpcUSE, "eridian-nodes-agent", []int{7401}).Sources = []string{"10.0.0.0/8"}
		m.addGroup("us-east-1", vpcUSE, "eridian-nodes-edge", nil)
	})
	p2 := m2.provider()
	plan2, err := p2.FirewallPlan(ctx, testCred(""), firewallReq(req))
	if err != nil {
		t.Fatal(err)
	}
	agent, edge := plan2.Entries[0], plan2.Entries[1]
	if agent.Action != apiv1.CloudFirewallReuse || !slices.Equal(agent.Sources, []string{"10.0.0.0/8"}) || agent.Public {
		t.Fatalf("narrowed agent: %+v", agent)
	}
	if edge.Action != apiv1.CloudFirewallCreate || !strings.Contains(edge.Note, "adds the rule") || !edge.Public {
		t.Fatalf("edge without port: %+v", edge)
	}
	if _, err := p2.Create(ctx, testCred(""), linuxRequest("cprv_fw-2")); err != nil {
		t.Fatal(err)
	}
	if m2.count("CreateSecurityGroup") != 0 || m2.count("AuthorizeSecurityGroupIngress") != 1 {
		t.Fatalf("create after plan2: creates %d authorizes %d", m2.count("CreateSecurityGroup"), m2.count("AuthorizeSecurityGroupIngress"))
	}

	// Lookup role only: one group.
	lk := req
	lk.Bootstrap.Roles = []apiv1.Role{apiv1.RoleLookup}
	plan3, err := p.FirewallPlan(ctx, testCred(""), firewallReq(lk))
	if err != nil || len(plan3.Entries) != 1 || plan3.Entries[0].Name != "eridian-nodes-lookup" || !slices.Equal(plan3.Entries[0].Ports, []int{7402}) {
		t.Fatalf("lookup plan: %+v %v", plan3, err)
	}

	// DescribeSecurityGroups denied: the entries are unknown, with a note;
	// not an error.
	m3 := newMock(t)
	m3.set(func(m *mockAWS) { m.Denied["DescribeSecurityGroups"] = true })
	plan4, err := m3.provider().FirewallPlan(ctx, testCred(""), firewallReq(req))
	if err != nil || len(plan4.Entries) != 2 || plan4.Entries[0].Action != apiv1.CloudFirewallUnknown || !strings.Contains(plan4.Note, "could not list security groups") {
		t.Fatalf("denied describe: %+v %v", plan4, err)
	}
	if strings.Contains(plan4.Note, mockSecret) || strings.Contains(plan4.Note, mockAccessKey) {
		t.Fatal("note leaks credentials")
	}

	// Not a subnet: invalid_argument.
	bad := firewallReq(req)
	bad.Network = "edge-net"
	if _, err := p.FirewallPlan(ctx, testCred(""), bad); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("bad network: %v", err)
	}
}
