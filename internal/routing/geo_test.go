package routing

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
)

// fakeGeo locates addresses from a table (the geolocation database).
type fakeGeo map[string]apiv1.GeoLocation

func (f fakeGeo) Locate(a netip.Addr) (apiv1.GeoLocation, bool, string) {
	if loc, ok := f[a.String()]; ok {
		loc.Source, loc.IP = apiv1.GeoSourceIP, a.String()
		return loc, true, ""
	}
	return apiv1.GeoLocation{}, false, "the client address is not in the IP geolocation database"
}

func (f fakeGeo) Version() string { return "2026-12" }

func fp(v float64) *float64 { return &v }

// globalRig is a lookup in San Francisco answering a global proxy zone
// with edges in Frankfurt (one public, one internal-only), San Francisco
// and Singapore.
type globalRig struct {
	l                         *Lookup
	now                       time.Time
	fra, sfo, sin             string // site IDs
	fraEdge, fraInt, sfoEdge  string // node IDs
	sinEdge, svc, host, route string
}

func newGlobalRig(t *testing.T) *globalRig {
	t.Helper()
	g := &globalRig{now: time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC), fra: apiv1.NewID(apiv1.PrefixSite), sfo: apiv1.NewID(apiv1.PrefixSite),
		sin: apiv1.NewID(apiv1.PrefixSite), fraEdge: apiv1.NewID(apiv1.PrefixNode), fraInt: apiv1.NewID(apiv1.PrefixNode),
		sfoEdge: apiv1.NewID(apiv1.PrefixNode), sinEdge: apiv1.NewID(apiv1.PrefixNode), svc: apiv1.NewID(apiv1.PrefixService),
		host: "cdn.example.com", route: apiv1.NewID(apiv1.PrefixZone)}
	rt := apiv1.NodeRoute{RouteID: g.route, Revision: 1, Hostname: g.host, Scope: apiv1.ZoneScopeGlobal,
		Strategy: apiv1.StrategyLeastConnections, ServiceID: g.svc, ServiceRevision: 1, PathPrefix: "/",
		Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTPS}, Proxy: true, PolicyTTLSeconds: 3600,
		Sites: []apiv1.RouteSite{{ID: g.fra, Name: "FRA", Latitude: fp(50.03), Longitude: fp(8.57)},
			{ID: g.sfo, Name: "SFO", Latitude: fp(37.62), Longitude: fp(-122.38)},
			{ID: g.sin, Name: "SIN", Latitude: fp(1.36), Longitude: fp(103.99)}},
		Edges: []apiv1.RouteEdge{
			{NodeID: g.fraEdge, SiteID: g.fra, Host: "fra-1.edge.example.com", State: apiv1.TargetServing},
			{NodeID: g.fraInt, SiteID: g.fra, Host: "fra-int.edge.example.com", State: apiv1.TargetServing, Internal: true},
			{NodeID: g.sfoEdge, SiteID: g.sfo, Host: "sfo-1.edge.example.com", State: apiv1.TargetServing},
			{NodeID: g.sinEdge, SiteID: g.sin, Host: "sin-1.edge.example.com", State: apiv1.TargetServing},
		}}
	snap := &fakeSnap{s: apiv1.ClusterSnapshot{Schema: apiv1.SchemaClusterSnapshot, Revision: 1, GeneratedAt: g.now,
		Site: &apiv1.Site{ID: g.sfo, Name: "SFO"}, Routes: []apiv1.NodeRoute{rt}}}
	g.l = &Lookup{Snapshots: snap, HealthTTL: 15 * time.Second, ProbeEvery: 5 * time.Second, Now: func() time.Time { return g.now },
		Geo: fakeGeo{
			"203.0.113.5":  {Country: "DE", City: "Berlin", Latitude: 52.52, Longitude: 13.40},
			"198.51.100.9": {Country: "JP", City: "Tokyo", Latitude: 35.68, Longitude: 139.69},
		}}
	g.l.init()
	close(g.l.ready)
	for _, id := range []string{g.fraEdge, g.fraInt, g.sfoEdge, g.sinEdge} {
		g.l.edges[id] = &edgeHealth{probedAt: g.now, status: apiv1.EdgeStatus{NodeID: id, CapacityBytesPerSecond: 100 << 20,
			Services: []apiv1.EdgeServiceStatus{{ServiceID: g.svc, Serving: true}}}}
	}
	return g
}

// ask sends an untraced request from remote.
func (g *globalRig) ask(t *testing.T, remote string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "http://"+g.host+"/img/a.jpg", nil)
	r.RemoteAddr = remote + ":40000"
	w := httptest.NewRecorder()
	g.l.serve(w, r)
	return w
}

// trace answers a request with trace record tr and returns the trace.
func (g *globalRig) trace(t *testing.T, remote string, tr *traceRec) apiv1.RouteTrace {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "http://"+g.host+"/img/a.jpg", nil)
	r.RemoteAddr = remote + ":40000"
	tr.t.Schema = apiv1.SchemaRouteTrace
	g.l.answer(httptest.NewRecorder(), r, tr)
	return tr.t
}

func wantEdge(t *testing.T, w *httptest.ResponseRecorder, host, site string) {
	t.Helper()
	if w.Code != http.StatusTemporaryRedirect {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	if loc := w.Header().Get("Location"); !strings.HasPrefix(loc, "https://"+host+"/img/a.jpg") {
		t.Fatalf("location %q, want %s", loc, host)
	}
	if got := w.Header().Get(apiv1.SiteHeader); got != site {
		t.Fatalf("%s = %q, want %q", apiv1.SiteHeader, got, site)
	}
}

// TestGlobalNearestSite (contract v44): a client goes to the nearest site
// with an eligible edge; without a location, the lookup's own site.
func TestGlobalNearestSite(t *testing.T) {
	g := newGlobalRig(t)
	wantEdge(t, g.ask(t, "203.0.113.5"), "fra-1.edge.example.com", "FRA")  // Berlin
	wantEdge(t, g.ask(t, "198.51.100.9"), "sin-1.edge.example.com", "SIN") // Tokyo
	// Not in the database, private client: the lookup's own site.
	wantEdge(t, g.ask(t, "192.0.2.77"), "sfo-1.edge.example.com", "SFO")
	wantEdge(t, g.ask(t, "10.1.2.3"), "sfo-1.edge.example.com", "SFO")
	if d := g.l.GeoDecisions(); d[g.fra] != 1 || d[g.sin] != 1 || d[g.sfo] != 2 {
		t.Fatalf("decisions %v", d)
	}

	// The nearest site's public edge is down: the internal edge there is
	// not for public clients, so the next nearest site serves.
	g.l.edges[g.fraEdge].probedAt = g.now.Add(-time.Minute)
	wantEdge(t, g.ask(t, "203.0.113.5"), "sfo-1.edge.example.com", "SFO")
	// A client on the private network near Frankfurt gets the internal edge.
	lat, lon := 50.11, 8.68
	tr := g.trace(t, "10.9.9.9", &traceRec{geo: &geoClaims{Lat: &lat, Lon: &lon}})
	if tr.SelectedNodeID != g.fraInt || tr.Geo == nil || tr.Geo.SelectedSiteID != g.fra || tr.Geo.Reason != apiv1.GeoNearestClient {
		t.Fatalf("internal client near FRA: %+v geo %+v", tr.SelectedNodeID, tr.Geo)
	}
	g.l.edges[g.fraEdge].probedAt = g.now

	// No database: every client from the lookup's site.
	geo := g.l.Geo
	g.l.Geo = nil
	wantEdge(t, g.ask(t, "203.0.113.5"), "sfo-1.edge.example.com", "SFO")
	g.l.Geo = geo

	// The lookup's own site down: the site nearest to it (from SFO:
	// Frankfurt about 9,100 km, Singapore about 13,600 km).
	g.l.edges[g.sfoEdge].probedAt = g.now.Add(-time.Minute)
	wantEdge(t, g.ask(t, "192.0.2.77"), "fra-1.edge.example.com", "FRA")
	g.l.edges[g.sfoEdge].probedAt = g.now
}

// TestGlobalTrace records the client location, ranked sites with
// distances, the reason and the decision; simulations apply to the
// nearest site.
func TestGlobalTrace(t *testing.T) {
	g := newGlobalRig(t)
	tr := g.trace(t, "203.0.113.5", &traceRec{})
	geo := tr.Geo
	if geo == nil || geo.Reason != apiv1.GeoNearestClient || geo.ClientLocation == nil || geo.ClientLocation.City != "Berlin" ||
		geo.ClientLocation.Source != apiv1.GeoSourceIP || geo.Database != "2026-12" {
		t.Fatalf("geo %+v", geo)
	}
	if len(geo.Sites) != 3 || geo.Sites[0].SiteID != g.fra || geo.Sites[1].SiteID != g.sfo || geo.Sites[2].SiteID != g.sin ||
		!geo.Sites[0].Selected || geo.Sites[1].Selected || geo.Sites[0].DistanceKM < 300 || geo.Sites[0].DistanceKM > 500 {
		t.Fatalf("sites %+v", geo.Sites)
	}
	// Untraced counting only.
	if d := g.l.GeoDecisions(); len(d) != 0 {
		t.Fatalf("traced request counted: %v", d)
	}
	// Stand-in IP from a route test (client_ip).
	tr = g.trace(t, "10.0.0.1", &traceRec{geo: &geoClaims{IP: "198.51.100.9"}})
	if tr.SelectedNodeID != g.sinEdge || tr.ClientNetwork != apiv1.ClientNetworkPublic {
		t.Fatalf("client_ip: %s %s", tr.SelectedNodeID, tr.ClientNetwork)
	}
	// Unlocated: reason and detail.
	tr = g.trace(t, "10.0.0.1", &traceRec{})
	if tr.Geo.Reason != apiv1.GeoLookupSite || !strings.Contains(tr.Geo.Detail, "private") || tr.Geo.Sites[0].SiteID != g.sfo {
		t.Fatalf("private: %+v", tr.Geo)
	}
	// site_unavailable fails the nearest site: the next nearest serves.
	tr = g.trace(t, "203.0.113.5", &traceRec{sim: &simClaims{SiteDown: true}})
	if tr.SelectedNodeID != g.sfoEdge || !tr.Fallback {
		t.Fatalf("nearest site down: %s fallback %v", tr.SelectedNodeID, tr.Fallback)
	}
	// Combined: Frankfurt and San Francisco down -> Singapore.
	tr = g.trace(t, "203.0.113.5", &traceRec{sim: &simClaims{V: apiv1.RouteSimVersion, Sites: []string{g.fra, g.sfo}}})
	if tr.SelectedNodeID != g.sinEdge || tr.Geo.SelectedSiteID != g.sin {
		t.Fatalf("two sites down: %s", tr.SelectedNodeID)
	}
}

func TestDistanceKM(t *testing.T) {
	// Frankfurt - New York is about 6,200 km.
	if d := apiv1.DistanceKM(50.11, 8.68, 40.71, -74.01); d < 6150 || d > 6250 {
		t.Fatalf("FRA-NYC %v", d)
	}
	if d := apiv1.DistanceKM(1, 2, 1, 2); d != 0 {
		t.Fatalf("same point %v", d)
	}
}

// TestGeoClaimsInToken: a route test's stand-in client travels in the
// signed trace token.
func TestGeoClaimsInToken(t *testing.T) {
	ca := newCA(t)
	now := time.Now()
	lat, lon := 50.11, 8.68
	for _, req := range []apiv1.RouteTestRequest{{ClientIP: "203.0.113.5"}, {ClientLocation: &apiv1.ClientLocation{Latitude: lat, Longitude: lon}}} {
		g := geoClaimsOf(req)
		tok, err := signClaims(ca.key, traceClaims{Host: "cdn.example.com", URI: "/a", Geo: g}, now)
		if err != nil {
			t.Fatal(err)
		}
		c, ok := parseTraceToken(ca.cert, tok, "cdn.example.com", "/a", now)
		if !ok || c.Geo == nil || c.Geo.IP != req.ClientIP || (req.ClientLocation != nil && (*c.Geo.Lat != lat || *c.Geo.Lon != lon)) {
			t.Fatalf("claims %+v", c.Geo)
		}
	}
	if geoClaimsOf(apiv1.RouteTestRequest{}) != nil {
		t.Fatal("claims without a stand-in client")
	}
}

// TestColocatedGlobalZone: an edge+lookup node hands a global zone's
// hostname on its edge listeners (80/443) to the lookup, which answers
// with the nearest site's edge, and serves its own edge host itself.
func TestColocatedGlobalZone(t *testing.T) {
	g := newGlobalRig(t)
	c := &Colocated{}
	edge := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusTeapot) })
	h := c.Wrap(apiv1.ListenerHTTP, edge)
	c.Set(g.l)
	for _, host := range []string{g.host, g.host + ":443"} {
		r := httptest.NewRequest(http.MethodGet, "https://"+host+"/img/a.jpg", nil)
		r.TLS.ServerName = g.host // SNI of the zone hostname (1.1.4 handoff on 443)
		r.RemoteAddr = "203.0.113.5:5000"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		wantEdge(t, w, "fra-1.edge.example.com", "FRA")
	}
	r := httptest.NewRequest(http.MethodGet, "https://fra-1.edge.example.com/img/a.jpg", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusTeapot {
		t.Fatalf("edge host went to the lookup: %d", w.Code)
	}
	if ids, ok := g.l.TLSNames(g.host); !ok || len(ids) != 0 {
		t.Fatalf("TLS names for the global hostname: %v %v", ids, ok)
	}
}
