package routing

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
)

func TestTraceToken(t *testing.T) {
	ca := newCA(t)
	now := time.Now()
	tok, err := TraceToken(ca.key, "SFO.cdn.mysite.com", "/share/test/a.jpg?v=1", now)
	if err != nil {
		t.Fatal(err)
	}
	if !verifyTraceToken(ca.cert, tok, "sfo.cdn.mysite.com", "/share/test/a.jpg?v=1", now) {
		t.Fatal("valid token rejected")
	}
	other := newCA(t)
	for name, ok := range map[string]bool{
		"other path":  verifyTraceToken(ca.cert, tok, "sfo.cdn.mysite.com", "/share/test/b.jpg?v=1", now),
		"other host":  verifyTraceToken(ca.cert, tok, "lax.cdn.mysite.com", "/share/test/a.jpg?v=1", now),
		"expired":     verifyTraceToken(ca.cert, tok, "sfo.cdn.mysite.com", "/share/test/a.jpg?v=1", now.Add(TraceTokenTTL+time.Second)),
		"other CA":    verifyTraceToken(other.cert, tok, "sfo.cdn.mysite.com", "/share/test/a.jpg?v=1", now),
		"garbage":     verifyTraceToken(ca.cert, "mrt1.e30.AAAA", "sfo.cdn.mysite.com", "/", now),
		"no CA":       verifyTraceToken(nil, tok, "sfo.cdn.mysite.com", "/share/test/a.jpg?v=1", now),
		"far expires": verifyTraceToken(ca.cert, mustToken(t, ca, now.Add(time.Hour)), "sfo.cdn.mysite.com", "/", now),
	} {
		if ok {
			t.Errorf("%s accepted", name)
		}
	}
	// A key that is not the CA's cannot mint tokens.
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	forged, _ := TraceToken(k, "sfo.cdn.mysite.com", "/", now)
	if verifyTraceToken(ca.cert, forged, "sfo.cdn.mysite.com", "/", now) {
		t.Error("forged token accepted")
	}
}

// mustToken signs a token whose expiry lies far beyond MaxTraceTokenTTL.
func mustToken(t *testing.T, ca *testCA, now time.Time) string {
	tok, err := TraceToken(ca.key, "sfo.cdn.mysite.com", "/", now)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// TestLookupTrace: a traced request gets the normal status and Location
// plus the decision: selected edge, rejected edges with reasons, unused
// fallback. Without a valid token the answer is unchanged.
func TestLookupTrace(t *testing.T) {
	var e1, e2, e3 *testEdge
	w := newWorld(t, true, func(ca *testCA, lid string) []*testEdge {
		e1 = newEdge(t, ca, "sfo-edge-01", siteSFO, lid)
		e2 = newEdge(t, ca, "sfo-edge-02", siteSFO, lid)
		e3 = newEdge(t, ca, "lax-edge-01", siteLAX, lid)
		e1.write("image-01.jpg")
		e2.write("image-01.jpg")
		e3.write("image-01.jpg")
		return []*testEdge{e1, e2, e3}
	})
	w.waitReady()
	w.waitStatus(http.StatusTemporaryRedirect, "http://sfo.cdn.mysite.com/share/test/image-01.jpg")
	// The controller holds e2's delivery.
	w.snap.update(func(s *apiv1.ClusterSnapshot) {
		for i := range s.Routes[0].Edges {
			if s.Routes[0].Edges[i].NodeID == e2.id {
				s.Routes[0].Edges[i].State = apiv1.TargetHeld
			}
		}
	})
	trace := func(rawURL string) (*httptest.ResponseRecorder, apiv1.RouteTrace) {
		t.Helper()
		req := httptest.NewRequest("GET", rawURL, nil)
		tok, err := TraceToken(w.ca.key, req.Host, req.URL.RequestURI(), time.Now())
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set(apiv1.TraceHeader, tok)
		rec := httptest.NewRecorder()
		w.lookup.Handler().ServeHTTP(rec, req)
		var tr apiv1.RouteTrace
		if err := apiv1.Decode(rec.Body.Bytes(), apiv1.SchemaRouteTrace, &tr); err != nil {
			t.Fatalf("trace body: %v %s", err, rec.Body.String())
		}
		return rec, tr
	}
	rec, tr := trace("http://sfo.cdn.mysite.com/share/test/image-01.jpg?v=3")
	if loc := location(t, rec); loc != "http://sfo-edge-01.cdn.mysite.com/share/test/image-01.jpg?v=3" || tr.Location != loc || tr.Status != 307 {
		t.Fatalf("traced redirect %q, trace %d %q", loc, tr.Status, tr.Location)
	}
	if tr.SelectedNodeID != e1.id || tr.RouteID != testRoute || tr.Key != "image-01.jpg" || tr.ShareID != testShare || tr.Fallback {
		t.Fatalf("trace header fields: %+v", tr)
	}
	byNode := map[string]apiv1.RouteCandidate{}
	for _, c := range tr.Candidates {
		byNode[c.NodeID] = c
	}
	if c := byNode[e1.id]; !c.Selected || !c.Eligible || !c.HoldsFile || c.IndexAgeMS < 0 || c.HealthAgeMS < 0 {
		t.Errorf("selected candidate %+v", c)
	}
	if c := byNode[e2.id]; c.Eligible || c.Reason != apiv1.RejectHeld || !c.HoldsFile {
		t.Errorf("held candidate %+v", c)
	}
	if c := byNode[e3.id]; c.Eligible || c.Reason != apiv1.RejectFallbackNotNeeded || !c.Fallback {
		t.Errorf("fallback candidate %+v", c)
	}

	// A file no edge holds: 404 with every edge rejected as file_not_held.
	rec, tr = trace("http://sfo.cdn.mysite.com/share/test/missing.jpg")
	if rec.Code != http.StatusNotFound || tr.Status != 404 || tr.SelectedNodeID != "" || len(tr.Candidates) != 3 {
		t.Fatalf("missing: %d %+v", rec.Code, tr)
	}
	for _, c := range tr.Candidates {
		if c.Reason != apiv1.RejectFileNotHeld {
			t.Errorf("missing file candidate %+v", c)
		}
	}
	// No route: the trace says so.
	rec, tr = trace("http://sfo.cdn.mysite.com/other/x")
	if rec.Code != 404 || tr.RouteID != "" || tr.Message == "" {
		t.Fatalf("no route: %d %+v", rec.Code, tr)
	}
	// e1 stops serving the service: the fallback serves, e1's reason is
	// the edge's own.
	e1.load.down.Store(true)
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		_, tr = trace("http://sfo.cdn.mysite.com/share/test/image-01.jpg")
		if tr.SelectedNodeID == e3.id {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("fallback never selected: %+v", tr)
		}
	}
	byNode = map[string]apiv1.RouteCandidate{}
	for _, c := range tr.Candidates {
		byNode[c.NodeID] = c
	}
	if c := byNode[e1.id]; c.Reason != apiv1.RejectNotServing || c.Detail != "delivery is held on this node" || !tr.Fallback {
		t.Errorf("not serving candidate %+v (fallback %v)", c, tr.Fallback)
	}

	// Without a token, or with a token for another path, nothing changes.
	for _, tok := range []string{"", mustToken(t, w.ca, time.Now())} {
		req := httptest.NewRequest("GET", "http://sfo.cdn.mysite.com/share/test/image-01.jpg", nil)
		if tok != "" {
			req.Header.Set(apiv1.TraceHeader, tok)
		}
		rec := httptest.NewRecorder()
		w.lookup.Handler().ServeHTTP(rec, req)
		var any map[string]any
		if rec.Code != 307 || (rec.Body.Len() > 0 && json.Unmarshal(rec.Body.Bytes(), &any) == nil && any["schema"] == apiv1.SchemaRouteTrace) {
			t.Fatalf("untraced answer: %d %s", rec.Code, rec.Body.String())
		}
	}
}
