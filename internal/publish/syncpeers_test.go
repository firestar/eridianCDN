package publish

import (
	"testing"

	apiv1 "eridian/api/v1"
)

func syncService() apiv1.Service {
	req := apiv1.ServiceRequest{Schema: apiv1.SchemaServiceRequest, Name: "media", Domains: []string{"media.example.com"},
		Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP},
		Origin: apiv1.ServiceOrigin{Kind: apiv1.OriginProxy, Endpoints: []apiv1.OriginEndpoint{
			{Name: "o", Kind: apiv1.EndpointUpstream, URL: "https://origin.example.com"}}},
		Targets: apiv1.ServiceTargets{GroupIDs: []string{id(apiv1.PrefixGroup, 4)}},
		Cache:   &apiv1.CachePolicy{DefaultTTLSeconds: 60, Sync: &apiv1.CacheSync{Mode: apiv1.CacheSyncPush}}}
	return req.Service(id(apiv1.PrefixService, 4), 1)
}

func syncNode(n int, site string, roles ...apiv1.Role) apiv1.NodeIdentity {
	return apiv1.NodeIdentity{ID: id(apiv1.PrefixNode, n), Name: "n" + string(rune('0'+n)), SiteID: site, GroupIDs: []string{id(apiv1.PrefixGroup, 4)},
		Membership: apiv1.MembershipApproved, Roles: roles, PeerAddress: "10.0.0." + string(rune('0'+n)) + ":7401"}
}

// TestCacheSyncPeerSets: only agent-role edges the service is delivered
// to sync; each gets one peer per other site first, never itself.
func TestCacheSyncPeerSets(t *testing.T) {
	s := syncService()
	siteA, siteB, siteC := id(apiv1.PrefixSite, 1), id(apiv1.PrefixSite, 2), id(apiv1.PrefixSite, 3)
	nodes := []apiv1.NodeIdentity{
		syncNode(1, siteA, apiv1.RoleAgent, apiv1.RoleEdge), syncNode(2, siteA, apiv1.RoleAgent, apiv1.RoleEdge),
		syncNode(3, siteB, apiv1.RoleAgent, apiv1.RoleEdge), syncNode(4, siteB, apiv1.RoleAgent, apiv1.RoleEdge),
		syncNode(5, siteC, apiv1.RoleAgent, apiv1.RoleEdge),
		syncNode(6, siteC, apiv1.RoleEdge),  // no peer listener
		syncNode(7, siteC, apiv1.RoleAgent), // not an edge
	}
	cands := CacheSyncCandidates([]apiv1.Service{s}, nodes, nil)[s.ID]
	if len(cands) != 5 {
		t.Fatalf("candidates %d, want 5", len(cands))
	}
	peers := CacheSyncPeers(nodes[0], cands)
	if len(peers) != 4 {
		t.Fatalf("peers %+v", peers)
	}
	// Sites B and C first, then the rest (incl. its own site).
	if peers[0].SiteID == siteA || peers[1].SiteID == siteA || peers[0].SiteID == peers[1].SiteID {
		t.Fatalf("other sites not first: %+v", peers)
	}
	for _, p := range peers {
		if p.NodeID == nodes[0].ID || p.Address == "" || p.Name == "" {
			t.Fatalf("bad peer %+v", p)
		}
	}
	// Delivered services get them only with sync on and an agent role.
	svcs := []apiv1.NodeService{ToNodeService(s)}
	DecorateCacheSync(svcs, nodes[0], map[string][]apiv1.NodeIdentity{s.ID: cands})
	if len(svcs[0].CacheSyncPeers) != 4 {
		t.Fatalf("decorated %+v", svcs[0].CacheSyncPeers)
	}
	svcs = []apiv1.NodeService{ToNodeService(s)}
	DecorateCacheSync(svcs, nodes[5], map[string][]apiv1.NodeIdentity{s.ID: cands})
	if svcs[0].CacheSyncPeers != nil {
		t.Fatal("edge without a peer listener got peers")
	}
	// Previews warn about edges without the agent role.
	w := CacheSyncWarnings(s, nodes)
	if len(w) != 1 || w[0].Severity != apiv1.SeverityWarning || w[0].Details["node_id"] != nodes[5].ID {
		t.Fatalf("warnings %+v", w)
	}
	if w := CacheSyncWarnings(s, nodes[5:6]); len(w) != 2 {
		t.Fatalf("lone edge warnings %+v", w)
	}
	s.Cache.Sync.Mode = apiv1.CacheSyncOff
	if len(CacheSyncCandidates([]apiv1.Service{s}, nodes, nil)) != 0 || CacheSyncWarnings(s, nodes) != nil {
		t.Fatal("sync off still syncs")
	}
}
