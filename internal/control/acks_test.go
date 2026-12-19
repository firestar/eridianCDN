package control

import (
	"testing"
	"time"

	apiv1 "meridian/api/v1"
)

// TestServiceAckHistory: an acknowledged snapshot revision maps to the
// service revisions that snapshot carried, also for an older snapshot
// still in the history; an unknown revision is reported as not known;
// Drifted lists only connected, error-free nodes past the grace.
func TestServiceAckHistory(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	s := New(nil, Options{Now: func() time.Time { return now }})
	snap := func(rev, svcRev uint64, at time.Time) *apiv1.ClusterSnapshot {
		return &apiv1.ClusterSnapshot{Revision: rev, GeneratedAt: at,
			Services: []apiv1.NodeService{{ServiceID: "svc_a", Revision: svcRev}}}
	}
	ns := &nodeState{id: "n1", conn: apiv1.ConnOnline}
	s.nodes["n1"] = ns
	ns.desired = 5
	ns.setSnap(snap(5, 1, now))
	ns.desired = 6
	ns.setSnap(snap(6, 2, now))

	ns.applied = 5
	ns.noteAck(5)
	_, acks := s.ServiceAcks("svc_a")
	if a := acks["n1"]; a.Desired != 2 || !a.AppliedKnown || a.Applied != 1 || a.InSync {
		t.Fatalf("older ack: %+v", a)
	}
	ns.applied = 6
	ns.noteAck(6)
	if _, acks = s.ServiceAcks("svc_a"); acks["n1"].Applied != 2 || !acks["n1"].InSync {
		t.Fatalf("current ack: %+v", acks["n1"])
	}
	ns.applied = 3 // e.g. restored agent state, not in the history
	ns.noteAck(3)
	if _, acks = s.ServiceAcks("svc_a"); acks["n1"].AppliedKnown {
		t.Fatalf("unknown ack reported known: %+v", acks["n1"])
	}
	for i := uint64(7); i < 7+snapHistory+2; i++ {
		ns.desired = i
		ns.setSnap(snap(i, 3, now))
	}
	if len(ns.hist) != snapHistory {
		t.Fatalf("history not bounded: %d", len(ns.hist))
	}

	// Drift: n1 has not applied its snapshot; it is listed only past the
	// grace, and never while it reports an error or is offline.
	if d := s.Drifted(time.Minute); len(d) != 0 {
		t.Fatalf("drifted within grace: %v", d)
	}
	now = now.Add(2 * time.Minute)
	if d := s.Drifted(time.Minute); len(d) != 1 || d[0] != "n1" {
		t.Fatalf("drifted: %v", d)
	}
	ns.applyErr = "rejected"
	if d := s.Drifted(time.Minute); len(d) != 0 {
		t.Fatalf("failed node listed as drifted: %v", d)
	}
	ns.applyErr, ns.conn = "", apiv1.ConnOffline
	if d := s.Drifted(time.Minute); len(d) != 0 {
		t.Fatalf("offline node listed as drifted: %v", d)
	}
}
