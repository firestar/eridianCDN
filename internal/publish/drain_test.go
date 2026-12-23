package publish

import (
	"testing"
	"time"

	apiv1 "eridian/api/v1"
)

// TestEdgeDrainGrace: right after a drain or maintenance arrives the edge
// serves clients already sent to it but reports not serving; hold,
// revocation, suspension and a stale policy stay immediate.
func TestEdgeDrainGrace(t *testing.T) {
	f := newFixture(t)
	grace := true
	f.edge.Grace = func() bool { return grace }
	svc := f.snap.snap.Services[0].ServiceID
	want := func(name string, status int) {
		t.Helper()
		if r := f.do("GET", "a.example.test", "/docs/guide.txt"); r.code != status {
			t.Fatalf("%s: want %d, got %d %s", name, status, r.code, r.body)
		} else if status == 503 && r.h.Get("Retry-After") == "" {
			t.Fatalf("%s: 503 without Retry-After", name)
		}
	}
	active := f.snap.snap.Node
	for _, c := range []struct {
		name    string
		during  int
		reason  string
		service apiv1.SuspensionReason
		fn      func(n *apiv1.NodeIdentity)
	}{
		{"draining", 200, "this node is draining", "", func(n *apiv1.NodeIdentity) { n.Delivery = apiv1.DeliveryDraining }},
		{"maintenance", 200, "this node is in maintenance", "", func(n *apiv1.NodeIdentity) { n.Maintenance = true }},
		{"held", 503, "delivery is held on this node", "", func(n *apiv1.NodeIdentity) { n.Delivery = apiv1.DeliveryHeld }},
		{"held in maintenance", 503, "this node is in maintenance", "", func(n *apiv1.NodeIdentity) { n.Delivery, n.Maintenance = apiv1.DeliveryHeld, true }},
		{"revoked", 503, "this node is not approved", "", func(n *apiv1.NodeIdentity) {
			n.Membership, n.Delivery = apiv1.MembershipRevoked, apiv1.DeliveryDraining
		}},
		{"suspended", 403, "this service is suspended", apiv1.SuspendedByOperator, func(n *apiv1.NodeIdentity) { n.Delivery = apiv1.DeliveryDraining }},
	} {
		f.snap.update(func(s *apiv1.ClusterSnapshot) { c.fn(&s.Node); s.Services[0].Suspended = c.service })
		want(c.name+" during the grace", c.during)
		if ok, reason := f.edge.ServiceStatus(svc); ok || reason != c.reason {
			t.Fatalf("%s: status %t %q", c.name, ok, reason)
		}
		grace = false
		if c.during == 200 {
			want(c.name+" after the grace", 503)
		}
		grace = true
		f.snap.update(func(s *apiv1.ClusterSnapshot) { s.Node = active; s.Services[0].Suspended = "" })
		want(c.name+" ended", 200)
	}
	f.snap.update(func(s *apiv1.ClusterSnapshot) { s.Node.Delivery = apiv1.DeliveryDraining })
	f.now = t0.Add(301 * time.Second)
	want("stale policy during the grace", 503)
}
