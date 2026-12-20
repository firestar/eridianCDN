package routing

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
)

// TestLookupPreview (card PG1): a preview replays a burst through the real
// selection under each strategy, spreading it like real traffic on a
// private copy of the balancing state; drains apply to the preview only,
// and neither the lookup's round robin counters nor its redirect counts
// move.
func TestLookupPreview(t *testing.T) {
	var e1, e2, e3 *testEdge
	w := newWorld(t, true, func(ca *testCA, lid string) []*testEdge {
		e1 = newEdge(t, ca, "sfo-edge-01", siteSFO, lid)
		e2 = newEdge(t, ca, "sfo-edge-02", siteSFO, lid)
		e3 = newEdge(t, ca, "lax-edge-01", siteLAX, lid)
		for _, e := range []*testEdge{e1, e2, e3} {
			e.write("image-01.jpg")
		}
		e1.write("only-e1.txt")
		return []*testEdge{e1, e2, e3}
	})
	w.waitReady()
	const host = "sfo.cdn.mysite.com"
	w.waitStatus(http.StatusTemporaryRedirect, "http://"+host+"/share/test/image-01.jpg")

	// Real traffic first, so there is balancing state to preserve.
	w.lookup.wrr.pick(apiv1.StrategyWeightedRoundRobin, []candidate{{NodeID: e1.id, Weight: 100}, {NodeID: e2.id, Weight: 100}}, testRoute, "")
	for range 3 {
		w.get("GET", "http://"+host+"/share/test/image-01.jpg")
	}
	type sentAt struct {
		sent int64
		at   time.Time // last probe (resets sent)
	}
	state := func() (map[string]sentAt, map[string]map[string]int64) {
		w.lookup.mu.Lock()
		sent := map[string]sentAt{}
		for id, h := range w.lookup.edges {
			sent[id] = sentAt{h.sent, h.probedAt}
		}
		w.lookup.mu.Unlock()
		w.lookup.wrr.mu.Lock()
		defer w.lookup.wrr.mu.Unlock()
		cur := map[string]map[string]int64{}
		for r, m := range w.lookup.wrr.cur {
			cur[r] = maps.Clone(m)
		}
		return sent, cur
	}
	_, wrrBefore := state()

	post := func(req apiv1.RoutePreviewRequest, tamper bool) *httptest.ResponseRecorder {
		t.Helper()
		req.Schema = apiv1.SchemaRoutePreviewRequest
		body, _ := json.Marshal(req)
		sum := sha256.Sum256(body)
		tok, err := signClaims(w.ca.key, traceClaims{Host: host, URI: "/", Preview: hex.EncodeToString(sum[:])}, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if tamper {
			body = bytes.Replace(body, []byte("only-e1"), []byte("only-e2"), 1)
		}
		r := httptest.NewRequest("POST", "http://"+host+"/", bytes.NewReader(body))
		r.Header.Set(apiv1.TraceHeader, tok)
		rec := httptest.NewRecorder()
		w.lookup.Handler().ServeHTTP(rec, r)
		return rec
	}
	preview := func(req apiv1.RoutePreviewRequest) apiv1.RoutePreview {
		t.Helper()
		rec := post(req, false)
		var p apiv1.RoutePreview
		if rec.Code != 200 {
			t.Fatalf("preview: %d %s", rec.Code, rec.Body.String())
		}
		if err := apiv1.Decode(rec.Body.Bytes(), apiv1.SchemaRoutePreview, &p); err != nil {
			t.Fatalf("decode: %v %s", err, rec.Body.String())
		}
		return p
	}

	img := "/share/test/image-01.jpg"
	paths := []string{}
	for range 10 {
		paths = append(paths, img)
	}
	paths = append(paths, "/share/test/only-e1.txt", "/share/test/missing.bin")
	p := preview(apiv1.RoutePreviewRequest{Strategies: apiv1.RoutingStrategies, Paths: paths})
	if p.ZoneID != testRoute || len(p.Runs) != 4 || p.LookupNodeID == "" || p.CandidatesTruncated {
		t.Fatalf("preview head: %+v", p)
	}
	for _, run := range p.Runs {
		if len(run.Steps) != len(paths) || run.Unrouted != 1 {
			t.Fatalf("%s: %d steps, %d unrouted", run.Strategy, len(run.Steps), run.Unrouted)
		}
		if st := run.Steps[10]; st.SelectedNodeID != e1.id || st.Status != 307 {
			t.Fatalf("%s only-e1: %+v", run.Strategy, st)
		}
		if st := run.Steps[11]; st.Status != 404 || st.SelectedNodeID != "" {
			t.Fatalf("%s missing: %+v", run.Strategy, st)
		}
		byNode := map[string]int{}
		for i, st := range run.Steps[:10] {
			byNode[st.SelectedNodeID]++
			if st.Key != "image-01.jpg" || st.Status != 307 || st.Fallback {
				t.Fatalf("%s step %d: %+v", run.Strategy, i, st)
			}
			// The selection follows from the metrics the step reports.
			var sel, other *apiv1.RoutePreviewCandidate
			for j := range st.Candidates {
				c := &st.Candidates[j]
				switch {
				case c.Selected:
					sel = c
				case c.Eligible:
					other = c
				}
			}
			if sel == nil || other == nil || sel.Metrics == nil || other.Metrics == nil {
				t.Fatalf("%s step %d candidates: %+v", run.Strategy, i, st.Candidates)
			}
			switch run.Strategy {
			case apiv1.StrategyConsistentHash:
				if sel.Metrics.HashScore < other.Metrics.HashScore || sel.Metrics.HashScore != hashScore("image-01.jpg", sel.NodeID) {
					t.Fatalf("hash step %d: %+v vs %+v", i, sel.Metrics, other.Metrics)
				}
			case apiv1.StrategyLeastConnections:
				if sel.Metrics.InFlight > other.Metrics.InFlight {
					t.Fatalf("conns step %d: %+v vs %+v", i, sel.Metrics, other.Metrics)
				}
			case apiv1.StrategyWeightedRoundRobin:
				if sel.Metrics.WRRCurrent < other.Metrics.WRRCurrent || sel.Metrics.Weight < 1 {
					t.Fatalf("wrr step %d: %+v vs %+v", i, sel.Metrics, other.Metrics)
				}
			}
		}
		total := 0
		for _, tt := range run.Totals {
			total += tt.Requests
			if tt.Host == "" || tt.Share <= 0 {
				t.Fatalf("%s total %+v", run.Strategy, tt)
			}
		}
		if total != 11 {
			t.Fatalf("%s totals %+v", run.Strategy, run.Totals)
		}
		switch run.Strategy {
		case apiv1.StrategyConsistentHash:
			// One file keeps one edge.
			if len(byNode) != 1 {
				t.Fatalf("consistent hash spread one file: %v", byNode)
			}
		case apiv1.StrategyWeightedRoundRobin:
			// Equal capacity: the burst alternates between both local edges.
			if byNode[e1.id] != 5 || byNode[e2.id] != 5 {
				t.Fatalf("%s burst: %v", run.Strategy, byNode)
			}
		case apiv1.StrategyLeastConnections:
			// The burst's own redirects count: it spreads over both edges
			// (start counts differ by the real redirects since the last probe).
			if byNode[e1.id] < 3 || byNode[e2.id] < 3 {
				t.Fatalf("%s burst: %v", run.Strategy, byNode)
			}
		}
	}

	// Drains apply to the preview: the fallback site serves.
	d := preview(apiv1.RoutePreviewRequest{Strategy: apiv1.StrategyWeightedRoundRobin, Paths: []string{img}, DrainedNodeIDs: []string{e1.id, e2.id}})
	st := d.Runs[0].Steps[0]
	if st.SelectedNodeID != e3.id || !st.Fallback || len(d.DrainedNodeIDs) != 2 {
		t.Fatalf("drained: %+v", st)
	}
	for _, c := range st.Candidates {
		if (c.NodeID == e1.id || c.NodeID == e2.id) && (!c.Drained || c.Reason != apiv1.RejectDraining || c.Eligible) {
			t.Fatalf("drained candidate %+v", c)
		}
	}

	// No state moved, and production still answers. Probes reset the
	// redirect counts every 50 ms, so compare across a window without one.
	_, wrrAfter := state()
	if len(wrrBefore) != len(wrrAfter) || !maps.Equal(wrrBefore[testRoute], wrrAfter[testRoute]) {
		t.Fatalf("preview moved round robin state: %v -> %v", wrrBefore, wrrAfter)
	}
	checked := false
	for range 200 {
		sentBefore, _ := state()
		preview(apiv1.RoutePreviewRequest{Strategy: apiv1.StrategyLeastConnections, Paths: paths[:5]})
		sentAfter, _ := state()
		stable := true
		for id, b := range sentBefore {
			stable = stable && sentAfter[id].at.Equal(b.at)
		}
		if !stable {
			continue
		}
		if !maps.Equal(sentBefore, sentAfter) {
			t.Fatalf("preview counted redirects: %v -> %v", sentBefore, sentAfter)
		}
		checked = true
		break
	}
	if !checked {
		t.Fatal("no probe-free window to compare redirect counts")
	}
	if len(wrrBefore) != len(wrrAfter) || !maps.Equal(wrrBefore[testRoute], wrrAfter[testRoute]) {
		t.Fatalf("preview moved round robin state: %v -> %v", wrrBefore, wrrAfter)
	}
	if loc := location(t, w.get("GET", "http://"+host+img)); loc == "" {
		t.Fatal("no production redirect")
	}

	// The token binds the body; GET and old-style use are refused.
	if rec := post(apiv1.RoutePreviewRequest{Paths: []string{"/share/test/only-e1.txt"}}, true); rec.Code != http.StatusBadRequest {
		t.Fatalf("tampered body: %d %s", rec.Code, rec.Body.String())
	}
	tok, _ := signClaims(w.ca.key, traceClaims{Host: host, URI: "/", Preview: "00"}, time.Now())
	r := httptest.NewRequest("GET", "http://"+host+"/", nil)
	r.Header.Set(apiv1.TraceHeader, tok)
	rec := httptest.NewRecorder()
	w.lookup.Handler().ServeHTTP(rec, r)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET preview: %d", rec.Code)
	}
	// Without a valid token a POST is an ordinary (refused) request.
	r = httptest.NewRequest("POST", "http://"+host+"/share/test/image-01.jpg", bytes.NewReader([]byte("{}")))
	rec = httptest.NewRecorder()
	w.lookup.Handler().ServeHTTP(rec, r)
	if rec.Code != http.StatusMethodNotAllowed || bytes.Contains(rec.Body.Bytes(), []byte(apiv1.SchemaRoutePreview)) {
		t.Fatalf("untraced POST: %d %s", rec.Code, rec.Body.String())
	}
}

// TestPreviewRunPrivate: a preview run seeds from the lookup's counters
// and advances only its own.
func TestPreviewRunPrivate(t *testing.T) {
	var base wrrState
	cands := []candidate{{NodeID: "node_a", Weight: 3}, {NodeID: "node_b", Weight: 1}}
	base.pick(apiv1.StrategyWeightedRoundRobin, cands, "r", "")
	before := base.snapshot("r")
	pv := newPreviewRun(apiv1.StrategyWeightedRoundRobin, &base, nil)
	pv.metrics = map[string]*apiv1.RoutePreviewMetrics{}
	var got []string
	for range 4 {
		got = append(got, pv.pick("r", cands, "").NodeID)
	}
	// What real traffic would get next, computed on a copy.
	var ref wrrState
	ref.cur = map[string]map[string]int64{"r": maps.Clone(before)}
	for i := range 4 {
		if want := ref.pick(apiv1.StrategyWeightedRoundRobin, cands, "r", "").NodeID; got[i] != want {
			t.Fatalf("step %d: preview %s, real %s", i, got[i], want)
		}
	}
	if !maps.Equal(before, base.snapshot("r")) {
		t.Fatal("preview advanced the lookup's counters")
	}
	if pv.extra["node_a"]+pv.extra["node_b"] != 4 {
		t.Fatalf("extra %v", pv.extra)
	}
}
