package routing

import (
	"testing"

	apiv1 "meridian/api/v1"
)

// TestBuildFollowsRolloutSpecs: during a staged rollout (card 28) a route
// lists only edges whose own spec delivers the service, so lookups never
// redirect to an edge that has not received it yet.
func TestBuildFollowsRolloutSpecs(t *testing.T) {
	site := "site_00000000000000000000000004"
	n1 := apiv1.NodeIdentity{ID: "node_00000000000000000000000004", Hostname: "sfo-1", SiteID: site,
		Membership: apiv1.MembershipApproved, Roles: []apiv1.Role{apiv1.RoleEdge}}
	n2 := n1
	n2.ID, n2.Hostname = "node_00000000000000000000000008", "sfo-2"
	share := "share_00000000000000000000000004"
	sv := apiv1.Service{ID: "svc_00000000000000000000000004", Revision: 2, PathPrefix: "/", Origin: apiv1.ServiceOrigin{ShareID: share},
		Targets: apiv1.ServiceTargets{SiteIDs: []string{site}}}
	z := apiv1.ZoneRoute{ID: "zone_00000000000000000000000004", ServiceID: sv.ID, SiteID: site, Hostname: "dl.example.test",
		EdgeDomain: "edge.example.test", LookupNodeIDs: []string{}}
	in := Inputs{Routes: []apiv1.ZoneRoute{z}, Nodes: []apiv1.NodeIdentity{n1, n2}, Services: map[string]apiv1.Service{sv.ID: sv},
		Member: func(string, string) bool { return true }}
	p := Build(in)
	if len(p.hosts[n1.ID][sv.ID]) != 1 || len(p.hosts[n2.ID][sv.ID]) != 1 {
		t.Fatalf("without rollout: %v", p.hosts)
	}
	// n2 is not released for a new service: no spec at all.
	in.Effective = func(s apiv1.Service, node string) (apiv1.Service, bool) { return s, node != n2.ID }
	p = Build(in)
	if len(p.hosts[n1.ID][sv.ID]) != 1 || p.hosts[n2.ID] != nil {
		t.Fatalf("with rollout: %v", p.hosts)
	}
}

// TestBuildCarriesSuspension (card 19b): a suspended customer's routes
// reach lookups with the reason; other customers' routes on the same
// lookup and unowned services stay unmarked.
func TestBuildCarriesSuspension(t *testing.T) {
	site := "site_00000000000000000000000004"
	lk := apiv1.NodeIdentity{ID: "node_0000000000000000000000000c", Hostname: "sfo-lookup-1", SiteID: site,
		Membership: apiv1.MembershipApproved, Roles: []apiv1.Role{apiv1.RoleLookup}}
	share := "share_00000000000000000000000004"
	svc := func(id, cust string) apiv1.Service {
		return apiv1.Service{ID: id, Revision: 1, PathPrefix: "/", CustomerID: cust, Origin: apiv1.ServiceOrigin{ShareID: share},
			Targets: apiv1.ServiceTargets{SiteIDs: []string{site}}, PolicyTTLSeconds: 60}
	}
	a := svc("svc_0000000000000000000000000a", "cust_0000000000000000000000000a")
	b := svc("svc_0000000000000000000000000b", "cust_0000000000000000000000000b")
	u := svc("svc_0000000000000000000000000c", "")
	zone := func(id, sv, host string) apiv1.ZoneRoute {
		return apiv1.ZoneRoute{ID: id, ServiceID: sv, SiteID: site, Hostname: host, EdgeDomain: "edge.example.test", LookupNodeIDs: []string{lk.ID}}
	}
	in := Inputs{Routes: []apiv1.ZoneRoute{zone("zone_0000000000000000000000000a", a.ID, "a.example.test"),
		zone("zone_0000000000000000000000000b", b.ID, "b.example.test"), zone("zone_0000000000000000000000000c", u.ID, "u.example.test")},
		Nodes: []apiv1.NodeIdentity{lk}, Services: map[string]apiv1.Service{a.ID: a, b.ID: b, u.ID: u},
		Blocked: map[string]apiv1.SuspensionReason{a.CustomerID: apiv1.SuspendedByOperator}}
	check := func(want map[string]apiv1.SuspensionReason) {
		t.Helper()
		rs := Build(in).LookupRoutes(lk.ID)
		if len(rs) != 3 {
			t.Fatalf("routes: %+v", rs)
		}
		for _, r := range rs {
			if r.Suspended != want[r.ServiceID] {
				t.Errorf("%s: suspended %q, want %q", r.ServiceID, r.Suspended, want[r.ServiceID])
			}
		}
	}
	check(map[string]apiv1.SuspensionReason{a.ID: apiv1.SuspendedByOperator})
	in.Blocked = map[string]apiv1.SuspensionReason{b.CustomerID: apiv1.SuspendedOverQuota}
	check(map[string]apiv1.SuspensionReason{b.ID: apiv1.SuspendedOverQuota})
	in.Blocked = nil
	check(nil)
}