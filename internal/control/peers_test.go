package control

import (
	"encoding/json"
	"testing"

	apiv1 "meridian/api/v1"
	"meridian/internal/store"
)

// TestSharePeersAndPeerAddress: each member's snapshot lists the share's
// other approved members with their roles and the peer address they
// reported (a bare ":port" completed with the connection's address);
// revocation removes a node from every peer list. Agents see the same
// peers whether the controller lists them inline (agents without
// apiv1.CapabilityPeerSets) or in share peer sets (card 40 follow-up).
func TestSharePeersAndPeerAddress(t *testing.T) {
	t.Run("peer_sets", func(t *testing.T) { testSharePeers(t, false) })
	t.Run("inline", func(t *testing.T) { testSharePeers(t, true) })
}

func testSharePeers(t *testing.T, inline bool) {
	f := newFixture(t)
	c1, n1 := f.node("src-01")
	c2, n2 := f.node("dst-01")
	share := apiv1.NewID(apiv1.PrefixShare)
	err := f.st.Update(f.ctx, func(tx *store.Tx) error {
		sh := apiv1.Share{Schema: apiv1.SchemaShare, ID: share, Name: "web", Policy: apiv1.DefaultSharePolicy()}
		b, _ := json.Marshal(sh)
		if _, err := tx.Create(apiv1.ResourceShare, share, b, store.Change{Actor: f.owner}); err != nil {
			return err
		}
		for _, m := range []apiv1.ShareMember{
			{Schema: apiv1.SchemaShareMember, ShareID: share, NodeID: n1.ID, Role: apiv1.ShareReadWrite, Path: "/srv/web", OS: "linux"},
			{Schema: apiv1.SchemaShareMember, ShareID: share, NodeID: n2.ID, Role: apiv1.ShareReceiveOnly, Path: "/srv/web", OS: "linux"},
		} {
			b, _ := json.Marshal(m)
			if _, err := tx.Create(apiv1.ResourceShareMember, apiv1.ShareMemberID(m.NodeID, share), b, store.Change{Actor: f.owner}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	a1, a2 := f.agent(c1, "src-01"), f.agent(c2, "dst-01")
	a1.PeerAddress = ":7401"
	a1.InlinePeers, a2.InlinePeers = inline, inline
	run(t, a1)
	run(t, a2)

	peer := func(a *Agent, id string) (apiv1.SharePeer, bool) {
		s, ok := a.Snapshot()
		if !ok || len(s.Shares) != 1 {
			return apiv1.SharePeer{}, false
		}
		for _, p := range s.Shares[0].Peers {
			if p.NodeID == id {
				return p, true
			}
		}
		return apiv1.SharePeer{}, false
	}
	waitFor(t, "source address in receiver snapshot", func() bool {
		p, ok := peer(a2, n1.ID)
		return ok && p.Role == apiv1.ShareReadWrite && p.Address == "127.0.0.1:7401"
	})
	waitFor(t, "receiver in source snapshot", func() bool {
		p, ok := peer(a1, n2.ID)
		return ok && p.Role == apiv1.ShareReceiveOnly && p.Address == ""
	})
	if s, _ := a1.Snapshot(); len(s.Shares[0].Peers) != 1 {
		t.Fatalf("own node listed as peer: %+v", s.Shares[0].Peers)
	}
	// Delivery mode: peer-set agents get memberships without inline peers.
	waitFor(t, "delivery mode", func() bool {
		w, ok := a1.WireSnapshot()
		return ok && len(w.Shares) == 1 && w.Shares[0].PeerSet == !inline && (len(w.Shares[0].Peers) == 0) == !inline
	})
	if got := f.current(n1.ID).PeerAddress; got != "127.0.0.1:7401" {
		t.Fatalf("node peer address %q", got)
	}
	if evs := f.events("node.peer_address_changed"); len(evs) != 1 {
		t.Fatalf("peer address events: %d", len(evs))
	}
	// Revocation drops the node from its peers' lists.
	if _, err := f.en.Revoke(f.ctx, f.owner, n2.ID, f.current(n2.ID).Revision); err != nil {
		t.Fatal(err)
	}
	f.svc.Notify()
	waitFor(t, "revoked peer removed", func() bool {
		s, ok := a1.Snapshot()
		return ok && len(s.Shares) == 1 && len(s.Shares[0].Peers) == 0
	})
}

func TestResolvePeerAddress(t *testing.T) {
	for _, c := range []struct{ in, remote, want string }{
		{":7401", "10.1.2.3:51234", "10.1.2.3:7401"},
		{":7401", "[2001:db8::7]:5000", "[2001:db8::7]:7401"},
		{"edge.example:7401", "10.1.2.3:1", "edge.example:7401"},
		{"", "10.1.2.3:1", ""},
	} {
		if got := ResolvePeerAddress(c.in, c.remote); got != c.want {
			t.Errorf("%q from %q = %q, want %q", c.in, c.remote, got, c.want)
		}
	}
}
