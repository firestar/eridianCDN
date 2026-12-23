package control

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/publish"
	"eridian/internal/store"
)

func (f *fixture) store(kind apiv1.ResourceKind, id string, doc any) {
	f.t.Helper()
	b, err := json.Marshal(doc)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.st.Update(f.ctx, func(tx *store.Tx) error {
		_, err := tx.Create(kind, id, b, store.Change{Actor: f.owner})
		return err
	}); err != nil {
		f.t.Fatal(err)
	}
}

func proxied(name, prefix, node string) apiv1.Service {
	return apiv1.Service{Schema: apiv1.SchemaService, ID: apiv1.NewID(apiv1.PrefixService), Name: name, Revision: 1, Domains: []string{"www.example.test"},
		PathPrefix: prefix, Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP}, PolicyTTLSeconds: 3600, Targets: apiv1.ServiceTargets{NodeIDs: []string{node}},
		Origin: apiv1.ServiceOrigin{Kind: apiv1.OriginProxy, Endpoints: []apiv1.OriginEndpoint{{Name: "o", Kind: apiv1.EndpointUpstream,
			URL: "https://o.example.test", TimeoutSeconds: 5}}}}
}

func delivered(t *testing.T, s *Service, node string) map[string]apiv1.NodeService {
	t.Helper()
	snap, ok := s.Snapshot(node)
	if !ok {
		t.Fatal("no snapshot")
	}
	if err := snap.Validate(); err != nil {
		t.Fatalf("snapshot invalid: %v", err)
	}
	out := map[string]apiv1.NodeService{}
	for _, sv := range snap.Services {
		out[sv.Name] = sv
	}
	return out
}

// TestEdgeReportsDecideDelivery: a server that says it lacks a protecting
// feature loses the protected service and its parent at once, gets both
// back after the upgrade, and a restarted controller remembers.
func TestEdgeReportsDecideDelivery(t *testing.T) {
	f := newFixture(t)
	_, n := f.node("sfo-edge-01")
	root, private, other := proxied("root", "/", n.ID), proxied("private", "/private/", n.ID), proxied("other", "/", n.ID)
	private.Access = &apiv1.AccessRules{DenyIPs: []string{"192.0.2.0/24"}}
	other.Domains = []string{"other.example.test"}
	for _, sv := range []apiv1.Service{root, private, other} {
		f.store(apiv1.ResourceService, sv.ID, sv)
	}
	if err := f.svc.Reconcile(f.ctx); err != nil {
		t.Fatal(err)
	}
	// Never heard from: everything is sent, protected by the wire form.
	d := delivered(t, f.svc, n.ID)
	if len(d) != 3 || !slices.Equal(d["root"].GuardedPrefixes, []string{"/private/"}) || !slices.Equal(d["root"].Requires, []apiv1.EdgeFeature{apiv1.FeatureGuardedPrefixes}) ||
		!slices.Equal(d["private"].Requires, []apiv1.EdgeFeature{apiv1.FeatureAccessRules}) || d["other"].Requires != nil || d["other"].GuardedPrefixes != nil {
		t.Fatalf("before the first heartbeat: %+v", d)
	}
	seq := uint64(0)
	beat := func(rep *apiv1.EdgeReport) {
		t.Helper()
		seq++
		hb := heartbeat(n, "boot-aaaaaaaa", seq, 0)
		hb.Roles, hb.Edge = []apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge}, rep
		if err := hb.Validate(); err != nil {
			t.Fatal(err)
		}
		if _, err := f.svc.Exchange(f.ctx, n, hb); err != nil {
			t.Fatal(err)
		}
	}
	names := func(want ...string) func() bool {
		return func() bool {
			var got []string
			for name := range delivered(t, f.svc, n.ID) {
				got = append(got, name)
			}
			slices.Sort(got)
			return slices.Equal(got, want)
		}
	}
	beat(nil) // release 1.1.14
	waitFor(t, "the old edge to lose both", names("other"))
	if rep, known := f.svc.EdgeReport(n.ID); !known || len(rep.Features) != 0 {
		t.Errorf("report %+v %v", rep, known)
	}
	if _, acks := f.svc.ServiceAcks(private.ID); acks[n.ID].Desired != 0 {
		t.Errorf("acks %+v", acks[n.ID])
	}
	beat(&apiv1.EdgeReport{Features: []apiv1.EdgeFeature{apiv1.FeatureGuardedPrefixes}})
	waitFor(t, "the parent to come back", names("other", "root"))
	beat(&apiv1.EdgeReport{Features: []apiv1.EdgeFeature{apiv1.FeatureGuardedPrefixes, apiv1.FeatureAccessRules, "future"}, GeoIPSHA256: strings.Repeat("a", 64), LogDropped: 7})
	waitFor(t, "both to come back", names("other", "private", "root"))
	beat(&apiv1.EdgeReport{Features: []apiv1.EdgeFeature{apiv1.FeatureGuardedPrefixes}}) // downgraded
	waitFor(t, "the protected service to go", names("other", "root"))

	// A restarted controller has the last report before any heartbeat.
	saved := func() bool {
		var features string
		_ = f.st.View(f.ctx, func(r *store.ReadTx) error {
			return r.QueryRow(`SELECT features FROM control_node_edge WHERE node_id = ?`, n.ID).Scan(&features)
		})
		return features == `["guarded_prefixes"]`
	}
	waitFor(t, "the report to be stored", saved)
	c := New(auth.Static(f.st), testOptions(f.clock))
	if err := c.Start(f.ctx); err != nil {
		t.Fatal(err)
	}
	if d := delivered(t, c, n.ID); len(d) != 2 || d["private"].Name != "" {
		t.Errorf("after a restart: %v", d)
	}
}

// TestIrrelevantReportsRebuildNothing: first reports after an upgrade of
// the controller must not rebuild every snapshot when no service needs a
// protecting feature.
func TestIrrelevantReportsRebuildNothing(t *testing.T) {
	f := newFixture(t)
	_, n := f.node("sfo-edge-01")
	sv := proxied("root", "/", n.ID)
	f.store(apiv1.ResourceService, sv.ID, sv)
	if err := f.svc.Reconcile(f.ctx); err != nil {
		t.Fatal(err)
	}
	before, _ := f.svc.Snapshot(n.ID)
	hb := heartbeat(n, "boot-aaaaaaaa", 1, 0)
	hb.Roles = []apiv1.Role{apiv1.RoleEdge}
	f.svc.mu.Lock()
	f.svc.observeLocked(n, hb, f.clock.Now())
	f.svc.mu.Unlock()
	if f.svc.edgeDirty.Load() {
		t.Error("a report nobody needs marks snapshots dirty")
	}
	if after, _ := f.svc.Snapshot(n.ID); after.Revision != before.Revision {
		t.Error("the snapshot has a new revision")
	}
}

// TestHeldServiceGuardsItsPath: a protected service that is held from
// delivery, or whose record is not valid, still keeps its path closed.
func TestHeldServiceGuardsItsPath(t *testing.T) {
	f := newFixture(t)
	_, n := f.node("sfo-edge-01")
	root, held, invalid := proxied("root", "/", n.ID), proxied("held", "/held/", n.ID), proxied("invalid", "/invalid/", n.ID)
	rules := &apiv1.AccessRules{DenyIPs: []string{"192.0.2.0/24"}}
	held.Access, invalid.Access, invalid.PolicyTTLSeconds = rules, rules, 1
	held.Origin.Endpoints = []apiv1.OriginEndpoint{{Name: "s3", Kind: apiv1.EndpointObject, URL: "https://s3.eu-west-1.amazonaws.com", Bucket: "bucket",
		Region: "eu-west-1", CredentialRef: "beta-ro", TimeoutSeconds: 2}}
	for _, sv := range []apiv1.Service{root, held, invalid} {
		f.store(apiv1.ResourceService, sv.ID, sv)
	}
	opts := testOptions(f.clock)
	opts.OriginCredentials = map[string][]string{"beta-ro": {apiv1.NewID(apiv1.PrefixCustomer)}} // not for an unowned service
	c := New(auth.Static(f.st), opts)
	if err := c.Start(f.ctx); err != nil {
		t.Fatal(err)
	}
	d := delivered(t, c, n.ID)
	if len(d) != 1 || !slices.Equal(d["root"].GuardedPrefixes, []string{"/held/", "/invalid/"}) {
		t.Errorf("delivered %+v", d)
	}
}

// TestCountryRulesNeedTheDatabase: an edge with country rules gets the
// database reference that so far only lookups got.
func TestCountryRulesNeedTheDatabase(t *testing.T) {
	cs := goldenState()
	cs.geoip = &apiv1.NodeGeoIP{SHA256: strings.Repeat("b", 64), Size: 1, Version: "2026-12"}
	edge := cs.nodes[0]
	if snap, _ := buildMode(cs, edge, true); snap.GeoIP != nil {
		t.Error("an edge without country rules gets the database")
	}
	cs.services = slices.Clone(cs.services)
	cs.services[1].Access = &apiv1.AccessRules{DenyCountries: []string{"FR"}, UnknownCountry: apiv1.UnknownCountryAllow}
	snap, _ := buildMode(cs, edge, true)
	if snap.GeoIP == nil || snap.GeoIP.SHA256 != cs.geoip.SHA256 {
		t.Error("an edge with country rules does not get the database")
	}
	snap.Revision = 1
	if err := snap.Validate(); err != nil {
		t.Error(err)
	}
}

// TestDraftBringsTheDatabase: servers get the database reference from a
// draft, and keep it while a staged rollout has not reached them.
func TestDraftBringsTheDatabase(t *testing.T) {
	f := newFixture(t)
	_, n := f.node("sfo-edge-01")
	_, other := f.node("sfo-edge-02")
	sum := strings.Repeat("b", 64)
	f.store(apiv1.ResourceGeoIP, apiv1.GeoIPRecordID, apiv1.GeoIPRecord{SHA256: sum, Size: 1000, Version: "2026-12"})
	sv := proxied("web", "/", n.ID)
	f.store(apiv1.ResourceService, sv.ID, sv)
	has := func(want bool) {
		t.Helper()
		if err := f.svc.Reconcile(f.ctx); err != nil {
			t.Fatal(err)
		}
		if s, _ := f.svc.Snapshot(n.ID); (s.GeoIP != nil && s.GeoIP.SHA256 == sum) != want {
			t.Errorf("database reference %+v, want %v", s.GeoIP, want)
		}
		if s, _ := f.svc.Snapshot(other.ID); s.GeoIP != nil {
			t.Error("a server the draft does not select gets the database")
		}
	}
	has(false)
	pub := publish.New(auth.Static(f.st), publish.Options{Changed: f.svc.Notify})
	spec := apiv1.ServiceRequest{Schema: apiv1.SchemaServiceRequest, Name: sv.Name, Domains: sv.Domains, PathPrefix: sv.PathPrefix, Listeners: sv.Listeners,
		Origin: sv.Origin, Targets: sv.Targets, EdgeFeatures: apiv1.EdgeFeatures{Access: &apiv1.AccessRules{AllowCountries: []string{"DE"}}}}
	d, err := pub.CreateDraft(f.ctx, f.owner, apiv1.ServiceDraftRequest{Schema: apiv1.SchemaServiceDraftRequest, ServiceID: sv.ID, Spec: &spec})
	if err != nil {
		t.Fatal(err)
	}
	has(true)
	// Stage 1 has no server; this one still has the old version, but will
	// need the database when its stage comes.
	if _, err := pub.StartRollout(f.ctx, f.owner, d.ID, d.Revision, apiv1.RolloutRequest{Strategy: apiv1.RolloutStrategy{
		Stages: []apiv1.RolloutStage{{NodeIDs: []string{other.ID}}, {Percent: 100}}}}); err != nil {
		t.Fatal(err)
	}
	has(true)
	if d := delivered(t, f.svc, n.ID); d["web"].Access != nil {
		t.Fatal("the test needs a server that is not released yet")
	}
}

// TestLookupReports: a lookup says what it can do; one before v47 says
// nothing, which is known to mean none.
func TestLookupReports(t *testing.T) {
	f := newFixture(t)
	_, n := f.node("sfo-lookup-01")
	if _, known := f.svc.LookupReport(n.ID); known {
		t.Error("known before any heartbeat")
	}
	for i, rep := range []*apiv1.LookupReport{nil, {Features: []apiv1.EdgeFeature{apiv1.LookupEdgeDecides}}, nil} {
		hb := heartbeat(n, "boot-aaaaaaaa", uint64(i+1), 0)
		hb.Roles, hb.Lookup = []apiv1.Role{apiv1.RoleLookup}, rep
		if err := hb.Validate(); err != nil {
			t.Fatal(err)
		}
		if _, err := f.svc.Exchange(f.ctx, n, hb); err != nil {
			t.Fatal(err)
		}
		if got, known := f.svc.LookupReport(n.ID); !known || got.Has(apiv1.LookupEdgeDecides) != (rep != nil) {
			t.Errorf("heartbeat %d: %+v %v", i, got, known)
		}
	}
	hb := heartbeat(n, "boot-aaaaaaaa", 9, 0)
	hb.Lookup = &apiv1.LookupReport{Features: []apiv1.EdgeFeature{"No Such"}}
	if err := hb.Validate(); err == nil {
		t.Error("a malformed feature name passes")
	}
}
