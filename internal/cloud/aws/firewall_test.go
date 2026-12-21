package aws

import (
	"context"
	"slices"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/cloudtest"
)

func firewallReq(r cloud.CreateRequest) cloud.FirewallRequest {
	return cloud.FirewallRequest{Region: r.Region, Network: r.Network, Roles: r.Bootstrap.Roles, OS: "linux", Control: r.Control, Web: r.Web}
}

// TestFirewallPlanMatchesCreate (cards CS7, PD2): the plan names the
// groups, ports and sources Create then creates and attaches, changes
// nothing itself, and reports the groups as reused afterwards. The role
// groups are open to the internet; the controller access group opens SSH
// and the control listener to the egress address only.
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
	if plan.Lifetime != apiv1.FirewallKept || plan.Note != "" || len(plan.Entries) != 3 || plan.Validate() != nil {
		t.Fatalf("plan: %+v", plan)
	}
	for _, e := range plan.Entries[:2] {
		if e.Kind != apiv1.CloudFirewallSecurityGroup || e.Action != apiv1.CloudFirewallCreate || e.Protocol != "tcp" ||
			!slices.Equal(e.Sources, []string{"0.0.0.0/0", "::/0"}) || !e.Public || e.Scope != "vpc "+vpcUSE || e.Purpose != apiv1.FirewallPurposeRole {
			t.Fatalf("entry: %+v", e)
		}
	}
	if c := plan.Entries[2]; c.Name != ControlGroup || c.Public || c.Purpose != apiv1.FirewallPurposeController ||
		!slices.Equal(c.Ports, []int{22, 7405}) || !slices.Equal(c.Sources, []string{cloudtest.Egress}) || c.Action != apiv1.CloudFirewallCreate {
		t.Fatalf("control entry: %+v", c)
	}
	if _, err := p.Create(ctx, testCred(""), req); err != nil {
		t.Fatal(err)
	}
	// Create made exactly the planned groups, with the planned ports and
	// sources, and attached them in plan order.
	var ids []string
	for _, e := range plan.Entries {
		g := m.group(vpcUSE, e.Name)
		if g == nil {
			t.Fatalf("group %s not created", e.Name)
		}
		if e.Purpose == apiv1.FirewallPurposeController {
			for _, port := range e.Ports {
				if !slices.Equal(g.Rules[port], e.Sources) {
					t.Fatalf("control group port %d: %v", port, g.Rules[port])
				}
			}
		} else if !slices.Equal(g.Ports, e.Ports) || g.Tags["eridian-role"] != string(e.Roles[0]) {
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
		if e.Action != apiv1.CloudFirewallReuse || e.Public != (e.Purpose == apiv1.FirewallPurposeRole) {
			t.Fatalf("after create: %+v", e)
		}
	}

	// An operator narrowed the agent group; the edge group exists without
	// its port; a control group still allows an old egress address: reuse
	// the narrowed source, create the missing rule, move the control
	// group to the current egress address.
	m2 := newMock(t)
	m2.set(func(m *mockAWS) {
		m.addGroup("us-east-1", vpcUSE, "eridian-nodes-agent", []int{7401}).Sources = []string{"10.0.0.0/8"}
		m.addGroup("us-east-1", vpcUSE, "eridian-nodes-edge", nil)
		m.addGroup("us-east-1", vpcUSE, ControlGroup, nil).Rules[22] = []string{"203.0.113.99/32"}
	})
	p2 := m2.provider()
	plan2, err := p2.FirewallPlan(ctx, testCred(""), firewallReq(req))
	if err != nil {
		t.Fatal(err)
	}
	agent, edge, ctl := plan2.Entries[0], plan2.Entries[1], plan2.Entries[2]
	if agent.Action != apiv1.CloudFirewallReuse || !slices.Equal(agent.Sources, []string{"10.0.0.0/8"}) || agent.Public {
		t.Fatalf("narrowed agent: %+v", agent)
	}
	if edge.Action != apiv1.CloudFirewallCreate || !strings.Contains(edge.Note, "adds the rule") || !edge.Public {
		t.Fatalf("edge without port: %+v", edge)
	}
	if ctl.Action != apiv1.CloudFirewallCreate || !strings.Contains(ctl.Note, "other sources are removed") {
		t.Fatalf("stale control group: %+v", ctl)
	}
	if _, err := p2.Create(ctx, testCred(""), linuxRequest("cprv_fw-2")); err != nil {
		t.Fatal(err)
	}
	if m2.count("CreateSecurityGroup") != 0 || m2.count("AuthorizeSecurityGroupIngress") != 3 || m2.count("RevokeSecurityGroupIngress") != 1 {
		t.Fatalf("create after plan2: creates %d authorizes %d revokes %d", m2.count("CreateSecurityGroup"),
			m2.count("AuthorizeSecurityGroupIngress"), m2.count("RevokeSecurityGroupIngress"))
	}
	if g := m2.group(vpcUSE, ControlGroup); !slices.Equal(g.Rules[22], []string{cloudtest.Egress}) {
		t.Fatalf("control group after create: %+v", g.Rules)
	}

	// Lookup role only: the peer group (card PD3 gap 2: the lookup's peer
	// listener, entry labelled lookup), its group and the control group;
	// web on an edge adds 80/443 for everyone.
	lk := req
	lk.Bootstrap.Roles = []apiv1.Role{apiv1.RoleLookup}
	plan3, err := p.FirewallPlan(ctx, testCred(""), firewallReq(lk))
	if err != nil || len(plan3.Entries) != 3 || plan3.Entries[0].Name != "eridian-nodes-agent" || !slices.Equal(plan3.Entries[0].Ports, []int{7401}) ||
		!slices.Equal(plan3.Entries[0].Roles, []apiv1.Role{apiv1.RoleLookup}) ||
		plan3.Entries[1].Name != "eridian-nodes-lookup" || !slices.Equal(plan3.Entries[1].Ports, []int{7402}) {
		t.Fatalf("lookup plan: %+v %v", plan3, err)
	}
	web := req
	web.Web = true
	plan5, err := p.FirewallPlan(ctx, testCred(""), firewallReq(web))
	if err != nil || len(plan5.Entries) != 4 || plan5.Entries[3].Name != WebGroup || !slices.Equal(plan5.Entries[3].Ports, []int{80, 443}) || !plan5.Entries[3].Public {
		t.Fatalf("web plan: %+v %v", plan5, err)
	}

	// DescribeSecurityGroups denied: the entries are unknown, with a note;
	// not an error.
	m3 := newMock(t)
	m3.set(func(m *mockAWS) { m.Denied["DescribeSecurityGroups"] = true })
	plan4, err := m3.provider().FirewallPlan(ctx, testCred(""), firewallReq(req))
	if err != nil || len(plan4.Entries) != 3 || plan4.Entries[0].Action != apiv1.CloudFirewallUnknown || !strings.Contains(plan4.Note, "could not list security groups") {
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
