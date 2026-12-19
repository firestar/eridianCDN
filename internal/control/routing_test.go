package control

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/auth"
	"meridian/internal/routing"
	"meridian/internal/store"
)

// TestZoneRouteDelivery (card 13): a zone route reaches its lookup's
// snapshot with the service binding and the route's edges (site first,
// then the fallback site), and each edge learns its own host name under
// the edge domain and the lookups allowed to read it. An edge whose host
// would equal the zone hostname is left out (no redirect loop); nodes
// outside both sites, held edges' state and unapproved lookups are
// handled. Route writes are validated against the store.
func TestZoneRouteDelivery(t *testing.T) {
	f := newFixture(t)
	ctx := f.ctx
	sfo, lax, nyc := apiv1.NewID(apiv1.PrefixSite), apiv1.NewID(apiv1.PrefixSite), apiv1.NewID(apiv1.PrefixSite)
	share, svcID := apiv1.NewID(apiv1.PrefixShare), apiv1.NewID(apiv1.PrefixService)
	mk := func(name, site string, delivery apiv1.DeliveryState, roles ...apiv1.Role) apiv1.NodeIdentity {
		return apiv1.NodeIdentity{Schema: apiv1.SchemaNode, ID: apiv1.NewID(apiv1.PrefixNode), Name: name,
			Hostname: name + ".internal", Fingerprint: "sha256:" + strings.Repeat("ab", 32),
			Platform: apiv1.Platform{OS: "linux", Arch: "amd64"}, Roles: roles, SiteID: site,
			Membership: apiv1.MembershipApproved, Delivery: delivery, Version: "test", EnrolledAt: time.Now().UTC(),
			PeerAddress: "10.0.0.1:7401"}
	}
	e1 := mk("sfo-edge-01", sfo, apiv1.DeliveryActive, apiv1.RoleAgent, apiv1.RoleEdge)
	e2 := mk("SFO-Edge-02", sfo, apiv1.DeliveryHeld, apiv1.RoleAgent, apiv1.RoleEdge)
	loop := mk("sfo", sfo, apiv1.DeliveryActive, apiv1.RoleAgent, apiv1.RoleEdge) // sfo.cdn.mysite.com = zone host
	fb := mk("lax-edge-01", lax, apiv1.DeliveryActive, apiv1.RoleAgent, apiv1.RoleEdge)
	far := mk("nyc-edge-01", nyc, apiv1.DeliveryActive, apiv1.RoleAgent, apiv1.RoleEdge)
	lk := mk("sfo-lookup-01", sfo, apiv1.DeliveryHeld, apiv1.RoleLookup)
	lk2 := mk("sfo-lookup-02", sfo, apiv1.DeliveryHeld, apiv1.RoleLookup)
	lk2.Membership = apiv1.MembershipPending
	notLookup := mk("sfo-agent-09", sfo, apiv1.DeliveryHeld, apiv1.RoleAgent)
	edges := []apiv1.NodeIdentity{e1, e2, loop, fb, far}
	err := f.st.Update(ctx, func(tx *store.Tx) error {
		put := func(kind apiv1.ResourceKind, id string, v any) error {
			b, _ := json.Marshal(v)
			_, err := tx.Create(kind, id, b, store.Change{Actor: f.owner})
			return err
		}
		for _, s := range []struct{ id, name string }{{sfo, "sfo"}, {lax, "lax"}, {nyc, "nyc"}} {
			if err := put(apiv1.ResourceSite, s.id, apiv1.Site{Schema: apiv1.SchemaSite, ID: s.id, Name: s.name}); err != nil {
				return err
			}
		}
		for _, n := range append(slices.Clone(edges), lk, lk2, notLookup) {
			if err := put(apiv1.ResourceNode, n.ID, n); err != nil {
				return err
			}
		}
		if err := put(apiv1.ResourceShare, share, apiv1.Share{Schema: apiv1.SchemaShare, ID: share, Name: "test",
			Policy: func() apiv1.SharePolicy { p := apiv1.DefaultSharePolicy(); p.Exclusions = []string{"*.tmp"}; return p }()}); err != nil {
			return err
		}
		for _, n := range edges {
			m := apiv1.ShareMember{Schema: apiv1.SchemaShareMember, ShareID: share, NodeID: n.ID, Role: apiv1.ShareReadWrite, Path: "/srv/test", OS: "linux"}
			if err := put(apiv1.ResourceShareMember, apiv1.ShareMemberID(n.ID, share), m); err != nil {
				return err
			}
		}
		return put(apiv1.ResourceService, svcID, apiv1.Service{Schema: apiv1.SchemaService, ID: svcID, Name: "sfo-test",
			Domains: []string{"sfo.cdn.mysite.com"}, PathPrefix: "/share/test/", Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP},
			Origin: apiv1.ServiceOrigin{ShareID: share}, Targets: apiv1.ServiceTargets{SiteIDs: []string{sfo, lax, nyc}},
			PolicyTTLSeconds: 3600, Revision: 1})
	})
	if err != nil {
		t.Fatal(err)
	}
	zr := routing.New(auth.Static(f.st), routing.Options{Changed: f.svc.Notify})
	req := apiv1.ZoneRouteRequest{Schema: apiv1.SchemaZoneRouteRequest, ServiceID: svcID, SiteID: sfo,
		Hostname: "SFO.cdn.mysite.com.", EdgeDomain: "cdn.mysite.com", LookupNodeIDs: []string{lk.ID, lk2.ID},
		Strategy: apiv1.StrategyConsistentHash, FallbackSiteID: lax}

	bad := req
	bad.LookupNodeIDs = []string{notLookup.ID}
	if _, err := zr.CreateRoute(ctx, f.owner, bad); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("non-lookup node accepted: %v", err)
	}
	bad = req
	bad.FallbackSiteID = sfo
	if _, err := zr.CreateRoute(ctx, f.owner, bad); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("fallback = own site accepted: %v", err)
	}
	z, err := zr.CreateRoute(ctx, f.owner, req)
	if err != nil {
		t.Fatal(err)
	}
	if z.Hostname != "sfo.cdn.mysite.com" || z.Revision != 1 {
		t.Fatalf("route %+v", z)
	}
	if _, err := zr.CreateRoute(ctx, f.owner, req); apiv1.CodeOf(err) != apiv1.CodeAlreadyExists {
		t.Fatalf("second route for the same service and site: %v", err)
	}
	if err := f.svc.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}

	snap, ok := f.svc.Snapshot(lk.ID)
	if !ok || len(snap.Routes) != 1 {
		t.Fatalf("lookup snapshot routes: %+v", snap.Routes)
	}
	if err := snap.Validate(); err != nil {
		t.Fatalf("lookup snapshot invalid: %v", err)
	}
	r := snap.Routes[0]
	if r.Hostname != "sfo.cdn.mysite.com" || r.PathPrefix != "/share/test/" || r.ShareID != share || r.Strategy != apiv1.StrategyConsistentHash ||
		r.FallbackSiteID != lax || !slices.Equal(r.Exclusions, []string{"*.tmp"}) {
		t.Fatalf("route binding %+v", r)
	}
	var got []string
	for _, e := range r.Edges {
		got = append(got, e.Host+"/"+string(e.State))
	}
	// Local edges in node ID order, then the fallback; the "sfo" edge
	// (would loop) and the NYC edge are not listed.
	local := []string{"sfo-edge-01.cdn.mysite.com/serving", "sfo-edge-02.cdn.mysite.com/held"}
	if e1.ID > e2.ID {
		local[0], local[1] = local[1], local[0]
	}
	if want := append(local, "lax-edge-01.cdn.mysite.com/serving"); !slices.Equal(got, want) {
		t.Fatalf("route edges %v, want %v", got, want)
	}
	if s, _ := f.svc.Snapshot(lk2.ID); len(s.Routes) != 0 {
		t.Fatal("pending lookup received a route")
	}
	edgeSvc := func(id string) apiv1.NodeService {
		s, ok := f.svc.Snapshot(id)
		if !ok || len(s.Services) != 1 {
			t.Fatalf("edge %s services: %+v", id, s.Services)
		}
		if err := s.Validate(); err != nil {
			t.Fatalf("edge snapshot invalid: %v", err)
		}
		return s.Services[0]
	}
	if sv := edgeSvc(e1.ID); !slices.Equal(sv.EdgeHosts, []string{"sfo-edge-01.cdn.mysite.com"}) || !slices.Equal(sv.LookupNodeIDs, []string{lk.ID}) {
		t.Fatalf("edge 1 decoration %+v", sv)
	}
	if sv := edgeSvc(fb.ID); !slices.Equal(sv.EdgeHosts, []string{"lax-edge-01.cdn.mysite.com"}) {
		t.Fatalf("fallback edge decoration %+v", sv)
	}
	for _, id := range []string{loop.ID, far.ID} {
		if sv := edgeSvc(id); len(sv.EdgeHosts) != 0 || len(sv.LookupNodeIDs) != 0 {
			t.Fatalf("edge %s must not be routed to: %+v", id, sv)
		}
	}

	// Deleting the route withdraws it everywhere.
	if err := zr.DeleteRoute(ctx, f.owner, z.ID, z.Revision); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if s, _ := f.svc.Snapshot(lk.ID); len(s.Routes) != 0 {
		t.Fatal("route still delivered after delete")
	}
	if sv := edgeSvc(e1.ID); len(sv.EdgeHosts) != 0 {
		t.Fatal("edge host still delivered after delete")
	}
}
