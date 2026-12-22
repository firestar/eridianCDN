package shares

import (
	"encoding/json"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// liveReports adds LostReason to fakeReports (control.Service has both).
type liveReports struct {
	fakeReports
	lost map[string]string // node -> reason
}

func (l liveReports) LostReason(node, _ string) string { return l.lost[node] }

func (f *fixture) site(name string) apiv1.Site {
	f.t.Helper()
	s := apiv1.Site{Schema: apiv1.SchemaSite, ID: apiv1.NewID(apiv1.PrefixSite), Name: name, Revision: 1}
	b, _ := json.Marshal(s)
	if err := f.st.Update(f.ctx, func(tx *store.Tx) error {
		_, err := tx.Create(apiv1.ResourceSite, s.ID, b, store.Change{Actor: f.actor, Summary: "test site"})
		return err
	}); err != nil {
		f.t.Fatal(err)
	}
	return s
}

// sited stores an approved linux node in site.
func (f *fixture) sited(name, site string, m apiv1.MembershipState) apiv1.NodeIdentity {
	f.t.Helper()
	n := f.node(name, "linux", m)
	err := f.st.Update(f.ctx, func(tx *store.Tx) error {
		n.SiteID, n.Revision = site, 2
		b, _ := json.Marshal(n)
		_, err := tx.Update(apiv1.ResourceNode, n.ID, 1, b, store.Change{Actor: f.actor, Summary: "assign"})
		return err
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return n
}

func TestPlacementPolicyAndStatus(t *testing.T) {
	f := newFixture(t)
	live := liveReports{fakeReports: f.reports, lost: map[string]string{}}
	f.svc = New(f.svc.src, Options{Reports: live})
	sfo, nyc := f.site("sfo"), f.site("nyc")

	// A placement naming a site that does not exist is refused.
	pol := apiv1.DefaultSharePolicy()
	pol.Placement = &apiv1.SharePlacement{Copies: 2, SiteIDs: []string{apiv1.NewID(apiv1.PrefixSite)}}
	_, err := f.svc.CreateShare(f.ctx, f.actor, apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: "web", Policy: &pol})
	wantCode(t, err, apiv1.CodeFailedPrecondition)
	if e := err.(*apiv1.Error); e.Field != "policy.placement.site_ids[0]" {
		t.Fatalf("field %q", e.Field)
	}
	pol.Placement.Copies = 99
	_, err = f.svc.CreateShare(f.ctx, f.actor, apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: "web", Policy: &pol})
	wantCode(t, err, apiv1.CodeInvalidArgument)

	sh := f.share("web")
	pol.Placement = &apiv1.SharePlacement{Copies: 2, SiteIDs: []string{sfo.ID}}
	sh, err = f.svc.UpdateShare(f.ctx, f.actor, sh.ID, sh.Revision, apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: "web", Policy: &pol})
	if err != nil || sh.Policy.Placement.Copies != 2 {
		t.Fatalf("update: %v %+v", err, sh.Policy)
	}

	a := f.sited("sfo-a", sfo.ID, apiv1.MembershipApproved)
	b := f.sited("sfo-b", sfo.ID, apiv1.MembershipApproved)
	c := f.sited("sfo-c", sfo.ID, apiv1.MembershipApproved)
	n := f.sited("nyc-a", nyc.ID, apiv1.MembershipApproved)
	p := f.sited("sfo-pending", sfo.ID, apiv1.MembershipPending)
	for _, x := range []struct {
		n    apiv1.NodeIdentity
		role apiv1.ShareRole
	}{{a, apiv1.ShareReadWrite}, {b, apiv1.ShareReceiveOnly}, {c, apiv1.ShareReceiveOnly}, {n, apiv1.ShareReceiveOnly}, {p, apiv1.ShareReceiveOnly}} {
		if _, err := f.put(sh, x.n, x.role, "/srv/web", 0); err != nil {
			t.Fatal(err)
		}
	}
	f.reports[a.ID] = map[string]apiv1.ShareReport{sh.ID: {ShareID: sh.ID, MemberRevision: 1, State: apiv1.MemberActive, Files: 10, Bytes: 9000, FreeBytes: 1 << 40}}
	f.reports[b.ID] = map[string]apiv1.ShareReport{sh.ID: {ShareID: sh.ID, MemberRevision: 1, State: apiv1.MemberActive, Bytes: 1000, FreeBytes: 100, Pending: 4}}
	live.lost[c.ID] = apiv1.LostOffline

	st, err := f.svc.Placement(f.ctx, sh.ID, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Validate(); err != nil {
		t.Fatal(err)
	}
	if st.Mode != apiv1.PlacementHashed || st.LogicalBytes != 9000 || len(st.Zones) != 2 {
		t.Fatalf("status %+v", st)
	}
	var z, other apiv1.PlacementZone
	for _, x := range st.Zones {
		if x.SiteID == sfo.ID {
			z = x
		} else {
			other = x
		}
	}
	// Pending node excluded; c offline: 2 available of 3 eligible.
	if z.SiteName != "sfo" || z.Members != 3 || z.Eligible != 3 || z.Available != 2 || z.Lost != 1 || z.EffectiveCopies != 2 || z.Insufficient {
		t.Fatalf("sfo zone %+v", z)
	}
	if other.Eligible != 0 || other.Copies != 0 || other.Insufficient || other.Nodes[0].Eligible {
		t.Fatalf("filtered zone %+v", other)
	}
	byID := map[string]apiv1.PlacementNode{}
	for _, x := range z.Nodes {
		byID[x.NodeID] = x
	}
	if x := byID[b.ID]; x.ExpectedBytes != 9000 || !x.OverCapacity || x.Pending != 4 || x.ReportedAt == nil {
		t.Fatalf("b %+v", x)
	}
	if x := byID[c.ID]; !x.Lost || x.LostReason != apiv1.LostOffline || x.ExpectedBytes != 0 || x.State != apiv1.MemberPending {
		t.Fatalf("c %+v", x)
	}
	if !st.UnderReplicated || st.OverCapacityNodes != 1 || st.Pending != 4 {
		t.Fatalf("summary %+v", st)
	}

	// Dry run: 3 copies are insufficient with c lost; the share is
	// unchanged.
	plan, err := f.svc.Placement(f.ctx, sh.ID, &apiv1.SharePlacement{Copies: 3}, true)
	if err != nil {
		t.Fatal(err)
	}
	if plan.InsufficientZones != 2 || plan.Placement.Copies != 3 {
		t.Fatalf("plan %+v", plan)
	}
	_, err = f.svc.Placement(f.ctx, sh.ID, &apiv1.SharePlacement{Copies: 1, GroupIDs: []string{apiv1.NewID(apiv1.PrefixGroup)}}, true)
	wantCode(t, err, apiv1.CodeFailedPrecondition)
	if got, _ := f.svc.GetShare(f.ctx, sh.ID); got.Policy.Placement.Copies != 2 || got.Revision != sh.Revision {
		t.Fatalf("dry run changed the share: %+v", got)
	}
	// Full replication plan: priced over the three available receivers (c
	// is lost), so it stores exactly the full figure.
	full, err := f.svc.Placement(f.ctx, sh.ID, nil, true)
	if err != nil || full.Mode != apiv1.PlacementFull || full.FullBytes != 9000*3 || full.PlannedBytes != full.FullBytes {
		t.Fatalf("full plan %v %+v", err, full)
	}

	// PG6 what-if: two hypothetical NYC servers join a filter that
	// includes NYC; nothing changes.
	req := apiv1.PlacementWhatIfRequest{Placement: &apiv1.SharePlacement{Copies: 2, SiteIDs: []string{sfo.ID, nyc.ID}},
		ExtraServers: []apiv1.PlacementExtraServers{{SiteID: nyc.ID, Count: 2}}, CompareCopies: []int{0, 1, 2, 3}}
	w, err := f.svc.PlacementWhatIf(f.ctx, sh.ID, req)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Validate(); err != nil || w.HypotheticalServers != 2 || len(w.Scenarios) != 4 {
		t.Fatalf("what-if %v %+v", err, w)
	}
	var wn apiv1.PlacementZone
	for _, x := range w.Plan.Zones {
		if x.SiteID == nyc.ID {
			wn = x
		}
	}
	// nyc-a plus two hypothetical: 3 available, 2 copies.
	if wn.Members != 3 || wn.Available != 3 || wn.EffectiveCopies != 2 || wn.Insufficient || w.Plan.FullBytes != 9000*5 {
		t.Fatalf("nyc what-if %+v full %d", wn, w.Plan.FullBytes)
	}
	// Same plan as the plan endpoint when no servers are added.
	req.ExtraServers = nil
	w, _ = f.svc.PlacementWhatIf(f.ctx, sh.ID, req)
	plan, _ = f.svc.Placement(f.ctx, sh.ID, req.Placement, true)
	if w.Plan.PlannedBytes != plan.PlannedBytes || w.Plan.FullBytes != plan.FullBytes || w.Plan.InsufficientZones != plan.InsufficientZones {
		t.Fatalf("what-if %+v vs plan %+v", w.Plan, plan)
	}
	_, err = f.svc.PlacementWhatIf(f.ctx, sh.ID, apiv1.PlacementWhatIfRequest{ExtraServers: []apiv1.PlacementExtraServers{{SiteID: apiv1.NewID(apiv1.PrefixSite), Count: 1}}})
	wantCode(t, err, apiv1.CodeFailedPrecondition)
	if e := err.(*apiv1.Error); e.Field != "extra_servers[0].site_id" {
		t.Fatalf("field %q", e.Field)
	}
	_, err = f.svc.PlacementWhatIf(f.ctx, sh.ID, apiv1.PlacementWhatIfRequest{ExtraServers: []apiv1.PlacementExtraServers{{SiteID: sfo.ID, Count: 1, GroupIDs: []string{apiv1.NewID(apiv1.PrefixGroup)}}}})
	wantCode(t, err, apiv1.CodeFailedPrecondition)
	_, err = f.svc.PlacementWhatIf(f.ctx, sh.ID, apiv1.PlacementWhatIfRequest{CompareCopies: []int{99}})
	wantCode(t, err, apiv1.CodeInvalidArgument)
	if got, _ := f.svc.GetShare(f.ctx, sh.ID); got.Policy.Placement.Copies != 2 || got.Revision != sh.Revision {
		t.Fatalf("what-if changed the share: %+v", got)
	}
}

// reachReports adds node reachability to fakeReports (card PD3).
type reachReports struct {
	fakeReports
	ends map[string]apiv1.LinkEndpoint
}

func (r reachReports) LinkEndpoint(id string) (apiv1.LinkEndpoint, bool) {
	e, ok := r.ends[id]
	return e, ok
}

// TestPlacementLinkWarnings: a sender and a receiver that cannot dial
// each other in either direction are warned about in placement and
// what-if; reversible pairs are not.
func TestPlacementLinkWarnings(t *testing.T) {
	f := newFixture(t)
	rr := reachReports{fakeReports: f.reports, ends: map[string]apiv1.LinkEndpoint{}}
	f.svc = New(f.svc.src, Options{Reports: rr})
	site := f.site("lan")
	sh := f.share("web")
	lan := f.sited("lan-src", site.ID, apiv1.MembershipApproved)
	cloud := f.sited("cloud-recv", site.ID, apiv1.MembershipApproved)
	dark := f.sited("cloud-no-listener", site.ID, apiv1.MembershipApproved)
	for _, x := range []struct {
		n    apiv1.NodeIdentity
		role apiv1.ShareRole
	}{{lan, apiv1.ShareSendOnly}, {cloud, apiv1.ShareReceiveOnly}, {dark, apiv1.ShareReceiveOnly}} {
		if _, err := f.put(sh, x.n, x.role, "/srv/web", 0); err != nil {
			t.Fatal(err)
		}
	}
	rr.ends[lan.ID] = apiv1.LinkEndpoint{NodeID: lan.ID, OnLAN: true, LAN: "10.0.0.1:7401"}
	rr.ends[cloud.ID] = apiv1.LinkEndpoint{NodeID: cloud.ID, Public: "203.0.113.1:7401"}
	rr.ends[dark.ID] = apiv1.LinkEndpoint{NodeID: dark.ID}
	st, err := f.svc.Placement(f.ctx, sh.ID, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if st.LinkWarningsTotal != 1 || len(st.LinkWarnings) != 1 {
		t.Fatalf("warnings %+v", st.LinkWarnings)
	}
	w := st.LinkWarnings[0]
	if w.FromNodeID != lan.ID || w.ToNodeID != dark.ID || w.Reason == "" || w.ToName != "cloud-no-listener" {
		t.Errorf("warning %+v", w)
	}
	wi, err := f.svc.PlacementWhatIf(f.ctx, sh.ID, apiv1.PlacementWhatIfRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if wi.Plan.LinkWarningsTotal != 1 {
		t.Errorf("what-if warnings %+v", wi.Plan.LinkWarnings)
	}
}
