package routing

import (
	"net/http"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/publish"
)

// TestBuildLeavesOutUnsupportedEdges (contract v47): a route lists only
// edges that have every protecting feature of the service they receive, and
// tells the lookup when only the edge may decide.
func TestBuildLeavesOutUnsupportedEdges(t *testing.T) {
	site := "site_00000000000000000000000004"
	lk := apiv1.NodeIdentity{ID: "node_0000000000000000000000000c", Hostname: "sfo-lookup-1", SiteID: site,
		Membership: apiv1.MembershipApproved, Roles: []apiv1.Role{apiv1.RoleLookup}}
	n1 := apiv1.NodeIdentity{ID: "node_00000000000000000000000004", Hostname: "sfo-1", SiteID: site,
		Membership: apiv1.MembershipApproved, Roles: []apiv1.Role{apiv1.RoleEdge}}
	n2 := n1
	n2.ID, n2.Hostname = "node_00000000000000000000000008", "sfo-2"
	sv := apiv1.Service{ID: "svc_00000000000000000000000004", Revision: 2, PathPrefix: "/", Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP},
		Origin:  apiv1.ServiceOrigin{Kind: apiv1.OriginProxy, Endpoints: []apiv1.OriginEndpoint{{Name: "o", Kind: apiv1.EndpointUpstream, URL: "https://o.example.test"}}},
		Targets: apiv1.ServiceTargets{SiteIDs: []string{site}}, PolicyTTLSeconds: 60}
	z := apiv1.ZoneRoute{ID: "zone_00000000000000000000000004", Revision: 1, ServiceID: sv.ID, SiteID: site, Hostname: "media.example.test",
		EdgeDomain: "edge.example.test", LookupNodeIDs: []string{lk.ID}, Strategy: apiv1.StrategyLeastConnections}
	route := func(edit func(sv *apiv1.Service), effective func(apiv1.Service, string) (apiv1.Service, bool)) apiv1.NodeRoute {
		t.Helper()
		s := sv
		edit(&s)
		in := Inputs{Routes: []apiv1.ZoneRoute{z}, Nodes: []apiv1.NodeIdentity{lk, n1, n2}, Services: map[string]apiv1.Service{s.ID: s}, Effective: effective,
			Edge: &publish.EdgePolicy{Reports: func(id string) (apiv1.EdgeReport, bool) {
				if id == n1.ID {
					return apiv1.EdgeReport{Features: []apiv1.EdgeFeature{apiv1.FeatureAccessRules}}, true
				}
				return apiv1.EdgeReport{}, id == n2.ID
			}}}
		p := Build(in)
		r := p.LookupRoutes(lk.ID)[0]
		if len(r.Edges) != len(p.hosts) {
			t.Errorf("%d edges, %d edges with hosts", len(r.Edges), len(p.hosts))
		}
		return r
	}
	protect := func(sv *apiv1.Service) { sv.Access = &apiv1.AccessRules{DenyIPs: []string{"192.0.2.1"}} }
	if r := route(func(*apiv1.Service) {}, nil); len(r.Edges) != 2 || r.EdgeDecides || r.CORS != nil {
		t.Errorf("plain service: %+v", r)
	}
	if r := route(protect, nil); len(r.Edges) != 1 || r.Edges[0].NodeID != n1.ID || !r.EdgeDecides {
		t.Errorf("protected service: %+v", r)
	}
	// Mid-rollout the old edge still has the unprotected version.
	if r := route(protect, func(s apiv1.Service, id string) (apiv1.Service, bool) {
		if id == n2.ID {
			s.Access = nil
		}
		return s, true
	}); len(r.Edges) != 2 || !r.EdgeDecides {
		t.Errorf("staged rollout: %+v", r)
	}
	if r := route(func(sv *apiv1.Service) {
		sv.CORS = &apiv1.CORS{Origins: []string{"*"}}
		sv.Rules = []apiv1.PathRule{{Name: "r", Redirect: &apiv1.PathRedirect{To: "/x"}}}
	}, nil); len(r.Edges) != 2 || !r.EdgeDecides || r.CORS == nil {
		t.Errorf("redirect rule and cors: %+v", r)
	}
}

// TestLookupLeavesTheAnswerToTheEdge (contract v47, section 4.6): with
// edge_decides a lookup answers a missing file like an existing one.
func TestLookupLeavesTheAnswerToTheEdge(t *testing.T) {
	w := newWorld(t, false, func(ca *testCA, lid string) []*testEdge {
		return []*testEdge{newEdge(t, ca, "sfo-edge-01", siteSFO, lid)}
	})
	w.edges[0].write("a.txt")
	w.waitStatus(http.StatusTemporaryRedirect, "http://sfo.cdn.mysite.com/share/test/a.txt")
	missing := []string{"missing.txt", "dir/", "x.tmp", ".eridian-state", ""}
	for _, p := range missing {
		if rec := w.get("GET", "http://sfo.cdn.mysite.com/share/test/"+p); rec.Code != http.StatusNotFound {
			t.Errorf("without edge_decides %q: %d", p, rec.Code)
		}
	}
	w.snap.update(func(s *apiv1.ClusterSnapshot) { s.Routes[0].EdgeDecides = true })
	for _, p := range append(missing, "a.txt") {
		rec := w.get("GET", "http://sfo.cdn.mysite.com/share/test/"+p+"?eri_sig=x")
		if rec.Code != http.StatusTemporaryRedirect || !strings.HasSuffix(rec.Header().Get("Location"), "/share/test/"+p+"?eri_sig=x") {
			t.Errorf("%q: %d %q", p, rec.Code, rec.Header().Get("Location"))
		}
	}
	w.edges[0].load.down.Store(true)
	w.waitStatus(http.StatusServiceUnavailable, "http://sfo.cdn.mysite.com/share/test/a.txt")
}
