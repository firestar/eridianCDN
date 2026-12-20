package v1

import "testing"

func sampleFirewallPlan() *CloudFirewallPlan {
	p := &CloudFirewallPlan{Lifetime: FirewallKept, Entries: []CloudFirewallEntry{
		{Name: "eridian-nodes-agent", Kind: CloudFirewallSecurityGroup, Action: CloudFirewallReuse, Protocol: "tcp", Ports: []int{7401},
			Sources: []string{"10.0.0.0/8"}, Roles: []Role{RoleAgent}, Scope: "vpc vpc-0abc", Note: "existing group sg-0a1 is used as it is"},
		{Name: "eridian-nodes-edge", Kind: CloudFirewallSecurityGroup, Action: CloudFirewallCreate, Protocol: "tcp", Ports: []int{7403},
			Sources: []string{AnyIPv4, AnyIPv6}, Roles: []Role{RoleEdge}, Scope: "vpc vpc-0abc"},
	}}
	p.MarkPublic()
	return p
}

// TestCloudFirewallGolden pins the v34 firewall fields: a provision with a
// recorded plan; provisions without one encode exactly as before
// (cloud_provision.json).
func TestCloudFirewallGolden(t *testing.T) {
	p := sampleCloudProvision()
	p.Firewall = sampleFirewallPlan()
	if p.Firewall.Entries[0].Public || !p.Firewall.Entries[1].Public {
		t.Fatalf("public: %+v", p.Firewall.Entries)
	}
	checkGolden(t, "cloud_provision_firewall.json", SchemaCloudProvision, p, func() any { return &CloudProvision{} })
}

func TestCloudFirewallValidate(t *testing.T) {
	if err := (*CloudFirewallPlan)(nil).Validate(); err != nil {
		t.Fatal(err)
	}
	if err := sampleFirewallPlan().Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(p *CloudFirewallPlan){
		"kind":     func(p *CloudFirewallPlan) { p.Entries[0].Kind = "acl" },
		"action":   func(p *CloudFirewallPlan) { p.Entries[0].Action = "delete" },
		"name":     func(p *CloudFirewallPlan) { p.Entries[0].Name = "" },
		"ports":    func(p *CloudFirewallPlan) { p.Entries[0].Ports = nil },
		"port":     func(p *CloudFirewallPlan) { p.Entries[0].Ports = []int{70000} },
		"lifetime": func(p *CloudFirewallPlan) { p.Lifetime = "forever" },
	} {
		p := sampleFirewallPlan()
		mut(p)
		if err := p.Validate(); CodeOf(err) != CodeInvalidArgument {
			t.Errorf("%s: %v", name, err)
		}
		pr := sampleCloudProvision()
		pr.Firewall = p
		if err := pr.Validate(); CodeOf(err) != CodeInvalidArgument {
			t.Errorf("provision %s: %v", name, err)
		}
	}
	for _, s := range []string{"0.0.0.0/0", "::/0", "*"} {
		if !IsPublicSource(s) {
			t.Errorf("%s not public", s)
		}
	}
	if IsPublicSource("10.0.0.0/8") || IsPublicSource("sg-0a1") {
		t.Error("private source public")
	}
}
