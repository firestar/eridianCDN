package cloud_test

import (
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/fake"
)

// TestEstimateCarriesFirewallPlan (card CS7): the estimate carries the
// adapter's inbound firewall plan for the request's roles; a planning
// failure leaves a note but never fails the estimate; the provision
// records the reviewed plan once (not inside its estimate).
func TestEstimateCarriesFirewallPlan(t *testing.T) {
	f := newFixture(t)
	f.start()
	a := f.account("Sandbox", "fake-main")
	req := request(a.ID, 1)
	req.Roles = []apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge}
	est, err := f.svc.Estimate(f.ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	fw := est.Firewall
	if fw == nil || len(fw.Entries) != 3 || fw.Lifetime != apiv1.FirewallKept || fw.Validate() != nil {
		t.Fatalf("firewall: %+v", fw)
	}
	if fw.Entries[0].Name != "eridian-nodes-agent" || fw.Entries[1].Name != "eridian-nodes-edge" ||
		fw.Entries[1].Ports[0] != 7403 || !fw.Entries[0].Public || fw.Entries[0].Action != apiv1.CloudFirewallCreate {
		t.Fatalf("entries: %+v", fw.Entries)
	}
	// Card PD2: SSH and the control listener only from the controller.
	if c := fw.Entries[2]; c.Purpose != apiv1.FirewallPurposeController || c.Public || len(c.Sources) != 1 || c.Sources[0] != "198.51.100.7/32" {
		t.Fatalf("control entry: %+v", c)
	}
	// An existing rule is reused with its (narrowed) sources.
	f.fp.Set(func(p *fake.Provider) { p.FirewallExisting = map[string][]string{"eridian-nodes-edge": {"192.0.2.0/24"}} })
	est, _ = f.svc.Estimate(f.ctx, req)
	if e := est.Firewall.Entries[1]; e.Action != apiv1.CloudFirewallReuse || e.Public || e.Sources[0] != "192.0.2.0/24" {
		t.Fatalf("reused: %+v", e)
	}
	// The planner failing: a note, no entries, the estimate still works.
	f.fp.Set(func(p *fake.Provider) {
		p.FirewallExisting = nil
		p.FirewallErr = apiv1.NewError(apiv1.CodeUnavailable, "describe timed out")
	})
	est, err = f.svc.Estimate(f.ctx, req)
	if err != nil || est.Firewall == nil || len(est.Firewall.Entries) != 0 || !strings.Contains(est.Firewall.Note, "describe timed out") {
		t.Fatalf("failed plan: %+v %v", est.Firewall, err)
	}
	f.fp.Set(func(p *fake.Provider) { p.FirewallErr = nil })
	est, _ = f.svc.Estimate(f.ctx, req)
	req.ConfirmMonthlyUSDMicros = est.MonthlyUSDMicros
	p, _, err := f.svc.CreateProvision(f.ctx, f.owner, req)
	if err != nil {
		t.Fatal(err)
	}
	if p.Firewall == nil || len(p.Firewall.Entries) != 3 || p.Estimate.Firewall != nil {
		t.Fatalf("recorded: %+v / %+v", p.Firewall, p.Estimate.Firewall)
	}
	got, err := f.svc.GetProvision(f.ctx, p.ID)
	if err != nil || got.Firewall == nil || got.Firewall.Entries[1].Name != "eridian-nodes-edge" {
		t.Fatalf("stored: %+v %v", got.Firewall, err)
	}
	if f.fp.FirewallCalls() < 4 {
		t.Fatalf("planner calls %d", f.fp.FirewallCalls())
	}
}

// TestSampleFirewallShapes: the fake plans in each provider's shape
// (browser fixtures).
func TestSampleFirewallShapes(t *testing.T) {
	roles := []apiv1.Role{apiv1.RoleAgent, apiv1.RoleLookup}
	for name, want := range map[apiv1.CloudProvider]struct {
		kind     apiv1.CloudFirewallKind
		first    string
		lifetime string
	}{
		apiv1.CloudAWS:   {apiv1.CloudFirewallSecurityGroup, "eridian-nodes-agent", apiv1.FirewallKept},
		apiv1.CloudAzure: {apiv1.CloudFirewallNSG, "mrd-<token>-nsg", apiv1.FirewallDeletedWithServer},
		apiv1.CloudGCP:   {apiv1.CloudFirewallRule, "eridian-peer-edge-vpc", apiv1.FirewallKept},
	} {
		plan := fake.SampleFirewall(name, cloudFirewallReq("edge-vpc", roles), nil)
		if len(plan.Entries) != 2 || plan.Entries[0].Kind != want.kind || plan.Entries[0].Name != want.first ||
			plan.Lifetime != want.lifetime || plan.Entries[1].Ports[0] != 7402 || plan.Validate() != nil || !plan.Entries[0].Public {
			t.Errorf("%s: %+v", name, plan)
		}
	}
	shared := fake.SampleFirewall(apiv1.CloudGCP, cloudFirewallReq("shared-vpc", roles), nil)
	if len(shared.Entries) != 0 || !strings.Contains(shared.Note, "Shared VPC") {
		t.Errorf("shared: %+v", shared)
	}
}

func cloudFirewallReq(network string, roles []apiv1.Role) cloud.FirewallRequest {
	return cloud.FirewallRequest{Region: "us-west-1", Network: network, Roles: roles}
}
