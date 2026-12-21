package telemetry

import (
	"testing"
	"time"

	apiv1 "eridian/api/v1"
)

// TestReachInTelemetry (card PD1 gap): node and fleet telemetry carry the
// reach mode and last heartbeat per direction from the Reach hook.
func TestReachInTelemetry(t *testing.T) {
	a, b := newAgent(1, 1), newAgent(2, 1)
	tNode, tCtlOld, tCtl := t0.Add(-time.Minute), t0.Add(-2*time.Minute), t0.Add(-30*time.Second)
	seen := map[string]apiv1.ReachSeen{
		a.id: {Mode: apiv1.ReachNodeDials, LastNodeDialedAt: &tNode, LastControllerDialedAt: &tCtlOld},
		b.id: {Mode: apiv1.ReachControllerDials, LastControllerDialedAt: &tCtl},
	}
	s, c := newTest(t, Options{Reach: func(id string) apiv1.ReachSeen { return seen[id] }})
	a.send(s, c)
	b.send(s, c)
	s.Drain()
	nt, err := s.Node(b.id, apiv1.Range1h)
	if err != nil || nt.Reach == nil || nt.Reach.Mode != apiv1.ReachControllerDials || nt.Reach.LastNodeDialedAt != nil ||
		!nt.Reach.LastControllerDialedAt.Equal(tCtl) {
		t.Fatalf("node reach = %+v %v", nt.Reach, err)
	}
	ft, err := s.Fleet(apiv1.Range1h)
	if err != nil || ft.Reach == nil || ft.Reach.NodeDials != 1 || ft.Reach.ControllerDials != 1 ||
		!ft.Reach.LastNodeDialedAt.Equal(tNode) || !ft.Reach.LastControllerDialedAt.Equal(tCtl) {
		t.Fatalf("fleet reach = %+v %v", ft.Reach, err)
	}
	// Without a hook the fields are omitted.
	s2, c2 := newTest(t, Options{})
	a.send(s2, c2)
	s2.Drain()
	if ft, _ := s2.Fleet(apiv1.Range1h); ft.Reach != nil {
		t.Fatalf("reach without hook: %+v", ft.Reach)
	}
}
