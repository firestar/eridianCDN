package telemetry

import (
	"testing"
	"time"

	apiv1 "meridian/api/v1"
)

// Link policies' slow_ms (card 42c) replace the fleet latency threshold
// for their node links (both directions); site links keep the default.
// The share filter keeps links between two members of the share.
func TestLinkPolicyThresholdsAndShareFilter(t *testing.T) {
	s, c := newTest(t, Options{DegradedLatency: 500 * time.Millisecond})
	a, b, x := newAgent(1, 1), newAgent(2, 2), newAgent(3, 2)
	for _, n := range []*agent{a, b, x} {
		n.send(s, c)
	}
	s.Drain()
	for range 5 {
		c.Add(30 * time.Second)
		b.pull(a.id, 10, 0, 1<<20, 10*300_000) // 300 ms each
		a.pull(b.id, 10, 0, 1<<20, 10*100_000) // 100 ms each
		x.pull(a.id, 10, 0, 1<<20, 10*300_000)
		for _, n := range []*agent{a, b, x} {
			n.send(s, c)
		}
		s.Drain()
	}
	state := func(from, to string) apiv1.LinkHealth {
		t.Helper()
		lt, err := s.Link(from, to, apiv1.Range1h)
		if err != nil {
			t.Fatal(err)
		}
		return lt.Health
	}
	if h := state(a.id, b.id); h.State != apiv1.LinkHealthy || h.SlowMs != 0 {
		t.Fatalf("default threshold: %+v", h)
	}
	s.SetSlowThresholds(map[[2]string]time.Duration{{a.id, b.id}: 250 * time.Millisecond, {b.id, a.id}: 250 * time.Millisecond})
	if h := state(a.id, b.id); h.State != apiv1.LinkDegraded || h.SlowMs != 250 || h.Reason != "mean latency 300 ms" {
		t.Fatalf("policy threshold a->b: %+v", h)
	}
	if h := state(b.id, a.id); h.State != apiv1.LinkHealthy || h.SlowMs != 250 {
		t.Fatalf("policy threshold b->a: %+v", h)
	}
	if h := state(a.id, x.id); h.State != apiv1.LinkHealthy || h.SlowMs != 0 {
		t.Fatalf("other link: %+v", h)
	}
	sites, _ := s.SiteLinks(LinkQuery{}, "", 0)
	for _, h := range sites.Items {
		if h.State != apiv1.LinkHealthy || h.SlowMs != 0 {
			t.Fatalf("site link judged by a node policy: %+v", h)
		}
	}
	s.SetSlowThresholds(nil)
	if h := state(a.id, b.id); h.State != apiv1.LinkHealthy {
		t.Fatalf("threshold not cleared: %+v", h)
	}

	// Share filter: only links with both ends in the share.
	share := fixedID(apiv1.PrefixShare, 1)
	members := map[string]bool{a.id: true, b.id: true}
	p, err := s.Links(LinkQuery{Share: share, Members: members}, "", 0)
	if err != nil || len(p.Items) != 2 || p.Counts.Healthy != 2 {
		t.Fatalf("share filter: %+v %v", p, err)
	}
	for _, h := range p.Items {
		if h.FromNodeID == x.id || h.ToNodeID == x.id {
			t.Fatalf("non-member link %+v", h)
		}
	}
	if _, err := s.Links(LinkQuery{Share: "share_bad"}, "", 0); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("bad share: %v", err)
	}
}
