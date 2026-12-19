package shares

import (
	"testing"
	"time"

	apiv1 "eridian/api/v1"
)

// The share list's live figures: conflicts per share and fleet-wide,
// transfer rates where known, and stalled members (pending work, nothing
// received for longer than the rate window).
func TestSharePageFigures(t *testing.T) {
	f := newFixture(t)
	docs, media := f.share("docs"), f.share("media")
	a := f.node("a", "linux", apiv1.MembershipApproved)
	b := f.node("b", "linux", apiv1.MembershipApproved)
	f.put(docs, a, apiv1.ShareReadWrite, "/srv/docs", 0)
	f.put(docs, b, apiv1.ShareReadWrite, "/srv/docs", 0)
	f.put(media, a, apiv1.ShareReadWrite, "/srv/media", 0)
	f.reports[a.ID] = map[string]apiv1.ShareReport{
		docs.ID:  {ShareID: docs.ID, State: apiv1.MemberActive, ConflictCount: 2, Pending: 5},
		media.ID: {ShareID: media.ID, State: apiv1.MemberActive, Pending: 3},
	}
	f.reports[b.ID] = map[string]apiv1.ShareReport{docs.ID: {ShareID: docs.ID, State: apiv1.MemberActive, ConflictCount: 1, Pending: 1}}

	// Without telemetry: conflicts only, no stalled or rate figures.
	p := f.svc.SharePage(f.ctx, []apiv1.Share{docs, media}, "")
	if p.Conflicts == nil || *p.Conflicts != 3 || *p.SharesWithConflicts != 1 || p.StalledTransfers != nil ||
		p.Stats[docs.ID].Conflicts != 3 || p.Stats[docs.ID].StalledMembers != nil || p.Stats[docs.ID].TransferBps != nil {
		t.Fatalf("page without telemetry: %+v", p)
	}

	now := time.Now()
	moved := map[string]time.Time{
		a.ID + docs.ID:  now.Add(-10 * time.Minute), // stalled
		b.ID + docs.ID:  now.Add(-time.Minute),      // moving
		a.ID + media.ID: now.Add(-time.Hour),        // stalled
	}
	f.svc.opts.MovedAt = func(node, share string) (time.Time, bool) { t, ok := moved[node+share]; return t, ok }
	f.svc.opts.TransferRate = func(id string) (float64, bool) { return 42, id == docs.ID }
	p = f.svc.SharePage(f.ctx, []apiv1.Share{docs, media}, "")
	if p.StalledTransfers == nil || *p.StalledTransfers != 2 {
		t.Fatalf("stalled transfers = %v", p.StalledTransfers)
	}
	if s := p.Stats[docs.ID]; s.StalledMembers == nil || *s.StalledMembers != 1 || s.TransferBps == nil || *s.TransferBps != 42 {
		t.Fatalf("docs stat %+v", s)
	}
	if s := p.Stats[media.ID]; s.StalledMembers == nil || *s.StalledMembers != 1 || s.TransferBps != nil {
		t.Fatalf("media stat %+v", s)
	}
	// Nothing pending: never stalled.
	f.reports[a.ID] = map[string]apiv1.ShareReport{media.ID: {ShareID: media.ID, State: apiv1.MemberActive}}
	if p = f.svc.SharePage(f.ctx, []apiv1.Share{media}, ""); *p.Stats[media.ID].StalledMembers != 0 {
		t.Fatalf("idle member counted as stalled: %+v", p.Stats[media.ID])
	}
}
