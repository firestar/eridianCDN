package telemetry

import (
	"testing"
	"time"

	apiv1 "eridian/api/v1"
)

// TestFleetCountsMembersOnly: retired (decommissioned or revoked) nodes
// stop counting as servers, so the overview no longer shows them as
// "not reporting"; their traffic stays in the history.
func TestFleetCountsMembersOnly(t *testing.T) {
	a, b := newAgent(1, 1), newAgent(2, 1)
	s, c := newTest(t, Options{Member: func(id string) bool { return id == a.id }})
	a.send(s, c)
	b.send(s, c)
	s.Drain()
	ft, err := s.Fleet(apiv1.Range1h)
	if err != nil || ft.Nodes != 1 || ft.Reporting != 1 {
		t.Fatalf("fleet with a retired node: nodes=%d reporting=%d err=%v", ft.Nodes, ft.Reporting, err)
	}
	// Without the hook every tracked node counts.
	s2, c2 := newTest(t, Options{})
	a.send(s2, c2)
	b.send(s2, c2)
	s2.Drain()
	if ft, _ := s2.Fleet(apiv1.Range1h); ft.Nodes != 2 {
		t.Fatalf("fleet without hook: nodes=%d", ft.Nodes)
	}
}

// TestLinksMembersOnly: node links with a retired end are left out of link
// lists (after a server swap they showed as failing).
func TestLinksMembersOnly(t *testing.T) {
	a, b, x := newAgent(1, 1), newAgent(2, 2), newAgent(3, 2)
	retired := map[string]bool{x.id: true}
	s, c := newTest(t, Options{Member: func(id string) bool { return !retired[id] }})
	for _, n := range []*agent{a, b, x} {
		n.send(s, c)
	}
	s.Drain()
	c.Add(30 * time.Second)
	b.pull(a.id, 10, 0, 1<<20, 10*100_000)
	a.pull(b.id, 10, 0, 1<<20, 10*100_000)
	a.pull(x.id, 10, 10, 0, 0) // a retired peer: every request fails
	x.pull(a.id, 10, 0, 1<<20, 10*100_000)
	for _, n := range []*agent{a, b, x} {
		n.send(s, c)
	}
	s.Drain()
	p, err := s.Links(LinkQuery{}, "", 0)
	if err != nil || len(p.Items) != 2 || p.Counts.Failing != 0 {
		t.Fatalf("links with a retired peer: %+v %v", p, err)
	}
	for _, h := range p.Items {
		if h.FromNodeID == x.id || h.ToNodeID == x.id {
			t.Fatalf("retired link listed: %+v", h)
		}
	}
}
