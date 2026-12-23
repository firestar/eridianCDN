package control

import (
	"testing"
	"time"

	apiv1 "eridian/api/v1"
)

// TestDrainGrace: a drain or maintenance of a serving node opens one short
// grace; hold, a restart and later changes never do.
func TestDrainGrace(t *testing.T) {
	f := newFixture(t)
	a, ac := contacted(t, f, "sfo-edge-01")
	a.DrainGrace, a.InFlight = 0, func() int64 { return 0 }
	id := a.mustSnapshot(t).NodeID
	exchange := func(x *Agent) {
		t.Helper()
		if _, err := x.Exchange(f.ctx, 0); err != nil {
			t.Fatal(err)
		}
	}
	deliver := func(d apiv1.DeliveryState) {
		t.Helper()
		if _, err := f.svc.SetDelivery(f.ctx, f.owner, id, f.current(id).Revision, apiv1.NodeDelivery{Delivery: d}); err != nil {
			t.Fatal(err)
		}
	}
	maintenance := func(on bool) {
		t.Helper()
		if _, err := f.svc.SetMaintenance(f.ctx, f.owner, id, f.current(id).Revision, apiv1.NodeMaintenance{Maintenance: on}); err != nil {
			t.Fatal(err)
		}
	}
	grace := func(x *Agent, want bool, when string) {
		t.Helper()
		if got := x.InDrainGrace(); got != want {
			t.Fatalf("%s: in grace %t, want %t", when, got, want)
		}
	}
	deliver(apiv1.DeliveryActive)
	exchange(a)
	grace(a, false, "serving")

	deliver(apiv1.DeliveryDraining)
	exchange(a)
	grace(a, true, "drain arrived")
	// Not drained while the edge still takes new requests.
	exchange(a)
	if h := f.health(id); !h.InSync || h.Drained || h.InFlight == 0 {
		t.Fatalf("during the grace: %+v", h)
	}
	ac.Advance(DefaultDrainGrace - time.Second)
	grace(a, true, "before the end")
	// Maintenance on a draining node does not extend it.
	maintenance(true)
	exchange(a)
	ac.Advance(time.Second)
	grace(a, false, "after the grace")
	exchange(a)
	if h := f.health(id); !h.Drained || h.InFlight != 0 {
		t.Fatalf("after the grace: %+v", h)
	}
	maintenance(false)
	exchange(a)
	grace(a, false, "maintenance ended, still draining")

	// A node restarted while drained refuses from the start.
	b := restarted(f, a, "sfo-edge-01", ac)
	grace(b, false, "restarted while drained")
	exchange(b)
	exchange(b)
	grace(b, false, "restarted while drained, connected")

	// Maintenance of a serving node; hold ends the grace at once.
	deliver(apiv1.DeliveryActive)
	exchange(b)
	maintenance(true)
	exchange(b)
	grace(b, true, "maintenance arrived")
	deliver(apiv1.DeliveryHeld)
	exchange(b)
	grace(b, false, "held during the grace")

	// Hold has no grace.
	maintenance(false)
	deliver(apiv1.DeliveryActive)
	exchange(b)
	deliver(apiv1.DeliveryHeld)
	exchange(b)
	grace(b, false, "hold")

	// Drained while the process was down: its saved snapshot says active,
	// but the drain is not news to the lookups.
	deliver(apiv1.DeliveryActive)
	exchange(b)
	deliver(apiv1.DeliveryDraining)
	c := restarted(f, b, "sfo-edge-01", ac)
	if s := c.mustSnapshot(t); s.Node.Delivery != apiv1.DeliveryActive {
		t.Fatalf("saved snapshot: %s", s.Node.Delivery)
	}
	exchange(c)
	if s := c.mustSnapshot(t); s.Node.Delivery != apiv1.DeliveryDraining {
		t.Fatalf("snapshot: %s", s.Node.Delivery)
	}
	grace(c, false, "drained while down")

	// Revoking is immediate.
	deliver(apiv1.DeliveryActive)
	exchange(c)
	if _, err := f.en.Revoke(f.ctx, f.owner, id, f.current(id).Revision); err != nil {
		t.Fatal(err)
	}
	c.Exchange(f.ctx, 0)
	grace(c, false, "revoked")
}
