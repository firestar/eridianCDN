package routing

import (
	"net/http"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
)

// TestBuildProxyRoutes (card PG4): a zone of a proxy service reaches its
// lookups as a proxy route (no share, no index) listing every edge that
// delivers the service; mid-rollout edges still on a share spec are left out.
func TestBuildProxyRoutes(t *testing.T) {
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
	in := Inputs{Routes: []apiv1.ZoneRoute{z}, Nodes: []apiv1.NodeIdentity{lk, n1, n2}, Services: map[string]apiv1.Service{sv.ID: sv}}
	rs := Build(in).LookupRoutes(lk.ID)
	if len(rs) != 1 || !rs[0].Proxy || rs[0].ShareID != "" || len(rs[0].Edges) != 2 {
		t.Fatalf("proxy route: %+v", rs)
	}
	if w, _ := want(rs); len(w) != 2 {
		t.Fatalf("edges to probe: %v", w)
	}
	if _, pairs := want(rs); len(pairs) != 0 {
		t.Fatalf("proxy route syncs indexes: %v", pairs)
	}
	// n2 still runs the previous (share) spec of the service.
	in.Effective = func(s apiv1.Service, node string) (apiv1.Service, bool) {
		if node == n2.ID {
			s.Origin = apiv1.ServiceOrigin{ShareID: "share_00000000000000000000000004"}
		}
		return s, true
	}
	in.Member = func(string, string) bool { return true }
	if rs = Build(in).LookupRoutes(lk.ID); len(rs[0].Edges) != 1 || rs[0].Edges[0].NodeID != n1.ID {
		t.Fatalf("mixed rollout edges: %+v", rs[0].Edges)
	}
}

// TestLookupProxyRoute (card PG4): a proxy route redirects any path to a
// serving, healthy edge without any replica index, and answers 503 when no
// edge serves the service.
func TestLookupProxyRoute(t *testing.T) {
	w := newWorld(t, false, func(ca *testCA, lid string) []*testEdge {
		return []*testEdge{newEdge(t, ca, "sfo-edge-01", siteSFO, lid), newEdge(t, ca, "sfo-edge-02", siteSFO, lid)}
	})
	w.snap.update(func(s *apiv1.ClusterSnapshot) {
		s.Routes = append([]apiv1.NodeRoute(nil), s.Routes...) // the lookup reads the old slice
		r := &s.Routes[0]
		r.Proxy, r.ShareID, r.Exclusions = true, "", nil
	})
	// Nothing was ever written to any edge: a share route would 404/503.
	loc := location(t, w.waitStatus(http.StatusTemporaryRedirect, "http://sfo.cdn.mysite.com/share/test/videos/a.mp4?w=1"))
	if !strings.HasSuffix(loc, "/share/test/videos/a.mp4?w=1") || !strings.Contains(loc, ".cdn.mysite.com") {
		t.Fatalf("location %q", loc)
	}
	// Index pairs of the former share route are forgotten; none are added.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		w.lookup.mu.Lock()
		pairs := len(w.lookup.pairs)
		w.lookup.mu.Unlock()
		if pairs == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("proxy route keeps %d replica indexes", pairs)
		}
	}
	for _, e := range w.edges {
		e.load.down.Store(true)
	}
	rec := w.waitStatus(http.StatusServiceUnavailable, "http://sfo.cdn.mysite.com/share/test/videos/a.mp4")
	if !strings.Contains(rec.Body.String(), "no edge serving this proxy service") {
		t.Fatalf("503 body: %s", rec.Body.String())
	}
}
