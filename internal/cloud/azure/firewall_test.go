package azure

import (
	"context"
	"slices"
	"strconv"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
)

// TestFirewallPlanMatchesTemplate (card CS7): the plan lists exactly the
// security rules of the per-server NSG the deployment template carries,
// for every role combination, without calling Azure.
func TestFirewallPlanMatchesTemplate(t *testing.T) {
	ctx := context.Background()
	name := "mrd-cprv-0000000000000000000000000g-1"
	for _, roles := range [][]apiv1.Role{
		{apiv1.RoleAgent}, {apiv1.RoleEdge}, {apiv1.RoleAgent, apiv1.RoleEdge, apiv1.RoleLookup}, {apiv1.RoleLookup, apiv1.RoleEdge},
	} {
		m := newMock(t)
		p := m.provider()
		req := createReq(token1)
		req.Bootstrap.Roles = roles
		before := len(m.resourceNames())
		plan, err := p.FirewallPlan(ctx, testCred(""), cloud.FirewallRequest{Region: req.Region, Network: req.Network, Roles: roles})
		if err != nil || plan.Validate() != nil {
			t.Fatalf("%v: %+v %v", roles, plan, err)
		}
		if len(m.resourceNames()) != before {
			t.Fatalf("%v: planning created resources", roles)
		}
		if plan.Lifetime != apiv1.FirewallDeletedWithServer {
			t.Fatalf("lifetime %q", plan.Lifetime)
		}
		if _, err := p.Create(ctx, testCred(""), req); err != nil {
			t.Fatal(err)
		}
		nsg := template(t, m.deployment(name))["Microsoft.Network/networkSecurityGroups"]
		if nsg["name"] != name+"-nsg" {
			t.Fatalf("nsg name %v", nsg["name"])
		}
		rules := nsg["properties"].(map[string]any)["securityRules"].([]any)
		if len(rules) != len(plan.Entries) {
			t.Fatalf("%v: template has %d rules, plan %d", roles, len(rules), len(plan.Entries))
		}
		for i, r := range rules {
			rule := r.(map[string]any)
			props := rule["properties"].(map[string]any)
			e := plan.Entries[i]
			port := strconv.Itoa(e.Ports[0])
			if e.Kind != apiv1.CloudFirewallNSG || e.Name != NSGNamePattern || e.Rule != rule["name"] || e.Action != apiv1.CloudFirewallCreate ||
				port != props["destinationPortRange"] || !slices.Equal(e.Sources, []string{props["sourceAddressPrefix"].(string)}) ||
				props["direction"] != "Inbound" || props["access"] != "Allow" || props["protocol"] != "Tcp" || !e.Public {
				t.Fatalf("%v rule %d: plan %+v, template %+v", roles, i, e, rule)
			}
			if !slices.Contains(roles, e.Roles[0]) {
				t.Fatalf("role %v not requested", e.Roles)
			}
		}
	}
}
