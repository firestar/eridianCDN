package routing

import (
	"net/http"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
)

// TestChooseFailFast (card 18b): an edge whose latest status probe failed
// is passed over at once while another edge (local, else fallback) is
// eligible, and is still used as a last resort until its health expires.
func TestChooseFailFast(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	l := &Lookup{HealthTTL: 15 * time.Second, ProbeEvery: 5 * time.Second, IndexTTL: 2 * time.Minute, Now: func() time.Time { return now }}
	l.init()
	svc, share := apiv1.NewID(apiv1.PrefixService), apiv1.NewID(apiv1.PrefixShare)
	a, b, c := apiv1.NewID(apiv1.PrefixNode), apiv1.NewID(apiv1.PrefixNode), apiv1.NewID(apiv1.PrefixNode)
	rt := &lroute{r: apiv1.NodeRoute{RouteID: apiv1.NewID(apiv1.PrefixZone), SiteID: siteSFO, FallbackSiteID: siteLAX,
		Strategy: apiv1.StrategyLeastConnections, ServiceID: svc, ShareID: share,
		Edges: []apiv1.RouteEdge{
			{NodeID: a, SiteID: siteSFO, Host: "sfo-a.cdn.example.com", State: apiv1.TargetServing},
			{NodeID: b, SiteID: siteSFO, Host: "sfo-b.cdn.example.com", State: apiv1.TargetServing},
			{NodeID: c, SiteID: siteLAX, Host: "lax-c.cdn.example.com", State: apiv1.TargetServing},
		}}}
	holders := map[string]bool{}
	for _, id := range []string{a, b, c} {
		holders[id] = false
		l.pairs[pairKey(id, share)] = &pairState{node: id, share: share, synced: now}
		l.edges[id] = &edgeHealth{probedAt: now, status: apiv1.EdgeStatus{NodeID: id, CapacityBytesPerSecond: 100 << 20,
			Services: []apiv1.EdgeServiceStatus{{ServiceID: svc, Serving: true}}}}
	}
	pick := func() (string, int, *traceRec) {
		t.Helper()
		tr := &traceRec{}
		e, code, _ := l.choose(nil, rt, "sfo.cdn.example.com", "f.jpg", holders, false, now, tr)
		return e.NodeID, code, tr
	}
	fail := func(id string) {
		h := l.edges[id]
		h.fails++
		h.lastError = "edge unreachable: connection refused"
	}
	count := func(n int) map[string]int {
		got := map[string]int{}
		for range n {
			// Untraced: traced requests never count redirects (card 29).
			e, code, _ := l.choose(nil, rt, "sfo.cdn.example.com", "f.jpg", holders, false, now, nil)
			if code != http.StatusTemporaryRedirect {
				t.Fatalf("want 307, got %d", code)
			}
			got[e.NodeID]++
		}
		return got
	}
	reason := func(tr *traceRec, id string) apiv1.RouteCandidate {
		for _, c := range tr.t.Candidates {
			if c.NodeID == id {
				return c
			}
		}
		t.Fatalf("no trace candidate %s", id)
		return apiv1.RouteCandidate{}
	}

	// Both local edges healthy: both used, never the fallback.
	if got := count(60); got[a] == 0 || got[b] == 0 || got[c] != 0 {
		t.Fatalf("healthy spread %v", got)
	}

	// a's latest probe fails (still within HealthTTL): every request goes
	// to b at once, none to the dead edge.
	fail(a)
	if got := count(60); got[b] != 60 {
		t.Fatalf("failed edge still selected: %v", got)
	}
	_, _, tr := pick()
	if rc := reason(tr, a); rc.Eligible || rc.Reason != apiv1.RejectProbeFailed || rc.Detail == "" {
		t.Fatalf("trace of failed edge %+v", rc)
	}

	// Both local edges failed: the healthy fallback edge serves.
	fail(b)
	if got := count(20); got[c] != 20 {
		t.Fatalf("fallback not used for failed local edges: %v", got)
	}

	// Every edge failed: no alternative, so the local edges whose last good
	// status is fresh are still used (health-expiry semantics).
	fail(c)
	got := count(40)
	if got[c] != 0 || got[a]+got[b] != 40 {
		t.Fatalf("last resort %v", got)
	}
	id, _, tr := pick()
	if rc := reason(tr, id); !rc.Eligible || !rc.Selected || rc.Reason != "" {
		t.Fatalf("trace of last-resort edge %+v", rc)
	}
	if tr.t.Fallback {
		t.Fatal("last resort from local site marked fallback")
	}

	// Health expiry still applies: a and b expired -> c as last resort.
	l.edges[a].probedAt = now.Add(-16 * time.Second)
	l.edges[b].probedAt = now.Add(-16 * time.Second)
	if got := count(10); got[c] != 10 {
		t.Fatalf("expired local edges used: %v", got)
	}
	_, _, tr = pick()
	if !tr.t.Fallback || reason(tr, a).Reason != apiv1.RejectHealthExpired {
		t.Fatalf("trace %+v", tr.t)
	}

	// Everything expired: 503 (held), as before.
	l.edges[c].probedAt = now.Add(-16 * time.Second)
	if _, code, _ := pick(); code != http.StatusServiceUnavailable {
		t.Fatalf("all expired: %d", code)
	}

	// A successful probe (fails reset) makes an edge first choice again.
	l.edges[a].probedAt, l.edges[a].fails, l.edges[a].lastError = now, 0, ""
	l.edges[b].probedAt = now
	if got := count(20); got[a] != 20 {
		t.Fatalf("recovered edge not preferred: %v", got)
	}
}

func TestRetryDelay(t *testing.T) {
	every := 5 * time.Second
	for fails, want := range map[int]time.Duration{0: time.Second, 1: time.Second, 2: 2 * time.Second, 3: 4 * time.Second, 4: every, 100: every} {
		if got := retryDelay(fails, every); got != want {
			t.Errorf("retryDelay(%d) = %v, want %v", fails, got, want)
		}
	}
	if got := retryDelay(1, 50*time.Millisecond); got != 50*time.Millisecond {
		t.Errorf("short ProbeEvery: %v", got)
	}
}
