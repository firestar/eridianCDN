package control

import (
	"time"

	apiv1 "eridian/api/v1"
)

// DefaultDrainGrace is how long an edge keeps serving new requests after a
// drain or maintenance arrives; it reports not serving at once. Lookups
// normally learn of the change from the controller within about a second,
// like the edge. One that lost the controller learns it from the edge's
// status: probed every 5 s ±10%, started on a 1 s tick, so within 6.5 s
// plus the round trip (routing.DefaultProbeEvery). The rest, about 3 s, is
// for the status round trip and for clients to follow a redirect they
// already have (name lookup, TCP and TLS handshake).
const DefaultDrainGrace = 10 * time.Second

// noteDeliveryLocked keeps when this node stopped serving, called for each
// new consumer snapshot. Only a drain or maintenance of a node that was
// serving counts, and only when this process had already heard from the
// controller: a node restarted while drained, also one whose saved
// snapshot still says active, gets no grace. Later changes do not extend
// it; hold and revocation end it. Callers hold a.mu.
func (a *Agent) noteDeliveryLocked(prev *apiv1.ClusterSnapshot, connected bool) {
	n := a.view.Node
	switch {
	case n.Serving(), n.Membership != apiv1.MembershipApproved, n.Delivery == apiv1.DeliveryHeld:
		a.stoppedAt = time.Time{}
	case prev != nil && prev.Node.Serving() && connected:
		a.stoppedAt = a.now()
		// Report the end of the grace, so that a drain completes then and
		// not at the next heartbeat.
		time.AfterFunc(a.drainGrace(), a.Nudge)
	}
}

func (a *Agent) drainGrace() time.Duration {
	if a.DrainGrace > 0 {
		return a.DrainGrace
	}
	return DefaultDrainGrace
}

// InDrainGrace reports whether a drain or maintenance arrived less than
// DrainGrace ago (publish.Edge.Grace).
func (a *Agent) InDrainGrace() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.inDrainGraceLocked()
}

func (a *Agent) inDrainGraceLocked() bool {
	if a.stoppedAt.IsZero() {
		return false
	}
	d := a.now().Sub(a.stoppedAt)
	return d >= 0 && d < a.drainGrace()
}

// drainOpen reports a draining node that still takes new requests: it must
// not be reported as drained yet.
func (a *Agent) drainOpen() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.view != nil && a.view.Node.Delivery == apiv1.DeliveryDraining && a.inDrainGraceLocked()
}
