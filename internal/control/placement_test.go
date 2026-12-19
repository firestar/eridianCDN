package control

import (
	"encoding/json"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/store"
)

// TestPeerPlacementFields: snapshots list each peer's site, groups and
// whether placement counts it as lost — never connected, offline, or its
// folder unavailable — and the flag clears when it returns (card 12).
func TestPeerPlacementFields(t *testing.T) {
	f := newFixture(t)
	_, n1 := f.node("sfo-01")
	_, n2 := f.node("sfo-02")
	site, err := f.svc.CreateSite(f.ctx, f.owner, apiv1.SiteRequest{Schema: apiv1.SchemaSiteRequest, Name: "sfo"})
	if err != nil {
		t.Fatal(err)
	}
	if n2, err = f.svc.SetAssignment(f.ctx, f.owner, n2.ID, f.current(n2.ID).Revision,
		apiv1.NodeAssignment{Schema: apiv1.SchemaNodeAssignment, SiteID: site.ID, GroupIDs: []string{}}); err != nil {
		t.Fatal(err)
	}
	share := apiv1.NewID(apiv1.PrefixShare)
	err = f.st.Update(f.ctx, func(tx *store.Tx) error {
		pol := apiv1.DefaultSharePolicy()
		pol.Placement = &apiv1.SharePlacement{Copies: 1}
		b, _ := json.Marshal(apiv1.Share{Schema: apiv1.SchemaShare, ID: share, Name: "web", Policy: pol})
		if _, err := tx.Create(apiv1.ResourceShare, share, b, store.Change{Actor: f.owner}); err != nil {
			return err
		}
		for _, n := range []apiv1.NodeIdentity{n1, n2} {
			b, _ := json.Marshal(apiv1.ShareMember{Schema: apiv1.SchemaShareMember, ShareID: share, NodeID: n.ID,
				Role: apiv1.ShareReceiveOnly, Path: "/srv/web", OS: "linux"})
			if _, err := tx.Create(apiv1.ResourceShareMember, apiv1.ShareMemberID(n.ID, share), b, store.Change{Actor: f.owner}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.svc.Reconcile(f.ctx); err != nil {
		t.Fatal(err)
	}
	peerOf := func(self, other string) apiv1.SharePeer {
		t.Helper()
		if err := f.svc.Reconcile(f.ctx); err != nil {
			t.Fatal(err)
		}
		s, ok := f.svc.Snapshot(self)
		shares := resolvedShares(f.svc, s)
		if !ok || len(shares) != 1 || len(shares[0].Peers) != 1 || shares[0].Peers[0].NodeID != other {
			t.Fatalf("snapshot of %s: %+v", self, shares)
		}
		if s.Shares[0].Policy.Placement == nil || s.Shares[0].Policy.Placement.Copies != 1 {
			t.Fatalf("placement policy not delivered: %+v", s.Shares[0].Policy)
		}
		return shares[0].Peers[0]
	}
	// Never connected.
	if p := peerOf(n1.ID, n2.ID); !p.Lost || p.SiteID != site.ID {
		t.Fatalf("peer before first heartbeat %+v", p)
	}
	if r := f.svc.LostReason(n2.ID, share); r != apiv1.LostNeverConnected {
		t.Fatalf("reason %q", r)
	}
	hb := heartbeat(n2, "boot-aaaaaaaa", 1, 0)
	if _, err := f.svc.Exchange(f.ctx, n2, hb); err != nil {
		t.Fatal(err)
	}
	if p := peerOf(n1.ID, n2.ID); p.Lost {
		t.Fatalf("online peer lost: %+v", p)
	}
	// Folder unavailable.
	hb = heartbeat(n2, "boot-aaaaaaaa", 2, 0)
	hb.Shares = []apiv1.ShareReport{{ShareID: share, MemberRevision: 1, State: apiv1.MemberUnavailable, Message: "gone"}}
	if _, err := f.svc.Exchange(f.ctx, n2, hb); err != nil {
		t.Fatal(err)
	}
	if p := peerOf(n1.ID, n2.ID); !p.Lost || f.svc.LostReason(n2.ID, share) != apiv1.LostFolder {
		t.Fatalf("unavailable folder: %+v", p)
	}
	hb = heartbeat(n2, "boot-aaaaaaaa", 3, 0)
	hb.Shares = []apiv1.ShareReport{{ShareID: share, MemberRevision: 1, State: apiv1.MemberActive}}
	if _, err := f.svc.Exchange(f.ctx, n2, hb); err != nil {
		t.Fatal(err)
	}
	if p := peerOf(n1.ID, n2.ID); p.Lost {
		t.Fatalf("recovered folder still lost: %+v", p)
	}
	// Offline after missed heartbeats; stale does not count.
	f.clock.Advance(46 * time.Second)
	if err := f.svc.CheckLiveness(f.ctx); err != nil {
		t.Fatal(err)
	}
	if p := peerOf(n1.ID, n2.ID); p.Lost {
		t.Fatalf("stale peer lost: %+v", p)
	}
	f.clock.Advance(5 * time.Minute)
	if err := f.svc.CheckLiveness(f.ctx); err != nil {
		t.Fatal(err)
	}
	if p := peerOf(n1.ID, n2.ID); !p.Lost || f.svc.LostReason(n2.ID, share) != apiv1.LostOffline {
		t.Fatalf("offline peer: %+v", p)
	}
	// Back online.
	if _, err := f.svc.Exchange(f.ctx, n2, heartbeat(n2, "boot-aaaaaaaa", 4, 0)); err != nil {
		t.Fatal(err)
	}
	if p := peerOf(n1.ID, n2.ID); p.Lost {
		t.Fatalf("returned peer still lost: %+v", p)
	}
}
