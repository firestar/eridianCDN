package control

import (
	"context"
	"net"
	"net/http"
	"slices"
	"testing"

	apiv1 "eridian/api/v1"
)

// TestApplyReachGuessedAndExplicit (card PD1): bare ":port" addresses
// are resolved against the connection source and flagged as guessed;
// explicit addresses replace them and are never guessed; heartbeats count
// per direction.
func TestApplyReachGuessedAndExplicit(t *testing.T) {
	s := New(nil, Options{})
	id := apiv1.NewID(apiv1.PrefixNode)
	hb := func() apiv1.Heartbeat {
		return apiv1.Heartbeat{PeerAddress: ":7401", ControlListen: ":7405",
			Listeners: []apiv1.NodeListener{{Kind: apiv1.NodeListenerEdgeHTTP, Address: "198.51.100.4:80"}, {Kind: apiv1.NodeListenerLookupHTTP, Address: ":8053"}}}
	}
	h := hb()
	s.applyReach(context.Background(), id, &h, "192.0.2.10:51234")
	if h.PeerAddress != "192.0.2.10:7401" || h.Listeners[1].Address != "192.0.2.10:8053" || h.Listeners[0].Address != "198.51.100.4:80" {
		t.Fatalf("guessed: %+v", h)
	}
	o, ok := s.ReachObserved(id)
	want := []apiv1.ReachRole{apiv1.ReachRolePeer, apiv1.ReachRoleLookupHTTP, apiv1.ReachRoleControl}
	if !ok || !slices.Equal(o.Guessed, want) || o.LastNodeDialed.IsZero() || !o.LastControllerDialed.IsZero() || o.ControlListen != ":7405" {
		t.Fatalf("observation: %+v", o)
	}

	// Explicit addresses win and are not guessed.
	rec := apiv1.NodeReach{Scope: apiv1.ReachScopeNode, ID: id, Addresses: []apiv1.ReachAddress{
		{Role: apiv1.ReachRolePeer, LAN: "10.1.0.4:7401", Public: "203.0.113.4:7401"},
		{Role: apiv1.ReachRoleLookupHTTP, Public: "203.0.113.4:8053"},
		{Role: apiv1.ReachRoleControl, LAN: "10.1.0.4:7405"}}}
	s.setReach(clusterState{nodes: []apiv1.NodeIdentity{{ID: id}}, reach: map[string]apiv1.NodeReach{id: rec}})
	h = hb()
	s.applyReach(WithControllerDialed(context.Background()), id, &h, "10.1.0.4:7405")
	if h.PeerAddress != "10.1.0.4:7401" || h.Listeners[1].Address != "203.0.113.4:8053" {
		t.Fatalf("explicit: %+v", h)
	}
	o, _ = s.ReachObserved(id)
	if len(o.Guessed) != 0 || o.LastControllerDialed.IsZero() {
		t.Fatalf("explicit observation: %+v", o)
	}
	for _, r := range o.Reported {
		if r.Guessed {
			t.Fatalf("reported guessed: %+v", o.Reported)
		}
	}
	// Health carries the mode and both directions' last heartbeats.
	rec.Mode = apiv1.ReachControllerDials
	s.setReach(clusterState{nodes: []apiv1.NodeIdentity{{ID: id}}, reach: map[string]apiv1.NodeReach{id: rec}})
	hl := s.HealthFor([]apiv1.NodeIdentity{{ID: id}})[0]
	if hl.ReachMode != apiv1.ReachControllerDials || hl.LastNodeDialedAt == nil || hl.LastControllerDialedAt == nil {
		t.Fatalf("health reach: %+v", hl)
	}
	if other := s.HealthFor([]apiv1.NodeIdentity{{ID: apiv1.NewID(apiv1.PrefixNode)}})[0]; other.ReachMode != apiv1.ReachNodeDials ||
		other.LastNodeDialedAt != nil || other.LastControllerDialedAt != nil {
		t.Fatalf("unseen node health reach: %+v", other)
	}

	// Controller-dialed requests hide their local address from listen
	// trial accounting.
	ctx := context.WithValue(WithControllerDialed(context.Background()), http.LocalAddrContextKey, &net.TCPAddr{Port: 1})
	if a, _ := stripLocalAddr(ctx).Value(http.LocalAddrContextKey).(net.Addr); a != nil {
		t.Fatalf("local addr kept: %v", a)
	}
}

// TestReachDeliveryNeedsControlAddress (PD1 review): a group-level
// controller_dials mode reaches a node's snapshot only once the node has a
// control address; otherwise the node would stop dialing while the
// controller has nothing to dial.
func TestReachDeliveryNeedsControlAddress(t *testing.T) {
	id, gid := apiv1.NewID(apiv1.PrefixNode), apiv1.NewID(apiv1.PrefixGroup)
	n := apiv1.NodeIdentity{ID: id, Membership: apiv1.MembershipApproved, GroupIDs: []string{gid}}
	recs := map[string]apiv1.NodeReach{gid: {Scope: apiv1.ReachScopeGroup, ID: gid, Mode: apiv1.ReachControllerDials}}
	cs := clusterState{nodes: []apiv1.NodeIdentity{n}, reach: recs}
	if snap, _ := buildMode(cs, n, false); snap.Reach != nil {
		t.Fatalf("controller_dials delivered without a control address: %+v", snap.Reach)
	}
	s := New(nil, Options{})
	s.setReach(cs)
	if _, ok := s.ControllerDialedNodes()[id]; ok {
		t.Fatal("node without control address counted as controller-dialed")
	}
	recs[id] = apiv1.NodeReach{Scope: apiv1.ReachScopeNode, ID: id, Addresses: []apiv1.ReachAddress{{Role: apiv1.ReachRoleControl, LAN: "10.1.0.4:7405"}}}
	if snap, _ := buildMode(cs, n, false); snap.Reach == nil || snap.Reach.Mode != apiv1.ReachControllerDials {
		t.Fatalf("controller_dials not delivered: %+v", snap.Reach)
	}
	s.setReach(cs)
	if _, ok := s.ControllerDialedNodes()[id]; !ok {
		t.Fatal("node with control address not controller-dialed")
	}
}
