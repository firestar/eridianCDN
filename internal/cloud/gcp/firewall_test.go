package gcp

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

// TestFirewallPlanMatchesCreate (card CS7): the plan lists the rules
// Create inserts (names, ports, sources, target tags), only reads, and
// reports them as reused afterwards; Shared VPC networks get none.
func TestFirewallPlanMatchesCreate(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	req := linuxRequest(testToken)
	req.Bootstrap.Roles = []apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge}
	plan, err := p.FirewallPlan(ctx, testCred(nil), firewallReq(req))
	if err != nil || plan.Validate() != nil {
		t.Fatalf("plan: %+v %v", plan, err)
	}
	if m.count("firewalls.insert") != 0 {
		t.Fatal("planning inserted rules")
	}
	if plan.Lifetime != apiv1.FirewallKept || plan.Note != "" || len(plan.Entries) != 3 {
		t.Fatalf("plan: %+v", plan)
	}
	for _, e := range plan.Entries {
		if e.Action != apiv1.CloudFirewallCreate || e.Kind != apiv1.CloudFirewallRule || e.Public != (e.Purpose == apiv1.FirewallPurposeRole) || e.Scope != "network default" {
			t.Fatalf("entry: %+v", e)
		}
	}
	if c := plan.Entries[2]; c.Name != "eridian-control-default" || c.Purpose != apiv1.FirewallPurposeController ||
		!slices.Equal(c.Sources, []string{cloudtest.Egress}) || !slices.Equal(c.Ports, []int{22, 5986, 7405}) {
		t.Fatalf("control entry: %+v", c)
	}
	if _, err := p.Create(ctx, testCred(nil), req); err != nil {
		t.Fatal(err)
	}
	m.Mu.Lock()
	for _, e := range plan.Entries {
		fw, ok := m.Firewalls[e.Name]
		if !ok || !slices.Equal(fw.SourceRanges, e.Sources) || !slices.Equal(fw.TargetTags, e.Targets) ||
			!slices.Equal(fw.Allowed[0].Ports, portStrings(e.Ports)) || fw.Allowed[0].IPProtocol != e.Protocol {
			m.Mu.Unlock()
			t.Fatalf("created rule %s = %+v, planned %+v", e.Name, fw, e)
		}
	}
	m.Mu.Unlock()
	if m.count("firewalls.insert") != len(plan.Entries) {
		t.Fatalf("inserted %d rules, planned %d", m.count("firewalls.insert"), len(plan.Entries))
	}
	again, err := p.FirewallPlan(ctx, testCred(nil), firewallReq(req))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range again.Entries {
		if e.Action != apiv1.CloudFirewallReuse || (e.Purpose == apiv1.FirewallPurposeRole && !slices.Equal(e.Sources, []string{"0.0.0.0/0"})) {
			t.Fatalf("after create: %+v", e)
		}
	}

	// An operator narrowed and disabled the peer rule: reused as it is
	// with its sources, the note says the port stays closed.
	m.Mu.Lock()
	fw := m.Firewalls["eridian-peer-default"]
	fw.SourceRanges, fw.Disabled = []string{"10.0.0.0/8"}, true
	m.Firewalls["eridian-peer-default"] = fw
	m.Mu.Unlock()
	narrowed, err := p.FirewallPlan(ctx, testCred(nil), firewallReq(req))
	if err != nil || narrowed.Entries[0].Public || !slices.Equal(narrowed.Entries[0].Sources, []string{"10.0.0.0/8"}) ||
		!strings.Contains(narrowed.Entries[0].Note, "disabled") {
		t.Fatalf("narrowed: %+v %v", narrowed, err)
	}

	// Shared VPC: no entries, a note naming the ports and tags.
	sv := req
	sv.Network = "us-central1:shared-sub"
	shared, err := p.FirewallPlan(ctx, testCred(nil), firewallReq(sv))
	if err != nil || len(shared.Entries) != 0 || !strings.Contains(shared.Note, "Shared VPC") || !strings.Contains(shared.Note, "7401, 7403") {
		t.Fatalf("shared: %+v %v", shared, err)
	}

	// Reading rules forbidden: unknown entries and a note, not an error.
	m2 := newMock(t)
	m2.set(func(m *mockGCP) {
		m.Fail["firewalls.get"] = []mockFail{{Status: 403, Reason: "forbidden"}, {Status: 403, Reason: "forbidden"}}
	})
	denied, err := m2.provider().FirewallPlan(ctx, testCred(nil), firewallReq(req))
	if err != nil || denied.Entries[0].Action != apiv1.CloudFirewallUnknown || !strings.Contains(denied.Note, "could not read existing firewall rules") {
		t.Fatalf("denied: %+v %v", denied, err)
	}

	// Not a subnetwork of the zone's region: invalid_argument.
	bad := firewallReq(req)
	bad.Network = "europe-west3:default"
	if _, err := p.FirewallPlan(ctx, testCred(nil), bad); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("bad network: %v", err)
	}
}
