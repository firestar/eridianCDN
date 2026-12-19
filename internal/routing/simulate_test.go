package routing

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	apiv1 "meridian/api/v1"
)

// TestLookupSimulation (card 29): a signed simulation fails edges for the
// traced request only; traced requests never move balancing state, and
// untraced clients keep their normal answers.
func TestLookupSimulation(t *testing.T) {
	var e1, e2, e3 *testEdge
	w := newWorld(t, true, func(ca *testCA, lid string) []*testEdge {
		e1 = newEdge(t, ca, "sfo-edge-01", siteSFO, lid)
		e2 = newEdge(t, ca, "sfo-edge-02", siteSFO, lid)
		e3 = newEdge(t, ca, "lax-edge-01", siteLAX, lid)
		for _, e := range []*testEdge{e1, e2, e3} {
			e.write("image-01.jpg")
		}
		e1.write("img/a.png")
		e1.write("img/deep/b.png")
		e1.write("img/skip.tmp")
		return []*testEdge{e1, e2, e3}
	})
	w.waitReady()
	const u = "http://sfo.cdn.mysite.com/share/test/image-01.jpg"
	w.waitStatus(http.StatusTemporaryRedirect, u)
	ask := func(rawURL string, c traceClaims) (*httptest.ResponseRecorder, []byte) {
		t.Helper()
		req := httptest.NewRequest("GET", rawURL, nil)
		c.Host, c.URI = req.Host, req.URL.RequestURI()
		tok, err := signClaims(w.ca.key, c, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set(apiv1.TraceHeader, tok)
		rec := httptest.NewRecorder()
		w.lookup.Handler().ServeHTTP(rec, req)
		return rec, rec.Body.Bytes()
	}
	trace := func(c traceClaims) apiv1.RouteTrace {
		t.Helper()
		_, body := ask(u, c)
		var tr apiv1.RouteTrace
		if err := apiv1.Decode(body, apiv1.SchemaRouteTrace, &tr); err != nil {
			t.Fatalf("trace: %v %s", err, body)
		}
		return tr
	}
	cand := func(tr apiv1.RouteTrace, id string) apiv1.RouteCandidate {
		for _, c := range tr.Candidates {
			if c.NodeID == id && !c.Fallback == (id != e3.id) {
				return c
			}
		}
		t.Fatalf("no candidate %s in %+v", id, tr.Candidates)
		return apiv1.RouteCandidate{}
	}
	sent := func() map[string]int64 {
		w.lookup.mu.Lock()
		defer w.lookup.mu.Unlock()
		out := map[string]int64{}
		for id, h := range w.lookup.edges {
			out[id] = h.sent
		}
		return out
	}

	// Traced requests are dry: same choice every time, no counted redirect.
	before := sent()
	base := trace(traceClaims{})
	for range 5 {
		if again := trace(traceClaims{}); again.SelectedNodeID != base.SelectedNodeID {
			t.Fatalf("traced choice moved: %s then %s", base.SelectedNodeID, again.SelectedNodeID)
		}
	}
	if base.Simulated || base.SelectedNodeID == e3.id || base.SelectedNodeID == "" {
		t.Fatalf("baseline %+v", base)
	}
	if after := sent(); after[base.SelectedNodeID] != before[base.SelectedNodeID] {
		t.Fatalf("traced requests counted redirects: %v -> %v", before, after)
	}
	other := e2.id
	if base.SelectedNodeID == e2.id {
		other = e1.id
	}

	// edge_offline: the normal choice is rejected (simulated), the other
	// local edge serves.
	tr := trace(traceClaims{Sim: &simClaims{Offline: []string{base.SelectedNodeID}}})
	if !tr.Simulated || tr.SelectedNodeID != other || tr.Fallback || tr.Status != 307 {
		t.Fatalf("offline: %+v", tr)
	}
	if c := cand(tr, base.SelectedNodeID); !c.Simulated || c.Reason != apiv1.RejectHealthExpired || c.Eligible {
		t.Fatalf("offline candidate %+v", c)
	}
	// edge_stale: index expired (simulated).
	tr = trace(traceClaims{Sim: &simClaims{Stale: []string{base.SelectedNodeID}}})
	if c := cand(tr, base.SelectedNodeID); !c.Simulated || c.Reason != apiv1.RejectIndexExpired || tr.SelectedNodeID != other {
		t.Fatalf("stale: %+v %+v", c, tr)
	}
	// site_unavailable: the fallback site serves.
	tr = trace(traceClaims{Sim: &simClaims{SiteDown: true}})
	if !tr.Fallback || tr.SelectedNodeID != e3.id || !cand(tr, e1.id).Simulated || !cand(tr, e2.id).Simulated {
		t.Fatalf("site down: %+v", tr)
	}
	// Every edge offline: 503, as clients would get.
	tr = trace(traceClaims{Sim: &simClaims{Offline: []string{e1.id, e2.id, e3.id}}})
	if tr.Status != http.StatusServiceUnavailable || tr.SelectedNodeID != "" {
		t.Fatalf("all offline: %+v", tr)
	}
	// Production answers are untouched by all of the above.
	if loc := location(t, w.get("GET", u)); loc == "" {
		t.Fatal("no redirect")
	}

	// Listings: direct children with holder counts; hidden and excluded
	// entries left out; outside the route 404.
	list := func(dir string) (int, apiv1.RouteFiles) {
		t.Helper()
		rec, body := ask("http://sfo.cdn.mysite.com"+dir, traceClaims{List: true})
		var f apiv1.RouteFiles
		if rec.Code == http.StatusOK {
			if err := apiv1.Decode(body, apiv1.SchemaRouteFiles, &f); err != nil {
				t.Fatalf("listing: %v %s", err, body)
			}
		}
		return rec.Code, f
	}
	code, f := list("/share/test/")
	got := map[string]int{}
	for _, e := range f.Entries {
		got[e.Path] = e.Edges
	}
	if code != 200 || f.ZoneID != testRoute || got["/share/test/image-01.jpg"] != 3 || got["/share/test/img/"] != 1 || len(got) != 2 {
		t.Fatalf("root listing %d %+v", code, f)
	}
	code, f = list("/share/test/img/")
	got = map[string]int{}
	for _, e := range f.Entries {
		got[e.Path] = e.Edges
	}
	if code != 200 || got["/share/test/img/a.png"] != 1 || got["/share/test/img/deep/"] != 1 || len(got) != 2 {
		t.Fatalf("img listing %d %+v", code, f)
	}
	if code, _ := list("/other/"); code != http.StatusNotFound {
		t.Fatalf("listing outside route: %d", code)
	}
	if code, _ := list("/share/test/.meridian/"); code != http.StatusNotFound {
		t.Fatalf("hidden listing: %d", code)
	}
}

// TestSimClaimsSigned: simulation claims are covered by the signature.
func TestSimClaimsSigned(t *testing.T) {
	ca := newCA(t)
	now := time.Now()
	tok, err := signClaims(ca.key, traceClaims{Host: "sfo.cdn.mysite.com", URI: "/a", Sim: &simClaims{Offline: []string{"node_x"}}}, now)
	if err != nil {
		t.Fatal(err)
	}
	c, ok := parseTraceToken(ca.cert, tok, "sfo.cdn.mysite.com", "/a", now)
	if !ok || c.Sim == nil || len(c.Sim.Offline) != 1 || c.List {
		t.Fatalf("claims %+v ok=%v", c, ok)
	}
	// A simulated token's signature on a plain payload (stripping the
	// simulation) fails verification.
	plain, _ := signClaims(ca.key, traceClaims{Host: "sfo.cdn.mysite.com", URI: "/a"}, now)
	p, s := strings.Split(plain, "."), strings.Split(tok, ".")
	forged := p[0] + "." + p[1] + "." + s[2]
	if _, ok := parseTraceToken(ca.cert, forged, "sfo.cdn.mysite.com", "/a", now); ok {
		t.Fatal("payload swap accepted")
	}
	var nilSim *simClaims
	if nilSim.offline("n", "s", "s") || nilSim.stale("n") {
		t.Fatal("nil simulation fails edges")
	}
}

// TestWRRPeek: peek returns the next pick without advancing.
func TestWRRPeek(t *testing.T) {
	var w wrrState
	cands := []candidate{{NodeID: "node_a", Weight: 3}, {NodeID: "node_b", Weight: 1}}
	for range 6 {
		p := w.peek(apiv1.StrategyWeightedRoundRobin, cands, "r", "")
		if again := w.peek(apiv1.StrategyWeightedRoundRobin, cands, "r", ""); again.NodeID != p.NodeID {
			t.Fatal("peek advanced")
		}
		if got := w.pick(apiv1.StrategyWeightedRoundRobin, cands, "r", ""); got.NodeID != p.NodeID {
			t.Fatalf("peek %s, pick %s", p.NodeID, got.NodeID)
		}
	}
}
