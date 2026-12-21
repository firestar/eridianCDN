package routing

import (
	"slices"
	"testing"

	apiv1 "eridian/api/v1"
)

// TestBuildGlobal (contract v44): a global zone lists the edges of every
// site (or of site_ids), its lookups may be in any site, and the route
// carries the sites with their names and locations (built-in table for
// FRA/SFO/SIN, the lookup's own site included).
func TestBuildGlobal(t *testing.T) {
	fra, sfo, sin, lon := "site_0000000000000000000000000f", "site_00000000000000000000000005", "site_0000000000000000000000000a",
		"site_0000000000000000000000000b"
	sites := map[string]apiv1.Site{fra: {ID: fra, Name: "FRA"}, sfo: {ID: sfo, Name: "SFO"}, sin: {ID: sin, Name: "SIN"},
		lon: {ID: lon, Name: "lon-office", City: "London", Latitude: fp(51.5), Longitude: fp(-0.12)}}
	edge := func(id, host, site string) apiv1.NodeIdentity {
		return apiv1.NodeIdentity{ID: id, Hostname: host, SiteID: site, Membership: apiv1.MembershipApproved, Roles: []apiv1.Role{apiv1.RoleEdge}}
	}
	lookup := func(id, host, site string) apiv1.NodeIdentity {
		return apiv1.NodeIdentity{ID: id, Hostname: host, SiteID: site, Membership: apiv1.MembershipApproved, Roles: []apiv1.Role{apiv1.RoleLookup}}
	}
	nodes := []apiv1.NodeIdentity{edge("node_00000000000000000000000001", "fra-1", fra), edge("node_00000000000000000000000002", "sfo-1", sfo),
		edge("node_00000000000000000000000003", "sin-1", sin), lookup("node_00000000000000000000000004", "sfo-lookup", sfo),
		lookup("node_00000000000000000000000006", "lon-lookup", lon)}
	sv := apiv1.Service{ID: "svc_00000000000000000000000004", Revision: 1, PathPrefix: "/", PolicyTTLSeconds: 60,
		Origin: apiv1.ServiceOrigin{ShareID: "share_00000000000000000000000004"}, Targets: apiv1.ServiceTargets{SiteIDs: []string{fra, sfo, sin}}}
	z := apiv1.ZoneRoute{ID: "zone_00000000000000000000000004", ServiceID: sv.ID, Scope: apiv1.ZoneScopeGlobal, Hostname: "cdn.example.test",
		EdgeDomain: "edge.example.test", LookupNodeIDs: []string{nodes[3].ID, nodes[4].ID}, Strategy: apiv1.StrategyLeastUtilization, Revision: 1}
	in := Inputs{Routes: []apiv1.ZoneRoute{z}, Nodes: nodes, Services: map[string]apiv1.Service{sv.ID: sv}, Sites: sites,
		Member: func(string, string) bool { return true }}
	p := Build(in)
	for _, l := range []string{nodes[3].ID, nodes[4].ID} {
		rs := p.LookupRoutes(l)
		if len(rs) != 1 {
			t.Fatalf("lookup %s routes %+v", l, rs)
		}
		r := rs[0]
		if r.Scope != apiv1.ZoneScopeGlobal || r.SiteID != "" || len(r.Edges) != 3 {
			t.Fatalf("route %+v", r)
		}
		var ids []string
		for _, s := range r.Sites {
			ids = append(ids, s.ID)
			if !s.Located() || s.Name == "" {
				t.Errorf("site %+v without name or location", s)
			}
		}
		if !slices.IsSorted(ids) {
			t.Fatalf("sites %v", ids)
		}
		if len(ids) != 4 {
			t.Fatalf("sites %v (edges' and lookups' sites)", ids)
		}
	}
	// Every edge authorizes both lookups.
	svcs := []apiv1.NodeService{{ServiceID: sv.ID}}
	p.Decorate(nodes[0].ID, svcs)
	if len(svcs[0].LookupNodeIDs) != 2 || len(svcs[0].EdgeHosts) != 1 {
		t.Fatalf("decorate %+v", svcs[0])
	}

	// site_ids restricts the zone: San Francisco's edge is left out.
	z.SiteIDs = []string{fra, sin}
	in.Routes = []apiv1.ZoneRoute{z}
	r := Build(in).LookupRoutes(nodes[3].ID)[0]
	if len(r.Edges) != 2 || slices.ContainsFunc(r.Edges, func(e apiv1.RouteEdge) bool { return e.SiteID == sfo }) {
		t.Fatalf("restricted edges %+v", r.Edges)
	}

	// A site zone is unchanged: no scope, no sites.
	z.Scope, z.SiteIDs, z.SiteID = "", nil, sfo
	in.Routes = []apiv1.ZoneRoute{z}
	r = Build(in).LookupRoutes(nodes[3].ID)[0]
	if r.Scope != "" || len(r.Sites) != 0 || len(r.Edges) != 1 || r.SiteID != sfo {
		t.Fatalf("site zone %+v", r)
	}
}
