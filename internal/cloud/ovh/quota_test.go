package ovh

import (
	"context"
	"slices"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/ovh/ovhmock"
)

func ptr(n int) *int { return &n }

// zeroQuota sets every region's security group and rule quota to 0, as a
// real OVHcloud CA project reported on 2026-12-26/27 (card B11).
func zeroQuota(m *mockOVH) {
	m.set(func(m *mockOVH) {
		for i := range m.Regions {
			m.Regions[i].GroupQuota, m.Regions[i].RuleQuota = ptr(0), ptr(0)
		}
	})
}

// defaultGroup returns the region's default group ID and a copy of its
// rules' IDs.
func defaultGroup(t *testing.T, m *mockOVH, region string) (string, []string) {
	t.Helper()
	m.Mu.Lock()
	defer m.Mu.Unlock()
	for _, g := range m.Groups {
		if g.Region == region && g.Name == ovhmock.DefaultGroup {
			var ids []string
			for _, r := range g.Rules {
				ids = append(ids, r.ID+"|"+r.Direction+"|"+r.Ethertype+"|"+r.Protocol)
			}
			slices.Sort(ids)
			return g.ID, ids
		}
	}
	t.Fatal("no default group")
	return "", nil
}

func onlyDefaultGroups(t *testing.T, m *mockOVH) {
	t.Helper()
	m.Mu.Lock()
	defer m.Mu.Unlock()
	for _, g := range m.Groups {
		if g.Name != ovhmock.DefaultGroup {
			t.Errorf("group created despite the quota: %s in %s", g.Name, g.Region)
		}
	}
}

func calls(m *mockOVH, op string) int {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	n := 0
	for _, c := range m.Calls {
		if c.Op == op {
			n++
		}
	}
	return n
}

// The credential check reports a zero quota as the quota (with the limit
// per region and the fallback), not as a role problem, and no longer
// tells the user to delete unused resources.
func TestValidateReportsSecurityGroupQuota(t *testing.T) {
	m := newMock(t)
	zeroQuota(m)
	acc, err := m.provider().Validate(context.Background(), goodCred)
	if err != nil || len(acc.Missing) != 0 {
		t.Fatalf("validate: %+v %v", acc, err)
	}
	all := strings.Join(acc.Unverified, "\n")
	for _, want := range []string{"refused by the project's quota, not by the role", "security_group quota is reached",
		"no room in 3 of 3 regions", "GRA11 security_group 1/0, security_group_rule 4/0", "default group unchanged",
		"own firewall", "OVHcloud support", "does not include security groups"} {
		if !strings.Contains(all, want) {
			t.Errorf("unverified lacks %q: %s", want, all)
		}
	}
	for _, bad := range []string{"delete unused", "Quota and Regions"} {
		if strings.Contains(all, bad) {
			t.Errorf("unverified says %q: %s", bad, all)
		}
	}
	onlyDefaultGroups(t, m)
}

// Regions without room stay available: their servers use the host
// firewall.
func TestRegionsStayAvailableWithoutGroupRoom(t *testing.T) {
	m := newMock(t)
	zeroQuota(m)
	regions, err := m.provider().Regions(context.Background(), goodCred)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range regions {
		if r.ID == "GRA11" && (!r.Available || r.Detail != "") {
			t.Fatalf("GRA11: %+v", r)
		}
	}
}

// The plan shown is the plan used: with quota 0 the firewall plan lists
// the host firewall (and says why it is weaker); with room, Eridian's own
// groups.
func TestFirewallPlanFollowsQuota(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	req := cloud.FirewallRequest{Region: "GRA11", Network: Network, Roles: []apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge}, OS: "linux",
		Control: cloud.ControlAccess{Sources: egress, ControlPort: 7405}, Web: true, Nameserver: true}
	zeroQuota(m)
	plan, err := p.FirewallPlan(ctx, goodCred, req)
	if err != nil || !plan.HostOnly || plan.Lifetime != apiv1.FirewallDeletedWithServer {
		t.Fatalf("host plan: %+v %v", plan, err)
	}
	for _, want := range []string{"no room for Eridian's security groups in GRA11 (security_group limit 0, used 1", "weaker than a provider firewall",
		"anyone with root", "between the network coming up and the rules loading", "powers off and is deleted"} {
		if !strings.Contains(plan.Warning, want) {
			t.Errorf("warning lacks %q: %s", want, plan.Warning)
		}
	}
	if !strings.Contains(plan.Note, "default security group, unchanged") {
		t.Errorf("note: %s", plan.Note)
	}
	got := map[string][]int{}
	for _, e := range plan.Entries {
		if e.Kind != apiv1.CloudFirewallHost || !strings.Contains(e.Scope, "own firewall") {
			t.Fatalf("entry: %+v", e)
		}
		got[e.Purpose+"/"+e.Protocol] = append(got[e.Purpose+"/"+e.Protocol], e.Ports...)
		if e.Purpose == apiv1.FirewallPurposeController && (e.Public || !slices.Equal(e.Sources, egress)) {
			t.Fatalf("controller entry: %+v", e)
		}
	}
	if !slices.Equal(got["controller/tcp"], []int{22, 7405}) || !slices.Equal(got["role/tcp"], []int{7401, 7403, 53}) ||
		!slices.Equal(got["web/tcp"], []int{80, 443}) || !slices.Equal(got["role/udp"], []int{53}) {
		t.Fatalf("entries: %v", got)
	}
	onlyDefaultGroups(t, m)

	m.set(func(m *mockOVH) {
		for i := range m.Regions {
			m.Regions[i].GroupQuota, m.Regions[i].RuleQuota = ptr(10), ptr(100)
		}
	})
	plan, err = p.FirewallPlan(ctx, goodCred, req)
	if err != nil || plan.HostOnly || plan.Warning != "" || plan.Entries[0].Kind != apiv1.CloudFirewallSecurityGroup {
		t.Fatalf("own groups plan: %+v %v", plan, err)
	}
}

// With quota 0 the server gets the default group unchanged, marked
// eridian-filter=host, and the host firewall in its first-boot data; no
// group or rule is created or changed.
func TestCreateWithZeroGroupQuotaUsesHostFirewall(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	zeroQuota(m)
	defID, before := defaultGroup(t, m, "GRA11")
	inst, err := p.Create(ctx, goodCred, createReq(t, "cprv_q-1"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := p.Get(ctx, goodCred, "GRA11", inst.ID)
	if err != nil || got == nil || got.State != cloud.InstanceRunning {
		t.Fatalf("get: %+v %v", got, err)
	}
	m.Mu.Lock()
	srv := *m.Servers[inst.ID]
	m.Mu.Unlock()
	if !srv.HostFirewall || srv.UnfilteredBoot || !slices.Equal(srv.RequestedGroups, []string{defID}) || srv.Metadata[FilterKey] != FilterHost {
		t.Fatalf("server: host=%v unfiltered=%v groups=%v meta=%v", srv.HostFirewall, srv.UnfilteredBoot, srv.RequestedGroups, srv.Metadata)
	}
	for _, want := range []string{"Content-Type: multipart/mixed", "bootcmd:", "table inet eridian {", "policy drop;", "203.0.113.7/32", "2001:db8::7/128",
		"tcp dport { 22, 7405 } accept", "tcp dport { 7401, 7403, 80, 443 } accept", "eridian:cloud-bootstrap"} {
		if !strings.Contains(srv.UserData, want) {
			t.Errorf("user data lacks %q", want)
		}
	}
	if _, after := defaultGroup(t, m, "GRA11"); !slices.Equal(before, after) {
		t.Fatalf("default group changed: %v -> %v", before, after)
	}
	if calls(m, "sgr.create")+calls(m, "security-group-rules.delete")+calls(m, "ports.update") != 0 {
		t.Fatal("a rule or port was changed")
	}
	onlyDefaultGroups(t, m)

	// The nameserver switch changes nothing at OVHcloud for such a server;
	// the entries say the server's own firewall holds port 53.
	ns := cloud.NameserverServer{Region: "GRA11", InstanceID: inst.ID}
	acc, err := p.NameserverFirewall(ctx, goodCred, ns, true)
	if err != nil || len(acc.Entries) != 2 || acc.Entries[0].Kind != apiv1.CloudFirewallHost || !strings.Contains(acc.Note, "own firewall") {
		t.Fatalf("nameserver on: %+v %v", acc, err)
	}
	if acc, err = p.NameserverFirewall(ctx, goodCred, ns, false); err != nil || len(acc.Entries) != 0 {
		t.Fatalf("nameserver off: %+v %v", acc, err)
	}
	if calls(m, "ports.update") != 0 {
		t.Fatal("the nameserver switch changed the port")
	}
	onlyDefaultGroups(t, m)
	if _, after := defaultGroup(t, m, "GRA11"); !slices.Equal(before, after) {
		t.Fatal("default group changed by the nameserver switch")
	}
	if err := p.Delete(ctx, goodCred, "GRA11", inst.ID); err != nil {
		t.Fatal(err)
	}
}

// With room, Eridian's own groups are used (never the default group).
func TestCreateWithRoomUsesOwnGroups(t *testing.T) {
	m := newMock(t)
	m.set(func(m *mockOVH) {
		for i := range m.Regions {
			m.Regions[i].GroupQuota, m.Regions[i].RuleQuota = ptr(10), ptr(100)
		}
	})
	defID, _ := defaultGroup(t, m, "GRA11")
	inst, err := m.provider().Create(context.Background(), goodCred, createReq(t, "cprv_o-1"))
	if err != nil {
		t.Fatal(err)
	}
	m.Mu.Lock()
	srv := *m.Servers[inst.ID]
	m.Mu.Unlock()
	if srv.HostFirewall || srv.UnfilteredBoot || slices.Contains(srv.RequestedGroups, defID) || srv.Metadata[FilterKey] != "" ||
		strings.Contains(srv.UserData, "eridian-hostfw") {
		t.Fatalf("own groups: %+v", srv.RequestedGroups)
	}
}

// groupUse counts the region's groups and rules in the mock.
func groupUse(m *mockOVH, region string) (groups, rules int) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	for _, g := range m.Groups {
		if g.Region == region {
			groups++
			rules += len(g.Rules)
		}
	}
	return groups, rules
}

// fillQuota sets region's group and rule quota to what is used now.
func fillQuota(m *mockOVH, region string) {
	g, r := groupUse(m, region)
	m.set(func(m *mockOVH) {
		for i := range m.Regions {
			if m.Regions[i].Name == region {
				m.Regions[i].GroupQuota, m.Regions[i].RuleQuota = ptr(g), ptr(r)
			}
		}
	})
}

// A rule quota too small for the new groups' rules (not only the group
// count) picks the host firewall: 8 rules free do not hold the control
// group (4 ingress + 2 egress) and the roles group (4 + 2).
func TestCreateWithSmallRuleQuotaUsesHostFirewall(t *testing.T) {
	m := newMock(t)
	m.set(func(m *mockOVH) {
		for i := range m.Regions {
			if m.Regions[i].Name == "GRA11" {
				m.Regions[i].RuleQuota = ptr(12) // default group 4 rules + 8 free
			}
		}
	})
	inst, err := m.provider().Create(context.Background(), goodCred, createReq(t, "cprv_r-1"))
	if err != nil {
		t.Fatal(err)
	}
	m.Mu.Lock()
	srv := *m.Servers[inst.ID]
	m.Mu.Unlock()
	if !srv.HostFirewall || srv.Metadata[FilterKey] != FilterHost {
		t.Fatalf("server: host=%v meta=%v", srv.HostFirewall, srv.Metadata)
	}
	onlyDefaultGroups(t, m)
}

// Existing Eridian groups for other roles are no room for this server's
// groups (review of B11: any eridian-roles-* group used to count).
func TestShortfallCountsTheGroupsThisServerNeeds(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	agent := cloud.FirewallRequest{Region: "GRA11", Network: Network, Roles: []apiv1.Role{apiv1.RoleAgent}, OS: "linux",
		Control: cloud.ControlAccess{Sources: egress, ControlPort: 7405}}
	req := createReq(t, "cprv_s-1")
	req.Bootstrap.Roles, req.Web = agent.Roles, false
	inst, err := p.Create(ctx, goodCred, req)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Delete(ctx, goodCred, "GRA11", inst.ID); err != nil {
		t.Fatal(err)
	}
	fillQuota(m, "GRA11")
	if plan, err := p.FirewallPlan(ctx, goodCred, agent); err != nil || plan.HostOnly {
		t.Fatalf("agent plan with its groups in place: %+v %v", plan, err)
	}
	edge := agent
	edge.Roles, edge.Web = []apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge}, true
	plan, err := p.FirewallPlan(ctx, goodCred, edge)
	if err != nil || !plan.HostOnly || !strings.Contains(plan.Warning, "needs 2 more group(s)") {
		t.Fatalf("edge plan without room for its groups: %+v %v", plan, err)
	}
}

// A full rule quota answers 409 like an existing rule; when an existing
// group needs a new rule (egress address added) it must fail the create
// instead of attaching the group without its rules.
func TestCreateWithFullRuleQuota(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	inst, err := p.Create(ctx, goodCred, createReq(t, "cprv_r-2"))
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Delete(ctx, goodCred, "GRA11", inst.ID); err != nil {
		t.Fatal(err)
	}
	fillQuota(m, "GRA11")
	req := createReq(t, "cprv_r-3")
	req.Control.Sources = append(slices.Clone(egress), "198.51.100.9/32")
	_, err = p.Create(ctx, goodCred, req)
	if apiv1.CodeOf(err) != apiv1.CodeResourceExhausted || !cloud.IsPermanent(err) || !strings.Contains(err.Error(), "security_group_rule quota is reached") {
		t.Fatalf("create: %v", err)
	}
	m.Mu.Lock()
	n := 0
	for _, s := range m.Servers {
		if s.Metadata[TokenKey] == "cprv_r-3" {
			n++
		}
	}
	m.Mu.Unlock()
	if n != 0 {
		t.Fatalf("server created with an incomplete group: %d", n)
	}
}

func TestQuotaResources(t *testing.T) {
	for msg, want := range map[string][]string{
		"Quota exceeded for resources: ['security_group'].":                       {"security_group"},
		"Quota exceeded for resources: ['security_group', 'security_group_rule']": {"security_group", "security_group_rule"},
		"Quota exceeded for instances: Requested 1, but already used 3 of 3":      nil,
	} {
		if got := quotaResources(msg); !slices.Equal(got, want) {
			t.Errorf("%q: %q", msg, got)
		}
	}
	if h := quotaHint("Quota exceeded for instances: Requested 1"); !strings.Contains(h, "Project Management > Quotas") || strings.Contains(h, "delete") {
		t.Errorf("instance hint: %s", h)
	}
}
