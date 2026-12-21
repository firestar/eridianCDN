package publish

import (
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// TestCacheSharePlan: the controller refuses a missing share, delivers each
// member edge its folder (write only when the role sends) and previews
// warn about edges that cannot take part.
func TestCacheSharePlan(t *testing.T) {
	f := newRolloutFixture(t, 3)
	share := vid(apiv1.PrefixShare, 1)
	edgeOnly := vid(apiv1.PrefixNode, 4)
	f.put(apiv1.ResourceNode, edgeOnly, apiv1.NodeIdentity{Schema: apiv1.SchemaNode, ID: edgeOnly, Name: "edgeonly",
		Roles: []apiv1.Role{apiv1.RoleEdge}, SiteID: vid(apiv1.PrefixSite, 1), Membership: apiv1.MembershipApproved,
		Delivery: apiv1.DeliveryActive, Platform: apiv1.Platform{OS: "linux", Arch: "amd64"}})
	req := proxyRequest("media", []string{"media.example.test"}, append(append([]string{}, f.nodes...), edgeOnly))
	req.Cache = &apiv1.CachePolicy{DefaultTTLSeconds: 60, Share: &apiv1.CacheShare{ShareID: share}}
	sv := req.Service(vid(apiv1.PrefixService, 1), 1)
	if err := sv.Validate(); err != nil {
		t.Fatal(err)
	}
	view := func(fn func(r *store.ReadTx) error) {
		t.Helper()
		if err := f.st.View(f.ctx, fn); err != nil {
			t.Fatal(err)
		}
	}
	view(func(r *store.ReadTx) error {
		if err := checkRefs(r, &sv); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition || err.(*apiv1.Error).Field != "cache.share.share_id" {
			t.Fatalf("missing share: %v", err)
		}
		return nil
	})
	f.put(apiv1.ResourceShare, share, map[string]any{"id": share, "name": "cache"})
	member := func(node string, role apiv1.ShareRole) {
		f.put(apiv1.ResourceShareMember, apiv1.ShareMemberID(node, share), apiv1.ShareMember{Schema: apiv1.SchemaShareMember,
			ShareID: share, NodeID: node, Role: role, Path: "/srv/cache", OS: "linux"})
	}
	member(f.nodes[0], apiv1.ShareReadWrite)
	member(f.nodes[1], apiv1.ShareReceiveOnly)
	member(edgeOnly, apiv1.ShareReadWrite)
	view(func(r *store.ReadTx) error {
		if err := checkRefs(r, &sv); err != nil {
			t.Fatal(err)
		}
		nodes, err := readNodes(r)
		if err != nil {
			return err
		}
		w, err := cacheShareWarnings(r, sv, nodes)
		if err != nil {
			return err
		}
		got := map[string]string{}
		for _, p := range w {
			got[p.Details["node_id"]] = p.Message
			if p.Severity != apiv1.SeverityWarning || p.Field != "cache.share" {
				t.Errorf("problem %+v", p)
			}
		}
		if len(got) != 3 || !strings.Contains(got[f.nodes[1]], "receives") || !strings.Contains(got[f.nodes[2]], "not a member") ||
			!strings.Contains(got[edgeOnly], "agent role") {
			t.Fatalf("warnings %v", got)
		}
		return nil
	})

	// Snapshot decoration from the node's memberships.
	ns := ToNodeService(sv)
	for _, c := range []struct {
		shares []apiv1.NodeShare
		want   *apiv1.NodeCacheShare
	}{
		{[]apiv1.NodeShare{{ShareID: share, Role: apiv1.ShareReadWrite, Path: "/srv/cache"}}, &apiv1.NodeCacheShare{ShareID: share, Path: "/srv/cache", Write: true}},
		{[]apiv1.NodeShare{{ShareID: share, Role: apiv1.ShareReceiveOnly, Path: "/srv/cache"}}, &apiv1.NodeCacheShare{ShareID: share, Path: "/srv/cache"}},
		{[]apiv1.NodeShare{{ShareID: vid(apiv1.PrefixShare, 2), Role: apiv1.ShareReadWrite, Path: "/srv/other"}}, nil},
		{nil, nil},
	} {
		svcs := []apiv1.NodeService{ns}
		DecorateCacheShare(svcs, c.shares)
		if g := svcs[0].CacheShare; (g == nil) != (c.want == nil) || (g != nil && *g != *c.want) {
			t.Errorf("shares %+v: got %+v, want %+v", c.shares, g, c.want)
		}
	}
	// Without cache.share nothing is delivered.
	plain := ns
	pol := *plain.Cache
	pol.Share = nil
	plain.Cache = &pol
	svcs := []apiv1.NodeService{plain}
	DecorateCacheShare(svcs, []apiv1.NodeShare{{ShareID: share, Role: apiv1.ShareReadWrite, Path: "/srv/cache"}})
	if svcs[0].CacheShare != nil {
		t.Fatal("decorated without cache.share")
	}
}
