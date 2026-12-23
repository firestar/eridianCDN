package control

import (
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/publish"
)

var updateGolden = flag.Bool("update-golden", false, "rewrite testdata/snapshots_v46.json (only from a build whose output is the reference)")

func gid(prefix string, n int) string {
	return prefix + "_" + strings.Repeat("0", 24) + string(rune('0'+n)) + "0"
}

// goldenState is a small cluster with every kind of service that existed
// before the edge features of contract v47: a share service, a cached proxy
// service with sync and purges, zone routes for both, TLS options.
func goldenState() clusterState {
	at := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	site := gid(apiv1.PrefixSite, 1)
	node := func(n int, name string, roles ...apiv1.Role) apiv1.NodeIdentity {
		return apiv1.NodeIdentity{Schema: apiv1.SchemaNode, ID: gid(apiv1.PrefixNode, n), Name: name, Hostname: name, SiteID: site, Roles: roles,
			Fingerprint: "sha256:" + strings.Repeat("a", 64), Version: "1.1.14", EnrolledAt: at,
			Membership: apiv1.MembershipApproved, Delivery: apiv1.DeliveryActive, Revision: 3,
			Platform: apiv1.Platform{OS: "linux", Arch: "amd64"}, PeerAddress: "192.0.2.1" + string(rune('0'+n)) + ":7443"}
	}
	edge1, edge2 := node(1, "sfo-edge-01", apiv1.RoleAgent, apiv1.RoleEdge), node(2, "sfo-edge-02", apiv1.RoleAgent, apiv1.RoleEdge)
	lookup := node(3, "sfo-lookup-01", apiv1.RoleAgent, apiv1.RoleLookup)
	share := gid(apiv1.PrefixShare, 1)
	files := apiv1.ServiceRequest{Schema: apiv1.SchemaServiceRequest, Name: "files", Domains: []string{"files.example.test"},
		Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP, apiv1.ListenerHTTPS}, Origin: apiv1.ServiceOrigin{ShareID: share, Path: "site"},
		Targets: apiv1.ServiceTargets{SiteIDs: []string{site}}, IndexDocument: "index.html", TLS: &apiv1.ServiceTLS{RedirectHTTP: true, HTTP2: true}}
	media := apiv1.ServiceRequest{Schema: apiv1.SchemaServiceRequest, Name: "media", Domains: []string{"media.example.test"}, PathPrefix: "/m/",
		Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP}, Targets: apiv1.ServiceTargets{SiteIDs: []string{site}},
		Origin: apiv1.ServiceOrigin{Kind: apiv1.OriginProxy, Endpoints: []apiv1.OriginEndpoint{{Name: "main", Kind: apiv1.EndpointUpstream, URL: "https://origin.example.test/base"}},
			HealthCheck: &apiv1.OriginHealthCheck{Path: "healthz"}},
		Cache: &apiv1.CachePolicy{DefaultTTLSeconds: 60, StaleIfErrorSeconds: 30, KeyHeaders: []string{"accept-language"}, Sync: &apiv1.CacheSync{Mode: apiv1.CacheSyncPush}}}
	filesSv, mediaSv := files.Service(gid(apiv1.PrefixService, 1), 4), media.Service(gid(apiv1.PrefixService, 2), 7)
	policy := apiv1.DefaultSharePolicy()
	policy.Exclusions = []string{"*.key"}
	cs := clusterState{
		nodes:    []apiv1.NodeIdentity{edge1, edge2, lookup},
		sites:    map[string]apiv1.Site{site: {Schema: apiv1.SchemaSite, ID: site, Name: "SFO", Revision: 1}},
		groups:   map[string]apiv1.Group{},
		shares:   map[string]apiv1.Share{share: {Schema: apiv1.SchemaShare, ID: share, Name: "site", Policy: policy, Revision: 2}},
		members:  map[string][]apiv1.ShareMember{},
		byShare:  map[string][]apiv1.ShareMember{},
		nodeByID: map[string]apiv1.NodeIdentity{},
		services: []apiv1.Service{filesSv, mediaSv},
		caches: map[string]apiv1.ServiceCache{mediaSv.ID: {Schema: apiv1.SchemaServiceCache, ServiceID: mediaSv.ID, Seq: 2, Floor: 1, Revision: 2,
			Purges: []apiv1.CachePurge{{Schema: apiv1.SchemaCachePurge, ServiceID: mediaSv.ID, Seq: 2, Prefixes: []string{"/m/old/"}, CreatedAt: at}}}},
		zones: []apiv1.ZoneRoute{
			{Schema: apiv1.SchemaZoneRoute, ID: gid(apiv1.PrefixZone, 1), Revision: 1, ServiceID: filesSv.ID, SiteID: site, Hostname: "sfo.example.test",
				EdgeDomain: "edge.example.test", LookupNodeIDs: []string{lookup.ID}, Strategy: apiv1.StrategyLeastUtilization},
			{Schema: apiv1.SchemaZoneRoute, ID: gid(apiv1.PrefixZone, 2), Revision: 1, ServiceID: mediaSv.ID, SiteID: site, Hostname: "media-sfo.example.test",
				EdgeDomain: "edge.example.test", LookupNodeIDs: []string{lookup.ID}, Strategy: apiv1.StrategyLeastUtilization}},
	}
	for _, n := range cs.nodes {
		cs.nodeByID[n.ID] = n
	}
	for _, n := range []apiv1.NodeIdentity{edge1, edge2} {
		m := apiv1.ShareMember{Schema: apiv1.SchemaShareMember, ShareID: share, NodeID: n.ID, Role: apiv1.ShareReadWrite, Path: "/srv/site", OS: "linux", Revision: 1}
		cs.members[n.ID] = append(cs.members[n.ID], m)
		cs.byShare[share] = append(cs.byShare[share], m)
	}
	cs.planRouting()
	cs.syncPeers = publish.CacheSyncCandidates(cs.services, cs.nodes, nil)
	return cs
}

// TestSnapshotsUnchangedWithoutEdgeFeatures: the reference file was written
// by release 1.1.14 (contract v46). A service without v47 fields must keep
// its snapshot hash, or every edge would reload at the upgrade, and its
// JSON, byte for byte.
func TestSnapshotsUnchangedWithoutEdgeFeatures(t *testing.T) {
	type entry struct {
		Hash     string          `json:"hash"`
		Snapshot json.RawMessage `json:"snapshot"`
	}
	cs := goldenState()
	got := map[string]entry{}
	for _, n := range cs.nodes {
		snap, hash := buildMode(cs, n, true)
		snap.Revision, snap.GeneratedAt = 9, time.Date(2026, 12, 20, 11, 0, 0, 0, time.UTC)
		if err := snap.Validate(); err != nil {
			t.Fatalf("%s: %v", n.Name, err)
		}
		if len(n.Roles) == 2 && n.Roles[1] == apiv1.RoleEdge && len(snap.Services) != 2 || n.Roles[1] == apiv1.RoleLookup && len(snap.Routes) != 2 {
			t.Fatalf("%s: %d services, %d routes", n.Name, len(snap.Services), len(snap.Routes))
		}
		b, err := json.Marshal(snap)
		if err != nil {
			t.Fatal(err)
		}
		got[n.Name] = entry{hash, b}
	}
	path := filepath.Join("testdata", "snapshots_v46.json")
	if *updateGolden {
		b, _ := json.Marshal(got)
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var want map[string]entry
	if err := json.Unmarshal(b, &want); err != nil {
		t.Fatal(err)
	}
	if len(want) != len(got) {
		t.Fatalf("%d snapshots, want %d", len(got), len(want))
	}
	for name, w := range want {
		g := got[name]
		if g.Hash != w.Hash {
			t.Errorf("%s: snapshot hash %s, was %s", name, g.Hash, w.Hash)
		}
		if string(g.Snapshot) != string(w.Snapshot) {
			t.Errorf("%s: snapshot JSON changed:\n got %s\nwant %s", name, g.Snapshot, w.Snapshot)
		}
	}
}
