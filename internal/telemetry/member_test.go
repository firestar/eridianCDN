package telemetry

import (
	"testing"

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
