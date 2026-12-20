package routing

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
)

// TestLookupCombinedSimulation (card PG2): version-2 claims fail several
// sites and edges at once for the traced request only; the lookup echoes
// the claim version it applied, tries one fallback site at most, and
// untraced clients keep their normal answers.
func TestLookupCombinedSimulation(t *testing.T) {
	var e1, e2, e3 *testEdge
	w := newWorld(t, true, func(ca *testCA, lid string) []*testEdge {
		e1 = newEdge(t, ca, "sfo-edge-01", siteSFO, lid)
		e2 = newEdge(t, ca, "sfo-edge-02", siteSFO, lid)
		e3 = newEdge(t, ca, "lax-edge-01", siteLAX, lid)
		for _, e := range []*testEdge{e1, e2, e3} {
			e.write("image-01.jpg")
		}
		return []*testEdge{e1, e2, e3}
	})
	w.waitReady()
	const u = "http://sfo.cdn.mysite.com/share/test/image-01.jpg"
	w.waitStatus(http.StatusTemporaryRedirect, u)
	trace := func(sim *simClaims) apiv1.RouteTrace {
		t.Helper()
		req := httptest.NewRequest("GET", u, nil)
		tok, err := signClaims(w.ca.key, traceClaims{Host: req.Host, URI: req.URL.RequestURI(), Sim: sim}, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set(apiv1.TraceHeader, tok)
		rec := httptest.NewRecorder()
		w.lookup.Handler().ServeHTTP(rec, req)
		var tr apiv1.RouteTrace
		if err := apiv1.Decode(rec.Body.Bytes(), apiv1.SchemaRouteTrace, &tr); err != nil {
			t.Fatalf("trace: %v %s", err, rec.Body.Bytes())
		}
		if tr.Status != rec.Code {
			t.Fatalf("trace status %d, response %d", tr.Status, rec.Code)
		}
		return tr
	}
	simulated := func(tr apiv1.RouteTrace, ids ...string) {
		t.Helper()
		for _, id := range ids {
			for _, c := range tr.Candidates {
				if c.NodeID == id && (!c.Simulated || c.Eligible) {
					t.Fatalf("candidate %s not failed by the simulation: %+v", id, c)
				}
			}
		}
	}
	v2 := func(s simClaims) *simClaims { s.V = apiv1.RouteSimVersion; return &s }

	base := trace(nil)
	if base.SelectedNodeID == "" || base.SelectedNodeID == e3.id || base.SimVersion != 0 {
		t.Fatalf("baseline %+v", base)
	}
	// Card-29 claims (no version) still work and echo no version.
	if tr := trace(&simClaims{SiteDown: true}); !tr.Simulated || tr.SimVersion != 0 || tr.SelectedNodeID != e3.id {
		t.Fatalf("v1 site down: %+v", tr)
	}
	// Own site down: the one fallback site serves.
	tr := trace(v2(simClaims{Sites: []string{siteSFO}}))
	if !tr.Simulated || tr.SimVersion != apiv1.RouteSimVersion || !tr.Fallback || tr.SelectedNodeID != e3.id || tr.Status != 307 {
		t.Fatalf("sfo down: %+v", tr)
	}
	simulated(tr, e1.id, e2.id)
	// Fallback site down only: local edges serve as before.
	if tr = trace(v2(simClaims{Sites: []string{siteLAX}})); tr.Fallback || tr.SelectedNodeID != base.SelectedNodeID {
		t.Fatalf("lax down: %+v", tr)
	}
	// A site the route does not consult changes nothing.
	if tr = trace(v2(simClaims{Sites: []string{apiv1.NewID(apiv1.PrefixSite)}})); tr.SelectedNodeID != base.SelectedNodeID || tr.Status != 307 {
		t.Fatalf("other site down: %+v", tr)
	}
	// Both sites down: 503, never a third site.
	tr = trace(v2(simClaims{Sites: []string{siteSFO, siteLAX}}))
	if tr.Status != http.StatusServiceUnavailable || tr.SelectedNodeID != "" || tr.Location != "" {
		t.Fatalf("both down: %+v", tr)
	}
	simulated(tr, e1.id, e2.id, e3.id)
	// Mixed: one local edge offline, the other stale: fallback serves.
	tr = trace(v2(simClaims{Offline: []string{e1.id}, Stale: []string{e2.id}}))
	if !tr.Fallback || tr.SelectedNodeID != e3.id {
		t.Fatalf("offline+stale: %+v", tr)
	}
	simulated(tr, e1.id, e2.id)
	// Offline edge + fallback site down: the remaining local edge serves.
	other := e2.id
	if base.SelectedNodeID == e2.id {
		other = e1.id
	}
	if tr = trace(v2(simClaims{Offline: []string{base.SelectedNodeID}, Sites: []string{siteLAX}})); tr.SelectedNodeID != other || tr.Fallback {
		t.Fatalf("edge + lax: %+v", tr)
	}
	// A claim version newer than the lookup knows is echoed as its own.
	if tr = trace(&simClaims{V: apiv1.RouteSimVersion + 5, Sites: []string{siteSFO}}); tr.SimVersion != apiv1.RouteSimVersion {
		t.Fatalf("future version echoed %d", tr.SimVersion)
	}
	// Production answers are untouched.
	if loc := location(t, w.get("GET", u)); loc == "" {
		t.Fatal("no redirect after simulations")
	}
}

// TestCombinedSimController (card PG2): controller-side resolution of a
// combined simulation and the old-lookup refusal rule.
func TestCombinedSimController(t *testing.T) {
	l1, l2, l3 := apiv1.NewID(apiv1.PrefixNode), apiv1.NewID(apiv1.PrefixNode), apiv1.NewID(apiv1.PrefixNode)
	listen := []apiv1.NodeListener{{Kind: apiv1.NodeListenerLookupHTTP, Address: "127.0.0.1:1"}}
	nodes := map[string]apiv1.NodeIdentity{l1: {ID: l1, Listeners: listen}, l2: {ID: l2, Listeners: listen}}
	z := apiv1.ZoneRoute{LookupNodeIDs: []string{l1, l2}}
	edge := apiv1.NewID(apiv1.PrefixNode)

	// The asked lookup is offline: the next one answers, edges as claims.
	res := cloneSim(&apiv1.RouteSimulation{Scenario: apiv1.SimCombined, OfflineLookupIDs: []string{l1}, OfflineEdgeIDs: []string{edge}, DownSiteIDs: []string{siteLAX}})
	var out apiv1.RouteTest
	id, claims, done, err := combinedSim(z, nodes, l1, res, &out)
	if err != nil || done || id != l2 || out.BaselineNodeID != l1 || len(out.SkippedLookups) != 1 || claims == nil ||
		claims.V != apiv1.RouteSimVersion || len(claims.Offline) != 1 || len(claims.Sites) != 1 || claims.Sites[0] != siteLAX {
		t.Fatalf("one lookup down: id=%s claims=%+v done=%v err=%v out=%+v", id, claims, done, err, out)
	}
	// Lookups only: nothing to sign.
	out = apiv1.RouteTest{}
	if id, claims, done, err = combinedSim(z, nodes, l1, &apiv1.RouteSimulation{Scenario: apiv1.SimCombined, OfflineLookupIDs: []string{l2}}, &out); err != nil ||
		done || id != l1 || claims != nil || out.BaselineNodeID != "" {
		t.Fatalf("other lookup down: id=%s claims=%+v err=%v", id, claims, err)
	}
	// Every lookup down: lookup_unreachable without asking.
	out = apiv1.RouteTest{}
	if _, _, done, err = combinedSim(z, nodes, l1, &apiv1.RouteSimulation{Scenario: apiv1.SimCombined, OfflineLookupIDs: []string{l1, l2}}, &out); err != nil ||
		!done || out.Outcome != apiv1.RouteTestLookupUnreachable || out.Lookup.Error == "" {
		t.Fatalf("all lookups down: done=%v err=%v out=%+v", done, err, out)
	}
	// Not a lookup of the zone.
	if _, _, _, err = combinedSim(z, nodes, l1, &apiv1.RouteSimulation{Scenario: apiv1.SimCombined, OfflineLookupIDs: []string{l3}}, &out); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("foreign lookup: %v", err)
	}
	// Results never share the request's lists.
	req := &apiv1.RouteSimulation{Scenario: apiv1.SimCombined, DownSiteIDs: []string{siteSFO}}
	if c := cloneSim(req); &c.DownSiteIDs[0] == &req.DownSiteIDs[0] {
		t.Fatal("cloneSim shares lists")
	}

	// Old lookups: a card-29 lookup sets simulated without sim_version, so
	// version-2 claims are refused (failed_precondition in TestRoute) while
	// card-29 claims still pass.
	v2 := &simClaims{V: apiv1.RouteSimVersion, Sites: []string{siteSFO}}
	old := &apiv1.RouteTrace{Simulated: true}
	cur := &apiv1.RouteTrace{Simulated: true, SimVersion: apiv1.RouteSimVersion}
	switch {
	case !simHonored(nil, nil), !simHonored(&simClaims{SiteDown: true}, old), !simHonored(v2, cur):
		t.Fatal("honored simulation refused")
	case simHonored(v2, old), simHonored(v2, nil), simHonored(v2, &apiv1.RouteTrace{SimVersion: 2}), simHonored(&simClaims{Offline: []string{edge}}, &apiv1.RouteTrace{}):
		t.Fatal("ignored simulation accepted")
	}
	if simKind(v2) != "combined failure simulations" || simKind(&simClaims{}) != "failure simulations" {
		t.Fatal("simKind")
	}
}
