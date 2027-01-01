package routing

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
)

// Direct serving of site services (contract v51 section 5.1).

// TestColocatedSiteDomainStaysWithEdge: on a node running lookup and edge,
// a domain of a site service in the snapshot always goes to the edge
// handler on every listener (port 80 and 443 traffic), never to the
// lookup's 307, even when a route also names it (stored data from before
// the 409); zone hostnames still go to the lookup, other hosts to the
// edge.
func TestColocatedSiteDomainStaysWithEdge(t *testing.T) {
	snap := &fakeSnap{}
	snap.update(func(s *apiv1.ClusterSnapshot) {
		s.Routes = []apiv1.NodeRoute{{Hostname: "eu.cdn.example.com"}, {Hostname: "example.com"}}
		s.Services = []apiv1.NodeService{
			{ServiceID: "svc_00000000000000000000000001", Domains: []string{"example.com", "www.example.com"},
				Delivery: &apiv1.ServiceDelivery{Mode: apiv1.DeliverySite, MaxBodyBytes: apiv1.DefaultSiteMaxBody}},
			{ServiceID: "svc_00000000000000000000000002", Domains: []string{"eu.cdn.example.com"}},
		}
	})
	edge := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusTeapot) })
	l := &Lookup{Snapshots: snap}
	c := &Colocated{}
	c.Set(l)
	for _, kind := range []apiv1.ListenerKind{apiv1.ListenerHTTP, apiv1.ListenerHTTPS} {
		h := c.Wrap(kind, edge)
		do := func(method, host string) *httptest.ResponseRecorder {
			r := httptest.NewRequest(method, "http://"+host+"/api/login", strings.NewReader("user=a"))
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			return w
		}
		for _, host := range []string{"example.com", "EXAMPLE.com:443", "www.example.com:80"} {
			for _, m := range []string{http.MethodGet, http.MethodPost} {
				if w := do(m, host); w.Code != http.StatusTeapot {
					t.Fatalf("%s %s %s went to the lookup: %d %s", kind, m, host, w.Code, w.Body.String())
				}
			}
		}
		if w := do(http.MethodGet, "eu.cdn.example.com"); w.Code == http.StatusTeapot {
			t.Fatalf("%s: zone hostname stayed with the edge", kind)
		}
	}
	if !l.SiteDomain("www.example.com:8443") || l.SiteDomain("eu.cdn.example.com") || l.SiteDomain("other.example.com") {
		t.Fatal("SiteDomain")
	}
	var none *Lookup
	if none.SiteDomain("example.com") {
		t.Fatal("nil lookup")
	}
}

// TestBuildSkipsSiteServices: a route whose service is in delivery mode
// site (stored before the controller refused it) gives lookups no route
// and edges no edge host names.
func TestBuildSkipsSiteServices(t *testing.T) {
	site := "site_00000000000000000000000004"
	lk := apiv1.NodeIdentity{ID: "node_0000000000000000000000000c", Hostname: "sfo-lookup-1", SiteID: site,
		Membership: apiv1.MembershipApproved, Roles: []apiv1.Role{apiv1.RoleLookup}}
	e := apiv1.NodeIdentity{ID: "node_00000000000000000000000004", Hostname: "sfo-1", SiteID: site,
		Membership: apiv1.MembershipApproved, Roles: []apiv1.Role{apiv1.RoleEdge}}
	sv := apiv1.Service{ID: "svc_00000000000000000000000004", Revision: 1, PathPrefix: "/", Domains: []string{"app.example.test"},
		Origin:   apiv1.ServiceOrigin{Kind: apiv1.OriginProxy, Endpoints: []apiv1.OriginEndpoint{{Name: "a", Kind: apiv1.EndpointUpstream, URL: "https://a.internal"}}},
		Targets:  apiv1.ServiceTargets{SiteIDs: []string{site}},
		Delivery: &apiv1.ServiceDelivery{Mode: apiv1.DeliverySite, MaxBodyBytes: apiv1.DefaultSiteMaxBody}}
	z := apiv1.ZoneRoute{ID: "zone_00000000000000000000000004", ServiceID: sv.ID, SiteID: site, Hostname: "app.example.test",
		EdgeDomain: "edge.example.test", LookupNodeIDs: []string{lk.ID}}
	in := Inputs{Routes: []apiv1.ZoneRoute{z}, Nodes: []apiv1.NodeIdentity{lk, e}, Services: map[string]apiv1.Service{sv.ID: sv},
		Member: func(string, string) bool { return true }}
	p := Build(in)
	if rs := p.LookupRoutes(lk.ID); len(rs) != 0 || p.hosts[e.ID] != nil {
		t.Fatalf("site routed: %+v %v", rs, p.hosts)
	}
	// The same proxy service in files mode is routed (card PG4).
	sv.Delivery = nil
	in.Services[sv.ID] = sv
	if rs := Build(in).LookupRoutes(lk.ID); len(rs) != 1 {
		t.Fatalf("files proxy not routed: %+v", rs)
	}
}

func TestOneLabelBelow(t *testing.T) {
	for name, want := range map[string]bool{"eu.cdn.example.com": true, "cdn.example.com": false, "a.eu.cdn.example.com": false,
		".cdn.example.com": false, "eu.cdn.example.org": false} {
		if OneLabelBelow(name, "cdn.example.com") != want {
			t.Errorf("%s: want %t", name, want)
		}
	}
}
