package publish

import (
	"testing"

	apiv1 "eridian/api/v1"
)

func TestResolveUnionMinusExclusions(t *testing.T) {
	site, grp, other := id(apiv1.PrefixSite, 1), id(apiv1.PrefixGroup, 1), id(apiv1.PrefixSite, 2)
	share := id(apiv1.PrefixShare, 1)
	edge := []apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge}
	node := func(n int, mod func(*apiv1.NodeIdentity)) apiv1.NodeIdentity {
		x := apiv1.NodeIdentity{ID: id(apiv1.PrefixNode, n), Name: "n", Roles: edge, Membership: apiv1.MembershipApproved,
			Delivery: apiv1.DeliveryActive}
		if mod != nil {
			mod(&x)
		}
		return x
	}
	nodes := []apiv1.NodeIdentity{
		node(9, func(n *apiv1.NodeIdentity) { n.SiteID = site }),            // serving (site)
		node(1, func(n *apiv1.NodeIdentity) { n.GroupIDs = []string{grp} }), // serving (group)
		node(2, nil), // serving (node id)
		node(3, func(n *apiv1.NodeIdentity) { n.SiteID = site }),                                          // excluded
		node(4, func(n *apiv1.NodeIdentity) { n.SiteID = other }),                                         // not selected
		node(5, func(n *apiv1.NodeIdentity) { n.SiteID = site; n.Roles = []apiv1.Role{apiv1.RoleAgent} }), // not edge
		node(6, func(n *apiv1.NodeIdentity) { n.SiteID = site; n.Delivery = apiv1.DeliveryHeld }),         // held
		node(7, func(n *apiv1.NodeIdentity) { n.SiteID = site; n.Delivery = apiv1.DeliveryDraining }),     // draining
		node(8, func(n *apiv1.NodeIdentity) {
			n.SiteID = site
			n.Membership = apiv1.MembershipPending
			n.Delivery = apiv1.DeliveryHeld
		}),
	}
	extra := node(0, func(n *apiv1.NodeIdentity) { n.SiteID = site; n.Maintenance = true })
	nodes = append(nodes, extra)
	svc := apiv1.Service{ID: id(apiv1.PrefixService, 1), Revision: 4, Origin: apiv1.ServiceOrigin{ShareID: share},
		Targets: apiv1.ServiceTargets{SiteIDs: []string{site}, GroupIDs: []string{grp}, NodeIDs: []string{id(apiv1.PrefixNode, 2)},
			ExcludeNodeIDs: []string{id(apiv1.PrefixNode, 3), id(apiv1.PrefixNode, 4)}}}
	members := map[string]apiv1.ShareMember{}
	for _, n := range nodes {
		members[n.ID] = apiv1.ShareMember{Path: "/srv/" + n.ID}
	}
	// node 2 has no folder report yet; node 1 has no membership at all.
	folder := func(nodeID, shareID string) (apiv1.MemberState, bool) {
		if shareID != share {
			t.Fatalf("folder for %s", shareID)
		}
		switch nodeID {
		case id(apiv1.PrefixNode, 2):
			return "", false
		}
		return apiv1.MemberActive, true
	}
	delete(members, id(apiv1.PrefixNode, 1)) // group member without a membership
	res := (*EdgePolicy)(nil).Resolve(svc, nodes, members, folder)
	want := map[string]apiv1.TargetState{
		id(apiv1.PrefixNode, 0): apiv1.TargetMaintenance,
		id(apiv1.PrefixNode, 1): apiv1.TargetNoMember,
		id(apiv1.PrefixNode, 2): apiv1.TargetFolderUnavailable,
		id(apiv1.PrefixNode, 3): apiv1.TargetExcluded,
		id(apiv1.PrefixNode, 5): apiv1.TargetNotEdge,
		id(apiv1.PrefixNode, 6): apiv1.TargetHeld,
		id(apiv1.PrefixNode, 7): apiv1.TargetDraining,
		id(apiv1.PrefixNode, 8): apiv1.TargetNotApproved,
		id(apiv1.PrefixNode, 9): apiv1.TargetServing,
	}
	if len(res.Targets) != len(want) || res.Serving != 1 || res.Revision != 4 {
		t.Fatalf("resolution: %+v", res)
	}
	for i, tg := range res.Targets {
		if i > 0 && res.Targets[i-1].NodeID >= tg.NodeID {
			t.Fatal("not in node ID order")
		}
		if want[tg.NodeID] != tg.State {
			t.Errorf("%s: %s, want %s", tg.NodeID, tg.State, want[tg.NodeID])
		}
		delivered := tg.State != apiv1.TargetExcluded && tg.State != apiv1.TargetNotEdge && tg.State != apiv1.TargetNotApproved &&
			tg.State != apiv1.TargetNoMember
		if tg.Delivered != delivered {
			t.Errorf("%s delivered=%v", tg.NodeID, tg.Delivered)
		}
	}

	// Snapshot delivery follows the same rules: held/draining still get
	// the binding, excluded/non-edge/unapproved/non-members never do.
	shares := []apiv1.NodeShare{{ShareID: share}}
	for _, n := range nodes {
		got := len(NodeServices([]apiv1.Service{svc}, n, shares)) == 1
		w := want[n.ID]
		exp := w != "" && w != apiv1.TargetExcluded && w != apiv1.TargetNotEdge && w != apiv1.TargetNotApproved
		if got != exp {
			t.Errorf("%s (%s): delivered=%v", n.ID, w, got)
		}
		if len(NodeServices([]apiv1.Service{svc}, n, nil)) != 0 {
			t.Errorf("%s: delivered without membership", n.ID)
		}
	}
}

// TestLiveSkipsDecommissioned: a retired server keeps its site, but the
// service view must not count it as an edge that is not serving (the
// console showed "3/7 ready, Partly serving" after a server swap). The
// node's own placement view (Resolve over all nodes) still lists it.
func TestLiveSkipsDecommissioned(t *testing.T) {
	site := id(apiv1.PrefixSite, 1)
	edge := []apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge}
	nodes := []apiv1.NodeIdentity{
		{ID: id(apiv1.PrefixNode, 1), SiteID: site, Roles: edge, Membership: apiv1.MembershipApproved, Delivery: apiv1.DeliveryActive},
		{ID: id(apiv1.PrefixNode, 2), SiteID: site, Roles: edge, Membership: apiv1.MembershipDecommissioned, Delivery: apiv1.DeliveryHeld},
		{ID: id(apiv1.PrefixNode, 3), SiteID: site, Roles: edge, Membership: apiv1.MembershipPending, Delivery: apiv1.DeliveryHeld},
	}
	svc := apiv1.Service{ID: id(apiv1.PrefixService, 1), Origin: apiv1.ServiceOrigin{Kind: apiv1.OriginProxy},
		Targets: apiv1.ServiceTargets{SiteIDs: []string{site}, NodeIDs: []string{id(apiv1.PrefixNode, 2)}}}
	res := (*EdgePolicy)(nil).Resolve(svc, Live(nodes), nil, nil)
	if len(res.Targets) != 2 || res.Serving != 1 || res.Targets[0].NodeID != id(apiv1.PrefixNode, 1) ||
		res.Targets[1].State != apiv1.TargetNotApproved {
		t.Fatalf("resolution: %+v", res)
	}
	if all := (*EdgePolicy)(nil).Resolve(svc, nodes, nil, nil); len(all.Targets) != 3 {
		t.Fatalf("full resolution dropped the retired node: %+v", all)
	}
	if len(nodes) != 3 {
		t.Fatal("Live changed its input")
	}
}
