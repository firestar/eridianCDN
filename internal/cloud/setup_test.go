package cloud_test

import (
	"context"
	"sync"
	"testing"

	apiv1 "meridian/api/v1"
	"meridian/internal/store"
)

// recordingSetup is a cloud.NodeSetup that records calls and fails for
// nodes listed in fail.
type recordingSetup struct {
	mu    sync.Mutex
	calls map[string]int
	got   map[string][]apiv1.CloudShareAssignment
	place map[string]apiv1.CloudPlacement
	fail  func(nodeID string) error
}

func (r *recordingSetup) ApplyNodeSetup(_ context.Context, actor apiv1.Actor, nodeID string, pl *apiv1.CloudPlacement, shares []apiv1.CloudShareAssignment) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls[nodeID]++
	if r.fail != nil {
		if err := r.fail(nodeID); err != nil {
			return err
		}
	}
	r.got[nodeID] = shares
	if pl != nil {
		r.place[nodeID] = *pl
	}
	return nil
}

func (f *fixture) resource(kind apiv1.ResourceKind, prefix string) string {
	f.t.Helper()
	id := apiv1.NewID(prefix)
	if err := f.st.Update(f.ctx, func(tx *store.Tx) error {
		_, err := tx.Create(kind, id, []byte(`{"id":"`+id+`"}`), store.Change{Actor: f.owner})
		return err
	}); err != nil {
		f.t.Fatal(err)
	}
	return id
}

// TestProvisionAppliesPlacementAndSharesOnEnrollment: placement and share
// assignments reach each node once it enrolls, while it is still pending
// with delivery held; a setup failure is recorded on the server without
// failing the provision.
func TestProvisionAppliesPlacementAndSharesOnEnrollment(t *testing.T) {
	f := newFixture(t)
	f.start()
	a := f.account("Sandbox", "fake-main")
	site := f.resource(apiv1.ResourceSite, apiv1.PrefixSite)
	group := f.resource(apiv1.ResourceGroup, apiv1.PrefixGroup)
	share := f.resource(apiv1.ResourceShare, apiv1.PrefixShare)
	req := request(a.ID, 2)
	req.Placement = &apiv1.CloudPlacement{SiteID: site, GroupIDs: []string{group}}
	req.Shares = []apiv1.CloudShareAssignment{{ShareID: share, Role: apiv1.ShareReceiveOnly, Path: "/srv/web"}}

	// This engine has no NodeSetup: asking for placement is refused.
	est, err := f.svc.Estimate(f.ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	req.ConfirmMonthlyUSDMicros = est.MonthlyUSDMicros
	if _, _, err := f.svc.CreateProvision(f.ctx, f.owner, req); detail(err, "reason") != "no_node_setup" {
		t.Fatalf("without setup: %v", err)
	}
	f.stop()

	rec := &recordingSetup{calls: map[string]int{}, got: map[string][]apiv1.CloudShareAssignment{}, place: map[string]apiv1.CloudPlacement{}}
	f.opts.Setup = rec
	f.start()
	missing := req
	missing.Shares = []apiv1.CloudShareAssignment{{ShareID: apiv1.NewID(apiv1.PrefixShare), Role: apiv1.ShareReadWrite, Path: "/srv/x"}}
	if _, _, err := f.svc.CreateProvision(f.ctx, f.owner, missing); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition || err.(*apiv1.Error).Field != "shares[0].share_id" {
		t.Fatalf("missing share: %v", err)
	}
	if f.fp.Live() != 0 {
		t.Fatal("refused request created instances")
	}

	var failNode string
	rec.fail = func(nodeID string) error {
		if failNode == "" {
			failNode = nodeID
		}
		if nodeID == failNode {
			return apiv1.NewError(apiv1.CodeFailedPrecondition, "folder /srv/web overlaps another share").WithField("path")
		}
		return nil
	}
	p, created, err := f.svc.CreateProvision(f.ctx, f.owner, req)
	if err != nil || !created || p.Placement == nil || p.Placement.SiteID != site || len(p.Shares) != 1 {
		t.Fatalf("create: %v %+v", err, p)
	}
	p = f.wait(p.ID, "setup recorded", func(p apiv1.CloudProvision) bool {
		return p.State == apiv1.CloudAwaitingApproval && p.Servers[0].Setup != "" && p.Servers[1].Setup != ""
	})
	applied, failed := 0, 0
	for _, sv := range p.Servers {
		if sv.Membership != apiv1.MembershipPending || sv.Delivery != apiv1.DeliveryHeld {
			t.Fatalf("setup changed approval or delivery: %+v", sv)
		}
		switch sv.Setup {
		case "applied":
			applied++
			rec.mu.Lock()
			got, pl := rec.got[sv.NodeID], rec.place[sv.NodeID]
			rec.mu.Unlock()
			if len(got) != 1 || got[0].ShareID != share || got[0].Path != "/srv/web" || pl.SiteID != site || pl.GroupIDs[0] != group {
				t.Fatalf("applied setup: %+v %+v", got, pl)
			}
		case "failed":
			failed++
			rec.mu.Lock()
			bad := failNode
			rec.mu.Unlock()
			if sv.NodeID != bad || sv.SetupError == "" {
				t.Fatalf("failed setup: %+v", sv)
			}
		}
	}
	if applied != 1 || failed != 1 {
		t.Fatalf("applied %d failed %d: %+v", applied, failed, p.Servers)
	}
	// Each node is set up once, not on every poll.
	rec.mu.Lock()
	for id, n := range rec.calls {
		if n != 1 {
			t.Errorf("node %s set up %d times", id, n)
		}
	}
	rec.mu.Unlock()
	if evs := f.events("cloud_provision.server_setup"); len(evs) != 2 {
		t.Fatalf("setup events: %d", len(evs))
	}
	f.assertNoSecrets()
}
