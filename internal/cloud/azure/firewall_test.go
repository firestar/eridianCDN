package azure

import (
	"context"
	"slices"
	"strconv"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/cloudtest"
)

// TestFirewallPlanMatchesTemplate (cards CS7, PD2): the plan lists exactly
// the security rules of the per-server NSG the deployment template
// carries, for every role combination, without calling Azure: the role
// ports for everyone, SSH and the control listener for the controller's
// egress address only.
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
		plan, err := p.FirewallPlan(ctx, testCred(""), cloud.FirewallRequest{Region: req.Region, Network: req.Network, Roles: roles, OS: "linux", Control: req.Control})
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
			if e.Kind != apiv1.CloudFirewallNSG || e.Name != NSGNamePattern || e.Rule != rule["name"] || e.Action != apiv1.CloudFirewallCreate ||
				props["direction"] != "Inbound" || props["access"] != "Allow" || props["protocol"] != "Tcp" {
				t.Fatalf("%v rule %d: plan %+v, template %+v", roles, i, e, rule)
			}
			if e.Purpose == apiv1.FirewallPurposeController {
				if e.Rule != ControlRule || e.Public || !slices.Equal(e.Sources, []string{cloudtest.Egress}) || !slices.Equal(e.Ports, []int{22, 7405}) ||
					!slices.Equal(anyStrings(props["sourceAddressPrefixes"]), e.Sources) || !slices.Equal(anyStrings(props["destinationPortRanges"]), []string{"22", "7405"}) {
					t.Fatalf("%v controller rule: plan %+v, template %+v", roles, e, rule)
				}
				continue
			}
			port := strconv.Itoa(e.Ports[0])
			if port != props["destinationPortRange"] || !slices.Equal(e.Sources, []string{props["sourceAddressPrefix"].(string)}) || !e.Public {
				t.Fatalf("%v rule %d: plan %+v, template %+v", roles, i, e, rule)
			}
			if !slices.Contains(roles, e.Roles[0]) {
				t.Fatalf("role %v not requested", e.Roles)
			}
		}
		if last := plan.Entries[len(plan.Entries)-1]; last.Purpose != apiv1.FirewallPurposeController {
			t.Fatalf("%v: no controller rule in %+v", roles, plan.Entries)
		}
	}
}

func anyStrings(v any) []string {
	var out []string
	list, _ := v.([]any)
	for _, x := range list {
		s, _ := x.(string)
		out = append(out, s)
	}
	return out
}
